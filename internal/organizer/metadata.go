package organizer

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
)

var (
	tmdbImageBaseURL = "https://image.tmdb.org/t/p/original"
	fanartAPIBaseURL = "https://webservice.fanart.tv/v3"
)

type metadataDetails struct {
	ID               int     `json:"id"`
	Title            string  `json:"title"`
	Name             string  `json:"name"`
	OriginalTitle    string  `json:"original_title"`
	OriginalName     string  `json:"original_name"`
	Overview         string  `json:"overview"`
	Tagline          string  `json:"tagline"`
	ReleaseDate      string  `json:"release_date"`
	FirstAirDate     string  `json:"first_air_date"`
	Runtime          int     `json:"runtime"`
	EpisodeRunTime   []int   `json:"episode_run_time"`
	VoteAverage      float64 `json:"vote_average"`
	OriginalLanguage string  `json:"original_language"`
	PosterPath       string  `json:"poster_path"`
	BackdropPath     string  `json:"backdrop_path"`
	Genres           []struct {
		Name string `json:"name"`
	} `json:"genres"`
	ProductionCountries []struct {
		Name string `json:"name"`
	} `json:"production_countries"`
	Credits struct {
		Cast []metadataCast `json:"cast"`
		Crew []metadataCrew `json:"crew"`
	} `json:"credits"`
	Images struct {
		Logos []metadataImage `json:"logos"`
	} `json:"images"`
	ExternalIDs struct {
		TVDBID int `json:"tvdb_id"`
	} `json:"external_ids"`
}

type metadataCast struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Character   string `json:"character"`
	ProfilePath string `json:"profile_path"`
	Order       int    `json:"order"`
}

type metadataCrew struct {
	Name string `json:"name"`
	Job  string `json:"job"`
}

type metadataImage struct {
	FilePath string `json:"file_path"`
}

type episodeMetadata struct {
	ID          int     `json:"id"`
	Name        string  `json:"name"`
	Overview    string  `json:"overview"`
	AirDate     string  `json:"air_date"`
	VoteAverage float64 `json:"vote_average"`
	StillPath   string  `json:"still_path"`
	Credits     struct {
		Cast       []metadataCast `json:"cast"`
		GuestStars []metadataCast `json:"guest_stars"`
		Crew       []metadataCrew `json:"crew"`
	} `json:"credits"`
}

type nfoUniqueID struct {
	Type    string `xml:"type,attr"`
	Default bool   `xml:"default,attr,omitempty"`
	Value   string `xml:",chardata"`
}

type nfoActor struct {
	Name  string `xml:"name"`
	Role  string `xml:"role,omitempty"`
	Order int    `xml:"order,omitempty"`
	Thumb string `xml:"thumb,omitempty"`
}

type nfoVideo struct {
	XMLName       xml.Name
	Title         string        `xml:"title"`
	OriginalTitle string        `xml:"originaltitle,omitempty"`
	SortTitle     string        `xml:"sorttitle,omitempty"`
	Plot          string        `xml:"plot,omitempty"`
	Tagline       string        `xml:"tagline,omitempty"`
	Year          int           `xml:"year,omitempty"`
	Premiered     string        `xml:"premiered,omitempty"`
	Runtime       int           `xml:"runtime,omitempty"`
	Rating        float64       `xml:"rating,omitempty"`
	Genres        []string      `xml:"genre,omitempty"`
	Countries     []string      `xml:"country,omitempty"`
	Directors     []string      `xml:"director,omitempty"`
	Actors        []nfoActor    `xml:"actor,omitempty"`
	UniqueIDs     []nfoUniqueID `xml:"uniqueid,omitempty"`
}

type nfoEpisode struct {
	XMLName   xml.Name      `xml:"episodedetails"`
	Title     string        `xml:"title"`
	ShowTitle string        `xml:"showtitle"`
	Season    int           `xml:"season"`
	Episode   int           `xml:"episode"`
	Plot      string        `xml:"plot,omitempty"`
	Aired     string        `xml:"aired,omitempty"`
	Rating    float64       `xml:"rating,omitempty"`
	Directors []string      `xml:"director,omitempty"`
	Actors    []nfoActor    `xml:"actor,omitempty"`
	UniqueIDs []nfoUniqueID `xml:"uniqueid,omitempty"`
}

type personAlternativeNames struct {
	Results []struct {
		Name        string `json:"name"`
		ISO3166Code string `json:"iso_3166_1"`
	} `json:"results"`
}

