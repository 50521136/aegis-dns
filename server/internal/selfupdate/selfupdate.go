// Package selfupdate 通过 GitHub Releases 实现二进制自更新。
//
// 流程（文档第十四章）：
//
//	查 releases/latest  → 比对 semver → 选平台资产 → 下载到临时文件
//	→ 校验 checksums.txt 中的 SHA-256 → 原子替换二进制 → 由 systemd 拉起
//
// 强制的完整性校验是必须的：更新源是第三方 CDN，没有校验就等于把
// 「谁能改 GitHub Release 谁就能在你服务器上执行代码」当成默认前提。
package selfupdate

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync/atomic"

	"github.com/50521136/aegis-dns/server/internal/netproxy"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/minio/selfupdate"

	"github.com/50521136/aegis-dns/server/internal/version"
)

// API 请求和资产下载需要不同的超时：大资产走慢链路时不能按 60 秒整体截断。
const (
	httpTimeout          = 60 * time.Second
	assetDownloadTimeout = 5 * time.Minute
)

var releaseMirrors = []string{
	"https://ghfast.top/",
	"https://gh-proxy.com/",
	"https://hk.gh-proxy.com/",
	"https://edgeone.gh-proxy.com/",
}

// Release 是一次发布的元信息。
type Release struct {
	Tag         string `json:"tag_name"`
	Name        string `json:"name"`
	Body        string `json:"body"`
	PublishedAt string `json:"published_at"`
	Prerelease  bool   `json:"prerelease"`
	Draft       bool   `json:"draft"`
}

// Asset 是发布里的一个产物。
type Asset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
	Digest             string `json:"digest"`
}

// CheckResult 是更新检查结果。
type CheckResult struct {
	Current         string `json:"current"`
	Latest          string `json:"latest"`
	UpdateAvailable bool   `json:"update_available"`
	Notes           string `json:"notes"`
	URL             string `json:"url"`
	SHA256          string `json:"sha256"`
	PublishedAt     string `json:"published_at"`
	Platform        string `json:"platform"`
	// Reason 说明为什么没有可用更新（平台不匹配、已是最新等）。
	Reason string `json:"reason,omitempty"`
}

// client 是带超时的 HTTP 客户端。
//
// 不用 http.DefaultClient：默认没有超时，GitHub API 偶尔挂起会把
// 6 小时一次的检查协程永久卡住（虽然无害，但会让「上次检查时间」失真）。
func client() *http.Client {
	if tr := currentTransport(); tr != nil {
		return &http.Client{Timeout: httpTimeout, Transport: tr}
	}
	return &http.Client{Timeout: httpTimeout}
}

// proxyTransport 保存当前代理 Transport；nil 表示直连。
var proxyTransport atomic.Pointer[http.Transport]

// SetProxy 设置在线更新用的出口代理；空字符串恢复直连。
//
// 在线更新要访问 api.github.com 与 release 资产，国内机房经常完全不通，
// 而运维手里通常已经有可用代理 —— 没有这个开关就只能改系统代理。
func SetProxy(raw string) error {
	tr, err := netproxy.Transport(raw, nil)
	if err != nil {
		return err
	}
	if raw == "" {
		proxyTransport.Store(nil)
		return nil
	}
	proxyTransport.Store(tr)
	return nil
}

var releasePrefix atomic.Pointer[string]

// NormalizeReleasePrefix validates and canonicalizes a GitHub asset acceleration prefix.
// An empty string clears the setting; non-empty values must be absolute HTTP(S) URLs
// without user information, query parameters, or fragments.
func NormalizeReleasePrefix(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if strings.ContainsAny(raw, "\\\r\n	") {
		return "", fmt.Errorf("加速地址包含非法字符")
	}
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Opaque != "" || u.Host == "" || u.Hostname() == "" {
		return "", fmt.Errorf("加速地址必须是有效的 HTTP/HTTPS 绝对 URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("加速地址只支持 HTTP 或 HTTPS")
	}
	if u.User != nil {
		return "", fmt.Errorf("加速地址不能包含用户名或密码")
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", fmt.Errorf("加速地址的端口不合法")
	}
	if port := u.Port(); port != "" {
		n, portErr := strconv.Atoi(port)
		if portErr != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("加速地址的端口不合法")
		}
	}
	if u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
		return "", fmt.Errorf("加速地址不能包含 query 或 fragment")
	}
	if !strings.HasSuffix(raw, "/") {
		raw += "/"
	}
	return raw, nil
}

// SetReleasePrefix changes the optional prefix used only for GitHub release assets.
func SetReleasePrefix(raw string) error {
	normalized, err := NormalizeReleasePrefix(raw)
	if err != nil {
		return err
	}
	if normalized == "" {
		releasePrefix.Store(nil)
		return nil
	}
	releasePrefix.Store(&normalized)
	return nil
}

