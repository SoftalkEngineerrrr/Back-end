package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/SoftalkEngineerrrr/Back-end/internal/bootstrap"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
)

func main() {
	logger := logging.NewLogger(os.Stdout, logging.ParseLevel(os.Getenv("LOG_LEVEL")))
	cfg := bootstrap.LoadWorkerConfig()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := bootstrap.RunWorker(ctx, cfg, logger); err != nil {
		logger.Error("worker exited with error", "error", err)
		os.Exit(1)
	}
}
