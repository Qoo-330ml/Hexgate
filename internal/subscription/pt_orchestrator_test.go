package subscription

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type fakeDownloaderCatalog struct {
	downloaders   []DownloaderInstanceDescriptor
	tasks         map[string]*vfsplugin.DownloaderTask
	submitCalls   []vfsplugin.DownloaderSubmitRequest
	selectCalls   []vfsplugin.DownloaderSelectFilesRequest
	resumedHashes []string
	deletedHashes []string
}

func newFakeDownloaderCatalog() *fakeDownloaderCatalog {
	return &fakeDownloaderCatalog{
		downloaders: []DownloaderInstanceDescriptor{
			{ID: "qb-main", Name: "qB Main", PluginType: "qbittorrent"},
		},
		tasks: make(map[string]*vfsplugin.DownloaderTask),
	}
}

func (f *fakeDownloaderCatalog) ListActiveDownloaders() []DownloaderInstanceDescriptor {
	return f.downloaders
}
func (f *fakeDownloaderCatalog) GetStatus(context.Context, string) (*vfsplugin.DownloaderStatusResponse, error) {
	return &vfsplugin.DownloaderStatusResponse{OK: true, Version: "v5.0"}, nil
}
func (f *fakeDownloaderCatalog) Submit(_ context.Context, _ string, req vfsplugin.DownloaderSubmitRequest) (*vfsplugin.DownloaderSubmitResponse, error) {
	f.submitCalls = append(f.submitCalls, req)
	ih := strings.ToLower(strings.TrimSpace(req.InfoHash))
	var files []vfsplugin.DownloaderFile
	name := "torrent-" + ih
	if req.PayloadB64 != "" {
		raw, _ := base64.StdEncoding.DecodeString(req.PayloadB64)
		if meta, err := vfsplugin.ParseTorrentMeta(raw); err == nil {
			if ih == "" {
				ih = meta.InfoHash
			}
			name = meta.Name
			for _, tf := range meta.Files {
				files = append(files, vfsplugin.DownloaderFile{
					Index:    tf.Index,
					Name:     tf.Path,
					Size:     tf.Size,
					Selected: true,
				})
			}
		}
	}
	if _, exists := f.tasks[ih]; exists {
		return &vfsplugin.DownloaderSubmitResponse{InfoHash: ih, Name: name, AlreadyExists: true}, nil
	}
	st := "downloading"
	if req.Paused {
		st = "paused"
	}
	f.tasks[ih] = &vfsplugin.DownloaderTask{
		InfoHash: ih,
		Name:     name,
		RootName: name,
		State:    st,
		SavePath: "/downloads",
		Files:    files,
	}
	return &vfsplugin.DownloaderSubmitResponse{InfoHash: ih, Name: name, AlreadyExists: false}, nil
}
func (f *fakeDownloaderCatalog) GetTorrent(_ context.Context, _ string, req vfsplugin.DownloaderGetRequest) (*vfsplugin.DownloaderTask, error) {
	t, ok := f.tasks[strings.ToLower(strings.TrimSpace(req.InfoHash))]
	if !ok || t == nil {
		return nil, nil
	}
	cp := *t
	if !req.IncludeFiles {
		cp.Files = nil
	}
	return &cp, nil
}
func (f *fakeDownloaderCatalog) ListTasks(_ context.Context, _ string, _ vfsplugin.DownloaderListRequest) (*vfsplugin.DownloaderListResponse, error) {
	out := make([]vfsplugin.DownloaderTask, 0, len(f.tasks))
	for _, t := range f.tasks {
		out = append(out, *t)
	}
	return &vfsplugin.DownloaderListResponse{Tasks: out}, nil
}
func (f *fakeDownloaderCatalog) SetFileSelection(_ context.Context, _ string, req vfsplugin.DownloaderSelectFilesRequest) (*vfsplugin.DownloaderSelectFilesResponse, error) {
	f.selectCalls = append(f.selectCalls, req)
	if t := f.tasks[strings.ToLower(req.InfoHash)]; t != nil {
		want := map[int]bool{}
		for _, idx := range req.SelectedIndices {
			want[idx] = true
		}
		for i := range t.Files {
			t.Files[i].Selected = want[t.Files[i].Index]
		}
	}
	return &vfsplugin.DownloaderSelectFilesResponse{OK: true, Changed: true}, nil
}
func (f *fakeDownloaderCatalog) Resume(_ context.Context, _, infoHash string) error {
	f.resumedHashes = append(f.resumedHashes, infoHash)
	if t := f.tasks[strings.ToLower(infoHash)]; t != nil {
		t.State = "downloading"
	}
	return nil
}
func (f *fakeDownloaderCatalog) SetLocation(context.Context, string, string, string) error {
	return nil
}
func (f *fakeDownloaderCatalog) DeleteTasks(_ context.Context, _ string, req vfsplugin.DownloaderDeleteRequest) (*vfsplugin.DownloaderDeleteResponse, error) {
	for _, h := range req.Hashes {
		f.deletedHashes = append(f.deletedHashes, h)
		delete(f.tasks, strings.ToLower(h))
	}
	return &vfsplugin.DownloaderDeleteResponse{Deleted: len(req.Hashes)}, nil
}
func (f *fakeDownloaderCatalog) GetLimits(context.Context, string) (*vfsplugin.DownloaderLimits, error) {
	return &vfsplugin.DownloaderLimits{}, nil
}
func (f *fakeDownloaderCatalog) SetLimits(_ context.Context, _ string, req vfsplugin.DownloaderLimits) (*vfsplugin.DownloaderLimits, error) {
	return &req, nil
}

