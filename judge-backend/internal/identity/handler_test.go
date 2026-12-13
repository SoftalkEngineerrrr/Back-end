package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/logging"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

type fakeUserRepo struct {
	users map[string]*User
	list  []User
}

func (f *fakeUserRepo) FindByUsername(_ context.Context, username string) (*User, error) {
	u, ok := f.users[username]
	if !ok {
		return nil, protocol.ErrNotFound
	}
	return u, nil
}

func (f *fakeUserRepo) FindByID(_ context.Context, id uint64) (*User, error) {
	for _, u := range f.users {
		if u.ID == id {
			return u, nil
		}
	}
	return nil, protocol.ErrNotFound
}

func (f *fakeUserRepo) ListUsers(_ context.Context, role *protocol.UserRole, activeOnly bool, page, size int) ([]User, int64, error) {
	var all []User
	if len(f.list) > 0 {
		for _, u := range f.list {
			if role != nil && u.Role != *role {
				continue
			}
			if activeOnly && u.Status != protocol.UserStatusActive {
				continue
			}
			all = append(all, u)
		}
	} else {
		for _, u := range f.users {
			if role != nil && u.Role != *role {
				continue
			}
			if activeOnly && u.Status != protocol.UserStatusActive {
				continue
			}
			all = append(all, *u)
		}
	}
	total := int64(len(all))
	start := (page - 1) * size
	if start >= len(all) {
		return []User{}, total, nil
	}
	end := start + size
	if end > len(all) {
		end = len(all)
	}
	return all[start:end], total, nil
}

func (f *fakeUserRepo) Create(_ context.Context, _ sqlx.ExecerContext, _ *User) (uint64, error) {
	return 99, nil
}

func (f *fakeUserRepo) UpdateStatus(_ context.Context, _ sqlx.ExecerContext, _ uint64, _ protocol.UserStatus) error {
	return nil
}

type fakeSessionRepo struct {
	sessions map[string]*Session
	users    *fakeUserRepo
	findErr  error
}

func (f *fakeSessionRepo) Create(_ context.Context, _ sqlx.ExecerContext, s *Session) (uint64, error) {
	s.ID = uint64(len(f.sessions) + 1)
	f.sessions[s.TokenHash] = s
	return s.ID, nil
}

func (f *fakeSessionRepo) FindValidByTokenHash(_ context.Context, tokenHash string, dbNow time.Time) (*Session, *User, error) {
	if f.findErr != nil {
		return nil, nil, f.findErr
	}
	s, ok := f.sessions[tokenHash]
	if !ok || !s.IsValid(dbNow) {
		return nil, nil, protocol.ErrNotFound
	}
	u, err := f.users.FindByID(context.Background(), s.UserID)
	if err != nil {
		return nil, nil, err
	}
	return s, u, nil
}

func (f *fakeSessionRepo) RevokeByTokenHash(_ context.Context, tokenHash string, dbNow time.Time) error {
	if s, ok := f.sessions[tokenHash]; ok {
		s.RevokedAt = &dbNow
	}
	return nil
}

func (f *fakeSessionRepo) RevokeAllByUserID(_ context.Context, _ sqlx.ExecerContext, userID uint64, dbNow time.Time) error {
	for _, s := range f.sessions {
		if s.UserID == userID {
			s.RevokedAt = &dbNow
		}
	}
	return nil
}

type noopAudit struct{}

func (noopAudit) Record(_ context.Context, _ sqlx.ExecerContext, _ logging.AuditEntry) error {
	return nil
}

