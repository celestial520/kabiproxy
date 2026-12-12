package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxReqBodyBytes = 4 * 1024 * 1024
	streamBufSize   = 256 * 1024
)

var allowedCdnSuffixes = []string{"115cdn.net", "115.com", "115cdn.com", "115vod.com"}

func CdnHostAllowed(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" {
		return false
	}
	if ip := net.ParseIP(h); ip != nil {
		// 拒绝所有 IP 字面量（含私网、环回、链路本地等）
		return false
	}
	for _, suf := range allowedCdnSuffixes {
		if h == suf || strings.HasSuffix(h, "."+suf) {
			return true
		}
	}
	return false
}

func ValidateCdnTarget(u *url.URL) error {
	if u == nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
		return errors.New("unexpected redirect url")
	}
	if !CdnHostAllowed(u.Hostname()) {
		return fmt.Errorf("redirect host not allowed: %s", u.Hostname())
	}
	return nil
}

func IsPlayPath(p string) bool {
	lp := strings.ToLower(p)
	if strings.Contains(lp, "/items/") && strings.HasSuffix(lp, "/download") {
		return true
	}
	if !strings.Contains(lp, "/videos/") {
		return false
	}
	if strings.Contains(lp, ".m3u8") || strings.Contains(lp, "/hls") || strings.Contains(lp, "/subtitles") {
		return false
	}
	return strings.Contains(lp, "original.") ||
		strings.HasSuffix(lp, "/original") ||
		strings.HasSuffix(lp, "/stream") ||
		strings.Contains(lp, "stream.")
}

func IsCacheableImageReq(method string, u *url.URL) bool {
	if method != http.MethodGet || u == nil {
		return false
	}
	return strings.Contains(strings.ToLower(u.Path), "/images/") &&
		strings.Contains(strings.ToLower(u.RawQuery), "tag=")
}

var hopByHopHeaders = map[string]bool{
	"host":                true,
	"connection":          true,
	"proxy-connection":    true,
	"keep-alive":          true,
	"transfer-encoding":   true,
	"upgrade":             true,
	"proxy-authorization": true,
	"proxy-authenticate":  true,
	"te":                  true,
	"trailers":            true,
	"trailer":             true,
}

