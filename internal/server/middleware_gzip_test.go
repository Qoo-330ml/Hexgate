package server

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
)

// gzipTestRouter builds a router that only carries the gzip middleware so the
// tests describe the middleware behaviour and nothing else.
func gzipTestRouter(routes func(router *gin.Engine)) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(gzipMiddleware())
	if routes != nil {
		routes(router)
	}
	return router
}

func gzipTestServe(t *testing.T, handler http.Handler, method, path, acceptEncoding string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, nil)
	if acceptEncoding != "" {
		request.Header.Set("Accept-Encoding", acceptEncoding)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func gzipTestDecode(t *testing.T, data []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("open gzip body: %v", err)
	}
	defer func() { _ = reader.Close() }()
	decoded, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read gzip body: %v", err)
	}
	return decoded
}

// gzipTestBody returns the decoded (when needed) response body.
func gzipTestBody(t *testing.T, response *httptest.ResponseRecorder) []byte {
	t.Helper()
	if response.Header().Get("Content-Encoding") == "gzip" {
		return gzipTestDecode(t, response.Body.Bytes())
	}
	return response.Body.Bytes()
}

func gzipTestHasVary(response *httptest.ResponseRecorder, want string) bool {
	for _, value := range response.Header().Values("Vary") {
		for _, token := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), want) {
				return true
			}
		}
	}
	return false
}

func gzipTestRequireNotCompressed(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	if encoding := response.Header().Get("Content-Encoding"); encoding != "" {
		t.Fatalf("Content-Encoding = %q, want no encoding", encoding)
	}
	if gzipTestHasVary(response, "Accept-Encoding") {
		t.Fatal("passthrough response must not advertise Vary: Accept-Encoding")
	}
}

// gzipTestPayload returns a deterministic, highly compressible JSON body that
// comfortably exceeds gzipMinSize.
func gzipTestPayload(repeat int) string {
	var builder strings.Builder
	builder.WriteString("[")
	for i := 0; i < repeat; i++ {
		if i > 0 {
			builder.WriteString(",")
		}
		builder.WriteString(fmt.Sprintf(`{"id":%d,"name":"resource-%d","tags":["movie","1080p"]}`, i, i))
	}
	builder.WriteString("]")
	return builder.String()
}

func TestGzipMiddlewareCompressesLargeJSON(t *testing.T) {
	payload := gzipTestPayload(60)
	if len(payload) < gzipMinSize {
		t.Fatalf("test payload too small: %d", len(payload))
	}
	router := gzipTestRouter(func(router *gin.Engine) {
		router.GET("/api/resources", func(c *gin.Context) {
			c.Data(http.StatusOK, "application/json; charset=utf-8", []byte(payload))
		})
	})

	response := gzipTestServe(t, router, http.MethodGet, "/api/resources", "gzip, deflate")

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
	}
	if encoding := response.Header().Get("Content-Encoding"); encoding != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", encoding)
	}
	if !gzipTestHasVary(response, "Accept-Encoding") {
		t.Fatalf("Vary = %v, want Accept-Encoding", response.Header().Values("Vary"))
	}
	if length := response.Header().Get("Content-Length"); length != "" {
		t.Fatalf("Content-Length = %q, want it dropped for compressed responses", length)
	}
	if body := string(gzipTestBody(t, response)); body != payload {
		t.Fatalf("decoded body mismatch: got %d bytes, want %d", len(body), len(payload))
	}
	if response.Body.Len() >= len(payload) {
		t.Fatalf("compressed size %d not smaller than payload %d", response.Body.Len(), len(payload))
	}
}

func TestGzipMiddlewareCompressesKnownContentLength(t *testing.T) {
	payload := gzipTestPayload(40)
	router := gzipTestRouter(func(router *gin.Engine) {
		router.GET("/api/known-length", func(c *gin.Context) {
			c.Header("Content-Type", "application/json")
			c.Header("Content-Length", strconv.Itoa(len(payload)))
			c.Status(http.StatusOK)
			_, _ = c.Writer.Write([]byte(payload))
		})
	})

	response := gzipTestServe(t, router, http.MethodGet, "/api/known-length", "gzip")

	if encoding := response.Header().Get("Content-Encoding"); encoding != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", encoding)
	}
	if length := response.Header().Get("Content-Length"); length != "" {
		t.Fatalf("Content-Length = %q, want it dropped", length)
	}
	if body := string(gzipTestBody(t, response)); body != payload {
		t.Fatal("decoded body mismatch")
	}
}

