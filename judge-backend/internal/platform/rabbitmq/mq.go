package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

const (
	defaultPrefetchCount     = 2
	defaultPublishTimeout    = 5 * time.Second
	defaultNackBackoff       = 500 * time.Millisecond
	defaultReconnectInitial  = time.Second
	defaultReconnectMax      = 30 * time.Second
	defaultBackoffResetAfter = 5 * time.Second
	defaultShutdownWait      = 15 * time.Second
)

// Config 定义 RabbitMQ 连接与队列参数（对应 §4.2 ADR-02、§4.8.2、§4.8.6）。
type Config struct {
	URL            string
	QueueName      string
	PrefetchCount  int
	PublishTimeout time.Duration
	NackBackoff    time.Duration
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

// Delivery 表示一条支持延迟手动确认的队列消息，供并发槽位在 Claim/判题完成后再 Ack/Nack（对应 ISSUE-003）。
type Delivery struct {
	Message protocol.OutboxMessage
	Ack     func() error
	Nack    func(requeue bool) error
}

// DeliveryConsumer 扩展延迟确认能力，避免异步槽位派发前提前 ACK。
type DeliveryConsumer interface {
	Consumer
	ConsumeDeliveries(ctx context.Context, handler func(context.Context, Delivery)) error
}

type amqpConn interface {
	Channel() (amqpChan, error)
	IsClosed() bool
	Close() error
}

type amqpChan interface {
	QueueDeclare(name string, durable, autoDelete, exclusive, noWait bool, args amqp.Table) (amqp.Queue, error)
	Confirm(noWait bool) error
	NotifyPublish(confirm chan amqp.Confirmation) chan amqp.Confirmation
	PublishWithContext(ctx context.Context, exchange, key string, mandatory, immediate bool, msg amqp.Publishing) error
	Qos(prefetchCount, prefetchSize int, global bool) error
	Consume(queue, consumer string, autoAck, exclusive, noLocal, noWait bool, args amqp.Table) (<-chan amqp.Delivery, error)
	Cancel(consumer string, noWait bool) error
	IsClosed() bool
	Close() error
}

type realAMQPConn struct {
	conn *amqp.Connection
}

func (r *realAMQPConn) Channel() (amqpChan, error) {
	ch, err := r.conn.Channel()
	if err != nil {
		return nil, err
	}
	return &realAMQPChan{ch: ch}, nil
}

func (r *realAMQPConn) IsClosed() bool { return r.conn.IsClosed() }
func (r *realAMQPConn) Close() error   { return r.conn.Close() }

type realAMQPChan struct {
	ch *amqp.Channel
}

func (r *realAMQPChan) QueueDeclare(name string, durable, autoDelete, exclusive, noWait bool, args amqp.Table) (amqp.Queue, error) {
	return r.ch.QueueDeclare(name, durable, autoDelete, exclusive, noWait, args)
}

func (r *realAMQPChan) Confirm(noWait bool) error { return r.ch.Confirm(noWait) }

func (r *realAMQPChan) NotifyPublish(confirm chan amqp.Confirmation) chan amqp.Confirmation {
	return r.ch.NotifyPublish(confirm)
}

func (r *realAMQPChan) PublishWithContext(ctx context.Context, exchange, key string, mandatory, immediate bool, msg amqp.Publishing) error {
	return r.ch.PublishWithContext(ctx, exchange, key, mandatory, immediate, msg)
}

func (r *realAMQPChan) Qos(prefetchCount, prefetchSize int, global bool) error {
	return r.ch.Qos(prefetchCount, prefetchSize, global)
}

func (r *realAMQPChan) Consume(queue, consumer string, autoAck, exclusive, noLocal, noWait bool, args amqp.Table) (<-chan amqp.Delivery, error) {
	return r.ch.Consume(queue, consumer, autoAck, exclusive, noLocal, noWait, args)
}

func (r *realAMQPChan) Cancel(consumer string, noWait bool) error {
	return r.ch.Cancel(consumer, noWait)
}

func (r *realAMQPChan) IsClosed() bool { return r.ch.IsClosed() }
func (r *realAMQPChan) Close() error   { return r.ch.Close() }

func defaultDialAMQP(url string) (amqpConn, error) {
	conn, err := amqp.Dial(url)
	if err != nil {
		return nil, err
	}
	return &realAMQPConn{conn: conn}, nil
}

// Client 基于 amqp091-go 实现持久化队列、Publisher Confirm、延迟手动 ACK 与指数退避重连（对应 §4.2、ISSUE-003）。
type Client struct {
	cfg    Config
	logger *slog.Logger

	dialFn            func(url string) (amqpConn, error)
	reconnectInitial  time.Duration
	reconnectMax      time.Duration
	backoffResetAfter time.Duration
	shutdownWait      time.Duration
	consumerSeq       atomic.Uint64

	mu       sync.Mutex
	conn     amqpConn
	pubCh    amqpChan
	confirms <-chan amqp.Confirmation
}

// NewClient 初始化 RabbitMQ 客户端并声明持久化队列。
func NewClient(cfg Config, logger *slog.Logger) *Client {
	if cfg.PrefetchCount <= 0 {
		cfg.PrefetchCount = defaultPrefetchCount // P0 基线固定 2 个槽位（§4.8.6）
	}
	if cfg.PublishTimeout <= 0 {
		cfg.PublishTimeout = defaultPublishTimeout
	}
	if cfg.NackBackoff <= 0 {
		cfg.NackBackoff = defaultNackBackoff
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		cfg:               cfg,
		logger:            logger,
		dialFn:            defaultDialAMQP,
		reconnectInitial:  defaultReconnectInitial,
		reconnectMax:      defaultReconnectMax,
		backoffResetAfter: defaultBackoffResetAfter,
		shutdownWait:      defaultShutdownWait,
	}
}

func (c *Client) dial(url string) (amqpConn, error) {
	if c.dialFn != nil {
		return c.dialFn(url)
	}
	return defaultDialAMQP(url)
}

// resetPublishChannelLocked 必须在持有 c.mu 时调用：关闭旧 publish channel（可选连带关闭连接）避免句柄泄漏与 Confirm 错位。
func (c *Client) resetPublishChannelLocked(closeConn bool) {
	if c.pubCh != nil {
		_ = c.pubCh.Close()
		c.pubCh = nil
	}
	c.confirms = nil
	if closeConn && c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
}

func (c *Client) ensurePublishChannelLocked() error {
	if c.conn != nil && !c.conn.IsClosed() && c.pubCh != nil && !c.pubCh.IsClosed() && c.confirms != nil {
		return nil
	}

	// 先清理旧 Channel，防止重复创建导致泄漏。
	c.resetPublishChannelLocked(false)

	var ch amqpChan
	var err error
	if c.conn != nil && !c.conn.IsClosed() {
		ch, err = c.conn.Channel()
		if err != nil {
			// 旧连接已无法打开新通道，关闭旧连接后再重连。
			_ = c.conn.Close()
			c.conn = nil
		}
	} else if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}

	if c.conn == nil {
		conn, dialErr := c.dial(c.cfg.URL)
		if dialErr != nil {
			return fmt.Errorf("dial rabbitmq: %w", dialErr)
		}
		ch, err = conn.Channel()
		if err != nil {
			_ = conn.Close()
			return fmt.Errorf("open channel: %w", err)
		}
		c.conn = conn
	}

	if _, err := ch.QueueDeclare(c.cfg.QueueName, true, false, false, false, nil); err != nil {
		_ = ch.Close()
		c.resetPublishChannelLocked(true)
		return fmt.Errorf("declare durable queue: %w", err)
	}
	if err := ch.Confirm(false); err != nil {
		_ = ch.Close()
		c.resetPublishChannelLocked(true)
		return fmt.Errorf("enable publisher confirm: %w", err)
	}
	c.pubCh = ch
	c.confirms = ch.NotifyPublish(make(chan amqp.Confirmation, 1))
	return nil
}