type fanartResponse map[string]json.RawMessage

type fanartCacheEntry struct {
	payload   fanartResponse
	notFound  bool
	expiresAt time.Time
}

type fanartImage struct {
	URL  string `json:"url"`
	Lang string `json:"lang"`
}

func (s *Service) scrapeLocalMetadata(ctx context.Context, tmdb *TMDBClient, task gcfg.OrganizerTask, match *TMDBMatch, videoPath string, parsed ParsedName) {
	if !task.Metadata.Enabled || match == nil || videoPath == "" {
		return
	}
	if err := scrapeMetadata(ctx, tmdb, task.Metadata, match, videoPath, parsed); err != nil {
		s.emitEvent(ctx, hexlog.New("warn", "organizer", "organizer.metadata_partial").
			Narrative("为《%s》刮削本地元数据未完全成功（文件：%s）", match.Title, hexlog.PathLeaf(videoPath)).
			Group("文件", hexlog.Mono("路径", videoPath), hexlog.Mono("TMDB", fmt.Sprintf("#%d", match.ID))).
			Error(err))
		return
	}
	s.emitEvent(ctx, hexlog.New("info", "organizer", "organizer.metadata_done").
		Narrative("已为《%s》完成本地元数据刮削（%s）", match.Title, hexlog.PathLeaf(videoPath)).
		Group("文件", hexlog.Mono("路径", videoPath), hexlog.Mono("TMDB", fmt.Sprintf("#%d", match.ID))))
}

func scrapeMetadata(ctx context.Context, tmdb *TMDBClient, cfg gcfg.LocalMetadataConfig, match *TMDBMatch, videoPath string, parsed ParsedName) error {
	details, err := tmdb.metadataDetails(ctx, match.Type, match.ID)
	if err != nil {
		return err
	}
	if cfg.NFO {
		if err := writeMetadataNFO(ctx, tmdb, details, match, videoPath, parsed); err != nil {
			return err
		}
	}
	rootDir := filepath.Dir(videoPath)
	if match.Type == "tv" {
		rootDir = filepath.Dir(rootDir)
	}
	type imageDownload struct {
		url        string
		targetPath string
	}
	var pendingImages []imageDownload
	addImage := func(enabled bool, relPath, name string) {
		if !enabled || relPath == "" {
			return
		}
		targetPath := filepath.Join(rootDir, name)
		if _, err := os.Stat(targetPath); err == nil {
			return
		}
		pendingImages = append(pendingImages, imageDownload{
			url:        tmdbImageBaseURL + relPath,
			targetPath: targetPath,
		})
	}
	addImage(cfg.Poster, details.PosterPath, "poster.jpg")
	addImage(cfg.Backdrop, details.BackdropPath, "fanart.jpg")
	if cfg.Logo && len(details.Images.Logos) > 0 {
		addImage(true, details.Images.Logos[0].FilePath, "logo.png")
	}
	if len(pendingImages) == 1 {
		if err := downloadMetadataImage(ctx, tmdb.client, pendingImages[0].url, pendingImages[0].targetPath); err != nil {
			return err
		}
	} else if len(pendingImages) > 1 {
		errs := make([]error, len(pendingImages))
		var wg sync.WaitGroup
		for i, item := range pendingImages {
			i, item := i, item
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = downloadMetadataImage(ctx, tmdb.client, item.url, item.targetPath)
			}()
		}
		wg.Wait()
		for _, dlErr := range errs {
			if dlErr != nil {
				return dlErr
			}
		}
	}
	if cfg.Banner || cfg.Thumb || cfg.Disc {
		if err := downloadFanartImages(ctx, tmdb, cfg, match, details, rootDir); err != nil {
			return err
		}
	}
	return nil
}

