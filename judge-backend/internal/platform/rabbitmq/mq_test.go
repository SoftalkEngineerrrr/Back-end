package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

type fakeAcknowledger struct {
	mu      sync.Mutex
	acks    int
	nacks   int
	requeue []bool
	rejects int
	ackCh   chan struct{}
	nackCh  chan struct{}
}

func newFakeAcknowledger() *fakeAcknowledger {
	return &fakeAcknowledger{
		ackCh:  make(chan struct{}, 10),
		nackCh: make(chan struct{}, 10),
	}
}

func (a *fakeAcknowledger) Ack(_ uint64, _ bool) error {
	a.mu.Lock()
	a.acks++
	a.mu.Unlock()
	select {
	case a.ackCh <- struct{}{}:
	default:
	}
	return nil
}

func (a *fakeAcknowledger) Nack(_ uint64, _ bool, requeue bool) error {
	a.mu.Lock()
	a.nacks++
	a.requeue = append(a.requeue, requeue)
	a.mu.Unlock()
	select {
	case a.nackCh <- struct{}{}:
	default:
	}
	return nil
}

func (a *fakeAcknowledger) Reject(_ uint64, _ bool) error {
	a.mu.Lock()
	a.rejects++
	a.mu.Unlock()
	return nil
}

type fakeAMQPChan struct {
	mu         sync.Mutex
	closed     bool
	closeCount int
	confirms   chan amqp.Confirmation
	deliveries chan amqp.Delivery
	publishFn  func(ctx context.Context, msg amqp.Publishing, confirms chan amqp.Confirmation) error
	canceled   bool
}

func newFakeAMQPChan() *fakeAMQPChan {
	return &fakeAMQPChan{
		deliveries: make(chan amqp.Delivery, 8),
	}
}

func (c *fakeAMQPChan) QueueDeclare(name string, _, _, _, _ bool, _ amqp.Table) (amqp.Queue, error) {
	return amqp.Queue{Name: name}, nil
}

func (c *fakeAMQPChan) Confirm(_ bool) error { return nil }

func (c *fakeAMQPChan) NotifyPublish(confirm chan amqp.Confirmation) chan amqp.Confirmation {
	c.mu.Lock()
	c.confirms = confirm
	c.mu.Unlock()
	return confirm
}

func (c *fakeAMQPChan) PublishWithContext(ctx context.Context, _, _ string, _, _ bool, msg amqp.Publishing) error {
	c.mu.Lock()
	fn := c.publishFn
	confirms := c.confirms
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, msg, confirms)
	}
	confirms <- amqp.Confirmation{DeliveryTag: 1, Ack: true}
	return nil
}

func (c *fakeAMQPChan) Qos(_, _ int, _ bool) error { return nil }

func (c *fakeAMQPChan) Consume(_, _ string, _, _, _, _ bool, _ amqp.Table) (<-chan amqp.Delivery, error) {
	return c.deliveries, nil
}

func (c *fakeAMQPChan) Cancel(_ string, _ bool) error {
	c.mu.Lock()
	c.canceled = true
	c.mu.Unlock()
	return nil
}

func (c *fakeAMQPChan) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *fakeAMQPChan) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.closeCount++
	return nil
}

type fakeAMQPConn struct {
	mu         sync.Mutex
	closed     bool
	closeCount int
	channelFn  func() (amqpChan, error)
}

func (c *fakeAMQPConn) Channel() (amqpChan, error) {
	c.mu.Lock()
	fn := c.channelFn
	c.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return newFakeAMQPChan(), nil
}

func (c *fakeAMQPConn) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *fakeAMQPConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.closeCount++
	return nil
}

