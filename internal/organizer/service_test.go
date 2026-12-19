package organizer

import (
	"context"
	"errors"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/strm"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

func TestHydrateMediaHintUsesPersistedPipelineIdentity(t *testing.T) {
	db := newLocalTaskTestStore(t).DB
	if err := db.AutoMigrate(&database.MediaPipelineJob{}); err != nil {
		t.Fatal(err)
	}
	season := 2
	job := database.MediaPipelineJob{
		CorrelationID:  "pipeline-organizer",
		IdentityMode:   "locked",
		Origin:         "subscription",
		MediaType:      "tv",
		TMDBID:         106449,
		CanonicalTitle: "凡人修仙传",
		MediaYear:      2020,
		SeasonNumber:   &season,
		SnapshotID:     898,
		Stage:          database.MediaPipelineStageOrganize,
		Status:         database.MediaPipelineStatusPending,
	}
	if err := db.Create(&job).Error; err != nil {
		t.Fatal(err)
	}
	service := &Service{store: &database.Store{DB: db, MediaPipelineJobs: database.NewMediaPipelineJobStore()}}

	hint, err := service.hydrateMediaHint(&MediaHint{
		PipelineJobID:      job.ID,
		SourcePathOverride: "/HexGate收件箱",
		Context: MediaContext{
			Mode:      MediaIdentityLocked,
			MediaType: "movie",
			TMDBID:    1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	context := hint.effectiveContext()
	if context.MediaType != "tv" || context.TMDBID != 106449 || context.CanonicalTitle != "凡人修仙传" || hint.SnapshotID != 898 {
		t.Fatalf("hint was not loaded from durable job: %+v", hint)
	}
	if hint.SourcePathOverride != "/HexGate收件箱" {
		t.Fatalf("SourcePathOverride = %q, want /HexGate收件箱", hint.SourcePathOverride)
	}
}

func TestCreateOrganizerRecordLinksPipelineJob(t *testing.T) {
	db := newLocalTaskTestStore(t).DB
	if err := db.AutoMigrate(&database.OrganizerRecord{}); err != nil {
		t.Fatal(err)
	}
	service := &Service{store: &database.Store{DB: db, OrganizerRecords: database.NewOrganizerRecordStore()}}
	id := service.createPipelineOrganizerRecord(
		1, gcfg.OrganizerTask{}, "tv", "episode.mkv", "source/episode.mkv", ParsedName{Season: 1, Episode: 2},
		&TMDBMatch{ID: 20, Type: "tv", Title: "订阅剧名", Year: 2020}, "target.mkv", "target/target.mkv", "planned", "", 77,
	)
	if id == 0 {
		t.Fatal("organizer record was not created")
	}
	record, err := service.store.GetOrganizerRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	if record.PipelineJobID != 77 {
		t.Fatalf("pipeline_job_id=%d, want 77", record.PipelineJobID)
	}
}

func TestPlanDirectoryResourceRejectsMovieShapedContentForLockedTV(t *testing.T) {
	mediaExts := map[string]bool{".mkv": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"入境时分 (2023)/Upon Entry.2023.1080p.BluRay.mkv",
	}, mediaExts)
	dir := findTreeNode(root, "video/待整理/入境时分 (2023)")
	plan := &organizerPlan{}
	stats := &runStats{}
	hint := &MediaHint{Context: MediaContext{
		Mode:           MediaIdentityLocked,
		Origin:         MediaOriginSubscription,
		MediaType:      "tv",
		TMDBID:         106449,
		CanonicalTitle: "凡人修仙传",
		Year:           2020,
	}}

	planned, err := (&Service{}).planDirectoryResource(
		context.Background(), newLocalTaskTestTMDB(t), 0, gcfg.OrganizerTask{}, mediaExts,
		dir, "video/电影", "video/剧集", nil, nil, plan, stats, hint,
	)

	if !planned {
		t.Fatal("locked subscription resource was not handled")
	}
	var contextErr *MediaContextError
	if !errors.As(err, &contextErr) {
		t.Fatalf("error = %v, want MediaContextError", err)
	}
	if contextErr.Code != MediaErrorTypeConflict {
		t.Fatalf("error code = %q, want %q", contextErr.Code, MediaErrorTypeConflict)
	}
	if len(plan.Actions) != 0 {
		t.Fatalf("conflicting subscription content produced actions: %+v", plan.Actions)
	}
}

func TestPlanDirectoryResourceUsesLockedSubscriptionIdentityForTVNaming(t *testing.T) {
	mediaExts := map[string]bool{".mkv": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"Some.Release/Unrelated.Release.S01E02.2024.1080p.WEB-DL.mkv",
	}, mediaExts)
	dir := findTreeNode(root, "video/待整理/Some.Release")
	plan := &organizerPlan{}
	stats := &runStats{}
	hint := &MediaHint{Context: MediaContext{
		Mode:           MediaIdentityLocked,
		Origin:         MediaOriginSubscription,
		MediaType:      "tv",
		TMDBID:         20,
		CanonicalTitle: "订阅剧名",
		Year:           2020,
	}}

	task := gcfg.OrganizerTask{TVNamingFields: []string{"quality", "source"}}
	planned, err := (&Service{}).planDirectoryResource(
		context.Background(), newLocalTaskTestTMDB(t), 0, task, mediaExts,
		dir, "video/电影", "video/剧集", nil, nil, plan, stats, hint,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !planned {
		t.Fatal("locked TV resource was not planned")
	}
	var move organizerAction
	for _, action := range plan.Actions {
		if action.Kind == "move" {
			move = action
			break
		}
	}
	want := "video/剧集/订阅剧名 (2020)/Season 1/订阅剧名 - S01E02 - 1080p - WEB-DL.mkv"
	if move.TargetPath != want {
		t.Fatalf("target path = %q, want subscription-derived %q", move.TargetPath, want)
	}
}

func TestPlanFromTreeRejectsRootMovieFileForLockedTVWithoutActions(t *testing.T) {
	mediaExts := map[string]bool{".mkv": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"Upon.Entry.2023.1080p.BluRay.mkv",
	}, mediaExts)
	hint := &MediaHint{Context: MediaContext{
		Mode:           MediaIdentityLocked,
		Origin:         MediaOriginSubscription,
		MediaType:      "tv",
		TMDBID:         106449,
		CanonicalTitle: "凡人修仙传",
		Year:           2020,
	}}

	plan, stats := (&Service{}).planFromTree(
		context.Background(), nil, 0, gcfg.OrganizerTask{}, mediaExts, root,
		"video/电影", "video/剧集", nil, nil, hint,
	)

	if len(plan.Actions) != 0 {
		t.Fatalf("conflicting locked TV snapshot produced actions: %+v", plan.Actions)
	}
	if stats.failed == 0 {
		t.Fatalf("stats = %+v, want validation failure", stats)
	}
}

func TestPlanFromTreeLockedSnapshotIsAtomicOnIdentityConflict(t *testing.T) {
	mediaExts := map[string]bool{".mkv": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"Expected.Show.S01E01.1080p.WEB-DL.mkv",
		"Upon.Entry.2023.1080p.BluRay.mkv",
	}, mediaExts)
	hint := &MediaHint{Context: MediaContext{
		Mode:           MediaIdentityLocked,
		Origin:         MediaOriginSubscription,
		MediaType:      "tv",
		TMDBID:         20,
		CanonicalTitle: "订阅剧名",
		Year:           2020,
	}}

	plan, stats := (&Service{}).planFromTree(
		context.Background(), newLocalTaskTestTMDB(t), 0, gcfg.OrganizerTask{}, mediaExts, root,
		"video/电影", "video/剧集", nil, nil, hint,
	)

	if len(plan.Actions) != 0 {
		t.Fatalf("partially valid locked snapshot produced actions: %+v", plan.Actions)
	}
	if stats.failed == 0 {
		t.Fatalf("stats = %+v, want validation failure", stats)
	}
}

func TestPlanFromTreeRejectsEpisodeFileForLockedMovieWithoutActions(t *testing.T) {
	mediaExts := map[string]bool{".mkv": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"Wrong.Release.S01E01.1080p.WEB-DL.mkv",
	}, mediaExts)
	hint := &MediaHint{Context: MediaContext{
		Mode:           MediaIdentityLocked,
		Origin:         MediaOriginSubscription,
		MediaType:      "movie",
		TMDBID:         99,
		CanonicalTitle: "订阅电影",
		Year:           2024,
	}}

	plan, stats := (&Service{}).planFromTree(
		context.Background(), nil, 0, gcfg.OrganizerTask{}, mediaExts, root,
		"video/电影", "video/剧集", nil, nil, hint,
	)

	if len(plan.Actions) != 0 {
		t.Fatalf("conflicting locked movie snapshot produced actions: %+v", plan.Actions)
	}
	if stats.failed == 0 {
		t.Fatalf("stats = %+v, want validation failure", stats)
	}
}

