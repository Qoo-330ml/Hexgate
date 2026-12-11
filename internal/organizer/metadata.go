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
	downloads := []struct {
		enabled bool
		path    string
		name    string
	}{
		{cfg.Poster, details.PosterPath, "poster.jpg"},
		{cfg.Backdrop, details.BackdropPath, "fanart.jpg"},
	}
	if cfg.Logo && len(details.Images.Logos) > 0 {
		downloads = append(downloads, struct {
			enabled bool
			path    string
			name    string
		}{true, details.Images.Logos[0].FilePath, "logo.png"})
	}
	for _, item := range downloads {
		if !item.enabled || item.path == "" {
			continue
		}
		if err := downloadMetadataImage(ctx, tmdb.client, tmdbImageBaseURL+item.path, filepath.Join(rootDir, item.name)); err != nil {
			return err
		}
	}
	if cfg.Banner || cfg.Thumb || cfg.Disc {
		if err := downloadFanartImages(ctx, tmdb.client, cfg, match, details, rootDir); err != nil {
			return err
		}
	}
	return nil
}

func (c *TMDBClient) metadataDetails(ctx context.Context, mediaType string, id int) (*metadataDetails, error) {
	cacheKey := fmt.Sprintf("%s:%d", mediaType, id)
	c.cacheMu.RLock()
	cached := c.metadataCache[cacheKey]
	c.cacheMu.RUnlock()
	if cached != nil {
		return cached, nil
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
	c.cacheMu.Lock()
	if c.metadataCache == nil {
		c.metadataCache = make(map[string]*metadataDetails)
	}
	c.metadataCache[cacheKey] = &details
	c.cacheMu.Unlock()
	return &details, nil
}

func (c *TMDBClient) episodeMetadata(ctx context.Context, id, season, episode int) (*episodeMetadata, error) {
	cacheKey := fmt.Sprintf("%d:%d:%d", id, season, episode)
	c.cacheMu.RLock()
	cached := c.episodeCache[cacheKey]
	c.cacheMu.RUnlock()
	if cached != nil {
		return cached, nil
	}
	q := url.Values{}
	q.Set("api_key", c.apiKey)
	q.Set("language", c.language)
	q.Set("append_to_response", "credits")
	var details episodeMetadata
	if err := c.doRequest(ctx, fmt.Sprintf("/3/tv/%d/season/%d/episode/%d?%s", id, season, episode, q.Encode()), &details); err != nil {
		return nil, fmt.Errorf("获取 TMDB 分集元数据失败: %w", err)
	}
	c.cacheMu.Lock()
	if c.episodeCache == nil {
		c.episodeCache = make(map[string]*episodeMetadata)
	}
	c.episodeCache[cacheKey] = &details
	c.cacheMu.Unlock()
	return &details, nil
}

func writeMetadataNFO(ctx context.Context, tmdb *TMDBClient, details *metadataDetails, match *TMDBMatch, videoPath string, parsed ParsedName) error {
	actors := localizedActors(ctx, tmdb, details.Credits.Cast)
	directors := crewNames(details.Credits.Crew, "Director")
	if match.Type == "tv" {
		showNFO := nfoVideo{
			XMLName:       xml.Name{Local: "tvshow"},
			Title:         firstNonEmptyMetadata(details.Name, match.Title),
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
		if err := writeXMLFile(filepath.Join(filepath.Dir(filepath.Dir(videoPath)), "tvshow.nfo"), showNFO); err != nil {
			return err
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
			ShowTitle: showNFO.Title,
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
	c.cacheMu.RLock()
	cached, ok := c.personNameCache[id]
	c.cacheMu.RUnlock()
	if ok {
		return cached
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
	c.cacheMu.Lock()
	if c.personNameCache == nil {
		c.personNameCache = make(map[int]string)
	}
	c.personNameCache[id] = name
	c.cacheMu.Unlock()
	return name
}

func downloadFanartImages(ctx context.Context, client *http.Client, cfg gcfg.LocalMetadataConfig, match *TMDBMatch, details *metadataDetails, rootDir string) error {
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
	reqURL := fmt.Sprintf("%s/%s/%d?api_key=%s", fanartAPIBaseURL, kind, id, url.QueryEscape(cfg.FanartAPIKey))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Fanart.tv HTTP %d", resp.StatusCode)
	}
	var payload fanartResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return err
	}
	choices := []struct {
		enabled bool
		keys    []string
		name    string
	}{
		{cfg.Banner, []string{"moviebanner", "tvbanner"}, "banner.jpg"},
		{cfg.Thumb, []string{"moviethumb", "tvthumb"}, "thumb.jpg"},
		{cfg.Disc, []string{"moviedisc"}, "disc.png"},
	}
	for _, choice := range choices {
		if !choice.enabled {
			continue
		}
		imageURL := firstFanartURL(payload, choice.keys...)
		if imageURL == "" {
			continue
		}
		if err := downloadMetadataImage(ctx, client, imageURL, filepath.Join(rootDir, choice.name)); err != nil {
			return err
		}
	}
	return nil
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
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return os.WriteFile(path, append([]byte(xml.Header), data...), 0644)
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
