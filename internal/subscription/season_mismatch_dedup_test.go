package subscription

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/internal/subscription/matcher"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func buildTestTorrentRaw(name string, files []struct {
	path   string
	length int64
}, sourceTag string) []byte {
	var filesBencode string
	for _, f := range files {
		filesBencode += fmt.Sprintf("d6:lengthi%de4:pathl%d:%see", f.length, len(f.path), f.path)
	}
	sourceBencode := ""
	if sourceTag != "" {
		sourceBencode = fmt.Sprintf("6:source%d:%s", len(sourceTag), sourceTag)
	}
	info := fmt.Sprintf("d5:filesl%se4:name%d:%s12:piece lengthi262144e6:pieces20:12345678901234567890%se", filesBencode, len(name), name, sourceBencode)
	return []byte("d4:info" + info + "e")
}

func newMushokuSeason3TestEnv(t *testing.T, tmdbID int) (*Service, *database.Store, *fakeDownloaderCatalog, uint) {
	t.Helper()
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			tmdbID: {
				Kind:             "tv",
				TMDBID:           tmdbID,
				Title:            "无职转生～到了异世界就拿出真本事～",
				OriginalTitle:    "無職転生 ～異世界行ったら本気だす～",
				Year:             2021,
				OriginalLanguage: "ja",
				Status:           "Returning Series",
				Aliases: []string{
					"Mushoku Tensei",
					"Mushoku Tensei: Jobless Reincarnation",
					"Mushoku Tensei: Isekai Ittara Honki Dasu",
				},
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 1,
						Name:         "Season 1",
						AirDate:      "2021-01-11",
						EpisodeCount: 23,
					},
					{
						SeasonNumber: 2,
						Name:         "Season 2",
						AirDate:      "2023-07-03",
						EpisodeCount: 24,
					},
					{
						SeasonNumber: 3,
						Name:         "Season 3",
						AirDate:      "2026-07-04",
						EpisodeCount: 2,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, Name: "E1", AirDate: "2026-07-04"},
							{Number: 2, Name: "E2", AirDate: "2026-07-11"},
						},
					},
				},
			},
		},
	}
	svc, store := newTestService(t, meta)
	dlID := fmt.Sprintf("qb-mushoku-%d", tmdbID)
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "openlist-main", Name: "OpenList", Type: "openlist", Enabled: true},
				{ID: dlID, Name: "qB", Type: "qbittorrent", Category: "downloader", Enabled: true},
			},
		},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:              true,
			DefaultStorageID:     "openlist-main",
			DefaultDownloaderID:  dlID,
			DefaultDeliveryOrder: []string{"pt_upload"},
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }
	dl := newFakeDownloaderCatalog()
	dl.downloaders = []DownloaderInstanceDescriptor{{ID: dlID, Name: "qB Mushoku", PluginType: "qbittorrent"}}
	svc.SetDownloaderCatalog(dl)
	svc.SetDeliveryBackend(&fakeDeliveryBackend{provider: "openlist"})

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:          "tv",
		TMDBID:        tmdbID,
		SelectionMode: "smart",
		Seasons:       []int{3},
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}
	return svc, store, dl, detail.ID
}

func TestComputeCandidateFingerprintStableAcrossRotatingTorrentSignatures(t *testing.T) {
	itemA := vfsplugin.SourceItem{
		SourceKind:  "torrent",
		Provider:    "hdsky",
		ExternalID:  "224673",
		Title:       "Mushoku Tensei 2021 1080p Blu-ray Remux AVC FLAC-7³ACG@OurBits",
		DownloadURL: "https://hdsky.me/download.php?id=224673&t=1796903748&sign=1ca59aaaa",
	}
	itemB := vfsplugin.SourceItem{
		SourceKind:  "torrent",
		Provider:    "hdsky",
		ExternalID:  "224673",
		Title:       "Mushoku Tensei 2021 1080p Blu-ray Remux AVC FLAC-7³ACG@OurBits",
		DownloadURL: "https://hdsky.me/download.php?id=224673&t=1796917163&sign=7840e7bbb",
	}
	if ComputeCandidateFingerprint(itemA) != ComputeCandidateFingerprint(itemB) {
		t.Fatalf("expected identical fingerprint for same PT ExternalID across rotating download signatures")
	}

	// Also verify fallback URL normalization when ExternalID is omitted.
	itemA.ExternalID = ""
	itemB.ExternalID = ""
	if ComputeCandidateFingerprint(itemA) != ComputeCandidateFingerprint(itemB) {
		t.Fatalf("expected identical fingerprint after stripping volatile query params (t, sign)")
	}
}

