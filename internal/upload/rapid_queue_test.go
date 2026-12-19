package upload

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

type rapidQueueTestDriver struct {
	mu               sync.Mutex
	rapidOutcomes    map[string][]bool // base filename -> per-attempt hit/miss
	events           []string
	rapidSHA1Hints   map[string][]string
	uploadSHA1Hints  map[string][]string
	rapidCalls       map[string]int
	normalUploadList []string
}

func newRapidQueueTestDriver(outcomes map[string][]bool) *rapidQueueTestDriver {
	return &rapidQueueTestDriver{
		rapidOutcomes:   outcomes,
		rapidSHA1Hints:  make(map[string][]string),
		uploadSHA1Hints: make(map[string][]string),
		rapidCalls:      make(map[string]int),
	}
}

func (d *rapidQueueTestDriver) ListFiles(_ context.Context, _ string) ([]vfs.File, error) {
	return nil, nil
}
func (d *rapidQueueTestDriver) MakeDir(_ context.Context, _, name string) (*vfs.File, error) {
	return &vfs.File{ID: "dir-" + name, Name: name, IsDirFlag: 1}, nil
}
func (d *rapidQueueTestDriver) Delete(_ context.Context, _ ...string) error { return nil }
func (d *rapidQueueTestDriver) LoginCheck() error                           { return nil }
func (d *rapidQueueTestDriver) SupportsRapidUpload() bool                   { return true }

func (d *rapidQueueTestDriver) TryRapidUpload(ctx context.Context, dirID, localPath string) (*vfs.UploadResult, bool, error) {
	return d.TryRapidUploadWithHash(ctx, dirID, localPath, "")
}

func (d *rapidQueueTestDriver) TryRapidUploadWithHash(_ context.Context, _, localPath, sha1Hex string) (*vfs.UploadResult, bool, error) {
	base := filepath.Base(localPath)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.rapidSHA1Hints[base] = append(d.rapidSHA1Hints[base], sha1Hex)
	idx := d.rapidCalls[base]
	d.rapidCalls[base] = idx + 1
	seq := d.rapidOutcomes[base]
	hit := false
	if idx < len(seq) {
		hit = seq[idx]
	}
	if hit {
		d.events = append(d.events, "rapid-hit:"+base)
		return &vfs.UploadResult{Success: true, IsRapid: true, PickCode: "pc-" + base}, true, nil
	}
	d.events = append(d.events, "rapid-miss:"+base)
	return nil, false, nil
}

func (d *rapidQueueTestDriver) UploadFile(ctx context.Context, dirID, localPath string) (*vfs.UploadResult, error) {
	return d.UploadFileWithHash(ctx, dirID, localPath, "", true)
}

func (d *rapidQueueTestDriver) UploadFileWithHash(_ context.Context, _, localPath, sha1Hex string, _ bool) (*vfs.UploadResult, error) {
	base := filepath.Base(localPath)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.uploadSHA1Hints[base] = append(d.uploadSHA1Hints[base], sha1Hex)
	d.normalUploadList = append(d.normalUploadList, base)
	d.events = append(d.events, "normal-upload:"+base)
	return &vfs.UploadResult{Success: true, IsRapid: false, PickCode: "pc-normal-" + base}, nil
}

func (d *rapidQueueTestDriver) snapshotEvents() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.events))
	copy(out, d.events)
	return out
}

func TestNormalizeRapidCooldownDefaults(t *testing.T) {
	if got := gcfg.NormalizeRapidCooldownMode("", nil); got != gcfg.UploadRapidCooldownDeferred {
		t.Fatalf("empty mode should default to deferred, got %q", got)
	}
	if got := gcfg.NormalizeRapidCooldownMode("off", nil); got != gcfg.UploadRapidCooldownImmediate {
		t.Fatalf("off alias should normalize to immediate, got %q", got)
	}
	if got := gcfg.NormalizeRapidCooldownMode("rapid-only", nil); got != gcfg.UploadRapidCooldownRapidOnly {
		t.Fatalf("rapid-only alias should normalize to rapid_only, got %q", got)
	}
	mins := gcfg.NormalizeRapidCooldownMinutes([]int{-5, 0, 15, 2000})
	if len(mins) != 2 || mins[0] != 15 || mins[1] != 24*60 {
		t.Fatalf("unexpected normalized cooldown minutes: %v", mins)
	}
}

