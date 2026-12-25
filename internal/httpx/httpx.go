// Package httpx 提供进程内共享的 http.Client 与有上限的响应体读取工具。
//
// 目的：避免直接使用 http.DefaultClient（无任何超时）导致上游卡住时 goroutine 长期挂起，
// 以及避免 io.ReadAll(resp.Body) 在异常响应下把内存吃光。
package httpx

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

const (
	// MaxResponseBytes 是普通 API/JSON 响应体的默认读取上限（32MiB）。
	MaxResponseBytes int64 = 32 << 20

	// MaxFileDownloadBytes 是整文件下载（如 115 目录树导出文件）的读取上限（256MiB）。
	// 这类调用需要整份内容驻留内存，因此上限远大于 API 响应，但仍必须有界。
	MaxFileDownloadBytes int64 = 256 << 20

	// DefaultTimeout 是共享 client 的默认整体超时。
	DefaultTimeout = 60 * time.Second

	// responseHeaderTimeout 是等待响应头的上限，用于兜底上游只接受连接却不回包的情况。
	responseHeaderTimeout = 30 * time.Second

	// maxIdleConnsPerHost 是按 host 复用的空闲连接数，避免高并发下频繁重建连接。
	maxIdleConnsPerHost = 32

	// idleConnTimeout 是空闲连接保持时间。
	idleConnTimeout = 90 * time.Second

	// tlsHandshakeTimeout 是 TLS 握手超时。
	tlsHandshakeTimeout = 10 * time.Second
)

// ErrBodyTooLarge 表示响应体超过允许读取的上限，可用 errors.Is 判断。
var ErrBodyTooLarge = errors.New("httpx: response body exceeds size limit")

var (
	// sharedTransport 是两个 client 共用的连接池。
	sharedTransport = &dynamicTransport{}
	// defaultClient 用于普通请求（有 60s 整体超时）。
	defaultClient = newClient(sharedTransport, DefaultTimeout)
	// streamingClient 用于下载/上传/大文件流式传输（不设整体超时）。
	streamingClient = newClient(sharedTransport, 0)
)

// Default 返回共享的普通请求 client，带 60s 整体超时。
func Default() *http.Client { return defaultClient }

// Transport 返回进程内共享且调优过连接池/超时参数的 RoundTripper。
func Transport() http.RoundTripper { return sharedTransport }

// NewClient 基于共享连接池构造自定义整体超时的 *http.Client（timeout<=0 表示不设整体超时）。
func NewClient(timeout time.Duration) *http.Client {
	return newClient(sharedTransport, timeout)
}

// Streaming 返回共享的流式传输 client：不设整体超时，只有 ResponseHeaderTimeout(30s)
// 兜底「连上了但迟迟不回响应头」的情况。响应体传输阶段不会被整体超时打断，
// 因此调用方必须为请求设置带 deadline 的 ctx（http.NewRequestWithContext），
// 否则 response body 的读取可能无限期挂住。
func Streaming() *http.Client { return streamingClient }

// transportCache 缓存「基于某个 *http.Transport 调优后的克隆」，便于用 atomic.Pointer 整体替换。
type transportCache struct {
	base *http.Transport
	rt   *http.Transport
}

// dynamicTransport 在请求时按当前 http.DefaultTransport 选出调优后的 Transport。
//
// 之所以按请求解析 http.DefaultTransport 而不是在 init 时固定克隆：
//   - 生产环境需要把连接池/超时参数应用在克隆出的 Transport 上；
//   - 既有测试通过替换 http.DefaultTransport 注入假 RoundTripper，而 http.DefaultClient
//     （Transport 为 nil）本来就是在请求时读取该变量，保持同样的解析时机才能让这些测试继续生效。
//
// 生产环境 http.DefaultTransport 不会被替换，因此热路径只是一次 atomic 指针比较后命中缓存。
type dynamicTransport struct {
	cache atomic.Pointer[transportCache]
}

func (d *dynamicTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return d.current().RoundTrip(req)
}

// CloseIdleConnections 关闭当前 Transport 的空闲连接（供 http.Client.CloseIdleConnections 调用）。
func (d *dynamicTransport) CloseIdleConnections() {
	if cached := d.cache.Load(); cached != nil {
		cached.rt.CloseIdleConnections()
	}
}

// current 返回当前应使用的 RoundTripper。
func (d *dynamicTransport) current() http.RoundTripper {
	base := http.DefaultTransport
	transport, ok := base.(*http.Transport)
	if !ok {
		// 非 *http.Transport 的注入（如测试里的假 RoundTripper）：直接透传，不做参数调优也无需缓存。
		return base
	}
	if cached := d.cache.Load(); cached != nil && cached.base == transport {
		return cached.rt
	}
	tuned := tuneTransport(transport)
	next := &transportCache{base: transport, rt: tuned}
	for {
		cached := d.cache.Load()
		if cached != nil && cached.base == transport {
			// 并发下已被其他 goroutine 装好，丢弃自己这份克隆。
			tuned.CloseIdleConnections()
			return cached.rt
		}
		if d.cache.CompareAndSwap(cached, next) {
			if cached != nil {
				cached.rt.CloseIdleConnections()
			}
			return tuned
		}
	}
}

// tuneTransport 克隆 *http.Transport 并调整连接池与超时参数。
func tuneTransport(base *http.Transport) *http.Transport {
	cloned := base.Clone()
	cloned.MaxIdleConnsPerHost = maxIdleConnsPerHost
	cloned.IdleConnTimeout = idleConnTimeout
	cloned.TLSHandshakeTimeout = tlsHandshakeTimeout
	cloned.ResponseHeaderTimeout = responseHeaderTimeout
	return cloned
}

// newClient 基于给定 Transport 构造 client，timeout<=0 表示不设整体超时。
func newClient(transport http.RoundTripper, timeout time.Duration) *http.Client {
	client := &http.Client{Transport: transport}
	if timeout > 0 {
		client.Timeout = timeout
	}
	return client
}

// ReadAllLimited 读取 r 的全部内容，最多 max 字节。
// max<=0 时使用 MaxResponseBytes。超过上限时返回包装了 ErrBodyTooLarge 的错误且不返回数据，
// 其余读取错误原样返回。
func ReadAllLimited(r io.Reader, max int64) ([]byte, error) {
	if r == nil {
		return nil, errors.New("httpx: nil reader")
	}
	if max <= 0 {
		max = MaxResponseBytes
	}
	// 多读 1 字节用于判断是否超限，从而区分「正好等于上限」与「超过上限」。
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%w: limit=%d bytes", ErrBodyTooLarge, max)
	}
	if err != nil {
		return nil, err
	}
	return data, nil
}
