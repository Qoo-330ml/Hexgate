package database

import (
	"errors"
	"strings"
	"sync"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const BindingGenerationGlobalScope = "115:global"

// BindingGenerationStore 管理 115 账号与 STRM 任务的单调递增绑定代际号（含全局高水位）。
type BindingGenerationStore struct {
	mu             sync.RWMutex
	highWaterCache map[*gorm.DB]int64
}

func NewBindingGenerationStore() *BindingGenerationStore {
	return &BindingGenerationStore{
		highWaterCache: make(map[*gorm.DB]int64),
	}
}

func (s *BindingGenerationStore) updateHighWaterCache(db *gorm.DB, gen int64) {
	if db == nil || gen < 1 {
		return
	}
	s.mu.Lock()
	if s.highWaterCache == nil {
		s.highWaterCache = make(map[*gorm.DB]int64)
	}
	if prev, ok := s.highWaterCache[db]; !ok || gen > prev {
		s.highWaterCache[db] = gen
	}
	s.mu.Unlock()
}

// HighWater 返回全局单调递增高水位（至少为 1）。
// 高水位仅在账号重绑或显式 Bump 时单调递增，按 *gorm.DB 缓存在内存中，避免每次 pickcode 读写都查询 SQLite。
func (s *BindingGenerationStore) HighWater(db *gorm.DB) (int64, error) {
	if db == nil {
		return 1, nil
	}
	s.mu.RLock()
	if cached, ok := s.highWaterCache[db]; ok && cached >= 1 {
		s.mu.RUnlock()
		return cached, nil
	}
	s.mu.RUnlock()
	var st BindingGenerationState
	err := db.Where("scope_key = ?", BindingGenerationGlobalScope).First(&st).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		s.updateHighWaterCache(db, 1)
		return 1, nil
	}
	if err != nil {
		return 1, err
	}
	gen := st.Generation
	if gen < 1 {
		gen = 1
	}
	s.updateHighWaterCache(db, gen)
	return gen, nil
}

// InvalidateHighWaterCache 清除指定 db 实例的内存高水位缓存。
func (s *BindingGenerationStore) InvalidateHighWaterCache(db *gorm.DB) {
	if db == nil {
		return
	}
	s.mu.Lock()
	delete(s.highWaterCache, db)
	s.mu.Unlock()
}

// CurrentGeneration 查询指定 scope 的当前绑定代际号，若不存在则返回当前全局高水位。
func (s *BindingGenerationStore) CurrentGeneration(db *gorm.DB, scopeKey string) (int64, error) {
	if db == nil {
		return 1, nil
	}
	scopeKey = strings.TrimSpace(scopeKey)
	if scopeKey == "" {
		return s.HighWater(db)
	}
	var st BindingGenerationState
	err := db.Where("scope_key = ?", scopeKey).First(&st).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return s.HighWater(db)
	}
	if err != nil {
		return 1, err
	}
	if st.Generation < 1 {
		return 1, nil
	}
	return st.Generation, nil
}

