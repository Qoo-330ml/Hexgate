package vfs

import (
	"net/http"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
)

func TestVFSPathHelpersAndModelConversions(t *testing.T) {
	if got := CleanPath(` \video\\movies\ `); got != "/video/movies" {
		t.Fatalf("CleanPath = %q", got)
	}
	if got := CleanPath("0"); got != "/" {
		t.Fatalf("CleanPath(0) = %q", got)
	}
	if got := JoinPath("/Media", "/Shows/S01"); got != "/Media/Shows/S01" {
		t.Fatalf("JoinPath = %q", got)
	}
	if got := ParentPath("/Media/Shows/S01"); got != "/Media/Shows" {
		t.Fatalf("ParentPath = %q", got)
	}
	if got := ResolveRefAsPath("0"); got != "/" {
		t.Fatalf("ResolveRefAsPath(0) = %q", got)
	}

	mf := &models.File{
		ID:        "f1",
		CID:       "d1",
		Name:      "Movie.mkv",
		Path:      "/Movies/Movie.mkv",
		Size:      2048,
		PickCode:  "pc1",
		Sha1:      "abc",
		IsDirFlag: 0,
		ModTime:   123,
	}
	entry := FromModelFile(mf)
	if entry == nil || entry.IsDir || entry.Ref != "pc1" || entry.Hash != "abc" {
		t.Fatalf("unexpected FromModelFile: %+v", entry)
	}
	back := ToModelFile(entry)
	if back == nil || back.ID != "f1" || back.PickCode != "pc1" || back.IsDir() {
		t.Fatalf("unexpected ToModelFile: %+v", back)
	}

	dl := ToModelDownloadInfo(&StreamResolution{
		URL:      "https://cdn.example.com/1.mkv",
		FileName: "Movie.mkv",
		FileSize: 2048,
		Ref:      "/Movies/Movie.mkv",
		Header:   http.Header{"User-Agent": []string{"Infuse"}},
	})
	if dl == nil || dl.URL != "https://cdn.example.com/1.mkv" || dl.Header.Get("User-Agent") != "Infuse" {
		t.Fatalf("unexpected ToModelDownloadInfo: %+v", dl)
	}
}
