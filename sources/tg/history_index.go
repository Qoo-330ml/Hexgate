package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
	_ "github.com/glebarez/go-sqlite"
)

const historyIndexDBName = "history_index.db"

var (
	detailMsgIDRE    = regexp.MustCompile(`/(\d+)(?:\?.*)?$`)
	seasonEpSuffixRE = regexp.MustCompile(`(?i)(?:\s+|[-_.])?(?:s\d{1,2}(?:e\d{1,3})?|第[0-9一二三四五六七八九十百]+[季部集话期])(?:\s|$)`)
	yearSuffixRE     = regexp.MustCompile(`\s*[\(\[（【]?\b(?:19|20)\d{2}\b[\)\]）】]?\s*$`)
	subtitleSplitRE  = regexp.MustCompile(`\s*[:：\-—–|｜]\s*`)
)

type historyIndexStore struct {
	mu     sync.Mutex
	db     *sql.DB
	dbPath string
}

type channelCursorState struct {
	ChannelKey      string `json:"channel_key"`
	ChannelLabel    string `json:"channel_label"`
	OldestMsgID     int    `json:"oldest_msg_id"`
	NewestMsgID     int    `json:"newest_msg_id"`
	ScannedMessages int    `json:"scanned_messages"`
	IndexedItems    int    `json:"indexed_items"`
	Exhausted       bool   `json:"exhausted"`
	LastBackfillAt  int64  `json:"last_backfill_at"`
	LastError       string `json:"last_error,omitempty"`
}

type channelCursorUpdate struct {
	ChannelKey      string
	ChannelLabel    string
	OldestMsgID     int
	NewestMsgID     int
	ScannedDelta    int
	Exhausted       bool
	LastBackfillAt  int64
	LastError       string
	MarkBackfillRun bool
}

type historySearchOptions struct {
	Query              string
	TMDBID             int
	IMDbID             string
	DoubanID           string
	Providers          []string
	ChannelKeys        []string
	IncludeAllChannels bool
	Limit              int
}

type historyIndexStats struct {
	DBPath          string               `json:"db_path"`
	TotalItems      int                  `json:"total_items"`
	TotalChannels   int                  `json:"total_channels"`
	ProviderCounts  map[string]int       `json:"provider_counts"`
	OldestPublished int64                `json:"oldest_published_at,omitempty"`
	NewestPublished int64                `json:"newest_published_at,omitempty"`
	Channels        []channelCursorState `json:"channels"`
}

