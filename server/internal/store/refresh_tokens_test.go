package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func newRefreshTokenTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "refresh.db"))
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func seedRefreshTokenUser(t *testing.T, st *Store, name string) string {
	t.Helper()
	u, err := st.CreateUser(context.Background(), name, name+"@test.local", "x", "user")
	if err != nil {
		t.Fatalf("建用户失败: %v", err)
	}
	return u.ID
}

type refreshTokenRotator interface {
	RotateRefreshToken(context.Context, string, string, string, int64) error
}

func rotateRefreshToken(t *testing.T, st *Store, ctx context.Context, oldJTI, newJTI, uid string, expiresAt int64) error {
	t.Helper()
	rotator, ok := any(st).(refreshTokenRotator)
	if !ok {
		t.Fatal("Store 必须提供原子 refresh token 轮转方法")
	}
	return rotator.RotateRefreshToken(ctx, oldJTI, newJTI, uid, expiresAt)
}

func refreshTokenRevoked(t *testing.T, st *Store, jti string) int {
	t.Helper()
	var revoked int
	if err := st.read.QueryRowContext(context.Background(),
		`SELECT revoked FROM refresh_tokens WHERE jti = ?`, jti).Scan(&revoked); err != nil {
		t.Fatalf("查询 refresh token 状态失败: %v", err)
	}
	return revoked
}

func TestRotateRefreshTokenRollsBackWhenNewTokenConflicts(t *testing.T) {
	st := newRefreshTokenTestStore(t)
	ctx := context.Background()
	uid := seedRefreshTokenUser(t, st, "rotate_conflict")
	oldJTI := "old-jti"
	newJTI := "new-jti"
	if err := st.SaveRefreshToken(ctx, oldJTI, uid, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatalf("保存旧 token 失败: %v", err)
	}
	if err := st.SaveRefreshToken(ctx, newJTI, uid, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatalf("预置冲突 token 失败: %v", err)
	}

	err := rotateRefreshToken(t, st, ctx, oldJTI, newJTI, uid, time.Now().Add(time.Hour).Unix())
	if err == nil {
		t.Fatal("新 token 冲突时轮转必须失败")
	}
	if errors.Is(err, ErrRefreshTokenInvalid) {
		t.Fatalf("新 token 冲突不应被伪装成旧 token 无效: %v", err)
	}
	valid, err := st.IsRefreshTokenValid(ctx, oldJTI)
	if err != nil {
		t.Fatalf("检查旧 token 失败: %v", err)
	}
	if !valid {
		t.Fatal("新 token 写入失败后旧 token 必须回滚为有效")
	}
	if got := refreshTokenRevoked(t, st, oldJTI); got != 0 {
		t.Fatalf("事务回滚后旧 token revoked 应为 0，实际 %d", got)
	}
}

func TestRotateRefreshTokenConditionallyConsumesUnexpiredMatchingUser(t *testing.T) {
	st := newRefreshTokenTestStore(t)
	ctx := context.Background()
	uid := seedRefreshTokenUser(t, st, "rotate_condition")
	otherUID := seedRefreshTokenUser(t, st, "rotate_other")
	oldJTI := "conditional-old"
	newJTI := "conditional-new"
	if err := st.SaveRefreshToken(ctx, oldJTI, uid, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatalf("保存旧 token 失败: %v", err)
	}

	if err := rotateRefreshToken(t, st, ctx, oldJTI, newJTI, otherUID, time.Now().Add(time.Hour).Unix()); !errors.Is(err, ErrRefreshTokenInvalid) {
		t.Fatalf("用户不匹配应返回 ErrRefreshTokenInvalid，实际 %v", err)
	}
	if got := refreshTokenRevoked(t, st, oldJTI); got != 0 {
		t.Fatalf("用户不匹配不能撤销旧 token，实际 revoked=%d", got)
	}
	var count int
	if err := st.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM refresh_tokens WHERE jti = ?`, newJTI).Scan(&count); err != nil {
		t.Fatalf("统计新 token 失败: %v", err)
	}
	if count != 0 {
		t.Fatal("用户不匹配时不应插入新 token")
	}
}

func TestRotateRefreshTokenAllowsOnlyOneConcurrentWinner(t *testing.T) {
	st := newRefreshTokenTestStore(t)
	ctx := context.Background()
	uid := seedRefreshTokenUser(t, st, "rotate_concurrent")
	oldJTI := "concurrent-old"
	if err := st.SaveRefreshToken(ctx, oldJTI, uid, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatalf("保存旧 token 失败: %v", err)
	}

	results := make(chan error, 2)
	for _, newJTI := range []string{"concurrent-new-1", "concurrent-new-2"} {
		go func(jti string) {
			results <- rotateRefreshToken(t, st, ctx, oldJTI, jti, uid, time.Now().Add(time.Hour).Unix())
		}(newJTI)
	}
	var success int
	var invalid int
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			success++
		case errors.Is(err, ErrRefreshTokenInvalid):
			invalid++
		default:
			t.Fatalf("并发轮转出现意外错误: %v", err)
		}
	}
	if success != 1 || invalid != 1 {
		t.Fatalf("并发轮转应一胜一败，实际 success=%d invalid=%d", success, invalid)
	}
}
