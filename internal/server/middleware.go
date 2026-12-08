package server

import (
	"compress/gzip"
	"errors"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

// gzipMinSize is the smallest response body worth compressing. Smaller bodies
// usually grow once the gzip framing overhead is taken into account.
const gzipMinSize = 1024

// gzipWriterPool reuses gzip writers between requests. A writer is Reset onto
// the downstream writer before use and Closed before it is returned, so pooled
// writers never keep a reference to a previous response.
var gzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(io.Discard)
	},
}

// errGzipWriterReleased is returned when a write reaches the wrapper after the
// pooled gzip writer was handed back to the pool.
var errGzipWriterReleased = errors.New("server: gzip response writer already released")

// gzipResponseWriter delays the "compress or passthrough" decision until it has
// seen the status code, the response headers and enough of the body to know
// whether compressing is worth it. Only the first bytes (never more than
// gzipMinSize) can be held back for that decision; everything else is forwarded
// (optionally through gzip) as it arrives.
type gzipResponseWriter struct {
	gin.ResponseWriter

	method string

	gz *gzip.Writer

	// buf holds at most gzipMinSize-1 bytes accepted while the decision is
	// pending, so a large first write is never copied wholesale.
	buf []byte

	decided    bool
	compress   bool
	headerSent bool
	finished   bool
	released   bool
}

var _ gin.ResponseWriter = (*gzipResponseWriter)(nil)

func (w *gzipResponseWriter) Write(data []byte) (int, error) {
	if w.released {
		return 0, errGzipWriterReleased
	}
	if len(data) == 0 {
		// Match gin's responseWriter: an empty write still flushes headers.
		w.WriteHeaderNow()
		return 0, nil
	}
	if w.decided {
		return w.writeBody(data)
	}
	return w.writePending(data)
}

// writePending accepts body bytes while the compression decision is pending.
// Bytes are only copied into the decision buffer while the total stays below
// gzipMinSize; a chunk that reaches the threshold on its own decides the outcome
// and is streamed straight to the chosen sink without a copy.
func (w *gzipResponseWriter) writePending(data []byte) (int, error) {
	w.decide()
	if !w.decided {
		if len(w.buf)+len(data) < gzipMinSize {
			w.buf = append(w.buf, data...)
			return len(data), nil
		}
		// The pending chunk crosses the threshold, so the body is worth
		// compressing; data itself never enters the buffer.
		w.startCompress()
	}
	return w.writeAfterDecision(data)
}

// writeAfterDecision forwards the bytes buffered before the decision and then
// the current chunk, keeping the original order.
func (w *gzipResponseWriter) writeAfterDecision(data []byte) (int, error) {
	if err := w.flushBuffered(); err != nil {
		return 0, err
	}
	return w.writeBody(data)
}

func (w *gzipResponseWriter) WriteString(data string) (int, error) {
	return w.Write([]byte(data))
}

func (w *gzipResponseWriter) WriteHeader(statusCode int) {
	if w.released {
		return
	}
	// Only record the status, exactly like gin's own response writer: the header
	// must stay mutable until the compression decision is made, and renderers set
	// Content-Type right after WriteHeader. The embedded writer remains the source
	// of truth so status changes made directly on it (gin does that for 404/405)
	// stay visible.
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *gzipResponseWriter) WriteHeaderNow() {
	if w.released || w.headerSent {
		return
	}
	if !w.decided {
		w.decide()
	}
	if !w.decided {
		// The body size is unknown and cannot be buffered any further.
		w.startPassthrough()
	}
	_ = w.flushBuffered()
	w.flushHeader()
}

// Flush implements http.Flusher. Flushing always passes through to the
// downstream writer; a pending decision is resolved as passthrough because
// streaming responses must not be buffered.
func (w *gzipResponseWriter) Flush() {
	if w.released {
		return
	}
	if !w.decided {
		w.decide()
	}
	if !w.decided {
		w.startPassthrough()
	}
	_ = w.flushBuffered()
	if w.compress && w.gz != nil {
		_ = w.gz.Flush()
	}
	w.ResponseWriter.Flush()
}

