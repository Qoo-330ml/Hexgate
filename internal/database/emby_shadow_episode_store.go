package database

import (
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// episodeKey uniquely identifies an episode in the shadow library.
type episodeKey struct {
	TMDBID        int
	SeasonNumber  int
	EpisodeNumber int
}

func (k episodeKey) String() string {
	return fmt.Sprintf("%d-%d-%d", k.TMDBID, k.SeasonNumber, k.EpisodeNumber)
}

type EmbyShadowEpisodeStore struct{}

func NewEmbyShadowEpisodeStore() *EmbyShadowEpisodeStore { return &EmbyShadowEpisodeStore{} }

const embyShadowUpsertDeleteBatchSize = 500

// FindExistingKeys returns a set of episode keys that already exist in the database.
func (s *EmbyShadowEpisodeStore) FindExistingKeys(db *gorm.DB, episodes []EmbyShadowEpisode) (map[string]bool, error) {
	if len(episodes) == 0 {
		return nil, nil
	}
	existing := make(map[string]bool)
	batchSize := 500
	for i := 0; i < len(episodes); i += batchSize {
		end := i + batchSize
		if end > len(episodes) {
			end = len(episodes)
		}
		batch := episodes[i:end]
		var found []EmbyShadowEpisode
		var conditions []string
		var params []interface{}
		for _, ep := range batch {
			conditions = append(conditions, "(tmdb_id = ? AND season_number = ? AND episode_number = ?)")
			params = append(params, ep.TMDBID, ep.SeasonNumber, ep.EpisodeNumber)
		}
		if err := db.Where(strings.Join(conditions, " OR "), params...).Find(&found).Error; err != nil {
			return nil, err
		}
		for _, ep := range found {
			existing[episodeKey{TMDBID: ep.TMDBID, SeasonNumber: ep.SeasonNumber, EpisodeNumber: ep.EpisodeNumber}.String()] = true
		}
	}
	return existing, nil
}

// embyShadowDeleteSpec 是「先删后写」里一批待删除行的条件。
// 这些条件纯粹由入参拼出来，和数据库无关，所以放在事务外算好，事务内只执行 SQL。
type embyShadowDeleteSpec struct {
	query string
	args  []interface{}
}

// buildEmbyShadowDeleteSpecs 按 embyShadowUpsertDeleteBatchSize 分批生成删除条件：
// 先按 item_id 删（防止 Emby 侧 item 复用到别的剧集），再按 (tmdb, 季, 集) 删。
func buildEmbyShadowDeleteSpecs(episodes []EmbyShadowEpisode) []embyShadowDeleteSpec {
	specs := make([]embyShadowDeleteSpec, 0, (len(episodes)+embyShadowUpsertDeleteBatchSize-1)/embyShadowUpsertDeleteBatchSize)
	for start := 0; start < len(episodes); start += embyShadowUpsertDeleteBatchSize {
		end := start + embyShadowUpsertDeleteBatchSize
		if end > len(episodes) {
			end = len(episodes)
		}
		batch := episodes[start:end]
		itemIDs := make([]string, 0, len(batch))
		seenItemIDs := make(map[string]struct{}, len(batch))
		conditions := make([]string, 0, len(batch)+1)
		params := make([]interface{}, 0, len(batch)*3+1)
		for _, episode := range batch {
			if episode.ItemID != "" {
				if _, ok := seenItemIDs[episode.ItemID]; !ok {
					seenItemIDs[episode.ItemID] = struct{}{}
					itemIDs = append(itemIDs, episode.ItemID)
				}
			}
			conditions = append(conditions, "(tmdb_id = ? AND season_number = ? AND episode_number = ?)")
			params = append(params, episode.TMDBID, episode.SeasonNumber, episode.EpisodeNumber)
		}
		if len(itemIDs) > 0 {
			conditions = append([]string{"item_id IN ?"}, conditions...)
			params = append([]interface{}{itemIDs}, params...)
		}
		specs = append(specs, embyShadowDeleteSpec{query: strings.Join(conditions, " OR "), args: params})
	}
	return specs
}

// UpsertBatch 在一个事务里先按 item_id / (tmdb, 季, 集) 删除旧行，再按
// (tmdb, 季, 集) 冲突键 upsert。整段是「按主键覆盖写」，重放结果一致，
// 所以可以安全地用 busy 重试兜住 SQLITE_BUSY（尤其是全量同步时的大批量写入）。
//
// 策略选择：调用点是 Emby 影子库同步（server/emby_shadow.go 的 syncEmbyShadow /
// syncEmbyShadowSubscription，由后台任务驱动，本身就要拉全量资料、耗时以秒计），
// 属于「用户不敏感的后台路径」，所以用默认策略（最多 3 次尝试 / 重试 2 次）。
func (s *EmbyShadowEpisodeStore) UpsertBatch(db *gorm.DB, episodes []EmbyShadowEpisode) error {
	if len(episodes) == 0 {
		return nil
	}
	// 事务外准备：删除条件拼接和 upsert 子句都是纯内存工作，不占写锁。
	specs := buildEmbyShadowDeleteSpecs(episodes)
	upsertClause := clause.OnConflict{
		Columns: []clause.Column{{Name: "tmdb_id"}, {Name: "season_number"}, {Name: "episode_number"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"item_id",
			"series_id",
			"series_name",
			"path",
			"emby_date_created",
			"emby_date_last_saved",
			"seen_at",
			"updated_at",
		}),
	}
	rows := make([]EmbyShadowEpisode, len(episodes))
	copy(rows, episodes)

	return RetryTransactionOnBusy(contextFromDB(db), db, func(tx *gorm.DB) error {
		for _, spec := range specs {
			if err := tx.Where(spec.query, spec.args...).Delete(&EmbyShadowEpisode{}).Error; err != nil {
				return err
			}
		}

		// 每次尝试都用干净的副本：gorm 会往传入的切片元素里回填自增主键，
		// 复用同一个切片会让重试带着上一次的 id 去插入。
		batch := make([]EmbyShadowEpisode, len(rows))
		copy(batch, rows)
		return tx.Clauses(upsertClause).CreateInBatches(batch, 100).Error
	})
}

func (s *EmbyShadowEpisodeStore) ListEpisodes(db *gorm.DB, tmdbID, seasonNumber int) ([]EmbyShadowEpisode, error) {
	var episodes []EmbyShadowEpisode
	tx := db.Where("tmdb_id = ?", tmdbID)
	if seasonNumber > 0 {
		tx = tx.Where("season_number = ?", seasonNumber)
	}
	err := tx.Order("season_number ASC, episode_number ASC").Find(&episodes).Error
	return episodes, err
}

func (s *EmbyShadowEpisodeStore) SeriesIDsByTMDB(db *gorm.DB, tmdbID int) ([]string, error) {
	var ids []string
	err := db.Model(&EmbyShadowEpisode{}).
		Where("tmdb_id = ? AND series_id <> ''", tmdbID).
		Distinct().
		Pluck("series_id", &ids).Error
	return ids, err
}

// CountByTMDBIDs 批量统计一组 TMDBID 在影子库中的集数，避免 Discover 列表出现 N+1 查询。
func (s *EmbyShadowEpisodeStore) CountByTMDBIDs(db *gorm.DB, tmdbIDs []int) (map[int]int, error) {
	out := make(map[int]int, len(tmdbIDs))
	if db == nil || len(tmdbIDs) == 0 {
		return out, nil
	}
	var rows []struct {
		TMDBID int `gorm:"column:tmdb_id"`
		Cnt    int `gorm:"column:cnt"`
	}
	if err := db.Model(&EmbyShadowEpisode{}).
		Select("tmdb_id, COUNT(*) AS cnt").
		Where("tmdb_id IN ?", tmdbIDs).
		Group("tmdb_id").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.TMDBID] = r.Cnt
	}
	return out, nil
}

