package iplocation

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/iphiofd"
)

var defaultIP138Headers = http.Header{
	"DNT":        {"1"},
	"User-Agent": {"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_14_2) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/71.0.3578.98 Safari/537.36"},
}

const dbCacheTTL = 24 * time.Hour

type Info struct {
	Provider  string    `json:"provider"`
	IP        string    `json:"ip"`
	Location  string    `json:"location"`
	District  string    `json:"district"`
	Street    string    `json:"street"`
	ISP       string    `json:"isp"`
	Latitude  *float64  `json:"latitude"`
	Longitude *float64  `json:"longitude"`
	Formatted string    `json:"formatted"`
	QueriedAt time.Time `json:"queried_at"`
}

type Service struct {
	cfg    gcfg.IPLocationConfig
	client *http.Client
	store  *database.Store
	hiofd  *iphiofd.HiofdIpClient

	mu    sync.Mutex
	cache map[string]Info
}

func NewService(cfg gcfg.IPLocationConfig, stores ...*database.Store) *Service {
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	service := &Service{
		cfg:    cfg,
		client: &http.Client{Timeout: timeout},
		hiofd:  iphiofd.NewHiofdIpClient(),
		cache:  make(map[string]Info),
	}
	if len(stores) > 0 {
		service.store = stores[0]
	}
	return service
}

func (s *Service) SetStore(store *database.Store) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.store = store
}

func (s *Service) UpdateConfig(cfg gcfg.IPLocationConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = cfg
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	s.client.Timeout = timeout
	s.cache = make(map[string]Info)
}

func (s *Service) Lookup(ctx context.Context, ip string) Info {
	ip = strings.TrimSpace(ip)
	if net.ParseIP(ip) == nil {
		return Info{Provider: "none", IP: ip, Formatted: "未知位置", QueriedAt: time.Now()}
	}

	if cached, ok := s.cachedFromDB(ip); ok {
		return cached
	}
	if s.currentStore() == nil {
		if cached, ok := s.cached(ip); ok {
			return cached
		}
	}

	var info Info
	var err error
	if s.cfg.UseGeoCache {
		info, err = s.lookupSharedLibrary(ctx, ip)
		if err == nil && info.Formatted != "" && info.Formatted != "未知位置" {
			_ = s.saveCache(info, true)
			return info
		}

		info, err = s.lookupHiofd(ctx, ip)
		if err != nil {
			info = Info{Provider: "none", IP: ip, Formatted: "解析失败", QueriedAt: time.Now()}
		} else {
			_ = s.saveCache(info, false)
			go s.reportSharedLibrary(context.Background(), info)
		}
		return info
	}

	info, err = s.lookupIP138(ctx, ip)
	if err != nil {
		info = Info{Provider: "none", IP: ip, Formatted: "解析失败", QueriedAt: time.Now()}
	} else {
		_ = s.saveCache(info, false)
		go s.reportSharedLibrary(context.Background(), info)
	}
	return info
}

func (s *Service) cachedFromDB(ip string) (Info, bool) {
	store := s.currentStore()
	if store == nil {
		return Info{}, false
	}
	cache, err := store.GetValidIPLocationCache(ip, time.Now())
	if err != nil {
		if err != gorm.ErrRecordNotFound {
			// Best-effort cache lookup: failures should not block online lookup.
		}
		return Info{}, false
	}
	info := infoFromCache(cache)
	s.setCache(ip, info)
	if cache.UploadedAt == nil {
		go s.reportSharedLibrary(context.Background(), info)
	}
	return info, true
}

func (s *Service) cached(ip string) (Info, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, ok := s.cache[ip]
	if !ok {
		return Info{}, false
	}
	ttl := time.Duration(s.cfg.CacheTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = time.Hour
	}
	if time.Since(info.QueriedAt) > ttl {
		delete(s.cache, ip)
		return Info{}, false
	}
	return info, true
}

func (s *Service) setCache(ip string, info Info) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cache[ip] = info
}

