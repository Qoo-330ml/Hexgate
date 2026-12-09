package vfsplugin

import (
	"fmt"
	"net/http"
)

const (
	// APIVersion identifies the wire contract version between Hexgate core and external VFS plugins.
	APIVersion = "vfs.v1"

	// PluginMagicEnv is injected when core spawns a driver plugin binary.
	PluginMagicEnv   = "HEXGATE_PLUGIN_MAGIC"
	PluginMagicValue = "hexgate.vfs.v1"
)

// Kind identifies a storage driver plugin type (for example "webdav", "openlist", "115").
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

// Capability declares optional or core features supported by a plugin.
type Capability string

const (
	CapVFSRead         Capability = "vfs_read"
	CapVFSWrite        Capability = "vfs_write"
	CapTreeExport      Capability = "tree_export"
	CapSearch          Capability = "search"
	CapUploadStream    Capability = "upload_stream"
	CapSpaceInfo       Capability = "space_info"
	CapStreamResolve   Capability = "stream_resolve"
	CapRapidUpload     Capability = "rapid_upload"
	CapShareTransfer   Capability = "share_transfer"
	CapOfflineDownload Capability = "offline_download"
	CapPlaybackLease   Capability = "playback_lease"
)

// ErrorCode classifies structured RPC errors across plugin boundaries.
type ErrorCode string

const (
	ErrCodeBadRequest  ErrorCode = "bad_request"
	ErrCodeNotFound    ErrorCode = "not_found"
	ErrCodeAuth        ErrorCode = "unauthorized"
	ErrCodeRateLimited ErrorCode = "rate_limited"
	ErrCodeRiskBlocked ErrorCode = "risk_blocked"
	ErrCodeUnsupported ErrorCode = "unsupported"
	ErrCodeInternal    ErrorCode = "internal"
)

// PluginError is a structured error returned over plugin RPC calls.
type PluginError struct {
	Code       ErrorCode `json:"code"`
	Message    string    `json:"message"`
	HTTPStatus int       `json:"-"`
}

func (e *PluginError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// NewError builds a PluginError with HTTP status mapping.
func NewError(code ErrorCode, format string, args ...any) *PluginError {
	status := http.StatusInternalServerError
	switch code {
	case ErrCodeBadRequest:
		status = http.StatusBadRequest
	case ErrCodeNotFound:
		status = http.StatusNotFound
	case ErrCodeAuth:
		status = http.StatusUnauthorized
	case ErrCodeRateLimited:
		status = http.StatusTooManyRequests
	case ErrCodeRiskBlocked:
		status = http.StatusForbidden
	case ErrCodeUnsupported:
		status = http.StatusNotImplemented
	}
	return &PluginError{
		Code:       code,
		Message:    fmt.Sprintf(format, args...),
		HTTPStatus: status,
	}
}

// SchemaField describes one dynamic configuration field for plugin UI rendering.
type SchemaField struct {
	Key         string   `json:"key"`
	Label       string   `json:"label"`
	Type        string   `json:"type"` // "text" | "password" | "url" | "select" | "boolean" | "number"
	Required    bool     `json:"required,omitempty"`
	Placeholder string   `json:"placeholder,omitempty"`
	Default     any      `json:"default,omitempty"`
	Options     []string `json:"options,omitempty"`
	Help        string   `json:"help,omitempty"`
}

// SchemaForm groups dynamic configuration fields exposed by a plugin manifest.
type SchemaForm struct {
	Fields []SchemaField `json:"fields"`
}

// AuthFlowSpec describes an interactive auth wizard (such as QR login or OAuth2).
type AuthFlowSpec struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Kind  string `json:"kind"` // "qrcode" | "oauth" | "form"
}

// ActionSpec describes a custom action supported by a plugin instance.
type ActionSpec struct {
	ID          string     `json:"id"`
	Title       string     `json:"title"`
	Description string     `json:"description,omitempty"`
	InputSchema SchemaForm `json:"input_schema,omitempty"`
}

