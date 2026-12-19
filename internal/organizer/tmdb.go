package organizer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

var errTMDBNoMatch = errors.New("tmdb no match")

var tmdbAPIHosts = []string{
	"https://api.themoviedb.org",
	"https://api.tmdb.org",
}

const (
	tmdbSearchCacheTTL         = 15 * time.Minute
	tmdbSearchNotFoundTTL      = 2 * time.Minute
	tmdbByIDCacheTTL           = 20 * time.Minute
	tmdbSeasonEpisodesCacheTTL = 15 * time.Minute
	tmdbMetadataCacheTTL       = 30 * time.Minute
	tmdbEpisodeCacheTTL        = 30 * time.Minute
	tmdbPersonNameCacheTTL     = 6 * time.Hour
	tmdbFanartCacheTTL         = 30 * time.Minute
	tmdbFanartNotFoundTTL      = 10 * time.Minute
	tmdbWrittenShowNFOTTL      = 5 * time.Minute
	tmdbMaxCacheEntries        = 2048
)

type tmdbHTTPStatusError struct {
	StatusCode int
}

func (e *tmdbHTTPStatusError) Error() string {
	return fmt.Sprintf("http %d", e.StatusCode)
}

func shouldRetryTMDBAlternateHost(statusCode int) bool {
	// Only fail over to secondary host for upstream server errors (5xx),
	// never for deterministic client errors (400/401/403/404) or rate limits (429).
	return statusCode >= 500
}

type TMDBClient struct {
	apiKey              string
	language            string
	region              string
	client              *http.Client
	now                 func() time.Time
	hostMu              sync.RWMutex
	activeHost          string
	cacheMu             sync.RWMutex
	cache               map[tmdbSearchCacheKey]tmdbSearchCacheEntry
	byIDCache           map[tmdbByIDCacheKey]tmdbByIDCacheEntry
	seasonEpisodesCache map[string]tmdbSeasonEpisodesCacheEntry
	metadataCache       map[string]tmdbMetadataCacheEntry
	episodeCache        map[string]tmdbEpisodeCacheEntry
	personNameCache     map[int]tmdbPersonNameCacheEntry
	fanartCache         map[string]*fanartCacheEntry
	writtenShowNFO      map[string]time.Time
}

func (c *TMDBClient) nowTime() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

type tmdbByIDCacheEntry struct {
	match     *TMDBMatch
	expiresAt time.Time
}

type tmdbSeasonEpisodesCacheEntry struct {
	episodes  []TMDBEpisodeSummary
	expiresAt time.Time
}

type tmdbMetadataCacheEntry struct {
	details   *metadataDetails
	expiresAt time.Time
}

type tmdbEpisodeCacheEntry struct {
	details   *episodeMetadata
	expiresAt time.Time
}

type tmdbPersonNameCacheEntry struct {
	name      string
	expiresAt time.Time
}

type tmdbByIDCacheKey struct {
	MediaType string
	ID        int
	Language  string
}

type TMDBMatch struct {
	ID               int
	Title            string
	Year             int
	Type             string
	Score            float64
	Runtime          int
	Confidence       string
	AmbiguousCount   int
	GenreIDs         []int
	OriginalLanguage string
	OriginCountry    []string
	Seasons          []TMDBSeasonSummary
}

type TMDBEpisodeSummary struct {
	Number  int
	Name    string
	AirDate string
}

type TMDBSeasonSummary struct {
	Number       int
	Name         string
	AirDateYear  int
	EpisodeCount int
	Episodes     []TMDBEpisodeSummary
}

type tmdbSearchCacheKey struct {
	MediaType string
	Title     string
	Year      int
}

type tmdbSearchCacheEntry struct {
	Match     *TMDBMatch
	Err       error
	ExpiresAt time.Time
}

type tmdbSearchResp struct {
	Results []tmdbSearchResult `json:"results"`
}

type tmdbSearchResult struct {
	ID           int     `json:"id"`
	Title        string  `json:"title"`
	Name         string  `json:"name"`
	ReleaseDate  string  `json:"release_date"`
	FirstAirDate string  `json:"first_air_date"`
	VoteAverage  float64 `json:"vote_average"`
	Popularity   float64 `json:"popularity"`
}

