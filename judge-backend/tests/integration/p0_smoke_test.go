//go:build integration

package integration

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/rabbitmq"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// TestPlatformConnectivity 验证真实 MySQL 与 RabbitMQ 集成环境连通性（对应 §8.5 IT-01..IT-15 基础前置）。
// 运行方式: MYSQL_DSN=... RABBITMQ_URL=... go test -tags=integration -v ./tests/integration/...
func TestPlatformConnectivity(t *testing.T) {
	dsn := os.Getenv("MYSQL_DSN")
	mqURL := os.Getenv("RABBITMQ_URL")
	if dsn == "" || mqURL == "" {
		t.Skip("MYSQL_DSN or RABBITMQ_URL not set; skipping integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	db, err := mysql.NewDB(ctx, mysql.Config{DSN: dsn, MaxOpenConns: 4, MaxIdleConns: 2})
	if err != nil {
		t.Fatalf("NewDB failed: %v", err)
	}
	defer db.Close()

	dbNow, err := mysql.NowUTC(ctx, db)
	if err != nil {
		t.Fatalf("NowUTC failed: %v", err)
	}
	if dbNow.IsZero() {
		t.Fatal("expected non-zero DB UTC timestamp")
	}

	var maxPending int
	if err := db.GetContext(ctx, &maxPending, "SELECT max_pending FROM system_guard WHERE id = 1"); err != nil {
		t.Fatalf("query system_guard failed: %v", err)
	}
	if maxPending <= 0 {
		t.Fatalf("unexpected max_pending = %d", maxPending)
	}

	mq := rabbitmq.NewClient(rabbitmq.Config{
		URL:           mqURL,
		QueueName:     "judge.submissions.integration_test",
		PrefetchCount: 1,
	}, nil)
	defer mq.Close()

	err = mq.Publish(ctx, protocol.OutboxMessage{
		EventID:       "0",
		AttemptID:     "0",
		SchemaVersion: 1,
		CreatedAt:     dbNow,
	})
	if err != nil {
		t.Fatalf("RabbitMQ Publish failed: %v", err)
	}
}
