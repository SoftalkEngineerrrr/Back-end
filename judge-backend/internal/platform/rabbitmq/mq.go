package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// Config 定义 RabbitMQ 连接与队列参数（对应 §4.2 ADR-02、§4.8.2、§4.8.6）。
type Config struct {
	URL            string
	QueueName      string
	PrefetchCount  int
	PublishTimeout time.Duration
}

// Publisher 定义主应用 Outbox 投递器使用的窄接口（对应 P01、§4.2）。
type Publisher interface {
	Publish(ctx context.Context, msg protocol.OutboxMessage) error
	Close() error
}

// Consumer 定义 Worker 使用的队列消费接口（对应 §4.2、§4.8.3）。
type Consumer interface {
	Consume(ctx context.Context, handler func(context.Context, protocol.OutboxMessage) error) error
	Close() error
}

// Client 基于 amqp091-go 实现持久化队列、Publisher Confirm、手动 ACK 与指数退避重连（对应 §4.2）。
type Client struct {
	cfg    Config
	logger *slog.Logger

	mu       sync.Mutex
	conn     *amqp.Connection
	pubCh    *amqp.Channel
	confirms <-chan amqp.Confirmation
}

// NewClient 初始化 RabbitMQ 客户端并声明持久化队列。
func NewClient(cfg Config, logger *slog.Logger) *Client {
	if cfg.PrefetchCount <= 0 {
		cfg.PrefetchCount = 2 // P0 基线固定 2 个槽位（§4.8.6）
	}
	if cfg.PublishTimeout <= 0 {
		cfg.PublishTimeout = 5 * time.Second
	}
	return &Client{
		cfg:    cfg,
		logger: logger,
	}
}

func (c *Client) ensurePublishChannel() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn != nil && !c.conn.IsClosed() && c.pubCh != nil && !c.pubCh.IsClosed() {
		return nil
	}

	conn, err := amqp.Dial(c.cfg.URL)
	if err != nil {
		return fmt.Errorf("dial rabbitmq: %w", err)
	}
	ch, err := conn.Channel()
	if err != nil {
		// 初始化失败清理连接，主错误已返回。
		_ = conn.Close()
		return fmt.Errorf("open channel: %w", err)
	}
	if _, err := ch.QueueDeclare(c.cfg.QueueName, true, false, false, false, nil); err != nil {
		// 初始化失败清理通道与连接，主错误已返回。
		_ = ch.Close()
		_ = conn.Close()
		return fmt.Errorf("declare durable queue: %w", err)
	}
	if err := ch.Confirm(false); err != nil {
		// 初始化失败清理通道与连接，主错误已返回。
		_ = ch.Close()
		_ = conn.Close()
		return fmt.Errorf("enable publisher confirm: %w", err)
	}
	c.conn = conn
	c.pubCh = ch
	c.confirms = ch.NotifyPublish(make(chan amqp.Confirmation, 1))
	return nil
}

// Publish 发送持久化消息并等待 Broker Publisher Confirm（对应 §4.8.2、S01）。
func (c *Client) Publish(ctx context.Context, msg protocol.OutboxMessage) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal outbox message: %w", err)
	}
	if err := c.ensurePublishChannel(); err != nil {
		return err
	}

	c.mu.Lock()
	ch := c.pubCh
	confirms := c.confirms
	c.mu.Unlock()

	pubCtx, cancel := context.WithTimeout(ctx, c.cfg.PublishTimeout)
	defer cancel()

	if err := ch.PublishWithContext(pubCtx, "", c.cfg.QueueName, false, false, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		MessageId:    msg.EventID,
		Timestamp:    msg.CreatedAt,
		Body:         body,
	}); err != nil {
		return fmt.Errorf("publish message: %w", err)
	}

	select {
	case confirm, ok := <-confirms:
		if !ok || !confirm.Ack {
			return errors.New("rabbitmq publisher confirm nack")
		}
		return nil
	case <-pubCtx.Done():
		return fmt.Errorf("wait publisher confirm: %w", pubCtx.Err())
	}
}

// Consume 持续消费队列消息，仅在 handler 返回 nil 时发送手动 ACK；断线后指数退避重连（对应 §4.2、§4.8.3）。
func (c *Client) Consume(ctx context.Context, handler func(context.Context, protocol.OutboxMessage) error) error {
	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := c.consumeOnce(ctx, handler)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.logger.Warn("rabbitmq consumer disconnected, reconnecting", "error", err, "backoff", backoff)
		select {
		case <-time.After(backoff):
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *Client) consumeOnce(ctx context.Context, handler func(context.Context, protocol.OutboxMessage) error) error {
	conn, err := amqp.Dial(c.cfg.URL)
	if err != nil {
		return fmt.Errorf("dial rabbitmq consumer: %w", err)
	}
	defer conn.Close()

	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("open consumer channel: %w", err)
	}
	defer ch.Close()

	if _, err := ch.QueueDeclare(c.cfg.QueueName, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare queue: %w", err)
	}
	if err := ch.Qos(c.cfg.PrefetchCount, 0, false); err != nil {
		return fmt.Errorf("set qos prefetch: %w", err)
	}

	deliveries, err := ch.Consume(c.cfg.QueueName, "", false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("start consume: %w", err)
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case d, ok := <-deliveries:
			if !ok {
				return errors.New("delivery channel closed")
			}
			var msg protocol.OutboxMessage
			if err := json.Unmarshal(d.Body, &msg); err != nil {
				c.logger.Error("invalid outbox message payload, rejecting without requeue", "error", err)
				if rerr := d.Reject(false); rerr != nil {
					c.logger.Warn("reject invalid delivery failed", "error", rerr)
				}
				continue
			}
			if err := handler(ctx, msg); err != nil {
				// 内部 API 不可用或槽位异常时延迟重投，避免紧密重试（§4.8.3）
				if nerr := d.Nack(false, true); nerr != nil {
					c.logger.Warn("nack delivery failed", "error", nerr)
				}
				continue
			}
			if err := d.Ack(false); err != nil {
				return fmt.Errorf("ack delivery: %w", err)
			}
		}
	}
}

// Close 关闭发布通道与连接。
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pubCh != nil {
		if err := c.pubCh.Close(); err != nil && c.logger != nil {
			c.logger.Warn("close rabbitmq publish channel failed", "error", err)
		}
		c.pubCh = nil
	}
	if c.conn != nil {
		err := c.conn.Close()
		c.conn = nil
		return err
	}
	return nil
}