func TestGzipMiddlewareBuffersUnknownLengthAcrossWrites(t *testing.T) {
	chunk := strings.Repeat("0123456789abcdef", 25) // 400 bytes
	router := gzipTestRouter(func(router *gin.Engine) {
		router.GET("/api/streamed-text", func(c *gin.Context) {
			c.Header("Content-Type", "text/plain; charset=utf-8")
			c.Status(http.StatusOK)
			for i := 0; i < 3; i++ {
				if _, err := c.Writer.Write([]byte(chunk)); err != nil {
					t.Errorf("write chunk: %v", err)
				}
			}
		})
	})

	response := gzipTestServe(t, router, http.MethodGet, "/api/streamed-text", "gzip")

	if encoding := response.Header().Get("Content-Encoding"); encoding != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip once the body crossed the threshold", encoding)
	}
	if body := string(gzipTestBody(t, response)); body != strings.Repeat(chunk, 3) {
		t.Fatal("decoded body mismatch for buffered response")
	}
}

func TestGzipMiddlewareSmallResponsesStayUncompressed(t *testing.T) {
	t.Run("unknown length", func(t *testing.T) {
		payload := `{"ok":true,"message":"small"}`
		router := gzipTestRouter(func(router *gin.Engine) {
			router.GET("/api/ping", func(c *gin.Context) {
				c.Data(http.StatusOK, "application/json", []byte(payload))
			})
		})

		response := gzipTestServe(t, router, http.MethodGet, "/api/ping", "gzip")

		gzipTestRequireNotCompressed(t, response)
		if body := string(gzipTestBody(t, response)); body != payload {
			t.Fatalf("body = %q, want %q", body, payload)
		}
	})

	t.Run("known small Content-Length", func(t *testing.T) {
		payload := strings.Repeat("a", gzipMinSize-1)
		router := gzipTestRouter(func(router *gin.Engine) {
			router.GET("/api/small", func(c *gin.Context) {
				c.Header("Content-Type", "text/plain")
				c.Header("Content-Length", strconv.Itoa(len(payload)))
				c.Status(http.StatusOK)
				_, _ = c.Writer.Write([]byte(payload))
			})
		})

		response := gzipTestServe(t, router, http.MethodGet, "/api/small", "gzip")

		gzipTestRequireNotCompressed(t, response)
		if body := string(gzipTestBody(t, response)); body != payload {
			t.Fatal("small body must be forwarded untouched")
		}
		if length := response.Header().Get("Content-Length"); length != strconv.Itoa(len(payload)) {
			t.Fatalf("Content-Length = %q, want %d", length, len(payload))
		}
	})
}

func TestGzipMiddlewareSkipsBodylessStatuses(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusNotModified} {
		status := status
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			router := gzipTestRouter(func(router *gin.Engine) {
				router.GET("/api/status", func(c *gin.Context) {
					c.Status(status)
				})
			})

			response := gzipTestServe(t, router, http.MethodGet, "/api/status", "gzip")

			if response.Code != status {
				t.Fatalf("status = %d, want %d", response.Code, status)
			}
			gzipTestRequireNotCompressed(t, response)
			if response.Body.Len() != 0 {
				t.Fatalf("body = %q, want empty", response.Body.String())
			}
		})
	}
}

func TestGzipMiddlewareSkipsHeadRequests(t *testing.T) {
	payload := gzipTestPayload(40)
	router := gzipTestRouter(func(router *gin.Engine) {
		router.HEAD("/api/head", func(c *gin.Context) {
			c.Header("Content-Type", "application/json")
			c.Header("Content-Length", strconv.Itoa(len(payload)))
			c.Status(http.StatusOK)
		})
	})

	response := gzipTestServe(t, router, http.MethodHead, "/api/head", "gzip")

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
	}
	gzipTestRequireNotCompressed(t, response)
	if length := response.Header().Get("Content-Length"); length != strconv.Itoa(len(payload)) {
		t.Fatalf("Content-Length = %q, want %d", length, len(payload))
	}
}

