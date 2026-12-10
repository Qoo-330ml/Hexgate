package vfsplugin

import "context"

// DownloaderStatusResponse reports downloader connectivity, version, and free space.
type DownloaderStatusResponse struct {
	OK              bool   `json:"ok"`
	Version         string `json:"version,omitempty"`
	FreeSpaceBytes  int64  `json:"free_space_bytes,omitempty"`
	DefaultSavePath string `json:"default_save_path,omitempty"`
	Message         string `json:"message,omitempty"`
}

// DownloaderFile describes one file inside a multi-file torrent task.
type DownloaderFile struct {
	Index    int     `json:"index"`
	Name     string  `json:"name"`
	Size     int64   `json:"size"`
	Progress float64 `json:"progress"`
	Priority int     `json:"priority"`
	Selected bool    `json:"selected"`
}

// DownloaderTask is the normalized torrent task state across qBittorrent / Transmission.
type DownloaderTask struct {
	InfoHash        string           `json:"info_hash"`
	Name            string           `json:"name"`
	RootName        string           `json:"root_name,omitempty"`
	State           string           `json:"state"` // "downloading"|"seeding"|"paused"|"checking"|"queued"|"stalled"|"error"|"completed"|"unknown"
	Progress        float64          `json:"progress"`
	TotalSize       int64            `json:"total_size"`
	DownloadedBytes int64            `json:"downloaded_bytes"`
	DownloadSpeed   int64            `json:"download_speed"`
	UploadSpeed     int64            `json:"upload_speed"`
	Ratio           float64          `json:"ratio"`
	SeedingTimeSec  int64            `json:"seeding_time_sec"`
	SavePath        string           `json:"save_path"`
	ContentPath     string           `json:"content_path,omitempty"`
	Category        string           `json:"category,omitempty"`
	Tags            []string         `json:"tags,omitempty"`
	AddedAt         int64            `json:"added_at,omitempty"`
	CompletedAt     int64            `json:"completed_at,omitempty"`
	ErrorMessage    string           `json:"error_message,omitempty"`
	Files           []DownloaderFile `json:"files,omitempty"`
}

// DownloaderSubmitRequest adds a torrent file or magnet link to a downloader instance.
type DownloaderSubmitRequest struct {
	Kind          string   `json:"kind"` // "torrent" | "magnet"
	PayloadB64    string   `json:"payload_b64,omitempty"`
	Magnet        string   `json:"magnet,omitempty"`
	InfoHash      string   `json:"info_hash,omitempty"`
	SavePath      string   `json:"save_path,omitempty"`
	Category      string   `json:"category,omitempty"`
	Tags          []string `json:"tags,omitempty"`
	Paused        bool     `json:"paused,omitempty"`
	ContentLayout string   `json:"content_layout,omitempty"` // "" | "original" | "no_subfolder"
	AutoTMM       *bool    `json:"auto_tmm,omitempty"`
	UploadLimit   int64    `json:"upload_limit,omitempty"`
	DownloadLimit int64    `json:"download_limit,omitempty"`
}

// DownloaderSubmitResponse reports the submitted torrent info_hash and idempotency status.
type DownloaderSubmitResponse struct {
	InfoHash      string `json:"info_hash"`
	Name          string `json:"name,omitempty"`
	AlreadyExists bool   `json:"already_exists,omitempty"`
}

// DownloaderGetRequest fetches a single task by info_hash.
type DownloaderGetRequest struct {
	InfoHash     string `json:"info_hash"`
	IncludeFiles bool   `json:"include_files,omitempty"`
}

// DownloaderListRequest filters tasks returned by ListTasks.
type DownloaderListRequest struct {
	Tags         []string `json:"tags,omitempty"`
	Category     string   `json:"category,omitempty"`
	Hashes       []string `json:"hashes,omitempty"`
	IncludeFiles bool     `json:"include_files,omitempty"`
}

// DownloaderListResponse wraps tasks returned by ListTasks.
type DownloaderListResponse struct {
	Tasks []DownloaderTask `json:"tasks"`
}

// DownloaderSelectFilesRequest selects the desired file indices on a torrent task.
type DownloaderSelectFilesRequest struct {
	InfoHash        string `json:"info_hash"`
	SelectedIndices []int  `json:"selected_indices"`
}

// DownloaderSelectFilesResponse reports whether file selection changed.
type DownloaderSelectFilesResponse struct {
	OK      bool `json:"ok"`
	Changed bool `json:"changed"`
}

// DownloaderHashRequest targets a single torrent task by info_hash.
type DownloaderHashRequest struct {
	InfoHash string `json:"info_hash"`
}

// DownloaderMoveRequest moves a torrent task to a new save_path.
type DownloaderMoveRequest struct {
	InfoHash string `json:"info_hash"`
	SavePath string `json:"save_path"`
}

// DownloaderDeleteRequest deletes one or more torrent tasks.
type DownloaderDeleteRequest struct {
	Hashes      []string `json:"hashes"`
	DeleteFiles bool     `json:"delete_files,omitempty"`
}

// DownloaderDeleteResponse reports how many tasks were deleted.
type DownloaderDeleteResponse struct {
	Deleted int `json:"deleted"`
}

// DownloaderLimits represents downloader global speed and active queue limits.
type DownloaderLimits struct {
	DownloadBPS        *int64 `json:"download_bps,omitempty"`
	UploadBPS          *int64 `json:"upload_bps,omitempty"`
	AltSpeed           *bool  `json:"alt_speed,omitempty"`
	MaxActiveDownloads *int   `json:"max_active_downloads,omitempty"`
	MaxActiveUploads   *int   `json:"max_active_uploads,omitempty"`
	MaxActiveTorrents  *int   `json:"max_active_torrents,omitempty"`
}

// DownloaderStatusReporter reports downloader version and free disk space.
type DownloaderStatusReporter interface {
	GetDownloaderStatus(ctx context.Context) (*DownloaderStatusResponse, error)
}

// DownloaderSubmitter submits torrents or magnets to a downloader instance.
type DownloaderSubmitter interface {
	SubmitDownload(ctx context.Context, req DownloaderSubmitRequest) (*DownloaderSubmitResponse, error)
}

// DownloaderQuerier inspects one or multiple tasks in a downloader instance.
type DownloaderQuerier interface {
	GetTorrent(ctx context.Context, req DownloaderGetRequest) (*DownloaderTask, error)
	ListTasks(ctx context.Context, req DownloaderListRequest) (*DownloaderListResponse, error)
}

// DownloaderFileSelector supports selective file downloading and resuming.
type DownloaderFileSelector interface {
	SetFileSelection(ctx context.Context, req DownloaderSelectFilesRequest) (*DownloaderSelectFilesResponse, error)
	ResumeTask(ctx context.Context, req DownloaderHashRequest) error
}

// DownloaderRechecker supports triggering a local hash verification on an existing task.
type DownloaderRechecker interface {
	RecheckTask(ctx context.Context, req DownloaderHashRequest) error
}

// DownloaderMover supports relocating an existing torrent task.
type DownloaderMover interface {
	SetLocation(ctx context.Context, req DownloaderMoveRequest) error
}

// DownloaderDeleter supports removing tasks from a downloader instance.
type DownloaderDeleter interface {
	DeleteTasks(ctx context.Context, req DownloaderDeleteRequest) (*DownloaderDeleteResponse, error)
}

// DownloaderLimiter supports reading and updating downloader speed/queue limits.
type DownloaderLimiter interface {
	GetLimits(ctx context.Context) (*DownloaderLimits, error)
	SetLimits(ctx context.Context, req DownloaderLimits) (*DownloaderLimits, error)
}
