package database

import (
	"errors"
	"regexp"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrSmartMemoryConflict = errors.New("smart subscription memory revision conflict")

type SubscriptionStore struct{}

func NewSubscriptionStore() *SubscriptionStore { return &SubscriptionStore{} }

// ---- MediaItem & MediaSeason ----

func (s *SubscriptionStore) GetMediaItemByID(db *gorm.DB, id uint) (*MediaItem, error) {
	var item MediaItem
	if err := db.First(&item, id).Error; err != nil {
		return nil, err
	}
	return &item, nil
}

func (s *SubscriptionStore) GetMediaItemByTMDB(db *gorm.DB, kind string, tmdbID int) (*MediaItem, error) {
	var item MediaItem
	err := db.Where("kind = ? AND tmdb_id = ?", kind, tmdbID).First(&item).Error
	if err != nil {
		return nil, err
	}
	return &item, nil
}

func (s *SubscriptionStore) ListMediaItemsByIDs(db *gorm.DB, ids []uint) (map[uint]MediaItem, error) {
	result := make(map[uint]MediaItem, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	var items []MediaItem
	if err := db.Where("id IN ?", ids).Find(&items).Error; err != nil {
		return nil, err
	}
	for _, it := range items {
		result[it.ID] = it
	}
	return result, nil
}

func (s *SubscriptionStore) ListMediaItemsByTMDBIDs(db *gorm.DB, kind string, tmdbIDs []int) (map[int]MediaItem, error) {
	result := make(map[int]MediaItem, len(tmdbIDs))
	if len(tmdbIDs) == 0 {
		return result, nil
	}
	var items []MediaItem
	if err := db.Where("kind = ? AND tmdb_id IN ?", kind, tmdbIDs).Find(&items).Error; err != nil {
		return nil, err
	}
	for _, it := range items {
		result[it.TMDBID] = it
	}
	return result, nil
}

func (s *SubscriptionStore) UpsertMediaItem(db *gorm.DB, item *MediaItem) (*MediaItem, error) {
	var existing MediaItem
	err := db.Where("kind = ? AND tmdb_id = ?", item.Kind, item.TMDBID).First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if err := db.Create(item).Error; err != nil {
			return nil, err
		}
		return item, nil
	}
	if err != nil {
		return nil, err
	}
	item.ID = existing.ID
	item.CreatedAt = existing.CreatedAt
	if item.IdentityTwinsJSON == nil && existing.IdentityTwinsJSON != nil {
		item.IdentityTwinsJSON = existing.IdentityTwinsJSON
	}
	if item.DoubanID == "" && existing.DoubanID != "" {
		item.DoubanID = existing.DoubanID
	}
	if err := db.Save(item).Error; err != nil {
		return nil, err
	}
	return item, nil
}

func (s *SubscriptionStore) UpdateMediaItemTwins(db *gorm.DB, mediaItemID uint, twinsJSON string) error {
	return db.Model(&MediaItem{}).Where("id = ?", mediaItemID).Update("identity_twins_json", twinsJSON).Error
}

func (s *SubscriptionStore) UpsertMediaSeasons(db *gorm.DB, mediaItemID uint, seasons []MediaSeason) error {
	if len(seasons) == 0 {
		return nil
	}
	rows := make([]MediaSeason, len(seasons))
	for i := range seasons {
		rows[i] = seasons[i]
		rows[i].MediaItemID = mediaItemID
	}
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "media_item_id"}, {Name: "season_number"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"name", "air_date", "episode_count", "episodes_json", "updated_at",
		}),
	}).Create(&rows).Error
}

func (s *SubscriptionStore) ListMediaSeasons(db *gorm.DB, mediaItemID uint) ([]MediaSeason, error) {
	var seasons []MediaSeason
	err := db.Where("media_item_id = ?", mediaItemID).Order("season_number ASC").Find(&seasons).Error
	return seasons, err
}

func (s *SubscriptionStore) ListMediaSeasonsByMediaIDs(db *gorm.DB, mediaIDs []uint) (map[uint][]MediaSeason, error) {
	result := make(map[uint][]MediaSeason, len(mediaIDs))
	if len(mediaIDs) == 0 {
		return result, nil
	}
	var seasons []MediaSeason
	if err := db.Where("media_item_id IN ?", mediaIDs).Order("media_item_id ASC, season_number ASC").Find(&seasons).Error; err != nil {
		return nil, err
	}
	for _, sc := range seasons {
		result[sc.MediaItemID] = append(result[sc.MediaItemID], sc)
	}
	return result, nil
}

// ---- Rule Sets ----

func (s *SubscriptionStore) ListRuleSets(db *gorm.DB) ([]SubscriptionRuleSet, error) {
	var rules []SubscriptionRuleSet
	err := db.Order("priority DESC, id ASC").Find(&rules).Error
	return rules, err
}

func (s *SubscriptionStore) GetRuleSetByID(db *gorm.DB, id uint) (*SubscriptionRuleSet, error) {
	var rule SubscriptionRuleSet
	if err := db.First(&rule, id).Error; err != nil {
		return nil, err
	}
	return &rule, nil
}

