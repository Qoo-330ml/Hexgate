package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	neturl "net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type bigPackageQuery struct {
	Q             string
	Sort          string
	UnlockState   string
	MinCost       int
	MaxCost       int
	MinSizeGB     float64
	MaxSizeGB     float64
	PublishedDays int
	Page          int
	Size          int
}

type portalBigPackageListItem struct {
	HasChnSub     flexBool       `json:"has_chn_sub"`
	HasUserShares flexBool       `json:"has_user_shares"`
	IsUnlocked    flexBool       `json:"is_unlocked"`
	MaxSizeBytes  flexInt64      `json:"max_size_bytes"`
	MaxSizeHuman  flexString     `json:"max_size_human"`
	MinUnlockCost flexInt        `json:"min_unlock_cost"`
	ShareCount    flexInt        `json:"share_count"`
	Resource      portalResource `json:"resource"`
}

type portalBigPackageListResponse struct {
	Code  flexString                 `json:"code"`
	Msg   flexString                 `json:"msg"`
	Total flexInt                    `json:"total"`
	Page  flexInt                    `json:"page"`
	Size  flexInt                    `json:"size"`
	Items []portalBigPackageListItem `json:"items"`
}

type collectionQuery struct {
	Q           string
	Sort        string
	MinItems    int
	MaxItems    int
	UpdatedDays int
	Page        int
	Size        int
}

type portalCollection struct {
	ID            flexInt64  `json:"id"`
	OwnerID       flexInt64  `json:"owner_id"`
	Title         flexString `json:"title"`
	Description   flexString `json:"description"`
	CoverURL      flexString `json:"cover_url"`
	BackdropURL   flexString `json:"backdrop_url"`
	IsPublic      flexBool   `json:"is_public"`
	ItemCount     flexInt    `json:"item_count"`
	UnlockCount   flexInt    `json:"unlock_count"`
	FollowerCount flexInt    `json:"follower_count"`
	CreatedAt     flexString `json:"created_at"`
	UpdatedAt     flexString `json:"updated_at"`
	OwnerNickname flexString `json:"owner_nickname"`
	OwnerAvatar   flexString `json:"owner_avatar"`
}

type portalCollectionListResponse struct {
	Code  flexString         `json:"code"`
	Msg   flexString         `json:"msg"`
	Total flexInt            `json:"total"`
	Page  flexInt            `json:"page"`
	Size  flexInt            `json:"size"`
	Items []portalCollection `json:"items"`
}

type portalCollectionDetailResponse struct {
	Code       flexString        `json:"code"`
	Msg        flexString        `json:"msg"`
	Collection *portalCollection `json:"collection"`
}

type portalCollectionItem struct {
	ItemID             flexInt64        `json:"item_id"`
	Position           flexInt          `json:"position"`
	ResourceID         flexInt64        `json:"resource_id"`
	TMDBID             flexInt          `json:"tmdb_id"`
	MediaType          flexString       `json:"media_type"`
	ResourceTitle      flexString       `json:"resource_title"`
	ResourceYear       flexInt          `json:"resource_year"`
	ResourcePoster     flexString       `json:"resource_poster"`
	ResourceBackdrop   flexString       `json:"resource_backdrop"`
	ResourceOverview   flexString       `json:"resource_overview"`
	Season             flexInt          `json:"season"`
	Seasons            flexIntSlice     `json:"seasons"`
	SeasonsCSV         flexString       `json:"seasons_csv"`
	Episodes           flexIntSlice     `json:"episodes"`
	EpisodeCount       flexInt          `json:"episode_count"`
	TotalEpisodeCount  flexInt          `json:"total_episode_count"`
	ShareID            flexInt64        `json:"share_id"`
	ShareKind          flexString       `json:"share_kind"`
	OfflineType        flexString       `json:"offline_type"`
	OfflineTitle       flexString       `json:"offline_title"`
	FileName           flexString       `json:"file_name"`
	FileExtension      flexString       `json:"file_extension"`
	FileList           flexFileList     `json:"file_list"`
	TitleOverride      flexString       `json:"title_override"`
	SizeBytes          flexInt64        `json:"size_bytes"`
	SizeHuman          flexString       `json:"size_human"`
	HasChineseSubtitle flexBool         `json:"has_chinese_subtitle"`
	SubtitleLabel      flexString       `json:"subtitle_label"`
	TagDecoded         portalTagDecoded `json:"tag_decoded"`
	UnlockCost         flexInt          `json:"unlock_cost"`
	IsUnlocked         flexBool         `json:"is_unlocked"`
	Status             flexString       `json:"status"`
	Note               flexString       `json:"note"`
	URL115             flexString       `json:"url_115"`
	URL                flexString       `json:"url"`
	ShareCode          flexString       `json:"share_code"`
	ReceiveCode        flexString       `json:"receive_code"`
}

type portalCollectionItemsResponse struct {
	Code  flexString             `json:"code"`
	Msg   flexString             `json:"msg"`
	Items []portalCollectionItem `json:"items"`
}

