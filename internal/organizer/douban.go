package organizer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultDoubanBaseURL = "https://m.douban.com/rexxar/api/v2"
	doubanFreshTTL       = 6 * time.Hour
	doubanNegativeTTL    = 1 * time.Hour
)

// DoubanSubject 表示豆瓣移动端的精简条目信息（用于辅助 TMDB 消歧与中文演职员补齐）。
type DoubanSubject struct {
	ID            string   `json:"id"`
	Title         string   `json:"title"`
	OriginalTitle string   `json:"original_title"`
	Year          int      `json:"year"`
	MediaType     string   `json:"media_type"`
	CastCN        []string `json:"cast_cn,omitempty"`
}

type doubanCacheEntry struct {
	subject   *DoubanSubject
	expiresAt time.Time
}

type DoubanClient struct {
	baseURL string
	client  *http.Client
	mu      sync.RWMutex
	cache   map[string]doubanCacheEntry
}

func NewDoubanClient() *DoubanClient {
	return &DoubanClient{
		baseURL: defaultDoubanBaseURL,
		client:  &http.Client{Timeout: 8 * time.Second},
		cache:   make(map[string]doubanCacheEntry),
	}
}

var doubanPlaceholderRoles = map[string]bool{
	"演员": true, "配音": true, "配音演员": true, "导演": true, "编剧": true, "制片人": true, "主演": true,
	"actor": true, "actress": true, "voice": true, "director": true, "writer": true, "producer": true,
}

var doubanLatinTailRE = regexp.MustCompile(`\s+[A-Za-z][A-Za-z0-9 .'’\-]*$`)

// CleanDoubanCharacterRole 清洗豆瓣演职员角色名：保留中文角色名并剥离末尾冗余英文/职业占位词。
func CleanDoubanCharacterRole(role string) string {
	role = strings.TrimSpace(role)
	if role == "" {
		return ""
	}
	if hasCJKChar(role) {
		role = strings.TrimSpace(doubanLatinTailRE.ReplaceAllString(role, ""))
	}
	if doubanPlaceholderRoles[strings.ToLower(role)] {
		return ""
	}
	return role
}

func (c *DoubanClient) SearchSubject(ctx context.Context, query, mediaType string) (*DoubanSubject, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("empty query")
	}
	cacheKey := strings.ToLower(mediaType) + "|" + strings.ToLower(query)
	now := time.Now()
	c.mu.RLock()
	if cached, ok := c.cache[cacheKey]; ok && now.Before(cached.expiresAt) {
		c.mu.RUnlock()
		if cached.subject == nil {
			return nil, fmt.Errorf("douban negative cache hit")
		}
		return cached.subject, nil
	}
	c.mu.RUnlock()

	searchType := "movie"
	if mediaType == "tv" {
		searchType = "tv"
	}
	endpoint := fmt.Sprintf("%s/search?q=%s&type=%s", strings.TrimRight(c.baseURL, "/"), url.QueryEscape(query), searchType)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X)")
	req.Header.Set("Referer", "https://m.douban.com/")

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("douban HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, err
	}

	var decoded struct {
		Subjects struct {
			Items []struct {
				TargetType string `json:"target_type"`
				Target     struct {
					ID            string `json:"id"`
					Title         string `json:"title"`
					OriginalTitle string `json:"original_title"`
					Year          string `json:"year"`
				} `json:"target"`
			} `json:"items"`
		} `json:"subjects"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, err
	}

	for _, item := range decoded.Subjects.Items {
		if strings.TrimSpace(item.Target.Title) == "" {
			continue
		}
		targetType := strings.ToLower(strings.TrimSpace(item.TargetType))
		if mediaType == "tv" && targetType != "" && targetType != "tv" {
			continue
		}
		if mediaType == "movie" && targetType != "" && targetType != "movie" {
			continue
		}
		yr, _ := strconv.Atoi(strings.TrimSpace(item.Target.Year))
		resolvedType := mediaType
		if resolvedType == "" && (targetType == "tv" || targetType == "movie") {
			resolvedType = targetType
		}
		subj := &DoubanSubject{
			ID:            strings.TrimSpace(item.Target.ID),
			Title:         strings.TrimSpace(item.Target.Title),
			OriginalTitle: strings.TrimSpace(item.Target.OriginalTitle),
			Year:          yr,
			MediaType:     resolvedType,
		}
		c.mu.Lock()
		c.cache[cacheKey] = doubanCacheEntry{subject: subj, expiresAt: time.Now().Add(doubanFreshTTL)}
		c.mu.Unlock()
		return subj, nil
	}

	c.mu.Lock()
	c.cache[cacheKey] = doubanCacheEntry{subject: nil, expiresAt: time.Now().Add(doubanNegativeTTL)}
	c.mu.Unlock()
	return nil, fmt.Errorf("douban no match for %s", query)
}
