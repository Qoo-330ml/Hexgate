package subscription

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/subscription/matcher"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

// PTPollReport summarizes one PT polling tick (progress, trial promotions, staged uploads, seed cleanups).
type PTPollReport struct {
	CheckedAttempts int      `json:"checked_attempts"`
	TrialStarted    int      `json:"trial_started"`
	TrialPromoted   int      `json:"trial_promoted"`
	StagedUploaded  int      `json:"staged_uploaded"`
	SeedCleaned     int      `json:"seed_cleaned"`
	LandingBraked   int      `json:"landing_braked"`
	Warnings        []string `json:"warnings,omitempty"`
}

// LandingCheckResult reports path-mapping & same-device hardlink readiness for one downloader.
type LandingCheckResult struct {
	DownloaderID string `json:"downloader_id"`
	RemotePrefix string `json:"remote_prefix"`
	LocalPrefix  string `json:"local_prefix"`
	Readable     bool   `json:"readable"`
	SameDevice   bool   `json:"same_device"`
	StagingDir   string `json:"staging_dir"`
	Message      string `json:"message,omitempty"`
}

// resolveDownloaderID returns the effective downloader instance ID for a subscription.
func (s *Service) resolveDownloaderID(sub *database.Subscription) string {
	if sub != nil && strings.TrimSpace(sub.DownloaderID) != "" {
		return strings.TrimSpace(sub.DownloaderID)
	}
	if cfg := s.currentConfig(); cfg != nil && strings.TrimSpace(cfg.Subscription.DefaultDownloaderID) != "" {
		return strings.TrimSpace(cfg.Subscription.DefaultDownloaderID)
	}
	if s.downloaders != nil {
		if active := s.downloaders.ListActiveDownloaders(); len(active) > 0 {
			return active[0].ID
		}
	}
	return ""
}

// MapRemoteToLocalPath maps a downloader-perspective path into the Hexgate host filesystem path.
func (s *Service) MapRemoteToLocalPath(downloaderID, remotePath string) (string, bool) {
	rp := strings.TrimSpace(remotePath)
	if rp == "" {
		return "", false
	}
	cfg := s.currentConfig()
	if cfg != nil && len(cfg.Subscription.DownloaderPathMappings) > 0 {
		// Prefer longest matching remote_prefix for this downloader_id (or wildcard empty downloader_id).
		var best *gcfg.DownloaderPathMapping
		for i := range cfg.Subscription.DownloaderPathMappings {
			m := &cfg.Subscription.DownloaderPathMappings[i]
			if m.DownloaderID != "" && !strings.EqualFold(strings.TrimSpace(m.DownloaderID), strings.TrimSpace(downloaderID)) {
				continue
			}
			rPref := strings.TrimRight(strings.TrimSpace(m.RemotePrefix), "/")
			if rPref == "" {
				continue
			}
			if rp == rPref || strings.HasPrefix(rp, rPref+"/") {
				if best == nil || len(rPref) > len(strings.TrimRight(strings.TrimSpace(best.RemotePrefix), "/")) {
					best = m
				}
			}
		}
		if best != nil {
			rPref := strings.TrimRight(strings.TrimSpace(best.RemotePrefix), "/")
			lPref := strings.TrimRight(strings.TrimSpace(best.LocalPrefix), "/")
			rel := strings.TrimPrefix(rp, rPref)
			rel = strings.TrimPrefix(rel, "/")
			if rel == "" {
				return filepath.Clean(lPref), true
			}
			return filepath.Join(lPref, filepath.FromSlash(rel)), true
		}
		// Mappings are configured, but none matched this remote path: do not silently fall back to reading host paths.
		return "", false
	}
	// When no path mappings are configured (local downloader sharing host FS), allow direct host path.
	if _, err := os.Stat(rp); err == nil {
		return filepath.Clean(rp), true
	}
	return rp, false
}

// CheckDownloaderLandingHealth verifies host readability and same-device (st_dev) hardlink capability
// between mapped download directories and subscription.staging_dir.
func (s *Service) CheckDownloaderLandingHealth() []LandingCheckResult {
	cfg := s.currentConfig()
	if cfg == nil {
		return nil
	}
	stagingDir := strings.TrimSpace(cfg.Subscription.StagingDir)
	if stagingDir == "" {
		stagingDir = filepath.Join("data", "staging")
	}
	_ = os.MkdirAll(stagingDir, 0o755)
	stageDev, stageOK := fileDeviceID(stagingDir)

	var results []LandingCheckResult
	for _, m := range cfg.Subscription.DownloaderPathMappings {
		localDir := strings.TrimSpace(m.LocalPrefix)
		res := LandingCheckResult{
			DownloaderID: strings.TrimSpace(m.DownloaderID),
			RemotePrefix: strings.TrimSpace(m.RemotePrefix),
			LocalPrefix:  localDir,
			StagingDir:   stagingDir,
		}
		if localDir == "" {
			res.Message = "local_prefix 未配置"
			results = append(results, res)
			continue
		}
		info, err := os.Stat(localDir)
		if err != nil || !info.IsDir() {
			res.Readable = false
			res.Message = fmt.Sprintf("宿主机目录不可见或非目录: %s", localDir)
			results = append(results, res)
			continue
		}
		res.Readable = true
		localDev, localOK := fileDeviceID(localDir)
		if stageOK && localOK && stageDev == localDev {
			res.SameDevice = true
			res.Message = "目录可读且与暂存区同盘（支持零拷贝硬链保种）"
		} else {
			res.SameDevice = false
			res.Message = fmt.Sprintf("目录可读但与暂存区 %s 跨文件系统（将退化为复制，建议调整 staging_dir 同盘）", stagingDir)
		}
		results = append(results, res)
	}
	return results
}

func fileDeviceID(path string) (uint64, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, false
	}
	return uint64(st.Dev), true
}

func landingNoticeKey(downloaderID, localDir string) string {
	return fmt.Sprintf("downloader.landing:%s:%s", strings.TrimSpace(downloaderID), filepath.Clean(strings.TrimSpace(localDir)))
}

func (s *Service) isLandingBrakeActive(downloaderID string) bool {
	prefix := "downloader.landing:" + strings.TrimSpace(downloaderID)
	notices, err := s.store.Subscriptions.ListActiveNotices(s.store.DB, "downloader.landing")
	if err != nil {
		return true
	}
	for _, n := range notices {
		if strings.HasPrefix(n.DedupeKey, prefix) || strings.EqualFold(strings.TrimSpace(n.TargetID), strings.TrimSpace(downloaderID)) {
			return true
		}
	}
	return false
}

func (s *Service) recordLandingBrake(downloaderID, localDir, reason string) {
	key := landingNoticeKey(downloaderID, localDir)
	_ = s.store.Subscriptions.UpsertNotice(s.store.DB, &database.SubscriptionNotice{
		DedupeKey:   key,
		Scope:       "downloader.landing",
		Severity:    "error",
		Status:      database.NoticeStatusActive,
		TargetID:    strings.TrimSpace(downloaderID),
		PayloadJSON: mustMarshalJSON(map[string]any{"local_dir": localDir, "reason": reason}, "{}"),
	})
}

func (s *Service) clearLandingBrake(downloaderID, localDir string) {
	_ = s.store.Subscriptions.ResolveNoticeByDedupeKey(s.store.DB, landingNoticeKey(downloaderID, localDir))
}

