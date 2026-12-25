package emby

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/httpx"
)

type Client struct {
	baseURL    string
	baseHost   string
	apiKey     string
	client     *http.Client
	longClient *http.Client
}

const (
	embyEpisodeFields       = "ProviderIds,Path,Size,MediaSources,MediaStreams,DateCreated,DateLastSaved"
	embyShadowEpisodeFields = "ProviderIds,Path,DateCreated,DateLastSaved"
)

type MediaFolder struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	Path  string   `json:"path"`
	Paths []string `json:"paths"`
}

type LibraryCover struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	ImageURL string `json:"image_url"`
}

type CoverAssets struct {
	BackgroundURL string   `json:"background_url"`
	Backdrops     []string `json:"backdrops"`
	Posters       []string `json:"posters"`
	Count         int      `json:"count"`
}

type AuthenticatedUser struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type User struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	IsDisabled      bool   `json:"is_disabled"`
	PrimaryImageTag string `json:"primary_image_tag,omitempty"`
}

type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type StopSessionAttempt struct {
	Method string `json:"method"`
	OK     bool   `json:"ok"`
	Status string `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
}

type StopSessionResult struct {
	OK             bool                 `json:"ok"`
	Verified       bool                 `json:"verified"`
	SessionStopped bool                 `json:"session_stopped"`
	Attempts       []StopSessionAttempt `json:"attempts"`
}

type EpisodeLibraryItem struct {
	ID                string            `json:"id"`
	Name              string            `json:"name"`
	SeriesID          string            `json:"series_id"`
	SeriesName        string            `json:"series_name"`
	ParentIndexNumber int               `json:"parent_index_number"`
	IndexNumber       int               `json:"index_number"`
	IndexNumberEnd    int               `json:"index_number_end,omitempty"`
	ProviderIDs       map[string]string `json:"provider_ids"`
	Path              string            `json:"path"`
	Size              int64             `json:"size"`
	MediaSources      []MediaSource     `json:"media_sources"`
	MediaStreams      []MediaStream     `json:"media_streams"`
	DateCreated       *time.Time        `json:"date_created"`
	DateLastSaved     *time.Time        `json:"date_last_saved"`
}

type ItemProviderIDs struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Type        string            `json:"type"`
	ProviderIDs map[string]string `json:"provider_ids"`
}

type MovieLibraryItem struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	ProviderIDs    map[string]string `json:"provider_ids"`
	Path           string            `json:"path"`
	Size           int64             `json:"size"`
	ProductionYear int               `json:"production_year"`
	MediaSources   []MediaSource     `json:"media_sources"`
	MediaStreams   []MediaStream     `json:"media_streams"`
	DateLastSaved  *time.Time        `json:"date_last_saved"`
}

type MediaSource struct {
	Path         string        `json:"path"`
	Size         int64         `json:"size"`
	MediaStreams []MediaStream `json:"media_streams"`
}

type MediaStream struct {
	Type         string `json:"type"`
	Codec        string `json:"codec"`
	Language     string `json:"language"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	VideoRange   string `json:"video_range"`
	BitDepth     int    `json:"bit_depth"`
	DisplayTitle string `json:"display_title"`
	IsExternal   bool   `json:"is_external"`
}

type rawMediaSource struct {
	Path         string           `json:"Path"`
	Size         int64            `json:"Size"`
	MediaStreams []rawMediaStream `json:"MediaStreams"`
}

type rawMediaStream struct {
	Type         string `json:"Type"`
	Codec        string `json:"Codec"`
	Language     string `json:"Language"`
	Width        int    `json:"Width"`
	Height       int    `json:"Height"`
	VideoRange   string `json:"VideoRange"`
	BitDepth     int    `json:"BitDepth"`
	DisplayTitle string `json:"DisplayTitle"`
	IsExternal   bool   `json:"IsExternal"`
}

type SeriesLibraryItem struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	ProviderIDs map[string]string `json:"provider_ids"`
}

type CollectionItem struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

type SearchItem struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Type           string `json:"type"`
	ProductionYear int    `json:"production_year"`
}

type Session struct {
	ID             string       `json:"Id"`
	UserID         string       `json:"UserId"`
	UserName       string       `json:"UserName"`
	Client         string       `json:"Client"`
	DeviceName     string       `json:"DeviceName"`
	DeviceID       string       `json:"DeviceId"`
	RemoteEndPoint string       `json:"RemoteEndPoint"`
	NowPlayingItem *SessionItem `json:"NowPlayingItem"`
	PlayState      PlayState    `json:"PlayState"`
}

type SessionItem struct {
	ID                string            `json:"Id"`
	Name              string            `json:"Name"`
	Type              string            `json:"Type"`
	SeriesID          string            `json:"SeriesId"`
	SeriesName        string            `json:"SeriesName"`
	ParentID          string            `json:"ParentId"`
	ParentThumbItemID string            `json:"ParentThumbItemId"`
	ImageTags         map[string]string `json:"ImageTags"`
	ParentIndexNumber int               `json:"ParentIndexNumber"`
	IndexNumber       int               `json:"IndexNumber"`
	ProductionYear    int               `json:"ProductionYear"`
	RunTimeTicks      int64             `json:"RunTimeTicks"`
	Path              string            `json:"Path"`
	Overview          string            `json:"Overview"`
	Container         string            `json:"Container"`
	Size              int64             `json:"Size"`
	Bitrate           int64             `json:"Bitrate"`
	BitRate           int64             `json:"BitRate"`
}

type PlayState struct {
	PositionTicks int64  `json:"PositionTicks"`
	IsPaused      bool   `json:"IsPaused"`
	MediaSourceID string `json:"MediaSourceId"`
	PlayMethod    string `json:"PlayMethod"`
}

func NewClient(baseURL, apiKey string) *Client {
	cleanBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	baseHost := ""
	if parsed, err := url.Parse(cleanBase); err == nil {
		baseHost = parsed.Host
	}
	return &Client{
		baseURL:    cleanBase,
		baseHost:   baseHost,
		apiKey:     strings.TrimSpace(apiKey),
		client:     httpx.NewClient(20 * time.Second),
		longClient: httpx.NewClient(60 * time.Second),
	}
}

func (c *Client) Configured() bool {
	return c.baseURL != "" && c.apiKey != ""
}

func (c *Client) PrimaryImageURL(itemID string) string {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" || c.baseURL == "" {
		return ""
	}
	return c.endpoint("/Items/" + url.PathEscape(itemID) + "/Images/Primary")
}

func (c *Client) PrimaryImageURLWithOptions(itemID, tag string, maxHeight int) string {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" || c.baseURL == "" {
		return ""
	}
	path := "/Items/" + url.PathEscape(itemID) + "/Images/Primary"
	values := url.Values{}
	if tag != "" {
		values.Set("tag", tag)
	}
	if maxHeight > 0 {
		values.Set("maxHeight", fmt.Sprintf("%d", maxHeight))
	}
	values.Set("quality", "90")
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	return c.endpoint(path)
}

