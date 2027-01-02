package hexpoolserver

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Qoo-330ml/Hexgate/pkg/hexpoolproto"
)

const (
	defaultFFProbeLookupRPS         = 30.0
	defaultFFProbeLookupBurst       = 100
	defaultFFProbeBatchLookupRPS    = 5.0
	defaultFFProbeBatchLookupBurst  = 15
	defaultFFProbeSubmitRPS         = 5.0
	defaultFFProbeSubmitBurst       = 10
	defaultFFProbeSubmitDailyLimit  = 20000
	defaultFFProbeStatsCacheTTL     = 60 * time.Second
	ffprobeConfirmedNodesMaxTracked = 8
	ffprobeBloomBits                = 10_000_000 // ~1.25 MiB RAM, ~1% FPR at 1M SHA-1 entries
	ffprobeBloomHashes              = 7
	ffprobeMaxDetailsKeys           = 32
	ffprobeMaxDetailStringLen       = 128
	ffprobeMaxTextFieldLen          = 256
	ffprobeMaxContainerLen          = 128
)

var (
	ffprobeVideoDetailWhitelist = map[string]struct{}{
		"width":                     {},
		"height":                    {},
		"aspectRatio":               {},
		"bitDepth":                  {},
		"profile":                   {},
		"level":                     {},
		"pixelFormat":               {},
		"colorSpace":                {},
		"colorTransfer":             {},
		"colorPrimaries":            {},
		"videoRange":                {},
		"videoRangeType":            {},
		"frameRate":                 {},
		"averageFrameRate":          {},
		"realFrameRate":             {},
		"bitrate":                   {},
		"isInterlaced":              {},
		"dvProfile":                 {},
		"dvLevel":                   {},
		"dvBlSignalCompatibilityId": {},
	}

	ffprobeAudioDetailWhitelist = map[string]struct{}{
		"channels":      {},
		"channelLayout": {},
		"sampleRate":    {},
		"bitrate":       {},
		"profile":       {},
		"bitDepth":      {},
	}

	ffprobeSubtitleDetailWhitelist = map[string]struct{}{
		"isTextSubtitleStream":   {},
		"isExternal":             {},
		"supportsExternalStream": {},
	}
)

// ---- In-memory SHA-1 Bloom Filter ----

type sha1BloomFilter struct {
	mu   sync.RWMutex
	bits []byte
	m    uint64
}

func newSHA1BloomFilter() *sha1BloomFilter {
	numBytes := (ffprobeBloomBits + 7) / 8
	return &sha1BloomFilter{
		bits: make([]byte, numBytes),
		m:    uint64(numBytes) * 8,
	}
}

func sha1BloomHashes(sha1Upper string) (uint64, uint64, bool) {
	if len(sha1Upper) != 40 {
		return 0, 0, false
	}
	var raw [20]byte
	if _, err := hex.Decode(raw[:], []byte(sha1Upper)); err != nil {
		return 0, 0, false
	}
	h1 := binary.BigEndian.Uint64(raw[0:8])
	h2 := binary.BigEndian.Uint64(raw[8:16]) | 1
	return h1, h2, true
}

func (b *sha1BloomFilter) add(sha1Upper string) {
	h1, h2, ok := sha1BloomHashes(sha1Upper)
	if !ok {
		return
	}
	b.mu.Lock()
	for i := uint64(0); i < ffprobeBloomHashes; i++ {
		pos := (h1 + i*h2) % b.m
		b.bits[pos>>3] |= 1 << (pos & 7)
	}
	b.mu.Unlock()
}

func (b *sha1BloomFilter) mightContain(sha1Upper string) bool {
	h1, h2, ok := sha1BloomHashes(sha1Upper)
	if !ok {
		return false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	for i := uint64(0); i < ffprobeBloomHashes; i++ {
		pos := (h1 + i*h2) % b.m
		if (b.bits[pos>>3] & (1 << (pos & 7))) == 0 {
			return false
		}
	}
	return true
}

// ---- Per-Node Token Bucket Limiter ----

type tokenBucketState struct {
	tokens     float64
	lastRefill time.Time
}

type nodeTokenBucketLimiter struct {
	mu      sync.Mutex
	rate    float64
	burst   float64
	buckets map[string]*tokenBucketState
}

func newNodeTokenBucketLimiter(rate float64, burst int) *nodeTokenBucketLimiter {
	if rate <= 0 {
		rate = 1
	}
	if burst <= 0 {
		burst = 1
	}
	return &nodeTokenBucketLimiter{
		rate:    rate,
		burst:   float64(burst),
		buckets: make(map[string]*tokenBucketState),
	}
}

func (l *nodeTokenBucketLimiter) allow(key string) (bool, time.Duration) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	st, ok := l.buckets[key]
	if !ok {
		// Prevent unbounded growth under synthetic traffic
		if len(l.buckets) > 10000 {
			cutoff := now.Add(-10 * time.Minute)
			for k, v := range l.buckets {
				if v.lastRefill.Before(cutoff) {
					delete(l.buckets, k)
				}
			}
		}
		st = &tokenBucketState{
			tokens:     l.burst,
			lastRefill: now,
		}
		l.buckets[key] = st
	} else {
		elapsed := now.Sub(st.lastRefill).Seconds()
		if elapsed > 0 {
			st.tokens += elapsed * l.rate
			if st.tokens > l.burst {
				st.tokens = l.burst
			}
			st.lastRefill = now
		}
	}

	if st.tokens >= 1.0 {
		st.tokens -= 1.0
		return true, 0
	}
	deficit := 1.0 - st.tokens
	waitSec := deficit / l.rate
	retry := time.Duration(math.Ceil(waitSec)) * time.Second
	if retry < time.Second {
		retry = time.Second
	}
	return false, retry
}