func TestSeasonMismatchGuardRejectsUnmarkedSeason1ForSeason3(t *testing.T) {
	svc, store, dl, subID := newMushokuSeason3TestEnv(t, 94664)

	rawS01 := buildTestTorrentRaw("[BDRemux] Mushoku Tensei [JP][7³ACG@OurBits]", []struct {
		path   string
		length int64
	}{
		{path: "Mushoku Tensei S01E01-[1080p][JP.BD.Remux].mkv", length: 6000},
		{path: "Mushoku Tensei S01E02-[1080p][JP.BD.Remux].mkv", length: 6100},
	}, "hdsky")
	tMeta, err := vfsplugin.ParseTorrentMeta(rawS01)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}
	svc.SetSourceCatalog(&fakeSourceCatalog{
		sources: []SourceInstanceDescriptor{{ID: "pt-hdsky", Name: "HDSky", PluginType: "pt"}},
		payload: func(_ context.Context, _ string, _ vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
			return &vfsplugin.SourcePayloadResponse{
				Kind:       "torrent",
				PayloadB64: base64.StdEncoding.EncodeToString(rawS01),
				InfoHash:   tMeta.InfoHash,
			}, nil
		},
	})

	seed := 50
	free := 0.0
	_, err = svc.IngestSourceItems(context.Background(), "pt-hdsky", []vfsplugin.SourceItem{
		{
			ExternalID:     "224673",
			SourceKind:     "torrent",
			Provider:       "hdsky",
			Title:          "Mushoku Tensei 2021 1080p Blu-ray Remux AVC FLAC-7³ACG@OurBits",
			Subtitle:       "无职转生：到了异世界就拿出真本事/無職転生～異世界行ったら本気だす～ | 01-24【日语+简繁字幕】",
			DownloadURL:    "https://hdsky.me/download.php?id=224673&t=1&sign=abc",
			Seeders:        &seed,
			DownloadFactor: &free,
		},
	}, false)
	if err != nil {
		t.Fatalf("IngestSourceItems: %v", err)
	}

	rep, err := svc.SearchAndDispatchSubscription(context.Background(), subID, true)
	if err != nil {
		t.Fatalf("SearchAndDispatchSubscription: %v", err)
	}
	if rep.DispatchedUnits != 0 {
		t.Fatalf("unmarked 2021 S01 BDRemux must NOT match 2026 Season 3, got dispatched=%d", rep.DispatchedUnits)
	}
	if len(dl.submitCalls) != 0 {
		t.Fatalf("expected 0 downloader submits, got %d", len(dl.submitCalls))
	}
	var wanted []database.SubscriptionWantedItem
	_ = store.DB.Where("subscription_id = ? AND in_scope = ?", subID, true).Find(&wanted).Error
	if len(wanted) != 2 {
		t.Fatalf("expected 2 wanted items, got %d", len(wanted))
	}
	for _, w := range wanted {
		if w.Status != database.WantedStatusWanted {
			t.Fatalf("expected S03E%02d to remain wanted, got %s", w.EpisodeNumber, w.Status)
		}
	}
}

func TestPTDeliveryRejectsMislabeledTorrentWithWrongSeasonFiles(t *testing.T) {
	svc, store, dl, subID := newMushokuSeason3TestEnv(t, 94665)

	// Malicious / mislabeled torrent: title claims S03 2026, but internal files are S01E01 & S01E02!
	rawWrong := buildTestTorrentRaw("[BDRemux] Mushoku Tensei [JP][7³ACG@OurBits]", []struct {
		path   string
		length int64
	}{
		{path: "Mushoku Tensei S01E01-[1080p][JP.BD.Remux].mkv", length: 6000},
		{path: "Mushoku Tensei S01E02-[1080p][JP.BD.Remux].mkv", length: 6100},
	}, "hdsky")
	tMeta, err := vfsplugin.ParseTorrentMeta(rawWrong)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}
	svc.SetSourceCatalog(&fakeSourceCatalog{
		sources: []SourceInstanceDescriptor{{ID: "pt-hdsky", Name: "HDSky", PluginType: "pt"}},
		payload: func(_ context.Context, _ string, _ vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
			return &vfsplugin.SourcePayloadResponse{
				Kind:       "torrent",
				PayloadB64: base64.StdEncoding.EncodeToString(rawWrong),
				InfoHash:   tMeta.InfoHash,
			}, nil
		},
	})

	seed := 50
	free := 0.0
	_, err = svc.IngestSourceItems(context.Background(), "pt-hdsky", []vfsplugin.SourceItem{
		{
			ExternalID:     "999001",
			SourceKind:     "torrent",
			Provider:       "hdsky",
			Title:          "Mushoku Tensei S03 2026 1080p Blu-ray Remux AVC FLAC-TEST",
			Subtitle:       "无职转生 第三季 中字",
			DownloadURL:    "https://hdsky.me/download.php?id=999001",
			Seeders:        &seed,
			DownloadFactor: &free,
		},
	}, false)
	if err != nil {
		t.Fatalf("IngestSourceItems: %v", err)
	}

	rep, err := svc.SearchAndDispatchSubscription(context.Background(), subID, true)
	if err != nil {
		t.Fatalf("SearchAndDispatchSubscription: %v", err)
	}
	if rep.DispatchedUnits != 0 || len(dl.submitCalls) != 0 {
		t.Fatalf("expected 0 dispatched and 0 submits when torrent files are S01 while wanting S03, got dispatched=%d submits=%d", rep.DispatchedUnits, len(dl.submitCalls))
	}
	var attempts []database.SubscriptionAttempt
	_ = store.DB.Where("subscription_id = ?", subID).Find(&attempts).Error
	if len(attempts) != 0 {
		t.Fatalf("expected 0 attempts created for file-mismatched torrent, got %d", len(attempts))
	}
}

