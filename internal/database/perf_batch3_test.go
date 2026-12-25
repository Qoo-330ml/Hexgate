package database

import (
	"path/filepath"
	"testing"

	"go.uber.org/zap"
)

func TestHexPoolListEnabledPublishedByPathsOrSHA1s(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "hexpool-lookup.db")
	st, err := InitStore(Config{DBPath: dbPath}, zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	defer st.Close()

	rows := []HexPoolPublishedFile{
		{DriverName: "115-main", SHA1: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", FilePath: "/video/a.mkv", FileName: "a.mkv", Enabled: true},
		{DriverName: "115-main", SHA1: "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB", FilePath: "video/b.mkv", FileName: "b.mkv", Enabled: true},
		{DriverName: "115-main", SHA1: "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC", FilePath: "/video/c.mkv", FileName: "c.mkv", Enabled: false},
		{DriverName: "115-other", SHA1: "DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD", FilePath: "/video/a.mkv", FileName: "a.mkv", Enabled: true},
		{DriverName: "115-main", SHA1: "EEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEE", FilePath: "/video/untouched.mkv", FileName: "untouched.mkv", Enabled: true},
	}
	for i := range rows {
		if err := st.DB.Create(&rows[i]).Error; err != nil {
			t.Fatalf("seed row %d: %v", i, err)
		}
	}

	got, err := st.HexPool.ListEnabledPublishedByPathsOrSHA1s(
		st.DB,
		"115-main",
		[]string{"/video/a.mkv", "/video/b.mkv"},
		[]string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
	)
	if err != nil {
		t.Fatalf("ListEnabledPublishedByPathsOrSHA1s failed: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 deduplicated matching enabled rows, got %d: %+v", len(got), got)
	}
	seen := make(map[string]bool)
	for _, r := range got {
		seen[r.SHA1] = true
		if r.DriverName != "115-main" || !r.Enabled {
			t.Fatalf("unexpected row returned: %+v", r)
		}
	}
	if !seen["AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"] || !seen["BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"] {
		t.Fatalf("missing expected rows in result: %+v", seen)
	}
}

func TestOrganizerRecordStoreListSuccessfulPathsByTask(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "org-paths.db")
	st, err := InitStore(Config{DBPath: dbPath}, zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	defer st.Close()

	seed := []OrganizerRecord{
		{TaskIndex: 2, Status: "success", OriginalPath: "/src/a.mkv", TargetPath: "/dst/a.mkv", Message: ""},
		{TaskIndex: 2, Status: "success", OriginalPath: "/src/dry.mkv", TargetPath: "/dst/dry.mkv", Message: "dry-run"},
		{TaskIndex: 2, Status: "failed", OriginalPath: "/src/fail.mkv", TargetPath: "/dst/fail.mkv", Message: "err"},
		{TaskIndex: 3, Status: "success", OriginalPath: "/src/other.mkv", TargetPath: "/dst/other.mkv", Message: ""},
	}
	for i := range seed {
		if err := st.DB.Create(&seed[i]).Error; err != nil {
			t.Fatalf("seed organizer record %d: %v", i, err)
		}
	}

	got, err := st.ListSuccessfulOrganizerPathsByTask(2)
	if err != nil {
		t.Fatalf("ListSuccessfulOrganizerPathsByTask failed: %v", err)
	}
	if len(got) != 1 || got[0].OriginalPath != "/src/a.mkv" || got[0].TargetPath != "/dst/a.mkv" {
		t.Fatalf("unexpected paths: %+v", got)
	}
}