// ---- Per-Node Daily Submit Quota ----

type dailySubmitUsage struct {
	dayKey string
	count  int
}

type nodeDailyQuota struct {
	mu    sync.Mutex
	limit int
	usage map[string]dailySubmitUsage
}

func newNodeDailyQuota(limit int) *nodeDailyQuota {
	return &nodeDailyQuota{
		limit: limit,
		usage: make(map[string]dailySubmitUsage),
	}
}

func (q *nodeDailyQuota) reserve(nodeID string, n int) (bool, time.Duration) {
	if q == nil || q.limit <= 0 || n <= 0 {
		return true, 0
	}
	now := time.Now().UTC()
	day := now.Format("2006-01-02")

	q.mu.Lock()
	defer q.mu.Unlock()
	u := q.usage[nodeID]
	if u.dayKey != day {
		u = dailySubmitUsage{dayKey: day, count: 0}
	}
	if u.count+n > q.limit {
		nextDay := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
		retry := nextDay.Sub(now)
		if retry < time.Second {
			retry = time.Second
		}
		return false, retry
	}
	u.count += n
	q.usage[nodeID] = u
	return true, 0
}

// ---- Cached Stats ----

type ffprobeStatsCache struct {
	mu               sync.Mutex
	loadedAt         time.Time
	totalRecords     int64
	confirmedRecords int64
	updatedAt        int64
}

func (s *Server) initFFProbeCache(opts Options) error {
	lookupRPS := opts.FFProbeLookupRPS
	if lookupRPS <= 0 {
		lookupRPS = defaultFFProbeLookupRPS
	}
	lookupBurst := opts.FFProbeLookupBurst
	if lookupBurst <= 0 {
		lookupBurst = defaultFFProbeLookupBurst
	}
	batchRPS := opts.FFProbeBatchLookupRPS
	if batchRPS <= 0 {
		batchRPS = defaultFFProbeBatchLookupRPS
	}
	batchBurst := opts.FFProbeBatchLookupBurst
	if batchBurst <= 0 {
		batchBurst = defaultFFProbeBatchLookupBurst
	}
	submitRPS := opts.FFProbeSubmitRPS
	if submitRPS <= 0 {
		submitRPS = defaultFFProbeSubmitRPS
	}
	submitBurst := opts.FFProbeSubmitBurst
	if submitBurst <= 0 {
		submitBurst = defaultFFProbeSubmitBurst
	}
	dailyLimit := opts.FFProbeSubmitDailyLimit
	if dailyLimit == 0 {
		dailyLimit = defaultFFProbeSubmitDailyLimit
	} else if dailyLimit < 0 {
		dailyLimit = 0 // disabled
	}

	s.ffprobePublicStats = opts.FFProbePublicStats
	s.ffprobeAllowPendingRead = opts.FFProbeAllowPendingRead
	s.ffprobeBloom = newSHA1BloomFilter()
	s.ffprobeLookupLimiter = newNodeTokenBucketLimiter(lookupRPS, lookupBurst)
	s.ffprobeBatchLookupLimiter = newNodeTokenBucketLimiter(batchRPS, batchBurst)
	s.ffprobeSubmitLimiter = newNodeTokenBucketLimiter(submitRPS, submitBurst)
	s.ffprobeDailyQuota = newNodeDailyQuota(dailyLimit)

	return s.loadFFProbeBloomFromDB()
}

func (s *Server) loadFFProbeBloomFromDB() error {
	rows, err := s.db.Model(&GatewayFFProbeCache{}).Select("sha1").Rows()
	if err != nil {
		return fmt.Errorf("load ffprobe bloom filter: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			return fmt.Errorf("scan ffprobe sha1: %w", err)
		}
		if norm, err := hexpoolproto.ValidateSHA1(sha); err == nil {
			s.ffprobeBloom.add(norm)
		}
	}
	return rows.Err()
}

func (s *Server) invalidateFFProbeStatsCache() {
	s.ffprobeStats.mu.Lock()
	s.ffprobeStats.loadedAt = time.Time{}
	s.ffprobeStats.mu.Unlock()
}

func (s *Server) getFFProbeStats() (totalRecords int64, confirmedRecords int64, updatedAt int64) {
	now := time.Now()
	s.ffprobeStats.mu.Lock()
	if !s.ffprobeStats.loadedAt.IsZero() && now.Sub(s.ffprobeStats.loadedAt) < defaultFFProbeStatsCacheTTL {
		tot := s.ffprobeStats.totalRecords
		conf := s.ffprobeStats.confirmedRecords
		upd := s.ffprobeStats.updatedAt
		s.ffprobeStats.mu.Unlock()
		return tot, conf, upd
	}
	s.ffprobeStats.mu.Unlock()

	var tot, conf int64
	_ = s.db.Model(&GatewayFFProbeCache{}).Count(&tot).Error
	_ = s.db.Model(&GatewayFFProbeCache{}).Where("confirm_count >= ?", 2).Count(&conf).Error
	var maxUpdated struct {
		MaxVal int64 `gorm:"column:max_val"`
	}
	_ = s.db.Model(&GatewayFFProbeCache{}).Select("COALESCE(MAX(updated_at), 0) AS max_val").Scan(&maxUpdated).Error
	upd := maxUpdated.MaxVal
	if upd == 0 {
		upd = now.Unix()
	}

	s.ffprobeStats.mu.Lock()
	s.ffprobeStats.totalRecords = tot
	s.ffprobeStats.confirmedRecords = conf
	s.ffprobeStats.updatedAt = upd
	s.ffprobeStats.loadedAt = now
	s.ffprobeStats.mu.Unlock()
	return tot, conf, upd
}