func TestPhase3PTPausedSelectiveAndOwnedPackExtension(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			70001: {
				Kind:             "tv",
				TMDBID:           70001,
				Title:            "黑镜",
				OriginalTitle:    "Black Mirror",
				Year:             2025,
				OriginalLanguage: "en",
				Status:           "Returning Series",
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: 1,
						Name:         "Season 1",
						EpisodeCount: 3,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, Name: "E1", AirDate: "2025-01-01"},
							{Number: 2, Name: "E2", AirDate: "2025-01-08"},
							{Number: 3, Name: "E3", AirDate: "2025-01-15"},
						},
					},
				},
			},
		},
	}
	svc, store := newTestService(t, meta)
	// Emby already owns S01E01.
	_ = store.DB.Create(&database.EmbyShadowEpisode{
		ItemID: "emby-bm-s01e01", SeriesID: "emby-bm", TMDBID: 70001, SeasonNumber: 1, EpisodeNumber: 1, Path: "/media/S01E01.strm",
	}).Error

	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "openlist-main", Name: "OpenList", Type: "openlist", Enabled: true},
				{ID: "qb-main", Name: "qB", Type: "qbittorrent", Category: "downloader", Enabled: true},
			},
		},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:              true,
			DefaultStorageID:     "openlist-main",
			DefaultDownloaderID:  "qb-main",
			DefaultDeliveryOrder: []string{"pt_upload"},
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	// Build a 3-episode season pack torrent.
	infoMulti := "d5:filesld6:lengthi500e4:pathl10:S01E01.mkveed6:lengthi600e4:pathl10:S01E02.mkveed6:lengthi700e4:pathl10:S01E03.mkveee4:name11:BlackMirror12:piece lengthi262144e6:pieces20:12345678901234567890e"
	rawTorrent := []byte("d4:info" + infoMulti + "e")
	tMeta, err := vfsplugin.ParseTorrentMeta(rawTorrent)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}

	dl := newFakeDownloaderCatalog()
	svc.SetDownloaderCatalog(dl)
	svc.SetDeliveryBackend(&fakeDeliveryBackend{provider: "openlist"})
	svc.SetSourceCatalog(&fakeSourceCatalog{
		sources: []SourceInstanceDescriptor{{ID: "pt-1", Name: "PT1", PluginType: "pt"}},
		payload: func(_ context.Context, _ string, _ vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
			return &vfsplugin.SourcePayloadResponse{
				Kind:       "torrent",
				PayloadB64: base64.StdEncoding.EncodeToString(rawTorrent),
				InfoHash:   tMeta.InfoHash,
			}, nil
		},
	})

	// Subscribe initially only up to E02 (cap end=2); E01 is in Emby so only E02 is missing!
	end2 := 2
	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:          "tv",
		TMDBID:        70001,
		SelectionMode: "smart",
		Seasons:       []int{1},
		EpisodeCaps:   map[int]EpisodeCap{1: {Start: 1, End: &end2}},
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	seed := 50
	free := 0.0
	sum, err := svc.IngestSourceItems(context.Background(), "pt-1", []vfsplugin.SourceItem{
		{
			ExternalID:     "pack-1",
			SourceKind:     "torrent",
			Provider:       "hdsky",
			Title:          "Black.Mirror.2025.S01.Complete.2160p.WEB-DL.H265.CHS-TEST",
			DownloadURL:    "https://pt.local/dl/pack-1.torrent",
			InfoHash:       tMeta.InfoHash,
			TMDBID:         70001,
			Seeders:        &seed,
			DownloadFactor: &free,
		},
	}, true)
	if err != nil || sum.Dispatched != 1 {
		t.Fatalf("expected 1 dispatched unit (E02), got sum=%+v err=%v", sum, err)
	}
	if len(dl.submitCalls) != 1 || !dl.submitCalls[0].Paused {
		t.Fatalf("expected paused submit for season pack selective download, got %+v", dl.submitCalls)
	}
	if len(dl.selectCalls) != 1 || !reflect.DeepEqual(dl.selectCalls[0].SelectedIndices, []int{1}) {
		t.Fatalf("expected only file index [1] (S01E02) selected, got %+v", dl.selectCalls)
	}
	if len(dl.resumedHashes) != 1 {
		t.Fatalf("expected Resume after SetFileSelection")
	}

	// Now expand subscription window to include E03 -> must extend the owned pack in-place without resubmitting!
	end3 := 3
	_, err = svc.UpdateSubscription(detail.ID, UpdateSubscriptionRequest{
		HasEpisodeCaps: true,
		EpisodeCaps:    map[int]EpisodeCap{1: {Start: 1, End: &end3}},
	})
	if err != nil {
		t.Fatalf("UpdateSubscription expand: %v", err)
	}
	rep, err := svc.SearchAndDispatchSubscription(context.Background(), detail.ID, true)
	if err != nil || rep.DispatchedUnits != 1 {
		t.Fatalf("expected 1 newly dispatched unit (E03) via pack extension, rep=%+v err=%v", rep, err)
	}
	if len(dl.submitCalls) != 1 {
		t.Fatalf("owned pack extension must NOT re-submit torrent, got %d submits", len(dl.submitCalls))
	}
	if len(dl.selectCalls) != 2 || !reflect.DeepEqual(dl.selectCalls[1].SelectedIndices, []int{1, 2}) {
		t.Fatalf("expected merged selection [1, 2], got %+v", dl.selectCalls)
	}
}