// executePTDelivery executes L4 PT acquisition:
// 1. Owned pack extension (reuse already-owned multi-episode torrent without redownloading);
// 2. Atomic claim + submitting intent persistence + 8MiB Bencode payload fetch;
// 3. Paused selective file download for season packs when only a subset of episodes is missing.
func (s *Service) executePTDelivery(
	ctx context.Context,
	sub *database.Subscription,
	media *database.MediaItem,
	storageID string,
	sc scoredCandidate,
	units []database.SubscriptionWantedItem,
	isTrial bool,
	replacedAttemptID *uint,
) (int, *database.SubscriptionAttempt, error) {
	if s.downloaders == nil {
		return 0, nil, ErrDeliveryUnsup
	}
	dlID := s.resolveDownloaderID(sub)
	if dlID == "" {
		return 0, nil, ErrDeliveryUnsup
	}
	if s.isLandingBrakeActive(dlID) {
		return 0, nil, ErrLandingBrake
	}

	// Step A: Fetch torrent/magnet payload & verify 8MiB Bencode + info_hash before claiming/submitting.
	payloadKind, payloadB64, magnetURL, infoHash, torrentFiles, err := s.resolvePTPayload(ctx, sc.cand)
	if err != nil {
		return 0, nil, err
	}

	// Step B: Owned pack extension — if this subscription already owns this info_hash, expand selected files in-place!
	if !isTrial && infoHash != "" && media.Kind == "tv" {
		if owned, findErr := s.store.Subscriptions.FindOwnedPackAttempt(s.store.DB, sub.ID, infoHash); findErr == nil && owned != nil {
			task, tErr := s.downloaders.GetTorrent(ctx, owned.DownloaderID, vfsplugin.DownloaderGetRequest{
				InfoHash:     infoHash,
				IncludeFiles: true,
			})
			if tErr == nil && task != nil && len(task.Files) > 0 {
				newIndices, matchedUnits := matchDownloaderFilesToWanted(media, task.Files, units)
				if len(newIndices) > 0 && len(matchedUnits) > 0 {
					claimedIDs, cErr := s.store.Subscriptions.ClaimWantedItems(
						s.store.DB,
						wantedIDs(matchedUnits),
						[]string{database.WantedStatusWanted, database.WantedStatusWaiting, database.WantedStatusAwaitingSubtitles},
						database.WantedStatusDownloading,
					)
					if cErr == nil && len(claimedIDs) > 0 {
						var prevIndices []int
						_ = json.Unmarshal([]byte(owned.SelectedFilesJSON), &prevIndices)
						merged := mergeSortedInts(prevIndices, newIndices)
						if _, selErr := s.downloaders.SetFileSelection(ctx, owned.DownloaderID, vfsplugin.DownloaderSelectFilesRequest{
							InfoHash:        infoHash,
							SelectedIndices: merged,
						}); selErr == nil {
							_ = s.downloaders.Resume(ctx, owned.DownloaderID, infoHash)
							owned.SelectedFilesJSON = mustMarshalJSON(merged, "[]")
							var prevUnits []uint
							_ = json.Unmarshal([]byte(owned.UnitsJSON), &prevUnits)
							owned.UnitsJSON = mustMarshalJSON(mergeSortedUints(prevUnits, claimedIDs), "[]")
							owned.Status = database.AttemptStatusActive
							_ = s.store.Subscriptions.SaveAttempt(s.store.DB, owned)
							now := s.now()
							for _, uid := range claimedIDs {
								_ = s.store.DB.Model(&database.SubscriptionWantedItem{}).Where("id = ?", uid).Updates(map[string]any{
									"active_attempt_id": owned.ID,
									"active_info_hash":  infoHash,
									"grabbed_at":        &now,
									"updated_at":        now,
								}).Error
							}
							_ = s.store.Subscriptions.RecordActivity(s.store.DB, &database.SubscriptionActivity{
								SubscriptionID: sub.ID,
								EventType:      "pt_pack_extended",
								Summary:        fmt.Sprintf("命中本订阅已有整季包，原地扩选 %d 集（总勾选 %d 文件）并恢复下载: %s", len(claimedIDs), len(merged), sc.cand.Title),
							})
							return len(claimedIDs), owned, nil
						}
						s.restoreClaimedWanted(claimedIDs, database.WantedStatusWanted)
					}
				}
			}
		}
	}

	// Step C: Claim wanted items (skip claiming when launching a parallel trial for already-downloading units).
	claimedIDs := wantedIDs(units)
	if !isTrial {
		var claimErr error
		claimedIDs, claimErr = s.store.Subscriptions.ClaimWantedItems(
			s.store.DB,
			wantedIDs(units),
			[]string{database.WantedStatusWanted, database.WantedStatusWaiting, database.WantedStatusAwaitingSubtitles},
			database.WantedStatusDownloading,
		)
		if claimErr != nil || len(claimedIDs) == 0 {
			return 0, nil, claimErr
		}
	}

	if s.isDryRun() {
		if !isTrial {
			s.restoreClaimedWanted(claimedIDs, database.WantedStatusWanted)
		}
		_ = s.store.Subscriptions.RecordActivity(s.store.DB, &database.SubscriptionActivity{
			SubscriptionID: sub.ID,
			EventType:      "dry_run_pt_upload",
			Summary:        fmt.Sprintf("[演练] 命中 PT 候选（%s，%d 单元）: %s", sc.cand.Provider, len(claimedIDs), sc.cand.Title),
		})
		return 0, nil, nil
	}

	// Determine whether paused selective file download is needed.
	wantSelective := false
	var preselectedIndices []int
	if media.Kind == "tv" && len(torrentFiles) > 1 {
		dlFiles := make([]vfsplugin.DownloaderFile, 0, len(torrentFiles))
		for _, tf := range torrentFiles {
			dlFiles = append(dlFiles, vfsplugin.DownloaderFile{Index: tf.Index, Name: tf.Path, Size: tf.Size, Selected: true})
		}
		idxs, matched := matchDownloaderFilesToWanted(media, dlFiles, units)
		if len(idxs) > 0 && len(idxs) < countVideoFiles(dlFiles) && len(matched) > 0 {
			wantSelective = true
			preselectedIndices = idxs
		}
	} else if media.Kind == "tv" && sc.parsed.IsSeasonPack {
		wantSelective = true
	}

	qualSnap := matcher.SnapshotFromParsed(sc.parsed)
	qualJSON, _ := qualSnap.MarshalFullJSON()
	now := s.now()
	attempt := &database.SubscriptionAttempt{
		SubscriptionID:       sub.ID,
		CandidateID:          &sc.cand.ID,
		CandidateFingerprint: sc.cand.Fingerprint,
		UnitsJSON:            mustMarshalJSON(claimedIDs, "[]"),
		DeliveryMethod:       "pt_upload",
		OwnedByHexgate:       true,
		TargetStorageID:      storageID,
		DownloaderID:         dlID,
		InfoHash:             infoHash,
		SelectedFilesJSON:    mustMarshalJSON(preselectedIndices, "[]"),
		QualityJSON:          qualJSON,
		Status:               database.AttemptStatusSubmitting,
		ReplacedAttemptID:    replacedAttemptID,
		CreatedAt:            now,
	}
	_ = s.store.Subscriptions.CreateAttempt(s.store.DB, attempt)

	tags := []string{"hexgate", fmt.Sprintf("sub-%d", sub.ID)}
	if isTrial {
		tags = append(tags, "trial")
	}
	subResp, subErr := s.downloaders.Submit(ctx, dlID, vfsplugin.DownloaderSubmitRequest{
		Kind:       payloadKind,
		PayloadB64: payloadB64,
		Magnet:     magnetURL,
		InfoHash:   infoHash,
		Category:   "hexgate",
		Tags:       tags,
		Paused:     wantSelective,
	})
	if subErr != nil {
		attempt.Status = database.AttemptStatusFailed
		attempt.FailureReason = subErr.Error()
		attempt.Blacklisted = true
		_ = s.store.Subscriptions.SaveAttempt(s.store.DB, attempt)
		if !isTrial {
			s.restoreClaimedWanted(claimedIDs, database.WantedStatusWanted)
		}
		return 0, attempt, subErr
	}

	if subResp.InfoHash != "" {
		attempt.InfoHash = strings.ToLower(strings.TrimSpace(subResp.InfoHash))
	}
	if subResp.AlreadyExists {
		// Existing torrent in downloader was not created by this attempt -> never auto-delete its files.
		attempt.OwnedByHexgate = false
	}

	// If selective mode was requested, apply file selection diff then resume!
	if wantSelective && attempt.InfoHash != "" {
		selected := preselectedIndices
		if len(selected) == 0 {
			task, gErr := s.downloaders.GetTorrent(ctx, dlID, vfsplugin.DownloaderGetRequest{
				InfoHash:     attempt.InfoHash,
				IncludeFiles: true,
			})
			if gErr != nil || task == nil || len(task.Files) == 0 {
				if attempt.OwnedByHexgate {
					_, _ = s.downloaders.DeleteTasks(ctx, dlID, vfsplugin.DownloaderDeleteRequest{
						Hashes:      []string{attempt.InfoHash},
						DeleteFiles: true,
					})
				}
				attempt.Status = database.AttemptStatusFailed
				attempt.FailureReason = "挑集模式未能获取种子文件列表，已中止以避免全包下载"
				_ = s.store.Subscriptions.SaveAttempt(s.store.DB, attempt)
				if !isTrial {
					s.restoreClaimedWanted(claimedIDs, database.WantedStatusWanted)
				}
				return 0, attempt, fmt.Errorf("挑集模式获取种子文件列表失败: %w", gErr)
			}
			selected, _ = matchDownloaderFilesToWanted(media, task.Files, units)
			if len(selected) == 0 && countVideoFiles(task.Files) > 0 {
				if attempt.OwnedByHexgate {
					_, _ = s.downloaders.DeleteTasks(ctx, dlID, vfsplugin.DownloaderDeleteRequest{
						Hashes:      []string{attempt.InfoHash},
						DeleteFiles: true,
					})
				}
				attempt.Status = database.AttemptStatusFailed
				attempt.FailureReason = "种子内未匹配到当前缺失剧集，已跳过避免全量下载"
				_ = s.store.Subscriptions.SaveAttempt(s.store.DB, attempt)
				if !isTrial {
					s.restoreClaimedWanted(claimedIDs, database.WantedStatusWanted)
				}
				return 0, nil, nil
			}
		}
		if len(selected) > 0 {
			if _, selErr := s.downloaders.SetFileSelection(ctx, dlID, vfsplugin.DownloaderSelectFilesRequest{
				InfoHash:        attempt.InfoHash,
				SelectedIndices: selected,
			}); selErr != nil {
				attempt.Status = database.AttemptStatusFailed
				attempt.FailureReason = fmt.Sprintf("设置种子挑集失败，保持暂停避免全包下载: %v", selErr)
				_ = s.store.Subscriptions.SaveAttempt(s.store.DB, attempt)
				if !isTrial {
					s.restoreClaimedWanted(claimedIDs, database.WantedStatusWanted)
				}
				return 0, attempt, selErr
			}
			attempt.SelectedFilesJSON = mustMarshalJSON(selected, "[]")
		}
		if resErr := s.downloaders.Resume(ctx, dlID, attempt.InfoHash); resErr != nil {
			return 0, attempt, fmt.Errorf("恢复挑集下载失败: %w", resErr)
		}
	}

	if isTrial {
		attempt.Status = database.AttemptStatusTrial
	} else {
		attempt.Status = database.AttemptStatusActive
	}
	_ = s.store.Subscriptions.SaveAttempt(s.store.DB, attempt)

	if !isTrial {
		for _, uid := range claimedIDs {
			_ = s.store.DB.Model(&database.SubscriptionWantedItem{}).Where("id = ?", uid).Updates(map[string]any{
				"active_attempt_id": attempt.ID,
				"active_info_hash":  attempt.InfoHash,
				"grabbed_at":        &now,
				"updated_at":        now,
			}).Error
		}
		modeNote := "整包/单种直下"
		if wantSelective && len(preselectedIndices) > 0 {
			modeNote = fmt.Sprintf("整季包暂停挑集（仅下 %d 个缺失文件）", len(preselectedIndices))
		}
		_ = s.store.Subscriptions.RecordActivity(s.store.DB, &database.SubscriptionActivity{
			SubscriptionID: sub.ID,
			EventType:      "pt_submitted",
			Summary:        fmt.Sprintf("已投递 PT 下载（%s · %s，%d 单元）: %s", sc.cand.Provider, modeNote, len(claimedIDs), sc.cand.Title),
		})
	} else {
		_ = s.store.Subscriptions.RecordActivity(s.store.DB, &database.SubscriptionActivity{
			SubscriptionID: sub.ID,
			EventType:      "pt_trial_started",
			Summary:        fmt.Sprintf("原种停滞，已并行启动备用 PT 试用源（trial）: %s", sc.cand.Title),
		})
	}
	return len(claimedIDs), attempt, nil
}

