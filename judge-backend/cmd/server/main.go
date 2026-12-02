package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/SoftalkEngineerrrr/Back-end/internal/bootstrap"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/rabbitmq"
)

// main 为统一服务端启动入口：默认运行完整 API 服务（含公开与内部路由、Outbox 投递与恢复循环），
// 当环境变量 EMBED_WORKER=true 时，同时在同进程内启动评测执行器，便于单机联调与一体化部署。
func main() {
	logger := logging.NewLogger(os.Stdout, parseLogLevel(os.Getenv("LOG_LEVEL")))
	apiCfg := bootstrap.LoadAPIConfig()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if strings.EqualFold(os.Getenv("EMBED_WORKER"), "true") {
		workerCfg := bootstrap.LoadWorkerConfig()
		if workerCfg.InternalBaseURL == "" {
			workerCfg.InternalBaseURL = normalizeLocalBaseURL(apiCfg.InternalAddr)
		}
		if workerCfg.ServiceToken == "" {
			workerCfg.ServiceToken = apiCfg.WorkerServiceToken
		}

		var memBroker *rabbitmq.MemoryBroker
		if apiCfg.RabbitMQURL == "" || strings.HasPrefix(apiCfg.RabbitMQURL, "memory://") {
			memBroker = rabbitmq.NewMemoryBroker(256, logger)
			defer memBroker.Close()
			logger.Info("using embedded in-memory broker for single-node dev integration")
		}

		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		var wg sync.WaitGroup
		errCh := make(chan error, 2)

		wg.Add(2)
		go func() {
			defer wg.Done()
			var err error
			if memBroker != nil {
				err = bootstrap.RunAPIWithPublisher(runCtx, apiCfg, memBroker, logger)
			} else {
				err = bootstrap.RunAPI(runCtx, apiCfg, logger)
			}
			if err != nil {
				errCh <- err
				cancel()
			}
		}()
		go func() {
			defer wg.Done()
			var err error
			if memBroker != nil {
				err = bootstrap.RunWorkerWithConsumer(runCtx, workerCfg, memBroker, logger)
			} else {
				err = bootstrap.RunWorker(runCtx, workerCfg, logger)
			}
			if err != nil {
				errCh <- err
				cancel()
			}
		}()

		wg.Wait()
		close(errCh)
		for err := range errCh {
			if err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("server exited with error", "error", err)
				os.Exit(1)
			}
		}
		return
	}

	if err := bootstrap.RunAPI(ctx, apiCfg, logger); err != nil {
		logger.Error("server exited with error", "error", err)
		os.Exit(1)
	}
}

func parseLogLevel(raw string) slog.Level {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "DEBUG":
		return slog.LevelDebug
	case "WARN", "WARNING":
		return slog.LevelWarn
	case "ERROR":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func normalizeLocalBaseURL(addr string) string {
	const scheme = "http://"
	const loopback = "127.0.0.1"
	if strings.HasPrefix(addr, ":") {
		return scheme + loopback + addr
	}
	if strings.HasPrefix(addr, "0.0.0.0:") {
		return scheme + loopback + ":" + strings.TrimPrefix(addr, "0.0.0.0:")
	}
	if strings.HasPrefix(addr, scheme) || strings.HasPrefix(addr, "https://") {
		return addr
	}
	return scheme + addr
}
