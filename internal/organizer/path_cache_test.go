package organizer

import (
	"context"
	"errors"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
)

type fakeOrganizerRemoteDriver struct {
	filesByDir map[string][]models.File
	listCalls  map[string]int
	listErr    map[string]error
	nextID     int
}

func (f *fakeOrganizerRemoteDriver) ListFiles(ctx context.Context, dirID string) ([]models.File, error) {
	f.listCalls[dirID]++
	if err := f.listErr[dirID]; err != nil {
		return nil, err
	}
	return f.filesByDir[dirID], nil
}

func (f *fakeOrganizerRemoteDriver) MakeDir(ctx context.Context, parentID, dirName string) (*models.File, error) {
	f.nextID++
	created := &models.File{ID: dirName, CID: parentID, Name: dirName, IsDirFlag: 1}
	f.filesByDir[parentID] = append(f.filesByDir[parentID], *created)
	return created, nil
}

func TestOrganizerPathCacheListsParentDirectoryOnce(t *testing.T) {
	drv := &fakeOrganizerRemoteDriver{
		filesByDir: map[string][]models.File{
			"src": {
				{ID: "show", CID: "src", Name: "Show", IsDirFlag: 1},
			},
			"show": {
				{ID: "ep1", CID: "show", Name: "S01E01.mkv"},
				{ID: "ep2", CID: "show", Name: "S01E02.mkv"},
			},
		},
		listCalls: map[string]int{},
		listErr:   map[string]error{},
	}
	cache := newOrganizerPathCache(drv)
	cache.cacheFile("最近接收", &models.File{ID: "src", Name: "最近接收", IsDirFlag: 1})

	if _, err := cache.resolveFile(context.Background(), "最近接收/Show/S01E01.mkv"); err != nil {
		t.Fatalf("resolve first file: %v", err)
	}
	if _, err := cache.resolveFile(context.Background(), "最近接收/Show/S01E02.mkv"); err != nil {
		t.Fatalf("resolve second file: %v", err)
	}

	if got := drv.listCalls["src"]; got != 1 {
		t.Fatalf("source dir listed %d times, want 1", got)
	}
	if got := drv.listCalls["show"]; got != 1 {
		t.Fatalf("show dir listed %d times, want 1", got)
	}
}

func TestOrganizerPathCacheMemoizesListFailure(t *testing.T) {
	blocked := errors.New("list files failed: 405 blocked")
	drv := &fakeOrganizerRemoteDriver{
		filesByDir: map[string][]models.File{},
		listCalls:  map[string]int{},
		listErr:    map[string]error{"src": blocked},
	}
	cache := newOrganizerPathCache(drv)
	cache.cacheFile("最近接收", &models.File{ID: "src", Name: "最近接收", IsDirFlag: 1})

	for i := 0; i < 2; i++ {
		if _, err := cache.resolveFile(context.Background(), "最近接收/Missing.mkv"); err == nil {
			t.Fatal("expected cached list failure")
		}
	}

	if got := drv.listCalls["src"]; got != 1 {
		t.Fatalf("blocked source dir listed %d times, want 1", got)
	}
}

func TestOrganizerPathCachePreparesTVRootMergeIntoExistingShow(t *testing.T) {
	drv := &fakeOrganizerRemoteDriver{
		filesByDir: map[string][]models.File{
			"category": {
				{ID: "existing-show", CID: "category", Name: "真相捕捉 (2019)", IsDirFlag: 1},
			},
			"incoming-show": {
				{ID: "season-3", CID: "incoming-show", Name: "Season 3", IsDirFlag: 1},
			},
		},
		listCalls: map[string]int{},
		listErr:   map[string]error{},
	}
	cache := newOrganizerPathCache(drv)
	cache.cacheFile("video/每日更新/tv/欧美剧", &models.File{ID: "category", Name: "欧美剧", IsDirFlag: 1})
	cache.cacheFile("video/待整理/真相捕捉 (2019)", &models.File{ID: "incoming-show", Name: "真相捕捉 (2019)", IsDirFlag: 1})

	target, children, merge, err := cache.prepareTVRootMerge(
		context.Background(),
		"video/待整理/真相捕捉 (2019)",
		"video/每日更新/tv/欧美剧",
	)
	if err != nil {
		t.Fatalf("prepareTVRootMerge returned error: %v", err)
	}
	if !merge {
		t.Fatal("expected existing show directory to be reused")
	}
	if target.ID != "existing-show" {
		t.Fatalf("target ID=%q, want existing-show", target.ID)
	}
	if len(children) != 1 || children[0].ID != "season-3" {
		t.Fatalf("children=%v, want Season 3", children)
	}
}

func TestOrganizerPathCacheFindsExistingEpisodeInSeasonDirectory(t *testing.T) {
	drv := &fakeOrganizerRemoteDriver{
		filesByDir: map[string][]models.File{
			"season-1": {
				{ID: "episode-1", CID: "season-1", Name: "测试剧 - S01E01.mkv"},
			},
		},
		listCalls: map[string]int{},
		listErr:   map[string]error{},
	}
	cache := newOrganizerPathCache(drv)
	cache.cacheFile("video/剧集/测试剧 (2024)/Season 1", &models.File{ID: "season-1", Name: "Season 1", IsDirFlag: 1})

	file, err := cache.existingFile(context.Background(), "video/剧集/测试剧 (2024)/Season 1/测试剧 - S01E01.mkv")
	if err != nil {
		t.Fatalf("existingFile returned error: %v", err)
	}
	if file == nil || file.ID != "episode-1" {
		t.Fatalf("file=%+v, want episode-1", file)
	}
}

func TestOrganizerPathCacheTreatsMissingTargetDirectoryAsMissingFile(t *testing.T) {
	drv := &fakeOrganizerRemoteDriver{
		filesByDir: map[string][]models.File{"category": {}},
		listCalls:  map[string]int{},
		listErr:    map[string]error{},
	}
	cache := newOrganizerPathCache(drv)
	cache.cacheFile("video/movies", &models.File{ID: "category", Name: "movies", IsDirFlag: 1})

	file, err := cache.existingFile(context.Background(), "video/movies/New Movie (2026)/movie.mkv")
	if err != nil {
		t.Fatalf("existingFile returned error for missing target directory: %v", err)
	}
	if file != nil {
		t.Fatalf("file=%+v, want nil", file)
	}
}