func (c *Client) BackdropImageURLWithOptions(itemID, tag string, index, maxHeight int) string {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" || c.baseURL == "" {
		return ""
	}
	if index < 0 {
		index = 0
	}
	path := fmt.Sprintf("/Items/%s/Images/Backdrop/%d", url.PathEscape(itemID), index)
	values := url.Values{}
	if tag != "" {
		values.Set("tag", tag)
	}
	if maxHeight > 0 {
		values.Set("maxHeight", fmt.Sprintf("%d", maxHeight))
	}
	values.Set("quality", "90")
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	return c.endpoint(path)
}

func (c *Client) BackdropImageURL(itemID string) string {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" || c.baseURL == "" {
		return ""
	}
	return c.endpoint("/Items/" + url.PathEscape(itemID) + "/Images/Backdrop/0")
}

func (c *Client) LibraryCovers(ctx context.Context) ([]LibraryCover, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("Emby 未配置")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Library/VirtualFolders"), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw []struct {
		ItemID         string `json:"ItemId"`
		Name           string `json:"Name"`
		CollectionType string `json:"CollectionType"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	libraries := make([]LibraryCover, 0, len(raw))
	for _, item := range raw {
		if strings.TrimSpace(item.ItemID) == "" {
			continue
		}
		libraries = append(libraries, LibraryCover{
			ID:       item.ItemID,
			Name:     item.Name,
			Type:     item.CollectionType,
			ImageURL: c.PrimaryImageURLWithOptions(item.ItemID, "", 300),
		})
	}
	return libraries, nil
}

func (c *Client) CoverAssets(ctx context.Context, libraryID, mode string, posterLimit, backdropLimit int) (*CoverAssets, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("Emby 未配置")
	}
	libraryID = strings.TrimSpace(libraryID)
	if libraryID == "" {
		return nil, fmt.Errorf("媒体库 ID 为空")
	}
	if posterLimit < 0 {
		posterLimit = 0
	}
	if posterLimit > 40 {
		posterLimit = 40
	}
	if backdropLimit < 0 {
		backdropLimit = 0
	}
	if backdropLimit > 8 {
		backdropLimit = 8
	}
	assets := &CoverAssets{}
	count, _ := c.libraryItemCount(ctx, libraryID)
	assets.Count = count
	if backdropLimit > 0 {
		backdrops, err := c.libraryImageURLs(ctx, libraryID, "Backdrop", backdropLimit, mode)
		if err != nil {
			return nil, err
		}
		assets.Backdrops = backdrops
		if len(backdrops) > 0 {
			assets.BackgroundURL = backdrops[0]
		}
	}
	if posterLimit > 0 {
		posters, err := c.libraryImageURLs(ctx, libraryID, "Primary", posterLimit, mode)
		if err != nil {
			return nil, err
		}
		assets.Posters = posters
	}
	return assets, nil
}

func (c *Client) libraryImageURLs(ctx context.Context, libraryID, imageType string, limit int, mode string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Items"), nil)
	if err != nil {
		return nil, err
	}
	q := req.URL.Query()
	q.Set("ParentId", libraryID)
	q.Set("Recursive", "true")
	q.Set("IncludeItemTypes", "Movie,Series")
	q.Set("Fields", "ImageTags,BackdropImageTags")
	q.Set("ImageTypes", imageType)
	q.Set("Limit", fmt.Sprintf("%d", maxInt(limit+10, 30)))
	if strings.EqualFold(mode, "latest") {
		q.Set("SortBy", "DateCreated")
		q.Set("SortOrder", "Descending")
	} else {
		q.Set("SortBy", "Random")
	}
	req.URL.RawQuery = q.Encode()
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw struct {
		Items []struct {
			ID                string            `json:"Id"`
			ImageTags         map[string]string `json:"ImageTags"`
			BackdropImageTags []string          `json:"BackdropImageTags"`
		} `json:"Items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	var urls []string
	for _, item := range raw.Items {
		if imageType == "Backdrop" {
			if len(item.BackdropImageTags) > 0 {
				urls = append(urls, c.BackdropImageURLWithOptions(item.ID, item.BackdropImageTags[0], 0, 1080))
			}
		} else if tag := item.ImageTags["Primary"]; tag != "" {
			urls = append(urls, c.PrimaryImageURLWithOptions(item.ID, tag, 700))
		}
		if len(urls) >= limit {
			break
		}
	}
	return urls, nil
}

