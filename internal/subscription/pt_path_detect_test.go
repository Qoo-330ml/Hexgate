package subscription

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestBuildProbeTorrent_ValidBencodeAndInfoHash(t *testing.T) {
	files := []probeTorrentFile{
		{Name: "p0.bin", Payload: buildProbeFilePayload("tok1", 0, probePieceLength)},
		{Name: "p1.bin", Payload: buildProbeFilePayload("tok1", 1, probePieceLength)},
	}
	raw, infoHash := buildProbeTorrent(".hexgate-probe-tok1", probePieceLength, files)
	meta, err := vfsplugin.ParseTorrentMeta(raw)
	if err != nil {
		t.Fatalf("ParseTorrentMeta failed: %v", err)
	}
	if meta.InfoHash != infoHash {
		t.Fatalf("info_hash mismatch: got %s, want %s", meta.InfoHash, infoHash)
	}
	if meta.Name != ".hexgate-probe-tok1" {
		t.Fatalf("unexpected torrent name: %q", meta.Name)
	}
	if len(meta.Files) != 3 {
		t.Fatalf("expected 3 files (2 probes + 1 sentinel), got %d", len(meta.Files))
	}
	if meta.TotalSize != int64(3*probePieceLength) {
		t.Fatalf("unexpected total size: %d", meta.TotalSize)
	}
	if !strings.HasSuffix(meta.Files[2].Path, "/sentinel.bin") {
		t.Fatalf("expected trailing sentinel.bin, got %q", meta.Files[2].Path)
	}
}

func TestParseMountInfo_FiltersVirtualAndInternalMounts(t *testing.T) {
	sample := strings.Join([]string{
		`123 100 0:42 / / overlay rw,relatime - overlay overlay rw`,
		`124 123 0:5 / /proc rw,nosuid - proc proc rw`,
		`125 123 0:20 / /sys ro - sysfs sysfs ro`,
		`126 123 0:6 / /dev rw - tmpfs tmpfs rw`,
		`127 123 8:1 /hexgate/data /data rw - ext4 /dev/sda1 rw`,
		`128 123 8:1 /hexgate/strm /strm rw - ext4 /dev/sda1 rw`,
		`129 123 8:1 /etc/hosts /etc/hosts rw - ext4 /dev/sda1 rw`,
		`130 123 8:17 /1000/media /media rw - btrfs /dev/sdb1 rw`,
		`131 123 0:55 /share/My\040Downloads /mnt/My\040Downloads rw - nfs4 192.168.10.2:/share rw`,
		`132 123 8:17 /1000/custom-strm /custom-strm rw - ext4 /dev/sdb1 rw`,
	}, "\n")

	got := parseMountInfo(sample, []string{"/custom-strm"})
	want := []string{"/media", "/mnt/My Downloads"}
	if len(got) != len(want) {
		t.Fatalf("expected mounts %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("mount[%d]: got %q, want %q", i, got[i], want[i])
		}
	}
}

// simulatedProbeDownloader mimics a real qBittorrent/Transmission container where remoteSavePath
// maps to actualHostDir on disk, performing real SHA-1 piece verification on Recheck.
type simulatedProbeDownloader struct {
	mu              sync.Mutex
	defaultSavePath string
	remoteToHost    map[string]string
	tasks           map[string]*vfsplugin.DownloaderTask
	rawTorrents     map[string][]byte
	deletedHashes   []string
	recheckedHashes []string
}

func (d *simulatedProbeDownloader) GetStatus(_ context.Context) (*vfsplugin.DownloaderStatusResponse, error) {
	return &vfsplugin.DownloaderStatusResponse{
		OK:              true,
		Version:         "v5.0.0-sim",
		DefaultSavePath: d.defaultSavePath,
	}, nil
}

func (d *simulatedProbeDownloader) ListTasks(_ context.Context, _ vfsplugin.DownloaderListRequest) (*vfsplugin.DownloaderListResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]vfsplugin.DownloaderTask, 0, len(d.tasks))
	for _, t := range d.tasks {
		cp := *t
		out = append(out, cp)
	}
	return &vfsplugin.DownloaderListResponse{Tasks: out}, nil
}

func (d *simulatedProbeDownloader) GetTorrent(_ context.Context, req vfsplugin.DownloaderGetRequest) (*vfsplugin.DownloaderTask, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t := d.tasks[strings.ToLower(strings.TrimSpace(req.InfoHash))]
	if t == nil {
		return nil, nil
	}
	cp := *t
	if req.IncludeFiles {
		cp.Files = append([]vfsplugin.DownloaderFile(nil), t.Files...)
	} else {
		cp.Files = nil
	}
	return &cp, nil
}