func (c *TMDBClient) metadataDetails(ctx context.Context, mediaType string, id int) (*metadataDetails, error) {
	cacheKey := fmt.Sprintf("%s:%d", mediaType, id)
	now := c.nowTime()
	c.cacheMu.RLock()
	cached, ok := c.metadataCache[cacheKey]
	c.cacheMu.RUnlock()
	if ok && cached.details != nil && now.Before(cached.expiresAt) {
		return cached.details, nil
	}
	q := url.Values{}
	q.Set("api_key", c.apiKey)
	q.Set("language", c.language)
	q.Set("append_to_response", "credits,images,external_ids")
	q.Set("include_image_language", "zh,null,en")
	var details metadataDetails
	if err := c.doRequest(ctx, fmt.Sprintf("/3/%s/%d?%s", mediaType, id, q.Encode()), &details); err != nil {
		return nil, fmt.Errorf("获取 TMDB 元数据失败: %w", err)
	}
	nowAfter := c.nowTime()
	c.cacheMu.Lock()
	if c.metadataCache == nil {
		c.metadataCache = make(map[string]tmdbMetadataCacheEntry)
	}
	if len(c.metadataCache) >= tmdbMaxCacheEntries {
		for k, v := range c.metadataCache {
			if !nowAfter.Before(v.expiresAt) {
				delete(c.metadataCache, k)
			}
		}
		if len(c.metadataCache) >= tmdbMaxCacheEntries {
			clear(c.metadataCache)
		}
	}
	c.metadataCache[cacheKey] = tmdbMetadataCacheEntry{
		details:   &details,
		expiresAt: nowAfter.Add(tmdbMetadataCacheTTL),
	}
	c.cacheMu.Unlock()
	return &details, nil
}

func (c *TMDBClient) episodeMetadata(ctx context.Context, id, season, episode int) (*episodeMetadata, error) {
	cacheKey := fmt.Sprintf("%d:%d:%d", id, season, episode)
	now := c.nowTime()
	c.cacheMu.RLock()
	cached, ok := c.episodeCache[cacheKey]
	c.cacheMu.RUnlock()
	if ok && cached.details != nil && now.Before(cached.expiresAt) {
		return cached.details, nil
	}
	q := url.Values{}
	q.Set("api_key", c.apiKey)
	q.Set("language", c.language)
	q.Set("append_to_response", "credits")
	var details episodeMetadata
	if err := c.doRequest(ctx, fmt.Sprintf("/3/tv/%d/season/%d/episode/%d?%s", id, season, episode, q.Encode()), &details); err != nil {
		return nil, fmt.Errorf("获取 TMDB 分集元数据失败: %w", err)
	}
	nowAfter := c.nowTime()
	c.cacheMu.Lock()
	if c.episodeCache == nil {
		c.episodeCache = make(map[string]tmdbEpisodeCacheEntry)
	}
	if len(c.episodeCache) >= tmdbMaxCacheEntries {
		for k, v := range c.episodeCache {
			if !nowAfter.Before(v.expiresAt) {
				delete(c.episodeCache, k)
			}
		}
		if len(c.episodeCache) >= tmdbMaxCacheEntries {
			clear(c.episodeCache)
		}
	}
	c.episodeCache[cacheKey] = tmdbEpisodeCacheEntry{
		details:   &details,
		expiresAt: nowAfter.Add(tmdbEpisodeCacheTTL),
	}
	c.cacheMu.Unlock()
	return &details, nil
}

func (c *TMDBClient) isShowNFOWritten(path string) bool {
	now := c.nowTime()
	c.cacheMu.RLock()
	expiresAt, ok := c.writtenShowNFO[path]
	c.cacheMu.RUnlock()
	return ok && now.Before(expiresAt)
}

func (c *TMDBClient) markShowNFOWritten(path string) {
	now := c.nowTime()
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if c.writtenShowNFO == nil {
		c.writtenShowNFO = make(map[string]time.Time)
	}
	if len(c.writtenShowNFO) >= tmdbMaxCacheEntries {
		for k, exp := range c.writtenShowNFO {
			if !now.Before(exp) {
				delete(c.writtenShowNFO, k)
			}
		}
		if len(c.writtenShowNFO) >= tmdbMaxCacheEntries {
			clear(c.writtenShowNFO)
		}
	}
	c.writtenShowNFO[path] = now.Add(tmdbWrittenShowNFOTTL)
}