func TestPlanFromTreeInferContextKeepsFilenameClassification(t *testing.T) {
	mediaExts := map[string]bool{".mkv": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"Movie.Name.2024.mkv",
	}, mediaExts)
	hint := &MediaHint{Context: MediaContext{Mode: MediaIdentityInfer}}

	plan, stats := (&Service{}).planFromTree(
		context.Background(), nil, 0, gcfg.OrganizerTask{}, mediaExts, root,
		"", "video/剧集", nil, nil, hint,
	)

	if len(plan.Actions) != 0 || stats.skipped != 1 || stats.failed != 0 {
		t.Fatalf("infer mode changed legacy classification: plan=%+v stats=%+v", plan, stats)
	}
}

func TestPlanFromTreeSkipsMoviesWhenMovieDestMissing(t *testing.T) {
	mediaExts := map[string]bool{".mkv": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"Movie.Name.2024/Movie.Name.2024.mkv",
	}, mediaExts)

	plan, stats := (&Service{}).planFromTree(context.Background(), nil, 0, gcfg.OrganizerTask{}, mediaExts, root, "", "video/剧集", nil, nil, nil)

	if len(plan.Actions) != 0 {
		t.Fatalf("got %d actions, want 0", len(plan.Actions))
	}
	if stats.skipped != 1 || stats.processed != 0 || stats.failed != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestPlanFromTreeSkipsTVWhenTVDestMissing(t *testing.T) {
	mediaExts := map[string]bool{".mkv": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"Some.Show.S01E01.mkv",
	}, mediaExts)

	plan, stats := (&Service{}).planFromTree(context.Background(), nil, 0, gcfg.OrganizerTask{}, mediaExts, root, "video/电影", "", nil, nil, nil)

	if len(plan.Actions) != 0 {
		t.Fatalf("got %d actions, want 0", len(plan.Actions))
	}
	if stats.skipped != 1 || stats.processed != 1 || stats.failed != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestPlanDirectoryResourceDoesNotTreatCategoryDirAsTVResource(t *testing.T) {
	mediaExts := map[string]bool{".mp4": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"国产剧/Q-七十二家房客-2008-[tmdb=120850]/Season 08/七十二家房客.2008.S08E31.720p.WEB-DL.H264.AAC-ADWeb.mp4",
		"国产剧/Q-七十二家房客-2008-[tmdb=120850]/Season 08/七十二家房客.2008.S08E32.720p.WEB-DL.H264.AAC-ADWeb.mp4",
	}, mediaExts)
	category := findTreeNode(root, "video/待整理/国产剧")

	planned, err := (&Service{}).planDirectoryResource(context.Background(), nil, 0, gcfg.OrganizerTask{}, mediaExts, category, "", "video/剧集", nil, nil, &organizerPlan{}, &runStats{}, nil)

	if err != nil {
		t.Fatalf("planDirectoryResource returned error: %v", err)
	}
	if planned {
		t.Fatal("category directory was planned as a TV resource")
	}
}