func TestPTDeliveryBlocksSameHashAndCrossSiteSameRootDirDuplicates(t *testing.T) {
	svc, store, dl, subID := newMushokuSeason3TestEnv(t, 94666)

	// Site 1 (HDSky) torrent: contains ONLY S03E01 under root folder "Mushoku.Tensei.S03.GroupA"
	rawSite1 := buildTestTorrentRaw("Mushoku.Tensei.S03.GroupA", []struct {
		path   string
		length int64
	}{
		{path: "Mushoku Tensei S03E01 2160p WEB-DL.mkv", length: 5000},
	}, "hdsky")
	meta1, err := vfsplugin.ParseTorrentMeta(rawSite1)
	if err != nil {
		t.Fatalf("ParseTorrentMeta site1: %v", err)
	}

	// Site 2 (Audiences) cross-site mirror: DIFFERENT info_hash (due to source=audiences), SAME root folder & file size!
	rawSite2 := buildTestTorrentRaw("Mushoku.Tensei.S03.GroupA", []struct {
		path   string
		length int64
	}{
		{path: "Mushoku Tensei S03E01 2160p WEB-DL.mkv", length: 5000},
		{path: "Mushoku Tensei S03E02 2160p WEB-DL.mkv", length: 5200},
	}, "audiences")
	meta2, err := vfsplugin.ParseTorrentMeta(rawSite2)
	if err != nil {
		t.Fatalf("ParseTorrentMeta site2: %v", err)
	}
	if meta1.InfoHash == meta2.InfoHash {
		t.Fatalf("expected distinct info_hashes for cross-site torrents")
	}

	svc.SetSourceCatalog(&fakeSourceCatalog{
		sources: []SourceInstanceDescriptor{
			{ID: "pt-hdsky", Name: "HDSky", PluginType: "pt"},
			{ID: "pt-audiences", Name: "Audiences", PluginType: "pt"},
		},
		payload: func(_ context.Context, srcID string, _ vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
			if srcID == "pt-hdsky" {
				return &vfsplugin.SourcePayloadResponse{
					Kind:       "torrent",
					PayloadB64: base64.StdEncoding.EncodeToString(rawSite1),
					InfoHash:   meta1.InfoHash,
				}, nil
			}
			return &vfsplugin.SourcePayloadResponse{
				Kind:       "torrent",
				PayloadB64: base64.StdEncoding.EncodeToString(rawSite2),
				InfoHash:   meta2.InfoHash,
			}, nil
		},
	})

	seed := 50
	free := 0.0
	// Step 1: Ingest site1 torrent (contains S03E01). Dispatch should claim ONLY S03E01 (not S03E02).
	_, err = svc.IngestSourceItems(context.Background(), "pt-hdsky", []vfsplugin.SourceItem{
		{
			ExternalID:     "s3-hdsky-1",
			SourceKind:     "torrent",
			Provider:       "hdsky",
			Title:          "Mushoku Tensei S03 2026 2160p WEB-DL H265 CHS-GroupA",
			DownloadURL:    "https://hdsky.me/download.php?id=s3-hdsky-1",
			Seeders:        &seed,
			DownloadFactor: &free,
		},
	}, false)
	if err != nil {
		t.Fatalf("Ingest site1: %v", err)
	}

	rep1, err := svc.SearchAndDispatchSubscription(context.Background(), subID, true)
	if err != nil {
		t.Fatalf("dispatch 1: %v", err)
	}
	if rep1.DispatchedUnits != 1 || len(dl.submitCalls) != 1 {
		t.Fatalf("expected 1 dispatched unit (S03E01) and 1 submit, got dispatched=%d submits=%d", rep1.DispatchedUnits, len(dl.submitCalls))
	}
	// Make sure fake task has Tags & TotalSize populated like qBittorrent.
	dl.tasks[meta1.InfoHash].Tags = []string{"hexgate", fmt.Sprintf("sub-%d", subID)}
	dl.tasks[meta1.InfoHash].TotalSize = meta1.TotalSize

	// Step 2: Re-dispatch for remaining S03E02 with same site1 torrent -> must NOT duplicate attempt or re-submit!
	rep2, err := svc.SearchAndDispatchSubscription(context.Background(), subID, true)
	if err != nil {
		t.Fatalf("dispatch 2: %v", err)
	}
	if rep2.DispatchedUnits != 0 || len(dl.submitCalls) != 1 {
		t.Fatalf("expected same-hash non-matching torrent to be skipped without duplicate submit, got dispatched=%d submits=%d", rep2.DispatchedUnits, len(dl.submitCalls))
	}

	// Step 3: Ingest cross-site site2 torrent sharing the SAME root folder "Mushoku.Tensei.S03.GroupA" -> must be blocked to prevent directory collision!
	_, err = svc.IngestSourceItems(context.Background(), "pt-audiences", []vfsplugin.SourceItem{
		{
			ExternalID:     "s3-aud-1",
			SourceKind:     "torrent",
			Provider:       "audiences",
			Title:          "Mushoku Tensei S03 2026 2160p WEB-DL H265 CHS-GroupA",
			DownloadURL:    "https://audiences.me/download.php?id=s3-aud-1",
			Seeders:        &seed,
			DownloadFactor: &free,
		},
	}, false)
	if err != nil {
		t.Fatalf("Ingest site2: %v", err)
	}

	rep3, err := svc.SearchAndDispatchSubscription(context.Background(), subID, true)
	if err != nil {
		t.Fatalf("dispatch 3: %v", err)
	}
	if rep3.DispatchedUnits != 0 || len(dl.submitCalls) != 1 {
		t.Fatalf("expected cross-site same-root-dir torrent to be blocked, got dispatched=%d submits=%d", rep3.DispatchedUnits, len(dl.submitCalls))
	}

	var attempts []database.SubscriptionAttempt
	_ = store.DB.Where("subscription_id = ?", subID).Find(&attempts).Error
	if len(attempts) != 1 {
		t.Fatalf("expected exactly 1 attempt total (no duplicates), got %d", len(attempts))
	}
}