func currentReleasePrefix() string {
	if prefix := releasePrefix.Load(); prefix != nil {
		return *prefix
	}
	return ""
}

func currentTransport() *http.Transport {
	return proxyTransport.Load()
}

// apiBase 可在测试中替换。
var apiBase = "https://api.github.com"

// Check 查询 GitHub Releases 并判断是否有可用更新。
//
// component 用于挑选资产前缀，例如 "aegis-dnsd" 或 "aegis-apid"。
// channel 为 "beta" 时会看 prerelease 版本。
func Check(ctx context.Context, repo, component, channel, current string) (*CheckResult, error) {
	if repo == "" {
		return nil, fmt.Errorf("未配置更新仓库（update.repo 为空）")
	}
	platform := runtime.GOOS + "-" + runtime.GOARCH

	rel, err := fetchRelease(ctx, repo, channel)
	if err != nil {
		return nil, err
	}
	latest := strings.TrimPrefix(rel.Tag, "v")

	res := &CheckResult{
		Current:     current,
		Latest:      latest,
		Notes:       rel.Body,
		PublishedAt: rel.PublishedAt,
		Platform:    platform,
	}
	if compareSemver(latest, current) <= 0 {
		res.Reason = "当前已是最新版本"
		return res, nil
	}

	// 按 GOOS-GOARCH 挑资产。
	want := fmt.Sprintf("%s-%s-%s.tar.gz", component, latest, platform)
	assets, err := fetchAssets(ctx, repo, rel.Tag)
	if err != nil {
		return nil, err
	}
	for _, a := range assets {
		if a.Name == want {
			res.UpdateAvailable = true
			res.URL = a.BrowserDownloadURL
			break
		}
	}
	if !res.UpdateAvailable {
		res.Reason = fmt.Sprintf("发布中没有匹配当前平台的资产 %s", want)
		return res, nil
	}

	// GitHub API 的资产摘要来自受信 API，不依赖下载镜像。
	if digest := assetDigest(assets, want); digest != "" {
		res.SHA256 = digest
	} else if sum, err := fetchChecksum(ctx, repo, rel.Tag, assets, want); err == nil {
		res.SHA256 = sum
	} else {
		res.Reason = "已找到新版本，但未能取到校验和"
	}
	return res, nil
}