func (c *dian115Client) ListBigPackages(ctx context.Context, q bigPackageQuery) (*portalBigPackageListResponse, error) {
	vals := neturl.Values{}
	vals.Set("kind", "big_package")
	if s := strings.TrimSpace(q.Q); s != "" {
		vals.Set("q", s)
	}
	sortKey := strings.TrimSpace(q.Sort)
	if sortKey == "" {
		sortKey = "new"
	}
	vals.Set("sort", sortKey)
	if us := strings.TrimSpace(q.UnlockState); us == "unlocked" || us == "locked" {
		vals.Set("unlock_state", us)
	}
	if q.MinCost > 0 {
		vals.Set("min_cost", strconv.Itoa(q.MinCost))
	}
	if q.MaxCost > 0 {
		vals.Set("max_cost", strconv.Itoa(q.MaxCost))
	}
	if q.MinSizeGB > 0 {
		vals.Set("min_size_gb", strconv.FormatFloat(q.MinSizeGB, 'f', -1, 64))
	}
	if q.MaxSizeGB > 0 {
		vals.Set("max_size_gb", strconv.FormatFloat(q.MaxSizeGB, 'f', -1, 64))
	}
	if q.PublishedDays > 0 {
		vals.Set("published_days", strconv.Itoa(q.PublishedDays))
	}
	page := q.Page
	if page <= 0 {
		page = 1
	}
	size := q.Size
	if size <= 0 {
		size = 16
	}
	if size > 50 {
		size = 50
	}
	vals.Set("page", strconv.Itoa(page))
	vals.Set("size", strconv.Itoa(size))

	path := "/api/portal/resources?" + vals.Encode()
	status, body, _, err := c.signedRequestRaw(ctx, http.MethodGet, path, "/big-packages", nil, true)
	if err != nil {
		return nil, err
	}
	var out portalBigPackageListResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析颠影大包列表失败: %v", err)
	}
	codeStr := strings.TrimSpace(string(out.Code))
	if status < 200 || status >= 300 || (codeStr != "" && !strings.EqualFold(codeStr, "ok")) {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "获取颠影大包列表失败 (HTTP %d): %s", status, firstNonEmpty(string(out.Msg), codeStr))
	}
	return &out, nil
}

func (c *dian115Client) ListCollections(ctx context.Context, q collectionQuery) (*portalCollectionListResponse, error) {
	vals := neturl.Values{}
	if s := strings.TrimSpace(q.Q); s != "" {
		vals.Set("q", s)
	}
	sortKey := strings.TrimSpace(q.Sort)
	if sortKey == "" {
		sortKey = "updated"
	}
	vals.Set("sort", sortKey)
	if q.MinItems > 0 {
		vals.Set("min_items", strconv.Itoa(q.MinItems))
	}
	if q.MaxItems > 0 {
		vals.Set("max_items", strconv.Itoa(q.MaxItems))
	}
	if q.UpdatedDays > 0 {
		vals.Set("updated_days", strconv.Itoa(q.UpdatedDays))
	}
	page := q.Page
	if page <= 0 {
		page = 1
	}
	size := q.Size
	if size <= 0 {
		size = 30
	}
	if size > 60 {
		size = 60
	}
	vals.Set("page", strconv.Itoa(page))
	vals.Set("size", strconv.Itoa(size))

	path := "/api/portal/collections?" + vals.Encode()
	status, body, _, err := c.signedRequestRaw(ctx, http.MethodGet, path, "/collections", nil, true)
	if err != nil {
		return nil, err
	}
	var out portalCollectionListResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析颠影片单列表失败: %v", err)
	}
	codeStr := strings.TrimSpace(string(out.Code))
	if status < 200 || status >= 300 || (codeStr != "" && !strings.EqualFold(codeStr, "ok")) {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "获取颠影片单列表失败 (HTTP %d): %s", status, firstNonEmpty(string(out.Msg), codeStr))
	}
	return &out, nil
}

func (c *dian115Client) GetCollection(ctx context.Context, collectionID int64) (*portalCollection, error) {
	if collectionID <= 0 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "无效的片单 ID")
	}
	path := fmt.Sprintf("/api/portal/collections/%d", collectionID)
	referer := fmt.Sprintf("/collections/%d", collectionID)
	status, body, _, err := c.signedRequestRaw(ctx, http.MethodGet, path, referer, nil, true)
	if err != nil {
		return nil, err
	}
	var out portalCollectionDetailResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析颠影片单详情失败: %v", err)
	}
	codeStr := strings.TrimSpace(string(out.Code))
	if status < 200 || status >= 300 || (codeStr != "" && !strings.EqualFold(codeStr, "ok")) || out.Collection == nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "获取颠影片单详情失败 (HTTP %d): %s", status, firstNonEmpty(string(out.Msg), codeStr))
	}
	return out.Collection, nil
}

