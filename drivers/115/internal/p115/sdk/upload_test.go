package sdk

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
)

func TestIsOSSCallbackFailedError(t *testing.T) {
	direct := oss.ServiceError{StatusCode: 203, Code: "CallbackFailed", Message: "callback timeout"}
	if !IsOSSCallbackFailedError(direct) {
		t.Fatal("expected direct 203 oss.ServiceError to match")
	}
	if !IsOSSCallbackFailedError(&direct) {
		t.Fatal("expected pointer 203 oss.ServiceError to match")
	}
	if !IsOSSCallbackFailedError(fmt.Errorf("wrapped: %w", direct)) {
		t.Fatal("expected wrapped 203 oss.ServiceError to match")
	}
	strErr := errors.New(`oss: service returned error: StatusCode=203, ErrorCode=CallbackFailed, ErrorMessage="Error status : -1"`)
	if !IsOSSCallbackFailedError(strErr) {
		t.Fatal("expected stringified 203 CallbackFailed error to match")
	}
	other := oss.ServiceError{StatusCode: 403, Code: "AccessDenied", Message: "denied"}
	if IsOSSCallbackFailedError(other) {
		t.Fatal("did not expect 403 error to match 203 CallbackFailed")
	}
	if IsOSSCallbackFailedError(nil) {
		t.Fatal("did not expect nil error to match")
	}
}

func TestUploadByOSSResult_CallbackFailed203Recovery(t *testing.T) {
	origCallbackDelays := callbackErrorCheckRetryDelays
	origUploadDelays := uploadCheckRetryDelays
	callbackErrorCheckRetryDelays = []time.Duration{0, 0}
	uploadCheckRetryDelays = []time.Duration{0, 0}
	defer func() {
		callbackErrorCheckRetryDelays = origCallbackDelays
		uploadCheckRetryDelays = origUploadDelays
	}()

	client := &Pan115Client{}
	err203 := oss.ServiceError{StatusCode: 203, Code: "CallbackFailed", Message: "OSS can not connect to your callbackUrl"}
	params := &UploadOSSParams{
		SHA1:     "ABCDEF0123456789ABCDEF0123456789ABCDEF01",
		FileSize: 367001600,
	}

	t.Run("recovers on 203 when SHA1 matches in cloud (checkOnSuccess=true and false)", func(t *testing.T) {
		for _, checkOnSuccess := range []bool{true, false} {
			listCalls := 0
			file, err := client.uploadByOSSResultWithFns(
				params,
				bytes.NewReader([]byte("body")),
				"dir-123",
				"movie.mkv",
				checkOnSuccess,
				func(*UploadOSSParams, io.Reader) error { return err203 },
				func(dirID string) (*[]File, error) {
					listCalls++
					if listCalls == 1 {
						empty := []File{}
						return &empty, nil
					}
					files := []File{{
						FileID:   "998877",
						PickCode: "pc203ok",
						Name:     "movie.mkv",
						Size:     367001600,
						Sha1:     "abcdef0123456789abcdef0123456789abcdef01",
					}}
					return &files, nil
				},
			)
			if err != nil {
				t.Fatalf("checkOnSuccess=%v: expected 203 recovery success, got err: %v", checkOnSuccess, err)
			}
			if file == nil || file.PickCode != "pc203ok" {
				t.Fatalf("checkOnSuccess=%v: unexpected recovered file: %+v", checkOnSuccess, file)
			}
			if listCalls != 2 {
				t.Fatalf("checkOnSuccess=%v: expected 2 List retries, got %d", checkOnSuccess, listCalls)
			}
		}
	})

	t.Run("does not false-match on 203 when same filename has different SHA1 or size", func(t *testing.T) {
		file, err := client.uploadByOSSResultWithFns(
			params,
			bytes.NewReader([]byte("body")),
			"dir-123",
			"movie.mkv",
			true,
			func(*UploadOSSParams, io.Reader) error { return err203 },
			func(string) (*[]File, error) {
				files := []File{{
					FileID:   "old-1",
					PickCode: "pc-old",
					Name:     "movie.mkv",
					Size:     367001600,
					Sha1:     "0000000000000000000000000000000000000000",
				}}
				return &files, nil
			},
		)
		if err == nil {
			t.Fatalf("expected original 203 error when SHA1 mismatches, got file=%+v", file)
		}
		if !IsOSSCallbackFailedError(err) {
			t.Fatalf("expected original 203 error preserved, got %v", err)
		}
	})

	t.Run("normal success with checkOnSuccess=false does zero List calls", func(t *testing.T) {
		listCalls := 0
		file, err := client.uploadByOSSResultWithFns(
			params,
			bytes.NewReader([]byte("body")),
			"dir-123",
			"movie.mkv",
			false,
			func(*UploadOSSParams, io.Reader) error { return nil },
			func(string) (*[]File, error) {
				listCalls++
				return nil, nil
			},
		)
		if err != nil || file != nil {
			t.Fatalf("expected nil file & nil err, got file=%+v err=%v", file, err)
		}
		if listCalls != 0 {
			t.Fatalf("expected 0 List calls on normal deferred success, got %d", listCalls)
		}
	})

	t.Run("non-203 error does zero List calls", func(t *testing.T) {
		listCalls := 0
		err403 := oss.ServiceError{StatusCode: 403, Code: "AccessDenied"}
		_, err := client.uploadByOSSResultWithFns(
			params,
			bytes.NewReader([]byte("body")),
			"dir-123",
			"movie.mkv",
			true,
			func(*UploadOSSParams, io.Reader) error { return err403 },
			func(string) (*[]File, error) {
				listCalls++
				return nil, nil
			},
		)
		if err == nil {
			t.Fatal("expected 403 error to be returned")
		}
		if listCalls != 0 {
			t.Fatalf("expected 0 List calls on 403 error, got %d", listCalls)
		}
	})
}