// ---- Auth Middlewares for /hexpool/v1/ffprobe/* ----

func (s *Server) ffprobeStatsAuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.ffprobePublicStats {
			c.Next()
			return
		}
		s.authenticateFFProbeNode(c, true)
	}
}

func (s *Server) ffprobeReadAuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		s.authenticateFFProbeNode(c, s.ffprobeAllowPendingRead)
	}
}

func (s *Server) authenticateFFProbeNode(c *gin.Context, allowPending bool) {
	token := extractBearerToken(c.Request)
	if token == "" {
		token = strings.TrimSpace(c.Query("token"))
	}
	if token == "" {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
			"error_code": "UNAUTHORIZED",
			"error":      "missing node token",
		})
		return
	}
	var node GatewayNode
	if err := s.db.Where("node_token_hash = ?", hashSecret(token)).First(&node).Error; err != nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
			"error_code": "UNAUTHORIZED",
			"error":      "invalid node token",
		})
		return
	}
	if node.Status != hexpoolproto.NodeStatusApproved {
		if !(allowPending && node.Status == hexpoolproto.NodeStatusPending) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error_code": "FORBIDDEN",
				"error":      "node is not approved: " + node.Status,
			})
			return
		}
	}
	s.persistNodeLastSeen(node.NodeID, time.Now().UTC(), node.LastSeenAt == nil)
	c.Set("hexpool_node", &node)
	c.Next()
}

// ---- Sanitization, Canonical JSON, Gzip, and Quality Scoring ----

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func stripControlChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func sanitizeOptionalText(p *string, maxLen int) (*string, error) {
	if p == nil {
		return nil, nil
	}
	cleaned := stripControlChars(*p)
	if cleaned == "" {
		return nil, nil
	}
	if len([]rune(cleaned)) > maxLen {
		return nil, fmt.Errorf("text field exceeds %d characters", maxLen)
	}
	return &cleaned, nil
}

func detailWhitelistForStreamType(streamType string) map[string]struct{} {
	switch streamType {
	case "VIDEO":
		return ffprobeVideoDetailWhitelist
	case "AUDIO":
		return ffprobeAudioDetailWhitelist
	case "SUBTITLE":
		return ffprobeSubtitleDetailWhitelist
	default:
		return nil
	}
}

func sanitizeDetailValue(v any) (any, bool) {
	switch val := v.(type) {
	case bool:
		return val, true
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return nil, false
		}
		return val, true
	case json.Number:
		if f, err := val.Float64(); err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		return val, true
	case int:
		return float64(val), true
	case int64:
		return float64(val), true
	case string:
		cleaned := stripControlChars(val)
		if cleaned == "" || len([]rune(cleaned)) > ffprobeMaxDetailStringLen {
			return nil, false
		}
		return cleaned, true
	default:
		return nil, false
	}
}

type sanitizedFFProbePayload struct {
	SHA1         string
	FileSize     int64
	Media        hexpoolproto.FFProbeMedia
	PayloadGzip  []byte
	PayloadHash  string
	QualityScore int
}

