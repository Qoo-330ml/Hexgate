package database

import (
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// StrmLifeEventStore 持久化 115 生活事件游标状态与按 event_id 幂等去重记录。
type StrmLifeEventStore struct{}

func NewStrmLifeEventStore() *StrmLifeEventStore { return &StrmLifeEventStore{} }

func (s *StrmLifeEventStore) GetState(db *gorm.DB, accountKey string) (*StrmLifeEventState, error) {
	accountKey = strings.TrimSpace(accountKey)
	if db == nil || accountKey == "" {
		return nil, gorm.ErrRecordNotFound
	}
	var st StrmLifeEventState
	if err := db.Where("account_key = ?", accountKey).First(&st).Error; err != nil {
		return nil, err
	}
	return &st, nil
}

func (s *StrmLifeEventStore) UpsertState(db *gorm.DB, state *StrmLifeEventState) error {
	if db == nil || state == nil || strings.TrimSpace(state.AccountKey) == "" {
		return nil
	}
	state.AccountKey = strings.TrimSpace(state.AccountKey)
	if strings.TrimSpace(state.InitMode) == "" {
		state.InitMode = "latest"
	}
	if state.BindingGeneration < 1 {
		state.BindingGeneration = 1
	}
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "account_key"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"binding_generation",
			"cursor",
			"init_mode",
			"last_poll_at",
			"last_event_at",
			"last_error",
			"consecutive_failures",
			"events_processed_total",
			"updated_at",
		}),
	}).Create(state).Error
}

// ResetCursorForGeneration 在 115 账号换绑或人工重置时清空游标并推进代际号，
// 同时清理该账号的历史去重记录，防止旧号事件 ID 与新号冲突。
func (s *StrmLifeEventStore) ResetCursorForGeneration(db *gorm.DB, accountKey string, generation int64) error {
	accountKey = strings.TrimSpace(accountKey)
	if db == nil || accountKey == "" {
		return nil
	}
	if generation < 1 {
		generation = 1
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("account_key = ?", accountKey).Delete(&StrmLifeEventProcessed{}).Error; err != nil {
			return err
		}
		var st StrmLifeEventState
		err := tx.Where("account_key = ?", accountKey).First(&st).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return tx.Create(&StrmLifeEventState{
				AccountKey:        accountKey,
				BindingGeneration: generation,
				Cursor:            "",
				InitMode:          "latest",
			}).Error
		}
		if err != nil {
			return err
		}
		st.BindingGeneration = generation
		st.Cursor = ""
		st.InitMode = "latest"
		st.LastError = ""
		st.ConsecutiveFailures = 0
		return tx.Save(&st).Error
	})
}

func (s *StrmLifeEventStore) ListStates(db *gorm.DB) ([]StrmLifeEventState, error) {
	if db == nil {
		return nil, nil
	}
	var out []StrmLifeEventState
	if err := db.Order("account_key ASC").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// FilterUnprocessedIDs 返回尚未消费过的 eventIDs 集合。
func (s *StrmLifeEventStore) FilterUnprocessedIDs(db *gorm.DB, accountKey string, eventIDs []string) (map[string]bool, error) {
	accountKey = strings.TrimSpace(accountKey)
	unprocessed := make(map[string]bool, len(eventIDs))
	unique := make([]string, 0, len(eventIDs))
	for _, id := range eventIDs {
		id = strings.TrimSpace(id)
		if id == "" || unprocessed[id] {
			continue
		}
		unprocessed[id] = true
		unique = append(unique, id)
	}
	if db == nil || accountKey == "" || len(unique) == 0 {
		return unprocessed, nil
	}

	const chunkSize = 200
	for i := 0; i < len(unique); i += chunkSize {
		end := i + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		var seen []string
		if err := db.Model(&StrmLifeEventProcessed{}).
			Where("account_key = ? AND event_id IN ?", accountKey, unique[i:end]).
			Pluck("event_id", &seen).Error; err != nil {
			return nil, err
		}
		for _, id := range seen {
			delete(unprocessed, id)
		}
	}
	return unprocessed, nil
}

// MarkProcessedBatch 幂等批量写入已处理的生活事件记录。
func (s *StrmLifeEventStore) MarkProcessedBatch(db *gorm.DB, records []StrmLifeEventProcessed) error {
	if db == nil || len(records) == 0 {
		return nil
	}
	cleaned := make([]StrmLifeEventProcessed, 0, len(records))
	for _, r := range records {
		r.AccountKey = strings.TrimSpace(r.AccountKey)
		r.EventID = strings.TrimSpace(r.EventID)
		if r.AccountKey == "" || r.EventID == "" {
			continue
		}
		cleaned = append(cleaned, r)
	}
	if len(cleaned) == 0 {
		return nil
	}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "account_key"}, {Name: "event_id"}},
		DoNothing: true,
	}).CreateInBatches(cleaned, 100).Error
}

// DeleteProcessedOlderThan 清理超过指定天数的已处理事件去重记录，防止表膨胀。
func (s *StrmLifeEventStore) DeleteProcessedOlderThan(db *gorm.DB, days int) (int64, error) {
	if db == nil {
		return 0, nil
	}
	if days <= 0 {
		days = 14
	}
	cutoff := time.Now().AddDate(0, 0, -days)
	res := db.Where("processed_at < ?", cutoff).Delete(&StrmLifeEventProcessed{})
	return res.RowsAffected, res.Error
}