func (s *Service) resolvePTPayload(ctx context.Context, cand database.ResourceCandidate) (kind, payloadB64, magnetURL, infoHash string, files []vfsplugin.TorrentFileInfo, err error) {
	infoHash = strings.ToLower(strings.TrimSpace(cand.InfoHash))
	dlURL := strings.TrimSpace(cand.DownloadURL)

	if strings.HasPrefix(strings.ToLower(dlURL), "magnet:?") || cand.SourceKind == "magnet" {
		if infoHash == "" {
			infoHash = vfsplugin.ExtractMagnetInfoHash(dlURL)
		}
		return "magnet", "", dlURL, infoHash, nil, nil
	}
	if s.sources != nil && strings.TrimSpace(cand.SourceInstanceID) != "" {
		resp, fErr := s.sources.FetchSourcePayload(ctx, cand.SourceInstanceID, vfsplugin.SourcePayloadRequest{
			ExternalID:  cand.ExternalID,
			DownloadURL: dlURL,
		})
		if fErr != nil {
			return "", "", "", "", nil, fmt.Errorf("拉取种子载荷失败: %w", fErr)
		}
		if resp == nil {
			return "", "", "", "", nil, fmt.Errorf("源插件返回空种子载荷")
		}
		if resp.Kind == "magnet" && resp.Magnet != "" {
			ih := resp.InfoHash
			if ih == "" {
				ih = vfsplugin.ExtractMagnetInfoHash(resp.Magnet)
			}
			return "magnet", "", resp.Magnet, ih, nil, nil
		}
		if resp.PayloadB64 != "" {
			raw, dErr := base64.StdEncoding.DecodeString(resp.PayloadB64)
			if dErr != nil {
				return "", "", "", "", nil, fmt.Errorf("种子 base64 解码失败: %w", dErr)
			}
			meta, mErr := vfsplugin.ParseTorrentMeta(raw)
			if mErr != nil {
				return "", "", "", "", nil, fmt.Errorf("种子 8MiB Bencode 校验失败: %w", mErr)
			}
			return "torrent", resp.PayloadB64, "", meta.InfoHash, meta.Files, nil
		}
	}
	if strings.HasPrefix(strings.ToLower(dlURL), "magnet:?") {
		return "magnet", "", dlURL, vfsplugin.ExtractMagnetInfoHash(dlURL), nil, nil
	}
	return "", "", "", "", nil, fmt.Errorf("无法解析 PT 种子载荷（缺少 source_instance_id 或 magnet）")
}