func sanitizeFFProbeItem(item hexpoolproto.FFProbeSubmitItem) (*sanitizedFFProbePayload, error) {
	shaNorm, err := hexpoolproto.ValidateSHA1(item.SHA1)
	if err != nil {
		return nil, errors.New("invalid_sha1")
	}
	if item.FileSize <= 0 {
		return nil, errors.New("file_size must be positive")
	}
	m := item.Media
	if m.ThumbnailJpegBase64 != nil && strings.TrimSpace(*m.ThumbnailJpegBase64) != "" {
		return nil, errors.New("thumbnail not allowed")
	}

	if m.Container == nil {
		return nil, errors.New("container is required")
	}
	container := strings.TrimSpace(*m.Container)
	if container == "" || len([]rune(container)) > ffprobeMaxContainerLen || hasControlChars(container) {
		return nil, errors.New("invalid container")
	}

	if m.DurationTicks == nil || *m.DurationTicks <= 0 || *m.DurationTicks > hexpoolproto.FFProbeMaxDurationTicks {
		return nil, errors.New("invalid durationTicks")
	}
	durationTicks := *m.DurationTicks

	var bitratePtr *int64
	if m.Bitrate != nil {
		if *m.Bitrate < 0 {
			return nil, errors.New("bitrate must be non-negative")
		}
		b := *m.Bitrate
		bitratePtr = &b
	}

	sourceSize := item.FileSize
	if m.SourceSize != nil && *m.SourceSize > 0 && absInt64(*m.SourceSize-item.FileSize) <= hexpoolproto.FFProbeSizeToleranceBytes {
		sourceSize = *m.SourceSize
	}

	if len(m.Streams) == 0 || len(m.Streams) > hexpoolproto.FFProbeMaxStreams {
		return nil, fmt.Errorf("streams count must be between 1 and %d", hexpoolproto.FFProbeMaxStreams)
	}

	seenIdx := make(map[int]struct{}, len(m.Streams))
	sanitizedStreams := make([]hexpoolproto.FFProbeStream, 0, len(m.Streams))
	hasVideoOrAudio := false

	for _, st := range m.Streams {
		if st.StreamIndex < 0 {
			return nil, errors.New("streamIndex must be non-negative")
		}
		if _, dup := seenIdx[st.StreamIndex]; dup {
			return nil, errors.New("duplicate streamIndex")
		}
		seenIdx[st.StreamIndex] = struct{}{}

		stType := strings.ToUpper(strings.TrimSpace(st.StreamType))
		wl := detailWhitelistForStreamType(stType)
		if wl == nil {
			return nil, errors.New("invalid streamType")
		}
		if stType == "VIDEO" || stType == "AUDIO" {
			hasVideoOrAudio = true
		}

		codec, err := sanitizeOptionalText(st.Codec, ffprobeMaxTextFieldLen)
		if err != nil {
			return nil, fmt.Errorf("invalid stream codec: %w", err)
		}
		language, err := sanitizeOptionalText(st.Language, ffprobeMaxTextFieldLen)
		if err != nil {
			return nil, fmt.Errorf("invalid stream language: %w", err)
		}
		title, err := sanitizeOptionalText(st.Title, ffprobeMaxTextFieldLen)
		if err != nil {
			return nil, fmt.Errorf("invalid stream title: %w", err)
		}

		cleanDetails := make(map[string]any)
		if len(st.Details) > 0 {
			// Deterministic key traversal when capping at ffprobeMaxDetailsKeys
			keys := make([]string, 0, len(st.Details))
			for k := range st.Details {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if len(cleanDetails) >= ffprobeMaxDetailsKeys {
					break
				}
				if _, allowed := wl[k]; !allowed {
					continue
				}
				if cv, ok := sanitizeDetailValue(st.Details[k]); ok {
					cleanDetails[k] = cv
				}
			}
		}

		sanitizedStreams = append(sanitizedStreams, hexpoolproto.FFProbeStream{
			StreamIndex: st.StreamIndex,
			StreamType:  stType,
			Codec:       codec,
			Language:    language,
			Title:       title,
			IsDefault:   st.IsDefault,
			IsForced:    st.IsForced,
			Details:     cleanDetails,
		})
	}

	if !hasVideoOrAudio {
		return nil, errors.New("at least one VIDEO or AUDIO stream is required")
	}

	sort.Slice(sanitizedStreams, func(i, j int) bool {
		return sanitizedStreams[i].StreamIndex < sanitizedStreams[j].StreamIndex
	})

	cleanMedia := hexpoolproto.FFProbeMedia{
		Container:     &container,
		SourceSize:    &sourceSize,
		DurationTicks: &durationTicks,
		Bitrate:       bitratePtr,
		Streams:       sanitizedStreams,
	}

	canonicalJSON, err := json.Marshal(cleanMedia)
	if err != nil {
		return nil, fmt.Errorf("marshal canonical media: %w", err)
	}
	if len(canonicalJSON) > hexpoolproto.FFProbeMaxPayloadBytes {
		return nil, fmt.Errorf("media payload exceeds %d bytes", hexpoolproto.FFProbeMaxPayloadBytes)
	}

	hashBytes := sha256.Sum256(canonicalJSON)
	payloadHash := hex.EncodeToString(hashBytes[:])

	compressed, err := gzipCompress(canonicalJSON)
	if err != nil {
		return nil, fmt.Errorf("compress media payload: %w", err)
	}

	score := computeFFProbeQualityScore(cleanMedia)
	return &sanitizedFFProbePayload{
		SHA1:         shaNorm,
		FileSize:     item.FileSize,
		Media:        cleanMedia,
		PayloadGzip:  compressed,
		PayloadHash:  payloadHash,
		QualityScore: score,
	}, nil
}

func gzipCompress(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.DefaultCompression)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(data); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func gzipDecompressMedia(payload []byte) (hexpoolproto.FFProbeMedia, error) {
	var media hexpoolproto.FFProbeMedia
	zr, err := gzip.NewReader(bytes.NewReader(payload))
	if err != nil {
		return media, err
	}
	defer zr.Close()

	raw, err := io.ReadAll(io.LimitReader(zr, int64(hexpoolproto.FFProbeMaxPayloadBytes)+1))
	if err != nil {
		return media, err
	}
	if len(raw) > hexpoolproto.FFProbeMaxPayloadBytes {
		return media, errors.New("decompressed payload exceeds size limit")
	}
	if err := json.Unmarshal(raw, &media); err != nil {
		return media, err
	}
	if media.Streams == nil {
		media.Streams = []hexpoolproto.FFProbeStream{}
	}
	for i := range media.Streams {
		if media.Streams[i].Details == nil {
			media.Streams[i].Details = map[string]any{}
		}
	}
	return media, nil
}

func detailPositiveNumber(details map[string]any, key string) bool {
	if details == nil {
		return false
	}
	v, ok := details[key]
	if !ok {
		return false
	}
	switch n := v.(type) {
	case float64:
		return n > 0
	case json.Number:
		f, err := n.Float64()
		return err == nil && f > 0
	case int:
		return n > 0
	case int64:
		return n > 0
	default:
		return false
	}
}

func detailNonEmpty(details map[string]any, key string) bool {
	if details == nil {
		return false
	}
	v, ok := details[key]
	if !ok || v == nil {
		return false
	}
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x) != ""
	case float64:
		return x > 0
	case json.Number:
		f, err := x.Float64()
		return err == nil && f > 0
	case bool:
		return true
	default:
		return true
	}
}