func openHistoryIndex(stateDir string) (*historyIndexStore, error) {
	dir := strings.TrimSpace(stateDir)
	if dir == "" {
		return nil, fmt.Errorf("未配置插件持久化目录")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建索引目录失败: %w", err)
	}
	dbPath := filepath.Join(dir, historyIndexDBName)
	dsn := dbPath + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开历史索引库失败: %w", err)
	}
	// SQLite WAL works best with a single writer/connection inside a plugin process.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	store := &historyIndexStore{
		db:     db,
		dbPath: dbPath,
	}
	if err := store.initSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func (s *historyIndexStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

func (s *historyIndexStore) initSchema() error {
	const ddl = `
CREATE TABLE IF NOT EXISTS tg_history_items (
	external_id TEXT PRIMARY KEY,
	channel_key TEXT NOT NULL,
	channel_label TEXT NOT NULL,
	msg_id INTEGER NOT NULL DEFAULT 0,
	title TEXT NOT NULL,
	search_text TEXT NOT NULL,
	provider TEXT NOT NULL,
	share_url TEXT NOT NULL,
	receive_code TEXT NOT NULL DEFAULT '',
	detail_url TEXT NOT NULL DEFAULT '',
	published_at INTEGER NOT NULL DEFAULT 0,
	tmdb_id INTEGER NOT NULL DEFAULT 0,
	imdb_id TEXT NOT NULL DEFAULT '',
	douban_id TEXT NOT NULL DEFAULT '',
	item_json TEXT NOT NULL,
	indexed_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_tg_hist_ch_pub ON tg_history_items(channel_key, published_at DESC);
CREATE INDEX IF NOT EXISTS idx_tg_hist_pub ON tg_history_items(published_at DESC);
CREATE INDEX IF NOT EXISTS idx_tg_hist_provider ON tg_history_items(provider, published_at DESC);
CREATE INDEX IF NOT EXISTS idx_tg_hist_tmdb ON tg_history_items(tmdb_id);
CREATE INDEX IF NOT EXISTS idx_tg_hist_imdb ON tg_history_items(imdb_id);
CREATE INDEX IF NOT EXISTS idx_tg_hist_douban ON tg_history_items(douban_id);

CREATE TABLE IF NOT EXISTS tg_channel_cursors (
	channel_key TEXT PRIMARY KEY,
	channel_label TEXT NOT NULL,
	oldest_msg_id INTEGER NOT NULL DEFAULT 0,
	newest_msg_id INTEGER NOT NULL DEFAULT 0,
	scanned_messages INTEGER NOT NULL DEFAULT 0,
	exhausted INTEGER NOT NULL DEFAULT 0,
	last_backfill_at INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT ''
);
`
	_, err := s.db.Exec(ddl)
	if err != nil {
		return fmt.Errorf("初始化历史索引表失败: %w", err)
	}
	return nil
}

func (s *historyIndexStore) UpsertItems(ctx context.Context, channelKey, channelLabel string, items []vfsplugin.SourceItem) (int, error) {
	if s == nil || len(items) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return 0, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	checkStmt, err := tx.PrepareContext(ctx, `SELECT 1 FROM tg_history_items WHERE external_id = ?`)
	if err != nil {
		return 0, err
	}
	defer checkStmt.Close()

	upsertStmt, err := tx.PrepareContext(ctx, `
INSERT INTO tg_history_items (
	external_id, channel_key, channel_label, msg_id, title, search_text,
	provider, share_url, receive_code, detail_url, published_at,
	tmdb_id, imdb_id, douban_id, item_json, indexed_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(external_id) DO UPDATE SET
	channel_key = excluded.channel_key,
	channel_label = excluded.channel_label,
	msg_id = CASE WHEN excluded.msg_id > 0 THEN excluded.msg_id ELSE tg_history_items.msg_id END,
	title = excluded.title,
	search_text = excluded.search_text,
	provider = excluded.provider,
	share_url = excluded.share_url,
	receive_code = CASE WHEN excluded.receive_code != '' THEN excluded.receive_code ELSE tg_history_items.receive_code END,
	detail_url = CASE WHEN excluded.detail_url != '' THEN excluded.detail_url ELSE tg_history_items.detail_url END,
	published_at = CASE WHEN excluded.published_at > 0 THEN excluded.published_at ELSE tg_history_items.published_at END,
	tmdb_id = CASE WHEN excluded.tmdb_id > 0 THEN excluded.tmdb_id ELSE tg_history_items.tmdb_id END,
	imdb_id = CASE WHEN excluded.imdb_id != '' THEN excluded.imdb_id ELSE tg_history_items.imdb_id END,
	douban_id = CASE WHEN excluded.douban_id != '' THEN excluded.douban_id ELSE tg_history_items.douban_id END,
	item_json = excluded.item_json,
	indexed_at = excluded.indexed_at
`)
	if err != nil {
		return 0, err
	}
	defer upsertStmt.Close()

	now := time.Now().Unix()
	inserted := 0
	for _, it := range items {
		extID := strings.TrimSpace(it.ExternalID)
		if extID == "" {
			continue
		}
		var exists int
		if scanErr := checkStmt.QueryRowContext(ctx, extID).Scan(&exists); scanErr == sql.ErrNoRows {
			inserted++
		}
		rawJSON, mErr := json.Marshal(it)
		if mErr != nil {
			continue
		}
		msgID := extractMsgIDFromDetailURL(it.DetailURL)
		searchText := buildItemSearchText(it, channelLabel)
		ck := strings.TrimSpace(channelKey)
		if ck == "" {
			ck = "unknown"
		}
		cl := strings.TrimSpace(channelLabel)
		if cl == "" {
			cl = ck
		}
		if _, err := upsertStmt.ExecContext(ctx,
			extID,
			ck,
			cl,
			msgID,
			it.Title,
			searchText,
			normalizeProvider(it.Provider),
			it.DownloadURL,
			it.ReceiveCode,
			it.DetailURL,
			it.PublishedAt,
			it.TMDBID,
			strings.ToLower(strings.TrimSpace(it.IMDbID)),
			strings.TrimSpace(it.DoubanID),
			string(rawJSON),
			now,
		); err != nil {
			return inserted, err
		}
	}

	if err := tx.Commit(); err != nil {
		return inserted, err
	}
	tx = nil
	return inserted, nil
}

func (s *historyIndexStore) GetCursor(ctx context.Context, channelKey string) (channelCursorState, bool, error) {
	if s == nil {
		return channelCursorState{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return channelCursorState{}, false, nil
	}
	var st channelCursorState
	var exhausted int
	err := s.db.QueryRowContext(ctx, `
SELECT channel_key, channel_label, oldest_msg_id, newest_msg_id, scanned_messages, exhausted, last_backfill_at, last_error
FROM tg_channel_cursors WHERE channel_key = ?
`, strings.TrimSpace(channelKey)).Scan(
		&st.ChannelKey, &st.ChannelLabel, &st.OldestMsgID, &st.NewestMsgID,
		&st.ScannedMessages, &exhausted, &st.LastBackfillAt, &st.LastError,
	)
	if err == sql.ErrNoRows {
		return channelCursorState{}, false, nil
	}
	if err != nil {
		return channelCursorState{}, false, err
	}
	st.Exhausted = exhausted != 0
	return st, true, nil
}

func (s *historyIndexStore) UpdateCursor(ctx context.Context, upd channelCursorUpdate) error {
	if s == nil || strings.TrimSpace(upd.ChannelKey) == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}

	var oldMin, oldMax, oldScanned, oldExhausted int
	var oldLastAt int64
	var oldLabel, oldErr string
	rowErr := s.db.QueryRowContext(ctx, `
SELECT channel_label, oldest_msg_id, newest_msg_id, scanned_messages, exhausted, last_backfill_at, last_error
FROM tg_channel_cursors WHERE channel_key = ?
`, upd.ChannelKey).Scan(&oldLabel, &oldMin, &oldMax, &oldScanned, &oldExhausted, &oldLastAt, &oldErr)

	label := strings.TrimSpace(upd.ChannelLabel)
	if label == "" {
		label = oldLabel
	}
	if label == "" {
		label = upd.ChannelKey
	}

	newMin := oldMin
	if upd.OldestMsgID > 0 && (newMin == 0 || upd.OldestMsgID < newMin) {
		newMin = upd.OldestMsgID
	}
	newMax := oldMax
	if upd.NewestMsgID > 0 && upd.NewestMsgID > newMax {
		newMax = upd.NewestMsgID
	}
	newScanned := oldScanned + max(upd.ScannedDelta, 0)
	newExhausted := oldExhausted
	if upd.Exhausted {
		newExhausted = 1
	}
	newLastAt := oldLastAt
	if upd.MarkBackfillRun {
		if upd.LastBackfillAt > 0 {
			newLastAt = upd.LastBackfillAt
		} else {
			newLastAt = time.Now().Unix()
		}
	}
	newErr := upd.LastError
	if !upd.MarkBackfillRun && upd.LastError == "" {
		newErr = oldErr
	}

	if rowErr == sql.ErrNoRows {
		_, err := s.db.ExecContext(ctx, `
INSERT INTO tg_channel_cursors (
	channel_key, channel_label, oldest_msg_id, newest_msg_id,
	scanned_messages, exhausted, last_backfill_at, last_error
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
`, upd.ChannelKey, label, newMin, newMax, newScanned, newExhausted, newLastAt, newErr)
		return err
	}
	if rowErr != nil {
		return rowErr
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE tg_channel_cursors SET
	channel_label = ?,
	oldest_msg_id = ?,
	newest_msg_id = ?,
	scanned_messages = ?,
	exhausted = ?,
	last_backfill_at = ?,
	last_error = ?
WHERE channel_key = ?
`, label, newMin, newMax, newScanned, newExhausted, newLastAt, newErr, upd.ChannelKey)
	return err
}

func (s *historyIndexStore) ResetCursors(ctx context.Context, channelKeys []string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	if len(channelKeys) == 0 {
		_, err := s.db.ExecContext(ctx, `UPDATE tg_channel_cursors SET oldest_msg_id = 0, exhausted = 0, last_error = ''`)
		return err
	}
	placeholders := make([]string, len(channelKeys))
	args := make([]any, len(channelKeys))
	for i, k := range channelKeys {
		placeholders[i] = "?"
		args[i] = k
	}
	q := fmt.Sprintf(`UPDATE tg_channel_cursors SET oldest_msg_id = 0, exhausted = 0, last_error = '' WHERE channel_key IN (%s)`, strings.Join(placeholders, ","))
	_, err := s.db.ExecContext(ctx, q, args...)
	return err
}

func (s *historyIndexStore) Search(ctx context.Context, opts historySearchOptions) ([]vfsplugin.SourceItem, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil, nil
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = 40
	}
	if limit > 200 {
		limit = 200
	}

	var baseConds []string
	var baseArgs []any

	if !opts.IncludeAllChannels && len(opts.ChannelKeys) > 0 {
		ph := make([]string, len(opts.ChannelKeys))
		for i, k := range opts.ChannelKeys {
			ph[i] = "?"
			baseArgs = append(baseArgs, k)
		}
		baseConds = append(baseConds, fmt.Sprintf("channel_key IN (%s)", strings.Join(ph, ",")))
	}

	var normProviders []string
	for _, p := range opts.Providers {
		if np := normalizeProvider(p); np != "" {
			normProviders = append(normProviders, np)
		}
	}
	if len(normProviders) > 0 {
		ph := make([]string, len(normProviders))
		for i, p := range normProviders {
			ph[i] = "?"
			baseArgs = append(baseArgs, p)
		}
		baseConds = append(baseConds, fmt.Sprintf("provider IN (%s)", strings.Join(ph, ",")))
	}

	type scoredItem struct {
		item  vfsplugin.SourceItem
		score int
	}
	results := make(map[string]scoredItem)

	runQuery := func(extraCond string, extraArgs []any, boost int, rowLimit int) error {
		conds := append([]string(nil), baseConds...)
		args := append([]any(nil), baseArgs...)
		if extraCond != "" {
			conds = append(conds, extraCond)
			args = append(args, extraArgs...)
		}
		where := ""
		if len(conds) > 0 {
			where = " WHERE " + strings.Join(conds, " AND ")
		}
		sqlStr := "SELECT external_id, item_json FROM tg_history_items" + where + " ORDER BY published_at DESC LIMIT ?"
		args = append(args, rowLimit)
		rows, err := s.db.QueryContext(ctx, sqlStr, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var extID, itemJSON string
			if err := rows.Scan(&extID, &itemJSON); err != nil {
				continue
			}
			var item vfsplugin.SourceItem
			if err := json.Unmarshal([]byte(itemJSON), &item); err != nil {
				continue
			}
			if prev, ok := results[extID]; !ok || boost > prev.score {
				results[extID] = scoredItem{item: item, score: boost}
			}
		}
		return rows.Err()
	}

	// 1. Exact external media IDs (TMDB / IMDb / Douban) get top priority.
	var idConds []string
	var idArgs []any
	if opts.TMDBID > 0 {
		idConds = append(idConds, "tmdb_id = ?")
		idArgs = append(idArgs, opts.TMDBID)
	}
	if imdb := strings.ToLower(strings.TrimSpace(opts.IMDbID)); imdb != "" {
		idConds = append(idConds, "imdb_id = ?")
		idArgs = append(idArgs, imdb)
	}
	if douban := strings.TrimSpace(opts.DoubanID); douban != "" {
		idConds = append(idConds, "douban_id = ?")
		idArgs = append(idArgs, douban)
	}
	if len(idConds) > 0 {
		if err := runQuery("("+strings.Join(idConds, " OR ")+")", idArgs, 100, limit*2); err != nil {
			return nil, err
		}
	}

	// 2. Query variants: full normalized phrase first, then tokenized AND, then cleaned main title.
	variants := buildQueryVariants(opts.Query)
	for idx, v := range variants {
		norm := normalizeSearchText(v)
		if norm == "" {
			continue
		}
		boost := 80 - idx*15
		if boost < 20 {
			boost = 20
		}

		// Exact normalized substring match
		if err := runQuery("search_text LIKE ? ESCAPE '\\'", []any{"%" + escapeLike(norm) + "%"}, boost+10, limit*2); err != nil {
			return nil, err
		}

		// Tokenized AND match (handles space/punctuation differences like "三体 2023" matching "三体 (2023)")
		tokens := strings.Fields(norm)
		if len(tokens) > 1 {
			var tokConds []string
			var tokArgs []any
			for _, tk := range tokens {
				if len([]rune(tk)) == 0 {
					continue
				}
				tokConds = append(tokConds, "search_text LIKE ? ESCAPE '\\'")
				tokArgs = append(tokArgs, "%"+escapeLike(tk)+"%")
			}
			if len(tokConds) > 0 {
				if err := runQuery("("+strings.Join(tokConds, " AND ")+")", tokArgs, boost, limit*2); err != nil {
					return nil, err
				}
			}
		}

		if len(results) >= limit*2 && idx >= 1 {
			break
		}
	}

	// If no query and no IDs provided, return newest indexed items.
	if len(variants) == 0 && len(idConds) == 0 {
		if err := runQuery("", nil, 10, limit); err != nil {
			return nil, err
		}
	}

	list := make([]scoredItem, 0, len(results))
	for _, r := range results {
		list = append(list, r)
	}
	sort.SliceStable(list, func(a, b int) bool {
		if list[a].score != list[b].score {
			return list[a].score > list[b].score
		}
		return list[a].item.PublishedAt > list[b].item.PublishedAt
	})
	if len(list) > limit {
		list = list[:limit]
	}
	out := make([]vfsplugin.SourceItem, len(list))
	for i, s := range list {
		out[i] = s.item
	}
	return out, nil
}

func (s *historyIndexStore) Stats(ctx context.Context, filterChannelKeys []string) (*historyIndexStats, error) {
	if s == nil {
		return &historyIndexStats{ProviderCounts: map[string]int{}}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return &historyIndexStats{ProviderCounts: map[string]int{}}, nil
	}

	st := &historyIndexStats{
		DBPath:         s.dbPath,
		ProviderCounts: make(map[string]int),
	}

	var where string
	var args []any
	if len(filterChannelKeys) > 0 {
		ph := make([]string, len(filterChannelKeys))
		for i, k := range filterChannelKeys {
			ph[i] = "?"
			args = append(args, k)
		}
		where = fmt.Sprintf(" WHERE channel_key IN (%s)", strings.Join(ph, ","))
	}

	var minPub, maxPub sql.NullInt64
	if err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*), COUNT(DISTINCT channel_key), MIN(CASE WHEN published_at > 0 THEN published_at END), MAX(published_at) FROM tg_history_items"+where,
		args...,
	).Scan(&st.TotalItems, &st.TotalChannels, &minPub, &maxPub); err != nil {
		return nil, err
	}
	if minPub.Valid {
		st.OldestPublished = minPub.Int64
	}
	if maxPub.Valid {
		st.NewestPublished = maxPub.Int64
	}

	pRows, err := s.db.QueryContext(ctx, "SELECT provider, COUNT(*) FROM tg_history_items"+where+" GROUP BY provider", args...)
	if err == nil {
		defer pRows.Close()
		for pRows.Next() {
			var p string
			var cnt int
			if pRows.Scan(&p, &cnt) == nil && p != "" {
				st.ProviderCounts[p] = cnt
			}
		}
	}

	// Per-channel item counts merged with cursor state.
	itemCounts := make(map[string]int)
	labelsByKey := make(map[string]string)
	cRows, err := s.db.QueryContext(ctx, "SELECT channel_key, MAX(channel_label), COUNT(*) FROM tg_history_items"+where+" GROUP BY channel_key", args...)
	if err == nil {
		defer cRows.Close()
		for cRows.Next() {
			var ck, cl string
			var cnt int
			if cRows.Scan(&ck, &cl, &cnt) == nil {
				itemCounts[ck] = cnt
				labelsByKey[ck] = cl
			}
		}
	}

	cursorMap := make(map[string]channelCursorState)
	curRows, err := s.db.QueryContext(ctx, `
SELECT channel_key, channel_label, oldest_msg_id, newest_msg_id, scanned_messages, exhausted, last_backfill_at, last_error
FROM tg_channel_cursors`+where, args...)
	if err == nil {
		defer curRows.Close()
		for curRows.Next() {
			var cs channelCursorState
			var ex int
			if curRows.Scan(&cs.ChannelKey, &cs.ChannelLabel, &cs.OldestMsgID, &cs.NewestMsgID, &cs.ScannedMessages, &ex, &cs.LastBackfillAt, &cs.LastError) == nil {
				cs.Exhausted = ex != 0
				cs.IndexedItems = itemCounts[cs.ChannelKey]
				cursorMap[cs.ChannelKey] = cs
			}
		}
	}
	for ck, cnt := range itemCounts {
		if _, ok := cursorMap[ck]; !ok {
			cursorMap[ck] = channelCursorState{
				ChannelKey:   ck,
				ChannelLabel: labelsByKey[ck],
				IndexedItems: cnt,
			}
		}
	}
	for _, cs := range cursorMap {
		st.Channels = append(st.Channels, cs)
	}
	sort.Slice(st.Channels, func(a, b int) bool {
		if st.Channels[a].IndexedItems != st.Channels[b].IndexedItems {
			return st.Channels[a].IndexedItems > st.Channels[b].IndexedItems
		}
		return st.Channels[a].ChannelLabel < st.Channels[b].ChannelLabel
	})
	return st, nil
}

func (s *historyIndexStore) Clear(ctx context.Context, channelKeys []string) (int64, error) {
	if s == nil {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return 0, nil
	}

	if len(channelKeys) == 0 {
		res, err := s.db.ExecContext(ctx, `DELETE FROM tg_history_items`)
		if err != nil {
			return 0, err
		}
		_, _ = s.db.ExecContext(ctx, `DELETE FROM tg_channel_cursors`)
		n, _ := res.RowsAffected()
		return n, nil
	}

	ph := make([]string, len(channelKeys))
	args := make([]any, len(channelKeys))
	for i, k := range channelKeys {
		ph[i] = "?"
		args[i] = k
	}
	inClause := strings.Join(ph, ",")
	res, err := s.db.ExecContext(ctx, fmt.Sprintf(`DELETE FROM tg_history_items WHERE channel_key IN (%s)`, inClause), args...)
	if err != nil {
		return 0, err
	}
	_, _ = s.db.ExecContext(ctx, fmt.Sprintf(`DELETE FROM tg_channel_cursors WHERE channel_key IN (%s)`, inClause), args...)
	n, _ := res.RowsAffected()
	return n, nil
}

func extractMsgIDFromDetailURL(detailURL string) int {
	if m := detailMsgIDRE.FindStringSubmatch(strings.TrimSpace(detailURL)); len(m) == 2 {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

func buildItemSearchText(item vfsplugin.SourceItem, channelLabel string) string {
	parts := []string{
		item.Title,
		item.Subtitle,
		channelLabel,
		item.IMDbID,
		item.DoubanID,
	}
	if item.TMDBID > 0 {
		parts = append(parts, fmt.Sprintf("tmdb%d", item.TMDBID))
	}
	return normalizeSearchText(strings.Join(parts, " "))
}

// normalizeSearchText folds full-width runes, lowercases text, and strips punctuation noise
// so Chinese/English title matching is resilient to colons, brackets, dots, and spacing.
func normalizeSearchText(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	lastSpace := true
	for _, r := range raw {
		// Convert full-width ASCII (U+FF01..U+FF5E) to half-width.
		if r >= 0xFF01 && r <= 0xFF5E {
			r = r - 0xFEE0
		} else if r == 0x3000 {
			r = ' '
		}
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b.WriteRune(unicode.ToLower(r))
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

// buildQueryVariants produces cleaned fallback queries from a raw media title so
// historical Telegram messages with slight title formatting differences still match.
func buildQueryVariants(raw string) []string {
	q := strings.TrimSpace(raw)
	if q == "" {
		return nil
	}
	seen := make(map[string]struct{}, 4)
	var out []string
	add := func(cand string) {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			return
		}
		key := normalizeSearchText(cand)
		if key == "" {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, cand)
	}

	add(q)

	// Strip trailing season/episode or year tags (e.g. "繁花 S01E01", "三体 (2023)").
	stripped := strings.TrimSpace(seasonEpSuffixRE.ReplaceAllString(q, " "))
	stripped = strings.TrimSpace(yearSuffixRE.ReplaceAllString(stripped, ""))
	if stripped != "" && len([]rune(stripped)) >= 2 {
		add(stripped)
	}

	// Strip subtitle after colon/dash (e.g. "庆余年：第二季" -> "庆余年").
	if parts := subtitleSplitRE.Split(stripped, 2); len(parts) == 2 {
		mainTitle := strings.TrimSpace(parts[0])
		if len([]rune(mainTitle)) >= 2 {
			add(mainTitle)
		}
	}
	return out
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}