func (c *dian115Client) GetCollectionItems(ctx context.Context, collectionID int64) ([]portalCollectionItem, error) {
	if collectionID <= 0 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "无效的片单 ID")
	}
	path := fmt.Sprintf("/api/portal/collections/%d/items", collectionID)
	referer := fmt.Sprintf("/collections/%d", collectionID)
	status, body, _, err := c.signedRequestRaw(ctx, http.MethodGet, path, referer, nil, true)
	if err != nil {
		return nil, err
	}
	var out portalCollectionItemsResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "解析颠影片单条目失败: %v", err)
	}
	codeStr := strings.TrimSpace(string(out.Code))
	if status < 200 || status >= 300 || (codeStr != "" && !strings.EqualFold(codeStr, "ok")) {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "获取颠影片单条目失败 (HTTP %d): %s", status, firstNonEmpty(string(out.Msg), codeStr))
	}
	return out.Items, nil
}

func applyCostRangePreset(q *bigPackageQuery, preset string) {
	switch strings.TrimSpace(preset) {
	case "40-99":
		q.MinCost, q.MaxCost = 40, 99
	case "100-199":
		q.MinCost, q.MaxCost = 100, 199
	case "200-300":
		q.MinCost, q.MaxCost = 200, 300
	case "300+":
		q.MinCost, q.MaxCost = 300, 0
	}
}

func applySizeRangePreset(q *bigPackageQuery, preset string) {
	switch strings.TrimSpace(preset) {
	case "0-100":
		q.MinSizeGB, q.MaxSizeGB = 0, 99.999
	case "100-500":
		q.MinSizeGB, q.MaxSizeGB = 100, 499.999
	case "500-1024":
		q.MinSizeGB, q.MaxSizeGB = 500, 1023.999
	case "1024+":
		q.MinSizeGB, q.MaxSizeGB = 1024, 0
	}
}

func applyItemsRangePreset(q *collectionQuery, preset string) {
	switch strings.TrimSpace(preset) {
	case "1-9":
		q.MinItems, q.MaxItems = 1, 9
	case "10-29":
		q.MinItems, q.MaxItems = 10, 29
	case "30+":
		q.MinItems, q.MaxItems = 30, 0
	}
}

func (i *dian115Instance) handleEntitlementsAction(ctx context.Context, params map[string]any) (*vfsplugin.ActionResponse, error) {
	accounts, selErr := i.selectAccounts(params)
	if selErr != nil {
		return nil, selErr
	}
	force := extraBoolDefault(params, "force", false)
	now := i.client.now()

	totalPoints := 0
	totalUnlockRemaining := 0
	totalUnlockLimit := 0
	totalUnlockUsed := 0
	hasUnlimitedUnlock := false
	totalBigPkgRemaining := 0
	totalBigPkgLimit := 0
	totalBigPkgUsed := 0
	hasUnlimitedBigPkg := false
	okCount := 0
	var firstErr error
	accountData := make([]map[string]any, 0, len(accounts))

	for _, acc := range accounts {
		item := map[string]any{
			"account_key":      acc.Key,
			"account_label":    acc.Label,
			"email":            acc.Email,
			"is_primary":       acc.IsPrimary,
			"auth_mode":        acc.Client.authModeLabel(),
			"in_risk_cooldown": acc.Client.inRiskCooldown(now),
			"today_unlocks":    i.store.AccountTodayUnlocks(acc.Key, now),
		}
		if pts, hasPts := acc.Client.getLastKnownPoints(); hasPts {
			item["points"] = pts
		}
		me, meErr := acc.Client.GetMe(ctx)
		if meErr == nil && me != nil {
			item["points"] = me.User.Points
			item["vip"] = me.User.VIP
			item["nickname"] = firstNonEmpty(me.User.Nickname, me.User.Username)
			totalPoints += me.User.Points
		}
		ent, entErr := acc.Client.GetEntitlements(ctx, force)
		if entErr != nil {
			item["entitlements_error"] = entErr.Error()
			if meErr != nil {
				item["ok"] = false
				item["error"] = entErr.Error()
				if firstErr == nil {
					firstErr = entErr
				}
				accountData = append(accountData, item)
				continue
			}
			// Account itself is reachable even if entitlements endpoint failed.
			item["ok"] = true
			okCount++
			accountData = append(accountData, item)
			continue
		}
		okCount++
		item["ok"] = true
		item["entitlements"] = ent.toMap()
		if ent.Benefits.UnlockDaily < 0 {
			hasUnlimitedUnlock = true
		} else {
			totalUnlockLimit += ent.Benefits.UnlockDaily
			if ent.Remaining.UnlockDaily > 0 {
				totalUnlockRemaining += ent.Remaining.UnlockDaily
			}
		}
		totalUnlockUsed += ent.Usage.Unlocks

		if ent.Benefits.BigPackageDaily < 0 {
			hasUnlimitedBigPkg = true
		} else {
			totalBigPkgLimit += ent.Benefits.BigPackageDaily
			if ent.Remaining.BigPackageDaily > 0 {
				totalBigPkgRemaining += ent.Remaining.BigPackageDaily
			}
		}
		totalBigPkgUsed += ent.Usage.BigPackageUnlocks
		accountData = append(accountData, item)
	}

	if okCount == 0 {
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "所有颠影账号额度查询失败")
	}

	unlockSummary := fmt.Sprintf("%d/%d", totalUnlockRemaining, totalUnlockLimit)
	if hasUnlimitedUnlock {
		unlockSummary = "不限"
	}
	bigPkgSummary := fmt.Sprintf("%d/%d", totalBigPkgRemaining, totalBigPkgLimit)
	if hasUnlimitedBigPkg {
		bigPkgSummary = "不限"
	}
	msg := fmt.Sprintf("%d/%d 个账号可用 · 积分 %d · 普通解锁剩余 %s · 大包剩余 %s",
		okCount, len(accounts), totalPoints, unlockSummary, bigPkgSummary)

	return &vfsplugin.ActionResponse{
		OK:      true,
		Message: msg,
		Data: map[string]any{
			"account_count":               len(accounts),
			"available_account_count":     okCount,
			"total_points":                totalPoints,
			"total_unlock_remaining":      totalUnlockRemaining,
			"total_unlock_limit":          totalUnlockLimit,
			"total_unlock_used":           totalUnlockUsed,
			"has_unlimited_unlock":        hasUnlimitedUnlock,
			"total_big_package_remaining": totalBigPkgRemaining,
			"total_big_package_limit":     totalBigPkgLimit,
			"total_big_package_used":      totalBigPkgUsed,
			"has_unlimited_big_package":   hasUnlimitedBigPkg,
			"daily_unlock_reserve":        i.dailyUnlockReserve,
			"today_spent_points":          i.store.TodaySpent(now),
			"daily_point_budget":          i.dailyPointBudget,
			"cached_unlocked_count":       i.store.UnlockedCount(),
			"accounts":                    accountData,
		},
	}, nil
}

