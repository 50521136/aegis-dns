package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	dohSnapshotName = "doh-monitor.json"
	dohMaxSnapshot  = 1 << 20
	dohMaxSamples   = 512
)

var dohMonitorID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

type dohMonitorState struct {
	mu      sync.Mutex
	enabled bool
	key     [sha256.Size]byte
}

func newDoHMonitorState() dohMonitorState {
	key := os.Getenv("AEGIS_DOH_MONITOR_KEY")
	return dohMonitorState{enabled: len(key) >= 40, key: sha256.Sum256([]byte(key))}
}

type dohMonitorCheck struct {
	ID     string   `json:"id"`
	Label  string   `json:"label"`
	Scope  string   `json:"scope"`
	Status string   `json:"status"`
	Stage  string   `json:"stage"`
	TCP    *float64 `json:"tcp_ms"`
	TLS    *float64 `json:"tls_ms"`
	DoH    *float64 `json:"doh_ms"`
	Total  *float64 `json:"total_ms"`
}

type dohMonitorSample struct {
	Time   time.Time         `json:"time"`
	Checks []dohMonitorCheck `json:"checks"`
}

type dohMonitorSnapshot struct {
	Samples []dohMonitorSample `json:"samples"`
}

func validDoHMonitorSnapshot(snapshot dohMonitorSnapshot, now time.Time) bool {
	if len(snapshot.Samples) == 0 || len(snapshot.Samples) > dohMaxSamples {
		return false
	}
	var previous time.Time
	scopes := make(map[string]string)
	for _, row := range snapshot.Samples {
		if !row.Time.After(previous) || row.Time.After(now.Add(time.Minute)) || row.Time.Before(now.Add(-25*time.Hour)) || len(row.Checks) == 0 || len(row.Checks) > 8 {
			return false
		}
		previous = row.Time
		ids := make(map[string]bool, len(row.Checks))
		for _, check := range row.Checks {
			if !dohMonitorID.MatchString(check.ID) || ids[check.ID] || len(check.Label) > 96 || strings.TrimSpace(check.Label) == "" || (check.Scope != "dns" && check.Scope != "path") {
				return false
			}
			ids[check.ID] = true
			if scope, found := scopes[check.ID]; found && scope != check.Scope {
				return false
			}
			scopes[check.ID] = check.Scope
			if len(scopes) > 8 {
				return false
			}
			switch check.Status {
			case "ok", "fail", "unknown":
			default:
				return false
			}
			switch check.Stage {
			case "dns_answer", "path_only", "endpoint_lookup", "tcp_or_unknown", "tls", "http", "media", "wire_shape", "probe_runner", "probe_provider":
			default:
				return false
			}
			if check.Status == "ok" && (check.Total == nil || (check.Scope == "dns" && check.Stage != "dns_answer") || (check.Scope == "path" && check.Stage != "path_only")) {
				return false
			}
			for _, metric := range []*float64{check.TCP, check.TLS, check.DoH, check.Total} {
				if metric != nil && (*metric < 0 || *metric > 120000) {
					return false
				}
			}
		}
	}
	return previous.After(now.Add(-20 * time.Minute))
}

func readDoHMonitorSnapshot(path string) (dohMonitorSnapshot, error) {
	snapshot := dohMonitorSnapshot{Samples: []dohMonitorSample{}}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return snapshot, nil
	}
	if err != nil {
		return snapshot, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, dohMaxSnapshot+1))
	if err != nil {
		return snapshot, err
	}
	if len(data) > dohMaxSnapshot {
		return snapshot, errors.New("monitor snapshot exceeds limit")
	}
	err = json.Unmarshal(data, &snapshot)
	return snapshot, err
}

func writeDoHMonitorSnapshot(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".doh-monitor-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (s *Server) handleDoHMonitorUpload(w http.ResponseWriter, r *http.Request) {
	if !s.dohMonitor.enabled {
		writeError(w, http.StatusNotFound, CodeNotFound, "未启用外网监控上报", nil)
		return
	}
	if r.TLS == nil {
		writeError(w, http.StatusForbidden, CodeForbidden, "上报须直连 HTTPS 管理端口", nil)
		return
	}
	token, hasToken := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	digest := sha256.Sum256([]byte(token))
	if !hasToken || subtle.ConstantTimeCompare(s.dohMonitor.key[:], digest[:]) != 1 {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized, "无效的监控凭据", nil)
		return
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, CodeInvalidRequest, "需要 JSON 数据", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, dohMaxSnapshot)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var snapshot dohMonitorSnapshot
	if decoder.Decode(&snapshot) != nil || decoder.Decode(new(any)) != io.EOF || !validDoHMonitorSnapshot(snapshot, time.Now()) {
		writeError(w, http.StatusBadRequest, CodeInvalidRequest, "监控快照不符合要求", nil)
		return
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidRequest, "无法编码监控快照", nil)
		return
	}
	if len(data) > dohMaxSnapshot {
		writeError(w, http.StatusRequestEntityTooLarge, CodeInvalidRequest, "监控快照过大", nil)
		return
	}
	// Serialize against new reports, so a slow older upload cannot win the rename.
	s.dohMonitor.mu.Lock()
	defer s.dohMonitor.mu.Unlock()
	path := filepath.Join(s.cfg.DataDir, dohSnapshotName)
	previous, err := readDoHMonitorSnapshot(path)
	if err != nil {
		s.log.Warn("读取 DoH 监控快照失败，将使用新快照恢复", "err", err)
	}
	if n := len(previous.Samples); err == nil && n > 0 {
		newest := snapshot.Samples[len(snapshot.Samples)-1].Time
		switch {
		case newest.Before(previous.Samples[n-1].Time):
			writeError(w, http.StatusConflict, CodeConflict, "收到旧的监控快照", nil)
			return
		case newest.Equal(previous.Samples[n-1].Time):
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	if err := writeDoHMonitorSnapshot(path, data); err != nil {
		s.log.Error("保存 DoH 监控快照失败", "err", err)
		writeError(w, http.StatusInternalServerError, CodeInternal, "无法保存监控快照", nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDoHMonitor(w http.ResponseWriter, r *http.Request) {
	var duration time.Duration
	switch r.URL.Query().Get("hours") {
	case "", "1":
		duration = time.Hour
	case "6":
		duration = 6 * time.Hour
	case "24":
		duration = 24 * time.Hour
	default:
		writeError(w, http.StatusBadRequest, CodeInvalidRequest, "仅支持 1、6 或 24 小时", nil)
		return
	}
	snapshot, err := readDoHMonitorSnapshot(filepath.Join(s.cfg.DataDir, dohSnapshotName))
	if err != nil {
		s.log.Warn("加载 DoH 监控快照失败", "err", err)
		writeError(w, http.StatusInternalServerError, CodeInternal, "监控数据暂不可读", nil)
		return
	}
	now := time.Now().UTC()
	reply := struct {
		Enabled bool               `json:"enabled"`
		Stale   bool               `json:"stale"`
		Latest  *dohMonitorSample  `json:"latest"`
		Samples []dohMonitorSample `json:"samples"`
	}{Enabled: s.dohMonitor.enabled, Samples: []dohMonitorSample{}}
	if n := len(snapshot.Samples); n > 0 {
		reply.Latest = &snapshot.Samples[n-1]
		reply.Stale = now.Sub(reply.Latest.Time) > 10*time.Minute
	}
	for _, sample := range snapshot.Samples {
		if !sample.Time.Before(now.Add(-duration)) {
			reply.Samples = append(reply.Samples, sample)
		}
	}
	writeJSON(w, http.StatusOK, reply)
}
