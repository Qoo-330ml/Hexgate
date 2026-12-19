package vfs

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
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

// ShouldAbortFallback reports whether an upstream error (rate limit, cooldown, daily budget,
// risk block, auth expiration, cancellation, or timeout) should stop callers from falling back
// to a heavier scan/list operation that would amplify upstream pressure.
func ShouldAbortFallback(err error) bool {
	if err == nil {
		return false
	}
	if vfsplugin.IsRateLimited(err) ||
		vfsplugin.IsRiskBlocked(err) ||
		vfsplugin.IsAuthExpired(err) ||
		vfsplugin.IsCanceled(err) ||
		vfsplugin.IsTimeout(err) {
		return true
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	return strings.Contains(msg, "限流") ||
		strings.Contains(msg, "冷却") ||
		strings.Contains(msg, "风控") ||
		strings.Contains(msg, "访问被阻断") ||
		strings.Contains(msg, "安全威胁") ||
		strings.Contains(msg, "未登录") ||
		strings.Contains(msg, "日配额") ||
		strings.Contains(msg, "每日预算") ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "rate_limited") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "cooldown") ||
		strings.Contains(lower, "daily budget") ||
		strings.Contains(lower, "risk_blocked") ||
		strings.Contains(lower, "risk blocked") ||
		strings.Contains(lower, "http 405") ||
		strings.Contains(lower, "status 405") ||
		strings.Contains(lower, "405 not allowed") ||
		strings.Contains(lower, "http 429") ||
		strings.Contains(lower, "status 429") ||
		strings.Contains(lower, "429 too many")
}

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

// ActionRunner executes plugin-defined custom actions through a VFS driver.
type ActionRunner interface {
	ExecuteAction(ctx context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error)
}

// LongActionRunner executes long-running plugin actions (e.g. local uploads, SHA1, walks) without the 60s metadata timeout.
type LongActionRunner interface {
	ExecuteActionLong(ctx context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error)
}

// TypedActionRunner executes plugin actions and decodes responses directly into caller-supplied typed
// envelopes, avoiding map[string]any allocations and triple JSON encode/decode on large tree exports.
type TypedActionRunner interface {
	ExecuteActionInto(ctx context.Context, actionID string, params map[string]any, out any) error
	ExecuteActionLongInto(ctx context.Context, actionID string, params map[string]any, out any) error
}

// RapidUploadRangeRequiredError indicates a storage plugin requires a byte-range SHA1 challenge.
type RapidUploadRangeRequiredError struct {
	SignKey   string
	SignCheck string
}

func (e *RapidUploadRangeRequiredError) Error() string {
	return fmt.Sprintf("rapid upload requires range signature: %s", e.SignCheck)
}

type backgroundPriorityCtxKey struct{}

// WithBackgroundPriority marks a context as low-priority background work (such as STRM metadata or rapid transfer).
func WithBackgroundPriority(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, backgroundPriorityCtxKey{}, true)
}

// IsBackgroundPriority reports whether ctx carries the low-priority background flag.
func IsBackgroundPriority(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(backgroundPriorityCtxKey{}).(bool)
	return v
}

// CleanPath normalizes a remote path to "/a/b" form, returning "/" for the root.
func CleanPath(raw string) string {
	return vfsplugin.CleanPath(raw)
}

// JoinPath joins a normalized parent path and child name.
func JoinPath(parent, child string) string {
	return vfsplugin.JoinPath(parent, child)
}

// ParentPath returns the clean parent path for a remote path.
func ParentPath(raw string) string {
	return vfsplugin.ParentPath(raw)
}

// ResolveRefAsPath converts either a path or root alias ("0", "") to a normalized slash path.
func ResolveRefAsPath(ref string) string {
	return vfsplugin.ResolveRefAsPath(ref)
}

// ChangeKind classifies an incremental remote filesystem mutation event (e.g., 115 /behavior/detail).
type ChangeKind string

const (
	ChangeAdded      ChangeKind = "added"
	ChangeMoved      ChangeKind = "moved"
	ChangeRemoved    ChangeKind = "removed"
	ChangeDirCreated ChangeKind = "dir_created"
	ChangeRenamed    ChangeKind = "renamed"
)

// Change represents a normalized incremental mutation reported by a storage backend.
type Change struct {
	EventID  int64      `json:"event_id"`
	Kind     ChangeKind `json:"kind"`
	RemoteID string     `json:"remote_id"`
	ParentID string     `json:"parent_id,omitempty"`
	Name     string     `json:"name"`
	PickCode string     `json:"pick_code,omitempty"`
	Sha1     string     `json:"sha1,omitempty"`
	IsDir    bool       `json:"is_dir"`
}

// ChangePage is one incremental poll result advancing Cursor.
type ChangePage struct {
	Cursor    string   `json:"cursor"`
	Changes   []Change `json:"changes"`
	Truncated bool     `json:"truncated"`
}