func TestGzipMiddlewareSkipsBinaryExtensionsAndTypes(t *testing.T) {
	blob := bytes.Repeat([]byte{0x89, 0x50, 0x4e, 0x47}, gzipMinSize)
	router := gzipTestRouter(func(router *gin.Engine) {
		router.GET("/static/cover.png", func(c *gin.Context) {
			c.Data(http.StatusOK, "image/png", blob)
		})
		router.GET("/api/download", func(c *gin.Context) {
			c.Data(http.StatusOK, "application/octet-stream", blob)
		})
	})

	t.Run("extension skip list", func(t *testing.T) {
		response := gzipTestServe(t, router, http.MethodGet, "/static/cover.png", "gzip")
		gzipTestRequireNotCompressed(t, response)
		if !bytes.Equal(gzipTestBody(t, response), blob) {
			t.Fatal("image body changed")
		}
	})

	t.Run("uncompressible content type", func(t *testing.T) {
		response := gzipTestServe(t, router, http.MethodGet, "/api/download", "gzip")
		gzipTestRequireNotCompressed(t, response)
		if !bytes.Equal(gzipTestBody(t, response), blob) {
			t.Fatal("binary body changed")
		}
	})
}

func TestGzipMiddlewareDoesNotCompressEventStream(t *testing.T) {
	var body strings.Builder
	router := gzipTestRouter(func(router *gin.Engine) {
		router.GET("/api/events", func(c *gin.Context) {
			c.Header("Content-Type", "text/event-stream")
			c.Header("Cache-Control", "no-cache")
			c.Status(http.StatusOK)
			for i := 0; i < 40; i++ {
				event := fmt.Sprintf("data: {\"index\":%d,\"payload\":\"%s\"}\n\n", i, strings.Repeat("x", 64))
				body.WriteString(event)
				_, _ = c.Writer.Write([]byte(event))
				c.Writer.Flush()
			}
		})
	})

	response := gzipTestServe(t, router, http.MethodGet, "/api/events", "gzip")

	gzipTestRequireNotCompressed(t, response)
	if !response.Flushed {
		t.Fatal("SSE handler flushes must reach the downstream writer")
	}
	if got := response.Body.String(); got != body.String() {
		t.Fatalf("SSE body mismatch: got %d bytes, want %d", len(got), body.Len())
	}
}

func TestGzipMiddlewareKeepsExistingContentEncoding(t *testing.T) {
	payload := gzipTestPayload(40)
	router := gzipTestRouter(func(router *gin.Engine) {
		router.GET("/api/pre-encoded", func(c *gin.Context) {
			c.Header("Content-Encoding", "br")
			c.Header("Content-Type", "application/json")
			c.Data(http.StatusOK, "application/json", []byte(payload))
		})
	})

	response := gzipTestServe(t, router, http.MethodGet, "/api/pre-encoded", "gzip, br")

	if encoding := response.Header().Get("Content-Encoding"); encoding != "br" {
		t.Fatalf("Content-Encoding = %q, want br", encoding)
	}
	if body := response.Body.String(); body != payload {
		t.Fatal("already encoded body must be forwarded untouched")
	}
}