// Publish 发送持久化消息并串行持有通道锁直至 Broker Publisher Confirm 完成；
// 若发布失败或等待 Confirm 超时，立即关闭并重建 Channel 防止迟到 Confirmation 错位污染下一次发布（ISSUE-003）。
func (c *Client) Publish(ctx context.Context, msg protocol.OutboxMessage) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal outbox message: %w", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.ensurePublishChannelLocked(); err != nil {
		return err
	}

	pubCtx, cancel := context.WithTimeout(ctx, c.cfg.PublishTimeout)
	defer cancel()

	if err := c.pubCh.PublishWithContext(pubCtx, "", c.cfg.QueueName, false, false, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		MessageId:    msg.EventID,
		Timestamp:    msg.CreatedAt,
		Body:         body,
	}); err != nil {
		c.resetPublishChannelLocked(c.conn != nil && c.conn.IsClosed())
		return fmt.Errorf("publish message: %w", err)
	}

	select {
	case confirm, ok := <-c.confirms:
		if !ok {
			c.resetPublishChannelLocked(c.conn != nil && c.conn.IsClosed())
			return errors.New("rabbitmq publisher confirm channel closed")
		}
		if !confirm.Ack {
			return errors.New("rabbitmq publisher confirm nack")
		}
		return nil
	case <-pubCtx.Done():
		// 超时后销毁旧 Channel，彻底丢弃可能迟到的 Broker Confirmation。
		c.resetPublishChannelLocked(false)
		return fmt.Errorf("wait publisher confirm: %w", pubCtx.Err())
	}
}