func writeMetadataNFO(ctx context.Context, tmdb *TMDBClient, details *metadataDetails, match *TMDBMatch, videoPath string, parsed ParsedName) error {
	if match.Type == "tv" {
		showTitle := firstNonEmptyMetadata(details.Name, match.Title)
		showNFOPath := filepath.Join(filepath.Dir(filepath.Dir(videoPath)), "tvshow.nfo")
		if !tmdb.isShowNFOWritten(showNFOPath) {
			actors := localizedActors(ctx, tmdb, details.Credits.Cast)
			directors := crewNames(details.Credits.Crew, "Director")
			showNFO := nfoVideo{
				XMLName:       xml.Name{Local: "tvshow"},
				Title:         showTitle,
				OriginalTitle: details.OriginalName,
				Plot:          details.Overview,
				Tagline:       details.Tagline,
				Year:          parseYear(details.FirstAirDate),
				Premiered:     details.FirstAirDate,
				Runtime:       firstInt(details.EpisodeRunTime),
				Rating:        details.VoteAverage,
				Genres:        metadataGenreNames(details),
				Countries:     metadataCountryNames(details),
				Directors:     directors,
				Actors:        actors,
				UniqueIDs:     []nfoUniqueID{{Type: "tmdb", Default: true, Value: strconv.Itoa(match.ID)}},
			}
			if details.ExternalIDs.TVDBID > 0 {
				showNFO.UniqueIDs = append(showNFO.UniqueIDs, nfoUniqueID{Type: "tvdb", Value: strconv.Itoa(details.ExternalIDs.TVDBID)})
			}
			if err := writeXMLFile(showNFOPath, showNFO); err != nil {
				return err
			}
			tmdb.markShowNFOWritten(showNFOPath)
		}
		episode, err := tmdb.episodeMetadata(ctx, match.ID, parsed.Season, parsed.Episode)
		if err != nil {
			return err
		}
		episodeActors := append(append([]metadataCast{}, episode.Credits.Cast...), episode.Credits.GuestStars...)
		uniqueIDs := []nfoUniqueID(nil)
		if episode.ID > 0 {
			uniqueIDs = append(uniqueIDs, nfoUniqueID{Type: "tmdb", Default: true, Value: strconv.Itoa(episode.ID)})
		}
		return writeXMLFile(strings.TrimSuffix(videoPath, filepath.Ext(videoPath))+".nfo", nfoEpisode{
			Title:     episode.Name,
			ShowTitle: showTitle,
			Season:    parsed.Season,
			Episode:   parsed.Episode,
			Plot:      episode.Overview,
			Aired:     episode.AirDate,
			Rating:    episode.VoteAverage,
			Directors: crewNames(episode.Credits.Crew, "Director"),
			Actors:    localizedActors(ctx, tmdb, episodeActors),
			UniqueIDs: uniqueIDs,
		})
	}
	actors := localizedActors(ctx, tmdb, details.Credits.Cast)
	directors := crewNames(details.Credits.Crew, "Director")
	return writeXMLFile(strings.TrimSuffix(videoPath, filepath.Ext(videoPath))+".nfo", nfoVideo{
		XMLName:       xml.Name{Local: "movie"},
		Title:         firstNonEmptyMetadata(details.Title, match.Title),
		OriginalTitle: details.OriginalTitle,
		Plot:          details.Overview,
		Tagline:       details.Tagline,
		Year:          parseYear(details.ReleaseDate),
		Premiered:     details.ReleaseDate,
		Runtime:       details.Runtime,
		Rating:        details.VoteAverage,
		Genres:        metadataGenreNames(details),
		Countries:     metadataCountryNames(details),
		Directors:     directors,
		Actors:        actors,
		UniqueIDs:     []nfoUniqueID{{Type: "tmdb", Default: true, Value: strconv.Itoa(match.ID)}},
	})
}

func localizedActors(ctx context.Context, tmdb *TMDBClient, cast []metadataCast) []nfoActor {
	if len(cast) > 20 {
		cast = cast[:20]
	}
	if len(cast) == 0 {
		return nil
	}
	// Collect unique uncached person IDs that need localization.
	missingIDs := make([]int, 0, len(cast))
	seenMissing := make(map[int]struct{})
	now := tmdb.nowTime()
	for _, person := range cast {
		if containsCJK(person.Name) || person.ID <= 0 {
			continue
		}
		tmdb.cacheMu.RLock()
		entry, cached := tmdb.personNameCache[person.ID]
		tmdb.cacheMu.RUnlock()
		if cached && now.Before(entry.expiresAt) {
			continue
		}
		if _, dup := seenMissing[person.ID]; !dup {
			seenMissing[person.ID] = struct{}{}
			missingIDs = append(missingIDs, person.ID)
		}
	}
	if len(missingIDs) == 1 {
		tmdb.localizedPersonName(ctx, missingIDs[0])
	} else if len(missingIDs) > 1 {
		const maxPersonConcurrency = 6
		workers := maxPersonConcurrency
		if len(missingIDs) < workers {
			workers = len(missingIDs)
		}
		sem := make(chan struct{}, workers)
		var wg sync.WaitGroup
		for _, id := range missingIDs {
			if ctx.Err() != nil {
				break
			}
			personID := id
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					return
				}
				tmdb.localizedPersonName(ctx, personID)
			}()
		}
		wg.Wait()
	}

	actors := make([]nfoActor, 0, len(cast))
	for _, person := range cast {
		name := person.Name
		if !containsCJK(name) && person.ID > 0 {
			if localized := tmdb.localizedPersonName(ctx, person.ID); localized != "" {
				name = localized
			}
		}
		thumb := ""
		if person.ProfilePath != "" {
			thumb = tmdbImageBaseURL + person.ProfilePath
		}
		actors = append(actors, nfoActor{Name: name, Role: person.Character, Order: person.Order, Thumb: thumb})
	}
	return actors
}