func TestGzipMiddlewareSkipsPartialContent(t *testing.T) {
	chunk := []byte(gzipTestPayload(20))

	t.Run("with Content-Range", func(t *testing.T) {
		router := gzipTestRouter(func(router *gin.Engine) {
			router.GET("/api/range", func(c *gin.Context) {
				c.Header("Content-Type", "application/json")
				c.Header("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(chunk)-1, len(chunk)*4))
				c.Header("Content-Length", strconv.Itoa(len(chunk)))
				c.Status(http.StatusPartialContent)
				_, _ = c.Writer.Write(chunk)
			})
		})

		response := gzipTestServe(t, router, http.MethodGet, "/api/range", "gzip")

		if response.Code != http.StatusPartialContent {
			t.Fatalf("status = %d, want %d", response.Code, http.StatusPartialContent)
		}
		gzipTestRequireNotCompressed(t, response)
		if !bytes.Equal(response.Body.Bytes(), chunk) {
			t.Fatal("range body changed")
		}
		if length := response.Header().Get("Content-Length"); length != strconv.Itoa(len(chunk)) {
			t.Fatalf("Content-Length = %q, want %d", length, len(chunk))
		}
	})

	t.Run("206 without Content-Range", func(t *testing.T) {
		router := gzipTestRouter(func(router *gin.Engine) {
			router.GET("/api/partial", func(c *gin.Context) {
				c.Header("Content-Type", "application/json")
				c.Status(http.StatusPartialContent)
				_, _ = c.Writer.Write(chunk)
			})
		})

		response := gzipTestServe(t, router, http.MethodGet, "/api/partial", "gzip")

		gzipTestRequireNotCompressed(t, response)
		if !bytes.Equal(response.Body.Bytes(), chunk) {
			t.Fatal("partial body changed")
		}
	})
}

func TestGzipMiddlewareIgnoresClientsWithoutGzip(t *testing.T) {
	payload := gzipTestPayload(40)
	router := gzipTestRouter(func(router *gin.Engine) {
		router.GET("/api/resources", func(c *gin.Context) {
			c.Data(http.StatusOK, "application/json", []byte(payload))
		})
	})

	response := gzipTestServe(t, router, http.MethodGet, "/api/resources", "")

	gzipTestRequireNotCompressed(t, response)
	if body := response.Body.String(); body != payload {
		t.Fatal("body must be forwarded untouched")
	}
}

func TestGzipMiddlewarePreservesExistingVaryTokens(t *testing.T) {
	payload := gzipTestPayload(40)
	router := gzipTestRouter(func(router *gin.Engine) {
		router.GET("/api/vary", func(c *gin.Context) {
			c.Header("Vary", "Origin")
			c.Data(http.StatusOK, "application/json", []byte(payload))
		})
	})

	response := gzipTestServe(t, router, http.MethodGet, "/api/vary", "gzip")

	if encoding := response.Header().Get("Content-Encoding"); encoding != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", encoding)
	}
	if !gzipTestHasVary(response, "Origin") {
		t.Fatalf("Vary = %v, want the existing Origin token kept", response.Header().Values("Vary"))
	}
	if !gzipTestHasVary(response, "Accept-Encoding") {
		t.Fatalf("Vary = %v, want Accept-Encoding added", response.Header().Values("Vary"))
	}
}

func TestGzipMiddlewareFlushesCompressedBodies(t *testing.T) {
	first := []byte(strings.Repeat("first-", 400))   // 2400 bytes
	second := []byte(strings.Repeat("second-", 100)) // 700 bytes
	router := gzipTestRouter(func(router *gin.Engine) {
		router.GET("/api/flush", func(c *gin.Context) {
			c.Header("Content-Type", "text/plain")
			c.Status(http.StatusOK)
			_, _ = c.Writer.Write(first)
			c.Writer.Flush()
			_, _ = c.Writer.Write(second)
		})
	})

	response := gzipTestServe(t, router, http.MethodGet, "/api/flush", "gzip")

	if encoding := response.Header().Get("Content-Encoding"); encoding != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", encoding)
	}
	if !response.Flushed {
		t.Fatal("Flush must reach the downstream writer")
	}
	want := string(first) + string(second)
	if body := string(gzipTestBody(t, response)); body != want {
		t.Fatalf("decoded body length = %d, want %d", len(body), len(want))
	}
}

func TestGzipMiddlewareKeepsNotFoundResponseIntact(t *testing.T) {
	router := gzipTestRouter(nil)

	response := gzipTestServe(t, router, http.MethodGet, "/does-not-exist", "gzip")

	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusNotFound)
	}
	gzipTestRequireNotCompressed(t, response)
	if body := response.Body.String(); body != "404 page not found" {
		t.Fatalf("body = %q, want the default 404 body", body)
	}
}