func TestPTCompletedUploadUsesUpdatedSubscriptionTargetStorage(t *testing.T) {
	svc, store, dl, subID := newMushokuSeason3TestEnv(t, 94667)

	// Prepare local completed download file & same-temp staging dir.
	saveDir := t.TempDir()
	stagingDir := t.TempDir()
	fileDir := filepath.Join(saveDir, "Mushoku.Tensei.S03.GroupA")
	if err := os.MkdirAll(fileDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	mediaFile := filepath.Join(fileDir, "Mushoku.Tensei.S03E01.2160p.mkv")
	if err := os.WriteFile(mediaFile, []byte("fake video data"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	dlID := dl.downloaders[0].ID
	cfg := svc.currentConfig()
	cfg.Subscription.StagingDir = stagingDir
	cfg.Subscription.CleanupStagingAfterUpload = true
	delivery := &fakeDeliveryBackend{provider: "115"}
	svc.SetDeliveryBackend(delivery)

	// Load wanted S03E01 item.
	var wanted []database.SubscriptionWantedItem
	if err := store.DB.Where("subscription_id = ? AND in_scope = ?", subID, true).Order("episode_number ASC").Find(&wanted).Error; err != nil || len(wanted) == 0 {
		t.Fatalf("load wanted: err=%v len=%d", err, len(wanted))
	}
	ep1 := wanted[0]

	// Seed an active PT attempt pointing to old storage "openlist-main".
	infoHash := "aaaa1111bbbb2222cccc3333dddd4444eeee5555"
	att := &database.SubscriptionAttempt{
		SubscriptionID:  subID,
		DeliveryMethod:  "pt_upload",
		OwnedByHexgate:  true,
		TargetStorageID: "openlist-main",
		DownloaderID:    dlID,
		InfoHash:        infoHash,
		SavePath:        saveDir,
		UnitsJSON:       fmt.Sprintf("[%d]", ep1.ID),
		Status:          database.AttemptStatusActive,
	}
	if err := store.Subscriptions.CreateAttempt(store.DB, att); err != nil {
		t.Fatalf("create attempt: %v", err)
	}

	// 1. UpdateSubscription changes target storage to "115-main" -> active attempt must immediately sync.
	nextStorage := "115-main"
	if _, err := svc.UpdateSubscription(subID, UpdateSubscriptionRequest{
		TargetStorageID: &nextStorage,
	}); err != nil {
		t.Fatalf("UpdateSubscription: %v", err)
	}
	var refreshed database.SubscriptionAttempt
	if err := store.DB.First(&refreshed, att.ID).Error; err != nil {
		t.Fatalf("reload attempt: %v", err)
	}
	if refreshed.TargetStorageID != "115-main" {
		t.Fatalf("expected active attempt target_storage_id synced to 115-main, got %q", refreshed.TargetStorageID)
	}

	// 2. Also simulate a pre-existing legacy DB row whose target_storage_id was still stale ("openlist-legacy")
	// when PollPTAttempts runs on completion -> upload must STILL use subscription's latest "115-main"!
	if err := store.DB.Model(&database.SubscriptionAttempt{}).Where("id = ?", att.ID).Update("target_storage_id", "openlist-legacy").Error; err != nil {
		t.Fatalf("set stale target_storage_id: %v", err)
	}
	dl.tasks[infoHash] = &vfsplugin.DownloaderTask{
		InfoHash: infoHash,
		Name:     "Mushoku.Tensei.S03.GroupA",
		RootName: "Mushoku.Tensei.S03.GroupA",
		Category: "hexgate",
		State:    "seeding",
		Progress: 1.0,
		SavePath: saveDir,
		Files: []vfsplugin.DownloaderFile{
			{Index: 0, Name: "Mushoku.Tensei.S03.GroupA/Mushoku.Tensei.S03E01.2160p.mkv", Size: 15, Progress: 1.0, Priority: 1, Selected: true},
		},
	}

	rep, err := svc.PollPTAttempts(context.Background())
	if err != nil {
		t.Fatalf("PollPTAttempts: %v", err)
	}
	if rep.StagedUploaded != 1 {
		t.Fatalf("expected StagedUploaded=1, got %d (warnings=%v)", rep.StagedUploaded, rep.Warnings)
	}
	if len(delivery.stageReqs) != 1 {
		t.Fatalf("expected 1 UploadStagedDir call, got %d", len(delivery.stageReqs))
	}
	if delivery.stageReqs[0].StorageID != "115-main" {
		t.Fatalf("expected upload to use latest subscription storage 115-main, got %q", delivery.stageReqs[0].StorageID)
	}
	if err := store.DB.First(&refreshed, att.ID).Error; err != nil {
		t.Fatalf("reload attempt after upload: %v", err)
	}
	if refreshed.TargetStorageID != "115-main" {
		t.Fatalf("expected attempt target_storage_id updated to 115-main after upload, got %q", refreshed.TargetStorageID)
	}
}

func TestZeroConfigSamePathAutoStagingAndInstanceLocalPathMapping(t *testing.T) {
	svc, store, dl, subID := newMushokuSeason3TestEnv(t, 94668)
	dlID := dl.downloaders[0].ID

	// Case 1: Zero-config same-path setup (NO downloader_path_mappings, NO staging_dir).
	localDir := t.TempDir()
	showDir := filepath.Join(localDir, "Show.S03")
	if err := os.MkdirAll(showDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	srcFile := filepath.Join(showDir, "Show.S03E01.mkv")
	if err := os.WriteFile(srcFile, []byte("same-disk-video"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	cfg := svc.currentConfig()
	cfg.Subscription.StagingDir = ""
	cfg.Subscription.DownloaderPathMappings = nil
	cfg.Subscription.CleanupStagingAfterUpload = false // auto-managed staging must still clean up!
	for i := range cfg.Plugins.Instances {
		if cfg.Plugins.Instances[i].ID == dlID {
			cfg.Plugins.Instances[i].Extra = map[string]any{
				"default_save_path": localDir,
			}
		}
	}

	checks := svc.CheckDownloaderLandingHealth()
	if len(checks) != 1 || !checks[0].Readable || !checks[0].SameDevice {
		t.Fatalf("expected zero-config same-path landing health OK & same-device, got %+v", checks)
	}
	wantAutoStage := filepath.Join(localDir, ".hexgate-staging")
	if checks[0].StagingDir != wantAutoStage {
		t.Fatalf("expected auto staging_dir=%q, got %q", wantAutoStage, checks[0].StagingDir)
	}

	// Verify upload stages via same-disk hardlink inside <localDir>/.hexgate-staging and auto-cleans afterward.
	var stagedDirSeen string
	var stagedInodeSame bool
	srcInfo, _ := os.Stat(srcFile)
	delivery := &fakeDeliveryBackend{
		provider: "115",
		onStageUpload: func(req StageUploadRequest) {
			stagedDirSeen = req.LocalStageDir
			if len(req.Files) == 1 {
				if dstInfo, err := os.Stat(req.Files[0]); err == nil && os.SameFile(srcInfo, dstInfo) {
					stagedInodeSame = true
				}
			}
		},
	}
	svc.SetDeliveryBackend(delivery)

	var wanted []database.SubscriptionWantedItem
	if err := store.DB.Where("subscription_id = ? AND in_scope = ?", subID, true).Order("episode_number ASC").Find(&wanted).Error; err != nil || len(wanted) == 0 {
		t.Fatalf("load wanted: err=%v len=%d", err, len(wanted))
	}
	infoHash := "bbbb1111cccc2222dddd3333eeee4444ffff5555"
	att := &database.SubscriptionAttempt{
		SubscriptionID:  subID,
		DeliveryMethod:  "pt_upload",
		OwnedByHexgate:  true,
		TargetStorageID: "openlist-main",
		DownloaderID:    dlID,
		InfoHash:        infoHash,
		SavePath:        localDir,
		UnitsJSON:       fmt.Sprintf("[%d]", wanted[0].ID),
		Status:          database.AttemptStatusActive,
	}
	if err := store.Subscriptions.CreateAttempt(store.DB, att); err != nil {
		t.Fatalf("create attempt: %v", err)
	}
	dl.tasks[infoHash] = &vfsplugin.DownloaderTask{
		InfoHash: infoHash,
		Name:     "Show.S03",
		RootName: "Show.S03",
		Category: "hexgate",
		State:    "seeding",
		Progress: 1.0,
		SavePath: localDir,
		Files: []vfsplugin.DownloaderFile{
			{Index: 0, Name: "Show.S03/Show.S03E01.mkv", Size: 15, Progress: 1.0, Priority: 1, Selected: true},
		},
	}

	rep, err := svc.PollPTAttempts(context.Background())
	if err != nil || rep.StagedUploaded != 1 {
		t.Fatalf("PollPTAttempts failed: err=%v rep=%+v", err, rep)
	}
	if !stagedInodeSame {
		t.Fatalf("expected zero-copy hardlink (os.SameFile=true), stagedDir=%q", stagedDirSeen)
	}
	if _, err := os.Stat(stagedDirSeen); !os.IsNotExist(err) {
		t.Fatalf("expected auto-managed staging dir %q to be cleaned up after upload", stagedDirSeen)
	}
	if _, err := os.Stat(srcFile); err != nil {
		t.Fatalf("expected original seeding file to remain intact: %v", err)
	}

	// Case 2: Cross-container path difference configured directly via downloader instance `local_save_path` (no config.yaml mapping).
	for i := range cfg.Plugins.Instances {
		if cfg.Plugins.Instances[i].ID == dlID {
			cfg.Plugins.Instances[i].Extra = map[string]any{
				"default_save_path": "/downloads/video",
				"local_save_path":   localDir,
			}
		}
	}
	mapped, ok := svc.MapRemoteToLocalPath(dlID, "/downloads/video/Show.S03/Show.S03E01.mkv")
	if !ok || mapped != srcFile {
		t.Fatalf("expected instance local_save_path mapping -> %q, got %q (ok=%v)", srcFile, mapped, ok)
	}
	checks2 := svc.CheckDownloaderLandingHealth()
	if len(checks2) != 1 || !checks2[0].Readable || !checks2[0].SameDevice || checks2[0].RemotePrefix != "/downloads/video" || checks2[0].LocalPrefix != localDir {
		t.Fatalf("expected instance local_save_path health check OK, got %+v", checks2)
	}
}

func TestPTDeliveryAcceptsFansubBracketedSeason3Episode14(t *testing.T) {
	tmdbID := 94669
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			tmdbID: {
				Kind:             "tv",
				TMDBID:           tmdbID,
				Title:            "无职转生～到了异世界就拿出真本事～",
				OriginalTitle:    "無職転生 ～異世界行ったら本気だす～",
				Year:             2021,
				OriginalLanguage: "ja",
				Status:           "Returning Series",
				Aliases: []string{
					"Mushoku Tensei",
					"Mushoku Tensei: Jobless Reincarnation",
					"Mushoku Tensei: Isekai Ittara Honki Dasu",
				},
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 2,
						Name:         "Season 2",
						AirDate:      "2023-07-03",
						EpisodeCount: 14,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 14, Name: "S2E14", AirDate: "2024-04-14"},
						},
					},
					{
						SeasonNumber: 3,
						Name:         "Season 3",
						AirDate:      "2026-07-04",
						EpisodeCount: 14,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 14, Name: "S3E14", AirDate: "2026-10-10"},
						},
					},
				},
			},
		},
	}
	svc, store := newTestService(t, meta)
	dlID := "qb-mushoku-tsdm"
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "openlist-main", Name: "OpenList", Type: "openlist", Enabled: true},
				{ID: dlID, Name: "qB", Type: "qbittorrent", Category: "downloader", Enabled: true},
			},
		},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:              true,
			DefaultStorageID:     "openlist-main",
			DefaultDownloaderID:  dlID,
			DefaultDeliveryOrder: []string{"pt_upload"},
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }
	dl := newFakeDownloaderCatalog()
	dl.downloaders = []DownloaderInstanceDescriptor{{ID: dlID, Name: "qB Mushoku", PluginType: "qbittorrent"}}
	svc.SetDownloaderCatalog(dl)
	svc.SetDeliveryBackend(&fakeDeliveryBackend{provider: "openlist"})

	// Subscribe to BOTH Season 2 and Season 3 so singleSeason==0 and seasonHint/explicit parsing are exercised.
	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:          "tv",
		TMDBID:        tmdbID,
		SelectionMode: "smart",
		Seasons:       []int{2, 3},
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	tsdmTitle := "【TSDM字幕组】[无职转生 第三季 ～到了异世界就拿出真本事～][14][MP4][WebRip][HEVC-10bit 1080p][AAC 128kbps][简日双语内嵌][无职転生Ⅲ ～异世界行ったら本気だす～][Mushoku Tensei III: Isekai Ittara Honki Dasu"
	rawTSDM := buildTestTorrentRaw(tsdmTitle, []struct {
		path   string
		length int64
	}{
		{path: "【TSDM字幕组】[无职转生 第三季 ～到了异世界就拿出真本事～][14][MP4][WebRip][HEVC-10bit 1080p][AAC 128kbps][简日双语内嵌].mp4", length: 500_000_000},
	}, "ptsite")
	tMeta, err := vfsplugin.ParseTorrentMeta(rawTSDM)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}
	svc.SetSourceCatalog(&fakeSourceCatalog{
		sources: []SourceInstanceDescriptor{{ID: "pt-tsdm", Name: "PTSite", PluginType: "pt"}},
		payload: func(_ context.Context, _ string, _ vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
			return &vfsplugin.SourcePayloadResponse{
				Kind:       "torrent",
				PayloadB64: base64.StdEncoding.EncodeToString(rawTSDM),
				InfoHash:   tMeta.InfoHash,
			}, nil
		},
	})

	seed := 30
	free := 0.0
	_, err = svc.IngestSourceItems(context.Background(), "pt-tsdm", []vfsplugin.SourceItem{
		{
			ExternalID:     "tsdm-s3e14",
			SourceKind:     "torrent",
			Provider:       "ptsite",
			Title:          tsdmTitle,
			DownloadURL:    "https://ptsite.example/download.php?id=tsdm-s3e14",
			Seeders:        &seed,
			DownloadFactor: &free,
		},
	}, false)
	if err != nil {
		t.Fatalf("IngestSourceItems: %v", err)
	}

	rep, err := svc.SearchAndDispatchSubscription(context.Background(), detail.ID, true)
	if err != nil {
		t.Fatalf("SearchAndDispatchSubscription: %v", err)
	}
	if rep.DispatchedUnits != 1 || len(dl.submitCalls) != 1 {
		t.Fatalf("expected S03E14 TSDM torrent to dispatch 1 unit & 1 submit, got dispatched=%d submits=%d", rep.DispatchedUnits, len(dl.submitCalls))
	}

	var wanted []database.SubscriptionWantedItem
	_ = store.DB.Where("subscription_id = ? AND in_scope = ?", detail.ID, true).Order("season_number ASC, episode_number ASC").Find(&wanted).Error
	if len(wanted) != 28 {
		t.Fatalf("expected 28 wanted items (S02E01-14 + S03E01-14), got %d", len(wanted))
	}
	var s2e14, s3e14 *database.SubscriptionWantedItem
	for i := range wanted {
		w := &wanted[i]
		if w.SeasonNumber == 2 && w.EpisodeNumber == 14 {
			s2e14 = w
		}
		if w.SeasonNumber == 3 && w.EpisodeNumber == 14 {
			s3e14 = w
			continue
		}
		if w.Status != database.WantedStatusWanted {
			t.Fatalf("expected non-target S%02dE%02d to remain wanted, got %s", w.SeasonNumber, w.EpisodeNumber, w.Status)
		}
	}
	if s2e14 == nil || s3e14 == nil {
		t.Fatalf("expected both S02E14 and S03E14 in wanted list")
	}
	if s3e14.Status != database.WantedStatusDownloading {
		t.Fatalf("expected S03E14 to transition to downloading, got %s", s3e14.Status)
	}

	// Verify seasonHint fallback when inner filename omits season while torrent title specifies Season 3.
	media := &database.MediaItem{Kind: "tv"}
	idxs, matched := matchDownloaderFilesToWantedWithHint(media, []vfsplugin.DownloaderFile{
		{Index: 0, Name: "[TSDM][Mushoku Tensei][14][MP4][WebRip][1080p].mp4", Size: 500_000_000},
	}, []database.SubscriptionWantedItem{*s2e14, *s3e14}, 3)
	if len(idxs) != 1 || len(matched) != 1 || matched[0].SeasonNumber != 3 || matched[0].EpisodeNumber != 14 {
		t.Fatalf("expected seasonHint=3 to match S03E14, got idxs=%v matched=%+v", idxs, matched)
	}
}

