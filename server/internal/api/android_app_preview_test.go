package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/50521136/aegis-dns/server/internal/model"
)

func TestAndroidAppWebPreviewDoesNotActivateOrGrant(t *testing.T) {
	s, user, admin := newAndroidAppAPITestServer(t)
	h := s.Handler()
	ctx := context.Background()
	token := androidAccess(t, s, user)
	const path = "/api/v1/me/android-app"
	const url = "https://downloads.example/app.apk"
	app := &model.AppVersion{Channel: "android", Version: "2.1.3", URL: url, BonusDays: 17}
	if err := s.store.SaveAppVersion(ctx, app); err != nil {
		t.Fatal(err)
	}
	for auth, want := range map[string]int{"": http.StatusUnauthorized, androidAccess(t, s, admin): http.StatusForbidden, token: http.StatusOK} {
		rec := androidAppRequest(t, h, http.MethodGet, path, nil, auth)
		if rec.Code != want {
			t.Fatalf("preview HTTP %d, want %d", rec.Code, want)
		}
	}
	preview := func(used bool, days int) {
		t.Helper()
		rec := androidAppRequest(t, h, http.MethodGet, path, nil, token)
		var got map[string]any
		if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") ||
			json.Unmarshal(rec.Body.Bytes(), &got) != nil || len(got) != 4 ||
			got["version"] != app.Version || got["url"] != app.URL ||
			got["used"] != used || got["bonus_days"] != float64(days) {
			t.Fatalf("unexpected web preview %d %s", rec.Code, rec.Body.String())
		}
	}
	preview(false, 17)
	if err := s.store.SetMembership(ctx, user.ID, "", model.MemberForever); err != nil {
		t.Fatal(err)
	}
	preview(false, 0)
	if err := s.store.SetMembership(ctx, user.ID, "", 0); err != nil {
		t.Fatal(err)
	}
	preview(false, 17)
	usage, err := s.store.AndroidAppUsage(ctx, time.Now())
	if err != nil || usage.Total != 0 {
		t.Fatal(usage, err)
	}
	status, err := s.store.AndroidAppBonusStatus(ctx, user.ID)
	if err != nil || !status.FirstUse || status.ClaimAvailable || status.MemberUntil != 0 {
		t.Fatal(status, err)
	}
	if grant, err := s.store.ClaimAndroidAppBonus(ctx, user.ID, 17, "local"); err != nil || grant.Granted || grant.Claimed {
		t.Fatal(grant, err)
	}
	if _, err := s.store.RecordAndroidAppUse(ctx, user.ID, "1.2.1"); err != nil {
		t.Fatal(err)
	}
	preview(true, 17)
	for _, n := range []int{0, 8} {
		app.BonusDays = n
		if err := s.store.SaveAppVersion(ctx, app); err != nil {
			t.Fatal(err)
		}
		preview(true, n)
	}
	grant, err := s.store.ClaimAndroidAppBonus(ctx, user.ID, 8, "local")
	if err != nil || !grant.Granted {
		t.Fatal(grant, err)
	}
	preview(true, 0)
}