func TestClient_Publish_ConfirmTimeoutRebuildsChannel(t *testing.T) {
	var chCount atomic.Int32
	ch1 := newFakeAMQPChan()
	ch2 := newFakeAMQPChan()

	// ch1: 第一次发布超时不回 confirm，随后模拟迟到的 Nack 塞进旧 confirms
	ch1.publishFn = func(_ context.Context, _ amqp.Publishing, confirms chan amqp.Confirmation) error {
		go func() {
			time.Sleep(40 * time.Millisecond)
			select {
			case confirms <- amqp.Confirmation{DeliveryTag: 1, Ack: false}:
			default:
			}
		}()
		return nil
	}
	// ch2: 重建后的通道正常返回 Ack
	ch2.publishFn = func(_ context.Context, _ amqp.Publishing, confirms chan amqp.Confirmation) error {
		confirms <- amqp.Confirmation{DeliveryTag: 1, Ack: true}
		return nil
	}

	conn := &fakeAMQPConn{
		channelFn: func() (amqpChan, error) {
			if chCount.Add(1) == 1 {
				return ch1, nil
			}
			return ch2, nil
		},
	}

	client := NewClient(Config{
		URL:            "amqp://fake",
		QueueName:      "judge.test",
		PublishTimeout: 15 * time.Millisecond,
	}, discardLogger())
	client.dialFn = func(_ string) (amqpConn, error) { return conn, nil }

	err := client.Publish(context.Background(), protocol.OutboxMessage{EventID: "e1", AttemptID: "1"})
	if err == nil {
		t.Fatal("expected publish confirm timeout error on first publish")
	}
	if !ch1.IsClosed() {
		t.Fatal("expected ch1 to be closed immediately after confirm timeout")
	}

	// 等待旧通道迟到的 Nack 写入后，第二次 Publish 必须使用新通道 ch2 且不受旧 Nack 污染。
	time.Sleep(60 * time.Millisecond)
	if err := client.Publish(context.Background(), protocol.OutboxMessage{EventID: "e2", AttemptID: "2"}); err != nil {
		t.Fatalf("second publish failed (stale confirmation leaked?): %v", err)
	}
	if chCount.Load() != 2 {
		t.Fatalf("channel count = %d, want 2", chCount.Load())
	}
}

func TestClient_Publish_ReconnectClosesOldConn(t *testing.T) {
	firstConn := &fakeAMQPConn{
		channelFn: func() (amqpChan, error) {
			return nil, errors.New("broken transport")
		},
	}
	secondCh := newFakeAMQPChan()
	secondConn := &fakeAMQPConn{
		channelFn: func() (amqpChan, error) {
			return secondCh, nil
		},
	}

	var dials atomic.Int32
	client := NewClient(Config{URL: "amqp://fake", QueueName: "judge.test"}, discardLogger())
	client.dialFn = func(_ string) (amqpConn, error) {
		if dials.Add(1) == 1 {
			return secondConn, nil
		}
		return secondConn, nil
	}
	// 注入一个未标记 closed 但已损坏的旧连接
	client.conn = firstConn

	if err := client.Publish(context.Background(), protocol.OutboxMessage{EventID: "e1", AttemptID: "1"}); err != nil {
		t.Fatalf("expected reconnect publish to succeed, got: %v", err)
	}
	if !firstConn.IsClosed() {
		t.Fatal("expected old connection to be closed before re-dialing")
	}
}

func TestClient_ConsumeDeliveries_DeferredAckAndNackBackoff(t *testing.T) {
	ch := newFakeAMQPChan()
	conn := &fakeAMQPConn{
		channelFn: func() (amqpChan, error) { return ch, nil },
	}
	client := NewClient(Config{
		URL:         "amqp://fake",
		QueueName:   "judge.test",
		NackBackoff: 60 * time.Millisecond,
	}, discardLogger())
	client.dialFn = func(_ string) (amqpConn, error) { return conn, nil }
	client.shutdownWait = 500 * time.Millisecond

	body, _ := json.Marshal(protocol.OutboxMessage{EventID: "e1", AttemptID: "42"})
	ack := newFakeAcknowledger()
	ch.deliveries <- amqp.Delivery{Body: body, Acknowledger: ack}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var nackElapsed time.Duration
	done := make(chan error, 1)
	go func() {
		done <- client.ConsumeDeliveries(ctx, func(_ context.Context, d Delivery) {
			// 在显式调用 Ack/Nack 之前，消息绝不能提前被确认。
			ack.mu.Lock()
			preAcks := ack.acks
			preNacks := ack.nacks
			ack.mu.Unlock()
			if preAcks != 0 || preNacks != 0 {
				t.Errorf("delivery acknowledged prematurely: acks=%d nacks=%d", preAcks, preNacks)
			}
			start := time.Now()
			_ = d.Nack(true)
			nackElapsed = time.Since(start)
			cancel()
		})
	}()

	select {
	case <-ack.nackCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for nack")
	}
	<-done

	if nackElapsed < 50*time.Millisecond {
		t.Fatalf("expected nack backoff >= 50ms, got %v", nackElapsed)
	}
	ack.mu.Lock()
	defer ack.mu.Unlock()
	if ack.acks != 0 || ack.nacks != 1 || len(ack.requeue) != 1 || !ack.requeue[0] {
		t.Fatalf("unexpected ack state: acks=%d nacks=%d requeue=%v", ack.acks, ack.nacks, ack.requeue)
	}
}

