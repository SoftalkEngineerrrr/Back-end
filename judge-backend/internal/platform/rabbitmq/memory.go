package rabbitmq

import (
	"context"
	"log/slog"
	"sync"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// MemoryBroker 实现与 RabbitMQ 相同的 Publisher/Consumer 窄接口，仅用于单机 EMBED_WORKER=true 联调与集成测试。
type MemoryBroker struct {
	ch     chan protocol.OutboxMessage
	logger *slog.Logger
	once   sync.Once
}

// NewMemoryBroker 创建带缓冲的内存消息队列（对应单机一体化联调模式）。
func NewMemoryBroker(bufSize int, logger *slog.Logger) *MemoryBroker {
	if bufSize <= 0 {
		bufSize = 256
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &MemoryBroker{
		ch:     make(chan protocol.OutboxMessage, bufSize),
		logger: logger,
	}
}

func (b *MemoryBroker) Publish(ctx context.Context, msg protocol.OutboxMessage) error {
	select {
	case b.ch <- msg:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *MemoryBroker) Consume(ctx context.Context, handler func(context.Context, protocol.OutboxMessage) error) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-b.ch:
			if !ok {
				return nil
			}
			if err := handler(ctx, msg); err != nil {
				b.logger.Warn("memory broker handler failed", "attemptId", msg.AttemptID, "error", err)
			}
		}
	}
}

func (b *MemoryBroker) Close() error {
	b.once.Do(func() {
		close(b.ch)
	})
	return nil
}