func fetchRelease(ctx context.Context, repo, channel string) (*Release, error) {
	url := apiBase + "/repos/" + repo + "/releases/latest"
	if channel == "beta" {
		url = apiBase + "/repos/" + repo + "/releases?per_page=10"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	// 可选 token：匿名 60 次/小时，带 token 5000 次/小时。
	if tok := os.Getenv("GITHUB_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 GitHub API 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API 返回 %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}

	if channel == "beta" {
		var list []Release
		if err := json.Unmarshal(body, &list); err != nil {
			return nil, fmt.Errorf("解析发布列表失败: %w", err)
		}
		for i := range list {
			if !list[i].Draft {
				return &list[i], nil
			}
		}
		return nil, fmt.Errorf("没有可用的发布")
	}

	var rel Release
	if err := json.Unmarshal(body, &rel); err != nil {
		return nil, fmt.Errorf("解析发布信息失败: %w", err)
	}
	if rel.Tag == "" {
		return nil, fmt.Errorf("发布信息缺少 tag_name")
	}
	return &rel, nil
}

func fetchAssets(ctx context.Context, repo, tag string) ([]Asset, error) {
	url := apiBase + "/repos/" + repo + "/releases/tags/" + tag
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if tok := os.Getenv("GITHUB_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("获取发布资产失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API 返回 %d", resp.StatusCode)
	}
	var payload struct {
		Assets []Asset `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("解析资产列表失败: %w", err)
	}
	return payload.Assets, nil
}

func assetDigest(assets []Asset, want string) string {
	for _, a := range assets {
		if a.Name != want {
			continue
		}
		digest := strings.TrimPrefix(strings.ToLower(a.Digest), "sha256:")
		if len(digest) != 64 {
			return ""
		}
		if _, err := hex.DecodeString(digest); err != nil {
			return ""
		}
		return digest
	}
	return ""
}

// fetchChecksum 从发布的 checksums.txt 里取指定文件的 SHA-256。
func fetchChecksum(ctx context.Context, repo, tag string, assets []Asset, want string) (string, error) {
	var checksumURL string
	for _, a := range assets {
		if a.Name == "checksums.txt" {
			checksumURL = a.BrowserDownloadURL
			break
		}
	}
	if checksumURL == "" {
		return "", fmt.Errorf("发布中没有 checksums.txt")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, checksumURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := client().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载 checksums.txt 返回 %d", resp.StatusCode)
	}

	sc := bufio.NewScanner(io.LimitReader(resp.Body, 1<<20))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 2 {
			continue
		}
		// 格式：<sha256>  <filename>（sha256sum 默认带两个空格）
		if strings.TrimPrefix(fields[1], "*") == want {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("checksums.txt 中没有 %s 的记录", want)
}

func assetClient() *http.Client {
	if tr := currentTransport(); tr != nil {
		return &http.Client{Timeout: assetDownloadTimeout, Transport: tr}
	}
	return &http.Client{Timeout: assetDownloadTimeout}
}

func isGitHubAssetURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if !strings.EqualFold(u.Hostname(), "github.com") || u.Port() != "" || u.Path == "" {
		return false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	return len(parts) >= 6 && parts[2] == "releases" && parts[3] == "download" && parts[0] != "" && parts[1] != "" && parts[4] != "" && parts[5] != ""
}

func downloadURLs(raw string) []string {
	urls := make([]string, 0, len(releaseMirrors)+2)
	seen := make(map[string]struct{}, cap(urls))
	appendUnique := func(candidate string) {
		if _, exists := seen[candidate]; exists {
			return
		}
		seen[candidate] = struct{}{}
		urls = append(urls, candidate)
	}
	if isGitHubAssetURL(raw) {
		if prefix := currentReleasePrefix(); prefix != "" {
			appendUnique(prefix + raw)
		}
		for _, mirror := range releaseMirrors {
			appendUnique(mirror + raw)
		}
	}
	appendUnique(raw)
	return urls
}

func downloadOne(ctx context.Context, url, wantSHA string, dst io.Writer) error {
	attemptCtx, cancel := context.WithTimeout(ctx, assetDownloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := assetClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(resp.Body, (200<<20)+1)); err != nil {
		return err
	}
	if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), wantSHA) {
		return fmt.Errorf("SHA-256 不匹配或更新包超过 200 MiB")
	}
	return nil
}

func downloadVerified(ctx context.Context, rawURL, wantSHA string) (string, error) {
	return downloadVerifiedWithTimeout(ctx, rawURL, wantSHA, assetDownloadTimeout)
}

// downloadVerifiedWithTimeout shares one bounded budget fairly across remaining
// candidates so a stalled source cannot consume time reserved for later fallbacks.
func downloadVerifiedWithTimeout(ctx context.Context, rawURL, wantSHA string, timeout time.Duration) (string, error) {
	if wantSHA == "" {
		return "", fmt.Errorf("缺少校验和，拒绝应用未经验证的更新")
	}
	var errs []string
	urls := downloadURLs(rawURL)
	deadline := time.Now().Add(timeout)
	for i, url := range urls {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			errs = append(errs, "下载总时限已到")
			break
		}
		attemptBudget := remaining / time.Duration(len(urls)-i)
		attemptCtx, cancel := context.WithTimeout(ctx, attemptBudget)
		tmp, err := os.CreateTemp("", "aegis-update-*.tar.gz")
		if err != nil {
			cancel()
			return "", err
		}
		err = downloadOne(attemptCtx, url, wantSHA, tmp)
		cancel()
		if closeErr := tmp.Close(); err == nil {
			err = closeErr
		}
		if err == nil {
			return tmp.Name(), nil
		}
		os.Remove(tmp.Name())
		errs = append(errs, url+": "+err.Error())
	}
	return "", fmt.Errorf("所有更新下载源均失败：%s", strings.Join(errs, "; "))
}

// Apply 下载并应用更新。
//
// 返回需要重启才能生效（调用方据此决定是否退出进程让 systemd 拉起）。
func Apply(ctx context.Context, url, wantSHA string) error {
	if url == "" {
		return fmt.Errorf("更新地址为空")
	}
	tmpName, err := downloadVerified(ctx, url, wantSHA)
	if err != nil {
		return err
	}
	defer os.Remove(tmpName)

	binPath, cleanup, err := extractBinary(tmpName)
	if err != nil {
		return err
	}
	defer cleanup()

	f, err := os.Open(binPath)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := selfupdate.Apply(f, selfupdate.Options{}); err != nil {
		return fmt.Errorf("替换二进制失败: %w", err)
	}
	return nil
}

// ApplyFile 把解压出的二进制原子替换到指定路径。
func ApplyFile(ctx context.Context, url, wantSHA, targetPath string) error {
	tmpName, err := downloadVerified(ctx, url, wantSHA)
	if err != nil {
		return err
	}
	defer os.Remove(tmpName)

	binPath, cleanup, err := extractBinary(tmpName)
	if err != nil {
		return err
	}
	defer cleanup()

	readyPath, err := prepareAtomicBinary(binPath, targetPath)
	if err != nil {
		return err
	}
	defer os.Remove(readyPath)

	var backupPath string
	if _, err := os.Stat(targetPath); err == nil {
		backupPath = targetPath + ".bak-" + time.Now().UTC().Format("20060102T150405Z")
		if err := copyFile(targetPath, backupPath); err != nil {
			return fmt.Errorf("备份旧二进制失败: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(readyPath, targetPath); err != nil {
		if backupPath != "" {
			os.Remove(backupPath)
		}
		return err
	}
	return nil
}

func prepareAtomicBinary(src, dst string) (string, error) {
	dir := filepath.Dir(dst)
	mode := os.FileMode(0755)
	if info, err := os.Stat(dst); err == nil {
		mode = info.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".aegis-update-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	failed := true
	defer func() {
		if failed {
			os.Remove(tmpPath)
		}
	}()
	in, err := os.Open(src)
	if err != nil {
		tmp.Close()
		return "", err
	}
	_, copyErr := io.Copy(tmp, in)
	in.Close()
	if copyErr != nil {
		tmp.Close()
		return "", copyErr
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	failed = false
	return tmpPath, nil
}

func atomicReplace(src, dst string) error {
	tmpPath, err := prepareAtomicBinary(src, dst)
	if err != nil {
		return err
	}
	defer os.Remove(tmpPath)
	return os.Rename(tmpPath, dst)
}

// RestartService 通过 systemctl 重启指定服务。
func RestartService(ctx context.Context, unit string) error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return fmt.Errorf("系统没有 systemctl，请手动重启 %s", unit)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", "restart", unit)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl restart %s 失败: %w (%s)", unit, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// extractBinary 从 tar.gz 里安全解出唯一可执行文件，返回其临时路径。
func extractBinary(tarPath string) (string, func(), error) {
	dir, err := os.MkdirTemp("", "aegis-extract-*")
	if err != nil {
		return "", func() {}, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	f, err := os.Open(tarPath)
	if err != nil {
		cleanup()
		return "", func() {}, err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		f.Close()
		cleanup()
		return "", func() {}, fmt.Errorf("打开 gzip 更新包失败: %w", err)
	}
	defer f.Close()
	defer gz.Close()
	tr := tar.NewReader(gz)
	var found string
	count := 0
	fail := func(err error) (string, func(), error) {
		cleanup()
		return "", func() {}, err
	}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fail(fmt.Errorf("读取更新包失败: %w", err))
		}
		count++
		if count > 1000 {
			return fail(fmt.Errorf("更新包文件项过多"))
		}
		name := filepath.Clean(h.Name)
		if strings.Contains(h.Name, "\\") || filepath.IsAbs(h.Name) || name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			return fail(fmt.Errorf("更新包包含越界路径"))
		}
		dst := filepath.Join(dir, name)
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0700); err != nil {
				return fail(err)
			}
		case tar.TypeReg, tar.TypeRegA:
			if h.Size < 0 || h.Size > 200<<20 {
				return fail(fmt.Errorf("更新文件大小不合法"))
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
				return fail(err)
			}
			out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, os.FileMode(h.Mode)&0755)
			if err != nil {
				return fail(err)
			}
			_, copyErr := io.CopyN(out, tr, h.Size)
			closeErr := out.Close()
			if copyErr != nil {
				return fail(copyErr)
			}
			if closeErr != nil {
				return fail(closeErr)
			}
			if os.FileMode(h.Mode)&0111 != 0 {
				if found != "" {
					return fail(fmt.Errorf("更新包包含多个可执行文件"))
				}
				found = dst
			}
		default:
			return fail(fmt.Errorf("更新包包含不支持的文件类型"))
		}
	}
	if found == "" {
		cleanup()
		return "", func() {}, fmt.Errorf("更新包中没有唯一普通可执行文件")
	}
	return found, cleanup, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, st.Mode().Perm())
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Sync()
}

// compareSemver 比较两个语义化版本，返回 -1 / 0 / 1。
//
// 只比较数字段，忽略预发布后缀的细节差异；够用于「有没有新版本」的判断。
// 非法输入（如 "dev"）视为 0，因此开发版本永远会被判定为「有更新」。
func compareSemver(a, b string) int {
	pa := parseSemver(a)
	pb := parseSemver(b)
	for i := 0; i < 3; i++ {
		if pa[i] < pb[i] {
			return -1
		}
		if pa[i] > pb[i] {
			return 1
		}
	}
	return 0
}

func parseSemver(v string) [3]int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	// 去掉预发布/构建元数据。
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	var out [3]int
	for i, part := range strings.Split(v, ".") {
		if i >= 3 {
			break
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return out
		}
		out[i] = n
	}
	return out
}

// ComponentBinaryName 返回某组件的资产前缀。
func ComponentBinaryName(component string) string { return "aegis-" + component }

// CurrentVersion 返回当前二进制版本。
func CurrentVersion() string { return version.Version }