// PollPTAttempts advances all active, trial, replacement_pending, and cleanup_pending PT attempts:
// - detects stalled downloads -> landing_brake guard -> parallel trial replacement;
// - promotes trial once downloaded_bytes >= trial_min_bytes_growth, safely deleting or retaining old torrent;
// - hardlink-stages completed downloads -> uploads to cloud storage -> cleans staging -> triggers Cloud STRM;
// - cleans up cleanup_pending torrents once seed_guard requirements are satisfied.
func (s *Service) PollPTAttempts(ctx context.Context) (*PTPollReport, error) {
	rep := &PTPollReport{}
	if s.downloaders == nil {
		return rep, nil
	}
	attempts, err := s.store.Subscriptions.ListAttemptsByStatuses(s.store.DB, "pt_upload", []string{
		database.AttemptStatusSubmitting,
		database.AttemptStatusActive,
		database.AttemptStatusTrial,
		database.AttemptStatusReplacementPending,
		database.AttemptStatusCleanupPending,
	})
	if err != nil {
		return rep, err
	}

	now := s.now()
	stalledMins := 30
	trialMinBytes := int64(5 * 1024 * 1024)
	if cfg := s.currentConfig(); cfg != nil {
		if cfg.Subscription.StalledMinutesBeforeReplace > 0 {
			stalledMins = cfg.Subscription.StalledMinutesBeforeReplace
		}
		if cfg.Subscription.TrialMinBytesGrowth > 0 {
			trialMinBytes = cfg.Subscription.TrialMinBytesGrowth
		}
	}
	stalledDur := time.Duration(stalledMins) * time.Minute

	for i := range attempts {
		att := &attempts[i]
		rep.CheckedAttempts++

		if att.Status == database.AttemptStatusCleanupPending {
			if cleaned := s.tryCleanupSeedGuardedAttempt(ctx, att); cleaned {
				rep.SeedCleaned++
			}
			continue
		}

		if att.Status == database.AttemptStatusSubmitting && now.Sub(att.CreatedAt) > 10*time.Minute {
			if att.InfoHash != "" && att.DownloaderID != "" && att.OwnedByHexgate {
				_, _ = s.downloaders.DeleteTasks(ctx, att.DownloaderID, vfsplugin.DownloaderDeleteRequest{
					Hashes:      []string{att.InfoHash},
					DeleteFiles: true,
				})
			}
			att.Status = database.AttemptStatusFailed
			att.FailureReason = "提交阶段超时卡死，已释放工单重试"
			_ = s.store.Subscriptions.SaveAttempt(s.store.DB, att)
			var uids []uint
			_ = json.Unmarshal([]byte(att.UnitsJSON), &uids)
			s.releaseWantedForImmediateFallback(uids)
			continue
		}

		if att.InfoHash == "" || att.DownloaderID == "" {
			continue
		}

		// High-frequency poll uses include_files=false to avoid unnecessary disk IO on downloader.
		task, tErr := s.downloaders.GetTorrent(ctx, att.DownloaderID, vfsplugin.DownloaderGetRequest{
			InfoHash:     att.InfoHash,
			IncludeFiles: false,
		})
		if tErr != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("查询下载任务失败(%s): %v", att.InfoHash, tErr))
			continue
		}
		if task == nil {
			// Task disappeared externally.
			if att.Status == database.AttemptStatusTrial {
				s.failTrialAndRestoreOriginal(att, "试用源任务在下载器中消失")
			} else {
				att.Status = database.AttemptStatusFailed
				att.FailureReason = "下载任务已在下载器中被移除"
				_ = s.store.Subscriptions.SaveAttempt(s.store.DB, att)
				var uids []uint
				_ = json.Unmarshal([]byte(att.UnitsJSON), &uids)
				s.releaseWantedForImmediateFallback(uids)
			}
			continue
		}

		if task.SavePath != "" && att.SavePath == "" {
			att.SavePath = task.SavePath
		}

		// 1. Handle Trial promotion once real network bytes >= trialMinBytes.
		if att.Status == database.AttemptStatusTrial {
			if task.DownloadedBytes >= trialMinBytes || isTaskCompleted(task) {
				s.promoteTrialAttempt(ctx, att, task)
				rep.TrialPromoted++
				if isTaskCompleted(task) {
					if ok, uErr := s.handleCompletedPTAttempt(ctx, att, task); ok {
						rep.StagedUploaded++
					} else if uErr != nil {
						rep.Warnings = append(rep.Warnings, uErr.Error())
					}
				}
				continue
			}
			// Check if trial itself stalled.
			if s.updateStallTracker(att, task, now) >= stalledDur {
				s.failTrialAndRestoreOriginal(att, fmt.Sprintf("试用源 %d 分钟无有效下载增长", stalledMins))
				if att.OwnedByHexgate {
					_, _ = s.downloaders.DeleteTasks(ctx, att.DownloaderID, vfsplugin.DownloaderDeleteRequest{
						Hashes:      []string{att.InfoHash},
						DeleteFiles: true,
					})
				}
			}
			continue
		}

		// 2. Check completion -> hardlink stage -> upload to cloud -> clean staging -> Cloud STRM.
		if isTaskCompleted(task) && (att.Status == database.AttemptStatusActive || att.Status == database.AttemptStatusSubmitting || att.Status == database.AttemptStatusReplacementPending) {
			// If replacement_pending finished first, cancel any pending sibling trial attempt and its task.
			if att.Status == database.AttemptStatusReplacementPending {
				s.cancelSiblingTrialsForOriginal(ctx, att)
				att.Status = database.AttemptStatusActive
				_ = s.store.Subscriptions.SaveAttempt(s.store.DB, att)
			}
			ok, uErr := s.handleCompletedPTAttempt(ctx, att, task)
			if ok {
				rep.StagedUploaded++
			} else if errors.Is(uErr, ErrLandingBrake) {
				rep.LandingBraked++
			} else if uErr != nil {
				rep.Warnings = append(rep.Warnings, uErr.Error())
			}
			continue
		}

		// 3. Track stall & trigger parallel trial replacement when stalled >= stalledDur.
		if att.Status == database.AttemptStatusActive {
			stalledFor := s.updateStallTracker(att, task, now)
			if stalledFor >= stalledDur {
				// First check directory-level landing_brake: never burn ratio switching torrents when mount is missing!
				if s.checkAndBrakeIfLandingBroken(att, task) {
					rep.LandingBraked++
					continue
				}
				if started := s.startParallelTrialReplacement(ctx, att); started {
					rep.TrialStarted++
				}
			}
		}
	}

	return rep, nil
}

func isTaskCompleted(t *vfsplugin.DownloaderTask) bool {
	if t == nil {
		return false
	}
	return t.Progress >= 0.9999 || t.State == "seeding" || t.State == "completed"
}