func copyHeadersFiltered(dst, src http.Header, extra map[string]string) {
	seen := make(map[string]bool)
	extraLower := make(map[string]string, len(extra))
	for k, v := range extra {
		extraLower[strings.ToLower(k)] = v
	}
	for k, vals := range src {
		kl := strings.ToLower(k)
		if hopByHopHeaders[kl] {
			continue
		}
		if _, override := extraLower[kl]; override {
			continue
		}
		if seen[kl] {
			continue
		}
		seen[kl] = true
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
	for k, v := range extra {
		dst.Set(k, v)
	}
	if dst.Get("Accept") == "" {
		dst.Set("Accept", "*/*")
	}
}

type activeStream struct {
	seq    uint64
	cancel context.CancelFunc
	done   chan struct{}
}

type ProxyEngine struct {
	cfgMgr     *ConfigManager
	logger     *Logger
	imageCache *ImageCache
	cdnCache   *CdnUrlCache
	rangeCache *RangeCache

	upstreamDialScheme string // 默认 "https"，测试可覆写为 "http"
	validateCdnFn      func(*url.URL) error

	poolMu         sync.Mutex
	upstreamClient *http.Client
	upstreamTr     *http.Transport
	upstreamVerify bool

	cdnClient *http.Client

	streamGate sync.Mutex
	activeMu   sync.Mutex
	activeSeq  uint64
	active     *activeStream
	lastShutAt time.Time

	totalRequests atomic.Int64
	rangeHits     atomic.Int64
	imageHits     atomic.Int64
}

func NewProxyEngine(cfgMgr *ConfigManager, logger *Logger) *ProxyEngine {
	e := &ProxyEngine{
		cfgMgr:             cfgMgr,
		logger:             logger,
		imageCache:         NewImageCache(),
		cdnCache:           NewCdnUrlCache(),
		rangeCache:         NewRangeCache(),
		upstreamDialScheme: "https",
		validateCdnFn:      ValidateCdnTarget,
	}

	cdnTr := &http.Transport{
		Proxy:                 nil, // 显式直连，不读系统/环境变量代理
		DisableKeepAlives:     true,
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 40 * time.Second,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSClientConfig: &tls.Config{
			ClientSessionCache: tls.NewLRUClientSessionCache(32),
		},
	}
	e.cdnClient = &http.Client{
		Transport: cdnTr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	e.rebuildUpstreamClient(cfgMgr.Get().VerifyUpstreamTLS)
	return e
}

func (e *ProxyEngine) rebuildUpstreamClient(verifyTLS bool) {
	tr := &http.Transport{
		Proxy:                 nil, // 显式直连，不读 HTTP_PROXY / 系统代理
		DisableCompression:    true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       45 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 25 * time.Second,
		ForceAttemptHTTP2:     true,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: !verifyTLS,
			ClientSessionCache: tls.NewLRUClientSessionCache(16),
		},
	}
	cli := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	e.poolMu.Lock()
	oldTr := e.upstreamTr
	e.upstreamTr = tr
	e.upstreamClient = cli
	e.upstreamVerify = verifyTLS
	e.poolMu.Unlock()

	if oldTr != nil {
		oldTr.CloseIdleConnections()
	}
}

func (e *ProxyEngine) getUpstreamClient(verifyTLS bool) *http.Client {
	e.poolMu.Lock()
	needRebuild := e.upstreamClient == nil || e.upstreamVerify != verifyTLS
	cli := e.upstreamClient
	e.poolMu.Unlock()
	if needRebuild {
		e.rebuildUpstreamClient(verifyTLS)
		e.poolMu.Lock()
		cli = e.upstreamClient
		e.poolMu.Unlock()
	}
	return cli
}

func (e *ProxyEngine) CloseIdle() {
	e.poolMu.Lock()
	tr := e.upstreamTr
	e.poolMu.Unlock()
	if tr != nil {
		tr.CloseIdleConnections()
	}
}

func (e *ProxyEngine) ClearCaches() {
	e.imageCache.Clear()
	e.cdnCache.Clear()
	e.rangeCache.Clear()
}

func (e *ProxyEngine) TestUpstream(ctx context.Context, host string, port int, verifyTLS bool) (int, error) {
	tr := &http.Transport{
		Proxy:                 nil,
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   6 * time.Second,
		ResponseHeaderTimeout: 6 * time.Second,
		DialContext: (&net.Dialer{
			Timeout: 6 * time.Second,
		}).DialContext,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: !verifyTLS,
		},
	}
	defer tr.CloseIdleConnections()
	cli := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	reqURL := fmt.Sprintf("%s://%s:%d/", e.upstreamDialScheme, host, port)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return 0, err
	}
	req.Host = hostHeader(host, port)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("User-Agent", "KabiProxy/4")
	resp, err := cli.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.CopyN(io.Discard, resp.Body, 16384)
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func (e *ProxyEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			if e.logger != nil {
				e.logger.Logf("panic recovered: %v", rec)
			}
			http.Error(w, "internal error", http.StatusBadGateway)
		}
	}()

	if e.cfgMgr.ReloadIfChanged() {
		cfg := e.cfgMgr.Get()
		e.rebuildUpstreamClient(cfg.VerifyUpstreamTLS)
	}

	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == healthPath {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Length", "12")
		w.Header().Set("X-KabiProxy-PID", strconv.Itoa(os.Getpid()))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte("KabiProxy OK"))
		}
		return
	}

	e.totalRequests.Add(1)

	if r.Method == http.MethodOptions {
		w.Header().Set("Content-Length", "0")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET,HEAD,POST,PUT,DELETE,PATCH,OPTIONS")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	cfg := e.cfgMgr.Get()
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && IsPlayPath(r.URL.Path) {
		e.serveStream(w, r, cfg)
		return
	}

	e.servePassthrough(w, r, cfg)
}

func (e *ProxyEngine) logAccess(r *http.Request, status int) {
	if e.logger == nil {
		return
	}
	lp := strings.ToLower(r.URL.Path)
	if lp == healthPath || strings.Contains(lp, "/images/") || strings.HasPrefix(lp, uiPrefix) {
		return
	}
	e.logger.Logf(`"%s %s" %d`, r.Method, r.URL.RequestURI(), status)
}