func TestPlanDirectoryResourceTreatsShowWithSeasonDirsAsTVResource(t *testing.T) {
	mediaExts := map[string]bool{".mp4": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"Q-七十二家房客-2008-[tmdb=120850]/Season 08/七十二家房客.2008.S08E31.720p.WEB-DL.H264.AAC-ADWeb.mp4",
		"Q-七十二家房客-2008-[tmdb=120850]/Season 08/七十二家房客.2008.S08E32.720p.WEB-DL.H264.AAC-ADWeb.mp4",
	}, mediaExts)
	show := findTreeNode(root, "video/待整理/Q-七十二家房客-2008-[tmdb=120850]")
	stats := &runStats{}

	planned, err := (&Service{}).planDirectoryResource(context.Background(), nil, 0, gcfg.OrganizerTask{}, mediaExts, show, "", "", nil, nil, &organizerPlan{}, stats, nil)

	if err != nil {
		t.Fatalf("planDirectoryResource returned error: %v", err)
	}
	if !planned {
		t.Fatal("show directory with season dirs was not planned as a TV resource")
	}
	if stats.skipped != 2 {
		t.Fatalf("skipped=%d, want 2", stats.skipped)
	}
}

func TestPlanDirectoryResourceTreatsShowWithOpaqueNestedDirAsTVResource(t *testing.T) {
	mediaExts := map[string]bool{".mkv": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"Test Show (2024)(1)/S*******/Test.Show.S01E01.2024.1080p.WEB-DL.mkv",
	}, mediaExts)
	show := findTreeNode(root, "video/待整理/Test Show (2024)(1)")
	plan := &organizerPlan{}
	stats := &runStats{}
	task := gcfg.OrganizerTask{TVNamingFields: []string{"quality", "source"}}

	planned, err := (&Service{}).planDirectoryResource(
		context.Background(), newLocalTaskTestTMDB(t), 0, task, mediaExts,
		show, "video/电影", "video/剧集", nil, nil, plan, stats, nil,
	)
	if err != nil {
		t.Fatalf("planDirectoryResource returned error: %v", err)
	}
	if !planned {
		t.Fatal("show directory with an opaque nested directory was not planned as a TV resource")
	}
	var move organizerAction
	for _, action := range plan.Actions {
		if action.Kind == "move" {
			move = action
			break
		}
	}
	want := "video/剧集/测试剧 (2024)/Season 1/测试剧 - S01E01 - 1080p - WEB-DL.mkv"
	if move.TargetPath != want {
		t.Fatalf("target path = %q, want opaque nested directory to retain the show identity %q", move.TargetPath, want)
	}
}