func TestPhase3PTTrialPromotionHRGuardHardlinkStageAndLandingBrake(t *testing.T) {
	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			70002: {
				Kind:             "movie",
				TMDBID:           70002,
				Title:            "星际穿越",
				OriginalTitle:    "Interstellar",
				Year:             2014,
				OriginalLanguage: "en",
				Status:           "Released",
				ReleaseDate:      "2014-11-07",
			},
		},
	}
	svc, store := newTestService(t, meta)
	baseNow := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	curNow := baseNow
	svc.SetNowFunc(func() time.Time { return curNow })

	rootTmp := t.TempDir()
	localDownloads := filepath.Join(rootTmp, "downloads")
	stagingDir := filepath.Join(rootTmp, "staging")
	if err := os.MkdirAll(localDownloads, 0o755); err != nil {
		t.Fatalf("mkdir downloads: %v", err)
	}
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		t.Fatalf("mkdir staging: %v", err)
	}

	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{ID: "webdav-1", Name: "WebDAV", Type: "webdav", Enabled: true},
				{ID: "qb-main", Name: "qB", Type: "qbittorrent", Category: "downloader", Enabled: true},
			},
		},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:                     true,
			DefaultStorageID:            "webdav-1",
			DefaultDownloaderID:         "qb-main",
			DefaultDeliveryOrder:        []string{"pt_upload"},
			StagingDir:                  stagingDir,
			CleanupStagingAfterUpload:   true,
			StalledMinutesBeforeReplace: 30,
			TrialMinBytesGrowth:         5 * 1024 * 1024,
			DownloaderPathMappings: []gcfg.DownloaderPathMapping{
				{DownloaderID: "qb-main", RemotePrefix: "/downloads", LocalPrefix: localDownloads},
			},
			SeedGuard: gcfg.SubscriptionSeedGuard{
				RespectHR:                true,
				MinSeedHours:             72,
				MinSeedRatio:             1.0,
				AutoDeleteAfterSatisfied: true,
			},
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	dl := newFakeDownloaderCatalog()
	svc.SetDownloaderCatalog(dl)

	// Verify same-device landing health check passes.
	landing := svc.CheckDownloaderLandingHealth()
	if len(landing) != 1 || !landing[0].Readable || !landing[0].SameDevice {
		t.Fatalf("expected readable same-device landing health, got %+v", landing)
	}

	var observedHardlinkSameIno bool
	delivery := &fakeDeliveryBackend{provider: "webdav"}
	svc.SetDeliveryBackend(delivery)

	hashA := strings.Repeat("a", 40)
	hashB := strings.Repeat("b", 40)
	hrTrue := true
	seed := 20
	free := 0.0

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:          "movie",
		TMDBID:        70002,
		SelectionMode: "smart",
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	// Ingest candidate A (with H&R) and candidate B (clean backup). A is higher score (2160p vs 1080p) so A is picked first.
	_, err = svc.IngestSourceItems(context.Background(), "pt-1", []vfsplugin.SourceItem{
		{
			ExternalID:     "a1",
			SourceKind:     "magnet",
			Provider:       "siteA",
			Title:          "Interstellar.2014.2160p.WEB-DL.H265.CHS-A",
			DownloadURL:    "magnet:?xt=urn:btih:" + hashA,
			InfoHash:       hashA,
			TMDBID:         70002,
			Seeders:        &seed,
			DownloadFactor: &free,
			HitAndRun:      &hrTrue,
		},
		{
			ExternalID:     "b1",
			SourceKind:     "magnet",
			Provider:       "siteB",
			Title:          "Interstellar.2014.1080p.WEB-DL.H265.CHS-B",
			DownloadURL:    "magnet:?xt=urn:btih:" + hashB,
			InfoHash:       hashB,
			TMDBID:         70002,
			Seeders:        &seed,
			DownloadFactor: &free,
		},
	}, true)
	if err != nil {
		t.Fatalf("IngestSourceItems: %v", err)
	}
	if len(dl.submitCalls) != 1 || dl.submitCalls[0].InfoHash != hashA {
		t.Fatalf("expected hashA submitted first, got %+v", dl.submitCalls)
	}

	// First poll starts stall timer for A (0 bytes downloaded).
	_, _ = svc.PollPTAttempts(context.Background())

	// Advance 35 minutes -> A is stalled -> launches parallel trial for B!
	curNow = baseNow.Add(35 * time.Minute)
	rep1, err := svc.PollPTAttempts(context.Background())
	if err != nil || rep1.TrialStarted != 1 {
		t.Fatalf("expected 1 parallel trial started, got rep=%+v err=%v", rep1, err)
	}

	// B only downloads 1 MiB (< 5 MiB) -> must NOT promote yet.
	dl.tasks[hashB].DownloadedBytes = 1 * 1024 * 1024
	rep2, _ := svc.PollPTAttempts(context.Background())
	if rep2.TrialPromoted != 0 {
		t.Fatalf("trial must not promote below 5 MiB, got %+v", rep2)
	}

	// B downloads 6 MiB (>= 5 MiB) -> promotes to active! Old A has H&R=true so MUST NOT be deleted (retained).
	dl.tasks[hashB].DownloadedBytes = 6 * 1024 * 1024
	rep3, _ := svc.PollPTAttempts(context.Background())
	if rep3.TrialPromoted != 1 {
		t.Fatalf("expected trial promotion at 6 MiB, got %+v", rep3)
	}
	if len(dl.deletedHashes) != 0 {
		t.Fatalf("H&R-protected old torrent A must NOT be deleted, deleted=%v", dl.deletedHashes)
	}

	// Prepare real seeding media file for B and mark B completed -> test hardlink staging + cloud upload + staging cleanup.
	seedFile := filepath.Join(localDownloads, "Interstellar.2014.1080p.mkv")
	if err := os.WriteFile(seedFile, []byte("mock-movie-bytes-123456"), 0o644); err != nil {
		t.Fatalf("write seedFile: %v", err)
	}
	seedStat, _ := os.Stat(seedFile)
	seedIno := seedStat.Sys().(*syscall.Stat_t).Ino

	dl.tasks[hashB].Progress = 1.0
	dl.tasks[hashB].State = "seeding"
	dl.tasks[hashB].SavePath = "/downloads"
	dl.tasks[hashB].Files = []vfsplugin.DownloaderFile{{Index: 0, Name: "Interstellar.2014.1080p.mkv", Size: 23, Progress: 1.0, Selected: true}}

	var stagedDirUsed string
	delivery.onStageUpload = func(req StageUploadRequest) {
		stagedDirUsed = req.LocalStageDir
		if len(req.Files) == 1 {
			if st, err := os.Stat(req.Files[0]); err == nil {
				if st.Sys().(*syscall.Stat_t).Ino == seedIno {
					observedHardlinkSameIno = true
				}
			}
		}
	}

	rep4, err := svc.PollPTAttempts(context.Background())
	if err != nil || rep4.StagedUploaded != 1 {
		t.Fatalf("expected 1 staged upload, rep=%+v err=%v", rep4, err)
	}
	if !observedHardlinkSameIno {
		t.Fatalf("expected staged file to share exact inode (zero-copy hardlink) with seeding file")
	}
	// Staging dir must be cleaned up after upload, while original seeding file remains untouched!
	if _, err := os.Stat(stagedDirUsed); !os.IsNotExist(err) {
		t.Fatalf("expected staging dir %s to be cleaned up after upload", stagedDirUsed)
	}
	if raw, err := os.ReadFile(seedFile); err != nil || string(raw) != "mock-movie-bytes-123456" {
		t.Fatalf("original seeding file must remain intact, err=%v", err)
	}

	// Seed guard check: before 72h, must NOT delete B; once 80h & ratio 1.5, auto-deletes B.
	dl.tasks[hashB].SeedingTimeSec = 10 * 3600
	dl.tasks[hashB].Ratio = 0.5
	rep5, _ := svc.PollPTAttempts(context.Background())
	if rep5.SeedCleaned != 0 {
		t.Fatalf("seed_guard must not delete before min_seed_hours/min_seed_ratio")
	}
	dl.tasks[hashB].SeedingTimeSec = 80 * 3600
	dl.tasks[hashB].Ratio = 1.5
	rep6, _ := svc.PollPTAttempts(context.Background())
	if rep6.SeedCleaned != 1 || len(dl.deletedHashes) != 1 || dl.deletedHashes[0] != hashB {
		t.Fatalf("expected seed_guard cleanup for hashB after satisfying ratio/time, rep=%+v deleted=%v", rep6, dl.deletedHashes)
	}

	// Verify landing_brake triggers when mapped download directory disappears.
	_ = os.RemoveAll(localDownloads)
	svc.recordLandingBrake("qb-main", localDownloads, "mount lost")
	if !svc.isLandingBrakeActive("qb-main") {
		t.Fatalf("expected landing brake active")
	}
	health := svc.PipelineHealth()
	if health.Status != "error" {
		t.Fatalf("expected PipelineHealth error when landing_brake active, got %+v", health)
	}
	_ = detail
	_ = store
}

