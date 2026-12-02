package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/50521136/aegis-dns/server/internal/auth"
	"github.com/50521136/aegis-dns/server/internal/config"
	"github.com/50521136/aegis-dns/server/internal/coord"
	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/store"
	_ "modernc.org/sqlite"
)

func newAuthRegressionServer(t *testing.T) *Server {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{Domain: "dns.test.local"}
	cfg.API.JWTSecret = "0123456789abcdef0123456789abcdef"
	return New(cfg, st, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func seedAuthRegressionUser(t *testing.T, s *Server, name string) *model.User {
	t.Helper()
	hash, err := auth.HashPassword("A-strong-password-123!")
	if err != nil {
		t.Fatalf("生成测试密码哈希失败: %v", err)
	}
	u, err := s.store.CreateUser(context.Background(), name, name+"@test.local", hash, model.RoleUser)
	if err != nil {
		t.Fatalf("建测试用户失败: %v", err)
	}
	return u
}

func seedAuthRefreshToken(t *testing.T, s *Server, uid string) string {
	t.Helper()
	pair, err := s.tokens.Issue(uid, model.RoleUser)
	if err != nil {
		t.Fatalf("签发测试 token 失败: %v", err)
	}
	claims, err := s.tokens.ParseRefresh(pair.RefreshToken)
	if err != nil {
		t.Fatalf("解析测试 token 失败: %v", err)
	}
	if err := s.store.SaveRefreshToken(context.Background(), claims.ID, uid, auth.RefreshExpiry().Unix()); err != nil {
		t.Fatalf("保存测试 token 失败: %v", err)
	}
	return pair.RefreshToken
}

func refreshRequest(t *testing.T, token string) *http.Request {
	t.Helper()
	body, err := json.Marshal(map[string]string{"refresh_token": token})
	if err != nil {
		t.Fatalf("编码 refresh 请求失败: %v", err)
	}
	return httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", bytes.NewReader(body))
}

func installRefreshInsertFailure(t *testing.T, st *store.Store) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+st.Path()+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("打开故障注入连接失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TRIGGER reject_refresh_insert
		BEFORE INSERT ON refresh_tokens
		BEGIN SELECT RAISE(ABORT, 'forced refresh persistence failure'); END`); err != nil {
		t.Fatalf("创建 refresh 故障触发器失败: %v", err)
	}
}

func TestRefreshConcurrentRequestsHaveOneWinner(t *testing.T) {
	s := newAuthRegressionServer(t)
	u := seedAuthRegressionUser(t, s, "refresh_concurrent")
	oldToken := seedAuthRefreshToken(t, s, u.ID)

	statuses := make(chan int, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			s.handleRefresh(rec, refreshRequest(t, oldToken))
			statuses <- rec.Code
		}()
	}
	wg.Wait()
	close(statuses)

	var success, unauthorized int
	for status := range statuses {
		switch status {
		case http.StatusOK:
			success++
		case http.StatusUnauthorized:
			unauthorized++
		default:
			t.Fatalf("并发 refresh 返回意外状态码 %d", status)
		}
	}
	if success != 1 || unauthorized != 1 {
		t.Fatalf("并发 refresh 应一胜一败，实际 success=%d unauthorized=%d", success, unauthorized)
	}
}

func TestLoginDoesNotReturnTokensWhenRefreshPersistenceFails(t *testing.T) {
	s := newAuthRegressionServer(t)
	u := seedAuthRegressionUser(t, s, "login_refresh_failure")
	installRefreshInsertFailure(t, s.store)

	body := `{"username":"` + u.Username + `","password":"A-strong-password-123!"}`
	rec := httptest.NewRecorder()
	s.handleLogin(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(body)))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("refresh 持久化失败时登录应返回 500，实际 %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `"access_token"`) || strings.Contains(rec.Body.String(), `"refresh_token"`) {
		t.Fatal("refresh 持久化失败时登录响应不得包含不可用 token")
	}
}

func TestRegisterDoesNotReturnTokensWhenRefreshPersistenceFails(t *testing.T) {
	s := newAuthRegressionServer(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s.coord = coord.New(s.store, filepath.Join(t.TempDir(), "snapshot.json"), log)
	installRefreshInsertFailure(t, s.store)

	body := `{"username":"register_refresh_failure","email":"register_refresh_failure@test.local","password":"A-strong-password-123!","agree_terms":false}`
	rec := httptest.NewRecorder()
	s.handleRegister(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", strings.NewReader(body)))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("refresh 持久化失败时注册应返回 500，实际 %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `"access_token"`) || strings.Contains(rec.Body.String(), `"refresh_token"`) {
		t.Fatal("refresh 持久化失败时注册响应不得包含不可用 token")
	}
}

func TestRefreshTokenFailureDoesNotConsumeOldToken(t *testing.T) {
	s := newAuthRegressionServer(t)
	u := seedAuthRegressionUser(t, s, "refresh_insert_failure")
	oldToken := seedAuthRefreshToken(t, s, u.ID)
	installRefreshInsertFailure(t, s.store)

	rec := httptest.NewRecorder()
	s.handleRefresh(rec, refreshRequest(t, oldToken))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("refresh 持久化失败时应返回 500，实际 %d", rec.Code)
	}
	claims, err := s.tokens.ParseRefresh(oldToken)
	if err != nil {
		t.Fatalf("解析旧 token 失败: %v", err)
	}
	valid, err := s.store.IsRefreshTokenValid(context.Background(), claims.ID)
	if err != nil {
		t.Fatalf("检查旧 token 失败: %v", err)
	}
	if !valid {
		t.Fatal("新 token 持久化失败后旧 token 必须保持有效")
	}
}

func TestRefreshFailureResponseIsNotSuccessfulJSON(t *testing.T) {
	// Keep this regression explicit: an error response must not be a token pair
	// even if a future handler changes its status handling.
	s := newAuthRegressionServer(t)
	u := seedAuthRegressionUser(t, s, "refresh_response_failure")
	oldToken := seedAuthRefreshToken(t, s, u.ID)
	installRefreshInsertFailure(t, s.store)

	rec := httptest.NewRecorder()
	s.handleRefresh(rec, refreshRequest(t, oldToken))
	if rec.Code == http.StatusOK {
		t.Fatal("refresh 持久化失败不得返回 200")
	}
	if strings.Contains(rec.Body.String(), `"token_type":"Bearer"`) {
		t.Fatal("refresh 持久化失败不得返回成功 token pair")
	}
}
