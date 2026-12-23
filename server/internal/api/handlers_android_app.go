package api

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/store"
)

// handleAndroidAppUse records one authenticated account's app use and handles the
// first-install reward atomically in the store.
func (s *Server) handleAndroidAppUse(w http.ResponseWriter, r *http.Request) {
	if currentUser(r).Role != model.RoleUser {
		writeError(w, http.StatusForbidden, CodeForbidden, "该奖励只适用于普通用户账号", nil)
		return
	}
	var req struct {
		Version     string `json:"version"`
		InstalledAt int64  `json:"installed_at"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Version = strings.TrimSpace(req.Version)
	if !validAndroidAppVersion(req.Version) || req.InstalledAt <= 0 {
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed, "应用版本或首次安装时间无效", nil)
		return
	}

	release, err := s.store.GetAppVersion(r.Context(), "android")
	if err != nil && err != store.ErrNotFound {
		writeStoreError(w, err, "")
		return
	}
	bonusDays, tierID, eligible := 0, "", false
	if release != nil {
		bonusDays = release.BonusDays
		now := time.Now().Unix()
		eligible = bonusDays > 0 && req.Version == release.Version && release.ReleasedAt > 0 &&
			req.InstalledAt >= release.ReleasedAt && req.InstalledAt <= now+300
	}
	if eligible {
		settings, err := s.store.GetSettings(r.Context())
		if err != nil {
			writeStoreError(w, err, "")
			return
		}
		tierID = settings.SignupMemberTier
	}

	result, err := s.store.RecordAndroidAppUse(r.Context(), currentUser(r).ID, req.Version, tierID, bonusDays, eligible)
	if err != nil {
		writeStoreError(w, err, "")
		return
	}
	if result.BonusDays > 0 {
		if s.coord != nil {
			if _, err := s.coord.Changed(r.Context(), currentUser(r).ID); err != nil {
				s.log.Warn("Android 首次使用奖励已发放，但快照更新失败", "user", currentUser(r).ID, "err", err)
			}
		}
		s.store.LogAudit(r.Context(), currentUser(r).ID, "android_app_first_install_bonus", itoa(result.BonusDays), clientIP(r, s.cfg.API.TrustedProxies))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"first_use":     result.FirstUse,
		"bonus_granted": result.BonusDays > 0,
		"bonus_days":    result.BonusDays,
		"member_until":  result.MemberUntil,
	})
}

func (s *Server) handleAdminAndroidApp(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		v, err := s.store.GetAppVersion(r.Context(), "android")
		if err != nil && err != store.ErrNotFound {
			writeStoreError(w, err, "")
			return
		}
		if v == nil {
			v = &model.AppVersion{Channel: "android"}
		}
		usage, err := s.store.AndroidAppUsage(r.Context(), time.Now())
		if err != nil {
			writeStoreError(w, err, "")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"version": v.Version, "url": v.URL, "notes": v.Notes,
			"bonus_days": v.BonusDays, "released_at": v.ReleasedAt, "usage": usage,
		})
		return
	}
	if r.Method != http.MethodPut {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Version   string `json:"version"`
		URL       string `json:"url"`
		Notes     string `json:"notes"`
		BonusDays int    `json:"bonus_days"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Version = strings.TrimSpace(req.Version)
	req.URL = strings.TrimSpace(req.URL)
	req.Notes = strings.TrimSpace(req.Notes)
	if req.BonusDays < 0 || req.BonusDays > 3650 || len([]rune(req.Notes)) > 4000 ||
		(req.Version == "" && (req.URL != "" || req.BonusDays != 0 || req.Notes != "")) ||
		(req.Version != "" && (!validAndroidAppVersion(req.Version) || !validAndroidAppURL(req.URL))) {
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed,
			"请填写数字版本和 HTTPS 地址，奖励为 0–3650 天，说明不超过 4000 字；清空版本时请一并清空其余字段", nil)
		return
	}

	releasedAt := time.Now().Unix()
	if current, err := s.store.GetAppVersion(r.Context(), "android"); err == nil && current.Version == req.Version {
		// Editing a link, notes or reward must not make existing installations look new.
		releasedAt = current.ReleasedAt
	} else if err != nil && err != store.ErrNotFound {
		writeStoreError(w, err, "")
		return
	}
	v := &model.AppVersion{Channel: "android", Version: req.Version, URL: req.URL, Notes: req.Notes, BonusDays: req.BonusDays, ReleasedAt: releasedAt}
	if err := s.store.SaveAppVersion(r.Context(), v); err != nil {
		writeStoreError(w, err, "")
		return
	}
	usage, err := s.store.AndroidAppUsage(r.Context(), time.Now())
	if err != nil {
		writeStoreError(w, err, "")
		return
	}
	s.store.LogAudit(r.Context(), currentUser(r).ID, "admin_android_app_release", req.Version, clientIP(r, s.cfg.API.TrustedProxies))
	writeJSON(w, http.StatusOK, map[string]any{
		"version": v.Version, "url": v.URL, "notes": v.Notes,
		"bonus_days": v.BonusDays, "released_at": v.ReleasedAt, "usage": usage,
	})
}

func validAndroidAppVersion(v string) bool {
	parts := strings.Split(v, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return false
	}
	for _, part := range parts {
		if part == "" || len(part) > 9 {
			return false
		}
		for _, c := range part {
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	return len(v) <= 32
}

func validAndroidAppURL(raw string) bool {
	if len(raw) > 2048 || strings.ContainsAny(raw, " #<>\\\"{}|^` ") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" || u.User != nil || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
	}
	return true
}