func TestPollPTAttemptsUploadFailureBackoffAndExhaustion(t *testing.T) {
	localDownloads := t.TempDir()
	localStaging := filepath.Join(t.TempDir(), "staging")

	meta := &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			70099: {
				Kind:             "movie",
				TMDBID:           70099,
				Title:            "盗梦空间",
				OriginalTitle:    "Inception",
				Year:             2010,
				OriginalLanguage: "en",
				Status:           "Released",
				ReleaseDate:      "2010-07-16",
			},
		},
	}
	svc, store := newTestService(t, meta)

	cfg := &gcfg.Config{
		Organizer: gcfg.OrganizerConfig{TMDBAPIKey: "demo"},
		Subscription: gcfg.SubscriptionConfig{
			Enabled:                   true,
			DefaultStorageID:          "115-main",
			DefaultDownloaderID:       "qb-backoff",
			StagingDir:                localStaging,
			CleanupStagingAfterUpload: true,
			DownloaderPathMappings: []gcfg.DownloaderPathMapping{
				{DownloaderID: "qb-backoff", RemotePrefix: "/downloads", LocalPrefix: localDownloads},
			},
		},
	}
	svc.cfgGetter = func() *gcfg.Config { return cfg }

	dl := newFakeDownloaderCatalog()
	dl.downloaders = []DownloaderInstanceDescriptor{{ID: "qb-backoff", Name: "qB Backoff", PluginType: "qbittorrent"}}
	delivery := &fakeDeliveryBackend{provider: "115", stageErr: errors.New("temporary upload failure")}
	svc.SetDownloaderCatalog(dl)
	svc.SetDeliveryBackend(delivery)

	baseNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	curNow := baseNow
	svc.SetNowFunc(func() time.Time { return curNow })

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:          "movie",
		TMDBID:        70099,
		SelectionMode: "smart",
		DeliveryOrder: []string{"pt_upload"},
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	hash := "cccccccccccccccccccccccccccccccccccccccc"
	seed := 50
	free := 0.0
	if _, err := svc.IngestSourceItems(context.Background(), "pt-1", []vfsplugin.SourceItem{{
		ExternalID:     "inc-1",
		SourceKind:     "magnet",
		Provider:       "siteA",
		Title:          "Inception.2010.2160p.WEB-DL.H265.CHS-A",
		DownloadURL:    "magnet:?xt=urn:btih:" + hash,
		InfoHash:       hash,
		TMDBID:         70099,
		Seeders:        &seed,
		DownloadFactor: &free,
	}}, true); err != nil {
		t.Fatalf("IngestSourceItems: %v", err)
	}

	seedFile := filepath.Join(localDownloads, "Inception.2010.2160p.mkv")
	if err := os.WriteFile(seedFile, []byte("inception-bytes"), 0o644); err != nil {
		t.Fatalf("write seed file: %v", err)
	}
	dl.tasks[hash].Progress = 1.0
	dl.tasks[hash].State = "seeding"
	dl.tasks[hash].SavePath = "/downloads"
	dl.tasks[hash].Files = []vfsplugin.DownloaderFile{{Index: 0, Name: "Inception.2010.2160p.mkv", Size: 15, Progress: 1.0, Selected: true}}

	// Attempt 1 fails -> 5m backoff.
	rep1, err := svc.PollPTAttempts(context.Background())
	if err != nil || rep1.StagedUploaded != 0 || len(delivery.stageReqs) != 1 {
		t.Fatalf("expected 1 failed upload attempt, rep=%+v calls=%d err=%v", rep1, len(delivery.stageReqs), err)
	}

	// Polling 1m and 4m later must NOT call UploadStagedDir again!
	curNow = baseNow.Add(1 * time.Minute)
	_, _ = svc.PollPTAttempts(context.Background())
	curNow = baseNow.Add(4 * time.Minute)
	_, _ = svc.PollPTAttempts(context.Background())
	if len(delivery.stageReqs) != 1 {
		t.Fatalf("expected backoff to suppress 1m/4m retries, got %d upload calls", len(delivery.stageReqs))
	}

	// At +5m -> retry 2 runs and fails -> 10m backoff (next at +15m).
	curNow = baseNow.Add(5 * time.Minute)
	_, _ = svc.PollPTAttempts(context.Background())
	if len(delivery.stageReqs) != 2 {
		t.Fatalf("expected retry 2 at +5m, got %d calls", len(delivery.stageReqs))
	}
	curNow = baseNow.Add(14 * time.Minute)
	_, _ = svc.PollPTAttempts(context.Background())
	if len(delivery.stageReqs) != 2 {
		t.Fatalf("expected 10m backoff after retry 2, got %d calls", len(delivery.stageReqs))
	}

	// Retry 3 hits 115 rate limit -> backoff floored at >= 30m (next at +45m).
	delivery.stageErr = vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "115 rate limit exceeded")
	curNow = baseNow.Add(15 * time.Minute)
	_, _ = svc.PollPTAttempts(context.Background())
	if len(delivery.stageReqs) != 3 {
		t.Fatalf("expected retry 3 at +15m, got %d calls", len(delivery.stageReqs))
	}
	curNow = baseNow.Add(40 * time.Minute)
	_, _ = svc.PollPTAttempts(context.Background())
	if len(delivery.stageReqs) != 3 {
		t.Fatalf("expected >=30m backoff on rate-limit error, got %d calls at +25m", len(delivery.stageReqs))
	}

	// Exhaust remaining retries up to maxPTUploadRetries.
	for i := 4; i <= maxPTUploadRetries; i++ {
		curNow = curNow.Add(5 * time.Hour)
		_, _ = svc.PollPTAttempts(context.Background())
	}
	if len(delivery.stageReqs) != maxPTUploadRetries {
		t.Fatalf("expected exactly %d total upload attempts before exhaustion, got %d", maxPTUploadRetries, len(delivery.stageReqs))
	}

	// Further polls after exhaustion must never upload again.
	curNow = curNow.Add(24 * time.Hour)
	_, _ = svc.PollPTAttempts(context.Background())
	if len(delivery.stageReqs) != maxPTUploadRetries {
		t.Fatalf("expected no uploads after exhaustion, got %d", len(delivery.stageReqs))
	}

	attempts, err := store.Subscriptions.ListAttemptsBySubscription(store.DB, detail.ID, 10)
	if err != nil || len(attempts) == 0 {
		t.Fatalf("load attempts: %v", err)
	}
	if attempts[0].Status != database.AttemptStatusFailed || attempts[0].UploadRetryCount != maxPTUploadRetries {
		t.Fatalf("expected failed attempt with UploadRetryCount=%d, got status=%s count=%d", maxPTUploadRetries, attempts[0].Status, attempts[0].UploadRetryCount)
	}
	after, err := svc.GetSubscriptionDetail(detail.ID)
	if err != nil || len(after.WantedItems) != 1 || after.WantedItems[0].Status != database.WantedStatusWanted {
		t.Fatalf("expected wanted unit restored from uploading to wanted after exhaustion, got %+v err=%v", after.WantedItems, err)
	}
}