type tmdbDetailsResp struct {
	ID               int    `json:"id"`
	Title            string `json:"title"`
	Name             string `json:"name"`
	OriginalTitle    string `json:"original_title"`
	OriginalName     string `json:"original_name"`
	OriginalLanguage string `json:"original_language"`
	ReleaseDate      string `json:"release_date"`
	FirstAirDate     string `json:"first_air_date"`
	Runtime          int    `json:"runtime"`
	Genres           []struct {
		ID int `json:"id"`
	} `json:"genres"`
	OriginCountry []string `json:"origin_country"`
	Seasons       []struct {
		SeasonNumber int    `json:"season_number"`
		Name         string `json:"name"`
		AirDate      string `json:"air_date"`
		EpisodeCount int    `json:"episode_count"`
	} `json:"seasons"`
}

func NewTMDBClient(apiKey, language, region string) *TMDBClient {
	if language == "" {
		language = "zh-CN"
	}
	if region == "" {
		region = "CN"
	}
	return &TMDBClient{
		apiKey:    apiKey,
		language:  language,
		region:    region,
		client:    &http.Client{Timeout: 15 * time.Second},
		cache:     make(map[tmdbSearchCacheKey]tmdbSearchCacheEntry),
		byIDCache: make(map[tmdbByIDCacheKey]tmdbByIDCacheEntry),
	}
}

func (c *TMDBClient) SetProxy(proxy string) error {
	if proxy == "" {
		return nil
	}
	proxyURL, err := url.Parse(proxy)
	if err != nil {
		return err
	}
	var tr *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		tr = dt.Clone()
	} else {
		tr = &http.Transport{}
	}
	tr.Proxy = http.ProxyURL(proxyURL)
	if tr.MaxIdleConnsPerHost < 10 {
		tr.MaxIdleConnsPerHost = 10
	}
	if prev, ok := c.client.Transport.(*http.Transport); ok && prev != nil && prev != http.DefaultTransport {
		prev.CloseIdleConnections()
	}
	c.client.Transport = tr
	return nil
}

// CloseIdleConnections releases idle sockets held by any dedicated proxy transport.
func (c *TMDBClient) CloseIdleConnections() {
	if c == nil || c.client == nil {
		return
	}
	if prev, ok := c.client.Transport.(*http.Transport); ok && prev != nil && prev != http.DefaultTransport {
		prev.CloseIdleConnections()
	}
}

func (c *TMDBClient) SearchMovie(ctx context.Context, title string, year int) (*TMDBMatch, error) {
	return c.search(ctx, "movie", title, year)
}

func (c *TMDBClient) SearchParsedMovie(ctx context.Context, parsed ParsedName) (*TMDBMatch, error) {
	title := strings.TrimSpace(parsed.Title)
	alternate := strings.TrimSpace(parsed.AlternateTitle)
	if title == "" {
		title, alternate = alternate, ""
	}
	match, err := c.SearchMovie(ctx, title, parsed.Year)
	if err == nil || alternate == "" || normalizedTMDBTitle(alternate) == normalizedTMDBTitle(title) || !errors.Is(err, errTMDBNoMatch) {
		return match, err
	}
	match, alternateErr := c.SearchMovie(ctx, alternate, parsed.Year)
	if alternateErr == nil {
		return match, nil
	}
	return nil, fmt.Errorf("%w; alternate title %q: %v", err, alternate, alternateErr)
}

func (c *TMDBClient) SearchTV(ctx context.Context, title string, year int) (*TMDBMatch, error) {
	return c.search(ctx, "tv", title, year)
}

