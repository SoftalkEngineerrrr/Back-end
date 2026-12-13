package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/rabbitmq"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

type fakeDeliveryConsumer struct {
	deliveries chan rabbitmq.Delivery
}

func (f *fakeDeliveryConsumer) Consume(_ context.Context, _ func(context.Context, protocol.OutboxMessage) error) error {
	return errors.New("unexpected fallback Consume call")
}

func (f *fakeDeliveryConsumer) ConsumeDeliveries(ctx context.Context, handler func(context.Context, rabbitmq.Delivery)) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case d, ok := <-f.deliveries:
			if !ok {
				return nil
			}
			handler(ctx, d)
		}
	}
}

func (f *fakeDeliveryConsumer) Close() error { return nil }

func TestQueueConsumer_NoPrematureAck(t *testing.T) {
	claimResp, artifacts := newBaseClaimResponse()
	started := make(chan struct{})
	release := make(chan struct{})

	client := &fakeJudgeClient{claimResp: claimResp, artifacts: artifacts}
	sandbox := &fakeSandbox{
		compileFn: func(workDir string) (*CompileResult, error) {
			close(started)
			<-release
			return &CompileResult{Succeeded: true, BinaryPath: filepath.Join(workDir, "main")}, nil
		},
		runFn: func(callIdx int, workDir string) (*RunResult, error) {
			outs := []string{"3\n", "30\n", "10\n"}
			p, err := writeFakeStdout(workDir, outs[callIdx-1])
			return &RunResult{OutputPath: p}, err
		},
	}

	orch := NewJudgeOrchestrator("w-test", client, sandbox, DefaultOutputChecker{}, discardLogger())
	mq := &fakeDeliveryConsumer{deliveries: make(chan rabbitmq.Delivery, 1)}
	consumer := NewQueueConsumer(mq, orch, 2, discardLogger())

	var acked, nacked atomic.Bool
	ackDone := make(chan struct{})
	mq.deliveries <- rabbitmq.Delivery{
		Message: protocol.OutboxMessage{AttemptID: "100"},
		Ack: func() error {
			acked.Store(true)
			close(ackDone)
			return nil
		},
		Nack: func(_ bool) error {
			nacked.Store(true)
			return nil
		},
	}
	close(mq.deliveries)

	runDone := make(chan error, 1)
	go func() {
		runDone <- consumer.Run(context.Background())
	}()

	<-started
	// 判题尚在执行期间，绝对不允许提前 ACK 或 NACK（ISSUE-003）。
	time.Sleep(30 * time.Millisecond)
	if acked.Load() || nacked.Load() {
		t.Fatalf("delivery settled prematurely before Judge finished: acked=%v nacked=%v", acked.Load(), nacked.Load())
	}

	close(release)
	select {
	case <-ackDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Ack after Judge completion")
	}
	<-runDone

	if !acked.Load() || nacked.Load() {
		t.Fatalf("expected Ack only after completion, got acked=%v nacked=%v", acked.Load(), nacked.Load())
	}
}

func TestQueueConsumer_Claim503TriggersNack_Claim409TriggersAck(t *testing.T) {
	t.Run("503 triggers Nack with requeue", func(t *testing.T) {
		client := &fakeJudgeClient{
			claimErr: &APIError{Method: http.MethodPost, Path: "/internal/v1/attempts/1/claim", StatusCode: http.StatusServiceUnavailable, Body: "db down"},
		}
		orch := NewJudgeOrchestrator("w-test", client, &fakeSandbox{}, DefaultOutputChecker{}, discardLogger())
		mq := &fakeDeliveryConsumer{deliveries: make(chan rabbitmq.Delivery, 1)}
		consumer := NewQueueConsumer(mq, orch, 2, discardLogger())

		var acked, nacked, requeued atomic.Bool
		mq.deliveries <- rabbitmq.Delivery{
			Message: protocol.OutboxMessage{AttemptID: "1"},
			Ack:     func() error { acked.Store(true); return nil },
			Nack:    func(req bool) error { nacked.Store(true); requeued.Store(req); return nil },
		}
		close(mq.deliveries)

		_ = consumer.Run(context.Background())
		if acked.Load() || !nacked.Load() || !requeued.Load() {
			t.Fatalf("503 claim should Nack(true), got acked=%v nacked=%v requeued=%v", acked.Load(), nacked.Load(), requeued.Load())
		}
	})

	t.Run("409 triggers Ack discard", func(t *testing.T) {
		client := &fakeJudgeClient{
			claimErr: &APIError{Method: http.MethodPost, Path: "/internal/v1/attempts/1/claim", StatusCode: http.StatusConflict, Body: "already claimed"},
		}
		orch := NewJudgeOrchestrator("w-test", client, &fakeSandbox{}, DefaultOutputChecker{}, discardLogger())
		mq := &fakeDeliveryConsumer{deliveries: make(chan rabbitmq.Delivery, 1)}
		consumer := NewQueueConsumer(mq, orch, 2, discardLogger())

		var acked, nacked atomic.Bool
		mq.deliveries <- rabbitmq.Delivery{
			Message: protocol.OutboxMessage{AttemptID: "1"},
			Ack:     func() error { acked.Store(true); return nil },
			Nack:    func(_ bool) error { nacked.Store(true); return nil },
		}
		close(mq.deliveries)

		_ = consumer.Run(context.Background())
		if !acked.Load() || nacked.Load() {
			t.Fatalf("409 claim should Ack discard, got acked=%v nacked=%v", acked.Load(), nacked.Load())
		}
	})
}

func TestHTTPJudgeClient_DrainAndTypedAPIError(t *testing.T) {
	var mu sync.Mutex
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		cur := calls
		mu.Unlock()
		switch {
		case r.URL.Path == "/internal/v1/attempts/409/claim":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"code":"CONFLICT"}`))
		case r.URL.Path == "/internal/v1/attempts/503/claim":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"UNAVAILABLE"}`))
		case r.URL.Path == "/internal/v1/attempts/1/phase":
			w.WriteHeader(http.StatusOK)
			// 返回额外响应体以测试排空复用连接（ISSUE-011）
			_, _ = w.Write([]byte(`{"ignored":"trailing body for drain"}`))
		default:
			_ = cur
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(protocol.ClaimResponse{AttemptID: "1"})
		}
	}))
	defer srv.Close()

	cli := NewHTTPJudgeClient(srv.URL, "secret-token", 3*time.Second)

	_, err409 := cli.Claim(context.Background(), "409", "w1")
	var apiErr *APIError
	if !errors.As(err409, &apiErr) || apiErr.StatusCode != http.StatusConflict {
		t.Fatalf("expected APIError 409, got %v", err409)
	}

	_, err503 := cli.Claim(context.Background(), "503", "w1")
	if !errors.As(err503, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected APIError 503, got %v", err503)
	}

	if err := cli.UpdatePhase(context.Background(), "1", "tok", protocol.PhaseRunning); err != nil {
		t.Fatalf("UpdatePhase failed: %v", err)
	}
}
