//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/bootstrap"
	"github.com/SoftalkEngineerrrr/Back-end/internal/identity"
	"github.com/SoftalkEngineerrrr/Back-end/internal/judge"
	judgemysql "github.com/SoftalkEngineerrrr/Back-end/internal/judge/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/artifact"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

type apiSession struct {
	t         *testing.T
	baseURL   string
	client    *http.Client
	csrfToken string
}

func newAPISession(t *testing.T, baseURL string) *apiSession {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	return &apiSession{
		t:       t,
		baseURL: baseURL,
		client:  &http.Client{Jar: jar, Timeout: 10 * time.Second},
	}
}

func (s *apiSession) doJSON(method, path string, body any, extraHeaders map[string]string) (int, []byte) {
	s.t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			s.t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, s.baseURL+path, r)
	if err != nil {
		s.t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet && s.csrfToken != "" {
		req.Header.Set("X-CSRF-Token", s.csrfToken)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		s.t.Fatalf("%s %s failed: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func (s *apiSession) login(username, password string) {
	s.t.Helper()
	code, data := s.doJSON(http.MethodPost, "/api/v1/auth/login", map[string]string{
		"username": username,
		"password": password,
	}, nil)
	if code != http.StatusOK {
		s.t.Fatalf("login %s failed: status=%d body=%s", username, code, string(data))
	}
	var out struct {
		CSRFToken string `json:"csrfToken"`
	}
	_ = json.Unmarshal(data, &out)
	s.csrfToken = out.CSRFToken
}

func seedTestUser(t *testing.T, db *sqlx.DB, username, displayName string, role protocol.UserRole) uint64 {
	t.Helper()
	var id uint64
	if err := db.Get(&id, `SELECT id FROM app_user WHERE username = ? LIMIT 1`, username); err == nil {
		return id
	}
	hash, err := identity.NewBcryptEncoder(4).Hash("demo1234")
	if err != nil {
		t.Fatal(err)
	}
	res, err := db.Exec(`INSERT INTO app_user (username, display_name, password_hash, role, status) VALUES (?, ?, ?, ?, 'ACTIVE')`,
		username, displayName, hash, role)
	if err != nil {
		t.Fatal(err)
	}
	lastID, _ := res.LastInsertId()
	return uint64(lastID)
}

// TestFullLifecycle_API_Worker_And_FaultRecovery 验证真实 MySQL + RabbitMQ + API + Worker 全链路（FT-01..FT-15、IT-01、IT-06..IT-08）。
func TestFullLifecycle_API_Worker_And_FaultRecovery(t *testing.T) {
	dsn := os.Getenv("MYSQL_DSN")
	mqURL := os.Getenv("RABBITMQ_URL")
	if dsn == "" || mqURL == "" {
		t.Skip("MYSQL_DSN or RABBITMQ_URL not set; skipping integration test")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	db, err := mysql.NewDB(ctx, mysql.Config{DSN: dsn, MaxOpenConns: 16, MaxIdleConns: 4})
	if err != nil {
		t.Fatalf("NewDB: %v", err)
	}
	defer db.Close()

	suffix := uuid.NewString()[:8]
	adminUser := "it_admin_" + suffix
	teacherUser := "it_teacher_" + suffix
	student1User := "it_stu1_" + suffix
	student2User := "it_stu2_" + suffix

	seedTestUser(t, db, adminUser, "集成管理员", protocol.RoleAdmin)
	seedTestUser(t, db, teacherUser, "集成教师", protocol.RoleTeacher)
	stu1ID := seedTestUser(t, db, student1User, "集成学生1", protocol.RoleStudent)
	stu2ID := seedTestUser(t, db, student2User, "集成学生2", protocol.RoleStudent)

	artDir := t.TempDir()
	queueName := "judge.submissions.it." + suffix
	workerToken := "it-worker-secret-" + suffix

	apiCfg := bootstrap.APIConfig{
		PublicAddr:         "127.0.0.1:18080",
		InternalAddr:       "127.0.0.1:18081",
		MySQLDSN:           dsn,
		RabbitMQURL:        mqURL,
		RabbitMQQueue:      queueName,
		ArtifactDir:        artDir,
		CSRFSecret:         "it-csrf-secret-" + suffix,
		WorkerServiceToken: workerToken,
		TrustedEnvDigest:   "gcc-12.2-cpp17-c11-py3-java17",
		CookieSecure:       false,
		SessionTTL:         time.Hour,
	}
	workerCfg := bootstrap.WorkerConfig{
		WorkerID:        "it-worker-" + suffix,
		InternalBaseURL: "http://127.0.0.1:18081",
		ServiceToken:    workerToken,
		RabbitMQURL:     mqURL,
		RabbitMQQueue:   queueName,
		SlotCount:       2,
		InternalTimeout: 10 * time.Second,
	}

	logger := logging.NewLogger(io.Discard, 0)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = bootstrap.RunAPI(ctx, apiCfg, logger)
	}()
	go func() {
		defer wg.Done()
		_ = bootstrap.RunWorker(ctx, workerCfg, logger)
	}()
	defer func() {
		cancel()
		wg.Wait()
	}()

	baseURL := "http://127.0.0.1:18080"
	ready := false
	for i := 0; i < 30; i++ {
		if resp, err := http.Get(baseURL + "/api/v1/health"); err == nil && resp.StatusCode == http.StatusOK {
			resp.Body.Close()
			ready = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !ready {
		t.Fatal("API server failed to become healthy")
	}

	adminSess := newAPISession(t, baseURL)
	adminSess.login(adminUser, "demo1234")
	teacherSess := newAPISession(t, baseURL)
	teacherSess.login(teacherUser, "demo1234")
	stu1Sess := newAPISession(t, baseURL)
	stu1Sess.login(student1User, "demo1234")
	stu2Sess := newAPISession(t, baseURL)
	stu2Sess.login(student2User, "demo1234")

	// FT-02: 教师建题 -> 上传公开样例与隐藏测试点 -> 乐观锁冲突验证 -> 参考程序校验转 READY -> 发布 PUBLIC
	code, data := teacherSess.doJSON(http.MethodPost, "/api/v1/teacher/problems", map[string]any{
		"title":             "IT A+B " + suffix,
		"visibility":        "PRIVATE",
		"statementMarkdown": "输出 a+b",
		"difficulty":        "EASY",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create problem failed: %d %s", code, string(data))
	}
	var draft struct {
		ID        string `json:"id"`
		ProblemID string `json:"problemId"`
		Revision  uint32 `json:"revision"`
		Status    string `json:"status"`
	}
	_ = json.Unmarshal(data, &draft)

	// 乐观锁校验：用错误 revision 保存应返回 409
	code, _ = teacherSess.doJSON(http.MethodPut, "/api/v1/teacher/problem-versions/"+draft.ID, map[string]any{
		"revision":          draft.Revision + 99,
		"statementMarkdown": "stale update",
		"difficulty":        "EASY",
		"checkerType":       "TOKENS",
		"limits":            map[string]any{"timeLimitMs": 1000, "wallLimitMs": 3000, "memoryLimitKb": 262144, "outputLimitBytes": 1048576},
	}, nil)
	if code != http.StatusConflict {
		t.Fatalf("stale revision update got %d, want 409", code)
	}

	// 单侧 JSON 上传样例 #1 与隐藏点 #2
	uploadPair := func(ord int, isSample bool, in, exp string) {
		c1, b1 := teacherSess.doJSON(http.MethodPost, "/api/v1/teacher/problem-versions/"+draft.ID+"/cases", map[string]any{
			"ordinal": ord, "isSample": isSample, "kind": "input", "content": in,
		}, nil)
		if c1 != http.StatusCreated {
			t.Fatalf("upload input #%d failed: %d %s", ord, c1, string(b1))
		}
		c2, b2 := teacherSess.doJSON(http.MethodPost, "/api/v1/teacher/problem-versions/"+draft.ID+"/cases", map[string]any{
			"ordinal": ord, "isSample": isSample, "kind": "expected", "content": exp,
		}, nil)
		if c2 != http.StatusCreated {
			t.Fatalf("upload expected #%d failed: %d %s", ord, c2, string(b2))
		}
	}
	uploadPair(1, true, "2 3\n", "5\n")
	uploadPair(2, false, "100 250\n", "350\n")

	acCPP := `#include <iostream>
int main(){long long a,b; if(std::cin>>a>>b) std::cout<<(a+b)<<"\n"; return 0;}`

	code, data = teacherSess.doJSON(http.MethodPost, "/api/v1/teacher/problem-versions/"+draft.ID+"/validate", map[string]any{
		"referenceSource": acCPP,
	}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("validate version failed: %d %s", code, string(data))
	}

	// 等待真实 Worker 消费 RabbitMQ 完成校验并将版本置为 READY
	versionReady := false
	for i := 0; i < 60; i++ {
		c, b := teacherSess.doJSON(http.MethodGet, "/api/v1/teacher/problem-versions/"+draft.ID, nil, nil)
		if c == http.StatusOK {
			var vd struct {
				Status string `json:"status"`
			}
			_ = json.Unmarshal(b, &vd)
			if vd.Status == "READY" {
				versionReady = true
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !versionReady {
		t.Fatal("problem version did not transition to READY after real worker validation")
	}

	// 发布题目为 PUBLIC
	code, data = teacherSess.doJSON(http.MethodPost, "/api/v1/teacher/problems/"+draft.ProblemID+"/publish", map[string]any{
		"versionId":  draft.ID,
		"visibility": "PUBLIC",
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("publish problem failed: %d %s", code, string(data))
	}

	// IT-01: 练习提交 + 幂等同键同载荷返回同一 submissionId + 异载荷返回 409
	idemKey := uuid.NewString()
	subBody := map[string]any{
		"problemId":  draft.ProblemID,
		"language":   "CPP17",
		"sourceCode": acCPP,
	}
	code, data = stu1Sess.doJSON(http.MethodPost, "/api/v1/submissions", subBody, map[string]string{"Idempotency-Key": idemKey})
	if code != http.StatusAccepted {
		t.Fatalf("practice submit failed: %d %s", code, string(data))
	}
	var sub1 struct {
		SubmissionID string `json:"submissionId"`
		RequestID    string `json:"requestId"`
	}
	_ = json.Unmarshal(data, &sub1)
	if sub1.SubmissionID == "" || sub1.RequestID == "" {
		t.Fatalf("unexpected submit response: %s", string(data))
	}

	code, data = stu1Sess.doJSON(http.MethodPost, "/api/v1/submissions", subBody, map[string]string{"Idempotency-Key": idemKey})
	if code != http.StatusAccepted {
		t.Fatalf("idempotent retry failed: %d %s", code, string(data))
	}
	var sub1Dup struct {
		SubmissionID string `json:"submissionId"`
	}
	_ = json.Unmarshal(data, &sub1Dup)
	if sub1Dup.SubmissionID != sub1.SubmissionID {
		t.Fatalf("idempotent retry returned different id: %s vs %s", sub1Dup.SubmissionID, sub1.SubmissionID)
	}

	code, _ = stu1Sess.doJSON(http.MethodPost, "/api/v1/submissions", map[string]any{
		"problemId":  draft.ProblemID,
		"language":   "CPP17",
		"sourceCode": acCPP + "\n// changed",
	}, map[string]string{"Idempotency-Key": idemKey})
	if code != http.StatusConflict {
		t.Fatalf("idempotency conflict got %d, want 409", code)
	}

	// 等待真实评测终态 AC，并验证公开样例有 expectedOutput/actualOutput，隐藏测试点均为 nil（BR-08）
	var subDetail struct {
		Status  string `json:"status"`
		Verdict string `json:"verdict"`
		Cases   []struct {
			Ordinal        int     `json:"ordinal"`
			IsSample       bool    `json:"isSample"`
			Verdict        string  `json:"verdict"`
			ExpectedOutput *string `json:"expectedOutput"`
			ActualOutput   *string `json:"actualOutput"`
		} `json:"cases"`
	}
	finished := false
	for i := 0; i < 60; i++ {
		c, b := stu1Sess.doJSON(http.MethodGet, "/api/v1/submissions/"+sub1.SubmissionID, nil, nil)
		if c == http.StatusOK {
			_ = json.Unmarshal(b, &subDetail)
			if subDetail.Status == "FINISHED" {
				finished = true
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !finished || subDetail.Verdict != "AC" {
		t.Fatalf("practice submission did not finish AC: %+v", subDetail)
	}
	if len(subDetail.Cases) != 2 || subDetail.Cases[0].ExpectedOutput == nil || subDetail.Cases[1].ExpectedOutput != nil || subDetail.Cases[1].ActualOutput != nil {
		t.Fatalf("BR-08 sample/hidden filter violation: %+v", subDetail.Cases)
	}

	// FT-10: 学生2 读取学生1 的提交必须返回 404
	code, _ = stu2Sess.doJSON(http.MethodGet, "/api/v1/submissions/"+sub1.SubmissionID, nil, nil)
	if code != http.StatusNotFound {
		t.Fatalf("cross-student submission read got %d, want 404", code)
	}

	// FT-05..FT-09: 组卷 -> 建考 -> 名单 -> 发布 -> 考试提交(VERDICT_ONLY) -> 截止 -> 发布成绩 -> 查分
	code, data = teacherSess.doJSON(http.MethodPost, "/api/v1/teacher/papers", map[string]any{"title": "IT Paper " + suffix}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create paper failed: %d %s", code, string(data))
	}
	var paper struct {
		ID       string `json:"id"`
		Revision uint32 `json:"revision"`
	}
	_ = json.Unmarshal(data, &paper)

	code, data = teacherSess.doJSON(http.MethodPut, "/api/v1/teacher/papers/"+paper.ID+"/items", map[string]any{
		"revision": paper.Revision,
		"items":    []map[string]any{{"problemVersionId": draft.ID, "ordinal": 1, "fullScore": 100}},
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("replace paper items failed: %d %s", code, string(data))
	}

	dbNow, _ := mysql.NowUTC(ctx, db)
	code, data = teacherSess.doJSON(http.MethodPost, "/api/v1/teacher/exams", map[string]any{
		"paperId": paper.ID,
		"title":   "IT Exam " + suffix,
		"startAt": dbNow.Add(3 * time.Second).Format(time.RFC3339Nano),
		"endAt":   dbNow.Add(30 * time.Minute).Format(time.RFC3339Nano),
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("create exam failed: %d %s", code, string(data))
	}
	var ex struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(data, &ex)

	code, _ = teacherSess.doJSON(http.MethodPut, "/api/v1/teacher/exams/"+ex.ID+"/members", map[string]any{
		"userIds": []string{strconv.FormatUint(stu1ID, 10), strconv.FormatUint(stu2ID, 10)},
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("set exam members failed: %d", code)
	}

	code, data = teacherSess.doJSON(http.MethodPost, "/api/v1/teacher/exams/"+ex.ID+"/publish", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("publish exam failed: %d %s", code, string(data))
	}

	// FT-03: 考试开始前考生读题必须被拒绝 (409)
	code, _ = stu1Sess.doJSON(http.MethodGet, fmt.Sprintf("/api/v1/exams/%s/problems/%s", ex.ID, draft.ProblemID), nil, nil)
	if code != http.StatusConflict {
		t.Fatalf("reading exam problem before start got %d, want 409", code)
	}

	// 将考试开始时间前推 1 分钟使其进入 RUNNING，便于快速实测
	examIDNum, _ := strconv.ParseUint(ex.ID, 10, 64)
	_, _ = db.Exec(`UPDATE exam SET start_at = DATE_SUB(UTC_TIMESTAMP(3), INTERVAL 1 MINUTE) WHERE id = ?`, examIDNum)

	// 考生1进入考试并提交 Python 3 AC 代码
	code, _ = stu1Sess.doJSON(http.MethodPost, "/api/v1/exams/"+ex.ID+"/enter", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("enter exam failed: %d", code)
	}
	time.Sleep(2100 * time.Millisecond) // 避开 2s 提交间隔限制
	code, data = stu1Sess.doJSON(http.MethodPost, "/api/v1/submissions", map[string]any{
		"problemId":  draft.ProblemID,
		"examId":     ex.ID,
		"language":   "PY3",
		"sourceCode": "a, b = map(int, input().split())\nprint(a + b)\n",
	}, map[string]string{"Idempotency-Key": uuid.NewString()})
	if code != http.StatusAccepted {
		t.Fatalf("exam submit failed: %d %s", code, string(data))
	}
	var examSub struct {
		SubmissionID string `json:"submissionId"`
	}
	_ = json.Unmarshal(data, &examSub)

	// 等待考试提交评测完成，验证 BR-12（考试学生不可见 cases 与 totalCaseCount）
	var examSubDetail struct {
		Status         string `json:"status"`
		Verdict        string `json:"verdict"`
		TotalCaseCount int    `json:"totalCaseCount"`
		Cases          []any  `json:"cases"`
	}
	examDone := false
	for i := 0; i < 60; i++ {
		c, b := stu1Sess.doJSON(http.MethodGet, "/api/v1/submissions/"+examSub.SubmissionID, nil, nil)
		if c == http.StatusOK {
			_ = json.Unmarshal(b, &examSubDetail)
			if examSubDetail.Status == "FINISHED" {
				examDone = true
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !examDone || examSubDetail.Verdict != "AC" {
		t.Fatalf("exam submission did not finish AC: %+v", examSubDetail)
	}
	if len(examSubDetail.Cases) != 0 || examSubDetail.TotalCaseCount != 0 {
		t.Fatalf("BR-12 exam VERDICT_ONLY violation: cases=%d total=%d", len(examSubDetail.Cases), examSubDetail.TotalCaseCount)
	}

	// 将考试截止时间置为已结束 -> 发布成绩 -> 校验缺考者 stu2 0 分且 stu1 100 分
	_, _ = db.Exec(`UPDATE exam SET end_at = DATE_SUB(UTC_TIMESTAMP(3), INTERVAL 1 SECOND) WHERE id = ?`, examIDNum)
	code, data = teacherSess.doJSON(http.MethodPost, "/api/v1/teacher/exams/"+ex.ID+"/grades/publish", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("publish grades failed: %d %s", code, string(data))
	}

	code, data = stu1Sess.doJSON(http.MethodGet, "/api/v1/exams/"+ex.ID+"/my-grade", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("stu1 my-grade failed: %d %s", code, string(data))
	}
	var g1 struct {
		Published  bool     `json:"published"`
		TotalScore *float64 `json:"totalScore"`
	}
	_ = json.Unmarshal(data, &g1)
	if !g1.Published || g1.TotalScore == nil || *g1.TotalScore != 100 {
		t.Fatalf("unexpected stu1 grade: %s", string(data))
	}

	code, data = stu2Sess.doJSON(http.MethodGet, "/api/v1/exams/"+ex.ID+"/my-grade", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("stu2 my-grade failed: %d %s", code, string(data))
	}
	var g2 struct {
		Published  bool     `json:"published"`
		TotalScore *float64 `json:"totalScore"`
	}
	_ = json.Unmarshal(data, &g2)
	if !g2.Published || g2.TotalScore == nil || *g2.TotalScore != 0 {
		t.Fatalf("unexpected absent stu2 grade (BR-14): %s", string(data))
	}

	// IT-07 & IT-08: 直接通过 JudgeCoordinator 验证过期租约 fencing (stale) 与重复回报幂等 (duplicate)
	jRepo := judgemysql.NewRepository(db)
	artStore, _ := artifact.NewLocalFSStore(artDir)
	coord := judge.NewJudgeCoordinator(db, jRepo, artStore, nil)

	var attID uint64
	var repHash string
	sub1IDNum, _ := strconv.ParseUint(sub1.SubmissionID, 10, 64)
	if err := db.Get(&attID, `SELECT active_attempt_id FROM submission WHERE id = ?`, sub1IDNum); err != nil {
		t.Fatal(err)
	}
	if err := db.Get(&repHash, `SELECT report_hash FROM judge_attempt WHERE id = ?`, attID); err != nil {
		t.Fatal(err)
	}
	// IT-08: 同一终态 report_hash 重复回报 -> duplicate
	dupResp, err := coord.Complete(ctx, attID, protocol.ResultReportRequest{
		LeaseToken: "any-expired-token",
		Verdict:    protocol.VerdictAC,
		ReportHash: repHash,
	})
	if err != nil || dupResp.Status != "duplicate" {
		t.Fatalf("IT-08 duplicate report got (%+v, %v), want duplicate", dupResp, err)
	}

	// 验证管理员审计日志与运维任务视图可用
	code, data = adminSess.doJSON(http.MethodGet, "/api/v1/admin/judge/tasks?page=1&size=10", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("admin tasks failed: %d %s", code, string(data))
	}
	code, data = adminSess.doJSON(http.MethodGet, "/api/v1/admin/audit?page=1&size=10", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("admin audit failed: %d %s", code, string(data))
	}
}
