package rabbitmq

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// ErrBrokerClosed 表示内存队列已关闭，无法继续发布消息。
var ErrBrokerClosed = errors.New("memory broker closed")

// MemoryBroker 实现与 RabbitMQ 相同的 Publisher/Consumer/DeliveryConsumer 窄接口，仅用于单机 EMBED_WORKER=true 联调与集成测试。
type MemoryBroker struct {
	ch          chan protocol.OutboxMessage
	done        chan struct{}
	logger      *slog.Logger
	nackBackoff time.Duration
	once        sync.Once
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
		ch:          make(chan protocol.OutboxMessage, bufSize),
		done:        make(chan struct{}),
		logger:      logger,
		nackBackoff: 50 * time.Millisecond,
	}
}

func (b *MemoryBroker) Publish(ctx context.Context, msg protocol.OutboxMessage) error {
	select {
	case <-b.done:
		return ErrBrokerClosed
	default:
	}
	select {
	case <-b.done:
		return ErrBrokerClosed
	case <-ctx.Done():
		return ctx.Err()
	case b.ch <- msg:
		return nil
	}
}

func (b *MemoryBroker) Consume(ctx context.Context, handler func(context.Context, protocol.OutboxMessage) error) error {
	return b.ConsumeDeliveries(ctx, func(msgCtx context.Context, d Delivery) {
		if err := handler(msgCtx, d.Message); err != nil {
			b.logger.Warn("memory broker handler failed", "attemptId", d.Message.AttemptID, "error", err)
			_ = d.Nack(true)
			return
		}
		_ = d.Ack()
	})
}

func (b *MemoryBroker) ConsumeDeliveries(ctx context.Context, handler func(context.Context, Delivery)) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-b.done:
			return nil
		case msg := <-b.ch:
			current := msg
			var once sync.Once
			del := Delivery{
				Message: current,
				Ack: func() error {
					once.Do(func() {})
					return nil
				},
				Nack: func(requeue bool) error {
					once.Do(func() {
						if !requeue {
							return
						}
						go func() {
							if b.nackBackoff > 0 {
								timer := time.NewTimer(b.nackBackoff)
								select {
								case <-timer.C:
								case <-b.done:
									timer.Stop()
									return
								case <-ctx.Done():
									timer.Stop()
									return
								}
							}
							select {
							case b.ch <- current:
							case <-b.done:
							case <-ctx.Done():
							}
						}()
					})
					return nil
				},
			}
			handler(ctx, del)
		}
	}
}

func (b *MemoryBroker) Close() error {
	b.once.Do(func() {
		close(b.done)
	})
	return nil
}
