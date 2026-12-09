package server

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestNewServerLoggerConsoleFormatIsHumanReadable(t *testing.T) {
	var buf bytes.Buffer
	logFile := filepath.Join(t.TempDir(), "server.log")

	raw, cleanup, err := newServerLogger(serverLoggerOptions{
		Format:   "console",
		Level:    "info",
		FilePath: logFile,
		Stdout:   &buf,
	})
	if err != nil {
		t.Fatalf("newServerLogger failed: %v", err)
	}
	sugar := raw.Sugar()
	sugar.Infof("管理服务器启动在 %s", ":2084")
	sugar.Warnf("检测到异常重试")
	cleanup()

	out := buf.String()
	// Must contain human-readable YYYY-MM-DD HH:MM:SS timestamp, not raw JSON or Unix float ts.
	tsRe := regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}\s+INFO\s+server`)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines in stdout, got %d:\n%s", len(lines), out)
	}
	if !tsRe.MatchString(lines[0]) {
		t.Fatalf("unexpected console log format: %q", lines[0])
	}
	if !strings.Contains(lines[0], "管理服务器启动在 :2084") {
		t.Fatalf("expected message in stdout, got: %q", lines[0])
	}
	if strings.Contains(out, `"ts":`) {
		t.Fatalf("console format must not output raw unix ts JSON:\n%s", out)
	}

	// File sink must receive the same human-readable lines.
	fileBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read log file failed: %v", err)
	}
	if string(fileBytes) != out {
		t.Fatalf("file sink mismatch:\ngot:\n%s\nwant:\n%s", string(fileBytes), out)
	}
}

func TestNewServerLoggerJSONFormatUsesReadableTime(t *testing.T) {
	var buf bytes.Buffer
	raw, cleanup, err := newServerLogger(serverLoggerOptions{
		Format: "json",
		Level:  "info",
		Stdout: &buf,
	})
	if err != nil {
		t.Fatalf("newServerLogger failed: %v", err)
	}
	raw.Sugar().Infof("hello json")
	cleanup()

	var decoded map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &decoded); err != nil {
		t.Fatalf("expected valid json log, got %q: %v", buf.String(), err)
	}
	timeVal, ok := decoded["time"].(string)
	if !ok || len(timeVal) != len("2006-01-02 15:04:05") {
		t.Fatalf("expected readable time string in json log, got %#v", decoded["time"])
	}
}

func TestRotatingFileWriterRotatesBySize(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "server.log")

	w, err := newRotatingFileWriter(path, 50, 2)
	if err != nil {
		t.Fatalf("newRotatingFileWriter failed: %v", err)
	}
	defer w.Close()

	chunk := strings.Repeat("a", 30) + "\n"
	for i := 0; i < 6; i++ {
		if _, err := w.Write([]byte(chunk)); err != nil {
			t.Fatalf("write %d failed: %v", i, err)
		}
	}

	for _, name := range []string{"server.log", "server.log.1", "server.log.2"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("expected rotated file %s to exist: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "server.log.3")); !os.IsNotExist(err) {
		t.Fatalf("expected server.log.3 not to exceed maxBackups=2")
	}
}