func (c *TMDBClient) localizedPersonName(ctx context.Context, id int) string {
	now := c.nowTime()
	c.cacheMu.RLock()
	cached, ok := c.personNameCache[id]
	c.cacheMu.RUnlock()
	if ok && now.Before(cached.expiresAt) {
		return cached.name
	}
	q := url.Values{}
	q.Set("api_key", c.apiKey)
	var names personAlternativeNames
	if err := c.doRequest(ctx, fmt.Sprintf("/3/person/%d/alternative_names?%s", id, q.Encode()), &names); err != nil {
		return ""
	}
	var name string
	for _, country := range []string{"CN", "TW", "HK", "SG"} {
		for _, item := range names.Results {
			if item.ISO3166Code == country && containsCJK(item.Name) {
				name = strings.TrimSpace(item.Name)
				break
			}
		}
		if name != "" {
			break
		}
	}
	if name == "" {
		for _, item := range names.Results {
			if containsCJK(item.Name) {
				name = strings.TrimSpace(item.Name)
				break
			}
		}
	}
	nowAfter := c.nowTime()
	c.cacheMu.Lock()
	if c.personNameCache == nil {
		c.personNameCache = make(map[int]tmdbPersonNameCacheEntry)
	}
	if len(c.personNameCache) >= tmdbMaxCacheEntries {
		for k, v := range c.personNameCache {
			if !nowAfter.Before(v.expiresAt) {
				delete(c.personNameCache, k)
			}
		}
		if len(c.personNameCache) >= tmdbMaxCacheEntries {
			clear(c.personNameCache)
		}
	}
	c.personNameCache[id] = tmdbPersonNameCacheEntry{
		name:      name,
		expiresAt: nowAfter.Add(tmdbPersonNameCacheTTL),
	}
	c.cacheMu.Unlock()
	return name
}

func downloadFanartImages(ctx context.Context, tmdb *TMDBClient, cfg gcfg.LocalMetadataConfig, match *TMDBMatch, details *metadataDetails, rootDir string) error {
	type fanartChoice struct {
		enabled bool
		keys    []string
		name    string
	}
	allChoices := []fanartChoice{
		{cfg.Banner, []string{"moviebanner", "tvbanner"}, "banner.jpg"},
		{cfg.Thumb, []string{"moviethumb", "tvthumb"}, "thumb.jpg"},
		{cfg.Disc, []string{"moviedisc"}, "disc.png"},
	}
	// Check disk existence first to avoid unnecessary Fanart.tv API requests.
	var needed []fanartChoice
	for _, choice := range allChoices {
		if !choice.enabled {
			continue
		}
		if _, err := os.Stat(filepath.Join(rootDir, choice.name)); err == nil {
			continue
		}
		needed = append(needed, choice)
	}
	if len(needed) == 0 {
		return nil
	}

	if strings.TrimSpace(cfg.FanartAPIKey) == "" {
		return fmt.Errorf("横幅图、缩略图和光盘图需要配置 Fanart.tv API Key")
	}
	id := match.ID
	kind := "movies"
	if match.Type == "tv" {
		kind = "tv"
		id = details.ExternalIDs.TVDBID
		if id <= 0 {
			return fmt.Errorf("TMDB 未返回 TVDB ID，无法获取 Fanart.tv 图片")
		}
	}

	payload, err := tmdb.fetchFanartPayload(ctx, kind, id, cfg.FanartAPIKey)
	if err != nil {
		return err
	}
	for _, choice := range needed {
		imageURL := firstFanartURL(payload, choice.keys...)
		if imageURL == "" {
			continue
		}
		if err := downloadMetadataImage(ctx, tmdb.client, imageURL, filepath.Join(rootDir, choice.name)); err != nil {
			return err
		}
	}
	return nil
}

