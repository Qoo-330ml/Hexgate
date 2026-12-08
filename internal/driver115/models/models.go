package models

import (
	"encoding/json"
	"net/http"
	"time"

	"gorm.io/gorm"
)

type ResultWithErr interface {
	IsOk() bool
	GetCode() int
	GetMsg() string
}

type IFileListResp interface {
	ResultWithErr
	GetCount() int
	GetLimit() int
	GetOffset() int
	GetFiles() []File
	GetPath() []File
}

type BasicResp struct {
	Code   int    `json:"code"`
	Msg    string `json:"msg"`
	State  bool   `json:"state"`
	ErrNo  int    `json:"errno"`
	ErrMsg string `json:"error_msg"`
}

func (r *BasicResp) IsOk() bool   { return r.State || r.Code == 1 }
func (r *BasicResp) GetCode() int { return r.Code }
func (r *BasicResp) GetMsg() string {
	if r.Msg == "" {
		return r.ErrMsg
	}
	return r.Msg
}

type MkdirsResp struct {
	BasicResp
}

type FileListResp struct {
	BasicResp
	Count  int    `json:"count"`
	Limit  int    `json:"limit"`
	Offset int    `json:"offset"`
	Data   []File `json:"data"`
	Path   []File `json:"path"`
}

type FileListAndroidResp struct {
	BasicResp
	Count  int    `json:"count"`
	Limit  int    `json:"limit"`
	Offset int    `json:"offset"`
	Data   []File `json:"data"`
}

type FileListAndroidRespV1 struct {
	BasicResp
	Count  int    `json:"count"`
	Limit  int    `json:"limit"`
	Offset int    `json:"offset"`
	Data   []File `json:"data"`
}

type FileAndroidInfoResp struct {
	BasicResp
	Data []File `json:"data"`
}

type DownloadDirsResp struct {
	BasicResp
}

type DownloadDirItem struct {
	Name string `json:"name"`
	Pick string `json:"pick"`
}

type ExportDirData struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type ExportDirResponse struct {
	BasicResp
	Data []ExportDirData `json:"data"`
}

type FilePathResp struct {
	BasicResp
	Data []File `json:"data"`
}

type GetFileIDResponse struct {
	BasicResp
	Data string `json:"data"`
}

type ShareSnapResponse struct {
	BasicResp
	Data struct {
		SnapURL  string `json:"snap_url"`
		FileName string `json:"file_name"`
	} `json:"data"`
}

type ShareReceiveResponse struct {
	BasicResp
}

type DownloadInfo struct {
	URL      string      `json:"url"`
	FileName string      `json:"file_name"`
	FileSize int64       `json:"file_size"`
	PickCode string      `json:"pick_code"`
	Header   http.Header `json:"-"`
}

type TransferLog struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	Path      string    `gorm:"index" json:"path"`
	Src       string    `json:"src"`
	Dst       string    `json:"dst"`
	Status    string    `json:"status"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type TransferLogQuery struct {
	Path   string
	Status string
	Page   int
	Limit  int
}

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

type TransferFile struct {
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
	Hash    string    `json:"hash"`
	ID      string    `json:"id"`
}

func (f *TransferFile) GetModTime() int64 { return f.ModTime.Unix() }
func (f *TransferFile) GetPath() string   { return f.Path }
func (f *TransferFile) GetID() string     { return f.ID }
func (f *TransferFile) SetPath(p string)  { f.Path = p }

type Alias struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type OfflineResourceResult struct {
	InfoHash string `json:"info_hash"`
	FileID   string `json:"file_id"`
}

type OfflineTask struct {
	InfoHash   string    `json:"info_hash"`
	Name       string    `json:"name"`
	Size       int64     `json:"size"`
	Status     int       `json:"status"`
	Percent    float64   `json:"percent"`
	URL        string    `json:"url"`
	CreateTime time.Time `json:"create_time"`
}

type File struct {
	ID         string `json:"fid" gorm:"primaryKey;column:fid"`
	CID        string `json:"cid" gorm:"column:cid"`
	Name       string `json:"n" gorm:"column:name"`
	Path       string `json:"-" gorm:"column:path"`
	Size       int64  `json:"s" gorm:"column:size"`
	PickCode   string `json:"pc" gorm:"column:pick_code"`
	Sha1       string `json:"sha" gorm:"column:sha1"`
	IsDirFlag  int    `json:"-" gorm:"column:is_dir"`
	Type       int    `json:"-" gorm:"column:type"`
	ModTime    int64  `json:"-" gorm:"column:mod_time"`
	CreateTime int64  `json:"-" gorm:"column:create_time"`
	ThumbURL   string `json:"-" gorm:"column:thumb_url"`
}

func (File) TableName() string { return "files" }

func (f *File) GetName() string      { return f.Name }
func (f *File) GetPath() string      { return f.Path }
func (f *File) GetSize() int64       { return f.Size }
func (f *File) GetModTime() int64    { return f.ModTime }
func (f *File) GetHash() string      { return f.Sha1 }
func (f *File) GetID() string        { return f.ID }
func (f *File) GetCreateTime() int64 { return f.CreateTime }
func (f *File) IsDir() bool          { return f.IsDirFlag == 1 }
func (f *File) GetPathStr() string   { return f.Path }
func (f *File) Thumb() string        { return f.ThumbURL }

func (f *File) BeforeCreate(tx *gorm.DB) error {
	return nil
}

func (r *FileListResp) GetCount() int    { return r.Count }
func (r *FileListResp) GetLimit() int    { return r.Limit }
func (r *FileListResp) GetOffset() int   { return r.Offset }
func (r *FileListResp) GetFiles() []File { return r.Data }
func (r *FileListResp) GetPath() []File  { return r.Path }

func (r *FileListAndroidResp) GetCount() int    { return r.Count }
func (r *FileListAndroidResp) GetLimit() int    { return r.Limit }
func (r *FileListAndroidResp) GetOffset() int   { return r.Offset }
func (r *FileListAndroidResp) GetFiles() []File { return r.Data }
func (r *FileListAndroidResp) GetPath() []File  { return nil }

func (r *FileListAndroidRespV1) GetCount() int    { return r.Count }
func (r *FileListAndroidRespV1) GetLimit() int    { return r.Limit }
func (r *FileListAndroidRespV1) GetOffset() int   { return r.Offset }
func (r *FileListAndroidRespV1) GetFiles() []File { return r.Data }
func (r *FileListAndroidRespV1) GetPath() []File  { return nil }

type IntOrBool struct {
	Value int
}

func (i *IntOrBool) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case "true":
		i.Value = 1
		return nil
	case "false":
		i.Value = 0
		return nil
	}
	return json.Unmarshal(data, &i.Value)
}

var _ ResultWithErr = (*BasicResp)(nil)
var _ IFileListResp = (*FileListResp)(nil)
var _ IFileListResp = (*FileListAndroidResp)(nil)
var _ IFileListResp = (*FileListAndroidRespV1)(nil)