// finish resolves any pending decision and flushes the gzip trailer. It must be
// called once, after the handler chain returned.
func (w *gzipResponseWriter) finish() error {
	if w.finished || w.released {
		return nil
	}
	w.finished = true
	if !w.decided {
		if len(w.buf) == 0 {
			// Nothing was written. Leave the still mutable header to gin, which
			// commits it after the chain; that lets error handlers (for example
			// gin's 404 writer) still append their body.
			return nil
		}
		w.startPassthrough()
	}
	err := w.flushBuffered()
	if w.compress && w.gz != nil {
		if closeErr := w.gz.Close(); err == nil {
			err = closeErr
		}
		return err
	}
	w.flushHeader()
	return err
}

// release returns the pooled gzip writer (if any) to the pool. The writer
// reference is dropped before the writer becomes visible to other requests, so a
// late Write can never reach a reused gzip.Writer.
func (w *gzipResponseWriter) release() {
	w.released = true
	w.buf = nil
	if w.gz == nil {
		return
	}
	writer := w.gz
	w.gz = nil
	writer.Reset(io.Discard)
	gzipWriterPool.Put(writer)
}

// decide resolves the compression decision from the response metadata alone. It
// leaves the writer undecided when only the body size can tell (unknown
// Content-Length); writePending handles that case.
func (w *gzipResponseWriter) decide() {
	if w.decided {
		return
	}
	if !w.compressible() {
		w.startPassthrough()
		return
	}
	if length, ok := w.declaredContentLength(); ok {
		if length >= gzipMinSize {
			w.startCompress()
		} else {
			w.startPassthrough()
		}
	}
}

func (w *gzipResponseWriter) compressible() bool {
	if w.method == http.MethodHead {
		return false
	}
	header := w.Header()
	if header.Get("Content-Encoding") != "" {
		return false
	}
	// Partial responses (Range requests) must keep their exact byte layout.
	if header.Get("Content-Range") != "" {
		return false
	}
	switch status := w.Status(); {
	case status < http.StatusOK:
		return false
	case status == http.StatusNoContent:
		return false
	case status == http.StatusPartialContent:
		return false
	case status == http.StatusNotModified:
		return false
	}
	return compressibleContentType(header.Get("Content-Type"))
}

func (w *gzipResponseWriter) declaredContentLength() (int64, bool) {
	value := strings.TrimSpace(w.Header().Get("Content-Length"))
	if value == "" {
		return 0, false
	}
	length, err := strconv.ParseInt(value, 10, 64)
	if err != nil || length < 0 {
		return 0, false
	}
	return length, true
}

func (w *gzipResponseWriter) startPassthrough() {
	w.decided = true
	w.compress = false
	w.flushHeader()
}

func (w *gzipResponseWriter) startCompress() {
	w.decided = true
	w.compress = true

	header := w.Header()
	header.Del("Content-Length")
	header.Set("Content-Encoding", "gzip")
	addVaryAcceptEncoding(header)

	w.gz = gzipWriterPool.Get().(*gzip.Writer)
	w.gz.Reset(w.ResponseWriter)
	w.flushHeader()
}

func (w *gzipResponseWriter) flushHeader() {
	if w.headerSent {
		return
	}
	w.headerSent = true
	w.ResponseWriter.WriteHeaderNow()
}

func (w *gzipResponseWriter) writeBody(data []byte) (int, error) {
	if w.compress && w.gz != nil {
		return w.gz.Write(data)
	}
	return w.ResponseWriter.Write(data)
}

func (w *gzipResponseWriter) flushBuffered() error {
	if len(w.buf) == 0 {
		return nil
	}
	data := w.buf
	w.buf = nil
	_, err := w.writeBody(data)
	return err
}