func TestClient_Consume_ResetsBackoffAfterProgress(t *testing.T) {
	var dialTimes []time.Time
	var dialMu sync.Mutex
	var attempt atomic.Int32

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := NewClient(Config{
		URL:         "amqp://fake",
		QueueName:   "judge.test",
		NackBackoff: 5 * time.Millisecond,
	}, discardLogger())
	client.reconnectInitial = 15 * time.Millisecond
	client.reconnectMax = 120 * time.Millisecond
	client.backoffResetAfter = 5 * time.Second

	client.dialFn = func(_ string) (amqpConn, error) {
		dialMu.Lock()
		dialTimes = append(dialTimes, time.Now())
		dialMu.Unlock()

		n := attempt.Add(1)
		switch n {
		case 1, 2:
			// 前两次连接失败，退避增长：15ms -> 30ms
			return nil, errors.New("dial failed")
		case 3:
			// 第三次连接成功并消费一条消息后断开，退避必须重置回 15ms
			ch := newFakeAMQPChan()
			body, _ := json.Marshal(protocol.OutboxMessage{EventID: "ok", AttemptID: "99"})
			ch.deliveries <- amqp.Delivery{Body: body, Acknowledger: newFakeAcknowledger()}
			close(ch.deliveries)
			return &fakeAMQPConn{channelFn: func() (amqpChan, error) { return ch, nil }}, nil
		default:
			cancel()
			return nil, errors.New("done")
		}
	}

	_ = client.Consume(ctx, func(_ context.Context, _ protocol.OutboxMessage) error {
		return nil
	})

	dialMu.Lock()
	defer dialMu.Unlock()
	if len(dialTimes) < 4 {
		t.Fatalf("expected at least 4 dial attempts, got %d", len(dialTimes))
	}
	// 第 3 次（成功后断开）到第 4 次的间隔应接近 reset 后的 15ms，远小于未重置时的 60ms。
	gapAfterReset := dialTimes[3].Sub(dialTimes[2])
	if gapAfterReset > 50*time.Millisecond {
		t.Fatalf("expected backoff to reset after progress (<=50ms), got %v", gapAfterReset)
	}
}

func TestMemoryBroker_ConcurrentPublishCloseNoPanic(t *testing.T) {
	broker := NewMemoryBroker(8, discardLogger())
	broker.nackBackoff = 5 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var nacked atomic.Bool
		_ = broker.ConsumeDeliveries(ctx, func(_ context.Context, d Delivery) {
			if nacked.CompareAndSwap(false, true) {
				_ = d.Nack(true)
				return
			}
			_ = d.Ack()
		})
	}()

	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = broker.Publish(context.Background(), protocol.OutboxMessage{AttemptID: "1"})
			}
		}()
	}

	time.Sleep(15 * time.Millisecond)
	_ = broker.Close()
	cancel()
	wg.Wait()

	if err := broker.Publish(context.Background(), protocol.OutboxMessage{AttemptID: "after-close"}); !errors.Is(err, ErrBrokerClosed) {
		t.Fatalf("expected ErrBrokerClosed after Close, got %v", err)
	}
}