func (s *SubscriptionStore) SaveRuleSet(db *gorm.DB, rule *SubscriptionRuleSet) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if rule.IsDefault {
			q := tx.Model(&SubscriptionRuleSet{}).Where("is_default = ?", true)
			if rule.ID > 0 {
				q = q.Where("id <> ?", rule.ID)
			}
			if err := q.Update("is_default", false).Error; err != nil {
				return err
			}
		}
		if rule.ID == 0 {
			return tx.Create(rule).Error
		}
		return tx.Save(rule).Error
	})
}

func (s *SubscriptionStore) DeleteRuleSet(db *gorm.DB, id uint) error {
	return db.Delete(&SubscriptionRuleSet{}, id).Error
}

// ---- Smart Subscription Memory (Singleton ID=1, Optimistic Locking) ----

func (s *SubscriptionStore) GetOrInitSmartMemory(db *gorm.DB, defaultWatchable, defaultCfg, defaultHabits string) (*SmartSubscriptionMemory, error) {
	var mem SmartSubscriptionMemory
	err := db.First(&mem, 1).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		mem = SmartSubscriptionMemory{
			ID:                     1,
			WatchableLanguagesJSON: defaultWatchable,
			DefaultsJSON:           defaultCfg,
			HabitsJSON:             defaultHabits,
			Revision:               1,
		}
		if createErr := db.Create(&mem).Error; createErr != nil {
			// Handle concurrent init race
			if retryErr := db.First(&mem, 1).Error; retryErr == nil {
				return &mem, nil
			}
			return nil, createErr
		}
		return &mem, nil
	}
	if err != nil {
		return nil, err
	}
	return &mem, nil
}

func (s *SubscriptionStore) UpdateSmartMemory(db *gorm.DB, expectedRevision int64, watchableJSON, defaultsJSON, habitsJSON string) (*SmartSubscriptionMemory, error) {
	res := db.Model(&SmartSubscriptionMemory{}).
		Where("id = ? AND revision = ?", 1, expectedRevision).
		Updates(map[string]any{
			"watchable_languages_json": watchableJSON,
			"defaults_json":            defaultsJSON,
			"habits_json":              habitsJSON,
			"revision":                 expectedRevision + 1,
			"updated_at":               time.Now().UTC(),
		})
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 {
		return nil, ErrSmartMemoryConflict
	}
	var updated SmartSubscriptionMemory
	if err := db.First(&updated, 1).Error; err != nil {
		return nil, err
	}
	return &updated, nil
}

// ---- Subscriptions ----

func (s *SubscriptionStore) GetSubscriptionByID(db *gorm.DB, id uint) (*Subscription, error) {
	var sub Subscription
	if err := db.First(&sub, id).Error; err != nil {
		return nil, err
	}
	return &sub, nil
}

func (s *SubscriptionStore) GetSubscriptionByMediaItemID(db *gorm.DB, mediaItemID uint) (*Subscription, error) {
	var sub Subscription
	if err := db.Where("media_item_id = ?", mediaItemID).First(&sub).Error; err != nil {
		return nil, err
	}
	return &sub, nil
}

func (s *SubscriptionStore) ListSubscriptionsByMediaItemIDs(db *gorm.DB, mediaItemIDs []uint) (map[uint]Subscription, error) {
	result := make(map[uint]Subscription, len(mediaItemIDs))
	if len(mediaItemIDs) == 0 {
		return result, nil
	}
	var subs []Subscription
	if err := db.Where("media_item_id IN ?", mediaItemIDs).Find(&subs).Error; err != nil {
		return nil, err
	}
	for _, sub := range subs {
		result[sub.MediaItemID] = sub
	}
	return result, nil
}

func (s *SubscriptionStore) ListSubscriptions(db *gorm.DB, status string) ([]Subscription, error) {
	var subs []Subscription
	q := db.Model(&Subscription{})
	if st := strings.TrimSpace(status); st != "" && st != "all" {
		q = q.Where("status = ?", st)
	}
	err := q.Order("last_activity_at DESC, id DESC").Find(&subs).Error
	return subs, err
}

func (s *SubscriptionStore) CreateSubscription(db *gorm.DB, sub *Subscription) error {
	if sub.LastActivityAt.IsZero() {
		sub.LastActivityAt = time.Now().UTC()
	}
	return db.Create(sub).Error
}

func (s *SubscriptionStore) SaveSubscription(db *gorm.DB, sub *Subscription) error {
	return db.Save(sub).Error
}

func (s *SubscriptionStore) DeleteSubscription(db *gorm.DB, id uint) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("subscription_id = ?", id).Delete(&SubscriptionActivity{}).Error; err != nil {
			return err
		}
		if err := tx.Where("subscription_id = ?", id).Delete(&SubscriptionAttempt{}).Error; err != nil {
			return err
		}
		if err := tx.Where("subscription_id = ?", id).Delete(&SubscriptionWantedItem{}).Error; err != nil {
			return err
		}
		if err := tx.Where("subscription_id = ?", id).Delete(&SubscriptionShareSkip{}).Error; err != nil {
			return err
		}
		return tx.Delete(&Subscription{}, id).Error
	})
}

// ---- Wanted Items ----

