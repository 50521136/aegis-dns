package api

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/50521136/aegis-dns/server/internal/store"
)

func TestInvalidReleaseAssetPrefixDoesNotChangeStoredSettings(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	before, err := st.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	before.ReleaseAssetPrefix = "https://previous.example/github/"
	if err := st.SaveSettingsAndInvalidate(ctx, before); err != nil {
		t.Fatal(err)
	}

	s := &Server{store: st}
	req := httptest.NewRequest("PUT", "/api/v1/admin/settings", strings.NewReader(`{"release_asset_prefix":"https://user:pass@mirror.example/path"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.handleAdminUpdateSettings(rec, req)
	if rec.Code != 400 {
		t.Fatalf("invalid prefix status = %d, body=%s; want 400", rec.Code, rec.Body.String())
	}
	after, err := st.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after.ReleaseAssetPrefix != "https://previous.example/github/" {
		t.Fatalf("invalid update dirtied stored setting: %q", after.ReleaseAssetPrefix)
	}
}
