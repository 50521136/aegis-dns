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
	"testing"
)

func TestDownloadURLsMirrorGitHubAssetsOnly(t *testing.T) {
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