// EnsureAndCheck 检查指定 scope 的账号指纹或根目录是否发生变化：
// - 首次记录：沿用当前全局高水位（初始为 1）建立基线，bumped=false；
// - 指纹或根目录改变：将全局高水位与该 scope 代际号单调推进至 max(global, current)+1，返回 bumped=true。
func (s *BindingGenerationStore) EnsureAndCheck(
	db *gorm.DB,
	scopeKey string,
	fingerprint string,
	rootPath string,
	reason string,
) (generation int64, bumped bool, err error) {
	scopeKey = strings.TrimSpace(scopeKey)
	fingerprint = strings.TrimSpace(fingerprint)
	rootPath = strings.TrimSpace(rootPath)
	reason = strings.TrimSpace(reason)
	if db == nil || scopeKey == "" {
		return 1, false, nil
	}

	var globalGen int64
	err = db.Transaction(func(tx *gorm.DB) error {
		var global BindingGenerationState
		gErr := tx.Where("scope_key = ?", BindingGenerationGlobalScope).First(&global).Error
		if errors.Is(gErr, gorm.ErrRecordNotFound) {
			global = BindingGenerationState{
				ScopeKey:   BindingGenerationGlobalScope,
				Generation: 1,
			}
			if cErr := tx.Create(&global).Error; cErr != nil {
				return cErr
			}
		} else if gErr != nil {
			return gErr
		}
		if global.Generation < 1 {
			global.Generation = 1
		}
		globalGen = global.Generation

		var cur BindingGenerationState
		cErr := tx.Where("scope_key = ?", scopeKey).First(&cur).Error
		if errors.Is(cErr, gorm.ErrRecordNotFound) {
			cur = BindingGenerationState{
				ScopeKey:           scopeKey,
				Generation:         global.Generation,
				AccountFingerprint: fingerprint,
				RootPath:           rootPath,
				LastBumpReason:     "init",
			}
			if createErr := tx.Create(&cur).Error; createErr != nil {
				return createErr
			}
			generation = cur.Generation
			return nil
		}
		if cErr != nil {
			return cErr
		}

		fpChanged := fingerprint != "" && cur.AccountFingerprint != "" && cur.AccountFingerprint != fingerprint
		rootChanged := rootPath != "" && cur.RootPath != "" && cur.RootPath != rootPath

		if fpChanged || rootChanged {
			nextGen := global.Generation
			if cur.Generation > nextGen {
				nextGen = cur.Generation
			}
			nextGen++

			bumpReason := reason
			if bumpReason == "" {
				switch {
				case fpChanged && rootChanged:
					bumpReason = "account_and_root_changed"
				case fpChanged:
					bumpReason = "account_rebound"
				default:
					bumpReason = "root_path_changed"
				}
			}

			global.Generation = nextGen
			global.LastBumpReason = scopeKey + ":" + bumpReason
			if saveErr := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "scope_key"}},
				DoUpdates: clause.AssignmentColumns([]string{"generation", "last_bump_reason", "updated_at"}),
			}).Create(&global).Error; saveErr != nil {
				return saveErr
			}

			cur.Generation = nextGen
			if fingerprint != "" {
				cur.AccountFingerprint = fingerprint
			}
			if rootPath != "" {
				cur.RootPath = rootPath
			}
			cur.LastBumpReason = bumpReason
			if saveErr := tx.Save(&cur).Error; saveErr != nil {
				return saveErr
			}
			generation = nextGen
			globalGen = nextGen
			bumped = true
			return nil
		}

		// 若旧记录尚未填充指纹或根目录，则补齐而不递增代际号。
		needSave := false
		if fingerprint != "" && cur.AccountFingerprint == "" {
			cur.AccountFingerprint = fingerprint
			needSave = true
		}
		if rootPath != "" && cur.RootPath == "" {
			cur.RootPath = rootPath
			needSave = true
		}
		if needSave {
			if saveErr := tx.Save(&cur).Error; saveErr != nil {
				return saveErr
			}
		}
		generation = cur.Generation
		if generation < 1 {
			generation = 1
		}
		return nil
	})
	if err == nil && globalGen >= 1 {
		s.updateHighWaterCache(db, globalGen)
	}
	return generation, bumped, err
}

// Bump 显式推进指定 scope（以及全局高水位）的绑定代际号。
func (s *BindingGenerationStore) Bump(db *gorm.DB, scopeKey, reason string) (int64, error) {
	if db == nil {
		return 1, nil
	}
	scopeKey = strings.TrimSpace(scopeKey)
	if scopeKey == "" {
		scopeKey = BindingGenerationGlobalScope
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "manual_bump"
	}

	var nextGen int64
	err := db.Transaction(func(tx *gorm.DB) error {
		var global BindingGenerationState
		if err := tx.Where("scope_key = ?", BindingGenerationGlobalScope).First(&global).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		nextGen = global.Generation
		if nextGen < 1 {
			nextGen = 1
		}
		var cur BindingGenerationState
		if scopeKey != BindingGenerationGlobalScope {
			if err := tx.Where("scope_key = ?", scopeKey).First(&cur).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if cur.Generation > nextGen {
				nextGen = cur.Generation
			}
		}
		nextGen++

		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "scope_key"}},
			DoUpdates: clause.AssignmentColumns([]string{"generation", "last_bump_reason", "updated_at"}),
		}).Create(&BindingGenerationState{
			ScopeKey:       BindingGenerationGlobalScope,
			Generation:     nextGen,
			LastBumpReason: scopeKey + ":" + reason,
		}).Error; err != nil {
			return err
		}

		if scopeKey != BindingGenerationGlobalScope {
			cur.ScopeKey = scopeKey
			cur.Generation = nextGen
			cur.LastBumpReason = reason
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "scope_key"}},
				DoUpdates: clause.AssignmentColumns([]string{"generation", "last_bump_reason", "updated_at"}),
			}).Create(&cur).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && nextGen >= 1 {
		s.updateHighWaterCache(db, nextGen)
	}
	return nextGen, err
}

// ListAll 列出所有代际记录（按 scope_key 排序）。
func (s *BindingGenerationStore) ListAll(db *gorm.DB) ([]BindingGenerationState, error) {
	if db == nil {
		return nil, nil
	}
	var out []BindingGenerationState
	if err := db.Order("scope_key ASC").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}
