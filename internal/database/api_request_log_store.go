package database

import (
	"encoding/json"
	"time"

	"gorm.io/gorm"
)

type ApiRequestLogStore struct{}

func NewApiRequestLogStore() *ApiRequestLogStore { return &ApiRequestLogStore{} }

type ApiRequestLogQuery struct {
	EventType   string
	Category    string
	DriverType  string
	AccountName string
	IsSuccess   *bool
	Search      string
	StartTime   string
	EndTime     string
	Limit       int
	Page        int
}

func (s *ApiRequestLogStore) Create(db *gorm.DB, log *ApiRequestLog) error {
	return db.Create(log).Error
}

func (s *ApiRequestLogStore) BatchCreate(db *gorm.DB, logs []ApiRequestLog) error {
	if db == nil || len(logs) == 0 {
		return nil
	}
	return db.CreateInBatches(logs, 100).Error
}

func (s *ApiRequestLogStore) List(db *gorm.DB, q ApiRequestLogQuery) ([]ApiRequestLog, int64, error) {
	var logs []ApiRequestLog
	var total int64

	tx := db.Model(&ApiRequestLog{})
	if q.EventType != "" {
		tx = tx.Where("event_type = ?", q.EventType)
	}
	if q.Category != "" {
		tx = tx.Where("category = ?", q.Category)
	}
	if q.DriverType != "" {
		tx = tx.Where("driver_type = ?", q.DriverType)
	}
	if q.AccountName != "" {
		tx = tx.Where("account_name = ?", q.AccountName)
	}
	if q.IsSuccess != nil {
		tx = tx.Where("is_success = ?", *q.IsSuccess)
	}
	if q.Search != "" {
		tx = tx.Where("url LIKE ? OR error_msg LIKE ? OR extra LIKE ?", "%"+q.Search+"%", "%"+q.Search+"%", "%"+q.Search+"%")
	}
	if q.StartTime != "" {
		tx = tx.Where("created_at >= ?", q.StartTime)
	}
	if q.EndTime != "" {
		tx = tx.Where("created_at <= ?", q.EndTime)
	}

	if err := tx.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	page := q.Page
	if page < 1 {
		page = 1
	}
	limit := q.Limit
	if limit < 1 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	offset := (page - 1) * limit

	if err := tx.Order("created_at DESC").Offset(offset).Limit(limit).Find(&logs).Error; err != nil {
		return nil, 0, err
	}
	return logs, total, nil
}

func (s *ApiRequestLogStore) DeleteOlderThan(db *gorm.DB, days int) (int64, error) {
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	return deleteOlderThanBatched(db, "api_request_logs", "id", "created_at", cutoff, "", defaultCleanupBatchSize)
}

func (s *ApiRequestLogStore) CountByEventType(db *gorm.DB, startTime, endTime string) (map[string]int64, error) {
	type result struct {
		EventType string
		Count     int64
	}
	var results []result
	tx := db.Model(&ApiRequestLog{}).Select("event_type, count(*) as count").Group("event_type")
	if startTime != "" {
		tx = tx.Where("created_at >= ?", startTime)
	}
	if endTime != "" {
		tx = tx.Where("created_at <= ?", endTime)
	}
	if err := tx.Find(&results).Error; err != nil {
		return nil, err
	}
	m := make(map[string]int64, len(results))
	for _, r := range results {
		m[r.EventType] = r.Count
	}
	return m, nil
}

func (s *ApiRequestLogStore) CountByCategory(db *gorm.DB, startTime, endTime string) (map[string]int64, error) {
	type result struct {
		Category string
		Count    int64
	}
	var results []result
	tx := db.Model(&ApiRequestLog{}).Select("category, count(*) as count").Group("category")
	if startTime != "" {
		tx = tx.Where("created_at >= ?", startTime)
	}
	if endTime != "" {
		tx = tx.Where("created_at <= ?", endTime)
	}
	if err := tx.Find(&results).Error; err != nil {
		return nil, err
	}
	m := make(map[string]int64, len(results))
	for _, r := range results {
		m[r.Category] = r.Count
	}
	return m, nil
}