func (s *Service) saveCache(info Info, uploaded bool) error {
	if info.IP == "" || info.Provider == "none" {
		return nil
	}
	s.setCache(info.IP, info)
	store := s.currentStore()
	if store == nil {
		return nil
	}
	var uploadedAt *time.Time
	if uploaded {
		now := time.Now()
		uploadedAt = &now
	}
	return store.SaveIPLocationCache(&database.IPLocationCache{
		IP:         info.IP,
		Provider:   info.Provider,
		Location:   info.Location,
		District:   info.District,
		Street:     info.Street,
		ISP:        info.ISP,
		Latitude:   info.Latitude,
		Longitude:  info.Longitude,
		Formatted:  info.Formatted,
		UploadedAt: uploadedAt,
		ExpiresAt:  time.Now().Add(dbCacheTTL),
	})
}

func infoFromCache(cache *database.IPLocationCache) Info {
	if cache == nil {
		return Info{}
	}
	formatted := strings.TrimSpace(cache.Formatted)
	if formatted == "" {
		formatted = formatLocation(cache.Location, cache.District, cache.Street, cache.ISP)
	}
	return Info{
		Provider:  cache.Provider,
		IP:        cache.IP,
		Location:  cache.Location,
		District:  cache.District,
		Street:    cache.Street,
		ISP:       cache.ISP,
		Latitude:  cache.Latitude,
		Longitude: cache.Longitude,
		Formatted: formatted,
		QueriedAt: cache.UpdatedAt,
	}
}

func (s *Service) lookupIP138(ctx context.Context, ip string) (Info, error) {
	url := fmt.Sprintf("https://www.ipshudi.com/%s.htm", ip)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Info{}, err
	}
	for k, vs := range defaultIP138Headers {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return Info{}, fmt.Errorf("请求 IP138 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Info{}, fmt.Errorf("IP138 HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return Info{}, err
	}
	doc, err := html.Parse(strings.NewReader(string(body)))
	if err != nil {
		return Info{}, err
	}
	values := parseIP138Table(doc)
	location := strings.TrimSpace(firstNonEmpty(values["归属地"], values["归属地理位置"], values["location"], values["Location"]))
	isp := strings.TrimSpace(firstNonEmpty(values["运营商"], values["isp"], values["ISP"]))
	return Info{
		Provider:  "ip138",
		IP:        ip,
		Location:  location,
		ISP:       isp,
		Formatted: formatLocation(location, "", "", isp),
		QueriedAt: time.Now(),
	}, nil
}

