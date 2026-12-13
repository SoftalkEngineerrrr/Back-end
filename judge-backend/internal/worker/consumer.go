package worker

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/rabbitmq"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// QueueConsumer 管理固定数量的执行槽位并消费 RabbitMQ 任务（对应 P01、§4.2、§4.8.6、ISSUE-003）。
// 领取消息前必须先获得空闲槽位，且 Ack/Nack 严格下沉至槽位 goroutine 完成 Claim/判题之后执行，严禁提前 ACK。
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
	if logger == nil {
		logger = slog.Default()
	}
	return &QueueConsumer{
		mq:           mq,
		orchestrator: orchestrator,
		slots:        make(chan struct{}, slotCount),
		logger:       logger,
	}
}

// Run 启动消费者并在收到停止信号后等待当前槽位执行完成（对应 §9.2 优雅停机、ISSUE-003）。
func (c *QueueConsumer) Run(ctx context.Context) error {
	if dc, ok := c.mq.(rabbitmq.DeliveryConsumer); ok {
		err := dc.ConsumeDeliveries(ctx, func(msgCtx context.Context, del rabbitmq.Delivery) {
			// 先获取空闲槽位再派发，避免 goroutine 数量失控。
			select {
			case c.slots <- struct{}{}:
			case <-msgCtx.Done():
				// 停机阶段未开始处理的消息必须重投，禁止提前 ACK。
				if nerr := del.Nack(true); nerr != nil && msgCtx.Err() == nil {
					c.logger.Warn("nack delivery during shutdown failed", "attemptId", del.Message.AttemptID, "error", nerr)
				}
				return
			}

			c.wg.Add(1)
			go func() {
				defer func() {
					<-c.slots
					c.wg.Done()
				}()
				jErr := c.orchestrator.Judge(msgCtx, del.Message)
				if jErr == nil || errors.Is(jErr, errAttemptReported) {
					if aerr := del.Ack(); aerr != nil && msgCtx.Err() == nil {
						c.logger.Warn("ack delivery failed", "attemptId", del.Message.AttemptID, "error", aerr)
					}
					return
				}
				c.logger.Warn("judge orchestrator finished with retryable error, nacking delivery", "attemptId", del.Message.AttemptID, "error", jErr)
				if nerr := del.Nack(true); nerr != nil && msgCtx.Err() == nil {
					c.logger.Warn("nack delivery failed", "attemptId", del.Message.AttemptID, "error", nerr)
				}
			}()
		})
		c.wg.Wait()
		return err
	}

	// 回退路径（仅当注入不实现 DeliveryConsumer 的自定义 Consumer 时）：
	// 同步执行完 Judge 再返回结果，确保外层 Consumer 同样不会提前 ACK。
	err := c.mq.Consume(ctx, func(msgCtx context.Context, msg protocol.OutboxMessage) error {
		select {
		case c.slots <- struct{}{}:
		case <-msgCtx.Done():
			return msgCtx.Err()
		}
		defer func() { <-c.slots }()

		jErr := c.orchestrator.Judge(msgCtx, msg)
		if jErr == nil || errors.Is(jErr, errAttemptReported) {
			return nil
		}
		c.logger.Warn("judge orchestrator finished with retryable error", "attemptId", msg.AttemptID, "error", jErr)
		return jErr
	})
	c.wg.Wait()
	return err
}
