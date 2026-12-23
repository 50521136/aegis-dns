package api

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-chi/chi/v5"
)

// Serve only operator-installed, versioned application packages. Never expose
// the data directory or let missing APKs fall through to the SPA.
func (s *Server) handleAndroidDownload(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "apk")
	ver := strings.TrimSuffix(strings.TrimPrefix(name, "DNSForge-"), ".apk")
	if name != "DNSForge-"+ver+".apk" || !validAndroidAppVersion(ver) || s.cfg.DataDir == "" {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.cfg.DataDir, "android", name)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !os.SameFile(info, st) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.android.package-archive")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, name, info.ModTime(), f)
}