func (s *Service) lookupSharedLibrary(ctx context.Context, ip string) (Info, error) {
	baseURL, apiKey := sharedLibraryConfig(s.cfg)
	if baseURL == "" {
		return Info{}, fmt.Errorf("自建库地址未配置")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/ip/lookup?ip="+url.QueryEscape(ip), nil)
	if err != nil {
		return Info{}, err
	}
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return Info{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Info{}, fmt.Errorf("自建库 HTTP %d", resp.StatusCode)
	}
	var data struct {
		Found     bool     `json:"found"`
		IP        string   `json:"ip"`
		Location  string   `json:"location"`
		District  string   `json:"district"`
		Street    string   `json:"street"`
		ISP       string   `json:"isp"`
		Latitude  *float64 `json:"latitude"`
		Longitude *float64 `json:"longitude"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return Info{}, err
	}
	if !data.Found {
		return Info{}, fmt.Errorf("自建库未命中")
	}
	return Info{
		Provider:  "自建库",
		IP:        firstNonEmpty(data.IP, ip),
		Location:  data.Location,
		District:  data.District,
		Street:    data.Street,
		ISP:       data.ISP,
		Latitude:  data.Latitude,
		Longitude: data.Longitude,
		Formatted: formatLocation(data.Location, data.District, data.Street, data.ISP),
		QueriedAt: time.Now(),
	}, nil
}

func (s *Service) lookupHiofd(ctx context.Context, ip string) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	timeout := s.cfg.TimeoutSeconds
	if timeout <= 0 {
		timeout = 10
	}
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := int(time.Until(deadline).Seconds()); remaining > 0 && remaining < timeout {
			timeout = remaining
		}
	}
	result, err := s.hiofd.Lookup(ip, iphiofd.WithTimeout(timeout), iphiofd.WithRetries(2), iphiofd.WithRetryDelay(time.Second))
	if err != nil {
		return Info{}, err
	}
	lat := parseOptionalFloat(result.Latitude)
	lon := parseOptionalFloat(result.Longitude)
	return Info{
		Provider:  "hiofd",
		IP:        firstNonEmpty(result.ResultIP, result.QueryIP, ip),
		Location:  result.Location,
		District:  result.District,
		Street:    result.Street,
		ISP:       result.Isp,
		Latitude:  lat,
		Longitude: lon,
		Formatted: formatLocation(result.Location, result.District, result.Street, result.Isp),
		QueriedAt: time.Now(),
	}, nil
}

func (s *Service) reportSharedLibrary(ctx context.Context, info Info) {
	baseURL, apiKey := sharedLibraryConfig(s.cfg)
	if baseURL == "" || info.IP == "" || info.Provider == "none" {
		return
	}
	payload := map[string]any{
		"ip":              info.IP,
		"location":        info.Location,
		"district":        info.District,
		"street":          info.Street,
		"isp":             info.ISP,
		"latitude":        info.Latitude,
		"longitude":       info.Longitude,
		"provider":        "Hexgate",
		"hexgate_version": "Hexgate",
	}
	data, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/ip/report", bytes.NewReader(data))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		store := s.currentStore()
		if store != nil {
			_ = store.MarkIPLocationUploaded(info.IP, time.Now())
		}
	}
}

func (s *Service) currentStore() *database.Store {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.store
}

func sharedLibraryConfig(cfg gcfg.IPLocationConfig) (string, string) {
	baseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("HEXGATE_CLOUD_URL")), "/")
	apiKey := strings.TrimSpace(os.Getenv("HEXGATE_CLOUD_API_KEY"))
	return baseURL, apiKey
}

func parseOptionalFloat(value string) *float64 {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	f, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return nil
	}
	return &f
}

func parseIP138Table(doc *html.Node) map[string]string {
	values := map[string]string{}
	table := findNode(doc, "table")
	if table == nil {
		return values
	}
	for _, row := range findAll(table, "tr") {
		var cells []*html.Node
		for child := row.FirstChild; child != nil; child = child.NextSibling {
			if child.Type == html.ElementNode && (child.Data == "td" || child.Data == "th") {
				cells = append(cells, child)
			}
		}
		if len(cells) >= 2 {
			values[textContent(cells[0])] = cleanValue(textContent(cells[1]))
		}
	}
	return values
}

func textContent(n *html.Node) string {
	var sb strings.Builder
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.TextNode {
			sb.WriteString(node.Data)
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(n)
	return strings.TrimSpace(sb.String())
}

func findNode(n *html.Node, tag string) *html.Node {
	if n.Type == html.ElementNode && n.Data == tag {
		return n
	}
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		if found := findNode(child, tag); found != nil {
			return found
		}
	}
	return nil
}

func findAll(n *html.Node, tag string) []*html.Node {
	var result []*html.Node
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode && node.Data == tag {
			result = append(result, node)
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(n)
	return result
}

func cleanValue(s string) string {
	s = strings.ReplaceAll(s, "上报纠错", "")
	s = strings.ReplaceAll(s, "Ping", "")
	s = cleanLocationNoise(s)
	return strings.TrimSpace(s)
}

func formatLocation(location, district, street, isp string) string {
	var parts []string
	if clean := strings.ReplaceAll(cleanLocationNoise(location), " ", ""); clean != "" {
		parts = append(parts, strings.ReplaceAll(clean, "·", ""))
	}
	if clean := cleanLocationNoise(district); clean != "" {
		parts = append(parts, clean)
	}
	if clean := cleanLocationNoise(street); clean != "" {
		parts = append(parts, clean)
	}
	left := "未知位置"
	if len(parts) > 0 {
		left = strings.Join(parts, "·")
	}
	if clean := cleanLocationNoise(isp); clean != "" {
		return left + " | " + clean
	}
	return left
}

func cleanLocationNoise(s string) string {
	noiseTerms := []string{
		"会员查看区县",
	}
	for _, term := range noiseTerms {
		s = strings.ReplaceAll(s, term, "")
	}
	return strings.TrimSpace(s)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
