package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var appVersion = "v5.5"

const (
	defaultReleaseAPI = "https://api.github.com/repos/celestial520/kabiproxy/releases/latest"
	maxUpdateBytes    = 50 * 1024 * 1024
	minUpdateBytes    = 1 * 1024 * 1024
)

var (
	updateInFlight   atomic.Bool
	updateProgressMu sync.RWMutex
	updateProgress   = UpdateProgress{Stage: "idle"}
)

type UpdateProgress struct {
	Active     bool    `json:"active"`
	Stage      string  `json:"stage"`
	Downloaded int64   `json:"downloaded"`
	Total      int64   `json:"total"`
	Percent    int     `json:"percent"`
	SpeedBps   float64 `json:"speed_bps"`
	Error      string  `json:"error,omitempty"`
}

func setUpdateProgress(p UpdateProgress) {
	updateProgressMu.Lock()
	updateProgress = p
	updateProgressMu.Unlock()
}

func getUpdateProgress() UpdateProgress {
	updateProgressMu.RLock()
	defer updateProgressMu.RUnlock()
	return updateProgress
}

type progressTracker struct {
	total      int64
	downloaded int64
	startedAt  time.Time
	lastEmit   time.Time
}

func (pt *progressTracker) Write(p []byte) (int, error) {
	n := len(p)
	pt.downloaded += int64(n)
	now := time.Now()
	if now.Sub(pt.lastEmit) >= 60*time.Millisecond {
		pt.lastEmit = now
		pt.flush(now)
	}
	return n, nil
}

func (pt *progressTracker) flush(now time.Time) {
	pct := 0
	if pt.total > 0 {
		pct = int((pt.downloaded * 98) / pt.total)
		if pct > 98 {
			pct = 98
		}
		if pct < 0 {
			pct = 0
		}
	}
	var speed float64
	if elapsed := now.Sub(pt.startedAt).Seconds(); elapsed > 0.05 {
		speed = float64(pt.downloaded) / elapsed
	}
	setUpdateProgress(UpdateProgress{
		Active:     true,
		Stage:      "downloading",
		Downloaded: pt.downloaded,
		Total:      pt.total,
		Percent:    pct,
		SpeedBps:   speed,
	})
}

type UpdateCheckResult struct {
	OK             bool   `json:"ok"`
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version"`
	HasUpdate      bool   `json:"has_update"`
	ReleaseURL     string `json:"release_url"`
	DownloadURL    string `json:"download_url"`
	AssetSize      int64  `json:"asset_size"`
	Notes          string `json:"notes"`
	PublishedAt    string `json:"published_at"`
	Error          string `json:"error,omitempty"`
}

func parseVersionTuple(v string) ([3]int, bool) {
	var out [3]int
	s := strings.TrimSpace(v)
	s = strings.TrimLeft(s, "vV")
	if s == "" {
		return out, false
	}
	if idx := strings.IndexAny(s, "-+"); idx >= 0 {
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return out, false
	}
	for i, p := range parts {
		if p == "" {
			return out, false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

func isVersionNewer(current, latest string) bool {
	lt, okL := parseVersionTuple(latest)
	if !okL {
		return false
	}
	cur := strings.TrimSpace(current)
	if cur == "" || strings.EqualFold(cur, "dev") {
		return true
	}
	ct, okC := parseVersionTuple(cur)
	if !okC {
		return false
	}
	for i := 0; i < 3; i++ {
		if lt[i] > ct[i] {
			return true
		}
		if lt[i] < ct[i] {
			return false
		}
	}
	return false
}

func isAllowedUpdateURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	h := strings.ToLower(u.Hostname())
	if h == "" {
		return false
	}
	return h == "github.com" ||
		h == "api.github.com" ||
		strings.HasSuffix(h, ".github.com") ||
		strings.HasSuffix(h, ".githubusercontent.com")
}

func parseProxyServerString(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	picked := ""
	if strings.Contains(s, "=") {
		for _, part := range strings.Split(s, ";") {
			kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
			if len(kv) != 2 {
				continue
			}
			scheme := strings.ToLower(strings.TrimSpace(kv[0]))
			val := strings.TrimSpace(kv[1])
			if val == "" {
				continue
			}
			if scheme == "https" {
				picked = val
				break
			}
			if scheme == "http" && picked == "" {
				picked = val
			}
		}
	} else {
		picked = s
	}
	if picked == "" {
		return ""
	}
	if !strings.Contains(picked, "://") {
		picked = "http://" + picked
	}
	u, err := url.Parse(picked)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.String()
}

func hasEnvProxyConfigured() bool {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			return true
		}
	}
	return false
}