func computeFFProbeQualityScore(m hexpoolproto.FFProbeMedia) int {
	score := 0

	// 1. Container & base duration/bitrate (max 150)
	if m.Container != nil && strings.TrimSpace(*m.Container) != "" {
		score += 50
	}
	if m.DurationTicks != nil && *m.DurationTicks > 0 {
		score += 60
	}
	if m.Bitrate != nil && *m.Bitrate > 0 {
		score += 40
	}

	// 2. Best video stream completeness (max 400)
	bestVideo := 0
	// 3. Best audio stream completeness (max 250)
	bestAudio := 0
	audioCount := 0
	subtitleCount := 0
	langCount := 0

	for _, st := range m.Streams {
		switch st.StreamType {
		case "VIDEO":
			vs := 100
			if st.Codec != nil && *st.Codec != "" {
				vs += 60
			}
			if detailPositiveNumber(st.Details, "width") && detailPositiveNumber(st.Details, "height") {
				vs += 80
			}
			if detailPositiveNumber(st.Details, "frameRate") ||
				detailPositiveNumber(st.Details, "averageFrameRate") ||
				detailPositiveNumber(st.Details, "realFrameRate") {
				vs += 40
			}
			if detailNonEmpty(st.Details, "bitDepth") || detailNonEmpty(st.Details, "pixelFormat") {
				vs += 60
			}
			if detailNonEmpty(st.Details, "videoRange") ||
				detailNonEmpty(st.Details, "videoRangeType") ||
				detailNonEmpty(st.Details, "colorTransfer") ||
				detailNonEmpty(st.Details, "dvProfile") {
				vs += 60
			}
			if vs > bestVideo {
				bestVideo = vs
			}
		case "AUDIO":
			audioCount++
			as := 80
			if st.Codec != nil && *st.Codec != "" {
				as += 50
			}
			if detailPositiveNumber(st.Details, "channels") || detailNonEmpty(st.Details, "channelLayout") {
				as += 60
			}
			if (st.Language != nil && *st.Language != "") || detailPositiveNumber(st.Details, "sampleRate") {
				as += 60
			}
			if as > bestAudio {
				bestAudio = as
			}
			if st.Language != nil && *st.Language != "" {
				langCount++
			}
		case "SUBTITLE":
			subtitleCount++
			if st.Language != nil && *st.Language != "" {
				langCount++
			}
		}
	}

	score += bestVideo + bestAudio

	// 4. Multi-track & subtitle richness (max 200)
	richness := 0
	if audioCount > 1 {
		extraAudio := (audioCount - 1) * 30
		if extraAudio > 60 {
			extraAudio = 60
		}
		richness += extraAudio
	}
	if subtitleCount > 0 {
		subScore := 40 + (subtitleCount-1)*20
		if subScore > 80 {
			subScore = 80
		}
		richness += subScore
	}
	if langCount > 0 {
		langScore := langCount * 20
		if langScore > 60 {
			langScore = 60
		}
		richness += langScore
	}
	if richness > 200 {
		richness = 200
	}
	score += richness

	if score > 1000 {
		score = 1000
	}
	return score
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func ffprobeSizeMatches(requestedSize, storedSize int64) bool {
	if requestedSize <= 0 || storedSize <= 0 {
		return true
	}
	return absInt64(requestedSize-storedSize) <= hexpoolproto.FFProbeSizeToleranceBytes
}

func anonymousNodeFingerprint(nodeID string) string {
	return hashSecret(nodeID)[:12]
}

func splitConfirmedNodes(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

func appendConfirmedNode(existing string, nid string) string {
	list := splitConfirmedNodes(existing)
	list = append(list, nid)
	if len(list) > ffprobeConfirmedNodesMaxTracked {
		list = list[len(list)-ffprobeConfirmedNodesMaxTracked:]
	}
	return strings.Join(list, ",")
}

// ---- Atomic Upsert Arbitration ----

func (s *Server) upsertFFProbeRecord(nodeID string, p *sanitizedFFProbePayload, nowUnix int64) (status string, reason string, err error) {
	nid := anonymousNodeFingerprint(nodeID)

	err = s.db.Transaction(func(tx *gorm.DB) error {
		var old GatewayFFProbeCache
		findErr := tx.Where("sha1 = ?", p.SHA1).First(&old).Error
		if errors.Is(findErr, gorm.ErrRecordNotFound) {
			rec := &GatewayFFProbeCache{
				SHA1:           p.SHA1,
				FileSize:       p.FileSize,
				SchemaVersion:  hexpoolproto.FFProbeSchemaVersion,
				PayloadGzip:    p.PayloadGzip,
				PayloadHash:    p.PayloadHash,
				QualityScore:   p.QualityScore,
				ConfirmCount:   1,
				ConfirmedNodes: nid,
				LastNodeID:     nodeID,
				CreatedAt:      nowUnix,
				UpdatedAt:      nowUnix,
			}
			if cerr := tx.Create(rec).Error; cerr != nil {
				return cerr
			}
			status = hexpoolproto.FFProbeStatusInserted
			return nil
		}
		if findErr != nil {
			return findErr
		}

		// Case 2: file_size mismatch (> 4 KiB tolerance)
		if absInt64(old.FileSize-p.FileSize) > hexpoolproto.FFProbeSizeToleranceBytes {
			if old.ConfirmCount >= 2 {
				status = hexpoolproto.FFProbeStatusRejected
				reason = "size_mismatch_with_confirmed_record"
				return nil
			}
			if p.QualityScore > old.QualityScore+100 {
				if uerr := tx.Model(&GatewayFFProbeCache{}).Where("sha1 = ?", old.SHA1).Updates(map[string]any{
					"file_size":       p.FileSize,
					"schema_version":  hexpoolproto.FFProbeSchemaVersion,
					"payload_gzip":    p.PayloadGzip,
					"payload_hash":    p.PayloadHash,
					"quality_score":   p.QualityScore,
					"confirm_count":   1,
					"confirmed_nodes": nid,
					"last_node_id":    nodeID,
					"updated_at":      nowUnix,
				}).Error; uerr != nil {
					return uerr
				}
				status = hexpoolproto.FFProbeStatusUpgraded
				return nil
			}
			status = hexpoolproto.FFProbeStatusSkipped
			return nil
		}

		// Case 3: identical canonical payload hash -> deduplicated consensus confirmation
		if old.PayloadHash == p.PayloadHash {
			if containsString(splitConfirmedNodes(old.ConfirmedNodes), nid) {
				status = hexpoolproto.FFProbeStatusSkipped
				return nil
			}
			nextNodes := appendConfirmedNode(old.ConfirmedNodes, nid)
			if uerr := tx.Model(&GatewayFFProbeCache{}).Where("sha1 = ?", old.SHA1).Updates(map[string]any{
				"confirm_count":   old.ConfirmCount + 1,
				"confirmed_nodes": nextNodes,
				"last_node_id":    nodeID,
				"updated_at":      nowUnix,
			}).Error; uerr != nil {
				return uerr
			}
			status = hexpoolproto.FFProbeStatusConfirmed
			return nil
		}

		// Case 4: different payload hash -> consensus lock vs. quality-based upgrade
		if old.ConfirmCount >= 3 && p.QualityScore <= old.QualityScore+150 {
			status = hexpoolproto.FFProbeStatusSkipped
			return nil
		}
		if p.QualityScore > old.QualityScore {
			if uerr := tx.Model(&GatewayFFProbeCache{}).Where("sha1 = ?", old.SHA1).Updates(map[string]any{
				"file_size":       p.FileSize,
				"schema_version":  hexpoolproto.FFProbeSchemaVersion,
				"payload_gzip":    p.PayloadGzip,
				"payload_hash":    p.PayloadHash,
				"quality_score":   p.QualityScore,
				"confirm_count":   1,
				"confirmed_nodes": nid,
				"last_node_id":    nodeID,
				"updated_at":      nowUnix,
			}).Error; uerr != nil {
				return uerr
			}
			status = hexpoolproto.FFProbeStatusUpgraded
			return nil
		}

		status = hexpoolproto.FFProbeStatusSkipped
		return nil
	})
	if err != nil {
		return "", "", err
	}

	if status == hexpoolproto.FFProbeStatusInserted || status == hexpoolproto.FFProbeStatusUpgraded {
		s.ffprobeBloom.add(p.SHA1)
	}
	if status == hexpoolproto.FFProbeStatusInserted || status == hexpoolproto.FFProbeStatusConfirmed || status == hexpoolproto.FFProbeStatusUpgraded {
		s.invalidateFFProbeStatsCache()
	}
	return status, reason, nil
}

// ---- HTTP Handlers ----

func (s *Server) rateLimitKey(c *gin.Context) string {
	if node := currentNode(c); node != nil && node.NodeID != "" {
		return node.NodeID
	}
	return "ip:" + extractClientIP(c)
}

func writeRateLimitError(c *gin.Context, retryAfter time.Duration) {
	secs := int(retryAfter.Seconds())
	if secs < 1 {
		secs = 1
	}
	c.Header("Retry-After", strconv.Itoa(secs))
	c.JSON(http.StatusTooManyRequests, gin.H{
		"error_code": hexpoolproto.ErrCodeRateLimited,
		"error":      fmt.Sprintf("rate limit exceeded, retry after %ds", secs),
	})
}

func readLimitedJSONBody(c *gin.Context, maxBytes int64) ([]byte, bool) {
	r := io.LimitReader(c.Request.Body, maxBytes+1)
	raw, err := io.ReadAll(r)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error_code": hexpoolproto.ErrCodeInvalidRequest,
			"error":      "failed to read request body",
		})
		return nil, false
	}
	if int64(len(raw)) > maxBytes {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{
			"error_code": hexpoolproto.ErrCodePayloadTooLarge,
			"error":      fmt.Sprintf("request body exceeds %d bytes", maxBytes),
		})
		return nil, false
	}
	return raw, true
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

