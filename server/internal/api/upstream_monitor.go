package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/50521136/aegis-dns/server/internal/model"

	"github.com/miekg/dns"
)

const (
	upstreamInterval     = 30 * time.Second
	maxUpstreamsPerGroup = 8
	maxUpstreamRows      = 50000
	maxUpstreamFile      = 3 << 20
	transportFailure     = -1
	dnsFailure           = -2
	probeSkipped         = -3
)

type upstreamSample struct {
	Time  int64   `json:"t"`
	Group int     `json:"g"`
	MS    float64 `json:"ms"`
}

type upstreamMetrics struct {
	Samples   int      `json:"samples"`
	Transport int      `json:"transport_failures"`
	DNS       int      `json:"dns_errors"`
	Skipped   int      `json:"skipped"`
	Mean      *float64 `json:"mean_ms"`
	P50       *float64 `json:"p50_ms"`
	P95       *float64 `json:"p95_ms"`
	P99       *float64 `json:"p99_ms"`
}

type upstreamPoint struct {
	Time int64 `json:"time"`
	upstreamMetrics
}

type upstreamStats struct {
	Configured int             `json:"configured"`
	Monitored  int             `json:"monitored"`
	Latest     int64           `json:"latest"`
	Summary    upstreamMetrics `json:"summary"`
	Points     []upstreamPoint `json:"points"`
}

type upstreamMonitor struct {
	mu      sync.RWMutex
	history []upstreamSample
	userMu  sync.Mutex
	user    [3]upstreamUserSnapshot
	// Probe pools are owned by the polling goroutine, separate from DNS serving.
	clients   map[string]*probeClient
	bootstrap []string
	self      upstreamSelf
	round     uint64
}

func upstreamGroups(cfg *model.GlobalSettings) [2][]string {
	distinct := func(addresses []string) []string {
		seen := map[string]bool{}
		var result []string
		for _, a := range addresses {
			a = strings.TrimSpace(a)
			if a != "" && !seen[a] {
				result = append(result, a)
				seen[a] = true
			}
		}
		return result
	}
	domestic := distinct(cfg.UpstreamsCN)
	if len(domestic) == 0 {
		domestic = distinct(cfg.Upstreams)
	}
	return [2][]string{domestic, distinct(cfg.UpstreamsOS)}
}

func (m *upstreamMonitor) close() {
	for _, p := range m.clients {
		p.close()
	}
	m.clients = nil
}

func (m *upstreamMonitor) collect(ctx context.Context, cfg *model.GlobalSettings, now time.Time) []upstreamSample {
	if m.clients == nil || !slices.Equal(m.bootstrap, cfg.BootstrapDNS) {
		m.close()
		m.clients = make(map[string]*probeClient)
		m.bootstrap = slices.Clone(cfg.BootstrapDNS)
	}
	names := [2][2]string{{"www.baidu.com.", "www.qq.com."}, {"www.google.com.", "www.cloudflare.com."}}
	type probe struct {
		group  int
		name   string
		client *probeClient
	}
	var probes []probe
	active := make(map[string]bool)
	for group, addresses := range upstreamGroups(cfg) {
		for _, address := range addresses[:min(len(addresses), maxUpstreamsPerGroup)] {
			active[address] = true
			if m.clients[address] == nil {
				if p := newProbeClient(address, m.bootstrap, m.self); p != nil {
					m.clients[address] = p
				}
			}
			probes = append(probes, probe{group, names[group][m.round%2], m.clients[address]})
		}
	}
	m.round++
	for address, pool := range m.clients {
		if !active[address] {
			pool.close()
			delete(m.clients, address)
		}
	}
	result := make([]upstreamSample, len(probes))
	var batch sync.WaitGroup
	for i, p := range probes {
		batch.Go(func() {
			query := new(dns.Msg).SetQuestion(p.name, dns.TypeA)
			result[i] = upstreamSample{Time: now.Unix(), Group: p.group, MS: measureUpstream(ctx, p.client, query)}
		})
	}
	batch.Wait()
	return result
}

func validUpstreamAnswer(query, answer *dns.Msg) bool {
	if answer.Id != query.Id || !answer.Response || answer.Opcode != query.Opcode || answer.Truncated ||
		answer.Rcode != dns.RcodeSuccess || len(answer.Question) != 1 ||
		!strings.EqualFold(answer.Question[0].Name, query.Question[0].Name) ||
		answer.Question[0].Qtype != dns.TypeA || answer.Question[0].Qclass != dns.ClassINET {
		return false
	}
	name := query.Question[0].Name
	for range 16 {
		var next string
		for _, rr := range answer.Answer {
			if rr.Header().Class != dns.ClassINET || !strings.EqualFold(rr.Header().Name, name) {
				continue
			}
			switch r := rr.(type) {
			case *dns.A:
				if r.A.IsGlobalUnicast() && !r.A.IsPrivate() {
					return true
				}
			case *dns.CNAME:
				next = r.Target
			}
		}
		if next == "" || strings.EqualFold(next, name) {
			return false
		}
		name = next
	}
	return false
}

func calculateUpstreamMetrics(values []float64) upstreamMetrics {
	result := upstreamMetrics{Samples: len(values)}
	var valid []float64
	var sum float64
	for _, ms := range values {
		switch ms {
		case probeSkipped:
			result.Skipped++
			result.Samples--
		case transportFailure:
			result.Transport++
		case dnsFailure:
			result.DNS++
		default:
			valid = append(valid, ms)
			sum += ms
		}
	}
	if n := len(valid); n > 0 {
		slices.Sort(valid)
		mean := sum / float64(n)
		result.Mean = &mean
		result.P50, result.P95, result.P99 = &valid[(n*50+99)/100-1], &valid[(n*95+99)/100-1], &valid[(n*99+99)/100-1]
	}
	return result
}

