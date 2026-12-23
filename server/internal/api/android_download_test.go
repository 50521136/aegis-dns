package api

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestAndroidDownloadUsesSeparatePersistentDirectory(t *testing.T) {
	s, _, _ := newAndroidAppAPITestServer(t)
	s.cfg.DataDir = t.TempDir()
	dir := filepath.Join(s.cfg.DataDir, "android")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := "DNSForge-1.2.1.apk"
	data := []byte("test fixture for download transport")
	if err := os.WriteFile(filepath.Join(dir, file), data, 0600); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec := androidAppRequest(t, h, method, "/downloads/"+file, nil, "")
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/vnd.android.package-archive" || rec.Header().Get("Content-Disposition") != `attachment; filename="`+file+`"` {
			t.Fatalf("%s status=%d headers=%v", method, rec.Code, rec.Header())
		}
		if method == http.MethodGet && !bytes.Equal(rec.Body.Bytes(), data) || method == http.MethodHead && rec.Body.Len() != 0 {
			t.Fatal("wrong response body")
		}
	}
	for _, path := range []string{"/downloads/DNSForge-1.2.2.apk", "/downloads/other.apk", "/downloads/unrelated", "/not-an-apk.apk"} {
		if rec := androidAppRequest(t, h, http.MethodGet, path, nil, ""); rec.Code != 404 {
			t.Fatalf("%s: expected 404, got %d", path, rec.Code)
		}
	}
}
