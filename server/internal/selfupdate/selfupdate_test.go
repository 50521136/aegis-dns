package selfupdate

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNormalizeReleasePrefix(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  string
	}{
		{" https://mirror.example/github ", "https://mirror.example/github/"},
		{"http://127.0.0.1:8080/prefix/", "http://127.0.0.1:8080/prefix/"},
		{"", ""},
	} {
		got, err := NormalizeReleasePrefix(tc.input)
		if err != nil || got != tc.want {
			t.Errorf("NormalizeReleasePrefix(%q) = %q, %v; want %q", tc.input, got, err, tc.want)
		}
	}
}

func TestNormalizeReleasePrefixRejectsUnsafeURLs(t *testing.T) {
	for _, input := range []string{
		"github.com/owner/repo",
		"ftp://mirror.example/path",
		"https://user:pass@mirror.example/path",
		"https://mirror.example/path?token=x",
		"https://mirror.example/path#fragment",
		"https://mirror.example/path?",
		"https://mirror.example/path#",
		"https://mirror.example:bad/path",
		"https://mirror.example:65536/path",
		"https://mirror.example:/path",
		"https://[not-ip]/path",
		"https://mirror.example/path\\oops",
		"https:///path",
	} {
		if got, err := NormalizeReleasePrefix(input); err == nil {
			t.Errorf("NormalizeReleasePrefix(%q) = %q, expected error", input, got)
		}
	}
}

func TestDownloadURLsUsesCustomPrefixBeforeDeduplicatedMirrors(t *testing.T) {
	oldMirrors := releaseMirrors
	releaseMirrors = []string{"https://builtin.example/prefix/", "https://builtin.example/prefix/", "https://second.example/"}
	defer func() { releaseMirrors = oldMirrors }()
	if err := SetReleasePrefix("https://custom.example/path"); err != nil {
		t.Fatal(err)
	}
	defer SetReleasePrefix("")

	raw := "https://github.com/example/repo/releases/download/v1/a.tar.gz"
	got := downloadURLs(raw)
	want := []string{
		"https://custom.example/path/" + raw,
		"https://builtin.example/prefix/" + raw,
		"https://second.example/" + raw,
		raw,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("downloadURLs() = %#v, want %#v", got, want)
	}
}

func TestDownloadURLsOnlyWrapsRealGitHubAssets(t *testing.T) {
	if err := SetReleasePrefix("https://custom.example/path/"); err != nil {
		t.Fatal(err)
	}
	defer SetReleasePrefix("")
	for _, raw := range []string{
		"https://github.com.evil.example/file",
		"https://example.com/file",
		"https://github.com/example/repo",
		"https://github.com/example/repo/releases/latest",
		"https://github.com:444/example/repo/releases/download/v1/a.tar.gz",
		"https://user:pass@github.com/example/repo/releases/download/v1/a.tar.gz",
		"https://api.github.com/repos/example/repo/releases/latest",
	} {
		if got := downloadURLs(raw); len(got) != 1 || got[0] != raw {
			t.Errorf("downloadURLs(%q) = %#v, want raw URL only", raw, got)
		}
	}
}

func TestDownloadURLsMirrorGitHubAssetsOnly(t *testing.T) {
	defer SetReleasePrefix("")
	urls := downloadURLs("https://github.com/example/repo/releases/download/v1/a.tar.gz")
	if len(urls) != len(releaseMirrors)+1 {
		t.Fatalf("got %d URLs, want mirrors plus direct", len(urls))
	}
	if !strings.HasPrefix(urls[0], releaseMirrors[0]) {
		t.Fatalf("first URL = %q, want mirror", urls[0])
	}
	if got := downloadURLs("https://example.com/file"); len(got) != 1 || got[0] != "https://example.com/file" {
		t.Fatalf("non-GitHub URL candidates = %#v", got)
	}
}

func TestDownloadVerifiedReservesBudgetForBuiltinAfterStalledCustomPrefix(t *testing.T) {
	payload := []byte("verified from built-in mirror")
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])

	var customAttempts atomic.Int32
	custom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		customAttempts.Add(1)
		<-r.Context().Done()
	}))
	defer custom.Close()

	var builtinAttempts atomic.Int32
	builtin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		builtinAttempts.Add(1)
		_, _ = w.Write(payload)
	}))
	defer builtin.Close()

	oldMirrors := releaseMirrors
	releaseMirrors = []string{builtin.URL + "/"}
	defer func() { releaseMirrors = oldMirrors }()
	if err := SetReleasePrefix(custom.URL + "/custom"); err != nil {
		t.Fatal(err)
	}
	defer SetReleasePrefix("")

	path, err := downloadVerifiedWithTimeout(
		context.Background(),
		"https://github.com/example/repo/releases/download/v1/a.tar.gz",
		wantSHA,
		300*time.Millisecond,
	)
	if err != nil {
		t.Fatalf("fallback to built-in mirror failed: %v", err)
	}
	defer os.Remove(path)
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("downloaded bytes = %q, err=%v", got, err)
	}
	if customAttempts.Load() != 1 || builtinAttempts.Load() != 1 {
		t.Fatalf("attempts: custom=%d builtin=%d; want one of each", customAttempts.Load(), builtinAttempts.Load())
	}
}