func (s *SubscriptionStore) ListWantedBySubscription(db *gorm.DB, subscriptionID uint, inScopeOnly bool) ([]SubscriptionWantedItem, error) {
	var items []SubscriptionWantedItem
	q := db.Where("subscription_id = ?", subscriptionID)
	if inScopeOnly {
		q = q.Where("in_scope = ?", true)
	}
	err := q.Order("season_number ASC, episode_number ASC").Find(&items).Error
	return items, err
}

func (s *SubscriptionStore) ListWantedBySubscriptions(db *gorm.DB, subscriptionIDs []uint, inScopeOnly bool) ([]SubscriptionWantedItem, error) {
	if len(subscriptionIDs) == 0 {
		return nil, nil
	}
	var items []SubscriptionWantedItem
	q := db.Where("subscription_id IN ?", subscriptionIDs)
	if inScopeOnly {
		q = q.Where("in_scope = ?", true)
	}
	err := q.Order("subscription_id ASC, season_number ASC, episode_number ASC").Find(&items).Error
	return items, err
}

func (s *SubscriptionStore) GetWantedByID(db *gorm.DB, id uint) (*SubscriptionWantedItem, error) {
	var item SubscriptionWantedItem
	if err := db.First(&item, id).Error; err != nil {
		return nil, err
	}
	return &item, nil
}

