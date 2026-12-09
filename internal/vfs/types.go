package vfs

import (
	"context"
	"io"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
)

// Kind identifies a virtual filesystem storage backend.
type Kind string

const (
	Kind115      Kind = "115"
	KindWebDAV   Kind = "webdav"
	KindOpenList Kind = "openlist"
)

// StreamMode controls how redir302 delivers a resolved media stream.
type StreamMode string

const (
	StreamModeRedirect StreamMode = "redirect"
	StreamModeProxy    StreamMode = "proxy"
)

// Entry represents a normalized file or directory across storage backends.
type Entry struct {
	ID         string
	ParentID   string
	Name       string
	Path       string
	Size       int64
	IsDir      bool
	ModTime    int64
	CreateTime int64
	Hash       string
	Ref        string
	ThumbURL   string
}

// StreamResolution describes how a playback or metadata request resolves to a stream URL.
type StreamResolution struct {
	URL      string
	FileName string
	FileSize int64
	Ref      string
	Header   http.Header
	Mode     StreamMode
}

// SpaceInfo reports capacity statistics for a storage backend.
type SpaceInfo struct {
	TotalSize int64
	UsedSize  int64
}

// Driver defines the core storage contract shared by 115, WebDAV, and OpenList.
type Driver interface {
	Kind() Kind
	AccountName() string
	LoginCheck(ctx context.Context) error
	List(ctx context.Context, dirRef string) ([]Entry, error)
	StatByPath(ctx context.Context, cleanPath string) (*Entry, error)
	StatByID(ctx context.Context, id string) (*Entry, error)
	MakeDir(ctx context.Context, parentRef, dirName string) (*Entry, error)
	Move(ctx context.Context, dstDirRef string, refs ...string) error
	Copy(ctx context.Context, dstDirRef string, refs ...string) error
	Rename(ctx context.Context, ref, newName string) error
	Delete(ctx context.Context, refs ...string) error
	ResolveStream(ctx context.Context, ref, userAgent string) (*StreamResolution, error)
}

// TreeExporter is implemented by backends that can enumerate a directory subtree.
type TreeExporter interface {
	ExportTreePaths(ctx context.Context, dirRef string, timeout time.Duration) ([]string, error)
	ExportTreeEntries(ctx context.Context, dirRef, rootPath string, timeout time.Duration) ([]Entry, error)
}

// Searcher is an optional capability for keyword search under a directory.
type Searcher interface {
	Search(ctx context.Context, keyword, dirRef string) ([]Entry, error)
}

// Uploader is an optional capability for streaming uploads into a directory.
type Uploader interface {
	UploadReader(ctx context.Context, dstDirRef, fileName string, fileSize int64, reader io.ReadSeeker) error
}

// SpaceReporter is an optional capability for storage capacity inspection.
type SpaceReporter interface {
	GetSpaceInfo(ctx context.Context) (*SpaceInfo, error)
}

// CDNClientProvider supplies an optional HTTP client used for proxying streams or metadata.
type CDNClientProvider interface {
	CDNClient() *http.Client
}

// CleanPath normalizes a remote path to "/a/b" form, returning "/" for the root.
func CleanPath(raw string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if trimmed == "" || trimmed == "/" || trimmed == "0" {
		return "/"
	}
	cleaned := path.Clean("/" + trimmed)
	if cleaned == "." {
		return "/"
	}
	return cleaned
}

// JoinPath joins a normalized parent path and child name.
func JoinPath(parent, child string) string {
	base := CleanPath(parent)
	part := strings.Trim(strings.TrimSpace(strings.ReplaceAll(child, "\\", "/")), "/")
	if part == "" {
		return base
	}
	if base == "/" {
		return "/" + part
	}
	return base + "/" + part
}

// ParentPath returns the clean parent path for a remote path.
func ParentPath(raw string) string {
	clean := CleanPath(raw)
	if clean == "/" {
		return "/"
	}
	dir := path.Dir(clean)
	if dir == "." {
		return "/"
	}
	return dir
}

// ResolveRefAsPath converts either a path or root alias ("0", "") to a normalized slash path.
func ResolveRefAsPath(ref string) string {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" || trimmed == "0" {
		return "/"
	}
	return CleanPath(trimmed)
}

// FromModelFile converts legacy 115 models.File into a VFS Entry.
func FromModelFile(f *models.File) *Entry {
	if f == nil {
		return nil
	}
	return &Entry{
		ID:         f.ID,
		ParentID:   f.CID,
		Name:       f.Name,
		Path:       f.Path,
		Size:       f.Size,
		IsDir:      f.IsDir(),
		ModTime:    f.ModTime,
		CreateTime: f.CreateTime,
		Hash:       f.Sha1,
		Ref:        f.PickCode,
		ThumbURL:   f.ThumbURL,
	}
}

// ToModelFile adapts a VFS Entry back into models.File for compatibility with existing callers.
func ToModelFile(e *Entry) *models.File {
	if e == nil {
		return nil
	}
	isDirFlag := 0
	if e.IsDir {
		isDirFlag = 1
	}
	return &models.File{
		ID:         e.ID,
		CID:        e.ParentID,
		Name:       e.Name,
		Path:       e.Path,
		Size:       e.Size,
		PickCode:   e.Ref,
		Sha1:       e.Hash,
		IsDirFlag:  isDirFlag,
		ModTime:    e.ModTime,
		CreateTime: e.CreateTime,
		ThumbURL:   e.ThumbURL,
	}
}

// ToModelFiles converts a slice of VFS entries to models.File slices.
func ToModelFiles(entries []Entry) []models.File {
	out := make([]models.File, 0, len(entries))
	for i := range entries {
		if converted := ToModelFile(&entries[i]); converted != nil {
			out = append(out, *converted)
		}
	}
	return out
}

// FromModelFiles converts models.File slices to VFS entries.
func FromModelFiles(files []models.File) []Entry {
	out := make([]Entry, 0, len(files))
	for i := range files {
		if converted := FromModelFile(&files[i]); converted != nil {
			out = append(out, *converted)
		}
	}
	return out
}

// ToModelDownloadInfo adapts StreamResolution to models.DownloadInfo.
func ToModelDownloadInfo(res *StreamResolution) *models.DownloadInfo {
	if res == nil {
		return nil
	}
	return &models.DownloadInfo{
		URL:      res.URL,
		FileName: res.FileName,
		FileSize: res.FileSize,
		PickCode: res.Ref,
		Header:   res.Header,
	}
}