// TestGzipMiddlewareConcurrentRequests exercises the shared gzip writer pool: a
// writer that is not Reset/Closed correctly would corrupt another request's
// body, which the race detector or the body comparisons would surface.
func TestGzipMiddlewareConcurrentRequestsSharePool(t *testing.T) {
	large := gzipTestPayload(80)
	small := `{"ok":true}`
	router := gzipTestRouter(func(router *gin.Engine) {
		router.GET("/api/large", func(c *gin.Context) {
			c.Data(http.StatusOK, "application/json", []byte(large))
		})
		router.GET("/api/small", func(c *gin.Context) {
			c.Data(http.StatusOK, "application/json", []byte(small))
		})
	})

	const workers = 16
	const iterations = 6

	var waitGroup sync.WaitGroup
	failures := make(chan string, workers*iterations)
	for worker := 0; worker < workers; worker++ {
		worker := worker
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			for iteration := 0; iteration < iterations; iteration++ {
				path, want, wantCompressed := "/api/large", large, true
				if (worker+iteration)%2 == 1 {
					path, want, wantCompressed = "/api/small", small, false
				}
				request := httptest.NewRequest(http.MethodGet, path, nil)
				request.Header.Set("Accept-Encoding", "gzip")
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)

				compressed := response.Header().Get("Content-Encoding") == "gzip"
				if compressed != wantCompressed {
					failures <- fmt.Sprintf("path %s: compressed = %v, want %v", path, compressed, wantCompressed)
					continue
				}
				body := response.Body.Bytes()
				if compressed {
					reader, err := gzip.NewReader(bytes.NewReader(body))
					if err != nil {
						failures <- fmt.Sprintf("path %s: open gzip body: %v", path, err)
						continue
					}
					decoded, readErr := io.ReadAll(reader)
					_ = reader.Close()
					if readErr != nil {
						failures <- fmt.Sprintf("path %s: decode: %v", path, readErr)
						continue
					}
					body = decoded
				}
				if string(body) != want {
					failures <- fmt.Sprintf("path %s: body length = %d, want %d", path, len(body), len(want))
				}
			}
		}()
	}
	waitGroup.Wait()
	close(failures)

	for failure := range failures {
		t.Error(failure)
	}
}

func TestGzipMiddlewareServesStaticFilesWithRanges(t *testing.T) {
	content := strings.Repeat("a text body used to verify static file serving and ranges\n", 120)
	path := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	router := gzipTestRouter(func(router *gin.Engine) {
		router.GET("/notes.txt", func(c *gin.Context) {
			c.File(path)
		})
	})

	t.Run("full file", func(t *testing.T) {
		response := gzipTestServe(t, router, http.MethodGet, "/notes.txt", "gzip")

		if encoding := response.Header().Get("Content-Encoding"); encoding != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", encoding)
		}
		if body := string(gzipTestBody(t, response)); body != content {
			t.Fatalf("decoded body length = %d, want %d", len(body), len(content))
		}
	})

	t.Run("range request", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, "/notes.txt", nil)
		request.Header.Set("Accept-Encoding", "gzip")
		request.Header.Set("Range", "bytes=0-99")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)

		if response.Code != http.StatusPartialContent {
			t.Fatalf("status = %d, want %d", response.Code, http.StatusPartialContent)
		}
		gzipTestRequireNotCompressed(t, response)
		if body := response.Body.String(); body != content[:100] {
			t.Fatalf("range body length = %d, want 100", len(body))
		}
	})
}