func (s *ApiRequestLogStore) CountByAccount(db *gorm.DB, startTime, endTime string) (map[string]int64, error) {
	type result struct {
		AccountName string
		Count       int64
	}
	var results []result
	tx := db.Model(&ApiRequestLog{}).Select("account_name, count(*) as count").Group("account_name")
	if startTime != "" {
		tx = tx.Where("created_at >= ?", startTime)
	}
	if endTime != "" {
		tx = tx.Where("created_at <= ?", endTime)
	}
	if err := tx.Find(&results).Error; err != nil {
		return nil, err
	}
	m := make(map[string]int64, len(results))
	for _, r := range results {
		m[r.AccountName] = r.Count
	}
	return m, nil
}

type ApiRequestLogStats struct {
	EventType    string `json:"event_type"`
	Category     string `json:"category"`
	TotalCount   int64  `json:"total_count"`
	SuccessCount int64  `json:"success_count"`
	FailCount    int64  `json:"fail_count"`
	AvgDuration  int64  `json:"avg_duration"`
	MaxDuration  int64  `json:"max_duration"`
	MinDuration  int64  `json:"min_duration"`
}

func (s *ApiRequestLogStore) StatsByEventType(db *gorm.DB, startTime, endTime string) ([]ApiRequestLogStats, error) {
	var stats []ApiRequestLogStats
	tx := db.Model(&ApiRequestLog{}).
		Select("event_type, category, count(*) as total_count, sum(case when is_success = 1 then 1 else 0 end) as success_count, sum(case when is_success = 0 then 1 else 0 end) as fail_count, coalesce(cast(round(avg(duration)) as integer), 0) as avg_duration, coalesce(max(duration), 0) as max_duration, coalesce(min(duration), 0) as min_duration").
		Group("event_type, category")
	if startTime != "" {
		tx = tx.Where("created_at >= ?", startTime)
	}
	if endTime != "" {
		tx = tx.Where("created_at <= ?", endTime)
	}
	if err := tx.Find(&stats).Error; err != nil {
		return nil, err
	}
	return stats, nil
}

type ApiRequestLogHourlyCount struct {
	Hour      string `json:"hour"`
	Count     int64  `json:"count"`
	EventType string `json:"event_type"`
}

func (s *ApiRequestLogStore) HourlyCount(db *gorm.DB, startTime, endTime string) ([]ApiRequestLogHourlyCount, error) {
	var results []ApiRequestLogHourlyCount
	tx := db.Model(&ApiRequestLog{}).
		Select("strftime('%Y-%m-%d %H:00', created_at) as hour, count(*) as count, event_type").
		Group("hour, event_type").
		Order("hour ASC")
	if startTime != "" {
		tx = tx.Where("created_at >= ?", startTime)
	}
	if endTime != "" {
		tx = tx.Where("created_at <= ?", endTime)
	}
	if err := tx.Find(&results).Error; err != nil {
		return nil, err
	}
	return results, nil
}

func (s *ApiRequestLogStore) Build(eventType, category, method, url, driverType, accountName string, statusCode int, duration int64, isSuccess bool, errMsg string, clientIP string, extra any) ApiRequestLog {
	var extraStr string
	if extra != nil {
		if b, err := json.Marshal(extra); err == nil {
			extraStr = string(b)
		}
	}
	return ApiRequestLog{
		EventType:   eventType,
		Category:    category,
		Method:      method,
		URL:         url,
		StatusCode:  statusCode,
		DriverType:  driverType,
		AccountName: accountName,
		Duration:    duration,
		IsSuccess:   isSuccess,
		ErrorMsg:    errMsg,
		ClientIP:    clientIP,
		Extra:       extraStr,
	}
}

func (s *ApiRequestLogStore) Record(db *gorm.DB, eventType, category, method, url, driverType, accountName string, statusCode int, duration int64, isSuccess bool, errMsg string, clientIP string, extra any) error {
	entry := s.Build(eventType, category, method, url, driverType, accountName, statusCode, duration, isSuccess, errMsg, clientIP, extra)
	return db.Create(&entry).Error
}
