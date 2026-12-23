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

// The web panel may advertise an offer before first use. It must never record
// an activation or grant eligibility for the app-only claim endpoint.
func (s *Server) handleAndroidAppPreview(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if u.Role != model.RoleUser {
		writeError(w, http.StatusForbidden, CodeForbidden, "该入口只适用于普通用户账号", nil)
		return
	}
	offer, err := s.store.AndroidAppPreview(r.Context(), u.ID)
	if err != nil {
		writeStoreError(w, err, "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version": offer.LatestVersion, "url": offer.DownloadURL,
		"used": !offer.FirstUse, "bonus_days": offer.BonusDays,
	})
}

// App use and status never grant a reward. Old clients still send installed_at.
func (s *Server) handleAndroidAppUse(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if u.Role != model.RoleUser {
		writeError(w, http.StatusForbidden, CodeForbidden, "该奖励只适用于普通用户账号", nil)
		return
	}
	var result store.AndroidAppActivationResult
	var err error
	if r.Method == http.MethodGet {
		result, err = s.store.AndroidAppBonusStatus(r.Context(), u.ID)
	} else {
		var req struct {
			Version     string `json:"version"`
			InstalledAt int64  `json:"installed_at"` // 旧版兼容，不依赖设备安装时间。
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		req.Version = strings.TrimSpace(req.Version)
		if !validAndroidAppVersion(req.Version) {
			writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed, "应用版本无效", nil)
			return
		}
		result, err = s.store.RecordAndroidAppUse(r.Context(), u.ID, req.Version)
	}
	if err != nil {
		writeStoreError(w, err, "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"first_use": result.FirstUse, "claim_available": result.ClaimAvailable,
		"already_claimed": result.AlreadyClaimed, "permanent_member": result.PermanentMember,
		"bonus_granted": false, "bonus_days": result.BonusDays, "member_until": result.MemberUntil,
	})
}

func (s *Server) handleAndroidAppClaim(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if u.Role != model.RoleUser {
		writeError(w, http.StatusForbidden, CodeForbidden, "该奖励只适用于普通用户账号", nil)
		return
	}
	var req struct {
		Version      string `json:"version"`
		ExpectedDays int    `json:"expected_days"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if !validAndroidAppVersion(strings.TrimSpace(req.Version)) || req.ExpectedDays < 1 || req.ExpectedDays > 3650 {
		writeError(w, http.StatusUnprocessableEntity, CodeValidationFailed, "请刷新 APP 会员福利后重试", nil)
		return
	}
	result, err := s.store.ClaimAndroidAppBonus(r.Context(), u.ID, req.ExpectedDays, clientIP(r, s.cfg.API.TrustedProxies))
	if err != nil {
		writeStoreError(w, err, "")
		return
	}
	if result.Granted && s.coord != nil {
		if _, err := s.coord.Changed(r.Context(), u.ID); err != nil {
			s.log.Warn("Android 会员奖励已领取，但快照更新失败", "user", u.ID, "err", err)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"claimed": result.Claimed, "bonus_granted": result.Granted,
		"permanent_member": result.PermanentMember, "bonus_days": result.BonusDays, "member_until": result.MemberUntil,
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