func TestPlanMultipartChunksAndSplitFile(t *testing.T) {
	sizes := []int64{
		100 * 1024,
		500 * MB,
		4 * GB,
		9 * GB,   // regression: old SplitFile panicked here
		30 * GB,  // typical 4K movie remux
		200 * GB, // large archive scaling above 16MB part size
	}
	for _, size := range sizes {
		chunks, err := planMultipartChunks(size, ossMultipartDefaultPartSize)
		if err != nil {
			t.Fatalf("size=%d: planMultipartChunks failed: %v", size, err)
		}
		if len(chunks) == 0 || len(chunks) > 10000 {
			t.Fatalf("size=%d: invalid chunk count %d", size, len(chunks))
		}
		var expectedOffset int64
		for i, ch := range chunks {
			if ch.Number != i+1 {
				t.Fatalf("size=%d: chunk %d number=%d", size, i, ch.Number)
			}
			if ch.Offset != expectedOffset {
				t.Fatalf("size=%d: chunk %d offset=%d want %d", size, i, ch.Offset, expectedOffset)
			}
			if ch.Size <= 0 || ch.Size > 5*GB {
				t.Fatalf("size=%d: chunk %d invalid size=%d", size, i, ch.Size)
			}
			if i < len(chunks)-1 && ch.Size < 100*KB {
				t.Fatalf("size=%d: non-last chunk %d below min part size: %d", size, i, ch.Size)
			}
			expectedOffset += ch.Size
		}
		if expectedOffset != size {
			t.Fatalf("size=%d: total chunk bytes=%d != file size", size, expectedOffset)
		}

		// Also verify backward-compatible SplitFile does not panic at 9GB etc.
		splitChunks, err := SplitFile("", size)
		if err != nil || len(splitChunks) != len(chunks) {
			t.Fatalf("size=%d: SplitFile err=%v len=%d want %d", size, err, len(splitChunks), len(chunks))
		}
	}
}

func TestResolveOSSUploadSize(t *testing.T) {
	if got := resolveOSSUploadSize(&UploadOSSParams{FileSize: 5 * GB}, bytes.NewReader(nil)); got != 5*GB {
		t.Fatalf("expected params.FileSize=5GB, got %d", got)
	}

	tmpFile := filepath.Join(t.TempDir(), "sample.bin")
	if err := os.WriteFile(tmpFile, []byte("hello-oss-size"), 0644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(tmpFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got := resolveOSSUploadSize(&UploadOSSParams{}, f); got != 14 {
		t.Fatalf("expected os.File size 14, got %d", got)
	}

	br := bytes.NewReader([]byte("abcdef"))
	if got := resolveOSSUploadSize(&UploadOSSParams{}, br); got != 6 {
		t.Fatalf("expected bytes.Reader size 6, got %d", got)
	}
}
