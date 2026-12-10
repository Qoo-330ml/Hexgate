package subscription

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type directRenameDeliveryBackend struct {
	*fakeDeliveryBackend
	planFn     func(ctx context.Context, req StageUploadRequest) (*StageRenamePlan, error)
	uploadFn   func(ctx context.Context, req StageUploadRequest) (*StageUploadOutcome, error)
	lastReq    StageUploadRequest
	uploadSeen bool
}

func (d *directRenameDeliveryBackend) PlanStagedRename(ctx context.Context, req StageUploadRequest) (*StageRenamePlan, error) {
	if d.planFn != nil {
		return d.planFn(ctx, req)
	}
	return &StageRenamePlan{DirectUpload: false}, nil
}

func (d *directRenameDeliveryBackend) UploadStagedDir(ctx context.Context, req StageUploadRequest) (*StageUploadOutcome, error) {
	d.lastReq = req
	d.uploadSeen = true
	if d.uploadFn != nil {
		return d.uploadFn(ctx, req)
	}
	return &StageUploadOutcome{UploadedFiles: len(req.Files), RemotePath: req.RemoteDir}, nil
}

func TestHandleCompletedPTAttempt_SchemeBRenamesHardlinkForDirectUploadAndCleansUp(t *testing.T) {
	dlDir := t.TempDir()
	showDir := filepath.Join(dlDir, "Mushoku.Tensei.S03.1080p-FROGWeb")
	if err := os.MkdirAll(showDir, 0o755); err != nil {
		t.Fatalf("mkdir show dir: %v", err)
	}
	epSrc := filepath.Join(showDir, "Mushoku.Tensei.Jobless.Reincarnation.S03E08.2026.1080p.CR.WEB-DL.H.264.AAC-FROGWeb.mkv")
	ncopSrc := filepath.Join(showDir, "Mushoku.Tensei.NCOP.1080p.mkv")
	if err := os.WriteFile(epSrc, []byte("episode-08-media-content"), 0o644); err != nil {
		t.Fatalf("write ep: %v", err)
	}
	if err := os.WriteFile(ncopSrc, []byte("ncop-extra"), 0o644); err != nil {
		t.Fatalf("write ncop: %v", err)
	}

	svc, store, dl, subID := newMushokuSeason3TestEnv(t, 94664)
	dlID := dl.ListActiveDownloaders()[0].ID
	cfg := svc.currentConfig()
	cfg.Subscription.StagingDir = ""
	cfg.Subscription.DownloaderPathMappings = nil

	const infoHash = "abcdef0123456789abcdef0123456789abcdef01"
	task := &vfsplugin.DownloaderTask{
		InfoHash: infoHash,
		Name:     "Mushoku.Tensei.S03.1080p-FROGWeb",
		State:    "completed",
		Progress: 1.0,
		SavePath: dlDir,
		Files: []vfsplugin.DownloaderFile{
			{Index: 0, Name: "Mushoku.Tensei.S03.1080p-FROGWeb/Mushoku.Tensei.Jobless.Reincarnation.S03E08.2026.1080p.CR.WEB-DL.H.264.AAC-FROGWeb.mkv", Size: 24, Selected: true},
			{Index: 1, Name: "Mushoku.Tensei.S03.1080p-FROGWeb/Mushoku.Tensei.NCOP.1080p.mkv", Size: 10, Selected: true},
		},
	}
	dl.tasks[infoHash] = task

	var observedStagedSameFile bool
	var observedStagedBase string
	var observedStageDir string
	wantRel := "日韩动漫/无职转生～到了异世界就拿出真本事～ (2021)/Season 3/无职转生～到了异世界就拿出真本事～ - S03E08 - 1080p - WEB-DL - H264 - AAC - FROGWeb.mkv"
	wantRemoteDir := "video/每日更新/tv/日韩动漫/无职转生～到了异世界就拿出真本事～ (2021)/Season 3"
	wantRemoteFile := filepath.Base(wantRel)

	backend := &directRenameDeliveryBackend{
		fakeDeliveryBackend: &fakeDeliveryBackend{},
		planFn: func(_ context.Context, req StageUploadRequest) (*StageRenamePlan, error) {
			files := make([]StagedFilePlan, 0, len(req.Files))
			for _, src := range req.Files {
				if strings.Contains(filepath.Base(src), "NCOP") {
					files = append(files, StagedFilePlan{SourcePath: src, Skip: true, SkipReason: "非正片附加内容"})
					continue
				}
				files = append(files, StagedFilePlan{
					SourcePath:       src,
					StageRelPath:     wantRel,
					RemoteDir:        wantRemoteDir,
					RemoteFileName:   wantRemoteFile,
					RemoteTargetPath: wantRemoteDir + "/" + wantRemoteFile,
					MediaType:        "tv",
					TMDBID:           94664,
					TMDBTitle:        "无职转生～到了异世界就拿出真本事～",
					TMDBYear:         2021,
					Season:           3,
					Episode:          8,
				})
			}
			return &StageRenamePlan{
				DirectUpload: true,
				TaskIndex:    0,
				RemoteRoot:   "video/每日更新/tv",
				Files:        files,
			}, nil
		},
		uploadFn: func(_ context.Context, req StageUploadRequest) (*StageUploadOutcome, error) {
			observedStageDir = req.LocalStageDir
			if !req.DirectUpload {
				t.Fatalf("expected DirectUpload=true")
			}
			if len(req.PlannedFiles) != 1 {
				t.Fatalf("expected 1 non-skipped planned file, got %d", len(req.PlannedFiles))
			}
			pf := req.PlannedFiles[0]
			observedStagedBase = filepath.Base(pf.StagedLocalPath)
			srcInfo, err := os.Stat(epSrc)
			if err != nil {
				t.Fatalf("stat original source: %v", err)
			}
			stagedInfo, err := os.Stat(pf.StagedLocalPath)
			if err != nil {
				t.Fatalf("stat renamed staged hardlink %s: %v", pf.StagedLocalPath, err)
			}
			observedStagedSameFile = os.SameFile(srcInfo, stagedInfo)
			return &StageUploadOutcome{
				UploadedFiles: 1,
				RemotePath:    wantRemoteDir,
			}, nil
		},
	}
	svc.delivery = backend

	att := &database.SubscriptionAttempt{
		SubscriptionID:  subID,
		DeliveryMethod:  "pt_upload",
		OwnedByHexgate:  true,
		TargetStorageID: "Qoo 微信小程序",
		DownloaderID:    dlID,
		InfoHash:        infoHash,
		SavePath:        dlDir,
		UnitsJSON:       "[1]",
		Status:          database.AttemptStatusActive,
		FailureReason:   "old transient upload error",
	}
	if err := store.Subscriptions.CreateAttempt(store.DB, att); err != nil {
		t.Fatalf("create attempt: %v", err)
	}

	handled, err := svc.handleCompletedPTAttempt(context.Background(), att, task)
	if err != nil {
		t.Fatalf("handleCompletedPTAttempt failed: %v", err)
	}
	if !handled {
		t.Fatalf("expected handled=true")
	}
	if !backend.uploadSeen {
		t.Fatalf("expected UploadStagedDir to be called")
	}
	if !observedStagedSameFile {
		t.Fatalf("expected staged renamed file to be a true hardlink (same inode) of original seeding file")
	}
	if observedStagedBase != wantRemoteFile {
		t.Fatalf("staged filename = %q, want %q", observedStagedBase, wantRemoteFile)
	}
	if att.FailureReason != "" {
		t.Fatalf("expected FailureReason cleared on success, got %q", att.FailureReason)
	}
	// Original seeding file must remain completely intact.
	if _, err := os.Stat(epSrc); err != nil {
		t.Fatalf("original seeding file should remain untouched: %v", err)
	}
	// Staging attempt dir and empty .hexgate-staging must be cleaned up automatically after upload.
	if _, err := os.Stat(observedStageDir); !os.IsNotExist(err) {
		t.Fatalf("expected staging dir %s to be deleted after upload, stat err=%v", observedStageDir, err)
	}
	if _, err := os.Stat(filepath.Join(dlDir, ".hexgate-staging")); !os.IsNotExist(err) {
		t.Fatalf("expected empty .hexgate-staging dir to be removed, stat err=%v", err)
	}
}