func (c *TMDBClient) SearchOptions(ctx context.Context, mediaType, title string, year int) ([]TMDBMatch, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("tmdb api key is empty")
	}
	if mediaType != "movie" && mediaType != "tv" {
		return nil, fmt.Errorf("unsupported media type: %s", mediaType)
	}
	if strings.TrimSpace(title) == "" {
		return nil, fmt.Errorf("empty title")
	}
	u, _ := url.Parse(fmt.Sprintf("/3/search/%s", mediaType))
	q := u.Query()
	q.Set("api_key", c.apiKey)
	q.Set("query", title)
	q.Set("language", c.language)
	q.Set("include_adult", "false")
	if c.region != "" {
		q.Set("region", c.region)
	}
	if year > 0 {
		if mediaType == "movie" {
			q.Set("year", strconv.Itoa(year))
		} else {
			q.Set("first_air_date_year", strconv.Itoa(year))
		}
	}
	u.RawQuery = q.Encode()

	var decoded tmdbSearchResp
	if err := c.doRequest(ctx, u.String(), &decoded); err != nil {
		return nil, err
	}
	matches := make([]TMDBMatch, len(decoded.Results))
	var missing []int
	for i, result := range decoded.Results {
		match := TMDBMatch{ID: result.ID, Type: mediaType, Score: result.Popularity + result.VoteAverage}
		if mediaType == "movie" {
			match.Title = result.Title
			match.Year = parseYear(result.ReleaseDate)
		} else {
			match.Title = result.Name
			match.Year = parseYear(result.FirstAirDate)
		}
		if cached, ok := c.cachedByID(mediaType, result.ID); ok {
			applyCachedTMDBMatch(&match, cached)
		} else {
			missing = append(missing, i)
		}
		matches[i] = match
	}

	if len(missing) > 0 {
		const maxConcurrency = 6
		workers := maxConcurrency
		if len(missing) < workers {
			workers = len(missing)
		}
		sem := make(chan struct{}, workers)
		var wg sync.WaitGroup
		for _, idx := range missing {
			if ctx.Err() != nil {
				break
			}
			i := idx
			resultID := decoded.Results[i].ID
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					return
				}
				if title, year, details := c.localizedTitle(ctx, mediaType, resultID); title != "" {
					matches[i].Title = title
					matches[i].Year = year
					fillTMDBDetails(&matches[i], details)
					c.storeByIDCache(mediaType, resultID, &matches[i])
				}
			}()
		}
		wg.Wait()
	}
	return matches, nil
}

func (c *TMDBClient) GetByID(ctx context.Context, mediaType string, id int) (*TMDBMatch, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("tmdb api key is empty")
	}
	if mediaType != "movie" && mediaType != "tv" {
		return nil, fmt.Errorf("unsupported media type: %s", mediaType)
	}
	if id <= 0 {
		return nil, fmt.Errorf("invalid tmdb id")
	}
	if cached, ok := c.cachedByID(mediaType, id); ok {
		return cached, nil
	}
	title, year, details := c.localizedTitle(ctx, mediaType, id)
	if title == "" || details == nil {
		var err error
		details, err = c.details(ctx, mediaType, id, c.language)
		if err != nil {
			return nil, err
		}
		title, _ = details.localizedAndOriginalTitle(mediaType)
		year = details.year(mediaType)
	}
	match := &TMDBMatch{ID: id, Title: title, Year: year, Type: mediaType}
	fillTMDBDetails(match, details)
	c.storeByIDCache(mediaType, id, match)
	return match, nil
}

func (c *TMDBClient) cachedByID(mediaType string, id int) (*TMDBMatch, bool) {
	key := tmdbByIDCacheKey{MediaType: mediaType, ID: id, Language: c.language}
	now := c.nowTime()
	c.cacheMu.RLock()
	if c.byIDCache == nil {
		c.cacheMu.RUnlock()
		return nil, false
	}
	entry, ok := c.byIDCache[key]
	c.cacheMu.RUnlock()
	if !ok || entry.match == nil || !now.Before(entry.expiresAt) {
		return nil, false
	}
	return cloneTMDBMatch(entry.match), true
}

func (c *TMDBClient) storeByIDCache(mediaType string, id int, match *TMDBMatch) {
	if match == nil || id <= 0 {
		return
	}
	key := tmdbByIDCacheKey{MediaType: mediaType, ID: id, Language: c.language}
	base := cloneTMDBMatch(match)
	base.Score = 0
	base.Confidence = ""
	base.AmbiguousCount = 0
	now := c.nowTime()
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if c.byIDCache == nil {
		c.byIDCache = make(map[tmdbByIDCacheKey]tmdbByIDCacheEntry)
	}
	if len(c.byIDCache) >= tmdbMaxCacheEntries {
		for k, v := range c.byIDCache {
			if !now.Before(v.expiresAt) {
				delete(c.byIDCache, k)
			}
		}
		if len(c.byIDCache) >= tmdbMaxCacheEntries {
			clear(c.byIDCache)
		}
	}
	c.byIDCache[key] = tmdbByIDCacheEntry{
		match:     base,
		expiresAt: now.Add(tmdbByIDCacheTTL),
	}
}