func (c *Client) libraryItemCount(ctx context.Context, libraryID string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Items"), nil)
	if err != nil {
		return 0, err
	}
	q := req.URL.Query()
	q.Set("ParentId", libraryID)
	q.Set("Recursive", "true")
	q.Set("IncludeItemTypes", "Movie,Series")
	q.Set("Limit", "1")
	req.URL.RawQuery = q.Encode()
	resp, err := c.do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw struct {
		TotalRecordCount int `json:"TotalRecordCount"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return 0, err
	}
	return raw.TotalRecordCount, nil
}

func (c *Client) DownloadImage(ctx context.Context, imageURL string) ([]byte, string, error) {
	if strings.TrimSpace(imageURL) == "" {
		return nil, "", fmt.Errorf("图片地址为空")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("Emby 图片 HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
	if err != nil {
		return nil, "", err
	}
	contentType := resp.Header.Get("Content-Type")
	return body, contentType, nil
}

func (c *Client) UploadPrimaryImage(ctx context.Context, itemID string, image []byte, contentType string) error {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return fmt.Errorf("Emby 项目 ID 为空")
	}
	if len(image) == 0 {
		return fmt.Errorf("封面图片为空")
	}
	if strings.TrimSpace(contentType) == "" {
		contentType = "image/jpeg"
	}
	path := "/Items/" + url.PathEscape(itemID) + "/Images/Primary"
	if err := c.postImage(ctx, path, []byte(base64.StdEncoding.EncodeToString(image)), contentType); err == nil {
		return nil
	}
	return c.postImage(ctx, path, image, contentType)
}

func (c *Client) postImage(ctx context.Context, path string, body []byte, contentType string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(path), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	return nil
}

func (c *Client) RefreshLibrary(ctx context.Context) error {
	return c.post(ctx, "/Library/Refresh", nil)
}

// MediaUpdateItem represents a single path update item for Emby's /Library/Media/Updated endpoint.
type MediaUpdateItem struct {
	Path       string `json:"Path"`
	UpdateType string `json:"UpdateType"`
}

func (c *Client) MediaUpdated(ctx context.Context, path, updateType string) error {
	return c.MediaUpdatedBatch(ctx, []MediaUpdateItem{{
		Path:       path,
		UpdateType: updateType,
	}})
}

// MediaUpdatedBatch sends multiple path update notifications to Emby in a single HTTP request.
func (c *Client) MediaUpdatedBatch(ctx context.Context, updates []MediaUpdateItem) error {
	if len(updates) == 0 {
		return nil
	}
	filtered := make([]MediaUpdateItem, 0, len(updates))
	for _, u := range updates {
		p := strings.TrimSpace(u.Path)
		if p == "" {
			continue
		}
		filtered = append(filtered, MediaUpdateItem{
			Path:       p,
			UpdateType: u.UpdateType,
		})
	}
	if len(filtered) == 0 {
		return nil
	}
	payload := map[string]any{
		"Updates": filtered,
	}
	return c.post(ctx, "/Library/Media/Updated", payload)
}

func (c *Client) VirtualFolders(ctx context.Context) ([]MediaFolder, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Library/VirtualFolders"), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw []struct {
		ItemID         string   `json:"ItemId"`
		ID             string   `json:"Id"`
		GUID           string   `json:"Guid"`
		Name           string   `json:"Name"`
		Path           string   `json:"Path"`
		Locations      []string `json:"Locations"`
		LibraryOptions struct {
			PathInfos []struct {
				Path string `json:"Path"`
			} `json:"PathInfos"`
		} `json:"LibraryOptions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	folders := make([]MediaFolder, 0, len(raw))
	for _, item := range raw {
		paths := appendUniqueNonEmpty(nil, item.Locations...)
		for _, pi := range item.LibraryOptions.PathInfos {
			paths = appendUniqueNonEmpty(paths, pi.Path)
		}
		paths = appendUniqueNonEmpty(paths, item.Path)
		id := firstNonEmpty([]string{
			strings.TrimSpace(item.ItemID),
			strings.TrimSpace(item.ID),
			strings.TrimSpace(item.GUID),
		})
		folders = append(folders, MediaFolder{
			ID:    id,
			Name:  item.Name,
			Path:  firstNonEmpty(paths),
			Paths: paths,
		})
	}
	return folders, nil
}

func (c *Client) MediaFolders(ctx context.Context) ([]MediaFolder, error) {
	vfolders, verr := c.VirtualFolders(ctx)
	if verr == nil && len(vfolders) > 0 && hasAnyMediaFolderPath(vfolders) {
		return vfolders, nil
	}
	if verr != nil && ctx.Err() != nil {
		return nil, verr
	}
	mfolders, merr := c.mediaFoldersLegacy(ctx)
	if merr == nil {
		if len(mfolders) > 0 && (verr != nil || len(vfolders) == 0 || hasAnyMediaFolderPath(mfolders)) {
			return mfolders, nil
		}
		if verr == nil {
			return vfolders, nil
		}
		return mfolders, nil
	}
	if verr == nil {
		return vfolders, nil
	}
	return nil, merr
}

func (c *Client) mediaFoldersLegacy(ctx context.Context) ([]MediaFolder, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Library/MediaFolders"), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw struct {
		Items []struct {
			ID                string   `json:"Id"`
			Name              string   `json:"Name"`
			Path              string   `json:"Path"`
			Locations         []string `json:"Locations"`
			PhysicalLocations []string `json:"PhysicalLocations"`
		} `json:"Items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	folders := make([]MediaFolder, 0, len(raw.Items))
	for _, item := range raw.Items {
		paths := appendUniqueNonEmpty(nil, item.Locations...)
		paths = appendUniqueNonEmpty(paths, item.PhysicalLocations...)
		paths = appendUniqueNonEmpty(paths, item.Path)
		folders = append(folders, MediaFolder{ID: item.ID, Name: item.Name, Path: firstNonEmpty(paths), Paths: paths})
	}
	return folders, nil
}

func appendUniqueNonEmpty(dst []string, values ...string) []string {
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		dup := false
		for _, existing := range dst {
			if existing == value {
				dup = true
				break
			}
		}
		if !dup {
			dst = append(dst, value)
		}
	}
	return dst
}

func hasAnyMediaFolderPath(folders []MediaFolder) bool {
	for _, folder := range folders {
		if len(folder.Paths) > 0 || strings.TrimSpace(folder.Path) != "" {
			return true
		}
	}
	return false
}

func (c *Client) TVEpisodes(ctx context.Context, updatedAfter *time.Time) ([]EpisodeLibraryItem, error) {
	return c.tvEpisodes(ctx, updatedAfter, "", embyEpisodeFields)
}

func (c *Client) TVEpisodesInLibrary(ctx context.Context, updatedAfter *time.Time, libraryID string) ([]EpisodeLibraryItem, error) {
	return c.tvEpisodes(ctx, updatedAfter, strings.TrimSpace(libraryID), embyEpisodeFields)
}

func (c *Client) TVEpisodesForShadow(ctx context.Context, updatedAfter *time.Time) ([]EpisodeLibraryItem, error) {
	return c.tvEpisodes(ctx, updatedAfter, "", embyShadowEpisodeFields)
}

func (c *Client) TVEpisodesBySeriesIDForShadow(ctx context.Context, seriesID string) ([]EpisodeLibraryItem, error) {
	seriesID = strings.TrimSpace(seriesID)
	if seriesID == "" {
		return nil, fmt.Errorf("Emby series id is empty")
	}
	return c.tvEpisodes(ctx, nil, seriesID, embyShadowEpisodeFields)
}

func (c *Client) TVEpisodesBySeriesID(ctx context.Context, seriesID string) ([]EpisodeLibraryItem, error) {
	seriesID = strings.TrimSpace(seriesID)
	if seriesID == "" {
		return nil, fmt.Errorf("Emby series id is empty")
	}
	return c.tvEpisodes(ctx, nil, seriesID, embyEpisodeFields)
}

func (c *Client) TVEpisodesByTMDBID(ctx context.Context, tmdbID int) ([]EpisodeLibraryItem, error) {
	if tmdbID <= 0 {
		return nil, fmt.Errorf("TMDB ID is empty")
	}
	series, err := c.SeriesByTMDBID(ctx, tmdbID)
	if err != nil {
		return nil, err
	}
	var episodes []EpisodeLibraryItem
	seen := make(map[string]bool)
	for _, item := range series {
		seriesID := strings.TrimSpace(item.ID)
		if seriesID == "" || embySeriesTMDBID(item.ProviderIDs) != tmdbID {
			continue
		}
		items, err := c.TVEpisodesBySeriesID(ctx, seriesID)
		if err != nil {
			return nil, err
		}
		for _, episode := range items {
			if seen[episode.ID] {
				continue
			}
			seen[episode.ID] = true
			episodes = append(episodes, episode)
		}
	}
	return episodes, nil
}

func (c *Client) SeriesByTMDBID(ctx context.Context, tmdbID int) ([]SeriesLibraryItem, error) {
	if tmdbID <= 0 {
		return nil, fmt.Errorf("TMDB ID is empty")
	}
	return c.series(ctx, tmdbID, nil)
}

func (c *Client) tvEpisodes(ctx context.Context, updatedAfter *time.Time, parentID, fields string) ([]EpisodeLibraryItem, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("Emby 未配置")
	}
	const pageSize = 500
	var items []EpisodeLibraryItem
	seenIDs := make(map[string]struct{})
	for start := 0; ; start += pageSize {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Items"), nil)
		if err != nil {
			return nil, err
		}
		q := req.URL.Query()
		q.Set("Recursive", "true")
		q.Set("IncludeItemTypes", "Episode")
		q.Set("Fields", fields)
		q.Set("SortBy", "SeriesName,ParentIndexNumber,IndexNumber,DateCreated")
		q.Set("SortOrder", "Ascending,Ascending,Ascending,Ascending")
		q.Set("StartIndex", fmt.Sprintf("%d", start))
		q.Set("Limit", fmt.Sprintf("%d", pageSize))
		if parentID != "" {
			q.Set("ParentId", parentID)
		}
		if updatedAfter != nil && !updatedAfter.IsZero() {
			q.Set("MinDateLastSaved", updatedAfter.UTC().Format(time.RFC3339))
		}
		req.URL.RawQuery = q.Encode()
		req.Header.Set("X-Emby-Token", c.apiKey)
		resp, err := c.doLong(req)
		if err != nil {
			return nil, err
		}
		var raw struct {
			Items []struct {
				ID                string            `json:"Id"`
				Name              string            `json:"Name"`
				SeriesID          string            `json:"SeriesId"`
				SeriesName        string            `json:"SeriesName"`
				ParentIndexNumber *int              `json:"ParentIndexNumber"`
				IndexNumber       int               `json:"IndexNumber"`
				IndexNumberEnd    int               `json:"IndexNumberEnd"`
				ProviderIDs       map[string]string `json:"ProviderIds"`
				Path              string            `json:"Path"`
				Size              int64             `json:"Size"`
				MediaSources      []rawMediaSource  `json:"MediaSources"`
				MediaStreams      []rawMediaStream  `json:"MediaStreams"`
				DateCreated       *time.Time        `json:"DateCreated"`
				DateLastSaved     *time.Time        `json:"DateLastSaved"`
			} `json:"Items"`
			TotalRecordCount int `json:"TotalRecordCount"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&raw)
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
		}
		if decodeErr != nil {
			return nil, decodeErr
		}
		for _, item := range raw.Items {
			id := strings.TrimSpace(item.ID)
			if id == "" || item.IndexNumber <= 0 {
				continue
			}
			// 显式标为第 0 季（Specials）或负数的剧集跳过；
			// 若单季剧在 Emby 中缺失 ParentIndexNumber 字段（nil），则兜底归入第 1 季避免漏集。
			seasonNumber := 1
			if item.ParentIndexNumber != nil {
				seasonNumber = *item.ParentIndexNumber
				if seasonNumber <= 0 {
					continue
				}
			}
			if _, dup := seenIDs[id]; dup {
				continue
			}
			seenIDs[id] = struct{}{}
			items = append(items, EpisodeLibraryItem{
				ID:                id,
				Name:              item.Name,
				SeriesID:          item.SeriesID,
				SeriesName:        item.SeriesName,
				ParentIndexNumber: seasonNumber,
				IndexNumber:       item.IndexNumber,
				IndexNumberEnd:    item.IndexNumberEnd,
				ProviderIDs:       item.ProviderIDs,
				Path:              item.Path,
				Size:              item.Size,
				MediaSources:      convertEmbyMediaSources(item.MediaSources),
				MediaStreams:      convertEmbyMediaStreams(item.MediaStreams),
				DateCreated:       item.DateCreated,
				DateLastSaved:     item.DateLastSaved,
			})
		}
		if len(raw.Items) < pageSize || (raw.TotalRecordCount > 0 && start+len(raw.Items) >= raw.TotalRecordCount) {
			break
		}
	}
	return items, nil
}