// GET /hexpool/v1/ffprobe/stats
func (s *Server) handleFFProbeStats(c *gin.Context) {
	tot, conf, upd := s.getFFProbeStats()
	c.JSON(http.StatusOK, hexpoolproto.FFProbeStatsResponse{
		ProtocolVersion:  hexpoolproto.ProtocolVersion,
		SchemaVersion:    hexpoolproto.FFProbeSchemaVersion,
		TotalRecords:     tot,
		ConfirmedRecords: conf,
		UpdatedAt:        upd,
	})
}

// GET /hexpool/v1/ffprobe/lookup?sha1=...&size=...
func (s *Server) handleFFProbeLookup(c *gin.Context) {
	if ok, retry := s.ffprobeLookupLimiter.allow(s.rateLimitKey(c)); !ok {
		writeRateLimitError(c, retry)
		return
	}

	shaNorm, err := hexpoolproto.ValidateSHA1(c.Query("sha1"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error_code": hexpoolproto.ErrCodeInvalidSHA1,
			"error":      "sha1 must be 40 hexadecimal characters",
		})
		return
	}

	var reqSize int64
	if rawSize := strings.TrimSpace(c.Query("size")); rawSize != "" {
		parsed, err := strconv.ParseInt(rawSize, 10, 64)
		if err != nil || parsed <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{
				"error_code": hexpoolproto.ErrCodeInvalidRequest,
				"error":      "size must be a positive integer",
			})
			return
		}
		reqSize = parsed
	}

	// Fast-path Bloom filter check avoids disk IO for cold misses.
	if !s.ffprobeBloom.mightContain(shaNorm) {
		c.JSON(http.StatusNotFound, hexpoolproto.FFProbeLookupResponse{
			Hit:       false,
			ErrorCode: hexpoolproto.ErrCodeNotFound,
			Error:     "ffprobe cache record not found",
		})
		return
	}

	var rec GatewayFFProbeCache
	if err := s.db.Where("sha1 = ?", shaNorm).First(&rec).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, hexpoolproto.FFProbeLookupResponse{
				Hit:       false,
				ErrorCode: hexpoolproto.ErrCodeNotFound,
				Error:     "ffprobe cache record not found",
			})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{
			"error_code": hexpoolproto.ErrCodeInternal,
			"error":      "failed to query ffprobe cache",
		})
		return
	}

	if !ffprobeSizeMatches(reqSize, rec.FileSize) {
		c.JSON(http.StatusNotFound, hexpoolproto.FFProbeLookupResponse{
			Hit:       false,
			ErrorCode: hexpoolproto.ErrCodeNotFound,
			Error:     "ffprobe cache record size mismatch",
		})
		return
	}

	media, err := gzipDecompressMedia(rec.PayloadGzip)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error_code": hexpoolproto.ErrCodeInternal,
			"error":      "failed to decode ffprobe cache payload",
		})
		return
	}

	c.JSON(http.StatusOK, hexpoolproto.FFProbeLookupResponse{
		Hit:           true,
		SHA1:          rec.SHA1,
		FileSize:      rec.FileSize,
		SchemaVersion: rec.SchemaVersion,
		QualityScore:  rec.QualityScore,
		ConfirmCount:  rec.ConfirmCount,
		UpdatedAt:     rec.UpdatedAt,
		Media:         &media,
	})
}