func applyCachedTMDBMatch(dst *TMDBMatch, cached *TMDBMatch) {
	if dst == nil || cached == nil {
		return
	}
	if cached.Title != "" {
		dst.Title = cached.Title
	}
	if cached.Year > 0 {
		dst.Year = cached.Year
	}
	dst.Runtime = cached.Runtime
	dst.OriginalLanguage = cached.OriginalLanguage
	dst.GenreIDs = append([]int(nil), cached.GenreIDs...)
	dst.OriginCountry = append([]string(nil), cached.OriginCountry...)
	if cached.Seasons != nil {
		dst.Seasons = make([]TMDBSeasonSummary, len(cached.Seasons))
		for i, s := range cached.Seasons {
			if s.Episodes != nil {
				s.Episodes = append([]TMDBEpisodeSummary(nil), s.Episodes...)
			}
			dst.Seasons[i] = s
		}
	}
}

func (c *TMDBClient) search(ctx context.Context, mediaType, title string, year int) (*TMDBMatch, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("tmdb api key is empty")
	}
	if title == "" {
		return nil, fmt.Errorf("empty title")
	}

	key := tmdbSearchCacheKey{MediaType: mediaType, Title: normalizedTMDBTitle(title), Year: year}
	if match, err, ok := c.cachedSearch(key); ok {
		return match, err
	}

	match, err := c.searchUncached(ctx, mediaType, title, year)
	c.storeSearchCache(key, match, err)
	return cloneTMDBMatch(match), err
}

func (c *TMDBClient) cachedSearch(key tmdbSearchCacheKey) (*TMDBMatch, error, bool) {
	now := c.nowTime()
	c.cacheMu.RLock()
	if c.cache == nil {
		c.cacheMu.RUnlock()
		return nil, nil, false
	}
	entry, ok := c.cache[key]
	c.cacheMu.RUnlock()
	if !ok || !now.Before(entry.ExpiresAt) {
		return nil, nil, false
	}
	return cloneTMDBMatch(entry.Match), entry.Err, true
}

func (c *TMDBClient) storeSearchCache(key tmdbSearchCacheKey, match *TMDBMatch, err error) {
	ttl := tmdbSearchCacheTTL
	if err != nil {
		// Never cache transient errors (429/5xx/network/ctx canceled); only short-cache deterministic no-match.
		if !errors.Is(err, errTMDBNoMatch) {
			return
		}
		ttl = tmdbSearchNotFoundTTL
	}
	now := c.nowTime()
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if c.cache == nil {
		c.cache = make(map[tmdbSearchCacheKey]tmdbSearchCacheEntry)
	}
	if len(c.cache) >= tmdbMaxCacheEntries {
		for k, v := range c.cache {
			if !now.Before(v.ExpiresAt) {
				delete(c.cache, k)
			}
		}
		if len(c.cache) >= tmdbMaxCacheEntries {
			clear(c.cache)
		}
	}
	c.cache[key] = tmdbSearchCacheEntry{
		Match:     cloneTMDBMatch(match),
		Err:       err,
		ExpiresAt: now.Add(ttl),
	}
}

func cloneTMDBMatch(match *TMDBMatch) *TMDBMatch {
	if match == nil {
		return nil
	}
	cloned := *match
	if match.Seasons != nil {
		cloned.Seasons = make([]TMDBSeasonSummary, len(match.Seasons))
		for i, s := range match.Seasons {
			if s.Episodes != nil {
				s.Episodes = append([]TMDBEpisodeSummary(nil), s.Episodes...)
			}
			cloned.Seasons[i] = s
		}
	}
	if match.GenreIDs != nil {
		cloned.GenreIDs = append([]int(nil), match.GenreIDs...)
	}
	if match.OriginCountry != nil {
		cloned.OriginCountry = append([]string(nil), match.OriginCountry...)
	}
	return &cloned
}

