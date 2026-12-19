package main

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/models"
)

type countingCoPlayOperator struct {
	listCalls atomic.Int32
	files     []models.File
}

func (c *countingCoPlayOperator) ListFiles(ctx context.Context, dirID string) ([]models.File, error) {
	c.listCalls.Add(1)
	return c.files, nil
}

func (c *countingCoPlayOperator) GetFileByPath(ctx context.Context, path string) (*models.File, error) {
	return nil, fmt.Errorf("not found")
}

func (c *countingCoPlayOperator) MakeDir(ctx context.Context, parentID, dirName string) (*models.File, error) {
	return &models.File{ID: "dir-" + dirName, Name: dirName, IsDirFlag: 1}, nil
}

func (c *countingCoPlayOperator) Copy(ctx context.Context, dstDirID string, fileIDs ...string) error {
	return nil
}

func (c *countingCoPlayOperator) Rename(ctx context.Context, fileID, newName string) error {
	return nil
}

func (c *countingCoPlayOperator) Delete(ctx context.Context, fileIDs ...string) error {
	return nil
}

func TestEnsureCoPlayCopySingleListFiles(t *testing.T) {
	p := NewPlugin115("", nil)
	defer p.Close()

	// Pre-populate coPlayDirCache so getOrCreateCoPlayDir doesn't need to ListFiles.
	p.coPlayDirCache.Store("coplay|同播复制缓存/Movies", "target-dir-1")

	source := &models.File{
		ID:       "src-1",
		Name:     "Movie.mkv",
		Size:     1024,
		Sha1:     "ABCDEF123456",
		PickCode: "pc-orig",
	}
	op := &countingCoPlayOperator{
		files: []models.File{
			{
				ID:       "clone-1",
				Name:     coPlayCloneName(source.Name, 1),
				Size:     1024,
				Sha1:     "ABCDEF123456",
				PickCode: "pc-clone-1",
			},
		},
	}

	clonePath, cloneFile, err := p.ensureCoPlayCopyWithDriver(context.Background(), &poolDriverEntry{name: "acc1"}, op, "/Movies/Movie.mkv", 1, source)
	if err != nil {
		t.Fatalf("ensureCoPlayCopyWithDriver error: %v", err)
	}
	if cloneFile == nil || cloneFile.PickCode != "pc-clone-1" || clonePath == "" {
		t.Fatalf("unexpected clone result: path=%q file=%+v", clonePath, cloneFile)
	}
	if got := op.listCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 ListFiles call (no duplicate listing), got %d", got)
	}
}

func TestCleanAuxiliaryCachesEvictsExpired(t *testing.T) {
	p := NewPlugin115("", nil)
	defer p.Close()

	past := time.Now().Add(-10 * time.Minute)
	future := time.Now().Add(10 * time.Minute)

	p.instantRedirectCache.Store("ir-old", &instantRedirectCacheEntry{downloadURL: "u1", expireAt: past})
	p.instantRedirectCache.Store("ir-new", &instantRedirectCacheEntry{downloadURL: "u2", expireAt: future})

	p.instantSourceCache.Store("is-old", &instantSourceCacheEntry{expireAt: past})
	p.instantSourceCache.Store("is-new", &instantSourceCacheEntry{expireAt: future})

	p.instantSourceDLCache.Store("id-old", &instantSourceDownloadCacheEntry{expireAt: past})
	p.instantSourceDLCache.Store("id-new", &instantSourceDownloadCacheEntry{expireAt: future})

	p.accountLeaseMap.Store("lease-old", past)
	p.accountLeaseMap.Store("lease-new", future)

	p.backgroundRefreshAt.Store("bg-old", past)
	p.backgroundRefreshAt.Store("bg-new", time.Now())

	p.cleanAuxiliaryCaches(time.Now())

	if _, ok := p.instantRedirectCache.Load("ir-old"); ok {
		t.Fatalf("ir-old should be evicted")
	}
	if _, ok := p.instantRedirectCache.Load("ir-new"); !ok {
		t.Fatalf("ir-new should be kept")
	}
	if _, ok := p.instantSourceCache.Load("is-old"); ok {
		t.Fatalf("is-old should be evicted")
	}
	if _, ok := p.instantSourceDLCache.Load("id-old"); ok {
		t.Fatalf("id-old should be evicted")
	}
	if _, ok := p.accountLeaseMap.Load("lease-old"); ok {
		t.Fatalf("lease-old should be evicted")
	}
	if _, ok := p.accountLeaseMap.Load("lease-new"); !ok {
		t.Fatalf("lease-new should be kept")
	}
	if _, ok := p.backgroundRefreshAt.Load("bg-old"); ok {
		t.Fatalf("bg-old should be evicted")
	}
	if _, ok := p.backgroundRefreshAt.Load("bg-new"); !ok {
		t.Fatalf("bg-new should be kept")
	}
}