// Consume 持续同步消费队列消息，仅在 handler 返回 nil 时发送手动 ACK；断线后指数退避重连，恢复健康后重置退避。
func (c *Client) Consume(ctx context.Context, handler func(context.Context, protocol.OutboxMessage) error) error {
	return c.ConsumeDeliveries(ctx, func(msgCtx context.Context, d Delivery) {
		if err := handler(msgCtx, d.Message); err != nil {
			if nerr := d.Nack(true); nerr != nil && msgCtx.Err() == nil {
				c.logger.Warn("nack delivery failed", "attemptId", d.Message.AttemptID, "error", nerr)
			}
			return
		}
		if err := d.Ack(); err != nil && msgCtx.Err() == nil {
			c.logger.Warn("ack delivery failed", "attemptId", d.Message.AttemptID, "error", err)
		}
	})
}

// ConsumeDeliveries 持续消费并将 Ack/Nack 句柄交由调用方在异步槽位执行完成后再确认（对应 ISSUE-003）。
func (c *Client) ConsumeDeliveries(ctx context.Context, handler func(context.Context, Delivery)) error {
	backoff := c.reconnectInitial
	if backoff <= 0 {
		backoff = defaultReconnectInitial
	}
	maxBackoff := c.reconnectMax
	if maxBackoff <= 0 {
		maxBackoff = defaultReconnectMax
	}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		connectedAt := time.Time{}
		progressed := false
		err := c.consumeOnce(ctx, handler, func() {
			if connectedAt.IsZero() {
				connectedAt = time.Now()
			}
		}, func() {
			progressed = true
		})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if progressed || (!connectedAt.IsZero() && time.Since(connectedAt) >= c.backoffResetAfter) {
			backoff = c.reconnectInitial
			if backoff <= 0 {
				backoff = defaultReconnectInitial
			}
		}
		c.logger.Warn("rabbitmq consumer disconnected, reconnecting", "error", err, "backoff", backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

func (c *Client) consumeOnce(
	ctx context.Context,
	handler func(context.Context, Delivery),
	onConnected func(),
	onProgress func(),
) error {
	conn, err := c.dial(c.cfg.URL)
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

	consumerTag := fmt.Sprintf("oj-worker-%d-%d", time.Now().UnixNano(), c.consumerSeq.Add(1))
	deliveries, err := ch.Consume(c.cfg.QueueName, consumerTag, false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("start consume: %w", err)
	}
	if onConnected != nil {
		onConnected()
	}

	var chMu sync.Mutex
	var inFlight sync.WaitGroup
	waitInFlight := func(limit time.Duration) {
		done := make(chan struct{})
		go func() {
			inFlight.Wait()
			close(done)
		}()
		if limit <= 0 {
			<-done
			return
		}
		timer := time.NewTimer(limit)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		}
	}

	for {
		select {
		case <-ctx.Done():
			chMu.Lock()
			_ = ch.Cancel(consumerTag, false)
			chMu.Unlock()
			waitInFlight(c.shutdownWait)
			return ctx.Err()
		case d, ok := <-deliveries:
			if !ok {
				return errors.New("delivery channel closed")
			}
			if onProgress != nil {
				onProgress()
			}
			var msg protocol.OutboxMessage
			if err := json.Unmarshal(d.Body, &msg); err != nil {
				c.logger.Error("invalid outbox message payload, rejecting without requeue", "error", err)
				chMu.Lock()
				rerr := d.Reject(false)
				chMu.Unlock()
				if rerr != nil {
					c.logger.Warn("reject invalid delivery failed", "error", rerr)
				}
				continue
			}

			rawDelivery := d
			var finishOnce sync.Once
			inFlight.Add(1)

			del := Delivery{
				Message: msg,
				Ack: func() error {
					var ackErr error
					finishOnce.Do(func() {
						defer inFlight.Done()
						chMu.Lock()
						ackErr = rawDelivery.Ack(false)
						chMu.Unlock()
					})
					return ackErr
				},
				Nack: func(requeue bool) error {
					var nackErr error
					finishOnce.Do(func() {
						defer inFlight.Done()
						// 对 requeue Nack 施加有限退避，防止故障期高频重投热循环风暴（ISSUE-003）。
						if requeue && c.cfg.NackBackoff > 0 {
							timer := time.NewTimer(c.cfg.NackBackoff)
							select {
							case <-timer.C:
							case <-ctx.Done():
								timer.Stop()
							}
						}
						chMu.Lock()
						nackErr = rawDelivery.Nack(false, requeue)
						chMu.Unlock()
					})
					return nackErr
				},
			}
			handler(ctx, del)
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
	c.confirms = nil
	if c.conn != nil {
		err := c.conn.Close()
		c.conn = nil
		return err
	}
	return nil
}