func TestAnimeSubscriptionRejectsOlderLiveActionPackAndFarFutureEpisodes(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			297921: {
				Kind:             "tv",
				TMDBID:           297921,
				Title:            "雪中悍刀行",
				OriginalTitle:    "雪中悍刀行",
				Year:             2026,
				OriginalLanguage: "zh",
				OriginCountries:  []string{"CN"},
				GenreIDs:         []int{16, 10759, 18},
				Status:           "Returning Series",
				Aliases:          []string{"雪中悍刀行", "雪中悍刀行动画", "Warriors Brisk in Snow"},
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 1,
						Name:         "第 1 季",
						AirDate:      "2026-12-17",
						EpisodeCount: 10,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, Name: "E1", AirDate: "2026-12-17"},
							{Number: 2, Name: "E2", AirDate: "2026-12-17"},
							{Number: 3, Name: "E3", AirDate: "2026-12-17"},
							{Number: 4, Name: "E4", AirDate: "2026-12-17"},
							{Number: 5, Name: "E5", AirDate: "2026-12-23"},
							{Number: 6, Name: "E6", AirDate: "2026-12-30"},
							{Number: 7, Name: "E7", AirDate: "2027-01-06"},
							{Number: 8, Name: "E8", AirDate: "2027-01-13"},
							{Number: 9, Name: "E9", AirDate: "2027-01-20"},
							{Number: 10, Name: "E10", AirDate: "2027-01-27"},
						},
					},
				},
			},
		},
	}

	svc, store := newTestService(t, meta)
	now := time.Date(2026, 12, 23, 14, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	// E01-E04 are already in Emby.
	for ep := 1; ep <= 4; ep++ {
		_ = store.DB.Create(&database.EmbyShadowEpisode{
			ItemID:        fmt.Sprintf("emby-xz-%d", ep),
			SeriesID:      "emby-xz",
			TMDBID:        297921,
			SeasonNumber:  1,
			EpisodeNumber: ep,
			Path:          fmt.Sprintf("/strm/雪中悍刀行 (2026)/Season 1/S01E%02d.strm", ep),
		}).Error
	}

	dlID := "qb-xz"
	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "openlist-main", Name: "OpenList", Type: "openlist", Enabled: true},
				{ID: dlID, Name: "qB", Type: "qbittorrent", Category: "downloader", Enabled: true},
			},
		},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:              true,
			DefaultStorageID:     "openlist-main",
			DefaultDownloaderID:  dlID,
			DefaultDeliveryOrder: []string{"pt_upload"},
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }
	dl := newFakeDownloaderCatalog()
	dl.downloaders = []DownloaderInstanceDescriptor{{ID: dlID, Name: "qB XZ", PluginType: "qbittorrent"}}
	svc.SetDownloaderCatalog(dl)
	svc.SetDeliveryBackend(&fakeDeliveryBackend{provider: "openlist"})

	rawLiveAction := buildTestTorrentRaw("Sword.Snow.Stride.2021.S01.Complete", []struct {
		path   string
		length int64
	}{
		{path: "Sword.Snow.Stride.2021.S01E05.2160p.WEB-DL.mkv", length: 4_000_000_000},
		{path: "Sword.Snow.Stride.2021.S01E06.2160p.WEB-DL.mkv", length: 4_000_000_000},
		{path: "Sword.Snow.Stride.2021.S01E07.2160p.WEB-DL.mkv", length: 4_000_000_000},
	}, "audiences")
	liveMeta, err := vfsplugin.ParseTorrentMeta(rawLiveAction)
	if err != nil {
		t.Fatalf("ParseTorrentMeta live: %v", err)
	}

	rawAnimeE05 := buildTestTorrentRaw("Warriors.Brisk.in.Snow.S01E05.2026.2160p.WEB-DL", []struct {
		path   string
		length int64
	}{
		{path: "Warriors.Brisk.in.Snow.S01E05.2026.2160p.TX.WEB-DL.H265-ADWeb.mkv", length: 1_500_000_000},
	}, "audiences")
	animeMeta, err := vfsplugin.ParseTorrentMeta(rawAnimeE05)
	if err != nil {
		t.Fatalf("ParseTorrentMeta anime: %v", err)
	}

	svc.SetSourceCatalog(&fakeSourceCatalog{
		sources: []SourceInstanceDescriptor{{ID: "pt-audiences", Name: "Audiences", PluginType: "pt"}},
		payload: func(_ context.Context, _ string, req vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
			if req.ExternalID == "6638" {
				return &vfsplugin.SourcePayloadResponse{
					Kind:       "torrent",
					PayloadB64: base64.StdEncoding.EncodeToString(rawLiveAction),
					InfoHash:   liveMeta.InfoHash,
				}, nil
			}
			return &vfsplugin.SourcePayloadResponse{
				Kind:       "torrent",
				PayloadB64: base64.StdEncoding.EncodeToString(rawAnimeE05),
				InfoHash:   animeMeta.InfoHash,
			}, nil
		},
	})

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:          "tv",
		TMDBID:        297921,
		SelectionMode: "smart",
		Seasons:       []int{1},
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	seed := 50
	free := 0.0
	_, err = svc.IngestSourceItems(context.Background(), "pt-audiences", []vfsplugin.SourceItem{
		{
			ExternalID:     "6638",
			SourceKind:     "torrent",
			Provider:       "audiences",
			Title:          "Sword Snow Stride 2021 S01 Complete 2160p WEB-DL H265 10bit DV DDP-LeagueWEB",
			Subtitle:       "国语 中字 完结 Dolby Vision 雪中悍刀行/雪中行 全38集 | 类型:剧情/武侠/古装 主演:张若昀/李庚希/胡军",
			DownloadURL:    "https://audiences.me/download.php?id=6638",
			IMDbID:         "tt12740306",
			DoubanID:       "27034752",
			Seeders:        &seed,
			DownloadFactor: &free,
		},
		{
			ExternalID:     "24532",
			SourceKind:     "torrent",
			Provider:       "audiences",
			Title:          "Warriors Brisk in Snow S01E05 2026 2160p TX WEB-DL H265 DDP2.0-ADWeb",
			Subtitle:       "官方 国语 中字 动画 [国创连载] 雪中悍刀行 第05集 | 类型：剧情 动作 动画 武侠 古装 | 主演：余昌宇 贺文潇",
			DownloadURL:    "https://audiences.me/download.php?id=24532",
			DoubanID:       "35170007",
			Seeders:        &seed,
			DownloadFactor: &free,
		},
	}, false)
	if err != nil {
		t.Fatalf("IngestSourceItems: %v", err)
	}

	rep, err := svc.SearchAndDispatchSubscription(context.Background(), detail.ID, true)
	if err != nil {
		t.Fatalf("SearchAndDispatchSubscription: %v", err)
	}
	if rep.DispatchedUnits != 1 || len(dl.submitCalls) != 1 {
		t.Fatalf("expected only anime E05 dispatched (1 unit, 1 submit), got dispatched=%d submits=%d", rep.DispatchedUnits, len(dl.submitCalls))
	}
	if dl.submitCalls[0].InfoHash != animeMeta.InfoHash {
		t.Fatalf("expected 2026 anime info_hash %s, got %s (live-action leaked!)", animeMeta.InfoHash, dl.submitCalls[0].InfoHash)
	}

	// Verify episode_evidence_json was NOT polluted by the 38-episode 2021 live-action drama.
	subAfter, err := store.Subscriptions.GetSubscriptionByID(store.DB, detail.ID)
	if err != nil {
		t.Fatalf("GetSubscriptionByID: %v", err)
	}
	if ev := unmarshalEpisodeEvidence(subAfter.EpisodeEvidenceJSON); ev[1].SiteEpisode >= 38 {
		t.Fatalf("episode_evidence_json polluted by 2021 live-action drama: %+v", ev)
	}

	// Verify matchCandidateToPendingUnitsAt directly:
	// (a) explicit S01 2021 pack rejected against 2026 Season 1;
	// (b) implicit 2026 S01 pack does not claim far-future episodes beyond the 7-day lookahead window.
	seasons := []database.MediaSeason{{SeasonNumber: 1, AirDate: "2026-12-17", EpisodeCount: 10}}
	pending := []database.SubscriptionWantedItem{
		{ID: 1, Kind: "tv", SeasonNumber: 1, EpisodeNumber: 5, AirDate: "2026-12-23"},
		{ID: 2, Kind: "tv", SeasonNumber: 1, EpisodeNumber: 6, AirDate: "2026-12-30"},
		{ID: 3, Kind: "tv", SeasonNumber: 1, EpisodeNumber: 7, AirDate: "2027-01-06"},
		{ID: 4, Kind: "tv", SeasonNumber: 1, EpisodeNumber: 10, AirDate: "2027-01-27"},
	}
	oldPackCand := database.ResourceCandidate{SourceKind: "torrent", Title: "Sword Snow Stride 2021 S01 Complete 2160p WEB-DL"}
	oldPackParsed := matcher.ParseCandidate(matcher.CandidateInput{SourceKind: "torrent", Title: oldPackCand.Title})
	if got := matchCandidateToPendingUnitsAt(now, "tv", 2026, oldPackCand, oldPackParsed, matcher.IdentityMatch{Matched: true}, seasons, pending); len(got) != 0 {
		t.Fatalf("explicit S01 2021 pack must NOT match 2026 Season 1, got %+v", got)
	}

	pack2026Cand := database.ResourceCandidate{SourceKind: "torrent", Title: "Warriors Brisk in Snow 2026 S01 Complete 2160p WEB-DL"}
	pack2026Parsed := matcher.ParseCandidate(matcher.CandidateInput{SourceKind: "torrent", Title: pack2026Cand.Title})
	gotPack := matchCandidateToPendingUnitsAt(now, "tv", 2026, pack2026Cand, pack2026Parsed, matcher.IdentityMatch{Matched: true}, seasons, pending)
	if len(gotPack) != 2 || gotPack[0].EpisodeNumber != 5 || gotPack[1].EpisodeNumber != 6 {
		t.Fatalf("implicit 2026 season pack should only cover episodes within 7-day window (E05-E06), got %+v", gotPack)
	}

	// Verify inner torrent file year guard rejects 2021 files for a 2026 media item.
	media2026 := &database.MediaItem{Kind: "tv", Year: 2026}
	idxs, fileUnits := matchDownloaderFilesToWantedWithHint(media2026, []vfsplugin.DownloaderFile{
		{Index: 0, Name: "Sword.Snow.Stride.2021.S01E05.2160p.WEB-DL.mkv", Size: 4_000_000_000},
	}, pending, 1)
	if len(idxs) != 0 || len(fileUnits) != 0 {
		t.Fatalf("2021 inner torrent file must NOT match 2026 TV wanted item, got idxs=%v units=%+v", idxs, fileUnits)
	}
}
