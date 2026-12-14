package subsub

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/store"
)

// Identical URLs can publish different bodies within a single refresh group.
// A later 304 must retain the body that produced the saved validator.
func TestGroupKeepsBodyWithValidator(t *testing.T) {
	ctx := t.Context()
	st := newSubTestStore(t)
	var bodies, unchanged atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("If-None-Match") {
		case `"one"`, `"two"`:
			unchanged.Add(1)
			w.WriteHeader(http.StatusNotModified)
		case `"old-a"`:
			bodies.Add(1)
			w.Header().Set("ETag", `"one"`)
			fmt.Fprintln(w, "one.test")
		case `"old-b"`:
			bodies.Add(1)
			w.Header().Set("ETag", `"two"`)
			fmt.Fprintln(w, "two.test")
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	first := newFingerprintSub(t, st, srv.URL)
	user, err := st.CreateUser(ctx, "second-owner", "second-owner@test.local", "x", model.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	second := *first
	second.UserID = user.ID
	if err := st.CreateSub(ctx, &second); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		sub               *model.Subscription
		old, next, domain string
	}{
		{first, `"old-a"`, `"one"`, "one.test"},
		{&second, `"old-b"`, `"two"`, "two.test"},
	}
	for _, tc := range cases {
		if err := st.ReplaceSubEntriesMixed(ctx, tc.sub.ID, []store.SubEntry{{Domain: "old.test", Kind: "block"}}); err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateSubStatus(ctx, tc.sub.ID, tc.old, "", "ok", 1, 1, 0); err != nil {
			t.Fatal(err)
		}
	}
	m, _ := newRecordingManager(t, st)
	for round := 1; round <= 2; round++ {
		if n, failures := m.RefreshAll(ctx); n != 2 || failures != 0 {
			t.Fatalf("round %d refreshed=%d failures=%d", round, n, failures)
		}
		for _, tc := range cases {
			got, err := st.GetSubByID(ctx, tc.sub.ID)
			if err != nil {
				t.Fatal(err)
			}
			block, allow, err := st.SubEntriesByUser(ctx, tc.sub.UserID)
			if err != nil || got.LastETag != tc.next || got.LastCount != 1 || len(allow) != 0 || !slices.Equal(block, []string{tc.domain}) {
				t.Errorf("round %d validator %s saved with %v, want %s and %s, err=%v", round, got.LastETag, block, tc.next, tc.domain, err)
			}
		}
	}
	if bodies.Load() != 2 || unchanged.Load() != 2 {
		t.Errorf("bodies=%d, 304s=%d", bodies.Load(), unchanged.Load())
	}
}
