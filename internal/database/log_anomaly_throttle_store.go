package database

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

const defaultAnomalyCooldown = 10 * time.Minute

var (
	anomalyURLRE   = regexp.MustCompile(`https?://\S+`)
	anomalyHexIDRE = regexp.MustCompile(`\b[0-9a-fA-F]{8,}\b`)
	anomalyNumRE   = regexp.MustCompile(`\d+`)
	anomalySpaceRE = regexp.MustCompile(`\s+`)
)

// BuildLogAnomalyFingerprint 将错误日志归一化为稳定的异常指纹（屏蔽动态数字/ID/URL），
// 避免同一类故障因参数不同而绕过节流。
func BuildLogAnomalyFingerprint(category, action, message string) string {
	normCat := strings.ToLower(strings.TrimSpace(category))
	normAct := strings.ToLower(strings.TrimSpace(action))
	normMsg := strings.TrimSpace(message)
	if normAct == "" {
		normMsg = anomalyURLRE.ReplaceAllString(normMsg, "<url>")
		normMsg = anomalyHexIDRE.ReplaceAllString(normMsg, "<id>")
		normMsg = anomalyNumRE.ReplaceAllString(normMsg, "<n>")
		normMsg = anomalySpaceRE.ReplaceAllString(strings.ToLower(normMsg), " ")
		if len(normMsg) > 160 {
			normMsg = normMsg[:160]
		}
	} else {
		normMsg = ""
	}
	sum := sha256.Sum256([]byte(normCat + "|" + normAct + "|" + normMsg))
	return hex.EncodeToString(sum[:16])
}

type LogAnomalyThrottleStore struct {
	mu sync.Mutex
}

func NewLogAnomalyThrottleStore() *LogAnomalyThrottleStore { return &LogAnomalyThrottleStore{} }

// Evaluate 判断该异常指纹当前是否允许发送告警通知：
// - 首次触发或冷却期已过：允许发送，并返回上一冷却周期内被折叠的同类告警条数 suppressedBefore；
// - 处于冷却期内：累加 suppressed_count 并抑制发送，返回 allow=false。
func (s *LogAnomalyThrottleStore) Evaluate(
	db *gorm.DB,
	fingerprint, category, sampleTitle string,
	now time.Time,
	cooldown time.Duration,
) (allow bool, suppressedBefore int, err error) {
	if db == nil || strings.TrimSpace(fingerprint) == "" {
		return true, 0, nil
	}
	if cooldown <= 0 {
		cooldown = defaultAnomalyCooldown
	}
	if now.IsZero() {
		now = time.Now()
	}
	fp := strings.TrimSpace(fingerprint)
	cat := strings.ToLower(strings.TrimSpace(category))
	title := strings.TrimSpace(sampleTitle)
	if len([]rune(title)) > 200 {
		title = string([]rune(title)[:200])
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var rec LogAnomalyThrottle
	findErr := db.Where("fingerprint = ?", fp).First(&rec).Error
	if errors.Is(findErr, gorm.ErrRecordNotFound) {
		rec = LogAnomalyThrottle{
			Fingerprint:     fp,
			Category:        cat,
			SampleTitle:     title,
			SuppressedCount: 0,
			FirstSeenAt:     now,
			LastSeenAt:      now,
			LastNotifiedAt:  now,
			CooldownUntil:   now.Add(cooldown),
			UpdatedAt:       now,
		}
		if createErr := db.Create(&rec).Error; createErr != nil {
			return true, 0, createErr
		}
		return true, 0, nil
	}
	if findErr != nil {
		return true, 0, findErr
	}

	if now.Before(rec.CooldownUntil) {
		rec.SuppressedCount++
		rec.LastSeenAt = now
		if title != "" {
			rec.SampleTitle = title
		}
		rec.UpdatedAt = now
		if saveErr := db.Model(&rec).Updates(map[string]any{
			"suppressed_count": rec.SuppressedCount,
			"last_seen_at":     rec.LastSeenAt,
			"sample_title":     rec.SampleTitle,
			"updated_at":       rec.UpdatedAt,
		}).Error; saveErr != nil {
			return false, rec.SuppressedCount, saveErr
		}
		return false, rec.SuppressedCount, nil
	}

	suppressedBefore = rec.SuppressedCount
	if saveErr := db.Model(&rec).Updates(map[string]any{
		"category":         cat,
		"sample_title":     title,
		"suppressed_count": 0,
		"last_seen_at":     now,
		"last_notified_at": now,
		"cooldown_until":   now.Add(cooldown),
		"updated_at":       now,
	}).Error; saveErr != nil {
		return true, suppressedBefore, saveErr
	}
	return true, suppressedBefore, nil
}

func (s *LogAnomalyThrottleStore) ListRecent(db *gorm.DB, limit int) ([]LogAnomalyThrottle, error) {
	if db == nil {
		return nil, errors.New("database not initialized")
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var items []LogAnomalyThrottle
	err := db.Order("last_seen_at DESC").Limit(limit).Find(&items).Error
	return items, err
}