func (i *dian115Instance) handleListBigPackagesAction(ctx context.Context, params map[string]any) (*vfsplugin.ActionResponse, error) {
	q := bigPackageQuery{
		Q:             extraString(params, "q"),
		Sort:          extraString(params, "sort"),
		UnlockState:   extraString(params, "unlock_state"),
		PublishedDays: extraInt(params, "published_days"),
		Page:          extraIntDefault(params, "page", 1),
		Size:          extraIntDefault(params, "size", 16),
	}
	applyCostRangePreset(&q, extraString(params, "cost_range"))
	applySizeRangePreset(&q, extraString(params, "size_range"))
	if v := extraInt(params, "min_cost"); v > 0 {
		q.MinCost = v
	}
	if v := extraInt(params, "max_cost"); v > 0 {
		q.MaxCost = v
	}
	if v := extraFloatDefault(params, "min_size_gb", 0); v > 0 {
		q.MinSizeGB = v
	}
	if v := extraFloatDefault(params, "max_size_gb", 0); v > 0 {
		q.MaxSizeGB = v
	}

	var (
		resp    *portalBigPackageListResponse
		lastErr error
	)
	for _, acc := range i.readClients(i.client.now()) {
		if acc == nil || acc.Client == nil {
			continue
		}
		r, err := acc.Client.ListBigPackages(ctx, q)
		if err == nil {
			resp = r
			lastErr = nil
			break
		}
		if lastErr == nil {
			lastErr = err
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	if resp == nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "未配置可用颠影账号")
	}

	items := make([]map[string]any, 0, len(resp.Items))
	for _, entry := range resp.Items {
		resID := int64(entry.Resource.ID)
		cost := int(entry.MinUnlockCost)
		if cost <= 0 {
			cost = int(entry.Resource.UnlockCost)
		}
		items = append(items, map[string]any{
			"resource_id":     resID,
			"resource_key":    resourceByIDKey(resID),
			"title":           strings.TrimSpace(string(entry.Resource.Title)),
			"description":     strings.TrimSpace(string(entry.Resource.Description)),
			"poster_url":      strings.TrimSpace(string(entry.Resource.PosterURL)),
			"backdrop_url":    strings.TrimSpace(string(entry.Resource.BackdropURL)),
			"min_unlock_cost": cost,
			"max_size_bytes":  int64(entry.MaxSizeBytes),
			"max_size_human":  strings.TrimSpace(string(entry.MaxSizeHuman)),
			"share_count":     int(entry.ShareCount),
			"has_chn_sub":     bool(entry.HasChnSub),
			"is_unlocked":     bool(entry.IsUnlocked),
			"unlock_count":    int(entry.Resource.UnlockCount),
			"view_count":      int(entry.Resource.ViewCount),
			"created_at":      strings.TrimSpace(string(entry.Resource.CreatedAt)),
			"updated_at":      strings.TrimSpace(string(entry.Resource.UpdatedAt)),
			"detail_url":      i.client.baseURL + resourceByIDPagePath(resID),
		})
	}
	return &vfsplugin.ActionResponse{
		OK:      true,
		Message: fmt.Sprintf("获取到 %d 条大包资源（共 %d 条）", len(items), int(resp.Total)),
		Data: map[string]any{
			"total": int(resp.Total),
			"page":  int(resp.Page),
			"size":  int(resp.Size),
			"items": items,
		},
	}, nil
}

