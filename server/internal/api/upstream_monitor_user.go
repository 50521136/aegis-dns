package api

import (
	"net/http"
	"slices"
	"time"
)

// Keep tenant responses on an explicit schema, independent of admin diagnostics.
type upstreamUserMetrics struct {
	Samples   int      `json:"samples"`
	Transport int      `json:"transport_failures"`
	DNS       int      `json:"dns_errors"`
	Mean      *float64 `json:"mean_ms"`
	P50       *float64 `json:"p50_ms"`
	P95       *float64 `json:"p95_ms"`
	P99       *float64 `json:"p99_ms"`
}

func userUpstreamMetrics(m upstreamMetrics) upstreamUserMetrics {
	return upstreamUserMetrics{m.Samples, m.Transport, m.DNS, m.Mean, m.P50, m.P95, m.P99}
}

type upstreamUserPoint struct {
	Time int64 `json:"time"`
	upstreamUserMetrics
}

type upstreamUserStats struct {
	Latest  int64               `json:"latest"`
	Summary upstreamUserMetrics `json:"summary"`
	Points  []upstreamUserPoint `json:"points"`
}

type upstreamUserSnapshot struct {
	Now      int64             `json:"now"`
	Domestic upstreamUserStats `json:"domestic"`
	Overseas upstreamUserStats `json:"overseas"`
}

func (m *upstreamMonitor) userSnapshot(hours, bucket int64, index int) upstreamUserSnapshot {
	// All tenants see the same aggregates. Compute each window at most once per 10 seconds.
	m.userMu.Lock()
	defer m.userMu.Unlock()
	now := time.Now().Unix()
	if cached := m.user[index]; cached.Now <= now && now-cached.Now < 10 {
		return cached
	}
	rows := slices.DeleteFunc(m.rows(), func(row upstreamSample) bool { return row.MS == probeSkipped })
	group := func(g int) upstreamUserStats {
		stats := summarizeUpstreams(rows, g, now-hours*3600, now, bucket)
		result := upstreamUserStats{Latest: stats.Latest, Summary: userUpstreamMetrics(stats.Summary), Points: make([]upstreamUserPoint, 0, len(stats.Points))}
		for _, point := range stats.Points {
			result.Points = append(result.Points, upstreamUserPoint{point.Time, userUpstreamMetrics(point.upstreamMetrics)})
		}
		return result
	}
	result := upstreamUserSnapshot{Now: now, Domestic: group(0), Overseas: group(1)}
	m.user[index] = result
	return result
}

func (s *Server) handleUserUpstreamMonitor(w http.ResponseWriter, r *http.Request) {
	hours, bucket, index := upstreamWindow(w, r)
	if hours != 0 {
		writeJSON(w, http.StatusOK, s.upstreamMonitor.userSnapshot(hours, bucket, index))
	}
}