func TestDeferredRapidUploadNonBlockingBatch(t *testing.T) {
	origCooldowns := rapidUploadCooldowns
	rapidUploadCooldowns = []time.Duration{40 * time.Millisecond, 40 * time.Millisecond}
	defer func() { rapidUploadCooldowns = origCooldowns }()

	localDir := t.TempDir()
	fileA := filepath.Join(localDir, "a_cold.mkv")
	fileB := filepath.Join(localDir, "b_hot.mkv")
	if err := os.WriteFile(fileA, []byte("cold-video-content"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("hot-video-content"), 0644); err != nil {
		t.Fatal(err)
	}

	drv := newRapidQueueTestDriver(map[string][]bool{
		"a_cold.mkv": {false, true}, // Round 1 misses, Round 2 hits after cooldown
		"b_hot.mkv":  {true},        // Immediately hits on Round 1
	})

	u := NewUploader("", zap.NewNop().Sugar())
	task := gcfg.UploadTask{
		Name:        "batch-deferred",
		Enabled:     true,
		LocalPath:   localDir,
		RemotePath:  "/Media",
		RapidUpload: true,
		// RapidCooldownMode empty -> defaults to deferred
	}
	u.mu.Lock()
	u.progress[0] = &TaskProgress{TaskName: task.Name, Running: true}
	u.mu.Unlock()

	u.executeTaskFiles(context.Background(), 0, task, drv, "root", nil)

	events := drv.snapshotEvents()
	want := []string{"rapid-miss:a_cold.mkv", "rapid-hit:b_hot.mkv", "rapid-hit:a_cold.mkv"}
	if strings.Join(events, ",") != strings.Join(want, ",") {
		t.Fatalf("unexpected event order:\ngot:  %v\nwant: %v", events, want)
	}
	if len(drv.normalUploadList) != 0 {
		t.Fatalf("expected 0 normal uploads, got %v", drv.normalUploadList)
	}
	for name, hints := range drv.rapidSHA1Hints {
		for _, h := range hints {
			if len(h) != 40 {
				t.Fatalf("expected 40-char SHA1 hint for %s, got %q", name, h)
			}
		}
	}
	progress := u.GetProgress(0)
	if progress.Completed != 2 || progress.Failed != 0 || progress.Skipped != 0 {
		t.Fatalf("unexpected progress counts: %+v", progress)
	}
}

func TestRapidCooldownModeImmediateAndRapidOnly(t *testing.T) {
	t.Run("immediate", func(t *testing.T) {
		localDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(localDir, "a_miss.mkv"), []byte("miss-video"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(localDir, "b_hit.mkv"), []byte("hit-video"), 0644); err != nil {
			t.Fatal(err)
		}

		drv := newRapidQueueTestDriver(map[string][]bool{
			"a_miss.mkv": {false},
			"b_hit.mkv":  {true},
		})
		u := NewUploader("", zap.NewNop().Sugar())
		task := gcfg.UploadTask{
			Name:              "batch-immediate",
			Enabled:           true,
			LocalPath:         localDir,
			RemotePath:        "/Media",
			RapidUpload:       true,
			RapidCooldownMode: gcfg.UploadRapidCooldownImmediate,
		}
		u.mu.Lock()
		u.progress[0] = &TaskProgress{TaskName: task.Name, Running: true}
		u.mu.Unlock()

		start := time.Now()
		u.executeTaskFiles(context.Background(), 0, task, drv, "root", nil)
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("immediate mode should not sleep on cooldown, took %s", elapsed)
		}

		events := drv.snapshotEvents()
		want := []string{"rapid-miss:a_miss.mkv", "rapid-hit:b_hit.mkv", "normal-upload:a_miss.mkv"}
		if strings.Join(events, ",") != strings.Join(want, ",") {
			t.Fatalf("unexpected event order:\ngot:  %v\nwant: %v", events, want)
		}
		if len(drv.uploadSHA1Hints["a_miss.mkv"]) != 1 || len(drv.uploadSHA1Hints["a_miss.mkv"][0]) != 40 {
			t.Fatalf("expected SHA1 hint forwarded to normal upload, got %v", drv.uploadSHA1Hints["a_miss.mkv"])
		}
	})

	t.Run("rapid_only", func(t *testing.T) {
		localDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(localDir, "a_miss.mkv"), []byte("miss-only"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(localDir, "b_hit.mkv"), []byte("hit-only"), 0644); err != nil {
			t.Fatal(err)
		}

		drv := newRapidQueueTestDriver(map[string][]bool{
			"a_miss.mkv": {false},
			"b_hit.mkv":  {true},
		})
		u := NewUploader("", zap.NewNop().Sugar())
		task := gcfg.UploadTask{
			Name:              "batch-rapid-only",
			Enabled:           true,
			LocalPath:         localDir,
			RemotePath:        "/Media",
			RapidUpload:       true,
			RapidCooldownMode: gcfg.UploadRapidCooldownRapidOnly,
		}
		u.mu.Lock()
		u.progress[0] = &TaskProgress{TaskName: task.Name, Running: true}
		u.mu.Unlock()

		u.executeTaskFiles(context.Background(), 0, task, drv, "root", nil)

		if len(drv.normalUploadList) != 0 {
			t.Fatalf("rapid_only must not perform normal uploads, got %v", drv.normalUploadList)
		}
		progress := u.GetProgress(0)
		if progress.Completed != 1 || progress.Skipped != 1 || progress.Failed != 0 {
			t.Fatalf("unexpected rapid_only counts: %+v", progress)
		}
	})
}