func embySeriesTMDBID(providerIDs map[string]string) int {
	for key, value := range providerIDs {
		if !strings.EqualFold(key, "Tmdb") {
			continue
		}
		id, _ := strconv.Atoi(strings.TrimSpace(value))
		return id
	}
	return 0
}

func convertEmbyMediaSources(raw []rawMediaSource) []MediaSource {
	out := make([]MediaSource, 0, len(raw))
	for _, source := range raw {
		out = append(out, MediaSource{
			Path:         source.Path,
			Size:         source.Size,
			MediaStreams: convertEmbyMediaStreams(source.MediaStreams),
		})
	}
	return out
}

func convertEmbyMediaStreams(raw []rawMediaStream) []MediaStream {
	out := make([]MediaStream, 0, len(raw))
	for _, stream := range raw {
		out = append(out, MediaStream{
			Type:         stream.Type,
			Codec:        stream.Codec,
			Language:     stream.Language,
			Width:        stream.Width,
			Height:       stream.Height,
			VideoRange:   stream.VideoRange,
			BitDepth:     stream.BitDepth,
			DisplayTitle: stream.DisplayTitle,
			IsExternal:   stream.IsExternal,
		})
	}
	return out
}

func (c *Client) ItemsProviderIDs(ctx context.Context, itemIDs []string) (map[string]*ItemProviderIDs, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("Emby 未配置")
	}
	ids := cleanIDs(itemIDs)
	out := make(map[string]*ItemProviderIDs, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	const batchSize = 100
	for start := 0; start < len(ids); start += batchSize {
		end := start + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[start:end]
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Items"), nil)
		if err != nil {
			return nil, err
		}
		q := req.URL.Query()
		q.Set("Ids", strings.Join(batch, ","))
		q.Set("Fields", "ProviderIds")
		req.URL.RawQuery = q.Encode()
		req.Header.Set("X-Emby-Token", c.apiKey)
		resp, err := c.doLong(req)
		if err != nil {
			return nil, err
		}
		var raw struct {
			Items []struct {
				ID          string            `json:"Id"`
				Name        string            `json:"Name"`
				Type        string            `json:"Type"`
				ProviderIDs map[string]string `json:"ProviderIds"`
			} `json:"Items"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&raw)
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
		}
		if decodeErr != nil {
			return nil, decodeErr
		}
		for _, item := range raw.Items {
			id := strings.TrimSpace(item.ID)
			if id == "" {
				continue
			}
			out[id] = &ItemProviderIDs{
				ID:          id,
				Name:        item.Name,
				Type:        item.Type,
				ProviderIDs: item.ProviderIDs,
			}
		}
	}
	return out, nil
}

func (c *Client) ItemProviderIDs(ctx context.Context, itemID string) (*ItemProviderIDs, error) {
	itemID = strings.TrimSpace(itemID)
	if !c.Configured() {
		return nil, fmt.Errorf("Emby 未配置")
	}
	if itemID == "" {
		return nil, fmt.Errorf("Emby item id is empty")
	}
	items, err := c.ItemsProviderIDs(ctx, []string{itemID})
	if err != nil {
		return nil, err
	}
	item, ok := items[itemID]
	if !ok {
		return nil, fmt.Errorf("Emby item %s not found", itemID)
	}
	return item, nil
}

func (c *Client) Movies(ctx context.Context, updatedAfter *time.Time, parentID string) ([]MovieLibraryItem, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("Emby 未配置")
	}
	const pageSize = 500
	var items []MovieLibraryItem
	for start := 0; ; start += pageSize {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Items"), nil)
		if err != nil {
			return nil, err
		}
		q := req.URL.Query()
		q.Set("Recursive", "true")
		q.Set("IncludeItemTypes", "Movie")
		q.Set("Fields", "ProviderIds,Path,Size,ProductionYear,MediaSources,MediaStreams,DateLastSaved")
		q.Set("StartIndex", fmt.Sprintf("%d", start))
		q.Set("Limit", fmt.Sprintf("%d", pageSize))
		if strings.TrimSpace(parentID) != "" {
			q.Set("ParentId", strings.TrimSpace(parentID))
		}
		if updatedAfter != nil && !updatedAfter.IsZero() {
			q.Set("MinDateLastSaved", updatedAfter.UTC().Format(time.RFC3339))
		}
		req.URL.RawQuery = q.Encode()
		req.Header.Set("X-Emby-Token", c.apiKey)
		resp, err := c.do(req)
		if err != nil {
			return nil, err
		}
		var raw struct {
			Items []struct {
				ID             string            `json:"Id"`
				Name           string            `json:"Name"`
				ProviderIDs    map[string]string `json:"ProviderIds"`
				Path           string            `json:"Path"`
				Size           int64             `json:"Size"`
				ProductionYear int               `json:"ProductionYear"`
				MediaSources   []rawMediaSource  `json:"MediaSources"`
				MediaStreams   []rawMediaStream  `json:"MediaStreams"`
				DateLastSaved  *time.Time        `json:"DateLastSaved"`
			} `json:"Items"`
			TotalRecordCount int `json:"TotalRecordCount"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&raw)
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
		}
		if decodeErr != nil {
			return nil, decodeErr
		}
		for _, item := range raw.Items {
			if strings.TrimSpace(item.ID) == "" {
				continue
			}
			items = append(items, MovieLibraryItem{
				ID:             item.ID,
				Name:           item.Name,
				ProviderIDs:    item.ProviderIDs,
				Path:           item.Path,
				Size:           item.Size,
				ProductionYear: item.ProductionYear,
				MediaSources:   convertEmbyMediaSources(item.MediaSources),
				MediaStreams:   convertEmbyMediaStreams(item.MediaStreams),
				DateLastSaved:  item.DateLastSaved,
			})
		}
		if len(raw.Items) < pageSize || (raw.TotalRecordCount > 0 && start+len(raw.Items) >= raw.TotalRecordCount) {
			break
		}
	}
	return items, nil
}