func (i *dian115Instance) handleBigPackageDetailAction(ctx context.Context, params map[string]any) (*vfsplugin.ActionResponse, error) {
	resourceID := extraInt64(params, "resource_id")
	if resourceID <= 0 {
		resourceID = extraInt64(params, "id")
	}
	key := strings.TrimSpace(extraString(params, "key"))
	if resourceID <= 0 && key == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "请提供 resource_id 或 key")
	}

	var (
		detail  *portalResourceDetailResponse
		lastErr error
	)
	for _, acc := range i.readClients(i.client.now()) {
		if acc == nil || acc.Client == nil {
			continue
		}
		var (
			d   *portalResourceDetailResponse
			err error
		)
		if key != "" {
			d, err = acc.Client.getResourceDetailByKey(ctx, key)
		} else {
			d, err = acc.Client.GetResourceDetailByID(ctx, resourceID)
		}
		if err == nil {
			detail = d
			lastErr = nil
			break
		}
		if lastErr == nil {
			lastErr = err
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	if detail == nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "未获取到颠影大包详情")
	}

	resID := int64(detail.Resource.ID)
	if resID <= 0 {
		resID = resourceID
	}
	i.rememberSharesWithKind(detail.Shares, resID, true)

	shares := make([]map[string]any, 0, len(detail.Shares))
	for _, sh := range detail.Shares {
		shareID := int64(sh.ID)
		if shareID <= 0 || isInactiveShareStatus(string(sh.Status)) {
			continue
		}
		sourceKind, provider := classifyPortalShare(sh)
		shResID := int64(sh.ResourceID)
		if shResID <= 0 {
			shResID = resID
		}
		title, subtitle := buildShareTitleAndSubtitle(detail.Resource, sh, "other", 0)
		cachedURL := ""
		cachedRC := ""
		cachedUnlocked := false
		unlocked := bool(sh.IsUnlocked)
		cost := int(sh.UnlockCost)
		if cost < 0 {
			cost = 0
		}
		if cached, ok := i.store.GetUnlocked(shareID); ok {
			cachedURL = cached.URL
			cachedRC = cached.ReceiveCode
			cachedUnlocked = true
			unlocked = true
			cost = 0
		} else if inlineURL, inlineRC := normalizeUnlockedLink(firstNonEmpty(string(sh.URL115), string(sh.URL)), string(sh.ShareCode), string(sh.ReceiveCode)); inlineURL != "" {
			cachedURL = inlineURL
			cachedRC = inlineRC
			cachedUnlocked = true
			unlocked = true
			cost = 0
		} else if unlocked {
			cost = 0
		}

		sharerName := ""
		sharerOfficial := false
		if sh.Sharer != nil {
			sharerName = strings.TrimSpace(string(sh.Sharer.Nickname))
			sharerOfficial = bool(sh.Sharer.IsOfficial)
		}
		files := []string(sh.FileList)
		if len(files) > 50 {
			files = files[:50]
		}
		shares = append(shares, map[string]any{
			"share_id":             shareID,
			"resource_id":          shResID,
			"external_id":          formatExternalID(shareID, shResID),
			"source_kind":          sourceKind,
			"provider":             provider,
			"share_kind":           strings.ToLower(strings.TrimSpace(string(sh.ShareKind))),
			"offline_type":         strings.ToLower(strings.TrimSpace(string(sh.OfflineType))),
			"title":                title,
			"subtitle":             subtitle,
			"unlock_cost":          cost,
			"is_unlocked":          unlocked,
			"cached_unlocked":      cachedUnlocked,
			"cached_url":           cachedURL,
			"cached_receive_code":  cachedRC,
			"total_size_bytes":     int64(sh.TotalSizeBytes),
			"total_size_human":     strings.TrimSpace(string(sh.TotalSizeHuman)),
			"episode_count":        int(sh.EpisodeCount),
			"file_extension":       strings.TrimSpace(string(sh.FileExtension)),
			"file_list":            files,
			"subtitle_label":       strings.TrimSpace(string(sh.SubtitleLabel)),
			"has_chinese_subtitle": bool(sh.HasChineseSubtitle),
			"tag_decoded":          sh.TagDecoded,
			"sharer_nickname":      sharerName,
			"sharer_official":      sharerOfficial,
			"created_at":           strings.TrimSpace(string(sh.CreatedAt)),
			"detail_url":           i.client.baseURL + sharePagePath(shareID),
			"is_big_package":       true,
		})
	}

	defaultCost := int(detail.Resource.DefaultUnlockCost)
	if defaultCost <= 0 {
		defaultCost = int(detail.Resource.UnlockCost)
	}
	resMap := map[string]any{
		"resource_id":         resID,
		"resource_key":        resourceByIDKey(resID),
		"kind":                firstNonEmpty(string(detail.Resource.Kind), "big_package"),
		"title":               strings.TrimSpace(string(detail.Resource.Title)),
		"description":         strings.TrimSpace(string(detail.Resource.Description)),
		"poster_url":          strings.TrimSpace(string(detail.Resource.PosterURL)),
		"backdrop_url":        strings.TrimSpace(string(detail.Resource.BackdropURL)),
		"default_unlock_cost": defaultCost,
		"is_unlocked":         bool(detail.Resource.IsUnlocked),
		"unlock_count":        int(detail.Resource.UnlockCount),
		"view_count":          int(detail.Resource.ViewCount),
		"created_at":          strings.TrimSpace(string(detail.Resource.CreatedAt)),
		"detail_url":          i.client.baseURL + resourceByIDPagePath(resID),
	}

	return &vfsplugin.ActionResponse{
		OK:      true,
		Message: fmt.Sprintf("大包详情：%s（%d 个版本）", firstNonEmpty(string(detail.Resource.Title), fmt.Sprintf("#%d", resID)), len(shares)),
		Data: map[string]any{
			"resource": resMap,
			"shares":   shares,
		},
	}, nil
}