// TestGzipMiddlewareOverRealServer checks the wire format with a real HTTP
// server: browsers rely on the trailer produced by Close and on chunked
// transfer encoding once Content-Length is dropped.
func TestGzipMiddlewareOverRealServer(t *testing.T) {
	payload := gzipTestPayload(60)
	router := gzipTestRouter(func(router *gin.Engine) {
		router.GET("/api/resources", func(c *gin.Context) {
			c.Data(http.StatusOK, "application/json", []byte(payload))
		})
		router.GET("/api/ping", func(c *gin.Context) {
			c.Data(http.StatusOK, "application/json", []byte(`{"ok":true}`))
		})
	})

	server := httptest.NewServer(router)
	defer server.Close()

	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	request, err := http.NewRequest(http.MethodGet, server.URL+"/api/resources", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	request.Header.Set("Accept-Encoding", "gzip")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer func() { _ = response.Body.Close() }()

	if encoding := response.Header.Get("Content-Encoding"); encoding != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", encoding)
	}
	encoded, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	// The handler's Content-Length must not survive, but net/http may still add
	// one for the buffered compressed payload; it has to describe the wire size.
	if length := response.Header.Get("Content-Length"); length != "" && length != strconv.Itoa(len(encoded)) {
		t.Fatalf("Content-Length = %q, want the compressed size %d", length, len(encoded))
	}
	if body := string(gzipTestDecode(t, encoded)); body != payload {
		t.Fatalf("decoded body length = %d, want %d", len(body), len(payload))
	}

	smallRequest, err := http.NewRequest(http.MethodGet, server.URL+"/api/ping", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	smallRequest.Header.Set("Accept-Encoding", "gzip")
	smallResponse, err := client.Do(smallRequest)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer func() { _ = smallResponse.Body.Close() }()
	if encoding := smallResponse.Header.Get("Content-Encoding"); encoding != "" {
		t.Fatalf("Content-Encoding = %q, want no encoding for a small response", encoding)
	}
}

func TestGzipMiddlewareHandlesPanickingHandlers(t *testing.T) {
	payload := []byte(strings.Repeat("panic-safe-payload-", 150))
	requireRecoveryRouter := func(handler gin.HandlerFunc) *gin.Engine {
		gin.SetMode(gin.TestMode)
		router := gin.New()
		router.Use(gin.RecoveryWithWriter(io.Discard))
		router.Use(gzipMiddleware())
		router.GET("/api/panic", handler)
		return router
	}

	t.Run("compressed response stays a valid gzip stream", func(t *testing.T) {
		router := requireRecoveryRouter(func(c *gin.Context) {
			c.Header("Content-Type", "text/plain")
			c.Status(http.StatusOK)
			_, _ = c.Writer.Write(payload)
			panic("handler exploded")
		})

		response := gzipTestServe(t, router, http.MethodGet, "/api/panic", "gzip")

		if encoding := response.Header().Get("Content-Encoding"); encoding != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", encoding)
		}
		if body := gzipTestDecode(t, response.Body.Bytes()); !bytes.Equal(body, payload) {
			t.Fatalf("decoded body length = %d, want %d", len(body), len(payload))
		}
	})

	t.Run("buffered response keeps the recovery status", func(t *testing.T) {
		router := requireRecoveryRouter(func(c *gin.Context) {
			c.Header("Content-Type", "text/plain")
			c.Status(http.StatusOK)
			_, _ = c.Writer.Write([]byte("too small to compress"))
			panic("handler exploded")
		})

		response := gzipTestServe(t, router, http.MethodGet, "/api/panic", "gzip")

		if response.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want %d", response.Code, http.StatusInternalServerError)
		}
		gzipTestRequireNotCompressed(t, response)
		if response.Body.Len() != 0 {
			t.Fatalf("body = %q, want the buffered body dropped", response.Body.String())
		}
	})
}

func TestAcceptsGzip(t *testing.T) {
	cases := []struct {
		name   string
		header string
		want   bool
	}{
		{"empty header", "", false},
		{"identity only", "identity", false},
		{"plain gzip", "gzip", true},
		{"upper case", "GZIP", true},
		{"gzip in list", "gzip, deflate, br", true},
		{"no gzip in list", "deflate, br", false},
		{"legacy alias", "x-gzip", true},
		{"explicit refusal", "gzip;q=0", false},
		{"explicit refusal decimal", "gzip;q=0.0", false},
		{"explicit refusal padded", " gzip ; q=0.000 ", false},
		{"upper case q parameter", "gzip;Q=0", false},
		{"positive q", "gzip;q=0.001", true},
		{"full q", "gzip;q=1", true},
		{"padded q", "gzip; q=0.5 ", true},
		{"malformed q", "gzip;q=abc", false},
		{"wildcard", "*", true},
		{"wildcard refused", "*;q=0", false},
		{"wildcard positive", "*;q=0.4", true},
		{"wildcard refused in list", "br, *;q=0", false},
		{"wildcard with explicit refusal", "br, *;q=1, gzip;q=0", false},
		{"refusal before wildcard", "gzip;q=0, *;q=1", false},
		{"last occurrence wins", "gzip;q=0, gzip", true},
		{"empty entries ignored", "deflate,,gzip", true},
	}
	for _, testCase := range cases {
		testCase := testCase
		t.Run(testCase.name, func(t *testing.T) {
			if got := acceptsGzip(testCase.header); got != testCase.want {
				t.Fatalf("acceptsGzip(%q) = %v, want %v", testCase.header, got, testCase.want)
			}
		})
	}
}