func (s *SubscriptionStore) SaveWantedItems(db *gorm.DB, items []SubscriptionWantedItem) error {
	if len(items) == 0 {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for i := range items {
			if items[i].ID == 0 {
				if err := tx.Create(&items[i]).Error; err != nil {
					return err
				}
			} else {
				if err := tx.Save(&items[i]).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// ClaimWantedItems atomically claims wanted items whose status is in allowedStatuses,
// preventing passive and active schedulers from double-dispatching the same unit.
func (s *SubscriptionStore) ClaimWantedItems(db *gorm.DB, ids []uint, allowedStatuses []string, nextStatus string) ([]uint, error) {
	if len(ids) == 0 || len(allowedStatuses) == 0 {
		return nil, nil
	}
	var claimed []uint
	const chunkSize = 200
	err := RetryTransactionOnBusy(contextFromDB(db), db, func(tx *gorm.DB) error {
		claimed = claimed[:0]
		now := time.Now().UTC()
		for start := 0; start < len(ids); start += chunkSize {
			end := start + chunkSize
			if end > len(ids) {
				end = len(ids)
			}
			chunk := ids[start:end]
			var eligible []uint
			if err := tx.Model(&SubscriptionWantedItem{}).
				Where("id IN ? AND in_scope = ? AND status IN ?", chunk, true, allowedStatuses).
				Pluck("id", &eligible).Error; err != nil {
				return err
			}
			if len(eligible) == 0 {
				continue
			}
			if err := tx.Model(&SubscriptionWantedItem{}).
				Where("id IN ? AND in_scope = ? AND status IN ?", eligible, true, allowedStatuses).
				Updates(map[string]any{
					"status":     nextStatus,
					"updated_at": now,
				}).Error; err != nil {
				return err
			}
			claimed = append(claimed, eligible...)
		}
		return nil
	})
	return claimed, err
}

// ---- Candidates ----

var compactKeywordReplacer = strings.NewReplacer(".", "", "_", "", "-", "", ":", "", "：", "", "/", "", " ", "", "\t", "")

var (
	genericChineseSeasonRE = regexp.MustCompile(`^第[0-9一二三四五六七八九十百零两]+季$`)
	genericEnglishSeasonRE = regexp.MustCompile(`^(?:season|s)\d+$`)
)

// IsGenericSeasonKeyword 判断标题关键词是否为不含片名的纯季名（如「第1季」「Season 1」「特别篇」）。
// 这类词不能作为全局候选池 LIKE 检索条件，否则会命中大量无关资源并造成慢查询。
func IsGenericSeasonKeyword(raw string) bool {
	kw := compactCandidateSQLKeyword(raw)
	if kw == "" {
		return true
	}
	switch kw {
	case "special", "specials", "特别篇", "番外", "番外篇", "剧场版", "ova", "oad":
		return true
	}
	return genericChineseSeasonRE.MatchString(kw) || genericEnglishSeasonRE.MatchString(kw)
}

func buildCandidateCompactSearchText(title, subtitle string) string {
	t := compactCandidateSQLKeyword(title)
	sub := compactCandidateSQLKeyword(subtitle)
	if sub == "" {
		return t
	}
	if t == "" {
		return sub
	}
	return t + "\n" + sub
}

func normalizeCandidateForWrite(c *ResourceCandidate) {
	if c.IMDbID != "" {
		c.IMDbID = strings.ToLower(strings.TrimSpace(c.IMDbID))
	}
	if c.InfoHash != "" {
		c.InfoHash = strings.ToLower(strings.TrimSpace(c.InfoHash))
	}
	c.CompactSearchText = buildCandidateCompactSearchText(c.Title, c.Subtitle)
}

func mergeCandidateWithExisting(c *ResourceCandidate, existing *ResourceCandidate, now time.Time) {
	c.ID = existing.ID
	c.CreatedAt = existing.CreatedAt
	// Preserve first observation time so release prediction never leaks future info.
	c.ObservedAt = existing.ObservedAt
	// Preserve previously hydrated metadata (e.g. from detail-page verification) when a later RSS poll lacks it.
	if c.DownloadFactor == nil && existing.DownloadFactor != nil {
		c.DownloadFactor = existing.DownloadFactor
	}
	if c.HitAndRun == nil && existing.HitAndRun != nil {
		c.HitAndRun = existing.HitAndRun
	}
	if c.Seeders == nil && existing.Seeders != nil {
		c.Seeders = existing.Seeders
	}
	if c.Leechers == nil && existing.Leechers != nil {
		c.Leechers = existing.Leechers
	}
	if c.DetailURL == "" && existing.DetailURL != "" {
		c.DetailURL = existing.DetailURL
	}
	if c.IMDbID == "" && existing.IMDbID != "" {
		c.IMDbID = existing.IMDbID
	}
	if c.DoubanID == "" && existing.DoubanID != "" {
		c.DoubanID = existing.DoubanID
	}
	// Preserve previously unlocked share/offline links when a subsequent search omits DownloadURL.
	if c.DownloadURL == "" && existing.DownloadURL != "" {
		c.DownloadURL = existing.DownloadURL
		if c.ReceiveCode == "" {
			c.ReceiveCode = existing.ReceiveCode
		}
		if c.ED2K == "" {
			c.ED2K = existing.ED2K
		}
		c.RequiresUnlock = false
		c.UnlockCost = 0
	}
	if c.LastSeenAt.IsZero() {
		c.LastSeenAt = now
	}
	normalizeCandidateForWrite(c)
}

func (s *SubscriptionStore) UpsertCandidate(db *gorm.DB, c *ResourceCandidate) (*ResourceCandidate, error) {
	normalizeCandidateForWrite(c)
	var existing ResourceCandidate
	err := db.Where("fingerprint = ?", c.Fingerprint).First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if c.ObservedAt.IsZero() {
			c.ObservedAt = time.Now().UTC()
		}
		if c.LastSeenAt.IsZero() {
			c.LastSeenAt = c.ObservedAt
		}
		if err := db.Create(c).Error; err != nil {
			return nil, err
		}
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	mergeCandidateWithExisting(c, &existing, time.Now().UTC())
	if err := db.Save(c).Error; err != nil {
		return nil, err
	}
	return c, nil
}

// UpsertCandidatesBatch 批量预加载既有指纹并在单个事务内写入新候选与更新既有候选，
// 消除 RSS 轮询和主动搜索逐条 SELECT + autocommit 写入产生的写锁抖动。
func (s *SubscriptionStore) UpsertCandidatesBatch(db *gorm.DB, items []*ResourceCandidate) ([]*ResourceCandidate, error) {
	if len(items) == 0 {
		return nil, nil
	}
	now := time.Now().UTC()
	// 批内按 fingerprint 去重，保留最后一条并合并必要字段。
	order := make([]string, 0, len(items))
	byFP := make(map[string]*ResourceCandidate, len(items))
	for _, raw := range items {
		if raw == nil || raw.Fingerprint == "" {
			continue
		}
		c := *raw
		if c.ObservedAt.IsZero() {
			c.ObservedAt = now
		}
		if c.LastSeenAt.IsZero() {
			c.LastSeenAt = c.ObservedAt
		}
		normalizeCandidateForWrite(&c)
		if prev, ok := byFP[c.Fingerprint]; ok {
			mergeCandidateWithExisting(&c, prev, now)
			byFP[c.Fingerprint] = &c
		} else {
			order = append(order, c.Fingerprint)
			byFP[c.Fingerprint] = &c
		}
	}
	if len(order) == 0 {
		return nil, nil
	}

	// 事务内分片预加载并合并，避免并发 TOCTOU 唯一键冲突及 SQLITE_BUSY 重试时残留脏 ID。
	var finalByFP map[string]*ResourceCandidate
	const chunkSize = 200
	err := RetryTransactionOnBusy(contextFromDB(db), db, func(tx *gorm.DB) error {
		existingMap := make(map[string]ResourceCandidate, len(order))
		for start := 0; start < len(order); start += chunkSize {
			end := start + chunkSize
			if end > len(order) {
				end = len(order)
			}
			var rows []ResourceCandidate
			if err := tx.Where("fingerprint IN ?", order[start:end]).Find(&rows).Error; err != nil {
				return err
			}
			for _, r := range rows {
				existingMap[r.Fingerprint] = r
			}
		}

		attemptByFP := make(map[string]*ResourceCandidate, len(order))
		toInsert := make([]*ResourceCandidate, 0, len(order))
		toUpdate := make([]*ResourceCandidate, 0, len(existingMap))
		for _, fp := range order {
			cp := *byFP[fp]
			cp.ID = 0
			if ex, ok := existingMap[fp]; ok {
				mergeCandidateWithExisting(&cp, &ex, now)
				toUpdate = append(toUpdate, &cp)
			} else {
				toInsert = append(toInsert, &cp)
			}
			attemptByFP[fp] = &cp
		}

		if len(toInsert) > 0 {
			if err := tx.CreateInBatches(toInsert, 100).Error; err != nil {
				return err
			}
		}
		for _, c := range toUpdate {
			if err := tx.Save(c).Error; err != nil {
				return err
			}
		}
		finalByFP = attemptByFP
		return nil
	})
	if err != nil {
		return nil, err
	}

	out := make([]*ResourceCandidate, 0, len(order))
	for _, fp := range order {
		out = append(out, finalByFP[fp])
	}
	return out, nil
}

func (s *SubscriptionStore) ListCandidates(db *gorm.DB, query string, sourceKind string, tmdbID int, limit int) ([]ResourceCandidate, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var items []ResourceCandidate
	q := db.Model(&ResourceCandidate{})
	if k := strings.TrimSpace(sourceKind); k != "" && k != "all" {
		q = q.Where("source_kind = ?", k)
	}
	if tmdbID > 0 {
		q = q.Where("tmdb_id = ?", tmdbID)
	}
	if kw := strings.TrimSpace(query); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("title LIKE ? OR subtitle LIKE ? OR provider LIKE ?", like, like, like)
	}
	err := q.Order("last_seen_at DESC, id DESC").Limit(limit).Find(&items).Error
	return items, err
}

// ---- Activities (with 24h folding & automatic last_activity_at advancement) ----

const activityFoldWindow = 24 * time.Hour

func (s *SubscriptionStore) RecordActivity(db *gorm.DB, act *SubscriptionActivity) error {
	return db.Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		if act.RepeatCount <= 0 {
			act.RepeatCount = 1
		}
		if act.DedupeKey != "" {
			var existing SubscriptionActivity
			cutoff := now.Add(-activityFoldWindow)
			err := tx.Where("subscription_id = ? AND dedupe_key = ? AND updated_at >= ?", act.SubscriptionID, act.DedupeKey, cutoff).
				Order("updated_at DESC").First(&existing).Error
			if err == nil {
				existing.RepeatCount++
				existing.Summary = act.Summary
				if act.DetailsJSON != "" {
					existing.DetailsJSON = act.DetailsJSON
				}
				existing.UpdatedAt = now
				if err := tx.Save(&existing).Error; err != nil {
					return err
				}
				act.ID = existing.ID
				act.RepeatCount = existing.RepeatCount
				return tx.Model(&Subscription{}).Where("id = ?", act.SubscriptionID).
					Update("last_activity_at", now).Error
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
		}

		act.CreatedAt = now
		act.UpdatedAt = now
		if err := tx.Create(act).Error; err != nil {
			return err
		}
		return tx.Model(&Subscription{}).Where("id = ?", act.SubscriptionID).
			Update("last_activity_at", now).Error
	})
}

func (s *SubscriptionStore) ListActivities(db *gorm.DB, subscriptionID uint, limit, offset int) ([]SubscriptionActivity, int64, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	var total int64
	q := db.Model(&SubscriptionActivity{}).Where("subscription_id = ?", subscriptionID)
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var items []SubscriptionActivity
	err := q.Order("updated_at DESC, id DESC").Limit(limit).Offset(offset).Find(&items).Error
	return items, total, err
}

// ---- Notices ----

func (s *SubscriptionStore) ListActiveNotices(db *gorm.DB, scopePrefix string) ([]SubscriptionNotice, error) {
	var items []SubscriptionNotice
	q := db.Where("status = ?", NoticeStatusActive)
	if scopePrefix != "" {
		q = q.Where("scope LIKE ?", scopePrefix+"%")
	}
	err := q.Order("updated_at DESC").Find(&items).Error
	return items, err
}

func (s *SubscriptionStore) UpsertNotice(db *gorm.DB, notice *SubscriptionNotice) error {
	now := time.Now().UTC()
	notice.UpdatedAt = now
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "dedupe_key"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"scope", "severity", "status", "target_id", "payload_json", "updated_at",
		}),
	}).Create(notice).Error
}