func (s *Service) updateStallTracker(att *database.SubscriptionAttempt, task *vfsplugin.DownloaderTask, now time.Time) time.Duration {
	if task.DownloadedBytes > att.LastDownloadedBytes {
		att.LastDownloadedBytes = task.DownloadedBytes
		att.StalledSince = nil
		_ = s.store.Subscriptions.SaveAttempt(s.store.DB, att)
		return 0
	}
	if task.DownloadSpeed > 0 {
		att.StalledSince = nil
		_ = s.store.Subscriptions.SaveAttempt(s.store.DB, att)
		return 0
	}
	if att.StalledSince == nil {
		ts := now
		att.StalledSince = &ts
		_ = s.store.Subscriptions.SaveAttempt(s.store.DB, att)
		return 0
	}
	return now.Sub(*att.StalledSince)
}

func (s *Service) checkAndBrakeIfLandingBroken(att *database.SubscriptionAttempt, task *vfsplugin.DownloaderTask) bool {
	if s.isLandingBrakeActive(att.DownloaderID) {
		return true
	}
	savePath := strings.TrimSpace(task.SavePath)
	if savePath == "" {
		savePath = strings.TrimSpace(att.SavePath)
	}
	if savePath == "" {
		return false
	}
	localDir, mapped := s.MapRemoteToLocalPath(att.DownloaderID, savePath)
	if !mapped {
		// Unmapped path in config: only brake if explicit mappings exist for this downloader.
		cfg := s.currentConfig()
		hasMappingForDL := false
		if cfg != nil {
			for _, m := range cfg.Subscription.DownloaderPathMappings {
				if m.DownloaderID == "" || strings.EqualFold(m.DownloaderID, att.DownloaderID) {
					hasMappingForDL = true
					break
				}
			}
		}
		if !hasMappingForDL {
			return false
		}
	}
	info, err := os.Stat(localDir)
	if err != nil || !info.IsDir() {
		reason := fmt.Sprintf("下载器 %s 落点目录在宿主机不可见（%s -> %s），已触发目录级换源刹车", att.DownloaderID, savePath, localDir)
		s.recordLandingBrake(att.DownloaderID, localDir, reason)
		_ = s.store.Subscriptions.RecordActivity(s.store.DB, &database.SubscriptionActivity{
			SubscriptionID: att.SubscriptionID,
			EventType:      "landing_brake_triggered",
			DedupeKey:      fmt.Sprintf("landing_brake:%d:%s", att.SubscriptionID, localDir),
			Summary:        reason,
		})
		return true
	}
	s.clearLandingBrake(att.DownloaderID, localDir)
	return false
}

func (s *Service) startParallelTrialReplacement(ctx context.Context, oldAtt *database.SubscriptionAttempt) bool {
	sub, err := s.store.Subscriptions.GetSubscriptionByID(s.store.DB, oldAtt.SubscriptionID)
	if err != nil {
		return false
	}
	media, err := s.store.Subscriptions.GetMediaItemByID(s.store.DB, sub.MediaItemID)
	if err != nil {
		return false
	}
	seasons, _ := s.store.Subscriptions.ListMediaSeasons(s.store.DB, media.ID)

	var unitIDs []uint
	_ = json.Unmarshal([]byte(oldAtt.UnitsJSON), &unitIDs)
	if len(unitIDs) == 0 {
		return false
	}
	allWanted, _ := s.store.Subscriptions.ListWantedBySubscription(s.store.DB, sub.ID, true)
	unitMap := map[uint]database.SubscriptionWantedItem{}
	for _, w := range allWanted {
		unitMap[w.ID] = w
	}
	units := make([]database.SubscriptionWantedItem, 0, len(unitIDs))
	for _, id := range unitIDs {
		if w, ok := unitMap[id]; ok {
			units = append(units, w)
		}
	}
	if len(units) == 0 {
		return false
	}

	candidates, err := s.store.Subscriptions.ListRecentCandidates(s.store.DB, 200)
	if err != nil {
		return false
	}
	ident := mediaIdentityFromDB(media, seasons)
	storageID := s.resolveTargetStorageID(sub)

	// Load subscription rule set or smart policy so trial replacements obey H&R, FreeOnly, MinSeeders, Watchable, etc.
	var ruleView *RuleSetView
	if sub.SelectionMode == database.SelectionModeRule {
		if sub.RuleSetID == nil || *sub.RuleSetID == 0 {
			return false
		}
		rs, rErr := s.store.Subscriptions.GetRuleSetByID(s.store.DB, *sub.RuleSetID)
		if rErr != nil || rs == nil {
			return false
		}
		v, dErr := decodeRuleSetStrict(*rs)
		if dErr != nil {
			return false
		}
		ruleView = &v
	}
	smartPolicy := matcher.DefaultSmartPolicy()
	if mem, mErr := s.GetSmartMemory(); mErr == nil {
		smartPolicy = mem.Defaults
	}
	if strings.TrimSpace(sub.SmartPolicyJSON) != "" && sub.SmartPolicyJSON != "{}" {
		_ = json.Unmarshal([]byte(sub.SmartPolicyJSON), &smartPolicy)
	}

	// Find best alternative PT candidate that passes policy checks, is not the same fingerprint/info_hash, and not blacklisted.
	var best *scoredCandidate
	for _, cand := range candidates {
		if cand.SourceKind != "torrent" && cand.SourceKind != "magnet" {
			continue
		}
		if cand.Fingerprint == oldAtt.CandidateFingerprint || (oldAtt.InfoHash != "" && strings.EqualFold(cand.InfoHash, oldAtt.InfoHash)) {
			continue
		}
		if bl, _ := s.store.Subscriptions.IsCandidateBlacklisted(s.store.DB, sub.ID, cand.Fingerprint); bl {
			continue
		}
		candIn := matcher.CandidateInput{
			SourceKind:     cand.SourceKind,
			Provider:       cand.Provider,
			Title:          cand.Title,
			Subtitle:       cand.Subtitle,
			IMDbID:         cand.IMDbID,
			DoubanID:       cand.DoubanID,
			TMDBID:         cand.TMDBID,
			SizeBytes:      cand.SizeBytes,
			Seeders:        cand.Seeders,
			DownloadFactor: cand.DownloadFactor,
			HitAndRun:      cand.HitAndRun,
		}
		parsed := decodeOrParseCandidate(cand, candIn)
		idMatch := matcher.MatchIdentity(ident, candIn, parsed)
		if !idMatch.Matched || idMatch.IDConflict {
			continue
		}
		matched := matchCandidateToPendingUnits(media.Kind, parsed, units)
		if len(matched) < len(units) {
			continue
		}
		var verdict matcher.RuleVerdict
		if ruleView != nil {
			verdict = matcher.EvaluateRuleSet(candIn, parsed, ruleView.Spec)
			if !verdict.Accepted {
				continue
			}
		} else {
			if okSmart, _ := matcher.SmartEligible(candIn, parsed, smartPolicy); !okSmart {
				continue
			}
			if !matcher.Watchable(ident, parsed, smartPolicy.WatchableLanguages) {
				continue
			}
			resRank, srcRank, _ := matcher.QualityVector(parsed.Resolution, parsed.SourceTier)
			verdict = matcher.RuleVerdict{Accepted: true, Score: float64(resRank*100 + srcRank*10)}
		}
		sc := scoredCandidate{
			cand:         cand,
			parsed:       parsed,
			identity:     idMatch,
			verdict:      verdict,
			matchedUnits: matched,
			method:       "pt_upload",
		}
		if best == nil || sc.verdict.Score > best.verdict.Score {
			cp := sc
			best = &cp
		}
	}
	if best == nil {
		_ = s.store.Subscriptions.RecordActivity(s.store.DB, &database.SubscriptionActivity{
			SubscriptionID: sub.ID,
			EventType:      "pt_stalled_no_replacement",
			DedupeKey:      fmt.Sprintf("stalled_no_alt:%d:%d", sub.ID, oldAtt.ID),
			Summary:        fmt.Sprintf("PT 任务长时间停滞，当前候选池暂无可替代的同品质备用种（继续等待）: %s", oldAtt.InfoHash),
		})
		return false
	}

	oldID := oldAtt.ID
	oldAtt.Status = database.AttemptStatusReplacementPending
	_ = s.store.Subscriptions.SaveAttempt(s.store.DB, oldAtt)

	_, _, err = s.executePTDelivery(ctx, sub, media, storageID, *best, units, true, &oldID)
	if err != nil {
		// Revert old attempt back to active if trial launch failed.
		oldAtt.Status = database.AttemptStatusActive
		_ = s.store.Subscriptions.SaveAttempt(s.store.DB, oldAtt)
		return false
	}
	return true
}

