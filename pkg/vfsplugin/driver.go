package vfsplugin

import (
	"context"
	"io"
	"time"
)

// Plugin represents a netdisk driver binary capable of managing multiple instances.
type Plugin interface {
	Manifest() Manifest
	BuildInstance(ctx context.Context, cfg InstanceConfig) (Instance, error)
}

// Instance represents a configured account or mount handled by a plugin.
type Instance interface {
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

// TreeExporter is an optional capability for enumerating subtrees.
type TreeExporter interface {
	ExportTreeEntries(ctx context.Context, dirRef, rootPath string, timeout time.Duration) ([]Entry, error)
}

// Searcher is an optional capability for keyword search.
type Searcher interface {
	Search(ctx context.Context, keyword, dirRef string) ([]Entry, error)
}

// Uploader is an optional capability for streaming uploads over HTTP PUT bodies.
type Uploader interface {
	UploadStream(ctx context.Context, dstDirRef, fileName string, fileSize int64, reader io.Reader) error
}

// SpaceReporter is an optional capability for reporting used and total capacity.
type SpaceReporter interface {
	GetSpaceInfo(ctx context.Context) (*SpaceInfo, error)
}

// ActionExecutor is an optional capability for instances that support Manifest-declared custom actions.
type ActionExecutor interface {
	ExecuteAction(ctx context.Context, actionID string, params map[string]any) (*ActionResponse, error)
}

// PluginActionExecutor is an optional capability for plugin-wide actions that do not target a single instance.
type PluginActionExecutor interface {
	ExecutePluginAction(ctx context.Context, actionID string, params map[string]any) (*ActionResponse, error)
}

// AuthFlowProvider is an optional capability implemented by plugins that support interactive sign-in flows.
type AuthFlowProvider interface {
	StartAuthFlow(ctx context.Context, flowID string, params map[string]any) (*AuthStartResponse, error)
	PollAuthFlow(ctx context.Context, flowID, sessionID string) (*AuthStatusResponse, error)
}

// StreamResolverWithContext is an optional capability for instances that consume full anonymous playback context.
type StreamResolverWithContext interface {
	ResolveStreamWithContext(ctx context.Context, req StreamRequest) (*StreamResolution, error)
}

// StreamPoolPlugin is an optional capability for plugins managing an internal account pool for stream resolution.
type StreamPoolPlugin interface {
	SyncStreamPool(ctx context.Context, cfg StreamPoolConfig) error
	ResolvePoolStream(ctx context.Context, req StreamRequest) (*StreamResolution, error)
	InvalidateStreamCache(ctx context.Context, req StreamInvalidateRequest) (*StreamInvalidateResponse, error)
	TouchStreamLease(ctx context.Context, req StreamLeaseRequest) (*StreamLeaseResponse, error)
}

// FormOptionsProvider is an optional capability implemented by plugins that resolve dynamic
// options for select/multiselect fields declared in SettingsSchema.
type FormOptionsProvider interface {
	GetFormOptions(ctx context.Context, req FormOptionsRequest) (*FormOptionsResponse, error)
}

// UIAssetProvider is an optional capability implemented by plugins that embed or serve
// static UI assets for Hexgate's sandboxed plugin iframe.
type UIAssetProvider interface {
	ReadUIAsset(ctx context.Context, assetPath string) (*UIAsset, error)
}