// compressibleContentType reports whether a Content-Type value describes a
// textual payload that benefits from gzip.
func compressibleContentType(value string) bool {
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		mediaType = strings.TrimSpace(strings.Split(value, ";")[0])
	}
	mediaType = strings.ToLower(mediaType)
	if mediaType == "" {
		// Unknown payloads are left untouched: browsers may sniff them as
		// binary and content negotiation must stay conservative.
		return false
	}
	if mediaType == "text/event-stream" {
		// Server-sent events stream incrementally and need immediate flushes.
		return false
	}
	if strings.HasPrefix(mediaType, "text/") {
		return true
	}
	switch mediaType {
	case "application/json",
		"application/ld+json",
		"application/manifest+json",
		"application/javascript",
		"application/x-javascript",
		"application/ecmascript",
		"application/xml",
		"application/xhtml+xml",
		"application/rss+xml",
		"application/atom+xml",
		"application/x-ndjson",
		"image/svg+xml":
		return true
	}
	return strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml")
}

// addVaryAcceptEncoding appends Accept-Encoding to Vary without dropping tokens
// other middleware already registered.
func addVaryAcceptEncoding(header http.Header) {
	for _, value := range header.Values("Vary") {
		for _, token := range strings.Split(value, ",") {
			token = strings.TrimSpace(token)
			if token == "*" || strings.EqualFold(token, "Accept-Encoding") {
				return
			}
		}
	}
	header.Add("Vary", "Accept-Encoding")
}

// acceptsGzip reports whether the Accept-Encoding header allows a gzip encoded
// response. Tokens are compared case-insensitively and q-values are honoured:
// "gzip;q=0" opts out, "*" applies to gzip when it is not listed explicitly, and
// the last occurrence of a coding wins when it is repeated.
func acceptsGzip(value string) bool {
	gzipQuality, wildcardQuality := -1.0, -1.0
	for _, entry := range strings.Split(value, ",") {
		name, quality := parseAcceptEncodingToken(entry)
		switch name {
		case "gzip", "x-gzip":
			gzipQuality = quality
		case "*":
			wildcardQuality = quality
		}
	}
	if gzipQuality >= 0 {
		return gzipQuality > 0
	}
	if wildcardQuality >= 0 {
		return wildcardQuality > 0
	}
	return false
}

// parseAcceptEncodingToken splits one Accept-Encoding entry into its coding name
// (lower case) and its q-value. Missing q-values mean "acceptable" (1.0), and a
// malformed q-value is treated as an explicit refusal so negotiation stays
// conservative.
func parseAcceptEncodingToken(entry string) (string, float64) {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return "", 0
	}
	name, params, hasParams := strings.Cut(entry, ";")
	quality := 1.0
	if hasParams {
		for _, param := range strings.Split(params, ";") {
			key, value, ok := strings.Cut(param, "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") {
				continue
			}
			parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil {
				quality = 0
				continue
			}
			quality = parsed
		}
	}
	return strings.ToLower(strings.TrimSpace(name)), quality
}

func registerMiddleware(r *gin.Engine) {
	r.Use(gin.Recovery())
	r.Use(gzipMiddleware())
	r.Use(corsMiddleware())
}

func gzipMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == http.MethodHead ||
			!acceptsGzip(c.GetHeader("Accept-Encoding")) ||
			shouldSkipGzip(c.Request.URL.Path) {
			c.Next()
			return
		}

		original := c.Writer
		gz := &gzipResponseWriter{ResponseWriter: original, method: c.Request.Method}
		c.Writer = gz
		defer func() {
			c.Writer = original
			if gz.headerSent {
				// A response is already on the wire: complete it so the client
				// still receives a valid (if truncated) gzip stream.
				_ = gz.finish()
			}
			gz.release()
		}()

		c.Next()
		_ = gz.finish()
	}
}

func shouldSkipGzip(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico", ".gz", ".br", ".zip", ".mp4", ".mov":
		return true
	default:
		return false
	}
}

func corsMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.GetHeader("Origin") == "null" && strings.HasPrefix(c.Request.URL.Path, "/third-party-tools/plugin/") {
			// Sandboxed plugin UIs have an opaque origin. Wildcard origins cannot
			// be used with the session cookie sent by their fetch requests.
			c.Header("Access-Control-Allow-Origin", "null")
			c.Header("Access-Control-Allow-Credentials", "true")
			c.Header("Vary", "Origin")
		} else {
			c.Header("Access-Control-Allow-Origin", "*")
		}
		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		c.Header("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}
