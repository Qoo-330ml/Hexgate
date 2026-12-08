package driver115

import "testing"

func TestNormalizeExportDirPath(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		rootPath string
		rootName string
		want     string
	}{
		{
			name:     "already full path",
			path:     "video/每日更新/movie/a.mkv",
			rootPath: "video/每日更新/movie",
			rootName: "movie",
			want:     "video/每日更新/movie/a.mkv",
		},
		{
			name:     "export starts at root folder name",
			path:     "movie/a.mkv",
			rootPath: "video/每日更新/movie",
			rootName: "movie",
			want:     "video/每日更新/movie/a.mkv",
		},
		{
			name:     "export is relative below root",
			path:     "a.mkv",
			rootPath: "video/每日更新/movie",
			rootName: "movie",
			want:     "video/每日更新/movie/a.mkv",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeExportDirPath(tt.path, tt.rootPath, tt.rootName); got != tt.want {
				t.Fatalf("normalizeExportDirPath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPickCodeToID(t *testing.T) {
	got, err := pickCodeToID("fdj4gtgvtd5p8q5y6u")
	if err != nil {
		t.Fatalf("pickCodeToID returned error: %v", err)
	}
	const want int64 = 2580587204111760961
	if got != want {
		t.Fatalf("pickCodeToID() = %d, want %d", got, want)
	}
}

func TestNeedsDownloadDirFileInfo(t *testing.T) {
	file := downloadDirFile{ID: "1", Name: "poster.jpg"}
	if needsDownloadDirFileInfo(file, false) {
		t.Fatal("STRM lightweight export should not fetch file info only to fill SHA1")
	}
	if !needsDownloadDirFileInfo(file, true) {
		t.Fatal("full export should fetch missing SHA1")
	}
	if !needsDownloadDirFileInfo(downloadDirFile{ID: "1"}, false) {
		t.Fatal("lightweight export should still fetch a missing file name")
	}
}