// ---- Attempts & Scheduling Queries ----

func (s *SubscriptionStore) CreateAttempt(db *gorm.DB, att *SubscriptionAttempt) error {
	if att.InfoHash != "" {
		att.InfoHash = strings.ToLower(strings.TrimSpace(att.InfoHash))
	}
	return db.Create(att).Error
}

func (s *SubscriptionStore) SaveAttempt(db *gorm.DB, att *SubscriptionAttempt) error {
	if att.InfoHash != "" {
		att.InfoHash = strings.ToLower(strings.TrimSpace(att.InfoHash))
	}
	return db.Save(att).Error
}

func (s *SubscriptionStore) GetAttempt(db *gorm.DB, id uint) (*SubscriptionAttempt, error) {
	var att SubscriptionAttempt
	if err := db.First(&att, id).Error; err != nil {
		return nil, err
	}
	return &att, nil
}

func (s *SubscriptionStore) ListAttemptsBySubscription(db *gorm.DB, subscriptionID uint, limit int) ([]SubscriptionAttempt, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var items []SubscriptionAttempt
	err := db.Where("subscription_id = ?", subscriptionID).
		Order("created_at DESC, id DESC").Limit(limit).Find(&items).Error
	return items, err
}

func (s *SubscriptionStore) ListActiveAttemptsByMethod(db *gorm.DB, deliveryMethod string) ([]SubscriptionAttempt, error) {
	var items []SubscriptionAttempt
	q := db.Where("status IN ?", []string{AttemptStatusSubmitting, AttemptStatusActive})
	if deliveryMethod != "" {
		q = q.Where("delivery_method = ?", deliveryMethod)
	}
	err := q.Order("created_at ASC").Find(&items).Error
	return items, err
}

