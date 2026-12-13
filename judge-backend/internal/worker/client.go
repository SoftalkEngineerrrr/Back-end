package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

// APIError 表示主应用内部 HTTP 接口返回非 2xx 状态码的结构化错误，用于区分 404/409（终态丢弃）与 5xx（退避重投）。
type APIError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("internal api %s %s status %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
}

// JudgeClient 定义 Worker 与主应用内部接口通信的窄接口（对应 §4.7、§6.2、§7.5）。
// Worker 严禁直接访问主应用数据库或使用用户会话 Cookie。
type JudgeClient interface {
	Claim(ctx context.Context, attemptID, workerID string) (*protocol.ClaimResponse, error)
	Heartbeat(ctx context.Context, attemptID, leaseToken string) (*protocol.HeartbeatResponse, error)
	UpdatePhase(ctx context.Context, attemptID, leaseToken string, phase protocol.JudgePhase) error
	DownloadArtifact(ctx context.Context, attemptID, caseID string, kind protocol.ArtifactKind, leaseToken string, dst io.Writer) error
	ReportResult(ctx context.Context, attemptID string, req protocol.ResultReportRequest) (*protocol.ResultReportResponse, error)
	ReportInfraFailure(ctx context.Context, attemptID string, req protocol.InfraFailureRequest) error
}

// HTTPJudgeClient 基于内部 HTTP（或生产内网 HTTPS 代理）+ Service Token 实现 JudgeClient（对应 N01、§6.2）。
type HTTPJudgeClient struct {
	baseURL      string
	serviceToken string
	httpClient   *http.Client
}

// NewHTTPJudgeClient 构造内部 HTTP 客户端并配置连接池复用参数。
func NewHTTPJudgeClient(baseURL, serviceToken string, timeout time.Duration) *HTTPJudgeClient {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 32
	transport.MaxIdleConnsPerHost = 16
	transport.IdleConnTimeout = 60 * time.Second
	return &HTTPJudgeClient{
		baseURL:      baseURL,
		serviceToken: serviceToken,
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: transport,
		},
	}
}

// drainAndClose 排空剩余响应体再关闭，确保 Go HTTP Transport 稳定复用 Keep-Alive 连接（ISSUE-011）。
func drainAndClose(rc io.ReadCloser) {
	if rc == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(rc, 64*1024))
	_ = rc.Close()
}

func (c *HTTPJudgeClient) doJSON(ctx context.Context, method, path string, reqBody, respBody any) (int, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.serviceToken)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, &APIError{
			Method:     method,
			Path:       path,
			StatusCode: resp.StatusCode,
			Body:       string(raw),
		}
	}
	if respBody != nil {
		if err := json.NewDecoder(resp.Body).Decode(respBody); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

// Claim 向主应用领取处于 CREATED 的活跃评测尝试并获取租约令牌。
func (c *HTTPJudgeClient) Claim(ctx context.Context, attemptID, workerID string) (*protocol.ClaimResponse, error) {
	var out protocol.ClaimResponse
	_, err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/internal/v1/attempts/%s/claim", attemptID), protocol.ClaimRequest{WorkerID: workerID}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Heartbeat 携带租约令牌向主应用续期当前评测尝试。
func (c *HTTPJudgeClient) Heartbeat(ctx context.Context, attemptID, leaseToken string) (*protocol.HeartbeatResponse, error) {
	var out protocol.HeartbeatResponse
	_, err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/internal/v1/attempts/%s/heartbeat", attemptID), protocol.HeartbeatRequest{LeaseToken: leaseToken}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdatePhase 上报当前评测尝试的细粒度执行阶段（PREPARING/COMPILING/RUNNING/REPORTING）。
func (c *HTTPJudgeClient) UpdatePhase(ctx context.Context, attemptID, leaseToken string, phase protocol.JudgePhase) error {
	_, err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/internal/v1/attempts/%s/phase", attemptID), protocol.PhaseUpdateRequest{LeaseToken: leaseToken, Phase: phase}, nil)
	return err
}

// DownloadArtifact 携带 X-Lease-Token 从主应用流式下载指定测试点的输入或期望输出制品。
func (c *HTTPJudgeClient) DownloadArtifact(ctx context.Context, attemptID, caseID string, kind protocol.ArtifactKind, leaseToken string, dst io.Writer) error {
	path := fmt.Sprintf("/internal/v1/attempts/%s/artifacts/%s/%s", attemptID, caseID, kind)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.serviceToken)
	req.Header.Set("X-Lease-Token", leaseToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &APIError{
			Method:     http.MethodGet,
			Path:       path,
			StatusCode: resp.StatusCode,
			Body:       string(raw),
		}
	}
	_, err = io.Copy(dst, resp.Body)
	return err
}

// ReportResult 将结构化评测结果及幂等 reportHash 回写至主应用。
func (c *HTTPJudgeClient) ReportResult(ctx context.Context, attemptID string, req protocol.ResultReportRequest) (*protocol.ResultReportResponse, error) {
	var out protocol.ResultReportResponse
	_, err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/internal/v1/attempts/%s/result", attemptID), req, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ReportInfraFailure 将沙箱或制品等基础设施故障上报至主应用以触发退避重试。
func (c *HTTPJudgeClient) ReportInfraFailure(ctx context.Context, attemptID string, req protocol.InfraFailureRequest) error {
	_, err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/internal/v1/attempts/%s/infra-failure", attemptID), req, nil)
	return err
}