func (c *Client) MovieExistsByTMDBID(ctx context.Context, tmdbID int) (bool, error) {
	if !c.Configured() {
		return false, fmt.Errorf("Emby 未配置")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Items"), nil)
	if err != nil {
		return false, err
	}
	q := req.URL.Query()
	q.Set("Recursive", "true")
	q.Set("IncludeItemTypes", "Movie")
	q.Set("AnyProviderIdEquals", fmt.Sprintf("Tmdb.%d", tmdbID))
	q.Set("Fields", "ProviderIds")
	q.Set("Limit", "1")
	req.URL.RawQuery = q.Encode()
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var result struct {
		Items []json.RawMessage `json:"Items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return false, err
	}
	return len(result.Items) > 0, nil
}

func (c *Client) SearchByName(ctx context.Context, name, mediaType string, year int, ignorePlayed bool, userID string) (*SearchItem, error) {
	name = strings.TrimSpace(name)
	mediaType = strings.TrimSpace(mediaType)
	if !c.Configured() {
		return nil, fmt.Errorf("Emby 未配置")
	}
	if name == "" {
		return nil, fmt.Errorf("媒体名称不能为空")
	}
	if ignorePlayed && strings.TrimSpace(userID) == "" {
		return nil, fmt.Errorf("忽略已播放需要配置 Emby 用户 ID")
	}
	itemType := "Movie"
	if mediaType == "tv" {
		itemType = "Series"
	}
	if item, err := c.searchByName(ctx, name, itemType, "", ignorePlayed, userID); err != nil || item != nil {
		return item, err
	}
	if year > 0 && itemType == "Movie" {
		years := fmt.Sprintf("%d,%d,%d", year-1, year, year+1)
		return c.searchByName(ctx, name, itemType, years, ignorePlayed, userID)
	}
	return nil, nil
}

func (c *Client) searchByName(ctx context.Context, name, itemType, years string, ignorePlayed bool, userID string) (*SearchItem, error) {
	path := "/Items"
	if ignorePlayed {
		path = "/Users/" + url.PathEscape(strings.TrimSpace(userID)) + "/Items"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint(path), nil)
	if err != nil {
		return nil, err
	}
	q := req.URL.Query()
	q.Set("Recursive", "true")
	q.Set("IncludeItemTypes", itemType)
	q.Set("SearchTerm", name)
	if years != "" {
		q.Set("Years", years)
	}
	if ignorePlayed {
		q.Set("Filters", "IsUnplayed")
	}
	req.URL.RawQuery = q.Encode()
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw struct {
		Items []struct {
			ID             string `json:"Id"`
			Name           string `json:"Name"`
			Type           string `json:"Type"`
			ProductionYear int    `json:"ProductionYear"`
		} `json:"Items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	searchName := strings.ToLower(name)
	for _, item := range raw.Items {
		itemName := strings.TrimSpace(item.Name)
		if item.ID == "" || itemName == "" {
			continue
		}
		if itemName == name || strings.Contains(strings.ToLower(itemName), searchName) {
			return &SearchItem{
				ID:             item.ID,
				Name:           item.Name,
				Type:           item.Type,
				ProductionYear: item.ProductionYear,
			}, nil
		}
	}
	return nil, nil
}

func (c *Client) Series(ctx context.Context) ([]SeriesLibraryItem, error) {
	return c.series(ctx, 0, nil)
}

func (c *Client) SeriesUpdatedAfter(ctx context.Context, updatedAfter *time.Time) ([]SeriesLibraryItem, error) {
	return c.series(ctx, 0, updatedAfter)
}

func (c *Client) series(ctx context.Context, tmdbID int, updatedAfter *time.Time) ([]SeriesLibraryItem, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("Emby 未配置")
	}
	const pageSize = 500
	var items []SeriesLibraryItem
	seenIDs := make(map[string]struct{})
	for start := 0; ; start += pageSize {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Items"), nil)
		if err != nil {
			return nil, err
		}
		q := req.URL.Query()
		q.Set("Recursive", "true")
		q.Set("IncludeItemTypes", "Series")
		q.Set("Fields", "ProviderIds")
		q.Set("SortBy", "SortName,DateCreated")
		q.Set("SortOrder", "Ascending,Ascending")
		if tmdbID > 0 {
			q.Set("AnyProviderIdEquals", fmt.Sprintf("Tmdb.%d", tmdbID))
		}
		if updatedAfter != nil && !updatedAfter.IsZero() {
			q.Set("MinDateLastSaved", updatedAfter.UTC().Format(time.RFC3339))
		}
		q.Set("StartIndex", fmt.Sprintf("%d", start))
		q.Set("Limit", fmt.Sprintf("%d", pageSize))
		req.URL.RawQuery = q.Encode()
		req.Header.Set("X-Emby-Token", c.apiKey)
		resp, err := c.doLong(req)
		if err != nil {
			return nil, err
		}
		var raw struct {
			Items []struct {
				ID          string            `json:"Id"`
				Name        string            `json:"Name"`
				ProviderIDs map[string]string `json:"ProviderIds"`
			} `json:"Items"`
			TotalRecordCount int `json:"TotalRecordCount"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&raw)
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
		}
		if decodeErr != nil {
			return nil, decodeErr
		}
		for _, item := range raw.Items {
			id := strings.TrimSpace(item.ID)
			if id == "" {
				continue
			}
			if _, dup := seenIDs[id]; dup {
				continue
			}
			seenIDs[id] = struct{}{}
			items = append(items, SeriesLibraryItem{ID: id, Name: item.Name, ProviderIDs: item.ProviderIDs})
		}
		if len(raw.Items) < pageSize || (raw.TotalRecordCount > 0 && start+len(raw.Items) >= raw.TotalRecordCount) {
			break
		}
	}
	return items, nil
}

func (c *Client) FindCollection(ctx context.Context, name string) (*CollectionItem, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("Emby 未配置")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("合集名称不能为空")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Items"), nil)
	if err != nil {
		return nil, err
	}
	q := req.URL.Query()
	q.Set("Recursive", "true")
	q.Set("IncludeItemTypes", "BoxSet")
	q.Set("SearchTerm", name)
	q.Set("Limit", "50")
	req.URL.RawQuery = q.Encode()
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw struct {
		Items []struct {
			ID   string `json:"Id"`
			Name string `json:"Name"`
			Type string `json:"Type"`
		} `json:"Items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	for _, item := range raw.Items {
		if strings.EqualFold(strings.TrimSpace(item.Name), name) && strings.TrimSpace(item.ID) != "" {
			return &CollectionItem{ID: item.ID, Name: item.Name, Type: item.Type}, nil
		}
	}
	return nil, nil
}

func (c *Client) CreateCollection(ctx context.Context, name string, itemIDs []string) (*CollectionItem, error) {
	if !c.Configured() {
		return nil, fmt.Errorf("Emby 未配置")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("合集名称不能为空")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/Collections"), nil)
	if err != nil {
		return nil, err
	}
	q := req.URL.Query()
	q.Set("Name", name)
	if len(itemIDs) > 0 {
		q.Set("Ids", strings.Join(itemIDs, ","))
	}
	req.URL.RawQuery = q.Encode()
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw struct {
		ID   string `json:"Id"`
		Name string `json:"Name"`
		Type string `json:"Type"`
	}
	if resp.ContentLength != 0 {
		_ = json.NewDecoder(resp.Body).Decode(&raw)
	}
	if strings.TrimSpace(raw.ID) == "" {
		return c.FindCollection(ctx, name)
	}
	return &CollectionItem{ID: raw.ID, Name: firstNonEmpty([]string{raw.Name, name}), Type: raw.Type}, nil
}

func (c *Client) CollectionItems(ctx context.Context, collectionID string) ([]CollectionItem, error) {
	collectionID = strings.TrimSpace(collectionID)
	if collectionID == "" {
		return nil, fmt.Errorf("合集 ID 不能为空")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Items"), nil)
	if err != nil {
		return nil, err
	}
	q := req.URL.Query()
	q.Set("ParentId", collectionID)
	q.Set("Fields", "BasicSyncInfo")
	q.Set("Limit", "1000")
	req.URL.RawQuery = q.Encode()
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw struct {
		Items []struct {
			ID   string `json:"Id"`
			Name string `json:"Name"`
			Type string `json:"Type"`
		} `json:"Items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	items := make([]CollectionItem, 0, len(raw.Items))
	for _, item := range raw.Items {
		if strings.TrimSpace(item.ID) == "" {
			continue
		}
		items = append(items, CollectionItem{ID: item.ID, Name: item.Name, Type: item.Type})
	}
	return items, nil
}

func (c *Client) AddCollectionItems(ctx context.Context, collectionID string, itemIDs []string) error {
	collectionID = strings.TrimSpace(collectionID)
	itemIDs = cleanIDs(itemIDs)
	if collectionID == "" {
		return fmt.Errorf("合集 ID 不能为空")
	}
	if len(itemIDs) == 0 {
		return nil
	}
	return c.post(ctx, "/Collections/"+url.PathEscape(collectionID)+"/Items?Ids="+url.QueryEscape(strings.Join(itemIDs, ",")), nil)
}

func (c *Client) RemoveCollectionItems(ctx context.Context, collectionID string, itemIDs []string) error {
	collectionID = strings.TrimSpace(collectionID)
	itemIDs = cleanIDs(itemIDs)
	if collectionID == "" {
		return fmt.Errorf("合集 ID 不能为空")
	}
	if len(itemIDs) == 0 {
		return nil
	}
	return c.post(ctx, "/Collections/"+url.PathEscape(collectionID)+"/Items/Delete?Ids="+url.QueryEscape(strings.Join(itemIDs, ",")), nil)
}

func (c *Client) Sessions(ctx context.Context) ([]Session, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Sessions"), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var sessions []Session
	if err := json.NewDecoder(resp.Body).Decode(&sessions); err != nil {
		return nil, err
	}
	return sessions, nil
}

func (c *Client) Users(ctx context.Context) ([]User, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Users"), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw []struct {
		ID              string `json:"Id"`
		Name            string `json:"Name"`
		PrimaryImageTag string `json:"PrimaryImageTag"`
		Policy          struct {
			IsDisabled bool `json:"IsDisabled"`
		} `json:"Policy"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	users := make([]User, 0, len(raw))
	for _, item := range raw {
		if strings.TrimSpace(item.ID) == "" {
			continue
		}
		users = append(users, User{ID: item.ID, Name: item.Name, IsDisabled: item.Policy.IsDisabled, PrimaryImageTag: item.PrimaryImageTag})
	}
	return users, nil
}

func (c *Client) User(ctx context.Context, userID string) (*User, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, fmt.Errorf("Emby 用户 ID 为空")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Users/"+url.PathEscape(userID)), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw struct {
		ID              string `json:"Id"`
		Name            string `json:"Name"`
		PrimaryImageTag string `json:"PrimaryImageTag"`
		Policy          struct {
			IsDisabled bool `json:"IsDisabled"`
		} `json:"Policy"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	return &User{ID: raw.ID, Name: raw.Name, IsDisabled: raw.Policy.IsDisabled, PrimaryImageTag: raw.PrimaryImageTag}, nil
}

func (c *Client) UserAvatar(ctx context.Context, userID, tag string) ([]byte, string, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, "", fmt.Errorf("Emby 用户 ID 为空")
	}
	path := "/Users/" + url.PathEscape(userID) + "/Images/Primary"
	query := url.Values{}
	if strings.TrimSpace(tag) != "" {
		query.Set("tag", strings.TrimSpace(tag))
	}
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint(path), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20+1))
	if err != nil {
		return nil, "", err
	}
	if len(body) > 10<<20 {
		return nil, "", fmt.Errorf("Emby 用户头像超过 10 MB")
	}
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = http.DetectContentType(body)
	}
	if !strings.HasPrefix(strings.ToLower(contentType), "image/") {
		return nil, "", fmt.Errorf("Emby 用户头像返回类型无效")
	}
	return body, contentType, nil
}

func (c *Client) ServerInfo(ctx context.Context) (*ServerInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/System/Info"), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw struct {
		ServerName   string `json:"ServerName"`
		FriendlyName string `json:"FriendlyName"`
		Version      string `json:"Version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	return &ServerInfo{
		Name:    firstNonEmpty([]string{raw.ServerName, raw.FriendlyName}),
		Version: strings.TrimSpace(raw.Version),
	}, nil
}

func (c *Client) DisableUser(ctx context.Context, userID string) error {
	return c.SetUserDisabled(ctx, userID, true)
}

func (c *Client) StopSession(ctx context.Context, sessionID string) (StopSessionResult, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return StopSessionResult{
			Attempts: []StopSessionAttempt{{Method: "missing-session-id", OK: false, Error: "empty session id"}},
		}, fmt.Errorf("Emby Session ID 为空")
	}
	escaped := url.PathEscape(sessionID)
	endpoints := []struct {
		path    string
		payload any
	}{
		{path: "/Sessions/" + escaped + "/Playing/Stop"},
		{path: "/Sessions/" + escaped + "/Command/Stop"},
		{path: "/Sessions/" + escaped + "/Command", payload: map[string]string{"Name": "Stop"}},
		{path: "/Sessions/" + escaped + "/Logout"},
	}

	result := StopSessionResult{}
	for _, endpoint := range endpoints {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		attempt := StopSessionAttempt{Method: strings.TrimPrefix(endpoint.path, "/")}
		if err := c.post(ctx, endpoint.path, endpoint.payload); err != nil {
			attempt.Error = err.Error()
			result.Attempts = append(result.Attempts, attempt)
			continue
		}
		attempt.OK = true
		result.Attempts = append(result.Attempts, attempt)
		result.OK = true
		if err := sleepWithContext(ctx, 1200*time.Millisecond); err != nil {
			return result, err
		}
		active, verifyErr := c.sessionActive(ctx, sessionID)
		if verifyErr != nil {
			result.Verified = false
			continue
		}
		result.Verified = true
		if !active {
			result.SessionStopped = true
			return result, nil
		}
		if err := sleepWithContext(ctx, 300*time.Millisecond); err != nil {
			return result, err
		}
	}

	active, verifyErr := c.sessionActive(ctx, sessionID)
	if verifyErr == nil {
		result.Verified = true
		result.SessionStopped = !active
		if result.SessionStopped {
			result.OK = true
		}
	}
	return result, nil
}

func (c *Client) sessionActive(ctx context.Context, sessionID string) (bool, error) {
	sessions, err := c.Sessions(ctx)
	if err != nil {
		return true, err
	}
	for _, session := range sessions {
		if session.ID == sessionID && session.NowPlayingItem != nil {
			return true, nil
		}
	}
	return false, nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Client) SetUserDisabled(ctx context.Context, userID string, disabled bool) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return fmt.Errorf("Emby 用户 ID 为空")
	}
	policy := map[string]any{}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Users/"+url.PathEscape(userID)), nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw struct {
		Policy map[string]any `json:"Policy"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return err
	}
	if raw.Policy != nil {
		policy = raw.Policy
	}
	policy["IsDisabled"] = disabled
	return c.post(ctx, "/Users/"+url.PathEscape(userID)+"/Policy", policy)
}

// SetUserLibraryPolicy 更新指定 Emby 用户的媒体库可见范围（全库或指定库列表）。
func (c *Client) SetUserLibraryPolicy(ctx context.Context, userID string, enableAllFolders bool, enabledFolderIDs []string) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return fmt.Errorf("Emby 用户 ID 为空")
	}
	policy := map[string]any{}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Users/"+url.PathEscape(userID)), nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw struct {
		Policy map[string]any `json:"Policy"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return err
	}
	if raw.Policy != nil {
		policy = raw.Policy
	}
	policy["EnableAllFolders"] = enableAllFolders
	if enableAllFolders {
		policy["EnabledFolders"] = []string{}
	} else {
		clean := make([]string, 0, len(enabledFolderIDs))
		for _, id := range enabledFolderIDs {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				clean = append(clean, trimmed)
			}
		}
		policy["EnabledFolders"] = clean
	}
	return c.post(ctx, "/Users/"+url.PathEscape(userID)+"/Policy", policy)
}