func (i *dian115Instance) handleListCollectionsAction(ctx context.Context, params map[string]any) (*vfsplugin.ActionResponse, error) {
	q := collectionQuery{
		Q:           extraString(params, "q"),
		Sort:        extraString(params, "sort"),
		UpdatedDays: extraInt(params, "updated_days"),
		Page:        extraIntDefault(params, "page", 1),
		Size:        extraIntDefault(params, "size", 30),
	}
	applyItemsRangePreset(&q, extraString(params, "items_range"))
	if v := extraInt(params, "min_items"); v > 0 {
		q.MinItems = v
	}
	if v := extraInt(params, "max_items"); v > 0 {
		q.MaxItems = v
	}

	var (
		resp    *portalCollectionListResponse
		lastErr error
	)
	for _, acc := range i.readClients(i.client.now()) {
		if acc == nil || acc.Client == nil {
			continue
		}
		r, err := acc.Client.ListCollections(ctx, q)
		if err == nil {
			resp = r
			lastErr = nil
			break
		}
		if lastErr == nil {
			lastErr = err
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	if resp == nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "未配置可用颠影账号")
	}

	items := make([]map[string]any, 0, len(resp.Items))
	for _, col := range resp.Items {
		cid := int64(col.ID)
		items = append(items, map[string]any{
			"id":             cid,
			"title":          strings.TrimSpace(string(col.Title)),
			"description":    strings.TrimSpace(string(col.Description)),
			"cover_url":      strings.TrimSpace(string(col.CoverURL)),
			"backdrop_url":   strings.TrimSpace(string(col.BackdropURL)),
			"item_count":     int(col.ItemCount),
			"unlock_count":   int(col.UnlockCount),
			"follower_count": int(col.FollowerCount),
			"owner_nickname": strings.TrimSpace(string(col.OwnerNickname)),
			"created_at":     strings.TrimSpace(string(col.CreatedAt)),
			"updated_at":     strings.TrimSpace(string(col.UpdatedAt)),
			"detail_url":     fmt.Sprintf("%s/collections/%d", i.client.baseURL, cid),
		})
	}
	return &vfsplugin.ActionResponse{
		OK:      true,
		Message: fmt.Sprintf("获取到 %d 个片单（共 %d 个）", len(items), int(resp.Total)),
		Data: map[string]any{
			"total": int(resp.Total),
			"page":  int(resp.Page),
			"size":  int(resp.Size),
			"items": items,
		},
	}, nil
}