// POST /hexpool/v1/ffprobe/batch-lookup
func (s *Server) handleFFProbeBatchLookup(c *gin.Context) {
	if ok, retry := s.ffprobeBatchLookupLimiter.allow(s.rateLimitKey(c)); !ok {
		writeRateLimitError(c, retry)
		return
	}

	raw, ok := readLimitedJSONBody(c, hexpoolproto.FFProbeMaxLookupBodyBytes)
	if !ok {
		return
	}
	var req hexpoolproto.FFProbeBatchLookupRequest
	if err := decodeStrictJSON(raw, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error_code": hexpoolproto.ErrCodeInvalidRequest,
			"error":      "invalid request body: " + err.Error(),
		})
		return
	}
	if len(req.Items) == 0 || len(req.Items) > hexpoolproto.FFProbeMaxBatchLookup {
		c.JSON(http.StatusBadRequest, gin.H{
			"error_code": hexpoolproto.ErrCodeInvalidRequest,
			"error":      fmt.Sprintf("items count must be between 1 and %d", hexpoolproto.FFProbeMaxBatchLookup),
		})
		return
	}

	// Deduplicate and validate SHA-1s in caller order.
	orderedSHAs := make([]string, 0, len(req.Items))
	reqSizes := make(map[string]int64, len(req.Items))
	for _, it := range req.Items {
		shaNorm, err := hexpoolproto.ValidateSHA1(it.SHA1)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{
				"error_code": hexpoolproto.ErrCodeInvalidSHA1,
				"error":      "invalid sha1 in batch-lookup items",
			})
			return
		}
		if it.FileSize < 0 {
			c.JSON(http.StatusBadRequest, gin.H{
				"error_code": hexpoolproto.ErrCodeInvalidRequest,
				"error":      "file_size must be non-negative",
			})
			return
		}
		if _, exists := reqSizes[shaNorm]; !exists {
			orderedSHAs = append(orderedSHAs, shaNorm)
			reqSizes[shaNorm] = it.FileSize
		} else if reqSizes[shaNorm] == 0 && it.FileSize > 0 {
			reqSizes[shaNorm] = it.FileSize
		}
	}

	candidateSHAs := make([]string, 0, len(orderedSHAs))
	for _, sha := range orderedSHAs {
		if s.ffprobeBloom.mightContain(sha) {
			candidateSHAs = append(candidateSHAs, sha)
		}
	}

	recordsBySHA := make(map[string]GatewayFFProbeCache, len(candidateSHAs))
	if len(candidateSHAs) > 0 {
		var rows []GatewayFFProbeCache
		if err := s.db.Where("sha1 IN ?", candidateSHAs).Find(&rows).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{
				"error_code": hexpoolproto.ErrCodeInternal,
				"error":      "failed to query ffprobe cache",
			})
			return
		}
		for _, r := range rows {
			recordsBySHA[r.SHA1] = r
		}
	}

	results := make(map[string]hexpoolproto.FFProbeBatchLookupEntry, len(recordsBySHA))
	missed := make([]string, 0)
	for _, sha := range orderedSHAs {
		rec, found := recordsBySHA[sha]
		if !found || !ffprobeSizeMatches(reqSizes[sha], rec.FileSize) {
			missed = append(missed, sha)
			continue
		}
		media, err := gzipDecompressMedia(rec.PayloadGzip)
		if err != nil {
			missed = append(missed, sha)
			continue
		}
		results[sha] = hexpoolproto.FFProbeBatchLookupEntry{
			FileSize:     rec.FileSize,
			QualityScore: rec.QualityScore,
			ConfirmCount: rec.ConfirmCount,
			UpdatedAt:    rec.UpdatedAt,
			Media:        media,
		}
	}

	c.JSON(http.StatusOK, hexpoolproto.FFProbeBatchLookupResponse{
		SchemaVersion: hexpoolproto.FFProbeSchemaVersion,
		Results:       results,
		Missed:        missed,
	})
}