func TestAuthHandler_HTTPContract_CSRF_And_Roles(t *testing.T) {
	gin.SetMode(gin.TestMode)
	enc := NewBcryptEncoder(4)
	pwHash, _ := enc.Hash("demo1234")

	uRepo := &fakeUserRepo{
		users: map[string]*User{
			"student": {ID: 1, Username: "student", DisplayName: "张同学", PasswordHash: pwHash, Role: protocol.RoleStudent, Status: protocol.UserStatusActive},
			"teacher": {ID: 2, Username: "teacher", DisplayName: "王老师", PasswordHash: pwHash, Role: protocol.RoleTeacher, Status: protocol.UserStatusActive},
			"admin":   {ID: 3, Username: "admin", DisplayName: "运维管理员", PasswordHash: pwHash, Role: protocol.RoleAdmin, Status: protocol.UserStatusActive},
		},
	}
	sRepo := &fakeSessionRepo{sessions: make(map[string]*Session), users: uRepo}
	svc := NewIdentityService(nil, uRepo, sRepo, enc, noopAudit{}, []byte("test-csrf-secret"), time.Hour)

	// 预先注入一个有效会话用于测试 httptest（跳过真实 DB 的 NowUTC 调用）
	rawToken := "test-raw-session-token"
	tokenHash := HashSessionToken(rawToken)
	sRepo.sessions[tokenHash] = &Session{
		ID:        1,
		TokenHash: tokenHash,
		UserID:    1,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
	validCSRF := svc.DeriveCSRFToken(tokenHash)

	h := NewAuthHandler(svc, false)
	r := gin.New()
	authed := r.Group("/api/v1")
	authed.Use(h.AuthMiddleware(), h.CSRFMiddleware())
	authed.GET("/me", h.Me)
	authed.POST("/write-test", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	adminGrp := authed.Group("/admin")
	adminGrp.Use(RequireRoles(protocol.RoleAdmin))
	adminGrp.GET("/only", func(c *gin.Context) { c.Status(http.StatusOK) })

	// 1. 未登录访问 /me -> 401
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /me status = %d, want 401", w.Code)
	}

	// 2. 携带会话 Cookie 访问 /me -> 200 且包含 user + serverTime + csrfToken
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: rawToken})
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("authenticated /me status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var meBody struct {
		User       userSummaryDTO `json:"user"`
		ServerTime string         `json:"serverTime"`
		CSRFToken  string         `json:"csrfToken"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &meBody); err != nil {
		t.Fatalf("decode /me failed: %v", err)
	}
	if meBody.User.Username != "student" || meBody.ServerTime == "" || meBody.CSRFToken != validCSRF {
		t.Fatalf("unexpected /me body: %+v", meBody)
	}

	// 3. 写请求缺少 X-CSRF-Token -> 403 CSRF_INVALID
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/write-test", bytes.NewReader([]byte(`{}`)))
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: rawToken})
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF status = %d, want 403", w.Code)
	}

	// 4. 写请求携带正确 X-CSRF-Token -> 200
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/write-test", bytes.NewReader([]byte(`{}`)))
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: rawToken})
	req.Header.Set(CSRFHeaderName, validCSRF)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("valid CSRF status = %d, want 200", w.Code)
	}

	// 5. 学生访问管理员接口 -> 403 FORBIDDEN
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/only", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: rawToken})
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("student accessing admin status = %d, want 403", w.Code)
	}

	// 6. 教师访问管理员接口 -> 403 FORBIDDEN，管理员访问 -> 200 OK
	teacherToken := "test-teacher-session-token"
	sRepo.sessions[HashSessionToken(teacherToken)] = &Session{
		ID: 2, TokenHash: HashSessionToken(teacherToken), UserID: 2, ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/only", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: teacherToken})
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("teacher accessing admin status = %d, want 403", w.Code)
	}

	adminToken := "test-admin-session-token"
	sRepo.sessions[HashSessionToken(adminToken)] = &Session{
		ID: 3, TokenHash: HashSessionToken(adminToken), UserID: 3, ExpiresAt: time.Now().UTC().Add(time.Hour),
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/admin/only", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: adminToken})
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("admin accessing admin status = %d, want 200", w.Code)
	}
}

func TestIdentity_Round2Hardening_DBError_SelfDisable_Validation_RateLimit_Students(t *testing.T) {
	gin.SetMode(gin.TestMode)
	enc := NewBcryptEncoder(4)
	pwHash, _ := enc.Hash("demo1234")

	uRepo := &fakeUserRepo{
		users: map[string]*User{
			"student": {ID: 1, Username: "student", DisplayName: "张同学", PasswordHash: pwHash, Role: protocol.RoleStudent, Status: protocol.UserStatusActive},
			"admin":   {ID: 3, Username: "admin", DisplayName: "管理员", PasswordHash: pwHash, Role: protocol.RoleAdmin, Status: protocol.UserStatusActive},
		},
	}
	sRepo := &fakeSessionRepo{sessions: make(map[string]*Session), users: uRepo}
	svc := NewIdentityService(nil, uRepo, sRepo, enc, noopAudit{}, []byte("test-csrf-secret"), time.Hour)

	// 1. ISSUE-017: AuthMiddleware returns 500 on DB error instead of falsely logging user out with 401
	sRepo.findErr = errors.New("mysql connection reset")
	h := NewAuthHandler(svc, false)
	r := gin.New()
	r.POST("/api/v1/auth/login", h.Login)
	r.GET("/api/v1/me", h.AuthMiddleware(), h.Me)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "any-token"})
	r.ServeHTTP(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("DB failure in AuthMiddleware status = %d, want 500", w.Code)
	}
	sRepo.findErr = nil

	// 2. ISSUE-017: Admin cannot disable own account (409 CONFLICT)
	adminPrincipal := &AuthPrincipal{UserID: 3, Role: protocol.RoleAdmin}
	if err := svc.UpdateUserStatus(context.Background(), adminPrincipal, 3, protocol.UserStatusDisabled); !errors.Is(err, protocol.ErrConflict) {
		t.Fatalf("self-disable err = %v, want ErrConflict", err)
	}

	// 3. ISSUE-017: CreateUser rejects invalid role and >72 byte password
	if _, err := svc.CreateUser(context.Background(), adminPrincipal, "newuser", "测试", "valid1234", protocol.UserRole("SUPERUSER")); !errors.Is(err, protocol.ErrValidation) {
		t.Fatalf("invalid role err = %v, want ErrValidation", err)
	}
	if _, err := svc.CreateUser(context.Background(), adminPrincipal, "newuser", "测试", strings.Repeat("a", 73), protocol.RoleStudent); !errors.Is(err, protocol.ErrValidation) {
		t.Fatalf("oversize password err = %v, want ErrValidation", err)
	}

	// 4. ISSUE-017: Login rate limiter blocks brute force after 10 failures with 429
	for i := 0; i < loginRateLimitMaxFailures; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader([]byte(`{"username":"student","password":"wrong-password"}`)))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401", i+1, w.Code)
		}
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader([]byte(`{"username":"student","password":"wrong-password"}`)))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("11th failed login status = %d, want 429", w.Code)
	}

	// 5. ISSUE-029: ListActiveStudents fetches >100 students without silent truncation
	for i := 1; i <= 150; i++ {
		uRepo.list = append(uRepo.list, User{
			ID: uint64(i), Username: fmt.Sprintf("stu_%03d", i), DisplayName: "学生",
			Role: protocol.RoleStudent, Status: protocol.UserStatusActive,
		})
	}
	gotStudents, err := svc.ListActiveStudents(context.Background())
	if err != nil {
		t.Fatalf("ListActiveStudents: %v", err)
	}
	if len(gotStudents) != 150 {
		t.Fatalf("ListActiveStudents len = %d, want 150 (no 100-cap truncation)", len(gotStudents))
	}
}