func (s *Service) promoteTrialAttempt(ctx context.Context, trialAtt *database.SubscriptionAttempt, task *vfsplugin.DownloaderTask) {
	trialAtt.Status = database.AttemptStatusActive
	trialAtt.LastDownloadedBytes = task.DownloadedBytes
	trialAtt.StalledSince = nil
	_ = s.store.Subscriptions.SaveAttempt(s.store.DB, trialAtt)

	var unitIDs []uint
	_ = json.Unmarshal([]byte(trialAtt.UnitsJSON), &unitIDs)
	now := s.now()
	for _, uid := range unitIDs {
		_ = s.store.DB.Model(&database.SubscriptionWantedItem{}).Where("id = ?", uid).Updates(map[string]any{
			"active_attempt_id": trialAtt.ID,
			"active_info_hash":  trialAtt.InfoHash,
			"updated_at":        now,
		}).Error
	}

	if trialAtt.ReplacedAttemptID == nil {
		return
	}
	oldAtt, err := s.store.Subscriptions.GetAttempt(s.store.DB, *trialAtt.ReplacedAttemptID)
	if err != nil || oldAtt == nil {
		return
	}
	oldAtt.Blacklisted = true

	// Safety guards before deleting old torrent: ownership + H&R protection + path overlap guard.
	canDelete, retainReason := s.canSafelyDeleteTorrent(oldAtt, trialAtt)
	if canDelete && oldAtt.InfoHash != "" && oldAtt.DownloaderID != "" {
		_, _ = s.downloaders.DeleteTasks(ctx, oldAtt.DownloaderID, vfsplugin.DownloaderDeleteRequest{
			Hashes:      []string{oldAtt.InfoHash},
			DeleteFiles: true,
		})
		oldAtt.Status = database.AttemptStatusSuperseded
		oldAtt.FailureReason = "已由试用源晋升替换并安全清理旧种"
	} else {
		oldAtt.Status = database.AttemptStatusRetained
		oldAtt.FailureReason = retainReason
	}
	_ = s.store.Subscriptions.SaveAttempt(s.store.DB, oldAtt)

	_ = s.store.Subscriptions.RecordActivity(s.store.DB, &database.SubscriptionActivity{
		SubscriptionID: trialAtt.SubscriptionID,
		EventType:      "pt_trial_promoted",
		Summary:        fmt.Sprintf("备用 PT 试用源已产生有效下载并正式晋升（旧种处理：%s）", oldAtt.Status),
	})
}

func (s *Service) failTrialAndRestoreOriginal(trialAtt *database.SubscriptionAttempt, reason string) {
	trialAtt.Status = database.AttemptStatusFailed
	trialAtt.Blacklisted = true
	trialAtt.FailureReason = reason
	_ = s.store.Subscriptions.SaveAttempt(s.store.DB, trialAtt)

	if trialAtt.ReplacedAttemptID != nil {
		if oldAtt, err := s.store.Subscriptions.GetAttempt(s.store.DB, *trialAtt.ReplacedAttemptID); err == nil && oldAtt != nil && oldAtt.Status == database.AttemptStatusReplacementPending {
			oldAtt.Status = database.AttemptStatusActive
			_ = s.store.Subscriptions.SaveAttempt(s.store.DB, oldAtt)
		}
	}
	_ = s.store.Subscriptions.RecordActivity(s.store.DB, &database.SubscriptionActivity{
		SubscriptionID: trialAtt.SubscriptionID,
		EventType:      "pt_trial_failed",
		Summary:        fmt.Sprintf("并行试用源失败已拉黑（%s）", reason),
	})
}

func (s *Service) canSafelyDeleteTorrent(oldAtt, newAtt *database.SubscriptionAttempt) (bool, string) {
	if !oldAtt.OwnedByHexgate {
		return false, "非 Hexgate 创建的任务（保留不做删除）"
	}
	respectHR := true
	if cfg := s.currentConfig(); cfg != nil {
		respectHR = cfg.Subscription.SeedGuard.RespectHR
	}
	if respectHR && oldAtt.CandidateID != nil {
		cand, err := s.store.Subscriptions.GetCandidateByID(s.store.DB, *oldAtt.CandidateID)
		if err != nil || cand == nil {
			return false, "无法核验 H&R 候选记录（可能已过期或查询失败），保守保留旧种防止违规"
		}
		if cand.HitAndRun != nil && *cand.HitAndRun {
			return false, "命中 H&R 保种护栏，保留旧种防止违规"
		}
	}
	if newAtt != nil && oldAtt.InfoHash != "" && strings.EqualFold(oldAtt.InfoHash, newAtt.InfoHash) {
		return false, "新旧任务共享同一 info_hash，禁止删除"
	}
	return true, ""
}

