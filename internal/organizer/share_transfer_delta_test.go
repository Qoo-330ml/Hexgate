package organizer

import "testing"

func TestExtractShareTransferFilesUsesTopLevelNames(t *testing.T) {
	mediaExts := map[string]bool{".mkv": true, ".mp4": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"ShareA/S01E01.mkv",
		"ShareA/Sub/S01E02.mp4",
		"ShareA/readme.txt",
		"Other/S01E03.mkv",
	}, mediaExts)

	got := extractShareTransferFiles(root, []string{"ShareA"}, mediaExts)
	want := []string{
		"video/待整理/ShareA/S01E01.mkv",
		"video/待整理/ShareA/Sub/S01E02.mp4",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i].Path != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	if got[0].Name != "S01E01.mkv" || got[1].Name != "S01E02.mp4" {
		t.Fatalf("unexpected original names: %v", got)
	}
}

func TestPruneTreePathsRemovesSkippedFilesAndEmptyDirs(t *testing.T) {
	mediaExts := map[string]bool{".mkv": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"ShareA/S01E01.mkv",
		"ShareA/S01E02.mkv",
	}, mediaExts)

	skipped := pruneTreePaths(root, map[string]bool{
		"video/待整理/ShareA/S01E01.mkv": true,
	})
	if skipped != 1 {
		t.Fatalf("skipped=%d, want 1", skipped)
	}
	files := extractShareTransferFiles(root, []string{"ShareA"}, mediaExts)
	if len(files) != 1 || files[0].Path != "video/待整理/ShareA/S01E02.mkv" {
		t.Fatalf("remaining files=%v", files)
	}
}

func TestRetainShareTransferTopLevelRemovesOtherSnapshots(t *testing.T) {
	mediaExts := map[string]bool{".mkv": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"ShareA/S01E01.mkv",
		"ShareB/S01E01.mkv",
	}, mediaExts)

	if kept := retainShareTransferTopLevel(root, []string{"ShareA"}); kept != 1 {
		t.Fatalf("kept=%d, want 1", kept)
	}
	files := extractShareTransferFiles(root, []string{"ShareA", "ShareB"}, mediaExts)
	if len(files) != 1 || files[0].Path != "video/待整理/ShareA/S01E01.mkv" {
		t.Fatalf("remaining files=%v", files)
	}
}

func TestLockedSnapshotValidationIgnoresOtherTopLevelResources(t *testing.T) {
	mediaExts := map[string]bool{".mkv": true}
	root := buildTreeFromPaths("video/待整理", []string{
		"Subscribed/Expected.Show.S01E01.mkv",
		"Unrelated/Upon.Entry.2023.mkv",
	}, mediaExts)
	if kept := retainShareTransferTopLevel(root, []string{"Subscribed"}); kept != 1 {
		t.Fatalf("kept=%d, want 1", kept)
	}
	if err := validateLockedPlanTree(root, mediaExts, MediaContext{
		Mode:           MediaIdentityLocked,
		Origin:         MediaOriginSubscription,
		MediaType:      "tv",
		TMDBID:         20,
		CanonicalTitle: "订阅剧名",
	}); err != nil {
		t.Fatalf("isolated locked snapshot was rejected because of another resource: %v", err)
	}
}