func (s *EmbyShadowEpisodeStore) Count(db *gorm.DB) (int64, error) {
	var count int64
	err := db.Model(&EmbyShadowEpisode{}).Count(&count).Error
	return count, err
}

func (s *EmbyShadowEpisodeStore) CountCreatedBetween(db *gorm.DB, start, end time.Time) (int64, error) {
	var count int64
	err := db.Model(&EmbyShadowEpisode{}).
		Where("emby_date_created >= ? AND emby_date_created < ?", start, end).
		Count(&count).Error
	return count, err
}

func (s *EmbyShadowEpisodeStore) DeleteStale(db *gorm.DB, before time.Time) (int64, error) {
	result := db.Where("seen_at < ?", before).Delete(&EmbyShadowEpisode{})
	return result.RowsAffected, result.Error
}

func (s *EmbyShadowEpisodeStore) LastSynced(db *gorm.DB, name string) (*time.Time, error) {
	var state EmbyShadowSyncState
	result := db.Where("name = ?", name).Limit(1).Find(&state)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	return state.LastSynced, nil
}

func (s *EmbyShadowEpisodeStore) SetLastSynced(db *gorm.DB, name string, syncedAt time.Time) error {
	return db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "name"}},
		DoUpdates: clause.Assignments(map[string]any{
			"last_synced": syncedAt,
			"updated_at":  syncedAt,
		}),
	}).Create(&EmbyShadowSyncState{Name: name, LastSynced: &syncedAt}).Error
}
