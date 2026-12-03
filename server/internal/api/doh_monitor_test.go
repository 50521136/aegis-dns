package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/50521136/aegis-dns/server/internal/model"
)

func TestDoHMonitorRoutes(t *testing.T) {
	t.Setenv("AEGIS_DOH_MONITOR_KEY", strings.Repeat("m", 43))
	s := newAutoTestServer(t)
	s.cfg.DataDir = t.TempDir()
	h := s.Handler()
	admin := bulkMemberToken(t, s, "monitor-admin", model.RoleAdmin)
	user := bulkMemberToken(t, s, "monitor-user", model.RoleUser)
	const read = "/api/v1/admin/doh-monitor"
	const upload = "/api/v1/monitor/doh"
	now := time.Now().UTC().Truncate(time.Second)
	payload := `{"samples":[{"time":"` + now.Format(time.RFC3339) + `","checks":[{"id":"hk-a","label":"Hong Kong","scope":"dns","status":"ok","stage":"dns_answer","tcp_ms":12,"total_ms":100}]}]}`
	call := func(method, path, token, body string, tls bool, want int) *httptest.ResponseRecorder {
		t.Helper()
		proto := "http://"
		if tls {
			proto = "https://"
		}
		r := httptest.NewRequest(method, proto+"test.local"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatalf("%s %s = %d, want %d; response: %s", method, path, w.Code, want, w.Body)
		}
		return w
	}
	call(http.MethodGet, read, "", "", true, 401)
	call(http.MethodGet, read, user, "", true, 403)
	call(http.MethodGet, read, strings.Repeat("m", 43), "", true, 401)
	w := call(http.MethodGet, read, admin, "", true, 200)
	if !strings.Contains(w.Body.String(), `"samples":[]`) {
		t.Fatalf("missing empty state: %s", w.Body)
	}
	call(http.MethodPut, upload, admin, payload, true, 401)
	call(http.MethodPut, upload, strings.Repeat("m", 43), payload, false, 403)
	call(http.MethodPut, upload, strings.Repeat("m", 43), `{"samples":[]}`, true, 400)
	call(http.MethodPut, upload, strings.Repeat("m", 43), payload+`{}`, true, 400)
	call(http.MethodPut, upload, strings.Repeat("m", 43), strings.Replace(payload, `"tcp_ms":12`, `"tcp_ms":-12`, 1), true, 400)
	call(http.MethodPut, upload, strings.Repeat("m", 43), payload, true, 204)
	call(http.MethodPut, upload, strings.Repeat("m", 43), payload, true, 204)
	older := strings.Replace(payload, now.Format(time.RFC3339), now.Add(-2*time.Minute).Format(time.RFC3339), 1)
	call(http.MethodPut, upload, strings.Repeat("m", 43), older, true, 409)
	large := dohMonitorSnapshot{Samples: make([]dohMonitorSample, 256)}
	for i := range large.Samples {
		checks := make([]dohMonitorCheck, 8)
		for j := range checks {
			checks[j] = dohMonitorCheck{ID: "node-" + strconv.Itoa(j), Label: strings.Repeat("<", 96), Scope: "path", Status: "unknown", Stage: "probe_provider"}
		}
		large.Samples[i] = dohMonitorSample{Time: now.Add(time.Duration(i-254) * time.Second), Checks: checks}
	}
	var raw bytes.Buffer
	enc := json.NewEncoder(&raw)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(large); err != nil || raw.Len() > dohMaxSnapshot {
		t.Fatalf("invalid oversized canonical fixture: %d bytes, %v", raw.Len(), err)
	}
	call(http.MethodPut, upload, strings.Repeat("m", 43), raw.String(), true, 413)
	w = call(http.MethodGet, read, admin, "", true, 200)
	var got struct {
		Samples []struct {
			Time time.Time `json:"time"`
		} `json:"samples"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got.Samples) != 1 || !got.Samples[0].Time.Equal(now) {
		t.Fatalf("unexpected data: %s (%v)", w.Body, err)
	}
	call(http.MethodGet, read+"?hours=9999", admin, "", true, 400)
}