func resolveUpdaterProxyCandidates(targetURL string) []func(*http.Request) (*url.URL, error) {
	if isLoopbackURL(targetURL) {
		return []func(*http.Request) (*url.URL, error){nil}
	}
	var out []func(*http.Request) (*url.URL, error)
	if hasEnvProxyConfigured() {
		out = append(out, http.ProxyFromEnvironment)
	}
	if sysProxy := systemProxyURL(); sysProxy != "" {
		if pu, err := url.Parse(sysProxy); err == nil {
			out = append(out, func(req *http.Request) (*url.URL, error) {
				if req != nil && req.URL != nil && isLoopbackURL(req.URL.String()) {
					return nil, nil
				}
				return pu, nil
			})
		}
	}
	// 直连作为兜底（当系统未开启代理或系统代理端口未监听时使用）
	out = append(out, nil)
	return out
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func doUpdaterGet(ctx context.Context, targetURL, accept, bearerToken string) (*http.Response, error) {
	initialHost := ""
	if u, err := url.Parse(targetURL); err == nil {
		initialHost = strings.ToLower(u.Hostname())
	}

	runWithProxy := func(proxyFn func(*http.Request) (*url.URL, error)) (*http.Response, error) {
		dialer := &net.Dialer{
			Timeout:   6 * time.Second,
			KeepAlive: 30 * time.Second,
		}
		tr := &http.Transport{
			Proxy:                 proxyFn,
			DialContext:           dialer.DialContext,
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 15 * time.Second,
			IdleConnTimeout:       30 * time.Second,
		}
		client := &http.Client{
			Transport: tr,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 8 {
					return fmt.Errorf("too many redirects")
				}
				if !isAllowedUpdateURL(req.URL.String()) && !strings.HasPrefix(targetURL, "http://127.0.0.1:") {
					return fmt.Errorf("redirect to disallowed host: %s", req.URL.Hostname())
				}
				if !strings.EqualFold(req.URL.Hostname(), initialHost) {
					req.Header.Del("Authorization")
				}
				return nil
			},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			tr.CloseIdleConnections()
			return nil, err
		}
		req.Header.Set("User-Agent", "KabiProxy/"+appVersion)
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if tok := strings.TrimSpace(bearerToken); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := client.Do(req)
		if err != nil {
			tr.CloseIdleConnections()
			return nil, err
		}
		return resp, nil
	}

	var lastErr error
	for _, proxyFn := range resolveUpdaterProxyCandidates(targetURL) {
		resp, err := runWithProxy(proxyFn)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

func checkLatestRelease(ctx context.Context, apiURL, bearerToken string) (UpdateCheckResult, error) {
	if strings.TrimSpace(apiURL) == "" {
		apiURL = defaultReleaseAPI
	}
	res := UpdateCheckResult{
		CurrentVersion: appVersion,
	}

	tok := strings.TrimSpace(bearerToken)
	resp, err := doUpdaterGet(ctx, apiURL, "application/vnd.github+json", tok)
	if err != nil {
		return res, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && tok == "" {
		return res, fmt.Errorf("当前为私人仓库或未找到 Release（404），请先在「参数设置」填写只读 GitHub Token（或将仓库设为公开）")
	}
	if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && tok != "" {
		return res, fmt.Errorf("GitHub Token 无效、已过期或权限不足（HTTP %d）", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return res, fmt.Errorf("GitHub API 返回状态码 %d", resp.StatusCode)
	}

	var rel struct {
		TagName     string `json:"tag_name"`
		HTMLURL     string `json:"html_url"`
		Body        string `json:"body"`
		PublishedAt string `json:"published_at"`
		Assets      []struct {
			Name               string `json:"name"`
			URL                string `json:"url"`
			BrowserDownloadURL string `json:"browser_download_url"`
			Size               int64  `json:"size"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2*1024*1024)).Decode(&rel); err != nil {
		return res, fmt.Errorf("解析版本信息失败: %w", err)
	}
	if strings.TrimSpace(rel.TagName) == "" {
		return res, fmt.Errorf("未获取到有效版本号")
	}

	res.OK = true
	res.LatestVersion = strings.TrimSpace(rel.TagName)
	res.HasUpdate = isVersionNewer(appVersion, res.LatestVersion)
	res.ReleaseURL = strings.TrimSpace(rel.HTMLURL)
	res.Notes = strings.TrimSpace(rel.Body)
	res.PublishedAt = strings.TrimSpace(rel.PublishedAt)

	pickURL := func(apiAssetURL, browserURL string) string {
		if tok != "" && strings.TrimSpace(apiAssetURL) != "" {
			return strings.TrimSpace(apiAssetURL)
		}
		return strings.TrimSpace(browserURL)
	}

	for _, a := range rel.Assets {
		if strings.EqualFold(strings.TrimSpace(a.Name), appName+".exe") {
			res.DownloadURL = pickURL(a.URL, a.BrowserDownloadURL)
			res.AssetSize = a.Size
			break
		}
	}
	if res.DownloadURL == "" {
		for _, a := range rel.Assets {
			if strings.HasSuffix(strings.ToLower(strings.TrimSpace(a.Name)), ".exe") {
				res.DownloadURL = pickURL(a.URL, a.BrowserDownloadURL)
				res.AssetSize = a.Size
				break
			}
		}
	}
	return res, nil
}

func swapExecutable(exePath, stagedPath, backupDir string) (string, error) {
	exeDir := filepath.Dir(exePath)
	backupTargetDir := exeDir
	if backupDir != "" && strings.EqualFold(filepath.VolumeName(exeDir), filepath.VolumeName(backupDir)) {
		if os.MkdirAll(backupDir, 0o755) == nil {
			backupTargetDir = backupDir
		}
	}
	backupPath := filepath.Join(backupTargetDir, appName+".old.exe")
	_ = os.Remove(backupPath)

	if err := os.Rename(exePath, backupPath); err != nil {
		return "", fmt.Errorf("备份当前程序失败: %w", err)
	}
	if err := os.Rename(stagedPath, exePath); err != nil {
		_ = os.Rename(backupPath, exePath)
		return "", fmt.Errorf("替换新版程序失败: %w", err)
	}
	return backupPath, nil
}

func cleanupOldUpdateFiles(exeDir, storeDir string) {
	candidates := []string{
		filepath.Join(exeDir, appName+".old.exe"),
		filepath.Join(exeDir, "."+appName+".update.tmp"),
		filepath.Join(storeDir, appName+".old.exe"),
		filepath.Join(storeDir, "."+appName+".update.tmp"),
	}
	for _, p := range candidates {
		if p != "" {
			_ = os.Remove(p)
		}
	}
}

func (a *AppController) ApplyUpdate(ctx context.Context, downloadURL string) (string, error) {
	return a.ApplyUpdateWithSize(ctx, downloadURL, 0)
}

func (a *AppController) ApplyUpdateWithSize(ctx context.Context, downloadURL string, expectedSize int64) (string, error) {
	if !isAllowedUpdateURL(downloadURL) {
		return "", fmt.Errorf("无效的更新下载地址")
	}
	if !updateInFlight.CompareAndSwap(false, true) {
		return "", fmt.Errorf("正在执行更新，请稍候")
	}
	defer updateInFlight.Store(false)

	failProgress := func(err error) (string, error) {
		cur := getUpdateProgress()
		cur.Active = false
		cur.Stage = "error"
		cur.Error = err.Error()
		setUpdateProgress(cur)
		return "", err
	}

	setUpdateProgress(UpdateProgress{
		Active: true,
		Stage:  "connecting",
		Total:  expectedSize,
	})

	exePath, err := os.Executable()
	if err != nil || strings.TrimSpace(exePath) == "" {
		return failProgress(fmt.Errorf("无法定位当前程序路径"))
	}

	tok := strings.TrimSpace(a.cfgMgr.Get().GitHubToken)
	resp, err := doUpdaterGet(ctx, downloadURL, "application/octet-stream", tok)
	if err != nil {
		return failProgress(fmt.Errorf("下载失败: %w", err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return failProgress(fmt.Errorf("下载失败，HTTP 状态码 %d", resp.StatusCode))
	}

	totalSize := expectedSize
	if resp.ContentLength > 0 {
		totalSize = resp.ContentLength
	}
	setUpdateProgress(UpdateProgress{
		Active: true,
		Stage:  "downloading",
		Total:  totalSize,
	})

	stagedPath := filepath.Join(filepath.Dir(exePath), "."+appName+".update.tmp")
	_ = os.Remove(stagedPath)
	f, err := os.OpenFile(stagedPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return failProgress(fmt.Errorf("无法创建更新临时文件: %w", err))
	}
	tracker := &progressTracker{
		total:     totalSize,
		startedAt: time.Now(),
	}
	buf := make([]byte, 256*1024)
	written, copyErr := io.CopyBuffer(io.MultiWriter(f, tracker), io.LimitReader(resp.Body, maxUpdateBytes+1), buf)
	tracker.flush(time.Now())
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(stagedPath)
		if copyErr != nil {
			return failProgress(fmt.Errorf("写入更新文件失败: %w", copyErr))
		}
		return failProgress(fmt.Errorf("关闭更新文件失败: %w", closeErr))
	}
	if written < minUpdateBytes || written > maxUpdateBytes {
		_ = os.Remove(stagedPath)
		return failProgress(fmt.Errorf("下载文件大小异常（%d 字节）", written))
	}

	setUpdateProgress(UpdateProgress{
		Active:     true,
		Stage:      "verifying",
		Downloaded: written,
		Total:      written,
		Percent:    99,
		SpeedBps:   getUpdateProgress().SpeedBps,
	})

	hdr := make([]byte, 2)
	if hf, err := os.Open(stagedPath); err == nil {
		_, _ = io.ReadFull(hf, hdr)
		_ = hf.Close()
	}
	if hdr[0] != 'M' || hdr[1] != 'Z' {
		_ = os.Remove(stagedPath)
		return failProgress(fmt.Errorf("下载内容不是有效的 Windows 可执行文件"))
	}

	if _, err := swapExecutable(exePath, stagedPath, dataDir()); err != nil {
		_ = os.Remove(stagedPath)
		return failProgress(err)
	}
	setUpdateProgress(UpdateProgress{
		Active:     false,
		Stage:      "restarting",
		Downloaded: written,
		Total:      written,
		Percent:    100,
		SpeedBps:   getUpdateProgress().SpeedBps,
	})
	if a.logger != nil {
		a.logger.Logf("update applied cleanly (%d bytes), restarting %s", written, exePath)
	}
	return exePath, nil
}