func TestPlanTVDirectoryNormalizesZeroPaddedSeasonDirectory(t *testing.T) {
	mediaExts := map[string]bool{".mkv": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"Test.Show.2024/Season 01/Test.Show.S01E01.mkv",
		"Test.Show.2024/Season 1/Test.Show.S01E02.mkv",
	}, mediaExts)

	plan, stats := (&Service{}).planFromTree(
		context.Background(),
		newLocalTaskTestTMDB(t),
		0,
		gcfg.OrganizerTask{},
		mediaExts,
		root,
		"",
		"video/剧集",
		nil,
		nil,
		nil,
	)

	var moves []organizerAction
	for _, action := range plan.Actions {
		if action.Kind == "move" {
			moves = append(moves, action)
		}
		if action.MoveRoot {
			t.Fatalf("unexpected directory-level move: %+v", action)
		}
	}
	if len(moves) != 2 {
		t.Fatalf("move actions=%d, want 2: %+v", len(moves), plan.Actions)
	}
	for _, action := range moves {
		if action.DestPath != "video/剧集/测试剧 (2024)/Season 1" {
			t.Fatalf("destination=%q, want existing season path", action.DestPath)
		}
		if action.TargetPath == "" {
			t.Fatalf("move action missing target path: %+v", action)
		}
	}
	if stats.processed != 2 || stats.failed != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestMovedSubRecordCurrentPathPrefersTargetPath(t *testing.T) {
	sub := moveSubRecord{
		TargetPath: "video/每日更新/tv/欧美剧/校园之外 (2026)/Season 1/校园之外 - S01E01.mkv",
		NewName:    "校园之外 - S01E01.mkv",
	}

	got := movedSubRecordCurrentPath("video/每日更新/tv/欧美剧", sub)

	if got != sub.TargetPath {
		t.Fatalf("got %q, want %q", got, sub.TargetPath)
	}
}