func (i *dian115Instance) handleCollectionDetailAction(ctx context.Context, params map[string]any) (*vfsplugin.ActionResponse, error) {
	colID := extraInt64(params, "collection_id")
	if colID <= 0 {
		colID = extraInt64(params, "id")
	}
	if colID <= 0 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "请提供 collection_id")
	}

	var (
		col     *portalCollection
		items   []portalCollectionItem
		lastErr error
	)
	for _, acc := range i.readClients(i.client.now()) {
		if acc == nil || acc.Client == nil {
			continue
		}
		c, err := acc.Client.GetCollection(ctx, colID)
		if err != nil {
			if lastErr == nil {
				lastErr = err
			}
			continue
		}
		it, err := acc.Client.GetCollectionItems(ctx, colID)
		if err != nil {
			if lastErr == nil {
				lastErr = err
			}
			continue
		}
		col = c
		items = it
		lastErr = nil
		break
	}
	if lastErr != nil {
		return nil, lastErr
	}
	if col == nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "未获取到颠影片单详情")
	}

	// Remember shares from collection items so unlock_share knows their metadata.
	toRemember := make([]portalShare, 0, len(items))
	for _, it := range items {
		if int64(it.ShareID) <= 0 || isInactiveShareStatus(string(it.Status)) {
			continue
		}
		toRemember = append(toRemember, portalShare{
			ID:          it.ShareID,
			ResourceID:  it.ResourceID,
			Status:      it.Status,
			ShareKind:   it.ShareKind,
			OfflineType: it.OfflineType,
			UnlockCost:  it.UnlockCost,
			IsUnlocked:  it.IsUnlocked,
		})
	}
	i.rememberShares(toRemember, 0)

	type mediaAgg struct {
		MediaType     string
		TMDBID        int
		Title         string
		Year          int
		PosterURL     string
		Overview      string
		SeasonsSet    map[int]struct{}
		ShareCount    int
		MinUnlockCost int
		HasCost       bool
		Order         int
	}
	mediaByKey := make(map[string]*mediaAgg)
	itemMaps := make([]map[string]any, 0, len(items))

	for idx, it := range items {
		if isInactiveShareStatus(string(it.Status)) {
			continue
		}
		shareID := int64(it.ShareID)
		resID := int64(it.ResourceID)
		tmdbID := int(it.TMDBID)
		mediaType := normalizeMediaType(string(it.MediaType))
		extID := ""
		detailURL := ""
		if shareID > 0 {
			extID = formatExternalID(shareID, resID)
			detailURL = i.client.baseURL + sharePagePath(shareID)
		}

		shStub := portalShare{ShareKind: it.ShareKind, OfflineType: it.OfflineType}
		sourceKind, provider := classifyPortalShare(shStub)

		cachedURL := ""
		cachedRC := ""
		cachedUnlocked := false
		unlocked := bool(it.IsUnlocked)
		cost := int(it.UnlockCost)
		if cost < 0 {
			cost = 0
		}
		if shareID > 0 {
			if cached, ok := i.store.GetUnlocked(shareID); ok {
				cachedURL = cached.URL
				cachedRC = cached.ReceiveCode
				cachedUnlocked = true
				unlocked = true
				cost = 0
			} else if inlineURL, inlineRC := normalizeUnlockedLink(firstNonEmpty(string(it.URL115), string(it.URL)), string(it.ShareCode), string(it.ReceiveCode)); inlineURL != "" {
				cachedURL = inlineURL
				cachedRC = inlineRC
				cachedUnlocked = true
				unlocked = true
				cost = 0
			} else if unlocked {
				cost = 0
			}
		}

		displayTitle := firstNonEmpty(string(it.TitleOverride), string(it.OfflineTitle), string(it.FileName), string(it.ResourceTitle))
		itemMaps = append(itemMaps, map[string]any{
			"item_id":              int64(it.ItemID),
			"position":             int(it.Position),
			"resource_id":          resID,
			"share_id":             shareID,
			"external_id":          extID,
			"tmdb_id":              tmdbID,
			"media_type":           mediaType,
			"resource_title":       strings.TrimSpace(string(it.ResourceTitle)),
			"display_title":        displayTitle,
			"resource_year":        int(it.ResourceYear),
			"resource_poster":      strings.TrimSpace(string(it.ResourcePoster)),
			"resource_overview":    strings.TrimSpace(string(it.ResourceOverview)),
			"season":               int(it.Season),
			"seasons":              []int(it.Seasons),
			"seasons_csv":          strings.TrimSpace(string(it.SeasonsCSV)),
			"episode_count":        int(it.EpisodeCount),
			"total_episode_count":  int(it.TotalEpisodeCount),
			"source_kind":          sourceKind,
			"provider":             provider,
			"share_kind":           strings.ToLower(strings.TrimSpace(string(it.ShareKind))),
			"offline_type":         strings.ToLower(strings.TrimSpace(string(it.OfflineType))),
			"size_bytes":           int64(it.SizeBytes),
			"size_human":           strings.TrimSpace(string(it.SizeHuman)),
			"has_chinese_subtitle": bool(it.HasChineseSubtitle),
			"subtitle_label":       strings.TrimSpace(string(it.SubtitleLabel)),
			"tag_decoded":          it.TagDecoded,
			"unlock_cost":          cost,
			"is_unlocked":          unlocked,
			"cached_unlocked":      cachedUnlocked,
			"cached_url":           cachedURL,
			"cached_receive_code":  cachedRC,
			"note":                 strings.TrimSpace(string(it.Note)),
			"detail_url":           detailURL,
		})

		if tmdbID > 0 {
			mKey := fmt.Sprintf("%s:%d", mediaType, tmdbID)
			agg, exists := mediaByKey[mKey]
			if !exists {
				agg = &mediaAgg{
					MediaType:  mediaType,
					TMDBID:     tmdbID,
					Title:      strings.TrimSpace(string(it.ResourceTitle)),
					Year:       int(it.ResourceYear),
					PosterURL:  strings.TrimSpace(string(it.ResourcePoster)),
					Overview:   strings.TrimSpace(string(it.ResourceOverview)),
					SeasonsSet: make(map[int]struct{}),
					Order:      idx,
				}
				mediaByKey[mKey] = agg
			}
			agg.ShareCount++
			if !agg.HasCost || cost < agg.MinUnlockCost {
				agg.MinUnlockCost = cost
				agg.HasCost = true
			}
			if mediaType == "tv" {
				if s := int(it.Season); s > 0 {
					agg.SeasonsSet[s] = struct{}{}
				}
				for _, s := range it.Seasons {
					if s > 0 {
						agg.SeasonsSet[s] = struct{}{}
					}
				}
			}
		}
	}

	mediaList := make([]*mediaAgg, 0, len(mediaByKey))
	for _, agg := range mediaByKey {
		mediaList = append(mediaList, agg)
	}
	sort.Slice(mediaList, func(a, b int) bool {
		return mediaList[a].Order < mediaList[b].Order
	})
	mediaSummary := make([]map[string]any, 0, len(mediaList))
	for _, agg := range mediaList {
		seasons := make([]int, 0, len(agg.SeasonsSet))
		for s := range agg.SeasonsSet {
			seasons = append(seasons, s)
		}
		sort.Ints(seasons)
		mediaSummary = append(mediaSummary, map[string]any{
			"media_type":      agg.MediaType,
			"tmdb_id":         agg.TMDBID,
			"title":           agg.Title,
			"year":            agg.Year,
			"poster_url":      agg.PosterURL,
			"overview":        agg.Overview,
			"seasons":         seasons,
			"share_count":     agg.ShareCount,
			"min_unlock_cost": agg.MinUnlockCost,
		})
	}

	colMap := map[string]any{
		"id":             int64(col.ID),
		"title":          strings.TrimSpace(string(col.Title)),
		"description":    strings.TrimSpace(string(col.Description)),
		"cover_url":      strings.TrimSpace(string(col.CoverURL)),
		"backdrop_url":   strings.TrimSpace(string(col.BackdropURL)),
		"item_count":     int(col.ItemCount),
		"unlock_count":   int(col.UnlockCount),
		"follower_count": int(col.FollowerCount),
		"owner_nickname": strings.TrimSpace(string(col.OwnerNickname)),
		"created_at":     strings.TrimSpace(string(col.CreatedAt)),
		"updated_at":     strings.TrimSpace(string(col.UpdatedAt)),
		"detail_url":     fmt.Sprintf("%s/collections/%d", i.client.baseURL, int64(col.ID)),
	}

	return &vfsplugin.ActionResponse{
		OK:      true,
		Message: fmt.Sprintf("片单《%s》共 %d 条资源（%d 部可订阅影视）", strings.TrimSpace(string(col.Title)), len(itemMaps), len(mediaSummary)),
		Data: map[string]any{
			"collection":    colMap,
			"items":         itemMaps,
			"media_summary": mediaSummary,
		},
	}, nil
}