// DeleteUser 删除指定 Emby 用户（用于邀请注册中途策略写入失败时的回滚）。
func (c *Client) DeleteUser(ctx context.Context, userID string) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return fmt.Errorf("Emby 用户 ID 为空")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.endpoint("/Users/"+url.PathEscape(userID)), nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	return nil
}

// ItemDetailMeta 是用于片头片尾匹配的单条目元数据快照。
type ItemDetailMeta struct {
	ID            string
	Type          string
	Name          string
	SeriesID      string
	SeriesName    string
	SeasonNumber  int
	EpisodeNumber int
	IMDBID        string
	TMDBID        int
	TVDBID        int
	RunTimeMs     int64
}

// ItemDetailMetadata 查询单个 Emby 条目及其所属剧集的 IMDB / TMDB / TVDB ProviderIds 与季集号。
// 对于 Episode，必须优先采用父 Series 的剧集级 ProviderIds，避免单集自身 ID 覆盖剧集 ID 导致外部源 404 或季标失配。
func (c *Client) ItemDetailMetadata(ctx context.Context, itemID string) (*ItemDetailMeta, error) {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return nil, fmt.Errorf("Emby 条目 ID 为空")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Items"), nil)
	if err != nil {
		return nil, err
	}
	q := req.URL.Query()
	q.Set("Ids", itemID)
	q.Set("Fields", "ProviderIds,SeriesId,SeriesName,ParentIndexNumber,IndexNumber,RunTimeTicks")
	req.URL.RawQuery = q.Encode()
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw struct {
		Items []struct {
			ID                string            `json:"Id"`
			Type              string            `json:"Type"`
			Name              string            `json:"Name"`
			SeriesID          string            `json:"SeriesId"`
			SeriesName        string            `json:"SeriesName"`
			ParentIndexNumber int               `json:"ParentIndexNumber"`
			IndexNumber       int               `json:"IndexNumber"`
			RunTimeTicks      int64             `json:"RunTimeTicks"`
			ProviderIds       map[string]string `json:"ProviderIds"`
		} `json:"Items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	if len(raw.Items) == 0 {
		return nil, nil
	}
	it := raw.Items[0]
	meta := &ItemDetailMeta{
		ID:            it.ID,
		Type:          it.Type,
		Name:          it.Name,
		SeriesID:      it.SeriesID,
		SeriesName:    it.SeriesName,
		SeasonNumber:  it.ParentIndexNumber,
		EpisodeNumber: it.IndexNumber,
		IMDBID:        providerIDIgnoreCase(it.ProviderIds, "Imdb"),
		TMDBID:        parseIntSafe(providerIDIgnoreCase(it.ProviderIds, "Tmdb")),
		TVDBID:        parseIntSafe(providerIDIgnoreCase(it.ProviderIds, "Tvdb")),
		RunTimeMs:     it.RunTimeTicks / 10_000,
	}
	// Episode 在 Emby 中往往自带「单集级」IMDb/TMDB ID，必须始终查询父 Series 并优先采用剧集级 ID
	if strings.EqualFold(meta.Type, "Episode") && meta.SeriesID != "" {
		if seriesMeta, err := c.ItemProviderIDs(ctx, meta.SeriesID); err == nil && seriesMeta != nil {
			if imdb := providerIDIgnoreCase(seriesMeta.ProviderIDs, "Imdb"); imdb != "" {
				meta.IMDBID = imdb
			}
			if tmdb := parseIntSafe(providerIDIgnoreCase(seriesMeta.ProviderIDs, "Tmdb")); tmdb > 0 {
				meta.TMDBID = tmdb
			}
			if tvdb := parseIntSafe(providerIDIgnoreCase(seriesMeta.ProviderIDs, "Tvdb")); tvdb > 0 {
				meta.TVDBID = tvdb
			}
		}
	}
	return meta, nil
}

func providerIDIgnoreCase(m map[string]string, target string) string {
	for k, v := range m {
		if strings.EqualFold(strings.TrimSpace(k), target) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseIntSafe(raw string) int {
	n := 0
	for _, ch := range strings.TrimSpace(raw) {
		if ch < '0' || ch > '9' {
			return 0
		}
		n = n*10 + int(ch-'0')
	}
	return n
}

func (c *Client) UpdateUser(ctx context.Context, userID, name string) error {
	userID = strings.TrimSpace(userID)
	name = strings.TrimSpace(name)
	if userID == "" || name == "" {
		return fmt.Errorf("Emby 用户名不能为空")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/Users/"+url.PathEscape(userID)), nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return err
	}
	payload["Name"] = name
	return c.post(ctx, "/Users/"+url.PathEscape(userID), payload)
}

func (c *Client) CreateUser(ctx context.Context, username, password string) (*User, error) {
	username = strings.TrimSpace(username)
	password = strings.TrimSpace(password)
	if username == "" {
		return nil, fmt.Errorf("Emby 用户名不能为空")
	}
	if password == "" {
		return nil, fmt.Errorf("Emby 密码不能为空")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/Users/New"), nil)
	if err != nil {
		return nil, err
	}
	q := req.URL.Query()
	q.Set("Name", username)
	req.URL.RawQuery = q.Encode()
	req.Header.Set("X-Emby-Token", c.apiKey)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw struct {
		ID   string `json:"Id"`
		Name string `json:"Name"`
	}
	if resp.ContentLength != 0 {
		_ = json.NewDecoder(resp.Body).Decode(&raw)
	}
	userID := strings.TrimSpace(raw.ID)
	if userID == "" {
		users, err := c.Users(ctx)
		if err != nil {
			return nil, fmt.Errorf("创建用户成功但获取用户 ID 失败: %w", err)
		}
		for _, user := range users {
			if strings.EqualFold(strings.TrimSpace(user.Name), username) {
				userID = user.ID
				break
			}
		}
	}
	if userID == "" {
		return nil, fmt.Errorf("创建用户成功但未获取到用户 ID")
	}
	if err := c.UpdateUserPassword(ctx, userID, password); err != nil {
		return nil, fmt.Errorf("用户已创建，但设置密码失败: %w", err)
	}
	return &User{ID: userID, Name: firstNonEmpty([]string{raw.Name, username})}, nil
}

func (c *Client) UpdateUserPassword(ctx context.Context, userID, password string) error {
	userID = strings.TrimSpace(userID)
	password = strings.TrimSpace(password)
	if userID == "" || password == "" {
		return fmt.Errorf("Emby 密码不能为空")
	}
	payload := map[string]string{
		"NewPw": password,
	}
	return c.post(ctx, "/Users/"+url.PathEscape(userID)+"/Password", payload)
}

func (c *Client) AuthenticateByName(ctx context.Context, username, password string) (*AuthenticatedUser, error) {
	payload := map[string]string{
		"Username": username,
		"Pw":       password,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/Users/AuthenticateByName"), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Authorization", `MediaBrowser Client="Hexgate", Device="Hexgate", DeviceId="hexgate", Version="1.0"`)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("Emby 用户名或密码错误")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	var raw struct {
		User struct {
			ID   string `json:"Id"`
			Name string `json:"Name"`
		} `json:"User"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	if raw.User.ID == "" {
		return nil, fmt.Errorf("Emby 登录响应缺少用户 ID")
	}
	return &AuthenticatedUser{ID: raw.User.ID, Name: firstNonEmpty([]string{raw.User.Name, username})}, nil
}

func (c *Client) post(ctx context.Context, path string, payload any) error {
	var body *bytes.Reader
	if payload == nil {
		body = bytes.NewReader(nil)
	} else {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(path), body)
	if err != nil {
		return err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Emby HTTP %d", resp.StatusCode)
	}
	return nil
}

func (c *Client) endpoint(path string) string {
	u := c.baseURL + path
	sep := "?"
	if strings.Contains(u, "?") {
		sep = "&"
	}
	return u + sep + "api_key=" + url.QueryEscape(c.apiKey)
}

type redactedRequestError struct {
	err     error
	secrets []string
}

func (e redactedRequestError) Error() string {
	message := e.err.Error()
	for _, secret := range e.secrets {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[REDACTED]")
		}
	}
	return message
}