func TestMovedSubRecordCurrentPathFallsBackToDestAndName(t *testing.T) {
	got := movedSubRecordCurrentPath("video/每日更新/movie/影片 (2026)", moveSubRecord{NewName: "影片 (2026).mkv"})

	want := "video/每日更新/movie/影片 (2026)/影片 (2026).mkv"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestUniqueCleanStrmEntriesPreservesPickCode(t *testing.T) {
	entries := []strm.MediaEntry{
		{Path: "./video/每日更新/movie.mkv", PickCode: "pc-movie"},
		{Path: "video/每日更新/movie.mkv"},
		{Path: "/"},
	}

	got := uniqueCleanStrmEntries(entries)

	if len(got) != 1 {
		t.Fatalf("got %d entries, want 1: %#v", len(got), got)
	}
	if got[0].Path != "video/每日更新/movie.mkv" {
		t.Fatalf("path=%q, want normalized path", got[0].Path)
	}
	if got[0].PickCode != "pc-movie" {
		t.Fatalf("pickcode=%q, want pc-movie", got[0].PickCode)
	}
}

func TestMovedStrmEntryCarriesPickCode(t *testing.T) {
	got := movedStrmEntry("video/每日更新/movie.mkv", &vfs.File{PickCode: "pc-movie"})

	if got.Path != "video/每日更新/movie.mkv" || got.PickCode != "pc-movie" {
		t.Fatalf("got %+v, want path and pickcode from moved file", got)
	}
}

func findTreeNode(root *treeNode, path string) *treeNode {
	if root == nil {
		return nil
	}
	if root.Path == path {
		return root
	}
	for _, child := range root.Children {
		if found := findTreeNode(child, path); found != nil {
			return found
		}
	}
	return nil
}

func TestMatchCategoryUsesFirstMatchingRule(t *testing.T) {
	policy := gcfg.CategoryPolicy{
		{Name: "动画电影", GenreIDs: "16"},
		{Name: "华语电影", OriginalLanguage: "zh,cn,bo,za"},
		{Name: "外语电影"},
	}

	got := matchCategory(&TMDBMatch{GenreIDs: []int{16}, OriginalLanguage: "ja"}, policy)
	if got != "动画电影" {
		t.Fatalf("got %q, want 动画电影", got)
	}
}

func TestMatchCategoryFallsBackToEmptyRule(t *testing.T) {
	policy := gcfg.CategoryPolicy{
		{Name: "国产剧", OriginCountry: "CN,TW,HK"},
		{Name: "未分类"},
	}

	got := matchCategory(&TMDBMatch{OriginCountry: []string{"BR"}}, policy)
	if got != "未分类" {
		t.Fatalf("got %q, want 未分类", got)
	}
}

func TestCategoryRuleRequiresAllConditions(t *testing.T) {
	policy := gcfg.CategoryPolicy{
		{Name: "国漫", GenreIDs: "16", OriginCountry: "CN,TW,HK"},
		{Name: "日番", GenreIDs: "16", OriginCountry: "JP"},
	}

	got := matchCategory(&TMDBMatch{GenreIDs: []int{16}, OriginCountry: []string{"JP"}}, policy)
	if got != "日番" {
		t.Fatalf("got %q, want 日番", got)
	}
}

func TestSeasonDirNameKeepsSpecialSeason(t *testing.T) {
	cases := map[int]string{0: "Season 0", 1: "Season 1", 12: "Season 12"}
	for season, want := range cases {
		if got := seasonDirName(season); got != want {
			t.Errorf("seasonDirName(%d) = %q, want %q", season, got, want)
		}
	}
}

func TestPlanFromTreeTreatsSeasonZeroSpecialsAsTV(t *testing.T) {
	mediaExts := map[string]bool{".mp4": true}
	root := buildTreeFromPaths("Hexgate/网盘转存", []string{
		"花儿与少年 (2014) {tmdb-121876}/Season 0/花儿与少年.S00E13.2014.2160P.WEB-DL.AAC2.H.265-Cxuan.mp4",
		"花儿与少年 (2014) {tmdb-121876}/Season 0/花儿与少年.S00E14.2014.2160P.WEB-DL.AAC2.H.265-Cxuan.mp4",
	}, mediaExts)
	task := gcfg.OrganizerTask{TVNamingFields: []string{"quality", "source"}}

	plan, stats := (&Service{}).planFromTree(
		context.Background(), newLocalTaskTestTMDB(t), 0, task, mediaExts, root,
		"video/电影", "video/剧集", nil, nil, nil,
	)

	if plan.ValidationError != nil {
		t.Fatalf("unexpected validation error: %v", plan.ValidationError)
	}
	if stats.failed != 0 {
		t.Fatalf("stats.failed=%d, want 0: S00 specials must not be planned as movies", stats.failed)
	}
	got := map[string]bool{}
	for _, action := range plan.Actions {
		if action.Kind == "move" {
			got[action.TargetPath] = true
		}
	}
	for _, want := range []string{
		"video/剧集/测试剧 (2024)/Season 0/测试剧 - S00E13 - 2160p - WEB-DL.mp4",
		"video/剧集/测试剧 (2024)/Season 0/测试剧 - S00E14 - 2160p - WEB-DL.mp4",
	} {
		if !got[want] {
			t.Fatalf("missing move target %q in %+v", want, plan.Actions)
		}
	}
	if stats.processed != 2 {
		t.Fatalf("stats.processed=%d, want 2", stats.processed)
	}
}

func TestPlanFromTreeTreatsEpisodeZeroAsTV(t *testing.T) {
	mediaExts := map[string]bool{".mp4": true}
	root := buildTreeFromPaths("Hexgate/网盘转存", []string{
		"快乐再出发 (2022) {tmdb-205594}/Season 3/快乐再出发.S03E00.2160p.WEB-DL.H265.AAC.ADWeb.mp4",
	}, mediaExts)
	task := gcfg.OrganizerTask{TVNamingFields: []string{"quality", "source"}}

	plan, stats := (&Service{}).planFromTree(
		context.Background(), newLocalTaskTestTMDB(t), 0, task, mediaExts, root,
		"video/电影", "video/剧集", nil, nil, nil,
	)

	if stats.failed != 0 {
		t.Fatalf("stats.failed=%d, want 0: E00 prequels must not be planned as movies", stats.failed)
	}
	var moves []organizerAction
	for _, action := range plan.Actions {
		if action.Kind == "move" {
			moves = append(moves, action)
		}
	}
	if len(moves) != 1 {
		t.Fatalf("move actions=%d, want 1: %+v", len(moves), plan.Actions)
	}
	want := "video/剧集/测试剧 (2024)/Season 3/测试剧 - S03E00 - 2160p - WEB-DL.mp4"
	if moves[0].TargetPath != want {
		t.Fatalf("target path = %q, want %q", moves[0].TargetPath, want)
	}
}

func TestPlanFromTreeLockedTVAllowsSpecialSeasonFiles(t *testing.T) {
	mediaExts := map[string]bool{".mkv": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"Release.Show/Season 0/Release.Show.S00E01.1080p.WEB-DL.mkv",
	}, mediaExts)
	season := 1
	hint := &MediaHint{Context: MediaContext{
		Mode:               MediaIdentityLocked,
		Origin:             MediaOriginSubscription,
		MediaType:          "tv",
		TMDBID:             20,
		CanonicalTitle:     "订阅剧名",
		Year:               2020,
		SeasonNumber:       &season,
		StartEpisodeNumber: 1,
		TotalEpisodeCount:  12,
	}}
	task := gcfg.OrganizerTask{TVNamingFields: []string{"quality", "source"}}

	plan, stats := (&Service{}).planFromTree(
		context.Background(), newLocalTaskTestTMDB(t), 0, task, mediaExts, root,
		"video/电影", "video/剧集", nil, nil, hint,
	)

	if plan.ValidationError != nil {
		t.Fatalf("specials must not fail locked subscription validation: %v", plan.ValidationError)
	}
	if stats.failed != 0 {
		t.Fatalf("stats.failed=%d, want 0: %+v", stats.failed, plan.Actions)
	}
	want := "video/剧集/订阅剧名 (2020)/Season 0/订阅剧名 - S00E01 - 1080p - WEB-DL.mkv"
	for _, action := range plan.Actions {
		if action.Kind == "move" && action.TargetPath == want {
			return
		}
	}
	t.Fatalf("missing move target %q in %+v", want, plan.Actions)
}