func (d *simulatedProbeDownloader) Submit(_ context.Context, req vfsplugin.DownloaderSubmitRequest) (*vfsplugin.DownloaderSubmitResponse, error) {
	raw, err := base64.StdEncoding.DecodeString(req.PayloadB64)
	if err != nil {
		return nil, err
	}
	meta, err := vfsplugin.ParseTorrentMeta(raw)
	if err != nil {
		return nil, err
	}
	savePath := cleanPosixDir(req.SavePath)
	if savePath == "" {
		savePath = cleanPosixDir(d.defaultSavePath)
	}
	files := make([]vfsplugin.DownloaderFile, 0, len(meta.Files))
	for _, f := range meta.Files {
		files = append(files, vfsplugin.DownloaderFile{
			Index:    f.Index,
			Name:     f.Path,
			Size:     f.Size,
			Progress: 0,
			Selected: true,
		})
	}
	d.mu.Lock()
	if d.tasks == nil {
		d.tasks = map[string]*vfsplugin.DownloaderTask{}
	}
	if d.rawTorrents == nil {
		d.rawTorrents = map[string][]byte{}
	}
	d.tasks[meta.InfoHash] = &vfsplugin.DownloaderTask{
		InfoHash:  meta.InfoHash,
		Name:      meta.Name,
		RootName:  meta.Name,
		State:     "paused",
		Progress:  0,
		TotalSize: meta.TotalSize,
		SavePath:  savePath,
		Files:     files,
	}
	d.rawTorrents[meta.InfoHash] = raw
	d.mu.Unlock()
	return &vfsplugin.DownloaderSubmitResponse{InfoHash: meta.InfoHash, Name: meta.Name}, nil
}

func (d *simulatedProbeDownloader) Recheck(_ context.Context, infoHash string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	h := strings.ToLower(strings.TrimSpace(infoHash))
	d.recheckedHashes = append(d.recheckedHashes, h)
	task := d.tasks[h]
	if task == nil {
		return nil
	}
	hostDir := d.resolveHostDir(task.SavePath)
	if hostDir == "" {
		task.State = "paused"
		return nil
	}
	raw := d.rawTorrents[h]
	piecesMarker := []byte("6:pieces")
	markerIdx := strings.Index(string(raw), string(piecesMarker))
	var expectedPieces []byte
	if markerIdx >= 0 {
		rest := raw[markerIdx+len(piecesMarker):]
		colon := strings.IndexByte(string(rest), ':')
		if colon > 0 {
			expectedPieces = rest[colon+1:]
		}
	}

	matched := 0
	for i := range task.Files {
		f := &task.Files[i]
		diskPath := filepath.Join(hostDir, filepath.FromSlash(f.Name))
		data, err := os.ReadFile(diskPath)
		if err != nil || int64(len(data)) != f.Size {
			f.Progress = 0
			continue
		}
		sum := sha1.Sum(data)
		pieceStart := i * sha1.Size
		if len(expectedPieces) >= pieceStart+sha1.Size && string(expectedPieces[pieceStart:pieceStart+sha1.Size]) == string(sum[:]) {
			f.Progress = 1.0
			matched++
		}
	}
	if len(task.Files) > 0 {
		task.Progress = float64(matched) / float64(len(task.Files))
	}
	task.State = "paused"
	return nil
}

func (d *simulatedProbeDownloader) resolveHostDir(remotePath string) string {
	rp := cleanPosixDir(remotePath)
	for rPref, lPref := range d.remoteToHost {
		rClean := cleanPosixDir(rPref)
		if rp == rClean {
			return lPref
		}
		if strings.HasPrefix(rp, rClean+"/") {
			rel := strings.TrimPrefix(rp, rClean+"/")
			return filepath.Join(lPref, filepath.FromSlash(rel))
		}
	}
	return ""
}

func (d *simulatedProbeDownloader) DeleteTasks(_ context.Context, req vfsplugin.DownloaderDeleteRequest) (*vfsplugin.DownloaderDeleteResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, h := range req.Hashes {
		hl := strings.ToLower(strings.TrimSpace(h))
		delete(d.tasks, hl)
		delete(d.rawTorrents, hl)
		d.deletedHashes = append(d.deletedHashes, hl)
	}
	return &vfsplugin.DownloaderDeleteResponse{Deleted: len(req.Hashes)}, nil
}