func TestDynamicEnqueueDuringCooldownSleep(t *testing.T) {
	origCooldowns := rapidUploadCooldowns
	rapidUploadCooldowns = []time.Duration{800 * time.Millisecond}
	defer func() { rapidUploadCooldowns = origCooldowns }()

	localDir := t.TempDir()
	fileA := filepath.Join(localDir, "a_cooling.mkv")
	fileB := filepath.Join(localDir, "b_new_arrival.mkv")
	if err := os.WriteFile(fileA, []byte("file-a-cooling"), 0644); err != nil {
		t.Fatal(err)
	}

	drv := newRapidQueueTestDriver(map[string][]bool{
		"a_cooling.mkv":     {false, true},
		"b_new_arrival.mkv": {true},
	})

	u := NewUploader("", zap.NewNop().Sugar())
	task := gcfg.UploadTask{
		Name:        "dynamic-watch",
		Enabled:     true,
		LocalPath:   localDir,
		RemotePath:  "/Media",
		RapidUpload: true,
	}

	inbox := newRunningTaskInbox()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	u.mu.Lock()
	u.running[0] = cancel
	u.inboxes[0] = inbox
	u.progress[0] = &TaskProgress{TaskName: task.Name, Running: true}
	u.mu.Unlock()

	preScanned, err := u.scanLocalPathsForTask(task, []string{fileA})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		u.executeTaskFiles(ctx, 0, task, drv, "root", preScanned)
	}()

	// Wait until fileA enters cooldown sleep after Round 1 miss.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(drv.snapshotEvents()) >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(drv.snapshotEvents()) == 0 {
		t.Fatal("fileA did not execute round 1 rapid attempt")
	}

	// Create fileB while fileA is sleeping in its 800ms cooldown and dynamically enqueue it.
	if err := os.WriteFile(fileB, []byte("file-b-fresh"), 0644); err != nil {
		t.Fatal(err)
	}
	enqueueAt := time.Now()
	u.mu.Lock()
	accepted := u.enqueueRunningTaskPathsLocked(0, []string{fileB})
	u.mu.Unlock()
	if !accepted {
		t.Fatal("expected running task inbox to accept fileB while fileA is cooling")
	}

	// FileB should finish rapid upload well before fileA's 800ms cooldown ends.
	bDoneDeadline := time.Now().Add(400 * time.Millisecond)
	var bFinished bool
	for time.Now().Before(bDoneDeadline) {
		for _, ev := range drv.snapshotEvents() {
			if ev == "rapid-hit:b_new_arrival.mkv" {
				bFinished = true
				break
			}
		}
		if bFinished {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !bFinished {
		t.Fatalf("fileB was blocked by fileA's cooldown! events after %s: %v", time.Since(enqueueAt), drv.snapshotEvents())
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("executeTaskFiles did not complete in time")
	}

	events := drv.snapshotEvents()
	want := []string{"rapid-miss:a_cooling.mkv", "rapid-hit:b_new_arrival.mkv", "rapid-hit:a_cooling.mkv"}
	if strings.Join(events, ",") != strings.Join(want, ",") {
		t.Fatalf("unexpected event order:\ngot:  %v\nwant: %v", events, want)
	}
	progress := u.GetProgress(0)
	if progress.Total != 2 || progress.Completed != 2 || progress.Failed != 0 {
		t.Fatalf("unexpected final progress: %+v", progress)
	}
}