func TestGzipMiddlewareNegotiatesAcceptEncoding(t *testing.T) {
	payload := gzipTestPayload(60)
	router := gzipTestRouter(func(router *gin.Engine) {
		router.GET("/api/resources", func(c *gin.Context) {
			c.Data(http.StatusOK, "application/json", []byte(payload))
		})
	})

	cases := []struct {
		header         string
		wantCompressed bool
	}{
		{"gzip", true},
		{"gzip;q=0.5", true},
		{"gzip;q=0", false},
		{"gzip; q=0.0", false},
		{"*", true},
		{"*;q=0", false},
		{"br, *;q=0.5", true},
		{"*, gzip;q=0", false},
		{"br, deflate", false},
	}
	for _, testCase := range cases {
		testCase := testCase
		t.Run(testCase.header, func(t *testing.T) {
			response := gzipTestServe(t, router, http.MethodGet, "/api/resources", testCase.header)

			encoding := response.Header().Get("Content-Encoding")
			if testCase.wantCompressed {
				if encoding != "gzip" {
					t.Fatalf("Accept-Encoding %q: Content-Encoding = %q, want gzip", testCase.header, encoding)
				}
				if body := string(gzipTestBody(t, response)); body != payload {
					t.Fatal("decoded body mismatch")
				}
				return
			}
			if encoding != "" {
				t.Fatalf("Accept-Encoding %q: Content-Encoding = %q, want no encoding", testCase.header, encoding)
			}
			if body := response.Body.String(); body != payload {
				t.Fatal("body must be forwarded untouched")
			}
		})
	}
}

// TestGzipResponseWriterDoesNotBufferLargeFirstWrite asserts that a large first
// Write is streamed straight into the gzip writer: the decision buffer must stay
// empty instead of holding a second copy of the payload.
func TestGzipResponseWriterDoesNotBufferLargeFirstWrite(t *testing.T) {
	payload := bytes.Repeat([]byte(`{"payload":"value"},`), 8192)
	if len(payload) < 64*gzipMinSize {
		t.Fatalf("test payload too small: %d", len(payload))
	}
	gin.SetMode(gin.TestMode)
	router := gin.New()

	var (
		compressed      bool
		bufferLength    int
		bufferCapacity  int
		lateWriteCount  int
		lateWriteError  error
		writerAfterPool bool
	)
	router.GET("/manual", func(c *gin.Context) {
		c.Header("Content-Type", "application/json")
		w := &gzipResponseWriter{ResponseWriter: c.Writer, method: http.MethodGet}
		if written, err := w.Write(payload); written != len(payload) || err != nil {
			t.Errorf("write payload: n = %d, err = %v", written, err)
		}
		compressed = w.compress
		bufferLength, bufferCapacity = len(w.buf), cap(w.buf)
		if err := w.finish(); err != nil {
			t.Errorf("finish: %v", err)
		}
		w.release()
		writerAfterPool = w.gz != nil
		lateWriteCount, lateWriteError = w.Write([]byte("late write"))
	})

	response := gzipTestServe(t, router, http.MethodGet, "/manual", "gzip")

	if !compressed {
		t.Fatal("large payload must be compressed")
	}
	if bufferLength != 0 || bufferCapacity != 0 {
		t.Fatalf("decision buffer holds %d bytes (cap %d) for a single %d byte write; the payload must not be copied", bufferLength, bufferCapacity, len(payload))
	}
	if !bytes.Equal(gzipTestBody(t, response), payload) {
		t.Fatal("decoded body mismatch")
	}
	if writerAfterPool {
		t.Fatal("released writer must not keep the pooled gzip.Writer")
	}
	if lateWriteCount != 0 || !errors.Is(lateWriteError, errGzipWriterReleased) {
		t.Fatalf("late write = (%d, %v), want (0, errGzipWriterReleased)", lateWriteCount, lateWriteError)
	}
}

