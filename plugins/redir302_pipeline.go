package plugins

import (
	"context"
)

// playbackInfoDirectURLPipeline 表示与 Emby PlaybackInfo 请求并行进行的一次取链。
// source 是投机取链依据；只有上游响应再次返回同一 source 时才允许使用结果。
type playbackInfoDirectURLPipeline struct {
	source  string
	results <-chan playbackInfoDirectURLResult
	cancel  context.CancelFunc
}

type playbackInfoDirectURLResult struct {
	url      string
	fileName string
	trace    string
}

// cachedPlaybackInfoSource 只读内存中的已确认映射，不为投机取链增加 Emby/DB 查询。
func (r *Redir302) cachedPlaybackInfoSource(itemID string) string {
	if source := r.lookupFreshEmbySource(itemID); source != "" {
		return source
	}
	if cached, ok := r.embyPathCache.Load("emby:" + itemID); ok {
		source, _ := cached.(string)
		return source
	}
	return ""
}

func (r *Redir302) startPlaybackInfoDirectURLPipeline(ctx context.Context, source string, selected *driverEntry, clientIP, userAgent string, personalGuest *guestEntry) *playbackInfoDirectURLPipeline {
	pipelineCtx, cancel := context.WithCancel(ctx)
	results := make(chan playbackInfoDirectURLResult, 1)
	go func() {
		directURL, fileName, trace := r.resolvePlaybackInfoDirectURL(
			pipelineCtx, source, selected, clientIP, userAgent, personalGuest, false,
		)
		results <- playbackInfoDirectURLResult{url: directURL, fileName: fileName, trace: trace}
	}()
	return &playbackInfoDirectURLPipeline{source: source, results: results, cancel: cancel}
}

func (p *playbackInfoDirectURLPipeline) wait(ctx context.Context) playbackInfoDirectURLResult {
	if p == nil {
		return playbackInfoDirectURLResult{}
	}
	select {
	case result := <-p.results:
		return result
	case <-ctx.Done():
		return playbackInfoDirectURLResult{trace: "canceled"}
	}
}