func summarizeUpstreams(history []upstreamSample, group int, from, now, bucket int64) upstreamStats {
	var all []float64
	byTime := make(map[int64][]float64)
	start, end := from/bucket*bucket, now/bucket*bucket
	out := upstreamStats{Points: make([]upstreamPoint, 0, (end-start)/bucket+1)}
	for _, row := range history {
		if row.Group != group || row.Time < from || row.Time > now {
			continue
		}
		out.Latest = max(out.Latest, row.Time)
		all = append(all, row.MS)
		key := row.Time / bucket * bucket
		byTime[key] = append(byTime[key], row.MS)
	}
	out.Summary = calculateUpstreamMetrics(all)
	for key := start; key <= end; key += bucket {
		out.Points = append(out.Points, upstreamPoint{key, calculateUpstreamMetrics(byTime[key])})
	}
	return out
}

func loadUpstreamHistory(path string, now int64) ([]upstreamSample, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxUpstreamFile+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxUpstreamFile {
		return nil, io.ErrShortBuffer
	}
	var encoded []struct {
		Time  *int64   `json:"t"`
		Group *int     `json:"g"`
		MS    *float64 `json:"ms"`
	}
	if err := json.Unmarshal(data, &encoded); err != nil {
		return nil, err
	}
	rows := make([]upstreamSample, 0, len(encoded))
	for _, row := range encoded {
		if row.Time != nil && row.Group != nil && row.MS != nil {
			rows = append(rows, upstreamSample{*row.Time, *row.Group, *row.MS})
		}
	}
	return trimUpstreamHistory(rows, now), nil
}

func trimUpstreamHistory(rows []upstreamSample, now int64) []upstreamSample {
	rows = slices.DeleteFunc(rows, func(row upstreamSample) bool {
		return row.Time < now-86400 || row.Time > now || row.Group < 0 || row.Group > 1 ||
			(row.MS < 0 && row.MS != transportFailure && row.MS != dnsFailure && row.MS != probeSkipped) || row.MS > 10000
	})
	return rows[max(0, len(rows)-maxUpstreamRows):]
}

func saveUpstreamHistory(path string, rows []upstreamSample) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".upstream-monitor-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := json.NewEncoder(f).Encode(rows); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (s *Server) RunUpstreamMonitor(ctx context.Context) {
	m := &s.upstreamMonitor
	defer m.close()
	path := filepath.Join(s.cfg.DataDir, "upstream-monitor.json")
	rows, err := loadUpstreamHistory(path, time.Now().Unix())
	if err != nil {
		s.log.Warn("读取上游监控历史失败", "err", err)
	}
	m.mu.Lock()
	m.history = rows
	m.mu.Unlock()
	ticker := time.NewTicker(upstreamInterval)
	defer ticker.Stop()
	var saved time.Time
	for {
		if ctx.Err() != nil {
			return
		}
		now := time.Now()
		cfg, err := s.store.GetSettings(ctx)
		if err == nil {
			s.upstreamListenMu.RLock()
			self := newUpstreamSelf(s.cfg, cfg.Domain)
			s.upstreamListenMu.RUnlock()
			if !reflect.DeepEqual(m.self, self) {
				m.close()
				m.self = self
			}
			batch := m.collect(ctx, cfg, now)
			if ctx.Err() != nil {
				return
			}
			m.mu.Lock()
			m.history = trimUpstreamHistory(append(m.history, batch...), now.Unix())
			rows = m.history
			m.mu.Unlock()
			if len(rows) > 0 && now.Sub(saved) >= time.Minute {
				if err := saveUpstreamHistory(path, rows); err != nil {
					s.log.Warn("写入上游监控历史失败", "err", err)
				} else {
					saved = now
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func upstreamWindow(w http.ResponseWriter, r *http.Request) (hours, bucket int64, index int) {
	switch r.URL.Query().Get("hours") {
	case "1":
		return 1, 60, 0
	case "6":
		return 6, 300, 1
	case "", "24":
		return 24, 600, 2
	default:
		writeError(w, http.StatusBadRequest, CodeInvalidRequest, "仅支持 1、6 或 24 小时", nil)
		return 0, 0, 0
	}
}

func (m *upstreamMonitor) rows() []upstreamSample {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return slices.Clone(m.history)
}

func (s *Server) handleUpstreamMonitor(w http.ResponseWriter, r *http.Request) {
	hours, bucket, _ := upstreamWindow(w, r)
	if hours == 0 {
		return
	}
	cfg, err := s.store.GetSettings(r.Context())
	if err != nil {
		writeStoreError(w, err, "")
		return
	}
	groups := upstreamGroups(cfg)
	rows := s.upstreamMonitor.rows()
	now := time.Now().Unix()
	var data [2]upstreamStats
	for g, addresses := range groups {
		data[g] = summarizeUpstreams(rows, g, now-hours*3600, now, bucket)
		data[g].Configured = len(addresses)
		data[g].Monitored = min(len(addresses), maxUpstreamsPerGroup)
	}
	writeJSON(w, http.StatusOK, map[string]any{"domestic": data[0], "overseas": data[1], "now": now})
}