func TestDetectDownloaderPath_EmptyQBReverseHashProbe(t *testing.T) {
	mountRoot := t.TempDir()
	decoyDir := filepath.Join(mountRoot, "other")
	actualHostDownloads := filepath.Join(mountRoot, "media", "downloads")
	if err := os.MkdirAll(decoyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(actualHostDownloads, 0o755); err != nil {
		t.Fatal(err)
	}

	sim := &simulatedProbeDownloader{
		defaultSavePath: "/downloads",
		remoteToHost: map[string]string{
			"/downloads": actualHostDownloads,
		},
	}

	res, err := DetectDownloaderPath(context.Background(), sim, PathDetectOptions{
		MountRoots:        []string{mountRoot},
		ProbePollInterval: 10 * time.Millisecond,
		ProbeTimeout:      2 * time.Second,
	})
	if err != nil {
		t.Fatalf("DetectDownloaderPath error: %v", err)
	}
	if !res.Detected {
		t.Fatalf("expected detection success, got: %+v", res)
	}
	if res.Method != "hash_probe" {
		t.Fatalf("expected method hash_probe, got %q", res.Method)
	}
	if res.SamePath {
		t.Fatalf("expected SamePath=false for cross-container mapping")
	}
	if res.LocalSavePath != actualHostDownloads {
		t.Fatalf("expected LocalSavePath=%s, got %s", actualHostDownloads, res.LocalSavePath)
	}
	if res.SuggestedLocalField != actualHostDownloads {
		t.Fatalf("expected SuggestedLocalField=%s, got %s", actualHostDownloads, res.SuggestedLocalField)
	}
	if len(sim.deletedHashes) != 1 {
		t.Fatalf("expected probe torrent to be cleaned up from downloader, deleted=%v", sim.deletedHashes)
	}
	// Verify zero leftover .hexgate-probe-* directories anywhere under mountRoot.
	_ = filepath.WalkDir(mountRoot, func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), ".hexgate-probe-") {
			t.Fatalf("leftover probe artifact not cleaned up: %s", p)
		}
		return nil
	})
}

func TestDetectDownloaderPath_EmptyQBReverseHashProbeViaParent(t *testing.T) {
	mountRoot := t.TempDir()
	actualHostDownloads := filepath.Join(mountRoot, "downloads")
	if err := os.MkdirAll(actualHostDownloads, 0o755); err != nil {
		t.Fatal(err)
	}
	// Note: actualHostDownloads/hexgate does NOT exist yet!

	sim := &simulatedProbeDownloader{
		defaultSavePath: "/downloads/hexgate",
		remoteToHost: map[string]string{
			"/downloads": actualHostDownloads,
		},
	}

	res, err := DetectDownloaderPath(context.Background(), sim, PathDetectOptions{
		MountRoots:        []string{mountRoot},
		ProbePollInterval: 10 * time.Millisecond,
		ProbeTimeout:      2 * time.Second,
	})
	if err != nil {
		t.Fatalf("DetectDownloaderPath error: %v", err)
	}
	wantLocal := filepath.Join(actualHostDownloads, "hexgate")
	if !res.Detected || res.Method != "hash_probe" || res.LocalSavePath != wantLocal {
		t.Fatalf("expected parent-derived match %s, got: %+v", wantLocal, res)
	}
}

func TestDetectDownloaderPath_FingerprintCrossContainer(t *testing.T) {
	mountRoot := t.TempDir()
	actualHostVideo := filepath.Join(mountRoot, "media", "downloads", "video")
	showDir := filepath.Join(actualHostVideo, "MyShow.S01.2160p")
	if err := os.MkdirAll(showDir, 0o755); err != nil {
		t.Fatal(err)
	}
	epPayload := []byte("real-completed-episode-content-bytes-1234567890")
	if err := os.WriteFile(filepath.Join(showDir, "MyShow.S01E01.mkv"), epPayload, 0o644); err != nil {
		t.Fatal(err)
	}

	sim := &simulatedProbeDownloader{
		defaultSavePath: "/downloads",
		tasks: map[string]*vfsplugin.DownloaderTask{
			"abcd111122223333444455556666777788889999": {
				InfoHash: "abcd111122223333444455556666777788889999",
				Name:     "MyShow.S01.2160p",
				State:    "seeding",
				Progress: 1.0,
				SavePath: "/downloads/video",
				Files: []vfsplugin.DownloaderFile{
					{
						Index:    0,
						Name:     "MyShow.S01.2160p/MyShow.S01E01.mkv",
						Size:     int64(len(epPayload)),
						Progress: 1.0,
						Selected: true,
					},
				},
			},
		},
	}

	res, err := DetectDownloaderPath(context.Background(), sim, PathDetectOptions{
		MountRoots:         []string{mountRoot},
		DisableActiveProbe: true,
	})
	if err != nil {
		t.Fatalf("DetectDownloaderPath error: %v", err)
	}
	wantDownloads := filepath.Join(mountRoot, "media", "downloads")
	if !res.Detected || res.Method != "fingerprint" {
		t.Fatalf("expected fingerprint match, got: %+v", res)
	}
	if res.LocalSavePath != wantDownloads {
		t.Fatalf("expected LocalSavePath=%s, got %s", wantDownloads, res.LocalSavePath)
	}
	if len(sim.recheckedHashes) != 0 {
		t.Fatalf("fingerprint hit should not trigger active probe")
	}
}