// handleCompletedPTAttempt maps the completed download to local host files, hardlinks only the
// selected media files into staging_dir/attempt-<id>/ (never touching seeding files), uploads to
// cloud storage via DeliveryBackend.UploadStagedDir, cleans staging hardlinks, and advances status.
func (s *Service) handleCompletedPTAttempt(ctx context.Context, att *database.SubscriptionAttempt, task *vfsplugin.DownloaderTask) (bool, error) {
	if s.delivery == nil {
		return false, ErrDeliveryUnsup
	}
	sub, err := s.store.Subscriptions.GetSubscriptionByID(s.store.DB, att.SubscriptionID)
	if err != nil {
		return false, err
	}
	media, err := s.store.Subscriptions.GetMediaItemByID(s.store.DB, sub.MediaItemID)
	if err != nil {
		return false, err
	}
	seasons, _ := s.store.Subscriptions.ListMediaSeasons(s.store.DB, media.ID)

	// Query full file list once on completion to stage exact selected files.
	fullTask, gErr := s.downloaders.GetTorrent(ctx, att.DownloaderID, vfsplugin.DownloaderGetRequest{
		InfoHash:     att.InfoHash,
		IncludeFiles: true,
	})
	if gErr == nil && fullTask != nil {
		task = fullTask
	} else if strings.TrimSpace(att.SelectedFilesJSON) != "" && att.SelectedFilesJSON != "[]" && len(task.Files) == 0 {
		return false, fmt.Errorf("挑集任务完成后获取种子文件列表失败，拒绝回退全目录上传: %w", gErr)
	}

	savePath := strings.TrimSpace(task.SavePath)
	if savePath == "" {
		savePath = strings.TrimSpace(att.SavePath)
	}
	localSaveDir, _ := s.MapRemoteToLocalPath(att.DownloaderID, savePath)
	if info, statErr := os.Stat(localSaveDir); statErr != nil || !info.IsDir() {
		reason := fmt.Sprintf("下载已完成但宿主机落点不可读（%s -> %s），暂停上传等待修复挂载", savePath, localSaveDir)
		s.recordLandingBrake(att.DownloaderID, localSaveDir, reason)
		return false, fmt.Errorf("%w: %s", ErrLandingBrake, reason)
	}
	s.clearLandingBrake(att.DownloaderID, localSaveDir)

	sourceFiles := collectCompletedLocalMediaFiles(localSaveDir, task, att.SelectedFilesJSON)
	if len(sourceFiles) == 0 {
		return false, fmt.Errorf("未在落点目录找到可上传的媒体文件: %s", localSaveDir)
	}

	stagingRoot := filepath.Join("data", "staging")
	cleanupStaging := true
	autoDeleteSeed := false
	if cfg := s.currentConfig(); cfg != nil {
		if strings.TrimSpace(cfg.Subscription.StagingDir) != "" {
			stagingRoot = strings.TrimSpace(cfg.Subscription.StagingDir)
		}
		cleanupStaging = cfg.Subscription.CleanupStagingAfterUpload
		autoDeleteSeed = cfg.Subscription.SeedGuard.AutoDeleteAfterSatisfied
	}

	stageDir := filepath.Join(stagingRoot, fmt.Sprintf("attempt-%d", att.ID))
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return false, fmt.Errorf("创建暂存目录失败: %w", err)
	}

	stagedFiles := make([]string, 0, len(sourceFiles))
	usedCopyFallback := false
	for _, src := range sourceFiles {
		rel := filepath.Base(src)
		if r, rErr := filepath.Rel(localSaveDir, src); rErr == nil && !strings.HasPrefix(r, "..") {
			rel = r
		}
		dst := filepath.Join(stageDir, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return false, err
		}
		_ = os.Remove(dst)
		if linkErr := os.Link(src, dst); linkErr != nil {
			if !errors.Is(linkErr, syscall.EXDEV) {
				return false, fmt.Errorf("硬链接暂存文件失败(%s): %w", src, linkErr)
			}
			// Cross-device fallback: copy without modifying or moving the original seeding file.
			if copyErr := copyFilePreservingSource(src, dst); copyErr != nil {
				return false, fmt.Errorf("跨设备复制暂存文件失败(%s): %w", src, copyErr)
			}
			usedCopyFallback = true
		}
		stagedFiles = append(stagedFiles, dst)
	}

	att.StageLocalPath = stageDir
	att.Status = database.AttemptStatusUploading
	_ = s.store.Subscriptions.SaveAttempt(s.store.DB, att)

	var unitIDs []uint
	_ = json.Unmarshal([]byte(att.UnitsJSON), &unitIDs)
	allUnits := s.loadWantedByIDs(unitIDs)
	// When an owned season pack was extended for newly aired episodes, do not clobber already-fulfilled/upgraded units.
	activeUnitIDs := make([]uint, 0, len(allUnits))
	units := make([]database.SubscriptionWantedItem, 0, len(allUnits))
	for _, u := range allUnits {
		if u.Status == database.WantedStatusFulfilled {
			continue
		}
		activeUnitIDs = append(activeUnitIDs, u.ID)
		units = append(units, u)
	}
	if len(activeUnitIDs) > 0 {
		_ = s.store.DB.Model(&database.SubscriptionWantedItem{}).Where("id IN ?", activeUnitIDs).Updates(map[string]any{
			"status":     database.WantedStatusUploading,
			"updated_at": s.now(),
		}).Error
	}

	outcome, uErr := s.delivery.UploadStagedDir(ctx, StageUploadRequest{
		StorageID:     att.TargetStorageID,
		LocalStageDir: stageDir,
		Files:         stagedFiles,
		PipelineHint:  s.buildPipelineHint(sub, media, units),
	})
	if uErr != nil {
		att.Status = database.AttemptStatusActive // allow retry on next poll
		att.FailureReason = uErr.Error()
		_ = s.store.Subscriptions.SaveAttempt(s.store.DB, att)
		_ = s.store.Subscriptions.RecordActivity(s.store.DB, &database.SubscriptionActivity{
			SubscriptionID: sub.ID,
			EventType:      "pt_upload_failed",
			DedupeKey:      fmt.Sprintf("pt_upload_fail:%d:%d", sub.ID, att.ID),
			Summary:        fmt.Sprintf("PT 暂存上传至云盘失败（保留暂存待重试）: %v", uErr),
		})
		return false, uErr
	}

	if cleanupStaging {
		_ = os.RemoveAll(stageDir)
	}

	if autoDeleteSeed && att.OwnedByHexgate {
		att.Status = database.AttemptStatusCleanupPending
	} else {
		att.Status = database.AttemptStatusImported
	}
	var pipeID *uint
	remotePath := ""
	if outcome != nil {
		remotePath = outcome.RemotePath
		att.RemotePath = remotePath
		if outcome.PipelineJobID > 0 {
			p := outcome.PipelineJobID
			pipeID = &p
			att.PipelineJobID = pipeID
		}
	}
	_ = s.store.Subscriptions.SaveAttempt(s.store.DB, att)

	var qual matcher.QualitySnapshot
	if err := json.Unmarshal([]byte(att.QualityJSON), &qual); err != nil || qual.Version == 0 {
		qual = matcher.QualitySnapshot{Version: matcher.SnapshotVersion}
	}
	s.markUnitsFulfilledOrOrganizing(activeUnitIDs, att.TargetStorageID, remotePath, pipeID, qual)

	stageMode := "零拷贝硬链暂存"
	if usedCopyFallback {
		stageMode = "跨盘复制暂存"
	}
	_ = s.store.Subscriptions.RecordActivity(s.store.DB, &database.SubscriptionActivity{
		SubscriptionID: sub.ID,
		EventType:      "pt_uploaded_to_cloud",
		Summary:        fmt.Sprintf("PT 下载完成，经%s上传 %d 个文件至云盘并接入整理/Cloud STRM（原做种文件完好）", stageMode, len(stagedFiles)),
	})
	s.recomputeStatusNow(sub, media, seasons)
	return true, nil
}

func (s *Service) tryCleanupSeedGuardedAttempt(ctx context.Context, att *database.SubscriptionAttempt) bool {
	canDel, reason := s.canSafelyDeleteTorrent(att, nil)
	if !canDel {
		att.Status = database.AttemptStatusRetained
		att.FailureReason = reason
		_ = s.store.Subscriptions.SaveAttempt(s.store.DB, att)
		return false
	}
	task, err := s.downloaders.GetTorrent(ctx, att.DownloaderID, vfsplugin.DownloaderGetRequest{InfoHash: att.InfoHash})
	if err != nil {
		return false
	}
	if task == nil {
		att.Status = database.AttemptStatusImported
		_ = s.store.Subscriptions.SaveAttempt(s.store.DB, att)
		return true
	}

	minHours := 72
	minRatio := 1.0
	if cfg := s.currentConfig(); cfg != nil {
		if cfg.Subscription.SeedGuard.MinSeedHours > 0 {
			minHours = cfg.Subscription.SeedGuard.MinSeedHours
		}
		if cfg.Subscription.SeedGuard.MinSeedRatio > 0 {
			minRatio = cfg.Subscription.SeedGuard.MinSeedRatio
		}
	}
	if task.SeedingTimeSec < int64(minHours)*3600 || task.Ratio < minRatio {
		return false
	}
	if _, err := s.downloaders.DeleteTasks(ctx, att.DownloaderID, vfsplugin.DownloaderDeleteRequest{
		Hashes:      []string{att.InfoHash},
		DeleteFiles: true,
	}); err != nil {
		return false
	}
	att.Status = database.AttemptStatusImported
	_ = s.store.Subscriptions.SaveAttempt(s.store.DB, att)
	_ = s.store.Subscriptions.RecordActivity(s.store.DB, &database.SubscriptionActivity{
		SubscriptionID: att.SubscriptionID,
		EventType:      "pt_seed_guard_cleaned",
		Summary:        fmt.Sprintf("已满足保种要求（做种 %.1fh / 分享率 %.2f），自动清理本地做种文件", float64(task.SeedingTimeSec)/3600, task.Ratio),
	})
	return true
}