func (s *SubscriptionStore) ListAttemptsByStatuses(db *gorm.DB, deliveryMethod string, statuses []string) ([]SubscriptionAttempt, error) {
	if len(statuses) == 0 {
		return nil, nil
	}
	var items []SubscriptionAttempt
	q := db.Where("status IN ?", statuses)
	if deliveryMethod != "" {
		q = q.Where("delivery_method = ?", deliveryMethod)
	}
	err := q.Order("created_at ASC").Find(&items).Error
	return items, err
}

func (s *SubscriptionStore) FindOwnedPackAttempt(db *gorm.DB, subscriptionID uint, infoHash string) (*SubscriptionAttempt, error) {
	hash := strings.ToLower(strings.TrimSpace(infoHash))
	if hash == "" {
		return nil, gorm.ErrRecordNotFound
	}
	var att SubscriptionAttempt
	err := db.Where(
		"subscription_id = ? AND delivery_method = ? AND owned_by_hexgate = ? AND info_hash IN ? AND status IN ?",
		subscriptionID,
		"pt_upload",
		true,
		[]string{hash, strings.ToUpper(hash)},
		[]string{AttemptStatusActive, AttemptStatusCompleted, AttemptStatusImported, AttemptStatusRetained, AttemptStatusCleanupPending},
	).Order("id DESC").First(&att).Error
	if err != nil {
		return nil, err
	}
	return &att, nil
}

// FindActiveAttemptByHash finds any in-flight or active PT attempt for the same subscription and info_hash
// regardless of owned_by_hexgate, preventing duplicate submissions and redundant attempts.
func (s *SubscriptionStore) FindActiveAttemptByHash(db *gorm.DB, subscriptionID uint, infoHash string) (*SubscriptionAttempt, error) {
	hash := strings.ToLower(strings.TrimSpace(infoHash))
	if hash == "" {
		return nil, gorm.ErrRecordNotFound
	}
	var att SubscriptionAttempt
	err := db.Where(
		"subscription_id = ? AND delivery_method = ? AND info_hash IN ? AND status IN ?",
		subscriptionID,
		"pt_upload",
		[]string{hash, strings.ToUpper(hash)},
		[]string{AttemptStatusSubmitting, AttemptStatusActive, AttemptStatusTrial, AttemptStatusReplacementPending, AttemptStatusUploading},
	).Order("id DESC").First(&att).Error
	if err != nil {
		return nil, err
	}
	return &att, nil
}

func (s *SubscriptionStore) ResolveNoticeByDedupeKey(db *gorm.DB, dedupeKey string) error {
	if strings.TrimSpace(dedupeKey) == "" {
		return nil
	}
	return db.Model(&SubscriptionNotice{}).
		Where("dedupe_key = ? AND status = ?", dedupeKey, NoticeStatusActive).
		Updates(map[string]any{
			"status":     NoticeStatusResolved,
			"updated_at": time.Now().UTC(),
		}).Error
}

func (s *SubscriptionStore) IsCandidateBlacklisted(db *gorm.DB, subscriptionID uint, fingerprint string) (bool, error) {
	if fingerprint == "" {
		return false, nil
	}
	var count int64
	err := db.Model(&SubscriptionAttempt{}).
		Where("subscription_id = ? AND candidate_fingerprint = ? AND blacklisted = ?", subscriptionID, fingerprint, true).
		Count(&count).Error
	return count > 0, err
}

// ListBlacklistedFingerprints 一次性加载某订阅的全部黑名单候选指纹，消除候选循环中的 N+1 查询。
func (s *SubscriptionStore) ListBlacklistedFingerprints(db *gorm.DB, subscriptionID uint) (map[string]struct{}, error) {
	out := make(map[string]struct{})
	if db == nil || subscriptionID == 0 {
		return out, nil
	}
	var fps []string
	if err := db.Model(&SubscriptionAttempt{}).
		Where("subscription_id = ? AND blacklisted = ? AND candidate_fingerprint <> ''", subscriptionID, true).
		Distinct().
		Pluck("candidate_fingerprint", &fps).Error; err != nil {
		return nil, err
	}
	for _, fp := range fps {
		if fp != "" {
			out[fp] = struct{}{}
		}
	}
	return out, nil
}