func (e *ProxyEngine) servePassthrough(w http.ResponseWriter, r *http.Request, cfg Config) {
	if r.ContentLength > maxReqBodyBytes {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		e.logAccess(r, http.StatusBadRequest)
		return
	}

	pathQuery := r.URL.RequestURI()
	var imgCacheKey string
	if IsCacheableImageReq(r.Method, r.URL) {
		ae := r.Header.Get("Accept-Encoding")
		imgCacheKey = fmt.Sprintf("%s:%d|%s|%s", cfg.UpstreamHost, cfg.UpstreamPort, pathQuery, ae)
		if hit, ok := e.imageCache.Get(imgCacheKey); ok {
			e.imageHits.Add(1)
			e.writeCachedImage(w, r, hit)
			return
		}
	}

	// 读取带 4 MB 上限保护的请求体（对于 chunked 或未知长度请求同样生效）
	var bodyBytes []byte
	if r.Body != nil && r.Method != http.MethodGet && r.Method != http.MethodHead {
		limited := http.MaxBytesReader(w, r.Body, maxReqBodyBytes)
		b, err := io.ReadAll(limited)
		if err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			e.logAccess(r, http.StatusBadRequest)
			return
		}
		bodyBytes = b
	}

	targetURL := fmt.Sprintf("%s://%s:%d%s", e.upstreamDialScheme, cfg.UpstreamHost, cfg.UpstreamPort, pathQuery)
	var bodyReader io.Reader
	if len(bodyBytes) > 0 {
		bodyReader = bytes.NewReader(bodyBytes)
	}
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bodyReader)
	if err != nil {
		http.Error(w, "bad upstream url", http.StatusBadGateway)
		return
	}
	upReq.Host = hostHeader(cfg.UpstreamHost, cfg.UpstreamPort)
	if len(bodyBytes) > 0 {
		upReq.ContentLength = int64(len(bodyBytes))
	}

	extra := map[string]string{}
	if ae := r.Header.Get("Accept-Encoding"); ae != "" {
		extra["Accept-Encoding"] = ae
	} else {
		extra["Accept-Encoding"] = "identity"
	}
	copyHeadersFiltered(upReq.Header, r.Header, extra)

	cli := e.getUpstreamClient(cfg.VerifyUpstreamTLS)
	resp, err := cli.Do(upReq)
	if err != nil {
		if r.Context().Err() == nil {
			http.Error(w, "upstream: "+err.Error(), http.StatusBadGateway)
			e.logAccess(r, http.StatusBadGateway)
		}
		return
	}
	defer resp.Body.Close()

	// 不可变海报图片走带缓存转发
	if imgCacheKey != "" && resp.StatusCode == http.StatusOK &&
		(resp.ContentLength < 0 || resp.ContentLength <= int64(e.imageCache.maxEntryBytes)) {
		e.copyAndCacheImage(w, r, resp, imgCacheKey)
		return
	}

	for k, vals := range resp.Header {
		if hopByHopHeaders[strings.ToLower(k)] {
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	e.logAccess(r, resp.StatusCode)

	if r.Method == http.MethodHead || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified {
		return
	}

	buf := make([]byte, 64*1024)
	_, _ = io.CopyBuffer(w, resp.Body, buf)
}

func (e *ProxyEngine) writeCachedImage(w http.ResponseWriter, r *http.Request, hit imageEntry) {
	inm := strings.Trim(strings.TrimSpace(r.Header.Get("If-None-Match")), `"`)
	etag := strings.Trim(strings.TrimSpace(hit.etag), `"`)
	if inm != "" && etag != "" && inm == etag {
		w.Header().Set("ETag", hit.etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	for k, vals := range hit.headers {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(hit.body)))
	w.WriteHeader(hit.status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(hit.body)
	}
}

func (e *ProxyEngine) copyAndCacheImage(w http.ResponseWriter, r *http.Request, resp *http.Response, cacheKey string) {
	savedHdrs := make(http.Header)
	var etag string
	for k, vals := range resp.Header {
		kl := strings.ToLower(k)
		if hopByHopHeaders[kl] {
			continue
		}
		if kl == "etag" && len(vals) > 0 {
			etag = vals[0]
		}
		for _, v := range vals {
			w.Header().Add(k, v)
			if kl != "content-length" {
				savedHdrs.Add(k, v)
			}
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return
	}

	var buf bytes.Buffer
	tooBig := false
	tmp := make([]byte, 64*1024)
	for {
		n, err := resp.Body.Read(tmp)
		if n > 0 {
			if !tooBig {
				if buf.Len()+n <= e.imageCache.maxEntryBytes {
					buf.Write(tmp[:n])
				} else {
					tooBig = true
					buf.Reset()
				}
			}
			if _, wErr := w.Write(tmp[:n]); wErr != nil {
				return
			}
		}
		if err == io.EOF {
			if !tooBig && buf.Len() > 0 {
				e.imageCache.Put(cacheKey, resp.StatusCode, savedHdrs, buf.Bytes(), etag)
			}
			return
		}
		if err != nil {
			return
		}
	}
}

// ------------------------------------------------------------------ 115 串行播放与 Range 头尾缓存

func (e *ProxyEngine) cancelActiveStream() (wasActive bool, shutAt time.Time) {
	e.activeMu.Lock()
	cur := e.active
	e.active = nil
	e.activeMu.Unlock()

	if cur == nil {
		return false, time.Time{}
	}
	cur.cancel()
	select {
	case <-cur.done:
	case <-time.After(180 * time.Millisecond):
	}
	now := time.Now()
	e.activeMu.Lock()
	e.lastShutAt = now
	e.activeMu.Unlock()
	return true, now
}

func (e *ProxyEngine) registerActiveStream(cancel context.CancelFunc, done chan struct{}) uint64 {
	e.activeMu.Lock()
	e.activeSeq++
	seq := e.activeSeq
	e.active = &activeStream{
		seq:    seq,
		cancel: cancel,
		done:   done,
	}
	e.activeMu.Unlock()
	return seq
}

func (e *ProxyEngine) clearActiveStream(seq uint64) {
	e.activeMu.Lock()
	if e.active != nil && e.active.seq == seq {
		e.active = nil
	}
	e.activeMu.Unlock()
}

func (e *ProxyEngine) isPreempted(seq uint64) bool {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()
	return e.active == nil || e.active.seq != seq
}

func waitCdnGrace(wasClosed bool, shutAt time.Time, grace time.Duration) {
	if !wasClosed {
		return
	}
	rem := grace - time.Since(shutAt)
	if rem > 0 {
		time.Sleep(rem)
	}
}

func (e *ProxyEngine) fetchPlayUpstream(ctx context.Context, pathQuery string, clientHdr http.Header, ua string, cfg Config) (kind string, loc string, directResp *http.Response, err error) {
	reqURL := fmt.Sprintf("%s://%s:%d%s", e.upstreamDialScheme, cfg.UpstreamHost, cfg.UpstreamPort, pathQuery)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return "", "", nil, err
	}
	req.Host = hostHeader(cfg.UpstreamHost, cfg.UpstreamPort)
	copyHeadersFiltered(req.Header, clientHdr, map[string]string{
		"User-Agent":      ua,
		"Accept-Encoding": "identity",
	})

	cli := e.getUpstreamClient(cfg.VerifyUpstreamTLS)
	resp, err := cli.Do(req)
	if err != nil {
		return "", "", nil, err
	}

	if resp.StatusCode == http.StatusMovedPermanently ||
		resp.StatusCode == http.StatusFound ||
		resp.StatusCode == http.StatusSeeOther ||
		resp.StatusCode == http.StatusTemporaryRedirect ||
		resp.StatusCode == http.StatusPermanentRedirect {
		locHdr := resp.Header.Get("Location")
		lcl := strings.ToLower(locHdr)
		if locHdr != "" && (strings.HasPrefix(lcl, "http://") || strings.HasPrefix(lcl, "https://")) {
			_, _ = io.CopyN(io.Discard, resp.Body, 65536)
			_ = resp.Body.Close()
			return "redirect", locHdr, nil, nil
		}
	}

	return "direct", "", resp, nil
}

func (e *ProxyEngine) openCdnOnce(ctx context.Context, cdnURL, method, ua string, clientHdr http.Header) (*http.Response, error) {
	u, err := url.Parse(cdnURL)
	if err != nil {
		return nil, errors.New("unexpected redirect url")
	}
	if e.validateCdnFn != nil {
		if err := e.validateCdnFn(u); err != nil {
			return nil, err
		}
	}

	req, err := http.NewRequestWithContext(ctx, method, cdnURL, nil)
	if err != nil {
		return nil, err
	}
	// 发给 115 CDN 时只带必要头，确保 UA 与取链一致，且不泄漏 Emby Token
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "identity")
	for _, hname := range []string{"Range", "If-Range", "If-None-Match", "If-Modified-Since"} {
		if v := clientHdr.Get(hname); v != "" {
			req.Header.Set(hname, v)
		}
	}
	return e.cdnClient.Do(req)
}

func (e *ProxyEngine) followCdnRedirects(ctx context.Context, cdnURL, method, ua string, clientHdr http.Header) (*http.Response, error) {
	cur := cdnURL
	for hop := 0; hop <= 2; hop++ {
		resp, err := e.openCdnOnce(ctx, cur, method, ua, clientHdr)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusMovedPermanently ||
			resp.StatusCode == http.StatusFound ||
			resp.StatusCode == http.StatusSeeOther ||
			resp.StatusCode == http.StatusTemporaryRedirect ||
			resp.StatusCode == http.StatusPermanentRedirect {
			loc := resp.Header.Get("Location")
			if loc == "" {
				return resp, nil
			}
			_, _ = io.CopyN(io.Discard, resp.Body, 16384)
			_ = resp.Body.Close()
			if !strings.HasPrefix(strings.ToLower(loc), "https://") {
				return nil, errors.New("refusing non-https redirect")
			}
			cur = loc
			continue
		}
		return resp, nil
	}
	return nil, errors.New("too many cdn redirects")
}

func hasConditionalHeaders(h http.Header) bool {
	return h.Get("If-Range") != "" || h.Get("If-None-Match") != "" || h.Get("If-Modified-Since") != ""
}

func (e *ProxyEngine) serveStream(w http.ResponseWriter, r *http.Request, cfg Config) {
	pathQuery := r.URL.RequestURI()
	fileKey := fmt.Sprintf("%s:%d|%s", cfg.UpstreamHost, cfg.UpstreamPort, pathQuery)
	rangeHdr := r.Header.Get("Range")

	// 文件头/尾短时 Range 缓存快路径：完全命中内存段时直接回传 206，
	// 不惊动 115 CDN，也不掐断当前正在播放的长流。
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		rangeHdr != "" && !hasConditionalHeaders(r.Header) {
		if hit, ok := e.rangeCache.Lookup(fileKey, rangeHdr); ok {
			e.rangeHits.Add(1)
			if hit.ContentType != "" {
				w.Header().Set("Content-Type", hit.ContentType)
			} else {
				w.Header().Set("Content-Type", "application/octet-stream")
			}
			if hit.ETag != "" {
				w.Header().Set("ETag", hit.ETag)
			}
			w.Header().Set("Content-Range", FormatContentRange(hit.Start, hit.End, hit.TotalSize))
			w.Header().Set("Content-Length", strconv.Itoa(len(hit.Slice)))
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Connection", "close")
			w.Header().Set("X-KabiProxy-Cache", "HIT")
			w.WriteHeader(http.StatusPartialContent)
			e.logAccess(r, http.StatusPartialContent)
			if r.Method == http.MethodGet {
				_, _ = w.Write(hit.Slice)
			}
			return
		}
	}

	ua := r.Header.Get("User-Agent")
	if ua == "" {
		ua = "RodelPlayer/2.2611.8.0"
	}
	urlCacheKey := fmt.Sprintf("%s|%s", fileKey, ua)
	method := r.Method

	var (
		resp       *http.Response
		cancel     context.CancelFunc
		done       chan struct{}
		mySeq      uint64
		retryDelay time.Duration
	)

	openAttempt := func(allow403Retry bool) (*http.Response, context.CancelFunc, chan struct{}, time.Duration, error) {
		wasClosed, shutAt := e.cancelActiveStream()

		streamCtx, streamCancel := context.WithCancel(r.Context())
		doneCh := make(chan struct{})

		// 如果启用了 302 短时缓存，先尝试缓存直链
		if allow403Retry {
			if cachedCDN, ok := e.cdnCache.Get(urlCacheKey); ok {
				waitCdnGrace(wasClosed, shutAt, 40*time.Millisecond)
				cResp, err := e.followCdnRedirects(streamCtx, cachedCDN, method, ua, r.Header)
				if err == nil && (cResp.StatusCode == http.StatusOK || cResp.StatusCode == http.StatusPartialContent) {
					return cResp, streamCancel, doneCh, 0, nil
				}
				if cResp != nil {
					_, _ = io.CopyN(io.Discard, cResp.Body, 16384)
					_ = cResp.Body.Close()
				}
				streamCancel()
				close(doneCh)
				e.cdnCache.Delete(urlCacheKey)
				e.rangeCache.InvalidateFile(fileKey)
				return nil, nil, nil, 50 * time.Millisecond, nil
			}
		}

		kind, cdnURL, directResp, err := e.fetchPlayUpstream(streamCtx, pathQuery, r.Header, ua, cfg)
		if err != nil {
			streamCancel()
			close(doneCh)
			return nil, nil, nil, 0, err
		}
		if kind == "direct" {
			return directResp, streamCancel, doneCh, 0, nil
		}

		if parsedCDN, pErr := url.Parse(cdnURL); pErr == nil {
			if e.validateCdnFn == nil || e.validateCdnFn(parsedCDN) == nil {
				e.cdnCache.Put(urlCacheKey, cdnURL)
			}
		}

		waitCdnGrace(wasClosed, shutAt, 40*time.Millisecond)
		cResp, err := e.followCdnRedirects(streamCtx, cdnURL, method, ua, r.Header)
		if err != nil {
			streamCancel()
			close(doneCh)
			e.cdnCache.Delete(urlCacheKey)
			return nil, nil, nil, 0, err
		}

		if cResp.StatusCode != http.StatusOK && cResp.StatusCode != http.StatusPartialContent {
			e.cdnCache.Delete(urlCacheKey)
			if cResp.StatusCode == http.StatusForbidden ||
				cResp.StatusCode == http.StatusNotFound ||
				cResp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
				e.rangeCache.InvalidateFile(fileKey)
			}
		}

		if cResp.StatusCode == http.StatusForbidden && allow403Retry {
			if e.logger != nil {
				e.logger.Logf("115 CDN 403, refreshing redirect once")
			}
			_, _ = io.CopyN(io.Discard, cResp.Body, 16384)
			_ = cResp.Body.Close()
			streamCancel()
			close(doneCh)
			return nil, nil, nil, 350 * time.Millisecond, nil
		}

		return cResp, streamCancel, doneCh, 0, nil
	}

	e.streamGate.Lock()
	var err error
	resp, cancel, done, retryDelay, err = openAttempt(true)
	if err == nil && retryDelay == 0 {
		mySeq = e.registerActiveStream(cancel, done)
	}
	e.streamGate.Unlock()

	if err != nil {
		if r.Context().Err() == nil {
			http.Error(w, "get redirect failed: "+err.Error(), http.StatusBadGateway)
			e.logAccess(r, http.StatusBadGateway)
		}
		return
	}

	if retryDelay > 0 {
		select {
		case <-time.After(retryDelay):
		case <-r.Context().Done():
			return
		}
		e.streamGate.Lock()
		resp, cancel, done, _, err = openAttempt(false)
		if err == nil {
			mySeq = e.registerActiveStream(cancel, done)
		}
		e.streamGate.Unlock()
		if err != nil {
			if r.Context().Err() == nil {
				http.Error(w, "get redirect failed: "+err.Error(), http.StatusBadGateway)
				e.logAccess(r, http.StatusBadGateway)
			}
			return
		}
	}

	defer func() {
		_ = resp.Body.Close()
		cancel()
		e.clearActiveStream(mySeq)
		close(done)
	}()

	if e.isPreempted(mySeq) {
		return
	}

	for _, key := range []string{"Content-Type", "Content-Length", "Content-Range", "ETag", "Last-Modified", "Cache-Control"} {
		if v := resp.Header.Get(key); v != "" {
			w.Header().Set(key, v)
		}
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Connection", "close")
	w.WriteHeader(resp.StatusCode)
	e.logAccess(r, resp.StatusCode)

	if method == http.MethodHead || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified {
		return
	}

	// 判断本次 206 响应是否适合写入短时 Range 头尾缓存（<= 2 MB）
	var (
		shouldCacheRange bool
		segStart         int64
		segEnd           int64
		segTotal         int64
	)
	if method == http.MethodGet && resp.StatusCode == http.StatusPartialContent && !hasConditionalHeaders(r.Header) {
		if s, end, total, ok := ParseContentRange(resp.Header.Get("Content-Range")); ok {
			segLen := end - s + 1
			if segLen > 0 && segLen <= int64(e.rangeCache.MaxEntryBytes()) {
				shouldCacheRange = true
				segStart = s
				segEnd = end
				segTotal = total
			}
		}
	}

	var rangeBuf *bytes.Buffer
	dst := io.Writer(w)
	if shouldCacheRange {
		rangeBuf = bytes.NewBuffer(make([]byte, 0, int(segEnd-segStart+1)))
		dst = io.MultiWriter(w, rangeBuf)
	}

	buf := make([]byte, streamBufSize)
	written, copyErr := io.CopyBuffer(dst, resp.Body, buf)
	if shouldCacheRange && copyErr == nil && written == (segEnd-segStart+1) {
		e.rangeCache.Put(
			fileKey, segStart, segEnd, segTotal,
			resp.Header.Get("Content-Type"), resp.Header.Get("ETag"),
			rangeBuf.Bytes(),
		)
	}
}