func (c *TMDBClient) searchUncached(ctx context.Context, mediaType, title string, year int) (*TMDBMatch, error) {
	candidates := tmdbTitleCandidates(title)
	searchYears := []int{0}
	if year > 0 {
		searchYears = []int{year, 0}
	}

	var lastErr error
	for _, searchYear := range searchYears {
		for _, candidate := range candidates {
			match, err := c.searchOne(ctx, mediaType, candidate, searchYear)
			if err == nil {
				return match, nil
			}
			if !errors.Is(err, errTMDBNoMatch) {
				return nil, err
			}
			lastErr = err
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("tmdb no %s match for %q", mediaType, title)
}

func (c *TMDBClient) searchOne(ctx context.Context, mediaType, title string, year int) (*TMDBMatch, error) {
	u, _ := url.Parse(fmt.Sprintf("/3/search/%s", mediaType))
	q := u.Query()
	q.Set("api_key", c.apiKey)
	q.Set("query", title)
	q.Set("language", c.language)
	q.Set("include_adult", "false")
	if c.region != "" {
		q.Set("region", c.region)
	}
	if year > 0 {
		if mediaType == "movie" {
			q.Set("year", strconv.Itoa(year))
		} else {
			q.Set("first_air_date_year", strconv.Itoa(year))
		}
	}
	u.RawQuery = q.Encode()

	var decoded tmdbSearchResp
	if err := c.doRequest(ctx, u.String(), &decoded); err != nil {
		return nil, fmt.Errorf("tmdb search %s %q: %w", mediaType, title, err)
	}
	if len(decoded.Results) == 0 {
		return nil, fmt.Errorf("tmdb no %s match for %q: %w", mediaType, title, errTMDBNoMatch)
	}

	best := bestTMDBSearchResult(decoded, mediaType, title, year)
	match := &TMDBMatch{
		ID:             best.ID,
		Type:           mediaType,
		Score:          best.Popularity + best.VoteAverage,
		AmbiguousCount: countSameTitleYearMatches(decoded, mediaType, title, year),
	}
	if cached, ok := c.cachedByID(mediaType, best.ID); ok {
		applyCachedTMDBMatch(match, cached)
	} else {
		bestTitle, bestYear, details := c.localizedTitle(ctx, mediaType, best.ID)
		if bestTitle != "" {
			match.Title = bestTitle
			match.Year = bestYear
		} else {
			if mediaType == "movie" {
				match.Title = best.Title
				match.Year = parseYear(best.ReleaseDate)
			} else {
				match.Title = best.Name
				match.Year = parseYear(best.FirstAirDate)
			}
		}
		if details != nil {
			fillTMDBDetails(match, details)
			if bestTitle != "" {
				c.storeByIDCache(mediaType, best.ID, match)
			}
		}
	}
	match.Confidence = inferMatchConfidence(match, title, year)
	return match, nil
}

func countSameTitleYearMatches(decoded tmdbSearchResp, mediaType, query string, year int) int {
	if year <= 0 || len(decoded.Results) <= 1 {
		return 0
	}
	normQuery := normalizedTMDBTitle(query)
	if normQuery == "" {
		return 0
	}
	count := 0
	for _, r := range decoded.Results {
		rt := r.Title
		ry := parseYear(r.ReleaseDate)
		if mediaType == "tv" {
			rt = r.Name
			ry = parseYear(r.FirstAirDate)
		}
		if ry == year && normalizedTMDBTitle(rt) == normQuery {
			count++
		}
	}
	return count
}

func fillTMDBDetails(match *TMDBMatch, details *tmdbDetailsResp) {
	if match == nil || details == nil {
		return
	}
	match.OriginalLanguage = strings.TrimSpace(details.OriginalLanguage)
	match.OriginCountry = cleanStringValues(details.OriginCountry)
	if details.Runtime > 0 {
		match.Runtime = details.Runtime
	}
	match.GenreIDs = match.GenreIDs[:0]
	for _, genre := range details.Genres {
		if genre.ID > 0 {
			match.GenreIDs = append(match.GenreIDs, genre.ID)
		}
	}
	match.Seasons = match.Seasons[:0]
	for _, season := range details.Seasons {
		match.Seasons = append(match.Seasons, TMDBSeasonSummary{
			Number:       season.SeasonNumber,
			Name:         strings.TrimSpace(season.Name),
			AirDateYear:  parseYear(season.AirDate),
			EpisodeCount: season.EpisodeCount,
		})
	}
}

func bestTMDBSearchResult(decoded tmdbSearchResp, mediaType, query string, year int) tmdbSearchResult {
	best := decoded.Results[0]
	bestScore := tmdbResultScore(best.Title, best.Name, mediaType, query, year, best.ReleaseDate, best.FirstAirDate, best.Popularity, best.VoteAverage) + tmdbResultOrderBonus(0)
	for i, result := range decoded.Results[1:] {
		score := tmdbResultScore(result.Title, result.Name, mediaType, query, year, result.ReleaseDate, result.FirstAirDate, result.Popularity, result.VoteAverage) + tmdbResultOrderBonus(i+1)
		if score > bestScore {
			best = result
			bestScore = score
		}
	}
	return best
}

func tmdbResultOrderBonus(index int) float64 {
	return 100 / float64(index+1)
}

func tmdbResultScore(title, name, mediaType, query string, year int, releaseDate, firstAirDate string, popularity, voteAverage float64) float64 {
	resultTitle := title
	resultYear := parseYear(releaseDate)
	if mediaType == "tv" {
		resultTitle = name
		resultYear = parseYear(firstAirDate)
	}
	score := popularity + voteAverage
	if year > 0 && resultYear == year {
		score += 25
	}
	if normalizedTMDBTitle(resultTitle) == normalizedTMDBTitle(query) {
		score += 200
	} else if strings.Contains(normalizedTMDBTitle(resultTitle), normalizedTMDBTitle(query)) {
		score += 100
	} else if strings.Contains(normalizedTMDBTitle(query), normalizedTMDBTitle(resultTitle)) {
		score += 50
	}
	return score
}

func normalizedTMDBTitle(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || isCJK(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (c *TMDBClient) localizedTitle(ctx context.Context, mediaType string, id int) (string, int, *tmdbDetailsResp) {
	priorityLangs := []string{"zh-CN", "zh-TW", "en-US"}

	for _, lang := range priorityLangs {
		details, err := c.details(ctx, mediaType, id, lang)
		if err != nil || details == nil {
			continue
		}
		title, _ := details.localizedAndOriginalTitle(mediaType)
		year := details.year(mediaType)
		if title == "" {
			continue
		}
		return title, year, details
	}

	return "", 0, nil
}

func (c *TMDBClient) details(ctx context.Context, mediaType string, id int, language string) (*tmdbDetailsResp, error) {
	path := fmt.Sprintf("/3/%s/%d", mediaType, id)
	q := url.Values{}
	q.Set("api_key", c.apiKey)
	q.Set("language", language)
	fullURL := path + "?" + q.Encode()

	var decoded tmdbDetailsResp
	if err := c.doRequest(ctx, fullURL, &decoded); err != nil {
		return nil, err
	}
	return &decoded, nil
}

func (c *TMDBClient) doRequest(ctx context.Context, pathAndQuery string, result interface{}) error {
	var lastErr error
	for _, host := range c.getActiveHosts() {
		if err := ctx.Err(); err != nil {
			return err
		}
		fullURL := host + pathAndQuery
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
		if err != nil {
			lastErr = err
			continue
		}
		resp, err := c.client.Do(req)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			statusErr := &tmdbHTTPStatusError{StatusCode: resp.StatusCode}
			lastErr = statusErr
			if !shouldRetryTMDBAlternateHost(resp.StatusCode) {
				return fmt.Errorf("tmdb request failed: %w", statusErr)
			}
			continue
		}
		if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
			resp.Body.Close()
			lastErr = err
			continue
		}
		resp.Body.Close()
		c.hostMu.Lock()
		c.activeHost = host
		c.hostMu.Unlock()
		return nil
	}
	return fmt.Errorf("tmdb request failed (tried all hosts): %w", lastErr)
}

func (c *TMDBClient) getActiveHosts() []string {
	c.hostMu.RLock()
	active := c.activeHost
	c.hostMu.RUnlock()
	if active == "" {
		return tmdbAPIHosts
	}
	inConfigured := false
	for _, h := range tmdbAPIHosts {
		if h == active {
			inConfigured = true
			break
		}
	}
	if !inConfigured {
		return []string{active}
	}
	if len(tmdbAPIHosts) <= 1 {
		return []string{active}
	}
	hosts := make([]string, 0, len(tmdbAPIHosts))
	hosts = append(hosts, active)
	for _, h := range tmdbAPIHosts {
		if h != active {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

func (d *tmdbDetailsResp) localizedAndOriginalTitle(mediaType string) (string, string) {
	if mediaType == "tv" {
		return strings.TrimSpace(d.Name), strings.TrimSpace(d.OriginalName)
	}
	return strings.TrimSpace(d.Title), strings.TrimSpace(d.OriginalTitle)
}

func (d *tmdbDetailsResp) year(mediaType string) int {
	if mediaType == "tv" {
		return parseYear(d.FirstAirDate)
	}
	return parseYear(d.ReleaseDate)
}

func tmdbTitleCandidates(title string) []string {
	title = strings.TrimSpace(title)
	if title == "" {
		return nil
	}
	var candidates []string
	candidates = append(candidates, tmdbAliasTitleCandidates(title)...)
	candidates = append(candidates, title)
	if stripped := stripCJKTrailingSeasonNumber(title); stripped != "" && stripped != title {
		candidates = append(candidates, stripped)
	}

	cjk := strings.TrimSpace(extractCJKTitle(title))
	latin := strings.TrimSpace(extractLatinTitle(title))
	if cjk != "" && cjk != title {
		candidates = append(candidates, cjk)
	}
	if latin != "" && latin != title {
		candidates = append(candidates, latin)
	}
	return uniqueStrings(candidates)
}

func stripCJKTrailingSeasonNumber(title string) string {
	title = strings.TrimSpace(title)
	runes := []rune(title)
	if len(runes) < 2 || !unicode.IsDigit(runes[len(runes)-1]) {
		return ""
	}
	i := len(runes) - 1
	for i >= 0 && unicode.IsDigit(runes[i]) {
		i--
	}
	if i < 0 || !isCJK(runes[i]) {
		return ""
	}
	return strings.TrimSpace(string(runes[:i+1]))
}

var tmdbAliasTitles = map[string][]string{
	"toukyouguuru":                       {"Tokyo Ghoul"},
	"wanpanman":                          {"One Punch Man"},
	"mobusaiko100":                       {"Mob Psycho 100"},
	"omoidewatookunosora":                {"Dareka no Manazashi", "Someone's Gaze"},
	"kimitonaminoninareru":               {"Kimi to Nami ni Noretara", "Ride Your Wave"},
	"eigatakagisan":                      {"Eiga Takagi san", "Teasing Master Takagi-san: The Movie", "Teasing Master Takagi-san Movie", "Karakai Jouzu no Takagi-san Movie"},
	"rurounikenshinmeijikenkakuromantan": {"Rurouni Kenshin"},
	"ryoumatheprinceoftennis":            {"The Prince of Tennis", "Tennis no Ouji-sama"},
	"theeternallove":                     {"Shuang Shi Chong Fei", "双世宠妃"},
}

func tmdbAliasTitleCandidates(title string) []string {
	return tmdbAliasTitles[normalizedTMDBTitle(title)]
}

func extractCJKTitle(title string) string {
	var b strings.Builder
	runes := []rune(title)
	i := 0
	for i < len(runes) {
		if isCJK(runes[i]) {
			b.WriteRune(runes[i])
			i++
			for i < len(runes) && unicode.IsDigit(runes[i]) {
				b.WriteRune(runes[i])
				i++
			}
		} else {
			i++
		}
	}
	return b.String()
}

func extractLatinTitle(title string) string {
	var tokens []string
	for _, token := range strings.Fields(title) {
		cleaned := cleanLatinToken(token)
		if cleaned != "" && hasASCIILetter(cleaned) {
			tokens = append(tokens, cleaned)
		}
	}
	return strings.Join(tokens, " ")
}

func cleanLatinToken(token string) string {
	var b strings.Builder
	for _, r := range token {
		if r <= unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func hasASCIILetter(s string) bool {
	for _, r := range s {
		if r <= unicode.MaxASCII && unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

func cleanStringValues(values []string) []string {
	cleaned := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		cleaned = append(cleaned, value)
	}
	return cleaned
}

func isCJK(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

func parseYear(date string) int {
	if len(date) < 4 {
		return 0
	}
	year, _ := strconv.Atoi(date[:4])
	return year
}