func TestRuntimeFirstCompletionAutoLearning(t *testing.T) {
	mountRoot := t.TempDir()
	actualHostVideo := filepath.Join(mountRoot, "vol3", "media", "downloads", "video")
	releaseDir := filepath.Join(actualHostVideo, "CloudShow.S03E01.2160p")
	if err := os.MkdirAll(releaseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	videoBytes := []byte("completed-mkv-payload-for-runtime-auto-learning")
	if err := os.WriteFile(filepath.Join(releaseDir, "CloudShow.S03E01.mkv"), videoBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	svc, store, dl, subID := newMushokuSeason3TestEnv(t, 94670)
	dlID := dl.ListActiveDownloaders()[0].ID
	cfg := svc.currentConfig()
	cfg.Subscription.StagingDir = ""
	cfg.Subscription.DownloaderPathMappings = nil
	for i := range cfg.Plugins.Instances {
		if cfg.Plugins.Instances[i].ID == dlID {
			cfg.Plugins.Instances[i].Extra = map[string]any{
				"default_save_path": "/downloads",
				// local_save_path intentionally omitted!
			}
		}
	}

	svc.SetMountRootsProvider(func() []string { return []string{mountRoot} })
	var persistedDL, persistedRemote, persistedLocal string
	svc.SetPathMappingPersister(func(id, rPref, lPref string) error {
		persistedDL = id
		persistedRemote = rPref
		persistedLocal = lPref
		return nil
	})

	var uploadedFiles []string
	svc.SetDeliveryBackend(&fakeDeliveryBackend{
		provider: "115",
		onStageUpload: func(req StageUploadRequest) {
			uploadedFiles = append(uploadedFiles, req.Files...)
		},
	})

	var wanted []database.SubscriptionWantedItem
	if err := store.DB.Where("subscription_id = ? AND in_scope = ?", subID, true).Order("episode_number ASC").Find(&wanted).Error; err != nil || len(wanted) == 0 {
		t.Fatalf("load wanted: err=%v len=%d", err, len(wanted))
	}
	hash := "111122223333444455556666777788889999aaaa"
	att := &database.SubscriptionAttempt{
		SubscriptionID:  subID,
		DeliveryMethod:  "pt_upload",
		OwnedByHexgate:  true,
		DownloaderID:    dlID,
		TargetStorageID: "115-main",
		InfoHash:        hash,
		SavePath:        "/downloads/video",
		UnitsJSON:       fmt.Sprintf("[%d]", wanted[0].ID),
		Status:          database.AttemptStatusActive,
	}
	if err := store.Subscriptions.CreateAttempt(store.DB, att); err != nil {
		t.Fatal(err)
	}
	dl.tasks[hash] = &vfsplugin.DownloaderTask{
		InfoHash: hash,
		Name:     "CloudShow.S03E01.2160p",
		RootName: "CloudShow.S03E01.2160p",
		Category: "hexgate",
		State:    "seeding",
		Progress: 1.0,
		SavePath: "/downloads/video",
		Files: []vfsplugin.DownloaderFile{
			{
				Index:    0,
				Name:     "CloudShow.S03E01.2160p/CloudShow.S03E01.mkv",
				Size:     int64(len(videoBytes)),
				Progress: 1.0,
				Priority: 1,
				Selected: true,
			},
		},
	}

	rep, err := svc.PollPTAttempts(context.Background())
	if err != nil {
		t.Fatalf("PollPTAttempts failed: %v", err)
	}
	if rep.StagedUploaded != 1 || rep.LandingBraked != 0 {
		t.Fatalf("expected runtime auto-learning to upload cleanly without brake, got %+v", rep)
	}
	wantLocalPrefix := filepath.Join(mountRoot, "vol3", "media", "downloads")
	if persistedDL != dlID || persistedRemote != "/downloads" || persistedLocal != wantLocalPrefix {
		t.Fatalf("unexpected persisted mapping: dl=%q remote=%q local=%q (want %q)", persistedDL, persistedRemote, persistedLocal, wantLocalPrefix)
	}
	if len(uploadedFiles) != 1 {
		t.Fatalf("expected 1 uploaded file, got %v", uploadedFiles)
	}
	mapped, ok := svc.MapRemoteToLocalPath(dlID, "/downloads/video")
	if !ok || mapped != actualHostVideo {
		t.Fatalf("expected learned mapping to resolve %q -> %q, got (%q, %v)", "/downloads/video", actualHostVideo, mapped, ok)
	}
}
