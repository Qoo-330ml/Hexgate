package main

import (
	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func main() {
	logger, _ := zap.NewProduction()
	defer func() { _ = logger.Sync() }()

	plug := NewPlugin115("", logger)
	vfsplugin.ServeCLI(plug)
}