func TestPlanDirectoryResourceSkipsGenericContainerDirsWithDirectFiles(t *testing.T) {
	mediaExts := map[string]bool{".mkv": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"movie/The Two Lives of Li Ermao 2019 1080p H264 AAC-AL.mkv",
		"tv/Signal.2016.S02E01.1080p.HMAX.WEB-DL.DDP2.0.H.264-CMCAV.mkv",
	}, mediaExts)

	for _, dirPath := range []string{"video/待整理/movie", "video/待整理/tv"} {
		dirNode := findTreeNode(root, dirPath)
		if dirNode == nil {
			t.Fatalf("missing node %q", dirPath)
		}
		planned, err := (&Service{}).planDirectoryResource(
			context.Background(), nil, 0, gcfg.OrganizerTask{}, mediaExts, dirNode,
			"video/电影", "video/剧集", nil, nil, &organizerPlan{}, &runStats{}, nil,
		)
		if err != nil {
			t.Fatalf("planDirectoryResource(%q) returned error: %v", dirPath, err)
		}
		if planned {
			t.Fatalf("generic container directory %q must not be planned directly as a media resource", dirPath)
		}
	}

	plan, stats := (&Service{}).planFromTree(
		context.Background(), newLocalTaskTestTMDB(t), 0, gcfg.OrganizerTask{}, mediaExts, root,
		"video/电影", "video/剧集", nil, nil, nil,
	)
	if stats.failed != 0 || stats.processed != 2 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	var moveTargets []string
	for _, action := range plan.Actions {
		if action.Kind == "move" {
			moveTargets = append(moveTargets, action.TargetPath)
		}
	}
	if len(moveTargets) != 2 {
		t.Fatalf("moveTargets = %#v, want 2", moveTargets)
	}
}