// ListDeliveredKeysForSubscription 一次性加载某订阅已提交/完成/待清理的指纹与小写 info_hash 集合，
// 避免分段补全评估循环对每个候选执行单独 COUNT(*)。
func (s *SubscriptionStore) ListDeliveredKeysForSubscription(db *gorm.DB, subscriptionID uint) (map[string]struct{}, map[string]struct{}, error) {
	fps := make(map[string]struct{})
	hashes := make(map[string]struct{})
	if db == nil || subscriptionID == 0 {
		return fps, hashes, nil
	}
	var rows []struct {
		CandidateFingerprint string `gorm:"column:candidate_fingerprint"`
		InfoHash             string `gorm:"column:info_hash"`
	}
	deliveredStatuses := []string{
		AttemptStatusSubmitting,
		AttemptStatusActive,
		AttemptStatusTrial,
		AttemptStatusReplacementPending,
		AttemptStatusUploading,
		AttemptStatusCompleted,
		AttemptStatusImported,
		AttemptStatusRetained,
		AttemptStatusCleanupPending,
	}
	if err := db.Model(&SubscriptionAttempt{}).
		Select("candidate_fingerprint, info_hash").
		Where("subscription_id = ? AND status IN ?", subscriptionID, deliveredStatuses).
		Scan(&rows).Error; err != nil {
		return nil, nil, err
	}
	for _, r := range rows {
		if fp := strings.TrimSpace(r.CandidateFingerprint); fp != "" {
			fps[fp] = struct{}{}
		}
		if h := strings.ToLower(strings.TrimSpace(r.InfoHash)); h != "" {
			hashes[h] = struct{}{}
		}
	}
	return fps, hashes, nil
}

func (s *SubscriptionStore) GetCandidateByID(db *gorm.DB, id uint) (*ResourceCandidate, error) {
	var c ResourceCandidate
	if err := db.First(&c, id).Error; err != nil {
		return nil, err
	}
	return &c, nil
}

type MediaCandidateFilter struct {
	TMDBID   int
	IMDbID   string
	DoubanID string
	Titles   []string
	Now      time.Time
}

func compactCandidateSQLKeyword(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	return compactKeywordReplacer.Replace(s)
}

func containsCJKRunes(s string) bool {
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF {
			return true
		}
	}
	return false
}

func escapeSQLLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func (s *SubscriptionStore) ListRecentCandidates(db *gorm.DB, limit int) ([]ResourceCandidate, error) {
	if limit <= 0 {
		limit = 500
	}
	if limit > 5000 {
		limit = 5000
	}
	var items []ResourceCandidate
	err := db.Order("last_seen_at DESC, id DESC").Limit(limit).Find(&items).Error
	return items, err
}

