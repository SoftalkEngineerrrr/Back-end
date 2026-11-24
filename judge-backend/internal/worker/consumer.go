package worker

import (
	"context"
	"log/slog"
	"sync"

	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/rabbitmq"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// QueueConsumer 管理固定数量的执行槽位并消费 RabbitMQ 任务（对应 P01、§4.2、§4.8.6）。
// 领取消息前必须先获得空闲槽位，禁止 goroutine 并发数失控。
type QueueConsumer struct {
	mq           rabbitmq.Consumer
	orchestrator *JudgeOrchestrator
	slots        chan struct{}
	logger       *slog.Logger
	wg           sync.WaitGroup
}

// NewQueueConsumer 构造有界并发队列消费者（P0 基线 slots=2）。
func NewQueueConsumer(mq rabbitmq.Consumer, orchestrator *JudgeOrchestrator, slotCount int, logger *slog.Logger) *QueueConsumer {
	if slotCount <= 0 {
		slotCount = 2
	}
	return &QueueConsumer{
		mq:           mq,
		orchestrator: orchestrator,
		slots:        make(chan struct{}, slotCount),
		logger:       logger,
	}
}

// Run 启动消费者并在收到停止信号后等待当前槽位执行完成（对应 §9.2 优雅停机）。
func (c *QueueConsumer) Run(ctx context.Context) error {
	err := c.mq.Consume(ctx, func(msgCtx context.Context, msg protocol.OutboxMessage) error {
		// 先获取空闲槽位，再派发执行与 ACK（§4.2、§4.8.3）
		select {
		case c.slots <- struct{}{}:
		case <-msgCtx.Done():
			return msgCtx.Err()
		}

		c.wg.Add(1)
		go func() {
			defer func() {
				<-c.slots
				c.wg.Done()
			}()
			if err := c.orchestrator.Judge(msgCtx, msg); err != nil {
				c.logger.Warn("judge orchestrator finished with error", "attemptId", msg.AttemptID, "error", err)
			}
		}()
		return nil
	})
	c.wg.Wait()
	return err
}
