package vfs

import (
	"net/http"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

// File represents a normalized remote file or directory descriptor used by
// organizer, STRM generator, uploader, and file manager workflows.
type File struct {
	ID         string `json:"fid"`
	CID        string `json:"cid"`
	Name       string `json:"n"`
	Path       string `json:"-"`
	Size       int64  `json:"s"`
	PickCode   string `json:"pc"`
	Sha1       string `json:"sha"`
	IsDirFlag  int    `json:"-"`
	Type       int    `json:"-"`
	ModTime    int64  `json:"-"`
	CreateTime int64  `json:"-"`
	ThumbURL   string `json:"-"`
}

// IsDir reports whether the remote item represents a directory.
func (f *File) IsDir() bool {
	return f != nil && f.IsDirFlag == 1
}

// DownloadInfo describes a resolved download target and optional request headers.
type DownloadInfo struct {
	URL      string      `json:"url"`
	FileName string      `json:"file_name"`
	FileSize int64       `json:"file_size"`
	PickCode string      `json:"pick_code"`
	Header   http.Header `json:"-"`
}

// UploadResult describes the outcome of uploading or rapid-uploading a local file.
type UploadResult struct {
	Success  bool   `json:"success"`
	Msg      string `json:"msg"`
	Path     string `json:"path,omitempty"`
	PickCode string `json:"pick_code,omitempty"`
	FileID   string `json:"file_id,omitempty"`
	FileName string `json:"file_name,omitempty"`
	FileSize int64  `json:"file_size,omitempty"`
	Sha1     string `json:"sha1,omitempty"`
	IsRapid  bool   `json:"is_rapid,omitempty"`
}

// SignInResult reports daily check-in execution status returned by a storage plugin.
type SignInResult struct {
	Success bool   `json:"success"`
	Points  int    `json:"points"`
	Msg     string `json:"msg"`
}

// EntryToFile converts a VFS Entry into a storage-neutral File descriptor.
func EntryToFile(e *Entry) *File {
	if e == nil {
		return nil
	}
	isDirFlag := 0
	if e.IsDir {
		isDirFlag = 1
	}
	return &File{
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

// EntriesToFiles converts a slice of VFS Entries into File descriptors.
func EntriesToFiles(entries []Entry) []File {
	out := make([]File, 0, len(entries))
	for i := range entries {
		if converted := EntryToFile(&entries[i]); converted != nil {
			out = append(out, *converted)
		}
	}
	return out
}

// PluginEntryToFile converts a wire vfsplugin.Entry into a File descriptor.
func PluginEntryToFile(e *vfsplugin.Entry) *File {
	if e == nil {
		return nil
	}
	isDirFlag := 0
	if e.IsDir {
		isDirFlag = 1
	}
	return &File{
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

// StreamResolutionToDownloadInfo converts a resolved stream response into DownloadInfo.
func StreamResolutionToDownloadInfo(res *StreamResolution) *DownloadInfo {
	if res == nil {
		return nil
	}
	return &DownloadInfo{
		URL:      res.URL,
		FileName: res.FileName,
		FileSize: res.FileSize,
		PickCode: res.Ref,
		Header:   res.Header,
	}
}