// ListCandidatesForMedia queries unexpired candidates matching the media's IDs or normalized titles/aliases
// across the entire candidate pool, merged with recent candidates so high-volume feeds never crowd out matches.
// ID 精确查询与关键词匹配分离执行，保证 TMDB/IMDb/Douban 命中 B-tree 索引；关键词优先匹配预计算的 compact_search_text 列，
// 避免对已入库行执行 14 层嵌套 REPLACE() 函数调用。
func (s *SubscriptionStore) ListCandidatesForMedia(db *gorm.DB, filter MediaCandidateFilter, limit int) ([]ResourceCandidate, error) {
	if limit <= 0 {
		limit = 1000
	}
	if limit > 5000 {
		limit = 5000
	}

	const recentSafetyLimit = 300
	base := func() *gorm.DB {
		q := db.Model(&ResourceCandidate{})
		if !filter.Now.IsZero() {
			q = q.Where("expires_at IS NULL OR expires_at > ?", filter.Now)
		}
		return q
	}

	tmdbCol := db.NamingStrategy.ColumnName("", "TMDBID")
	imdbCol := db.NamingStrategy.ColumnName("", "IMDbID")
	doubanCol := db.NamingStrategy.ColumnName("", "DoubanID")

	seenID := make(map[uint]struct{}, limit)
	out := make([]ResourceCandidate, 0, min(limit, 256))
	appendUnique := func(rows []ResourceCandidate) {
		for _, c := range rows {
			if _, dup := seenID[c.ID]; dup {
				continue
			}
			seenID[c.ID] = struct{}{}
			out = append(out, c)
		}
	}

	hasFilter := false
	// 1. 分离执行可命中索引的外部 ID 精确查询（避免与 LIKE 合并在同一个 OR 里导致索引完全失效）。
	if filter.TMDBID > 0 {
		hasFilter = true
		var rows []ResourceCandidate
		if err := base().Where(tmdbCol+" = ?", filter.TMDBID).
			Order("last_seen_at DESC, id DESC").
			Limit(limit).
			Find(&rows).Error; err != nil {
			return nil, err
		}
		appendUnique(rows)
	}
	if imdb := strings.ToLower(strings.TrimSpace(filter.IMDbID)); imdb != "" {
		hasFilter = true
		var rows []ResourceCandidate
		if err := base().Where(imdbCol+" IN ?", []string{imdb, strings.ToUpper(imdb)}).
			Order("last_seen_at DESC, id DESC").
			Limit(limit).
			Find(&rows).Error; err != nil {
			return nil, err
		}
		appendUnique(rows)
	}
	if douban := strings.TrimSpace(filter.DoubanID); douban != "" {
		hasFilter = true
		var rows []ResourceCandidate
		if err := base().Where(doubanCol+" = ?", douban).
			Order("last_seen_at DESC, id DESC").
			Limit(limit).
			Find(&rows).Error; err != nil {
			return nil, err
		}
		appendUnique(rows)
	}

	// 2. 标题关键词查询：已写入 compact_search_text 的行直接单列 LIKE；仅在存在历史未填充行时回退 REPLACE()。
	const compactTitleExpr = "REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(LOWER(title), '.', ''), '_', ''), '-', ''), ':', ''), '：', ''), '/', ''), ' ', '')"
	const compactSubExpr = "REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(LOWER(subtitle), '.', ''), '_', ''), '-', ''), ':', ''), '：', ''), '/', ''), ' ', '')"
	seenKW := map[string]struct{}{}
	var compactConds []string
	var compactArgs []any
	var legacyConds []string
	var legacyArgs []any
	for _, rawTitle := range filter.Titles {
		kw := compactCandidateSQLKeyword(rawTitle)
		if kw == "" || IsGenericSeasonKeyword(kw) {
			continue
		}
		runeLen := len([]rune(kw))
		if containsCJKRunes(kw) {
			if runeLen < 2 {
				continue
			}
		} else if runeLen < 4 {
			continue
		}
		if _, dup := seenKW[kw]; dup {
			continue
		}
		seenKW[kw] = struct{}{}
		pattern := "%" + escapeSQLLike(kw) + "%"
		compactConds = append(compactConds, `compact_search_text LIKE ? ESCAPE '\'`)
		compactArgs = append(compactArgs, pattern)
		legacyConds = append(legacyConds, compactTitleExpr+` LIKE ? ESCAPE '\'`, compactSubExpr+` LIKE ? ESCAPE '\'`)
		legacyArgs = append(legacyArgs, pattern, pattern)
	}

	if len(compactConds) > 0 {
		hasFilter = true
		var legacyProbe int
		hasLegacyEmpty := db.Raw("SELECT 1 FROM resource_candidates WHERE compact_search_text = '' LIMIT 1").Scan(&legacyProbe).Error == nil && legacyProbe == 1

		var whereSQL string
		var allArgs []any
		if hasLegacyEmpty {
			whereSQL = "((compact_search_text <> '' AND (" + strings.Join(compactConds, " OR ") + ")) OR (compact_search_text = '' AND (" + strings.Join(legacyConds, " OR ") + ")))"
			allArgs = make([]any, 0, len(compactArgs)+len(legacyArgs))
			allArgs = append(allArgs, compactArgs...)
			allArgs = append(allArgs, legacyArgs...)
		} else {
			whereSQL = "(" + strings.Join(compactConds, " OR ") + ")"
			allArgs = compactArgs
		}
		var rows []ResourceCandidate
		if err := base().Where(whereSQL, allArgs...).
			Order("last_seen_at DESC, id DESC").
			Limit(limit).
			Find(&rows).Error; err != nil {
			return nil, err
		}
		appendUnique(rows)
	}

	// 3. 近期安全池（利用 idx_candidates_last_seen 索引顺序扫描前 300 条，无 filesort）。
	var recent []ResourceCandidate
	recentCap := recentSafetyLimit
	if !hasFilter {
		recentCap = limit
	}
	if err := base().Order("last_seen_at DESC, id DESC").Limit(recentCap).Find(&recent).Error; err != nil {
		if len(out) > 0 {
			return out, nil
		}
		return nil, err
	}
	appendUnique(recent)
	return out, nil
}

func (s *SubscriptionStore) ListWantedByStatus(db *gorm.DB, status string, limit int) ([]SubscriptionWantedItem, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	var items []SubscriptionWantedItem
	err := db.Where("in_scope = ? AND status = ?", true, status).
		Order("updated_at ASC, id ASC").Limit(limit).Find(&items).Error
	return items, err
}

func (s *SubscriptionStore) ListUpgradeEnabledSubscriptions(db *gorm.DB) ([]Subscription, error) {
	var subs []Subscription
	err := db.Where("upgrade_enabled = ? AND status IN ?", true, []string{SubscriptionStatusActive, SubscriptionStatusCompleted}).
		Order("last_activity_at DESC, id DESC").Find(&subs).Error
	return subs, err
}

// ListDueSubscriptionIDs returns active subscription IDs having at least one in-scope
// wanted/waiting/awaiting_subtitles item whose next_search_at is due.
func (s *SubscriptionStore) ListDueSubscriptionIDs(db *gorm.DB, now time.Time, limit int) ([]uint, error) {
	if limit <= 0 {
		limit = 3
	}
	var ids []uint
	err := db.Table("subscription_wanted_items AS w").
		Select("DISTINCT w.subscription_id").
		Joins("JOIN subscriptions AS s ON s.id = w.subscription_id").
		Where("s.status = ? AND w.in_scope = ? AND w.status IN ? AND (w.next_search_at IS NULL OR w.next_search_at <= ?)",
			SubscriptionStatusActive,
			true,
			[]string{WantedStatusWanted, WantedStatusWaiting, WantedStatusAwaitingSubtitles},
			now,
		).
		Order("s.last_activity_at ASC, w.subscription_id ASC").
		Limit(limit).
		Pluck("w.subscription_id", &ids).Error
	return ids, err
}
