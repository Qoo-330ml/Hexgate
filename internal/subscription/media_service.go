package subscription

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/internal/subscription/matcher"
	"gorm.io/gorm"
)

var (
	doubanSubjectURLRE = regexp.MustCompile(`douban\.com/subject/(\d+)`)
	tmdbDirectIDRE     = regexp.MustCompile(`(?i)^(?:tmdb[:#\-/]?)?(?:(movie|tv)[:#\-/])?(\d{2,9})$`)
)

// MetadataProvider abstracts TMDB + Douban lookups so unit tests can inject deterministic fakes.
type MetadataProvider interface {
	DiscoverSearch(ctx context.Context, kind, query string, year int) ([]organizer.TMDBDiscoverItem, error)
	FetchSubscriptionDetails(ctx context.Context, kind string, tmdbID int) (*organizer.TMDBSubscriptionDetails, error)
	SearchDouban(ctx context.Context, query, mediaType string) (*organizer.DoubanSubject, error)
}

type defaultMetadataProvider struct {
	tmdb   *organizer.TMDBClient
	douban *organizer.DoubanClient
}

func NewDefaultMetadataProvider(tmdb *organizer.TMDBClient, douban *organizer.DoubanClient) MetadataProvider {
	return &defaultMetadataProvider{tmdb: tmdb, douban: douban}
}

func (p *defaultMetadataProvider) DiscoverSearch(ctx context.Context, kind, query string, year int) ([]organizer.TMDBDiscoverItem, error) {
	if p.tmdb == nil {
		return nil, fmt.Errorf("未配置 TMDB API Key")
	}
	return p.tmdb.DiscoverSearch(ctx, kind, query, year)
}

func (p *defaultMetadataProvider) FetchSubscriptionDetails(ctx context.Context, kind string, tmdbID int) (*organizer.TMDBSubscriptionDetails, error) {
	if p.tmdb == nil {
		return nil, fmt.Errorf("未配置 TMDB API Key")
	}
	return p.tmdb.FetchSubscriptionDetails(ctx, kind, tmdbID)
}

func (p *defaultMetadataProvider) SearchDouban(ctx context.Context, query, mediaType string) (*organizer.DoubanSubject, error) {
	if p.douban == nil {
		return nil, fmt.Errorf("douban client unavailable")
	}
	return p.douban.SearchSubject(ctx, query, mediaType)
}

// ComputeNextMetadataRefresh implements tiered refresh cadence:
// airing TV = 12h, upcoming/unreleased = 24h, ended/released = 14d.
func ComputeNextMetadataRefresh(now time.Time, kind, status, releaseDate string) time.Time {
	st := strings.ToLower(strings.TrimSpace(status))
	if kind == "tv" && (st == "returning series" || st == "in production" || st == "planned") {
		return now.Add(12 * time.Hour)
	}
	if releaseDate != "" {
		if rd, err := time.Parse("2006-01-02", releaseDate); err == nil && rd.After(now) {
			return now.Add(24 * time.Hour)
		}
	}
	if st == "planned" || st == "post production" || st == "in production" || st == "rumored" {
		return now.Add(24 * time.Hour)
	}
	return now.Add(14 * 24 * time.Hour)
}