func (c *TMDBClient) fetchFanartPayload(ctx context.Context, kind string, id int, apiKey string) (fanartResponse, error) {
	cacheKey := fmt.Sprintf("%s:%d", kind, id)
	now := c.nowTime()
	c.cacheMu.RLock()
	if entry, ok := c.fanartCache[cacheKey]; ok && entry != nil && now.Before(entry.expiresAt) {
		payload := entry.payload
		notFound := entry.notFound
		c.cacheMu.RUnlock()
		if notFound {
			return nil, fmt.Errorf("Fanart.tv HTTP %d", http.StatusNotFound)
		}
		return payload, nil
	}
	c.cacheMu.RUnlock()

	reqURL := fmt.Sprintf("%s/%s/%d?api_key=%s", fanartAPIBaseURL, kind, id, url.QueryEscape(apiKey))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		nowAfter := c.nowTime()
		c.cacheMu.Lock()
		if c.fanartCache == nil {
			c.fanartCache = make(map[string]*fanartCacheEntry)
		}
		if len(c.fanartCache) >= tmdbMaxCacheEntries {
			for k, v := range c.fanartCache {
				if v == nil || !nowAfter.Before(v.expiresAt) {
					delete(c.fanartCache, k)
				}
			}
			if len(c.fanartCache) >= tmdbMaxCacheEntries {
				clear(c.fanartCache)
			}
		}
		c.fanartCache[cacheKey] = &fanartCacheEntry{
			notFound:  true,
			expiresAt: nowAfter.Add(tmdbFanartNotFoundTTL),
		}
		c.cacheMu.Unlock()
		return nil, fmt.Errorf("Fanart.tv HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Fanart.tv HTTP %d", resp.StatusCode)
	}
	var payload fanartResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	nowAfter := c.nowTime()
	c.cacheMu.Lock()
	if c.fanartCache == nil {
		c.fanartCache = make(map[string]*fanartCacheEntry)
	}
	if len(c.fanartCache) >= tmdbMaxCacheEntries {
		for k, v := range c.fanartCache {
			if v == nil || !nowAfter.Before(v.expiresAt) {
				delete(c.fanartCache, k)
			}
		}
		if len(c.fanartCache) >= tmdbMaxCacheEntries {
			clear(c.fanartCache)
		}
	}
	c.fanartCache[cacheKey] = &fanartCacheEntry{
		payload:   payload,
		expiresAt: nowAfter.Add(tmdbFanartCacheTTL),
	}
	c.cacheMu.Unlock()
	return payload, nil
}

func firstFanartURL(payload fanartResponse, keys ...string) string {
	for _, key := range keys {
		var images []fanartImage
		if raw, ok := payload[key]; ok && json.Unmarshal(raw, &images) == nil {
			for _, language := range []string{"zh", "00", "en", ""} {
				for _, image := range images {
					if image.URL != "" && image.Lang == language {
						return image.URL
					}
				}
			}
		}
	}
	return ""
}

func downloadMetadataImage(ctx context.Context, client *http.Client, sourceURL, targetPath string) error {
	if _, err := os.Stat(targetPath); err == nil {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("下载图片 HTTP %d: %s", resp.StatusCode, sourceURL)
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(targetPath), ".metadata-*")
	if err != nil {
		return err
	}
	tempPath := file.Name()
	defer os.Remove(tempPath)
	if _, err := io.Copy(file, resp.Body); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, targetPath)
}

func writeXMLFile(path string, value any) error {
	data, err := xml.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".nfo-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(append([]byte(xml.Header), data...)); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func metadataGenreNames(details *metadataDetails) []string {
	values := make([]string, 0, len(details.Genres))
	for _, genre := range details.Genres {
		if genre.Name != "" {
			values = append(values, genre.Name)
		}
	}
	return values
}

func metadataCountryNames(details *metadataDetails) []string {
	values := make([]string, 0, len(details.ProductionCountries))
	for _, country := range details.ProductionCountries {
		if country.Name != "" {
			values = append(values, country.Name)
		}
	}
	return values
}

func crewNames(crew []metadataCrew, job string) []string {
	var names []string
	for _, person := range crew {
		if person.Job == job && person.Name != "" {
			names = append(names, person.Name)
		}
	}
	return names
}

func firstNonEmptyMetadata(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func firstInt(values []int) int {
	if len(values) > 0 {
		return values[0]
	}
	return 0
}