// Manifest self-describes a driver plugin binary.
type Manifest struct {
	ID           string         `json:"id"`
	DisplayName  string         `json:"display_name"`
	Version      string         `json:"version"`
	APIVersion   string         `json:"api_version"`
	Capabilities []Capability   `json:"capabilities"`
	ConfigSchema SchemaForm     `json:"config_schema,omitempty"`
	AuthFlows    []AuthFlowSpec `json:"auth_flows,omitempty"`
	Actions      []ActionSpec   `json:"actions,omitempty"`
}

// InstanceConfig contains normalized connection settings pushed from Hexgate core.
type InstanceConfig struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Type        string         `json:"type"`
	Enabled     bool           `json:"enabled"`
	BaseURL     string         `json:"base_url,omitempty"`
	RootPath    string         `json:"root_path,omitempty"`
	Username    string         `json:"username,omitempty"`
	Password    string         `json:"password,omitempty"`
	Token       string         `json:"token,omitempty"`
	StreamMode  string         `json:"stream_mode,omitempty"`
	InsecureTLS bool           `json:"insecure_tls,omitempty"`
	Extra       map[string]any `json:"extra,omitempty"`
}

// Entry represents a normalized file or directory across plugins.
type Entry struct {
	ID         string `json:"id"`
	ParentID   string `json:"parent_id,omitempty"`
	Name       string `json:"name"`
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	IsDir      bool   `json:"is_dir"`
	ModTime    int64  `json:"mod_time,omitempty"`
	CreateTime int64  `json:"create_time,omitempty"`
	Hash       string `json:"hash,omitempty"`
	Ref        string `json:"ref,omitempty"`
	ThumbURL   string `json:"thumb_url,omitempty"`
}

// StreamResolution describes a resolved playback URL and delivery mode.
type StreamResolution struct {
	URL         string      `json:"url"`
	FileName    string      `json:"file_name,omitempty"`
	FileSize    int64       `json:"file_size,omitempty"`
	Ref         string      `json:"ref,omitempty"`
	Header      http.Header `json:"header,omitempty"`
	Mode        StreamMode  `json:"mode"`
	InsecureTLS bool        `json:"insecure_tls,omitempty"`
	CacheTTLSec int         `json:"cache_ttl_sec,omitempty"`
	LeaseID     string      `json:"lease_id,omitempty"`
	Account     string      `json:"account,omitempty"`
	Trace       string      `json:"trace,omitempty"`
}

// SpaceInfo reports storage capacity statistics.
type SpaceInfo struct {
	TotalSize int64 `json:"total_size"`
	UsedSize  int64 `json:"used_size"`
}

// HealthResponse reports basic readiness from /v1/health.
type HealthResponse struct {
	Status     string `json:"status"`
	PluginID   string `json:"plugin_id"`
	APIVersion string `json:"api_version"`
	Instances  int    `json:"instances"`
}

type pathRequest struct {
	Path string `json:"path"`
}

type dirRefRequest struct {
	DirRef string `json:"dir_ref"`
}

type makeDirRequest struct {
	ParentRef string `json:"parent_ref"`
	DirName   string `json:"dir_name"`
}

type transferRequest struct {
	DstDirRef string   `json:"dst_dir_ref"`
	Refs      []string `json:"refs"`
}

type renameRequest struct {
	Ref     string `json:"ref"`
	NewName string `json:"new_name"`
}

type deleteRequest struct {
	Refs []string `json:"refs"`
}

type searchRequest struct {
	Keyword string `json:"keyword"`
	DirRef  string `json:"dir_ref"`
}

type resolveStreamRequest struct {
	Ref       string `json:"ref"`
	UserAgent string `json:"user_agent,omitempty"`
	ClientIP  string `json:"client_ip,omitempty"`
}

type exportTreeRequest struct {
	DirRef    string `json:"dir_ref"`
	RootPath  string `json:"root_path,omitempty"`
	TimeoutMs int64  `json:"timeout_ms,omitempty"`
}

type entriesResponse struct {
	Entries []Entry `json:"entries"`
}

type entryResponse struct {
	Entry *Entry `json:"entry"`
}

type exportTreeFrame struct {
	Entry *Entry       `json:"entry,omitempty"`
	Error *PluginError `json:"error,omitempty"`
}

type errorEnvelope struct {
	Error PluginError `json:"error"`
}
