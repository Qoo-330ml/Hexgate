package server

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const (
	defaultLogMaxSizeMB  = 20
	defaultLogMaxBackups = 5
)

type serverLoggerOptions struct {
	Format     string // "console" (default) or "json"
	Level      string // "debug", "info" (default), "warn", "error"
	FilePath   string // optional rotating file sink in addition to Stdout
	MaxSizeMB  int
	MaxBackups int
	Stdout     io.Writer // defaults to os.Stdout
}

func serverLoggerOptionsFromEnv() serverLoggerOptions {
	maxSizeMB := defaultLogMaxSizeMB
	if raw := strings.TrimSpace(os.Getenv("HEXGATE_LOG_MAX_SIZE_MB")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			maxSizeMB = v
		}
	}
	maxBackups := defaultLogMaxBackups
	if raw := strings.TrimSpace(os.Getenv("HEXGATE_LOG_MAX_BACKUPS")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 0 {
			maxBackups = v
		}
	}
	return serverLoggerOptions{
		Format:     strings.TrimSpace(os.Getenv("HEXGATE_LOG_FORMAT")),
		Level:      strings.TrimSpace(os.Getenv("HEXGATE_LOG_LEVEL")),
		FilePath:   strings.TrimSpace(os.Getenv("HEXGATE_LOG_FILE")),
		MaxSizeMB:  maxSizeMB,
		MaxBackups: maxBackups,
		Stdout:     os.Stdout,
	}
}

func parseZapLevel(raw string) zapcore.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return zapcore.DebugLevel
	case "warn", "warning":
		return zapcore.WarnLevel
	case "error":
		return zapcore.ErrorLevel
	default:
		return zapcore.InfoLevel
	}
}

func newHumanEncoderConfig() zapcore.EncoderConfig {
	return zapcore.EncoderConfig{
		TimeKey:          "time",
		LevelKey:         "level",
		NameKey:          "logger",
		CallerKey:        "caller",
		MessageKey:       "msg",
		StacktraceKey:    "stacktrace",
		LineEnding:       zapcore.DefaultLineEnding,
		EncodeTime:       humanTimeEncoder,
		EncodeLevel:      paddedCapitalLevelEncoder,
		EncodeDuration:   zapcore.StringDurationEncoder,
		EncodeCaller:     zapcore.ShortCallerEncoder,
		ConsoleSeparator: "  ",
	}
}

func humanTimeEncoder(t time.Time, enc zapcore.PrimitiveArrayEncoder) {
	enc.AppendString(t.Local().Format("2006-01-02 15:04:05"))
}

func paddedCapitalLevelEncoder(l zapcore.Level, enc zapcore.PrimitiveArrayEncoder) {
	enc.AppendString(fmt.Sprintf("%-5s", l.CapitalString()))
}

func newServerLogger(opts serverLoggerOptions) (*zap.Logger, func(), error) {
	level := parseZapLevel(opts.Level)
	encCfg := newHumanEncoderConfig()

	var encoder zapcore.Encoder
	if strings.EqualFold(strings.TrimSpace(opts.Format), "json") {
		encCfg.EncodeLevel = zapcore.LowercaseLevelEncoder
		encoder = zapcore.NewJSONEncoder(encCfg)
	} else {
		encoder = zapcore.NewConsoleEncoder(encCfg)
	}

	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}

	var syncers []zapcore.WriteSyncer
	syncers = append(syncers, zapcore.AddSync(stdout))

	var closers []io.Closer
	if filePath := strings.TrimSpace(opts.FilePath); filePath != "" {
		maxBytes := int64(opts.MaxSizeMB) * 1024 * 1024
		if maxBytes <= 0 {
			maxBytes = defaultLogMaxSizeMB * 1024 * 1024
		}
		backups := opts.MaxBackups
		if backups < 0 {
			backups = defaultLogMaxBackups
		}
		rotator, err := newRotatingFileWriter(filePath, maxBytes, backups)
		if err != nil {
			return nil, nil, err
		}
		closers = append(closers, rotator)
		syncers = append(syncers, zapcore.AddSync(rotator))
	}

	core := zapcore.NewCore(
		encoder,
		zapcore.NewMultiWriteSyncer(syncers...),
		zap.NewAtomicLevelAt(level),
	)

	stackLevel := zapcore.DPanicLevel
	if level == zapcore.DebugLevel {
		stackLevel = zapcore.ErrorLevel
	}

	l := zap.New(
		core,
		zap.AddCaller(),
		zap.AddStacktrace(stackLevel),
	).Named("server")

	cleanup := func() {
		_ = l.Sync()
		for _, c := range closers {
			_ = c.Close()
		}
	}
	return l, cleanup, nil
}

// rotatingFileWriter appends to a single file and rotates it (.1 .. .N) when
// its size reaches maxBytes. Zero external dependencies, safe for concurrent use.
type rotatingFileWriter struct {
	mu         sync.Mutex
	path       string
	maxBytes   int64
	maxBackups int
	file       *os.File
	size       int64
}

func newRotatingFileWriter(path string, maxBytes int64, maxBackups int) (*rotatingFileWriter, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, fmt.Errorf("create log directory: %w", err)
	}
	w := &rotatingFileWriter{
		path:       path,
		maxBytes:   maxBytes,
		maxBackups: maxBackups,
	}
	if err := w.openLocked(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *rotatingFileWriter) openLocked() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("open log file %s: %w", w.path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	w.file = f
	w.size = info.Size()
	return nil
}

func (w *rotatingFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.file == nil {
		if err := w.openLocked(); err != nil {
			return 0, err
		}
	}
	if w.maxBytes > 0 && w.size > 0 && w.size+int64(len(p)) > w.maxBytes {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *rotatingFileWriter) rotateLocked() error {
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}

	if w.maxBackups == 0 {
		_ = os.Remove(w.path)
		return w.openLocked()
	}

	oldest := fmt.Sprintf("%s.%d", w.path, w.maxBackups)
	_ = os.Remove(oldest)

	for i := w.maxBackups - 1; i >= 1; i-- {
		src := fmt.Sprintf("%s.%d", w.path, i)
		dst := fmt.Sprintf("%s.%d", w.path, i+1)
		if _, err := os.Stat(src); err == nil {
			_ = os.Rename(src, dst)
		}
	}
	_ = os.Rename(w.path, w.path+".1")
	return w.openLocked()
}

func (w *rotatingFileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}