// EnsureMediaByTMDB fetches (or returns fresh cached) MediaItem + MediaSeasons anchored on (kind, tmdbID).
func (s *Service) EnsureMediaByTMDB(ctx context.Context, kind string, tmdbID int, forceRefresh bool) (*database.MediaItem, []database.MediaSeason, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind != "movie" && kind != "tv" {
		return nil, nil, fmt.Errorf("不支持的媒体类型: %s", kind)
	}
	if tmdbID <= 0 {
		return nil, nil, fmt.Errorf("无效的 TMDB ID")
	}

	now := s.now()
	existing, err := s.store.Subscriptions.GetMediaItemByTMDB(s.store.DB, kind, tmdbID)
	if err == nil && !forceRefresh && existing.NextRefreshAt != nil && existing.NextRefreshAt.After(now) {
		seasons, sErr := s.store.Subscriptions.ListMediaSeasons(s.store.DB, existing.ID)
		return existing, seasons, sErr
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, err
	}

	details, fetchErr := s.meta.FetchSubscriptionDetails(ctx, kind, tmdbID)
	if fetchErr != nil {
		// Fall back to stale cached item only for non-forced background refreshes.
		if !forceRefresh && existing != nil {
			seasons, sErr := s.store.Subscriptions.ListMediaSeasons(s.store.DB, existing.ID)
			if sErr == nil {
				return existing, seasons, nil
			}
		}
		return nil, nil, fmt.Errorf("获取 TMDB 元数据失败: %w", fetchErr)
	}

	nextRefresh := ComputeNextMetadataRefresh(now, kind, details.Status, details.ReleaseDate)
	item := &database.MediaItem{
		Kind:                kind,
		TMDBID:              details.TMDBID,
		IMDbID:              details.IMDbID,
		Title:               details.Title,
		OriginalTitle:       details.OriginalTitle,
		Year:                details.Year,
		OriginalLanguage:    details.OriginalLanguage,
		OriginCountriesJSON: mustMarshalJSON(details.OriginCountries, "[]"),
		GenreIDsJSON:        mustMarshalJSON(details.GenreIDs, "[]"),
		StudiosJSON:         mustMarshalJSON(details.Studios, "[]"),
		AliasesJSON:         mustMarshalJSON(details.Aliases, "[]"),
		Status:              details.Status,
		ReleaseDate:         details.ReleaseDate,
		PosterPath:          details.PosterPath,
		BackdropPath:        details.BackdropPath,
		MetadataRefreshedAt: &now,
		NextRefreshAt:       &nextRefresh,
	}
	saved, err := s.store.Subscriptions.UpsertMediaItem(s.store.DB, item)
	if err != nil {
		return nil, nil, err
	}

	seasons := make([]database.MediaSeason, 0, len(details.Seasons))
	for _, sc := range details.Seasons {
		eps := make([]EpisodeSchedule, 0, len(sc.Episodes))
		for _, e := range sc.Episodes {
			eps = append(eps, EpisodeSchedule{Number: e.Number, Name: e.Name, AirDate: e.AirDate})
		}
		seasons = append(seasons, database.MediaSeason{
			MediaItemID:  saved.ID,
			SeasonNumber: sc.SeasonNumber,
			Name:         sc.Name,
			AirDate:      sc.AirDate,
			EpisodeCount: sc.EpisodeCount,
			EpisodesJSON: mustMarshalJSON(eps, "[]"),
		})
	}
	if len(seasons) > 0 {
		if err := s.store.Subscriptions.UpsertMediaSeasons(s.store.DB, saved.ID, seasons); err != nil {
			return nil, nil, err
		}
	}
	persistedSeasons, err := s.store.Subscriptions.ListMediaSeasons(s.store.DB, saved.ID)
	if err != nil {
		return nil, nil, err
	}
	return saved, persistedSeasons, nil
}

// EnsureTwins probes TMDB on demand for same-title same-year movie twins (MovieClaw twins.py).
// Only movies are probed; failures leave IdentityTwinsJSON as nil ("unprobed") so transient errors never stick.
func (s *Service) EnsureTwins(ctx context.Context, item *database.MediaItem) ([]IdentityTwin, error) {
	if item == nil {
		return nil, nil
	}
	if item.IdentityTwinsJSON != nil {
		var cached []IdentityTwin
		if err := json.Unmarshal([]byte(*item.IdentityTwinsJSON), &cached); err == nil {
			return cached, nil
		}
	}
	if item.Kind != "movie" || item.Year <= 0 {
		return nil, nil
	}

	results, err := s.meta.DiscoverSearch(ctx, "movie", item.Title, item.Year)
	if err != nil {
		// Keep nil ("unprobed") on network/API failure.
		return nil, err
	}

	ownNames := map[string]bool{}
	for _, name := range append([]string{item.Title, item.OriginalTitle}, unmarshalStringSlice(item.AliasesJSON)...) {
		if n := matcher.NormalizeTitle(name); n != "" {
			ownNames[n] = true
		}
	}

	twins := make([]IdentityTwin, 0)
	limit := len(results)
	if limit > 10 {
		limit = 10
	}
	for _, r := range results[:limit] {
		if r.TMDBID == item.TMDBID || r.Year != item.Year {
			continue
		}
		if ownNames[matcher.NormalizeTitle(r.Title)] || ownNames[matcher.NormalizeTitle(r.OriginalTitle)] {
			twins = append(twins, IdentityTwin{
				TMDBID:        r.TMDBID,
				Title:         r.Title,
				OriginalTitle: r.OriginalTitle,
				Year:          r.Year,
			})
		}
	}

	encoded := mustMarshalJSON(twins, "[]")
	if err := s.store.Subscriptions.UpdateMediaItemTwins(s.store.DB, item.ID, encoded); err != nil {
		return twins, err
	}
	item.IdentityTwinsJSON = &encoded
	return twins, nil
}