func (i *dian115Instance) handleUnlockShareAction(ctx context.Context, params map[string]any) (*vfsplugin.ActionResponse, error) {
	shareID := extraInt64(params, "share_id")
	resourceID := extraInt64(params, "resource_id")
	if extID := extraString(params, "external_id"); extID != "" {
		if sid, rid, ok := parseExternalID(extID); ok {
			if shareID <= 0 {
				shareID = sid
			}
			if resourceID <= 0 {
				resourceID = rid
			}
		}
	}
	if shareID <= 0 {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "请提供有效的 share_id 或 external_id")
	}
	isBigPackage := extraBoolDefault(params, "is_big_package", false)
	preferredAccount := extraString(params, "account")

	res, accKey, accLabel, err := i.unlockShareWithPool(ctx, unlockPoolRequest{
		ShareID:          shareID,
		ResourceID:       resourceID,
		AllowPaidUnlock:  true,
		IsBigPackage:     isBigPackage,
		PreferredAccount: preferredAccount,
	})
	if err != nil {
		return nil, err
	}

	var entMap map[string]any
	if acc, ok := i.pool.find(accKey); ok && acc != nil && acc.Client != nil {
		if ent, okEnt := acc.Client.getCachedEntitlements(i.client.now()); okEnt {
			entMap = ent.toMap()
		}
	}

	msg := "解锁成功"
	if res.Already || res.Owner {
		msg = "已解锁（0 积分，直接返回链接）"
	} else if res.CostPoints > 0 {
		msg = fmt.Sprintf("解锁成功（消耗 %d 积分）", res.CostPoints)
	} else {
		msg = "免费解锁成功"
	}
	if accLabel != "" {
		msg = fmt.Sprintf("%s · 使用账号：%s", msg, accLabel)
	}

	data := map[string]any{
		"share_id":       shareID,
		"resource_id":    resourceID,
		"external_id":    formatExternalID(shareID, resourceID),
		"url":            res.URL,
		"receive_code":   res.ReceiveCode,
		"share_kind":     res.ShareKind,
		"offline_type":   res.OfflineType,
		"cost_points":    res.CostPoints,
		"already":        res.Already,
		"owner":          res.Owner,
		"account_key":    accKey,
		"account_label":  accLabel,
		"is_big_package": isBigPackage,
	}
	if entMap != nil {
		data["entitlements"] = entMap
	}
	return &vfsplugin.ActionResponse{
		OK:      true,
		Message: msg,
		Data:    data,
	}, nil
}