func TestCloudStorageThrottleErrorIgnoresPluginInstanceURLAndCancel(t *testing.T) {
	cancelErr := fmt.Errorf(`云盘本地上传失败(凡人修仙传 - S01E205.mp4): Post "http://unix/v1/instances/115-cookie-c6cde891dd5c/actions/upload_local": %w`, context.Canceled)
	if isCloudStorageThrottleError(cancelErr) {
		t.Fatalf("context.Canceled on 115-cookie-* instance URL must not be treated as throttle error")
	}
	if d := ptUploadRetryBackoff(1, cancelErr); d != ptUploadRetryBaseBackoff {
		t.Fatalf("expected %v backoff for context.Canceled, got %v", ptUploadRetryBaseBackoff, d)
	}

	eofErr := errors.New(`云盘本地上传失败(凡人修仙传 - S01E205.mp4): Post "http://unix/v1/instances/115-cookie-c6cde891dd5c/actions/upload_local": unexpected EOF`)
	if isCloudStorageThrottleError(eofErr) {
		t.Fatalf("EOF on 115-cookie-* instance URL must not falsely match keyword 'cookie'")
	}
	if d := ptUploadRetryBackoff(1, eofErr); d != ptUploadRetryBaseBackoff {
		t.Fatalf("expected %v backoff for EOF, got %v", ptUploadRetryBaseBackoff, d)
	}

	realCookieErr := errors.New(`云盘本地上传失败(凡人修仙传 - S01E205.mp4): Post "http://unix/v1/instances/115-cookie-c6cde891dd5c/actions/upload_local": 115 cookie 已失效`)
	if !isCloudStorageThrottleError(realCookieErr) {
		t.Fatalf("real cookie error must still be classified as throttle/auth error")
	}
	if d := ptUploadRetryBackoff(1, realCookieErr); d != ptUploadThrottleMinBackoff {
		t.Fatalf("expected %v backoff for real cookie error, got %v", ptUploadThrottleMinBackoff, d)
	}
}