func collectCompletedLocalMediaFiles(localSaveDir string, task *vfsplugin.DownloaderTask, selectedFilesJSON string) []string {
	var selectedSet map[int]struct{}
	var selectedList []int
	if strings.TrimSpace(selectedFilesJSON) != "" && selectedFilesJSON != "[]" {
		if err := json.Unmarshal([]byte(selectedFilesJSON), &selectedList); err == nil && len(selectedList) > 0 {
			selectedSet = make(map[int]struct{}, len(selectedList))
			for _, idx := range selectedList {
				selectedSet[idx] = struct{}{}
			}
		}
	}

	absBase, err := filepath.Abs(filepath.Clean(localSaveDir))
	if err != nil {
		return nil
	}
	var out []string
	if len(task.Files) > 0 {
		for _, f := range task.Files {
			if len(selectedSet) > 0 {
				if _, ok := selectedSet[f.Index]; !ok {
					continue
				}
			} else if !f.Selected && f.Progress < 0.99 {
				continue
			}
			if !isVideoFileName(f.Name) {
				continue
			}
			full := filepath.Join(absBase, filepath.FromSlash(f.Name))
			if rel, rErr := filepath.Rel(absBase, full); rErr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			if info, err := os.Stat(full); err == nil && !info.IsDir() {
				out = append(out, full)
			}
		}
		if len(out) > 0 || len(selectedSet) > 0 {
			return out
		}
	}
	if len(selectedSet) > 0 {
		return nil
	}

	// Fallback: walk task.RootName under localSaveDir (never walk the entire shared localSaveDir when RootName is empty).
	rootName := strings.TrimSpace(task.RootName)
	if rootName == "" {
		return nil
	}
	root := filepath.Join(absBase, filepath.FromSlash(rootName))
	if rel, rErr := filepath.Rel(absBase, root); rErr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil
	}
	if _, err := os.Stat(root); err != nil {
		return nil
	}
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if isVideoFileName(d.Name()) {
			out = append(out, p)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func (s *Service) cancelSiblingTrialsForOriginal(ctx context.Context, orig *database.SubscriptionAttempt) {
	if orig == nil {
		return
	}
	var origUnits []uint
	_ = json.Unmarshal([]byte(orig.UnitsJSON), &origUnits)
	origSet := make(map[uint]bool, len(origUnits))
	for _, id := range origUnits {
		origSet[id] = true
	}
	var trials []database.SubscriptionAttempt
	if err := s.store.DB.Where("subscription_id = ? AND status = ? AND id <> ?", orig.SubscriptionID, database.AttemptStatusTrial, orig.ID).Find(&trials).Error; err != nil {
		return
	}
	for i := range trials {
		tr := &trials[i]
		var trUnits []uint
		_ = json.Unmarshal([]byte(tr.UnitsJSON), &trUnits)
		overlaps := len(origSet) == 0
		for _, id := range trUnits {
			if origSet[id] {
				overlaps = true
				break
			}
		}
		if !overlaps {
			continue
		}
		tr.Status = database.AttemptStatusCancelled
		tr.FailureReason = "原种子抢先完成，已取消并行试用源"
		_ = s.store.Subscriptions.SaveAttempt(s.store.DB, tr)
		if tr.OwnedByHexgate && tr.DownloaderID != "" && tr.InfoHash != "" {
			_, _ = s.downloaders.DeleteTasks(ctx, tr.DownloaderID, vfsplugin.DownloaderDeleteRequest{
				Hashes:      []string{tr.InfoHash},
				DeleteFiles: true,
			})
		}
	}
}

func matchDownloaderFilesToWanted(media *database.MediaItem, files []vfsplugin.DownloaderFile, pending []database.SubscriptionWantedItem) ([]int, []database.SubscriptionWantedItem) {
	if media.Kind == "movie" {
		var best *vfsplugin.DownloaderFile
		for i := range files {
			f := &files[i]
			if !isVideoFileName(f.Name) {
				continue
			}
			if best == nil || f.Size > best.Size {
				best = f
			}
		}
		if best != nil {
			return []int{best.Index}, pending
		}
		return nil, nil
	}

	pendingMap := make(map[[2]int]database.SubscriptionWantedItem, len(pending))
	singleSeason := 0
	seasonsSeen := map[int]struct{}{}
	for _, w := range pending {
		pendingMap[[2]int{w.SeasonNumber, w.EpisodeNumber}] = w
		seasonsSeen[w.SeasonNumber] = struct{}{}
		singleSeason = w.SeasonNumber
	}
	if len(seasonsSeen) != 1 {
		singleSeason = 0
	}

	idxSet := map[int]struct{}{}
	matchedMap := map[uint]database.SubscriptionWantedItem{}
	for _, f := range files {
		if !isVideoFileName(f.Name) {
			continue
		}
		p := matcher.ParseCandidate(matcher.CandidateInput{Title: f.Name})
		sn := p.Season
		if sn <= 0 {
			if singleSeason > 0 {
				sn = singleSeason
			} else {
				sn = 1
			}
		}
		for _, ep := range p.Episodes {
			if w, ok := pendingMap[[2]int{sn, ep}]; ok {
				idxSet[f.Index] = struct{}{}
				matchedMap[w.ID] = w
			}
		}
	}

	indices := make([]int, 0, len(idxSet))
	for idx := range idxSet {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	units := make([]database.SubscriptionWantedItem, 0, len(matchedMap))
	for _, u := range matchedMap {
		units = append(units, u)
	}
	sort.Slice(units, func(i, j int) bool {
		if units[i].SeasonNumber != units[j].SeasonNumber {
			return units[i].SeasonNumber < units[j].SeasonNumber
		}
		return units[i].EpisodeNumber < units[j].EpisodeNumber
	})
	return indices, units
}

func countVideoFiles(files []vfsplugin.DownloaderFile) int {
	n := 0
	for _, f := range files {
		if isVideoFileName(f.Name) {
			n++
		}
	}
	return n
}

func mergeSortedInts(a, b []int) []int {
	set := map[int]struct{}{}
	for _, v := range a {
		set[v] = struct{}{}
	}
	for _, v := range b {
		set[v] = struct{}{}
	}
	out := make([]int, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Ints(out)
	return out
}

func mergeSortedUints(a, b []uint) []uint {
	set := map[uint]struct{}{}
	for _, v := range a {
		set[v] = struct{}{}
	}
	for _, v := range b {
		set[v] = struct{}{}
	}
	out := make([]uint, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (s *Service) loadWantedByIDs(ids []uint) []database.SubscriptionWantedItem {
	if len(ids) == 0 {
		return nil
	}
	var items []database.SubscriptionWantedItem
	_ = s.store.DB.Where("id IN ?", ids).Find(&items).Error
	return items
}

func copyFilePreservingSource(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Sync()
}
