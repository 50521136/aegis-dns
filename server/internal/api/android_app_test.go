package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/50521136/aegis-dns/server/internal/config"
	"github.com/50521136/aegis-dns/server/internal/coord"
	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/store"
)

func newAndroidAppAPITestServer(t *testing.T) (*Server, *model.User, *model.User) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "android-app-api.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{Domain: "dns.test.local"}
	cfg.API.JWTSecret = "0123456789abcdef0123456789abcdef"
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := New(cfg, st, nil, nil, nil, log)
	s.coord = coord.New(st, filepath.Join(t.TempDir(), "snapshot.json"), log)
	user, err := st.CreateUser(context.Background(), "android_user", "android_user@test.local", "hash", model.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := st.CreateUser(context.Background(), "android_admin", "android_admin@test.local", "hash", model.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	return s, user, admin
}

func androidAppRequest(t *testing.T, h http.Handler, method, path string, body any, token string) *httptest.ResponseRecorder {
	t.Helper()
	var in io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		in = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, path, in)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func androidAccess(t *testing.T, s *Server, u *model.User) string {
	t.Helper()
	pair, err := s.tokens.Issue(u.ID, u.Role)
	if err != nil {
		t.Fatal(err)
	}
	return pair.AccessToken
}

func TestAdminAndroidAppReleaseControlsAccessAndValidation(t *testing.T) {
	s, user, admin := newAndroidAppAPITestServer(t)
	h := s.Handler()
	userToken := androidAccess(t, s, user)
	adminToken := androidAccess(t, s, admin)
	if got := androidAppRequest(t, h, http.MethodGet, "/api/v1/admin/android-app", nil, userToken); got.Code != http.StatusForbidden {
		t.Fatalf("user GET admin app settings status=%d body=%s", got.Code, got.Body.String())
	}
	payload := map[string]any{"version": "1.2.1", "url": "https://downloads.example/DNSForge-1.2.1.apk", "notes": "修复与更新", "bonus_days": 14}
	if got := androidAppRequest(t, h, http.MethodPut, "/api/v1/admin/android-app", payload, userToken); got.Code != http.StatusForbidden {
		t.Fatalf("user PUT admin app settings status=%d body=%s", got.Code, got.Body.String())
	}
	if got := androidAppRequest(t, h, http.MethodPut, "/api/v1/admin/android-app", map[string]any{"version": "1.2.1", "url": "http://downloads.example/app.apk", "bonus_days": 14}, adminToken); got.Code != http.StatusUnprocessableEntity {
		t.Fatalf("insecure download URL status=%d body=%s", got.Code, got.Body.String())
	}
	for _, badURL := range []string{"https://host.example:99999/app.apk", "https://host.example/app.apk#part", "https://host.example/bad path.apk", "https://host.example:0/app.apk"} {
		invalid := map[string]any{"version": "1.2.1", "url": badURL}
		if rec := androidAppRequest(t, h, http.MethodPut, "/api/v1/admin/android-app", invalid, adminToken); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("accepted unusable URL %s: %d", badURL, rec.Code)
		}
	}
	savedRec := androidAppRequest(t, h, http.MethodPut, "/api/v1/admin/android-app", payload, adminToken)
	if savedRec.Code != http.StatusOK {
		t.Fatalf("admin save status=%d body=%s", savedRec.Code, savedRec.Body.String())
	}
	var saved map[string]any
	if err := json.Unmarshal(savedRec.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	if saved["version"] != "1.2.1" || saved["url"] != payload["url"] || saved["bonus_days"] != float64(14) {
		t.Fatalf("saved release=%v", saved)
	}
	if usage, ok := saved["usage"].(map[string]any); !ok || usage["total"] != float64(0) {
		t.Fatalf("saved response lacks usage totals: %v", saved)
	}
	adminRead := androidAppRequest(t, h, http.MethodGet, "/api/v1/admin/android-app", nil, adminToken)
	if adminRead.Code != http.StatusOK {
		t.Fatalf("admin readback status=%d body=%s", adminRead.Code, adminRead.Body.String())
	}
	var release model.AppVersion
	if err := json.Unmarshal(adminRead.Body.Bytes(), &release); err != nil {
		t.Fatal(err)
	}
	if release.Version != "1.2.1" || release.BonusDays != 14 || release.ReleasedAt == 0 {
		t.Fatalf("admin readback=%+v", release)
	}
}

func TestPublicConfigExposesAndroidReleaseWithoutRewardSetting(t *testing.T) {
	s, _, _ := newAndroidAppAPITestServer(t)
	released := time.Now().Unix()
	if err := s.store.SaveAppVersion(context.Background(), &model.AppVersion{Channel: "android", Version: "1.2.1", URL: "https://downloads.example/app.apk", Notes: "更新说明", ReleasedAt: released, BonusDays: 14}); err != nil {
		t.Fatal(err)
	}
	rec := androidAppRequest(t, s.Handler(), http.MethodGet, "/api/v1/public/config", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("public config status=%d body=%s", rec.Code, rec.Body.String())
	}
	var data map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	if data["app_latest_version"] != "1.2.1" || data["app_download_url"] != "https://downloads.example/app.apk" || data["app_release_notes"] != "更新说明" {
		t.Fatalf("public app update config=%v", data)
	}
	if _, ok := data["bonus_days"]; ok {
		t.Fatalf("the first-install bonus setting should not be part of the public release payload: %v", data)
	}
}

func TestAndroidAppActivationOffersRewardAndExplicitClaimGrantsOnce(t *testing.T) {
	s, user, admin := newAndroidAppAPITestServer(t)
	h := s.Handler()
	token := androidAccess(t, s, user)
	if err := s.store.SaveAppVersion(context.Background(), &model.AppVersion{Channel: "android", Version: "1.2.1", URL: "https://downloads.example/app.apk", ReleasedAt: time.Now().Unix(), BonusDays: 9}); err != nil {
		t.Fatal(err)
	}
	activation := androidAppRequest(t, h, http.MethodPost, "/api/v1/me/android-app", map[string]any{"version": "1.2.1"}, token)
	if activation.Code != http.StatusOK {
		t.Fatalf("activation status=%d body=%s", activation.Code, activation.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(activation.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["claim_available"] != true || got["already_claimed"] != false || got["bonus_days"] != float64(9) || got["bonus_granted"] != false {
		t.Fatalf("activation should invite but not grant: %v", got)
	}
	stored, err := s.store.GetUser(context.Background(), user.ID)
	if err != nil || stored.MemberUntil != 0 {
		t.Fatalf("login automatically changed membership: user=%+v err=%v", stored, err)
	}
	if denied := androidAppRequest(t, h, http.MethodPost, "/api/v1/me/android-app/claim", map[string]any{"version": "1.2.1", "expected_days": 9}, androidAccess(t, s, admin)); denied.Code != http.StatusForbidden {
		t.Fatalf("administrator must not claim: status=%d body=%s", denied.Code, denied.Body.String())
	}
	claim := androidAppRequest(t, h, http.MethodPost, "/api/v1/me/android-app/claim", map[string]any{"version": "1.2.1", "expected_days": 9}, token)
	if claim.Code != http.StatusOK {
		t.Fatalf("explicit claim status=%d body=%s", claim.Code, claim.Body.String())
	}
	if err := json.Unmarshal(claim.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["claimed"] != true || got["bonus_granted"] != true || got["bonus_days"] != float64(9) {
		t.Fatalf("explicit claim result=%v", got)
	}
	repeat := androidAppRequest(t, h, http.MethodPost, "/api/v1/me/android-app/claim", map[string]any{"version": "1.2.1", "expected_days": 9}, token)
	if repeat.Code != http.StatusOK {
		t.Fatalf("repeat claim status=%d body=%s", repeat.Code, repeat.Body.String())
	}
	if err := json.Unmarshal(repeat.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["claimed"] != true || got["bonus_granted"] != false || got["bonus_days"] != float64(0) {
		t.Fatalf("repeat claim must not grant twice: %v", got)
	}
	status := androidAppRequest(t, h, http.MethodPost, "/api/v1/me/android-app", map[string]any{"version": "1.2.1"}, token)
	if err := json.Unmarshal(status.Body.Bytes(), &got); err != nil || got["claim_available"] != false || got["already_claimed"] != true || got["bonus_granted"] != false {
		t.Fatalf("post-claim activation=%v err=%v", got, err)
	}
	usage := androidAppRequest(t, h, http.MethodGet, "/api/v1/admin/android-app", nil, androidAccess(t, s, admin))
	if usage.Code != http.StatusOK {
		t.Fatalf("admin usage status=%d body=%s", usage.Code, usage.Body.String())
	}
	var adminData map[string]any
	if err := json.Unmarshal(usage.Body.Bytes(), &adminData); err != nil {
		t.Fatal(err)
	}
	stats := adminData["usage"].(map[string]any)
	if stats["total"] != float64(1) || stats["active_7d"] != float64(1) || stats["active_30d"] != float64(1) {
		t.Fatalf("usage after activation=%v", stats)
	}
}

func TestAndroidAppClaimAllowsExistingUnclaimedAccountAfterUpgrade(t *testing.T) {
	s, user, _ := newAndroidAppAPITestServer(t)
	h, token := s.Handler(), androidAccess(t, s, user)
	ctx := context.Background()
	if err := s.store.SaveAppVersion(ctx, &model.AppVersion{Channel: "android", Version: "1.2.1", URL: "https://downloads.example/app.apk", ReleasedAt: time.Now().Unix(), BonusDays: 12}); err != nil {
		t.Fatal(err)
	}
	old := androidAppRequest(t, h, http.MethodPost, "/api/v1/me/android-app", map[string]any{"version": "1.2.0", "installed_at": time.Now().Add(-time.Hour).Unix()}, token)
	var got map[string]any
	if err := json.Unmarshal(old.Body.Bytes(), &got); err != nil || got["claim_available"] != true || got["bonus_granted"] != false {
		t.Fatalf("old version activation=%v err=%v", got, err)
	}
	bad := androidAppRequest(t, h, http.MethodPost, "/api/v1/me/android-app/claim", map[string]any{"version": "1.2.2", "expected_days": -1}, token)
	if bad.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid reward quote accepted: %d", bad.Code)
	}
	if err := s.store.SaveAppVersion(ctx, &model.AppVersion{Channel: "android", Version: "1.2.2", URL: "https://downloads.example/app.apk", ReleasedAt: time.Now().Add(time.Second).Unix(), BonusDays: 12}); err != nil {
		t.Fatal(err)
	}
	upgraded := androidAppRequest(t, h, http.MethodPost, "/api/v1/me/android-app", map[string]any{"version": "1.2.2", "installed_at": time.Now().Add(-time.Hour).Unix()}, token)
	if upgraded.Code != http.StatusOK || json.Unmarshal(upgraded.Body.Bytes(), &got) != nil || got["claim_available"] != true || got["bonus_granted"] != false {
		t.Fatalf("unclaimed pre-upgrade user should be offered claim: status=%d result=%v", upgraded.Code, got)
	}
}

func TestAndroidAppManualOfferDisabledThenEnabledAndDaysChange(t *testing.T) {
	s, user, _ := newAndroidAppAPITestServer(t)
	h, token := s.Handler(), androidAccess(t, s, user)
	ctx := context.Background()
	const report = "/api/v1/me/android-app"
	const claim = report + "/claim"
	save := func(days int) {
		t.Helper()
		if err := s.store.SaveAppVersion(ctx, &model.AppVersion{Channel: "android", Version: "1.2.2", URL: "https://downloads.example/app.apk", BonusDays: days, ReleasedAt: time.Now().Unix()}); err != nil {
			t.Fatal(err)
		}
	}
	call := func(method, path string, body any) map[string]any {
		t.Helper()
		rec := androidAppRequest(t, h, method, path, body, token)
		var data map[string]any
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &data) != nil {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		return data
	}
	payload := map[string]any{"version": "1.2.2", "expected_days": 30}
	save(30)
	if got := call("POST", claim, payload); got["bonus_granted"] != false {
		t.Fatal("claimed before app usage", got)
	}
	save(0)
	if got := call("POST", report, map[string]any{"version": "1.2.1", "installed_at": 1}); got["claim_available"] != false || got["bonus_granted"] != false {
		t.Fatal("legacy disabled", got)
	}
	save(30)
	if got := call("GET", claim, nil); got["claim_available"] != true || got["bonus_days"] != float64(30) {
		t.Fatal("previously used account lost eligibility", got)
	}
	save(6)
	if got := call("POST", claim, payload); got["bonus_granted"] != false || got["claimed"] != false {
		t.Fatal("stale confirmation granted", got)
	}
	if got := call("GET", claim, nil); got["claim_available"] != true || got["bonus_days"] != float64(6) {
		t.Fatal(got)
	}
	payload["expected_days"] = 6
	if got := call("POST", claim, payload); got["bonus_granted"] != true || got["bonus_days"] != float64(6) {
		t.Fatal(got)
	}
	save(30)
	if got := call("GET", claim, nil); got["claim_available"] != false || got["already_claimed"] != true {
		t.Fatal(got)
	}
	for _, method := range []string{"GET", "POST"} {
		if rec := androidAppRequest(t, h, method, claim, nil, ""); rec.Code != 401 {
			t.Fatalf("anonymous %s: %d", method, rec.Code)
		}
	}
}

func TestAndroidAppActivationRejectsInvalidVersionAndAdmins(t *testing.T) {
	s, user, admin := newAndroidAppAPITestServer(t)
	h := s.Handler()
	token := androidAccess(t, s, user)
	for _, body := range []map[string]any{{"version": ""}, {"version": "not-version"}} {
		if got := androidAppRequest(t, h, http.MethodPost, "/api/v1/me/android-app", body, token); got.Code != http.StatusUnprocessableEntity {
			t.Fatalf("invalid activation payload %v status=%d body=%s", body, got.Code, got.Body.String())
		}
	}
	if got := androidAppRequest(t, h, http.MethodPost, "/api/v1/me/android-app", map[string]any{"version": "1.2.1"}, androidAccess(t, s, admin)); got.Code != http.StatusForbidden {
		t.Fatalf("admin use report status=%d body=%s", got.Code, got.Body.String())
	}
}