// Discover searches TMDB (or resolves a Douban link / direct TMDB ID) and enriches cards with
// existing Hexgate subscription state and Emby shadow episode counts.
func (s *Service) Discover(ctx context.Context, query, kind string, year int) ([]DiscoverCard, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("请输入片名、TMDB ID 或豆瓣链接")
	}
	kind = strings.ToLower(strings.TrimSpace(kind))

	var doubanID string
	searchQuery := query

	// 1. Direct Douban URL -> resolve via Douban client then converge to TMDB.
	if m := doubanSubjectURLRE.FindStringSubmatch(query); len(m) == 2 {
		doubanID = m[1]
		subj, err := s.meta.SearchDouban(ctx, doubanID, kind)
		if err != nil || subj == nil || strings.TrimSpace(subj.Title) == "" {
			if err != nil {
				return nil, fmt.Errorf("解析豆瓣条目 %s 失败: %w", doubanID, err)
			}
			return nil, fmt.Errorf("未找到豆瓣条目 %s 的标题信息", doubanID)
		}
		searchQuery = subj.Title
		if year == 0 && subj.Year > 0 {
			year = subj.Year
		}
		if kind == "" && (subj.MediaType == "movie" || subj.MediaType == "tv") {
			kind = subj.MediaType
		}
	}

	var items []organizer.TMDBDiscoverItem

	// 2. Direct numeric TMDB ID lookup.
	if m := tmdbDirectIDRE.FindStringSubmatch(searchQuery); len(m) == 3 && doubanID == "" {
		explicitKind := strings.ToLower(m[1])
		id, _ := strconv.Atoi(m[2])
		tryKinds := []string{"movie", "tv"}
		if explicitKind != "" {
			tryKinds = []string{explicitKind}
		} else if kind == "movie" || kind == "tv" {
			tryKinds = []string{kind}
		}
		for _, k := range tryKinds {
			if det, err := s.meta.FetchSubscriptionDetails(ctx, k, id); err == nil && det != nil {
				items = append(items, organizer.TMDBDiscoverItem{
					Kind:             k,
					TMDBID:           det.TMDBID,
					Title:            det.Title,
					OriginalTitle:    det.OriginalTitle,
					Year:             det.Year,
					ReleaseDate:      det.ReleaseDate,
					PosterPath:       det.PosterPath,
					BackdropPath:     det.BackdropPath,
					OriginalLanguage: det.OriginalLanguage,
					OriginCountries:  det.OriginCountries,
					GenreIDs:         det.GenreIDs,
				})
			}
		}
	}

	// 3. Keyword search on TMDB.
	if len(items) == 0 {
		var err error
		items, err = s.meta.DiscoverSearch(ctx, kind, searchQuery, year)
		if err != nil {
			return nil, err
		}
	}

	// Batch-load MediaItems, Subscriptions, and Emby shadow episode counts in O(1) queries
	// instead of 3 queries per card.
	movieTMDBIDs := make([]int, 0, len(items))
	tvTMDBIDs := make([]int, 0, len(items))
	for _, it := range items {
		if it.TMDBID <= 0 {
			continue
		}
		if it.Kind == "tv" {
			tvTMDBIDs = append(tvTMDBIDs, it.TMDBID)
		} else if it.Kind == "movie" {
			movieTMDBIDs = append(movieTMDBIDs, it.TMDBID)
		}
	}
	mediaByKindTMDB := make(map[string]database.MediaItem, len(items))
	mediaIDs := make([]uint, 0, len(items))
	if len(movieTMDBIDs) > 0 {
		if movies, err := s.store.Subscriptions.ListMediaItemsByTMDBIDs(s.store.DB, "movie", movieTMDBIDs); err == nil {
			for tid, m := range movies {
				mediaByKindTMDB[fmt.Sprintf("movie:%d", tid)] = m
				mediaIDs = append(mediaIDs, m.ID)
			}
		}
	}
	if len(tvTMDBIDs) > 0 {
		if tvs, err := s.store.Subscriptions.ListMediaItemsByTMDBIDs(s.store.DB, "tv", tvTMDBIDs); err == nil {
			for tid, m := range tvs {
				mediaByKindTMDB[fmt.Sprintf("tv:%d", tid)] = m
				mediaIDs = append(mediaIDs, m.ID)
			}
		}
	}
	var subsByMediaID map[uint]database.Subscription
	if len(mediaIDs) > 0 {
		subsByMediaID, _ = s.store.Subscriptions.ListSubscriptionsByMediaItemIDs(s.store.DB, mediaIDs)
	}
	var embyCountByTMDB map[int]int
	if len(tvTMDBIDs) > 0 && s.store.EmbyShadowEpisodes != nil {
		embyCountByTMDB, _ = s.store.EmbyShadowEpisodes.CountByTMDBIDs(s.store.DB, tvTMDBIDs)
	}

	cards := make([]DiscoverCard, 0, len(items))
	for _, it := range items {
		card := DiscoverCard{
			Kind:             it.Kind,
			TMDBID:           it.TMDBID,
			DoubanID:         doubanID,
			Title:            it.Title,
			OriginalTitle:    it.OriginalTitle,
			Year:             it.Year,
			ReleaseDate:      it.ReleaseDate,
			Overview:         it.Overview,
			PosterPath:       it.PosterPath,
			OriginalLanguage: it.OriginalLanguage,
			OriginCountries:  it.OriginCountries,
			GenreIDs:         it.GenreIDs,
			VoteAverage:      it.VoteAverage,
		}
		if media, ok := mediaByKindTMDB[fmt.Sprintf("%s:%d", it.Kind, it.TMDBID)]; ok {
			if sub, ok2 := subsByMediaID[media.ID]; ok2 {
				card.Subscribed = true
				card.SubscriptionID = sub.ID
				card.SubscriptionState = sub.Status
			}
		}
		if it.Kind == "tv" && embyCountByTMDB != nil {
			card.EmbyEpisodeCount = embyCountByTMDB[it.TMDBID]
		}
		cards = append(cards, card)
	}
	return cards, nil
}
