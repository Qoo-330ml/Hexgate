package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115"
	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115open"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func newPluginLogger() *zap.Logger {
	level := zapcore.InfoLevel
	switch strings.ToLower(strings.TrimSpace(os.Getenv("HEXGATE_LOG_LEVEL"))) {
	case "debug":
		level = zapcore.DebugLevel
	case "warn", "warning":
		level = zapcore.WarnLevel
	case "error":
		level = zapcore.ErrorLevel
	}

	encCfg := zapcore.EncoderConfig{
		TimeKey:       "time",
		LevelKey:      "level",
		NameKey:       "logger",
		CallerKey:     "caller",
		MessageKey:    "msg",
		StacktraceKey: "stacktrace",
		LineEnding:    zapcore.DefaultLineEnding,
		EncodeTime: func(t time.Time, enc zapcore.PrimitiveArrayEncoder) {
			enc.AppendString(t.Local().Format("2006-01-02 15:04:05"))
		},
		EncodeLevel: func(l zapcore.Level, enc zapcore.PrimitiveArrayEncoder) {
			enc.AppendString(fmt.Sprintf("%-5s", l.CapitalString()))
		},
		EncodeDuration:   zapcore.StringDurationEncoder,
		EncodeCaller:     zapcore.ShortCallerEncoder,
		ConsoleSeparator: "  ",
	}

	var encoder zapcore.Encoder
	if strings.EqualFold(strings.TrimSpace(os.Getenv("HEXGATE_LOG_FORMAT")), "json") {
		encCfg.EncodeLevel = zapcore.LowercaseLevelEncoder
		encoder = zapcore.NewJSONEncoder(encCfg)
	} else {
		encoder = zapcore.NewConsoleEncoder(encCfg)
	}

	core := zapcore.NewCore(encoder, zapcore.AddSync(os.Stderr), zap.NewAtomicLevelAt(level))
	return zap.New(core, zap.AddCaller()).Named("driver-115")
}

func main() {
	logger := newPluginLogger()
	defer func() { _ = logger.Sync() }()

	p115.SetLogger(logger.Named("p115").Sugar())
	p115open.SetLogger(logger.Named("p115open").Sugar())

	plug := NewPlugin115("", logger)
	vfsplugin.ServeCLI(plug)
}