func TestGzipResponseWriterBuffersAtMostThresholdBytes(t *testing.T) {
	chunk := bytes.Repeat([]byte("x"), 700)
	gin.SetMode(gin.TestMode)
	router := gin.New()

	var (
		decidedAfterFirst bool
		bufferedLength    int
		bufferedCapacity  int
		bufferAfterSecond int
		compressed        bool
	)
	router.GET("/manual-chunks", func(c *gin.Context) {
		c.Header("Content-Type", "text/plain")
		w := &gzipResponseWriter{ResponseWriter: c.Writer, method: http.MethodGet}
		if _, err := w.Write(chunk); err != nil {
			t.Errorf("write first chunk: %v", err)
		}
		decidedAfterFirst = w.decided
		bufferedLength, bufferedCapacity = len(w.buf), cap(w.buf)
		if _, err := w.Write(chunk); err != nil {
			t.Errorf("write second chunk: %v", err)
		}
		compressed = w.compress
		bufferAfterSecond = len(w.buf)
		if err := w.finish(); err != nil {
			t.Errorf("finish: %v", err)
		}
		w.release()
	})

	response := gzipTestServe(t, router, http.MethodGet, "/manual-chunks", "gzip")

	if decidedAfterFirst {
		t.Fatal("writer must stay undecided while the body is below the threshold")
	}
	if bufferedLength != len(chunk) {
		t.Fatalf("buffered %d bytes after the first chunk, want %d", bufferedLength, len(chunk))
	}
	if bufferedCapacity > 2*gzipMinSize {
		t.Fatalf("decision buffer capacity = %d, want it bounded by the %d byte threshold", bufferedCapacity, gzipMinSize)
	}
	if !compressed {
		t.Fatal("second chunk must push the response over the threshold and enable compression")
	}
	if bufferAfterSecond != 0 {
		t.Fatalf("buffered %d bytes after the decision, want the buffer drained", bufferAfterSecond)
	}
	if body := string(gzipTestBody(t, response)); body != strings.Repeat("x", 2*len(chunk)) {
		t.Fatal("decoded body mismatch")
	}
}

func TestGzipResponseWriterThresholdBoundary(t *testing.T) {
	cases := []struct {
		name           string
		size           int
		wantCompressed bool
	}{
		{"one byte below threshold", gzipMinSize - 1, false},
		{"exactly threshold", gzipMinSize, true},
	}
	for _, testCase := range cases {
		testCase := testCase
		t.Run(testCase.name, func(t *testing.T) {
			payload := bytes.Repeat([]byte("y"), testCase.size)
			gin.SetMode(gin.TestMode)
			router := gin.New()
			router.GET("/manual", func(c *gin.Context) {
				c.Header("Content-Type", "text/plain")
				w := &gzipResponseWriter{ResponseWriter: c.Writer, method: http.MethodGet}
				if _, err := w.Write(payload); err != nil {
					t.Errorf("write payload: %v", err)
				}
				if err := w.finish(); err != nil {
					t.Errorf("finish: %v", err)
				}
				w.release()
			})

			response := gzipTestServe(t, router, http.MethodGet, "/manual", "gzip")

			if got := response.Header().Get("Content-Encoding"); (got == "gzip") != testCase.wantCompressed {
				t.Fatalf("Content-Encoding = %q, want compressed = %v", got, testCase.wantCompressed)
			}
			if body := string(gzipTestBody(t, response)); body != string(payload) {
				t.Fatalf("decoded body length = %d, want %d", len(body), len(payload))
			}
		})
	}
}

func BenchmarkGzipMiddlewareLargeJSON(b *testing.B) {
	payload := []byte(gzipTestPayload(80))
	router := gzipTestRouter(func(router *gin.Engine) {
		router.GET("/api/resources", func(c *gin.Context) {
			c.Data(http.StatusOK, "application/json", payload)
		})
	})
	request := httptest.NewRequest(http.MethodGet, "/api/resources", nil)
	request.Header.Set("Accept-Encoding", "gzip")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Header().Get("Content-Encoding") != "gzip" {
			b.Fatal("response must be compressed")
		}
	}
}