func (e redactedRequestError) Unwrap() error { return e.err }

func (c *Client) do(req *http.Request) (*http.Response, error) {
	return c.doWithClient(c.client, req)
}

func (c *Client) doLong(req *http.Request) (*http.Response, error) {
	hc := c.longClient
	if hc == nil {
		hc = c.client
	}
	return c.doWithClient(hc, req)
}

func (c *Client) doWithClient(hc *http.Client, req *http.Request) (*http.Response, error) {
	baseHost := c.baseHost
	if baseHost == "" && c.baseURL != "" {
		if target, err := url.Parse(c.baseURL); err == nil {
			baseHost = target.Host
		}
	}
	if baseHost != "" && strings.EqualFold(req.URL.Host, baseHost) {
		if strings.Contains(req.URL.RawQuery, "api_key=") {
			query := req.URL.Query()
			query.Del("api_key")
			req.URL.RawQuery = query.Encode()
		}
		req.Header.Set("X-Emby-Token", c.apiKey)
	}
	resp, err := hc.Do(req)
	if err == nil {
		return resp, nil
	}
	return nil, redactedRequestError{
		err:     err,
		secrets: []string{url.QueryEscape(c.apiKey), c.apiKey},
	}
}

func firstNonEmpty(values []string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func cleanIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}