type rawFFProbeSubmitEnvelope struct {
	SchemaVersion int               `json:"schema_version"`
	Items         []json.RawMessage `json:"items"`
}

// POST /hexpool/v1/ffprobe/submit
func (s *Server) handleFFProbeSubmit(c *gin.Context) {
	node := currentNode(c)
	if node == nil {
		c.JSON(http.StatusUnauthorized, gin.H{
			"error_code": "UNAUTHORIZED",
			"error":      "unauthorized",
		})
		return
	}

	if ok, retry := s.ffprobeSubmitLimiter.allow(node.NodeID); !ok {
		writeRateLimitError(c, retry)
		return
	}

	raw, ok := readLimitedJSONBody(c, hexpoolproto.FFProbeMaxSubmitBodyBytes)
	if !ok {
		return
	}
	var env rawFFProbeSubmitEnvelope
	if err := decodeStrictJSON(raw, &env); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error_code": hexpoolproto.ErrCodeInvalidRequest,
			"error":      "invalid request body: " + err.Error(),
		})
		return
	}
	if env.SchemaVersion != hexpoolproto.FFProbeSchemaVersion {
		c.JSON(http.StatusBadRequest, gin.H{
			"error_code": hexpoolproto.ErrCodeUnsupportedSchema,
			"error":      fmt.Sprintf("unsupported schema_version %d (expected %d)", env.SchemaVersion, hexpoolproto.FFProbeSchemaVersion),
		})
		return
	}
	if len(env.Items) == 0 || len(env.Items) > hexpoolproto.FFProbeMaxSubmitBatch {
		c.JSON(http.StatusBadRequest, gin.H{
			"error_code": hexpoolproto.ErrCodeInvalidRequest,
			"error":      fmt.Sprintf("items count must be between 1 and %d", hexpoolproto.FFProbeMaxSubmitBatch),
		})
		return
	}

	if allowed, retry := s.ffprobeDailyQuota.reserve(node.NodeID, len(env.Items)); !allowed {
		writeRateLimitError(c, retry)
		return
	}

	nowUnix := time.Now().Unix()
	resp := hexpoolproto.FFProbeSubmitResponse{
		Details: make([]hexpoolproto.FFProbeSubmitDetail, 0, len(env.Items)),
	}

	for _, rawItem := range env.Items {
		var item hexpoolproto.FFProbeSubmitItem
		if err := decodeStrictJSON(rawItem, &item); err != nil {
			// Best-effort sha1 extraction for detail reporting on malformed/unknown-field items.
			var hint struct {
				SHA1 string `json:"sha1"`
			}
			_ = json.Unmarshal(rawItem, &hint)
			shaLabel := strings.ToUpper(strings.TrimSpace(hint.SHA1))
			resp.Rejected++
			resp.Details = append(resp.Details, hexpoolproto.FFProbeSubmitDetail{
				SHA1:   shaLabel,
				Status: hexpoolproto.FFProbeStatusRejected,
				Reason: err.Error(),
			})
			continue
		}

		sanitized, err := sanitizeFFProbeItem(item)
		if err != nil {
			shaLabel := strings.ToUpper(strings.TrimSpace(item.SHA1))
			resp.Rejected++
			resp.Details = append(resp.Details, hexpoolproto.FFProbeSubmitDetail{
				SHA1:   shaLabel,
				Status: hexpoolproto.FFProbeStatusRejected,
				Reason: err.Error(),
			})
			continue
		}

		status, reason, err := s.upsertFFProbeRecord(node.NodeID, sanitized, nowUnix)
		if err != nil {
			resp.Rejected++
			resp.Details = append(resp.Details, hexpoolproto.FFProbeSubmitDetail{
				SHA1:   sanitized.SHA1,
				Status: hexpoolproto.FFProbeStatusRejected,
				Reason: "internal storage error",
			})
			continue
		}

		switch status {
		case hexpoolproto.FFProbeStatusInserted:
			resp.Inserted++
		case hexpoolproto.FFProbeStatusUpgraded:
			resp.Upgraded++
		case hexpoolproto.FFProbeStatusConfirmed:
			resp.Confirmed++
		case hexpoolproto.FFProbeStatusSkipped:
			resp.Skipped++
		case hexpoolproto.FFProbeStatusRejected:
			resp.Rejected++
		}
		resp.Details = append(resp.Details, hexpoolproto.FFProbeSubmitDetail{
			SHA1:   sanitized.SHA1,
			Status: status,
			Reason: reason,
		})
	}

	c.JSON(http.StatusOK, resp)
}