func TestCustomPrefixDoesNotReceiveGitHubToken(t *testing.T) {
	payload := []byte("asset without token")
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])
	authHeader := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader <- r.Header.Get("Authorization")
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	if err := SetReleasePrefix(server.URL + "/github"); err != nil {
		t.Fatal(err)
	}
	defer SetReleasePrefix("")
	t.Setenv("GITHUB_TOKEN", "test-token")

	path, err := downloadVerifiedWithTimeout(
		context.Background(),
		"https://github.com/example/repo/releases/download/v1/a.tar.gz",
		wantSHA,
		2*time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(path)
	if got := <-authHeader; got != "" {
		t.Fatalf("custom asset source received Authorization header %q", got)
	}
}

func TestDownloadVerifiedChecksDigest(t *testing.T) {
	good := []byte("verified release asset")
	sum := sha256.Sum256(good)
	want := hex.EncodeToString(sum[:])
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(good)
	}))
	defer server.Close()
	path, err := downloadVerified(context.Background(), server.URL, want)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(good) {
		t.Fatalf("download contents = %q, err=%v", got, err)
	}
	if _, err := downloadVerified(context.Background(), server.URL, "bad"); err == nil {
		t.Fatal("expected digest mismatch")
	}
}

func TestAssetDigestValidation(t *testing.T) {
	sum := sha256.Sum256([]byte("asset"))
	valid := "sha256:" + hex.EncodeToString(sum[:])
	if got := assetDigest([]Asset{{Name: "asset.tar.gz", Digest: valid}}, "asset.tar.gz"); got != strings.TrimPrefix(valid, "sha256:") {
		t.Fatalf("assetDigest = %q", got)
	}
	for _, digest := range []string{"sha256:xyz", "sha256:abcd"} {
		if got := assetDigest([]Asset{{Name: "asset.tar.gz", Digest: digest}}, "asset.tar.gz"); got != "" {
			t.Fatalf("invalid digest %q accepted as %q", digest, got)
		}
	}
}

func TestExtractBinaryRejectsUnsafeArchives(t *testing.T) {
	for _, tc := range []struct {
		name string
		hdr  *tar.Header
	}{
		{"parent traversal", &tar.Header{Name: "../escape", Mode: 0755, Size: 1, Typeflag: tar.TypeReg}},
		{"symlink", &tar.Header{Name: "bin", Linkname: "target", Typeflag: tar.TypeSymlink}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := filepath.Join(t.TempDir(), "asset.tar.gz")
			f, err := os.Create(archive)
			if err != nil {
				t.Fatal(err)
			}
			gz := gzip.NewWriter(f)
			tw := tar.NewWriter(gz)
			if err := tw.WriteHeader(tc.hdr); err != nil {
				t.Fatal(err)
			}
			if tc.hdr.Size > 0 {
				if _, err := tw.Write([]byte("x")); err != nil {
					t.Fatal(err)
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if _, cleanup, err := extractBinary(archive); err == nil {
				cleanup()
				t.Fatal("unsafe archive accepted")
			}
		})
	}
}

func TestExtractBinaryAcceptsReleaseLayout(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "asset.tar.gz")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "aegis-dnsd-1.1.43-linux-amd64/", Typeflag: tar.TypeDir, Mode: 0755}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "aegis-dnsd-1.1.43-linux-amd64/aegis-dnsd", Typeflag: tar.TypeReg, Mode: 0755, Size: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("bin")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	path, cleanup, err := extractBinary(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if filepath.Base(path) != "aegis-dnsd" {
		t.Fatalf("extracted %q", path)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "bin" {
		t.Fatalf("binary=%q err=%v", got, err)
	}
}

func TestAtomicReplaceExecutablePath(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "running-bin")
	src := filepath.Join(dir, "new-bin")
	if err := os.WriteFile(target, []byte("old"), 0710); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("new"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := atomicReplace(src, target); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "new" {
		t.Fatalf("target = %q, err=%v", got, err)
	}
}
