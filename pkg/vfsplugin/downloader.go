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

// DownloaderTracker describes one tracker entry reported by a torrent task.
type DownloaderTracker struct {
	URL        string `json:"url"`
	Status     string `json:"status,omitempty"`
	NumPeers   int    `json:"num_peers,omitempty"`
	NumSeeds   int    `json:"num_seeds,omitempty"`
	NumLeeches int    `json:"num_leeches,omitempty"`
	Message    string `json:"message,omitempty"`
}

// DownloaderPeer describes one connected peer reported by a torrent task.
type DownloaderPeer struct {
	IP            string  `json:"ip"`
	Port          int     `json:"port,omitempty"`
	Client        string  `json:"client,omitempty"`
	Country       string  `json:"country,omitempty"`
	CountryCode   string  `json:"country_code,omitempty"`
	Progress      float64 `json:"progress"`
	DownloadSpeed int64   `json:"download_speed"`
	UploadSpeed   int64   `json:"upload_speed"`
	Downloaded    int64   `json:"downloaded,omitempty"`
	Uploaded      int64   `json:"uploaded,omitempty"`
	Flags         string  `json:"flags,omitempty"`
	Connection    string  `json:"connection,omitempty"`
}

// DownloaderTask is the normalized torrent task state across qBittorrent / Transmission.
type DownloaderTask struct {
	InfoHash            string              `json:"info_hash"`
	Name                string              `json:"name"`
	RootName            string              `json:"root_name,omitempty"`
	State               string              `json:"state"` // "downloading"|"seeding"|"paused"|"checking"|"queued"|"stalled"|"error"|"completed"|"unknown"
	Progress            float64             `json:"progress"`
	TotalSize           int64               `json:"total_size"`
	DownloadedBytes     int64               `json:"downloaded_bytes"`
	UploadedBytes       int64               `json:"uploaded_bytes,omitempty"`
	DownloadSpeed       int64               `json:"download_speed"`
	UploadSpeed         int64               `json:"upload_speed"`
	ETA                 int64               `json:"eta,omitempty"`
	NumSeeds            int                 `json:"num_seeds,omitempty"`
	NumLeechs           int                 `json:"num_leechs,omitempty"`
	Ratio               float64             `json:"ratio"`
	SeedingTimeSec      int64               `json:"seeding_time_sec"`
	SavePath            string              `json:"save_path"`
	ContentPath         string              `json:"content_path,omitempty"`
	Category            string              `json:"category,omitempty"`
	Tags                []string            `json:"tags,omitempty"`
	Tracker             string              `json:"tracker,omitempty"`
	DownloadLimit       int64               `json:"download_limit,omitempty"`
	UploadLimit         int64               `json:"upload_limit,omitempty"`
	QueuePosition       int                 `json:"queue_position,omitempty"`
	ForceStart          bool                `json:"force_start,omitempty"`
	SequentialDownload  bool                `json:"sequential_download,omitempty"`
	FirstLastPiecePrio  bool                `json:"first_last_piece_prio,omitempty"`
	SuperSeeding        bool                `json:"super_seeding,omitempty"`
	AutoTMM             bool                `json:"auto_tmm,omitempty"`
	RatioLimit          *float64            `json:"ratio_limit,omitempty"`
	SeedingTimeLimitMin *int64              `json:"seeding_time_limit_min,omitempty"`
	AddedAt             int64               `json:"added_at,omitempty"`
	CompletedAt         int64               `json:"completed_at,omitempty"`
	ErrorMessage        string              `json:"error_message,omitempty"`
	Files               []DownloaderFile    `json:"files,omitempty"`
	Trackers            []DownloaderTracker `json:"trackers,omitempty"`
	Peers               []DownloaderPeer    `json:"peers,omitempty"`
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
	InfoHash        string `json:"info_hash"`
	IncludeFiles    bool   `json:"include_files,omitempty"`
	IncludeTrackers bool   `json:"include_trackers,omitempty"`
	IncludePeers    bool   `json:"include_peers,omitempty"`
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

// DownloaderHashesRequest targets one or more torrent tasks by info_hash.
type DownloaderHashesRequest struct {
	Hashes []string `json:"hashes"`
}

// DownloaderSetCategoryRequest updates the category of one or more torrent tasks.
type DownloaderSetCategoryRequest struct {
	Hashes   []string `json:"hashes"`
	Category string   `json:"category"`
}

// DownloaderTagsRequest updates tags on one or more torrent tasks.
type DownloaderTagsRequest struct {
	Hashes []string `json:"hashes"`
	Tags   []string `json:"tags"`
	Mode   string   `json:"mode,omitempty"` // "add" | "remove" | "set"
}

// DownloaderTaskLimitsRequest updates per-torrent speed limits (0 = unlimited).
type DownloaderTaskLimitsRequest struct {
	Hashes      []string `json:"hashes"`
	DownloadBPS *int64   `json:"download_bps,omitempty"`
	UploadBPS   *int64   `json:"upload_bps,omitempty"`
}

// DownloaderTaskOptionsRequest updates per-torrent strategy switches.
type DownloaderTaskOptionsRequest struct {
	Hashes             []string `json:"hashes"`
	ForceStart         *bool    `json:"force_start,omitempty"`
	SequentialDownload *bool    `json:"sequential_download,omitempty"`
	FirstLastPiecePrio *bool    `json:"first_last_piece_prio,omitempty"`
	SuperSeeding       *bool    `json:"super_seeding,omitempty"`
	AutoTMM            *bool    `json:"auto_tmm,omitempty"`
}

// DownloaderQueueRequest adjusts queue priority/order of one or more tasks.
type DownloaderQueueRequest struct {
	Hashes []string `json:"hashes"`
	Action string   `json:"action"` // "top" | "up" | "down" | "bottom"
}

// DownloaderShareLimitsRequest updates per-torrent share ratio and seeding time limits.
// Convention: -2 = use global setting, -1 = unlimited, >= 0 = custom value.
type DownloaderShareLimitsRequest struct {
	Hashes              []string `json:"hashes"`
	RatioLimit          *float64 `json:"ratio_limit,omitempty"`
	SeedingTimeLimitMin *int64   `json:"seeding_time_limit_min,omitempty"`
}

// DownloaderTrackersRequest adds, removes, or edits trackers on a single torrent task.
type DownloaderTrackersRequest struct {
	InfoHash string   `json:"info_hash"`
	Action   string   `json:"action"` // "add" | "remove" | "edit"
	URLs     []string `json:"urls,omitempty"`
	OldURL   string   `json:"old_url,omitempty"`
	NewURL   string   `json:"new_url,omitempty"`
}

// DownloaderReplaceTrackerRequest replaces a substring across tracker URLs on selected or all tasks.
type DownloaderReplaceTrackerRequest struct {
	Hashes  []string `json:"hashes,omitempty"`
	Find    string   `json:"find"`
	Replace string   `json:"replace"`
}

// DownloaderReplaceTrackerResponse reports the outcome of a batch tracker URL replacement.
type DownloaderReplaceTrackerResponse struct {
	MatchedTasks  int `json:"matched_tasks"`
	UpdatedTracks int `json:"updated_tracks"`
	SkippedTasks  int `json:"skipped_tasks,omitempty"`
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

// DownloaderPauser supports pausing and batch-resuming torrent tasks.
type DownloaderPauser interface {
	PauseTasks(ctx context.Context, req DownloaderHashesRequest) error
	ResumeTasks(ctx context.Context, req DownloaderHashesRequest) error
}

// DownloaderReannouncer supports triggering tracker reannounce on torrent tasks.
type DownloaderReannouncer interface {
	ReannounceTasks(ctx context.Context, req DownloaderHashesRequest) error
}

// DownloaderOrganizer supports updating categories and tags on torrent tasks.
type DownloaderOrganizer interface {
	SetCategory(ctx context.Context, req DownloaderSetCategoryRequest) error
	UpdateTags(ctx context.Context, req DownloaderTagsRequest) error
}

// DownloaderTaskLimiter supports updating per-torrent download/upload speed limits.
type DownloaderTaskLimiter interface {
	SetTaskLimits(ctx context.Context, req DownloaderTaskLimitsRequest) error
}

// DownloaderOptionSetter supports toggling per-torrent download strategies and adjusting queue order.
type DownloaderOptionSetter interface {
	SetTaskOptions(ctx context.Context, req DownloaderTaskOptionsRequest) error
	SetQueuePosition(ctx context.Context, req DownloaderQueueRequest) error
}

// DownloaderShareLimiter supports updating per-torrent share ratio and seeding time limits.
type DownloaderShareLimiter interface {
	SetShareLimits(ctx context.Context, req DownloaderShareLimitsRequest) error
}

// DownloaderTrackerManager supports adding, editing, removing, and batch-replacing trackers.
type DownloaderTrackerManager interface {
	ManageTrackers(ctx context.Context, req DownloaderTrackersRequest) error
	ReplaceTrackers(ctx context.Context, req DownloaderReplaceTrackerRequest) (*DownloaderReplaceTrackerResponse, error)
}
