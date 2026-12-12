package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConfigLoadSaveReload(t *testing.T) {
	tmp := t.TempDir()
	ini := filepath.Join(tmp, "KabiProxy.ini")
	mgr := NewConfigManager(ini)

	ok, written, err := mgr.Save(Config{
		UpstreamHost:      "demo.example.com",
		UpstreamPort:      8443,
		ListenPort:        18888,
		VerifyUpstreamTLS: true,
	})
	if !ok || err != nil || written != ini {
		t.Fatalf("Save failed: ok=%v written=%q err=%v", ok, written, err)
	}
	got := mgr.Get()
	if got.UpstreamHost != "demo.example.com" || got.UpstreamPort != 8443 || got.ListenPort != 18888 || !got.VerifyUpstreamTLS {
		t.Fatalf("unexpected Get(): %+v", got)
	}

	// 非法配置返回 false，不 panic
	if ok2, _, _ := mgr.Save(Config{UpstreamHost: "", UpstreamPort: 8443, ListenPort: 18888}); ok2 {
		t.Fatal("expected empty host to fail")
	}
	if ok3, _, _ := mgr.Save(Config{UpstreamHost: "a.com", UpstreamPort: 0, ListenPort: 18888}); ok3 {
		t.Fatal("expected port 0 to fail")
	}

	// UTF-8 BOM + 非法端口回退默认值
	bomContent := append([]byte{0xEF, 0xBB, 0xBF}, []byte("upstream_host = bom.example.com\nupstream_port = 99999\nlisten_port = 12345\nverify_upstream_tls = 0\n")...)
	if err := os.WriteFile(ini, bomContent, 0o644); err != nil {
		t.Fatal(err)
	}
	mgr.Load()
	got = mgr.Get()
	if got.UpstreamHost != "bom.example.com" || got.UpstreamPort != 8443 || got.ListenPort != 12345 || got.VerifyUpstreamTLS {
		t.Fatalf("unexpected BOM load: %+v", got)
	}

	// 外部修改后 ReloadIfChanged
	time.Sleep(20 * time.Millisecond)
	if err := os.WriteFile(ini, []byte("# comment\nupstream_host = next.example.com\nupstream_port = 443\nlisten_port = 20086\nverify_upstream_tls = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !mgr.ReloadIfChanged() {
		t.Fatal("expected ReloadIfChanged to return true")
	}
	got = mgr.Get()
	if got.UpstreamHost != "next.example.com" || got.UpstreamPort != 443 || got.ListenPort != 20086 || !got.VerifyUpstreamTLS {
		t.Fatalf("unexpected reloaded config: %+v", got)
	}
	if hostHeader("next.example.com", 443) != "next.example.com" {
		t.Fatal("443 host header should omit port")
	}
	if hostHeader("next.example.com", 8443) != "next.example.com:8443" {
		t.Fatal("non-443 host header should include port")
	}
}

func TestMaskTokensAndGuards(t *testing.T) {
	raw := "GET /Items?api_key=abc123&X-Emby-Token=tok1&X-MediaBrowser-Token=tok2&access_token=tok3&token=tok4 HTTP/1.1"
	masked := MaskTokens(raw)
	for _, secret := range []string{"abc123", "tok1", "tok2", "tok3", "tok4"} {
		if strings.Contains(masked, secret) {
			t.Fatalf("secret %q leaked in %q", secret, masked)
		}
	}

	if !IsPlayPath("/emby/Videos/123/original.mkv") ||
		!IsPlayPath("/emby/videos/123/original") ||
		!IsPlayPath("/Videos/123/stream") ||
		!IsPlayPath("/Videos/123/stream.mp4") ||
		!IsPlayPath("/emby/Items/123/Download") {
		t.Fatal("expected play paths to match")
	}
	if IsPlayPath("/Videos/123/main.m3u8") ||
		IsPlayPath("/Videos/123/hls/seg0.ts") ||
		IsPlayPath("/Videos/123/Subtitles/1/Stream.srt") ||
		IsPlayPath("/emby/Items/123") {
		t.Fatal("non-play path falsely matched")
	}

	for _, h := range []string{"115cdn.net", "cdnfhnfile.115cdn.net", "a.b.115cdn.net", "cdnfhnfile.115.com", "down.115cdn.com"} {
		if !CdnHostAllowed(h) {
			t.Fatalf("expected allowed CDN host: %s", h)
		}
	}
	for _, h := range []string{"127.0.0.1", "192.168.1.1", "10.0.0.1", "::1", "evil.com", "115cdn.net.evil.com", ""} {
		if CdnHostAllowed(h) {
			t.Fatalf("expected rejected host: %s", h)
		}
	}

	uHTTP, _ := url.Parse("http://cdnfhnfile.115cdn.net/a.mkv")
	if ValidateCdnTarget(uHTTP) == nil {
		t.Fatal("expected http scheme to be rejected")
	}
	uPriv, _ := url.Parse("https://127.0.0.1:8080/a.mkv")
	if ValidateCdnTarget(uPriv) == nil {
		t.Fatal("expected loopback IP to be rejected")
	}
	uOK, _ := url.Parse("https://cdnfhnfile.115cdn.net/a.mkv?k=1")
	if err := ValidateCdnTarget(uOK); err != nil {
		t.Fatalf("expected valid CDN URL, got: %v", err)
	}
}

func TestRangeCacheUnit(t *testing.T) {
	rc := NewRangeCache()
	fk := "host:443|/emby/Videos/1/original.mkv"
	data := bytes.Repeat([]byte("ABCDEFGH"), 128) // 1024 bytes: [4096..5119] / 10000
	rc.Put(fk, 4096, 5119, 10000, "video/x-matroska", `"e1"`, data)

	// 精确命中
	hit, ok := rc.Lookup(fk, "bytes=4096-5119")
	if !ok || !bytes.Equal(hit.Slice, data) || hit.TotalSize != 10000 {
		t.Fatalf("exact lookup failed: ok=%v len=%d", ok, len(hit.Slice))
	}

	// 子区间命中
	sub, ok := rc.Lookup(fk, "bytes=4100-4199")
	if !ok || !bytes.Equal(sub.Slice, data[4:104]) || sub.Start != 4100 || sub.End != 4199 {
		t.Fatalf("subrange lookup failed: ok=%v start=%d end=%d len=%d", ok, sub.Start, sub.End, len(sub.Slice))
	}

	// 尾部开放区间 "bytes=9000-" 解析
	tailData := bytes.Repeat([]byte("Z"), 1000)
	rc.Put(fk, 9000, 9999, 10000, "video/x-matroska", `"e1"`, tailData)
	tailHit, ok := rc.Lookup(fk, "bytes=9000-")
	if !ok || !bytes.Equal(tailHit.Slice, tailData) || tailHit.End != 9999 {
		t.Fatalf("open-ended tail lookup failed: ok=%v end=%d len=%d", ok, tailHit.End, len(tailHit.Slice))
	}

	// 超出缓存范围未命中
	if _, ok := rc.Lookup(fk, "bytes=0-100"); ok {
		t.Fatal("expected cache miss for uncached range")
	}

	// InvalidateFile 清空
	rc.InvalidateFile(fk)
	if _, ok := rc.Lookup(fk, "bytes=4096-5119"); ok {
		t.Fatal("expected miss after InvalidateFile")
	}
}

type testHarness struct {
	engine   *ProxyEngine
	proxySrv *httptest.Server
	upSrv    *httptest.Server
	cdnSrv   *httptest.Server

	upConns       atomic.Int64
	upRedirects   atomic.Int64
	upImages      atomic.Int64
	lastPostMu    sync.Mutex
	lastPost      []byte

	cdnCalls       atomic.Int64
	cdnActive      atomic.Int64
	cdnPeakActive  atomic.Int64
	cdnFirst403    atomic.Bool
	cdnFailNext403 atomic.Bool
	cdnDelay       atomic.Int64 // nanoseconds
	payload        []byte
}

func newTestHarness(t *testing.T) *testHarness {
	t.Helper()
	h := &testHarness{
		payload: make([]byte, 512*1024),
	}
	for i := range h.payload {
		h.payload[i] = byte(i)
	}

	h.cdnSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNo := h.cdnCalls.Add(1)
		cur := h.cdnActive.Add(1)
		for {
			prev := h.cdnPeakActive.Load()
			if cur <= prev || h.cdnPeakActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer h.cdnActive.Add(-1)

		if (h.cdnFirst403.Load() && callNo == 1) || h.cdnFailNext403.Swap(false) {
			w.Header().Set("Content-Length", "11")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("115 pmt x-2"))
			return
		}

		if d := time.Duration(h.cdnDelay.Load()); d > 0 {
			select {
			case <-time.After(d):
			case <-r.Context().Done():
				return
			}
		}

		start := int64(0)
		end := int64(len(h.payload) - 1)
		status := http.StatusOK
		if rng := r.Header.Get("Range"); rng != "" {
			if s, e, open, ok := ParseByteRange(rng); ok {
				start = s
				if !open && e < end {
					end = e
				}
				status = http.StatusPartialContent
			}
		}
		chunk := h.payload[start : end+1]
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
		if status == http.StatusPartialContent {
			w.Header().Set("Content-Range", FormatContentRange(start, end, int64(len(h.payload))))
		}
		w.WriteHeader(status)
		if r.Method == http.MethodGet {
			for i := 0; i < len(chunk); i += 32768 {
				hi := i + 32768
				if hi > len(chunk) {
					hi = len(chunk)
				}
				if _, err := w.Write(chunk[i:hi]); err != nil {
					return
				}
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			}
		}
	}))

	h.upSrv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/emby/Videos/"):
			n := h.upRedirects.Add(1)
			w.Header().Set("Location", fmt.Sprintf("%s/cdn/video.mkv?sig=%d", h.cdnSrv.URL, n))
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusFound)
		case r.URL.Path == "/empty":
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/emby/GzipInfo":
			var buf bytes.Buffer
			gw := gzip.NewWriter(&buf)
			_, _ = gw.Write([]byte(`{"Compressed":true}`))
			_ = gw.Close()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(buf.Bytes())
		case r.URL.Path == "/emby/ChunkedJson":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"chunk":`))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			_, _ = w.Write([]byte(`1}`))
		case strings.Contains(strings.ToLower(r.URL.Path), "/images/"):
			h.upImages.Add(1)
			body := []byte("IMG:" + r.URL.RequestURI())
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("ETag", `"img-etag-1"`)
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		case r.Method == http.MethodPost:
			b, _ := io.ReadAll(r.Body)
			h.lastPostMu.Lock()
			h.lastPost = b
			h.lastPostMu.Unlock()
			resp := append([]byte("ok:"), b...)
			w.Header().Set("Content-Length", strconv.Itoa(len(resp)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(resp)
		default:
			body := []byte(`{"ServerName":"Vyo"}`)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write(body)
			}
		}
	}))
	h.upSrv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			h.upConns.Add(1)
		}
	}
	h.upSrv.Start()

	upURL, _ := url.Parse(h.upSrv.URL)
	upPort, _ := strconv.Atoi(upURL.Port())

	tmp := t.TempDir()
	mgr := NewConfigManager(filepath.Join(tmp, "KabiProxy.ini"))
	_, _, _ = mgr.Save(Config{
		UpstreamHost: upURL.Hostname(),
		UpstreamPort: upPort,
		ListenPort:   10086,
	})
	logger := NewLogger()
	eng := NewProxyEngine(mgr, logger)
	eng.upstreamDialScheme = "http"
	eng.validateCdnFn = nil // 本地测试 CDN 为 http://127.0.0.1
	h.engine = eng

	h.proxySrv = httptest.NewServer(eng)

	t.Cleanup(func() {
		h.proxySrv.Close()
		h.upSrv.Close()
		h.cdnSrv.Close()
		logger.Close()
	})
	return h
}

func TestProxyHealthAndPassthroughAndCaches(t *testing.T) {
	h := newTestHarness(t)
	cli := h.proxySrv.Client()

	// 1. /kabi-health 返回 PID
	resp, err := cli.Get(h.proxySrv.URL + healthPath)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "KabiProxy OK" || resp.Header.Get("X-KabiProxy-PID") != strconv.Itoa(os.Getpid()) {
		t.Fatalf("unexpected health response: status=%d body=%q pid=%q", resp.StatusCode, body, resp.Header.Get("X-KabiProxy-PID"))
	}

	// 2. Keep-Alive 连接复用 + Gzip 透传 + Chunked 透传
	for i := 0; i < 4; i++ {
		r, err := cli.Get(h.proxySrv.URL + "/emby/System/Info")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
	}
	reqGz, _ := http.NewRequest(http.MethodGet, h.proxySrv.URL+"/emby/GzipInfo", nil)
	reqGz.Header.Set("Accept-Encoding", "gzip")
	rGz, err := cli.Do(reqGz)
	if err != nil {
		t.Fatal(err)
	}
	gzBody, _ := io.ReadAll(rGz.Body)
	_ = rGz.Body.Close()
	if rGz.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip Content-Encoding, got %q", rGz.Header.Get("Content-Encoding"))
	}
	gr, err := gzip.NewReader(bytes.NewReader(gzBody))
	if err != nil {
		t.Fatal(err)
	}
	uncompressed, _ := io.ReadAll(gr)
	_ = gr.Close()
	if string(uncompressed) != `{"Compressed":true}` {
		t.Fatalf("unexpected gzip body: %q", uncompressed)
	}

	rCh, err := cli.Get(h.proxySrv.URL + "/emby/ChunkedJson")
	if err != nil {
		t.Fatal(err)
	}
	chBody, _ := io.ReadAll(rCh.Body)
	_ = rCh.Body.Close()
	if string(chBody) != `{"chunk":1}` {
		t.Fatalf("unexpected chunked body: %q", chBody)
	}

	if h.upConns.Load() != 1 {
		t.Fatalf("expected single reused upstream connection, got %d", h.upConns.Load())
	}

	// 3. 超大 POST (> 4 MB) 返回 400
	bigReq, _ := http.NewRequest(http.MethodPost, h.proxySrv.URL+"/emby/Items", bytes.NewReader(make([]byte, maxReqBodyBytes+10)))
	bigResp, err := cli.Do(bigReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = bigResp.Body.Close()
	if bigResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized body, got %d", bigResp.StatusCode)
	}

	// 4. Chunked POST 请求体透传
	rawConn, err := net.Dial("tcp", strings.TrimPrefix(h.proxySrv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = rawConn.Write([]byte("POST /emby/Sessions/Playing HTTP/1.1\r\nHost: 127.0.0.1\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n5\r\nhello\r\n6\r\n world\r\n0\r\n\r\n"))
	rawResp, _ := io.ReadAll(rawConn)
	_ = rawConn.Close()
	if !strings.Contains(string(rawResp), "200 OK") || !strings.HasSuffix(string(rawResp), "ok:hello world") {
		t.Fatalf("unexpected chunked post response: %q", rawResp)
	}

	// 5. 海报图片 LRU 缓存 + 304 + 并发突发
	imgURL := h.proxySrv.URL + "/emby/Items/10/Images/Primary?tag=abc123"
	r1, _ := cli.Get(imgURL)
	b1, _ := io.ReadAll(r1.Body)
	_ = r1.Body.Close()
	r2, _ := cli.Get(imgURL)
	b2, _ := io.ReadAll(r2.Body)
	_ = r2.Body.Close()
	if !bytes.Equal(b1, b2) || !bytes.HasPrefix(b1, []byte("IMG:")) {
		t.Fatal("poster cache mismatch")
	}
	req304, _ := http.NewRequest(http.MethodGet, imgURL, nil)
	req304.Header.Set("If-None-Match", `"img-etag-1"`)
	r3, _ := cli.Do(req304)
	_ = r3.Body.Close()
	if r3.StatusCode != http.StatusNotModified || h.upImages.Load() != 1 {
		t.Fatalf("expected 304 and 1 upstream image call, got status=%d calls=%d", r3.StatusCode, h.upImages.Load())
	}

	// 未带 tag 的图片不缓存
	r4, _ := cli.Get(h.proxySrv.URL + "/emby/Items/10/Images/Primary")
	_ = r4.Body.Close()
	if h.upImages.Load() != 2 {
		t.Fatalf("expected untagged image not cached, calls=%d", h.upImages.Load())
	}
}

func TestStreamRangeCache403RetryAndSerialization(t *testing.T) {
	h := newTestHarness(t)
	cli := h.proxySrv.Client()

	// 1. 403 自动重签重试
	h.cdnFirst403.Store(true)
	req, _ := http.NewRequest(http.MethodGet, h.proxySrv.URL+"/emby/Videos/99/original.mkv", nil)
	req.Header.Set("Range", "bytes=1024-4095")
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 206 || !bytes.Equal(data, h.payload[1024:4096]) {
		t.Fatalf("403 retry failed: status=%d len=%d", resp.StatusCode, len(data))
	}
	if h.upRedirects.Load() != 2 || h.cdnCalls.Load() != 2 {
		t.Fatalf("expected 2 redirects & 2 CDN calls, got %d / %d", h.upRedirects.Load(), h.cdnCalls.Load())
	}

	// 2. MKV 尾部 Cues 短时 Range 缓存：首次拉取尾部 [450000..524287]，随后子区间及开放尾部区间均零网络命中
	tailReq, _ := http.NewRequest(http.MethodGet, h.proxySrv.URL+"/emby/Videos/101/original.mkv", nil)
	tailReq.Header.Set("Range", "bytes=450000-524287")
	tr1, err := cli.Do(tailReq)
	if err != nil {
		t.Fatal(err)
	}
	tb1, _ := io.ReadAll(tr1.Body)
	_ = tr1.Body.Close()
	if tr1.StatusCode != 206 || !bytes.Equal(tb1, h.payload[450000:524288]) {
		t.Fatalf("tail fetch failed: status=%d len=%d", tr1.StatusCode, len(tb1))
	}
	callsBeforeHit := h.cdnCalls.Load()
	redirBeforeHit := h.upRedirects.Load()

	// 子区间命中
	subReq, _ := http.NewRequest(http.MethodGet, h.proxySrv.URL+"/emby/Videos/101/original.mkv", nil)
	subReq.Header.Set("Range", "bytes=460000-469999")
	tr2, err := cli.Do(subReq)
	if err != nil {
		t.Fatal(err)
	}
	tb2, _ := io.ReadAll(tr2.Body)
	_ = tr2.Body.Close()
	if tr2.StatusCode != 206 || tr2.Header.Get("X-KabiProxy-Cache") != "HIT" || !bytes.Equal(tb2, h.payload[460000:470000]) {
		t.Fatalf("expected RangeCache HIT for subrange, got status=%d hdr=%q len=%d", tr2.StatusCode, tr2.Header.Get("X-KabiProxy-Cache"), len(tb2))
	}

	// 开放尾部区间 "bytes=480000-" 命中
	openReq, _ := http.NewRequest(http.MethodGet, h.proxySrv.URL+"/emby/Videos/101/original.mkv", nil)
	openReq.Header.Set("Range", "bytes=480000-")
	tr3, err := cli.Do(openReq)
	if err != nil {
		t.Fatal(err)
	}
	tb3, _ := io.ReadAll(tr3.Body)
	_ = tr3.Body.Close()
	if tr3.StatusCode != 206 || tr3.Header.Get("X-KabiProxy-Cache") != "HIT" || !bytes.Equal(tb3, h.payload[480000:524288]) {
		t.Fatalf("expected RangeCache HIT for open-ended tail, got status=%d hdr=%q len=%d", tr3.StatusCode, tr3.Header.Get("X-KabiProxy-Cache"), len(tb3))
	}

	if h.cdnCalls.Load() != callsBeforeHit || h.upRedirects.Load() != redirBeforeHit {
		t.Fatalf("RangeCache hit should not trigger CDN/upstream requests: cdn %d->%d redir %d->%d",
			callsBeforeHit, h.cdnCalls.Load(), redirBeforeHit, h.upRedirects.Load())
	}

	// 3. 302 URL 缓存隔离 + 缓存 403 淘汰（使用不同未缓存的 Range 段）
	h.engine.ClearCaches()
	rBefore := h.upRedirects.Load()
	for _, rng := range []string{"bytes=0-1023", "bytes=4096-5119", "bytes=1024-2047"} {
		q, _ := http.NewRequest(http.MethodGet, h.proxySrv.URL+"/emby/Videos/555/original.mkv", nil)
		q.Header.Set("User-Agent", "Rodel/1")
		q.Header.Set("Range", rng)
		rs, err := cli.Do(q)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(rs.Body)
		_ = rs.Body.Close()
	}
	if h.upRedirects.Load()-rBefore != 1 {
		t.Fatalf("expected 1 redirect for same UA, got %d", h.upRedirects.Load()-rBefore)
	}

	qUA2, _ := http.NewRequest(http.MethodGet, h.proxySrv.URL+"/emby/Videos/555/original.mkv", nil)
	qUA2.Header.Set("User-Agent", "Rodel/2")
	qUA2.Header.Set("Range", "bytes=8192-9215")
	rs2, _ := cli.Do(qUA2)
	_ = rs2.Body.Close()
	if h.upRedirects.Load()-rBefore != 2 {
		t.Fatalf("different UA should trigger new redirect, got %d", h.upRedirects.Load()-rBefore)
	}

	h.cdnFailNext403.Store(true)
	q403, _ := http.NewRequest(http.MethodGet, h.proxySrv.URL+"/emby/Videos/555/original.mkv", nil)
	q403.Header.Set("User-Agent", "Rodel/1")
	q403.Header.Set("Range", "bytes=16384-17407")
	rs403, err := cli.Do(q403)
	if err != nil {
		t.Fatal(err)
	}
	b403, _ := io.ReadAll(rs403.Body)
	_ = rs403.Body.Close()
	if rs403.StatusCode != 206 || len(b403) != 1024 || h.upRedirects.Load()-rBefore != 3 {
		t.Fatalf("cached 403 eviction failed: status=%d len=%d redirs=%d", rs403.StatusCode, len(b403), h.upRedirects.Load()-rBefore)
	}

	// 4. 并发串行抢占：峰值同时只会有 1 条连接到达 CDN
	h.engine.ClearCaches()
	h.cdnPeakActive.Store(0)
	h.cdnDelay.Store(int64(80 * time.Millisecond))
	defer h.cdnDelay.Store(0)

	var wg sync.WaitGroup
	var okCount atomic.Int64
	for _, rng := range []string{"bytes=0-65535", "bytes=65536-131071", "bytes=131072-196607"} {
		wg.Add(1)
		go func(rHdr string) {
			defer wg.Done()
			q, _ := http.NewRequest(http.MethodGet, h.proxySrv.URL+"/emby/Videos/77/original.mkv", nil)
			q.Header.Set("Range", rHdr)
			res, err := cli.Do(q)
			if err != nil {
				return
			}
			b, err := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if err == nil && res.StatusCode == 206 && len(b) == 65536 {
				okCount.Add(1)
			}
		}(rng)
	}
	wg.Wait()

	if h.cdnPeakActive.Load() != 1 {
		t.Fatalf("expected CDN peakActive == 1, got %d", h.cdnPeakActive.Load())
	}
	if okCount.Load() < 1 {
		t.Fatal("expected at least the winning concurrent stream to complete 206")
	}
}

func TestAppControllerAndUIAPI(t *testing.T) {
	tmp := t.TempDir()
	mgr := NewConfigManager(filepath.Join(tmp, "KabiProxy.ini"))

	// 找一个空闲端口给代理用
	probeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	freePort := probeLn.Addr().(*net.TCPAddr).Port
	_ = probeLn.Close()

	_, _, _ = mgr.Save(Config{
		UpstreamHost: "127.0.0.1",
		UpstreamPort: 65500,
		ListenPort:   freePort,
	})
	logger := NewLogger()
	eng := NewProxyEngine(mgr, logger)
	ctrl := NewAppController(mgr, logger, eng)
	defer ctrl.ShutdownAll()

	uiURL, err := ctrl.StartUI()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.StartProxy(); err != nil {
		t.Fatal(err)
	}

	ctrl.RequestTab("settings")
	resp, err := http.Get(uiURL + "api/status?probe=0")
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Running    bool   `json:"running"`
		ListenPort int    `json:"listen_port"`
		SwitchTab  string `json:"switch_tab"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&st)
	_ = resp.Body.Close()
	if !st.Running || st.ListenPort != freePort || st.SwitchTab != "settings" {
		t.Fatalf("unexpected UI status: %+v", st)
	}

	favResp, err := http.Get(uiURL + "favicon.ico")
	if err != nil {
		t.Fatal(err)
	}
	favBytes, _ := io.ReadAll(favResp.Body)
	_ = favResp.Body.Close()
	if favResp.StatusCode != 200 || len(favBytes) == 0 {
		t.Fatalf("expected embedded snorlax favicon, got status=%d len=%d", favResp.StatusCode, len(favBytes))
	}

	var gotDark bool
	ctrl.SetOnThemeChange(func(dark bool) {
		gotDark = dark
	})
	themeResp, err := http.Post(uiURL+"api/theme", "application/json", strings.NewReader(`{"dark":true}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = themeResp.Body.Close()
	if themeResp.StatusCode != 200 || !gotDark {
		t.Fatalf("expected theme callback dark=true, status=%d gotDark=%v", themeResp.StatusCode, gotDark)
	}

	// UI 缩放与主题应持久化到配置文件，并在首页 HTML 与 status 接口中生效
	prefsResp, err := http.Post(uiURL+"api/prefs", "application/json", strings.NewReader(`{"ui_scale":135,"ui_theme":"dark"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = prefsResp.Body.Close()
	if prefsResp.StatusCode != 200 {
		t.Fatalf("expected prefs save 200, got %d", prefsResp.StatusCode)
	}
	st2Resp, err := http.Get(uiURL + "api/status?probe=0")
	if err != nil {
		t.Fatal(err)
	}
	var st2 struct {
		UIScale int    `json:"ui_scale"`
		UITheme string `json:"ui_theme"`
	}
	_ = json.NewDecoder(st2Resp.Body).Decode(&st2)
	_ = st2Resp.Body.Close()
	if st2.UIScale != 135 || st2.UITheme != "dark" {
		t.Fatalf("expected persisted ui prefs 135/dark, got %+v", st2)
	}
	htmlResp, err := http.Get(uiURL)
	if err != nil {
		t.Fatal(err)
	}
	htmlBody, _ := io.ReadAll(htmlResp.Body)
	_ = htmlResp.Body.Close()
	if !strings.Contains(string(htmlBody), `"ui_scale":135`) || !strings.Contains(string(htmlBody), `"ui_theme":"dark"`) {
		t.Fatalf("expected injected __KABI_PREFS__ in html")
	}

	// 通过控制 API 停止代理，UI 控制面仍在线
	stopResp, err := http.Post(uiURL+"api/control", "application/json", strings.NewReader(`{"action":"stop"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = stopResp.Body.Close()
	running, _ := ctrl.StatusSnapshot()
	if running {
		t.Fatal("expected proxy to be stopped")
	}
}

func TestDataDirAndDesktopMigration(t *testing.T) {
	root := t.TempDir()
	exeDir := filepath.Join(root, "desktop")
	storeDir := filepath.Join(root, "localappdata", "KabiProxy")
	tmpDir := filepath.Join(root, "temp")
	if err := os.MkdirAll(exeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	oldIni := filepath.Join(exeDir, "KabiProxy.ini")
	if err := os.WriteFile(oldIni, []byte("upstream_host = custom.example.com\nupstream_port = 8443\nlisten_port = 12345\nui_scale = 125\nui_theme = dark\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resolvedIni := resolveDefaultConfigPath(exeDir, storeDir, tmpDir)
	expectedIni := filepath.Join(storeDir, "KabiProxy.ini")
	if resolvedIni != expectedIni {
		t.Fatalf("expected migrated ini path %q, got %q", expectedIni, resolvedIni)
	}
	if _, err := os.Stat(oldIni); !os.IsNotExist(err) {
		t.Fatalf("expected desktop ini %q to be removed after migration", oldIni)
	}
	mgr := NewConfigManager(resolvedIni)
	mgr.Load()
	cfg := mgr.Get()
	if cfg.UpstreamHost != "custom.example.com" || cfg.UIScale != 125 || cfg.UITheme != "dark" {
		t.Fatalf("unexpected migrated config: %+v", cfg)
	}

	oldLog := filepath.Join(exeDir, "KabiProxy.log")
	if err := os.WriteFile(oldLog, []byte("old log line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resolvedLog := resolveLogPath(exeDir, storeDir, tmpDir)
	expectedLog := filepath.Join(storeDir, "KabiProxy.log")
	if resolvedLog != expectedLog {
		t.Fatalf("expected migrated log path %q, got %q", expectedLog, resolvedLog)
	}
	if _, err := os.Stat(oldLog); !os.IsNotExist(err) {
		t.Fatalf("expected desktop log %q to be removed after migration", oldLog)
	}
	if data, err := os.ReadFile(expectedLog); err != nil || !strings.Contains(string(data), "old log line") {
		t.Fatalf("expected migrated log contents, err=%v", err)
	}
}

func TestUpdaterVersionAndSwap(t *testing.T) {
	if !isVersionNewer("v5.0", "v5.1") || !isVersionNewer("v5.2", "v5.10") || !isVersionNewer("dev", "v5.1") {
		t.Fatal("expected newer versions to return true")
	}
	if isVersionNewer("v5.1", "v5.1") || isVersionNewer("v5.2", "v5.1") || isVersionNewer("v5.1", "invalid") {
		t.Fatal("expected same/older/invalid versions to return false")
	}
	if !isAllowedUpdateURL("https://github.com/celestial520/kabiproxy/releases/download/v5.1/KabiProxy.exe") ||
		!isAllowedUpdateURL("https://objects.githubusercontent.com/some/path") {
		t.Fatal("expected github HTTPS URLs to be allowed")
	}
	if isAllowedUpdateURL("http://github.com/a.exe") || isAllowedUpdateURL("https://evil.com/KabiProxy.exe") {
		t.Fatal("expected non-https or non-github URLs to be rejected")
	}
	if got := parseProxyServerString("127.0.0.1:7890"); got != "http://127.0.0.1:7890" {
		t.Fatalf("unexpected proxy parse: %q", got)
	}
	if got := parseProxyServerString("http=127.0.0.1:7890;https=127.0.0.1:7891"); got != "http://127.0.0.1:7891" {
		t.Fatalf("unexpected multi-scheme proxy parse: %q", got)
	}

	// 验证模拟 GitHub Release API 检查更新端点（含私人仓库 Bearer Token 与 asset API URL 优先）
	var sawAuthHeader atomic.Value
	relSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuthHeader.Store(r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer secret_pat_123" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"tag_name":"v9.9","html_url":"https://github.com/celestial520/kabiproxy/releases/tag/v9.9","body":"new features","assets":[{"name":"KabiProxy.exe","url":"https://api.github.com/repos/celestial520/kabiproxy/releases/assets/123","browser_download_url":"https://github.com/celestial520/kabiproxy/releases/download/v9.9/KabiProxy.exe","size":6800000}]}`)
	}))
	defer relSrv.Close()

	cfgMgr := NewConfigManager(filepath.Join(t.TempDir(), "KabiProxy.ini"))
	logger := NewLogger()
	engine := NewProxyEngine(cfgMgr, logger)
	ctrl := NewAppController(cfgMgr, logger, engine)
	ctrl.releaseAPIURL = relSrv.URL
	defer ctrl.ShutdownAll()

	uiURL, err := ctrl.StartUI()
	if err != nil {
		t.Fatal(err)
	}

	// 无令牌访问私人仓库应返回明确中文提示
	chkNoTokResp, err := http.Post(uiURL+"api/update/check", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	var chkNoTok UpdateCheckResult
	_ = json.NewDecoder(chkNoTokResp.Body).Decode(&chkNoTok)
	_ = chkNoTokResp.Body.Close()
	if chkNoTok.OK || !strings.Contains(chkNoTok.Error, "私人仓库") {
		t.Fatalf("expected private repo hint without token, got %+v", chkNoTok)
	}

	// 保存 GitHub Token 后应隐藏明文、仅返回 has_github_token=true，并优先选 API asset URL
	saveResp, err := http.Post(uiURL+"api/config", "application/json", strings.NewReader(`{"upstream_host":"example-302.com","upstream_port":8443,"listen_port":10086,"github_token":"secret_pat_123"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = saveResp.Body.Close()
	stResp, err := http.Get(uiURL + "api/status?probe=0")
	if err != nil {
		t.Fatal(err)
	}
	stRaw, _ := io.ReadAll(stResp.Body)
	_ = stResp.Body.Close()
	if strings.Contains(string(stRaw), "secret_pat_123") || !strings.Contains(string(stRaw), `"has_github_token":true`) {
		t.Fatalf("status should mask token and expose has_github_token=true: %s", string(stRaw))
	}

	chkResp, err := http.Post(uiURL+"api/update/check", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	var chk UpdateCheckResult
	_ = json.NewDecoder(chkResp.Body).Decode(&chk)
	_ = chkResp.Body.Close()
	if !chk.OK || !chk.HasUpdate || chk.LatestVersion != "v9.9" || chk.AssetSize != 6800000 ||
		chk.DownloadURL != "https://api.github.com/repos/celestial520/kabiproxy/releases/assets/123" {
		t.Fatalf("unexpected update check response: %+v", chk)
	}
	if gotAuth, _ := sawAuthHeader.Load().(string); gotAuth != "Bearer secret_pat_123" {
		t.Fatalf("expected Bearer auth header, got %q", gotAuth)
	}

	// 验证原子替换与旧文件清理
	tmp := t.TempDir()
	exeDir := filepath.Join(tmp, "app")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(exeDir, 0o755)
	exePath := filepath.Join(exeDir, "KabiProxy.exe")
	stagedPath := filepath.Join(exeDir, ".KabiProxy.update.tmp")
	_ = os.WriteFile(exePath, []byte("MZ_OLD"), 0o755)
	_ = os.WriteFile(stagedPath, []byte("MZ_NEW"), 0o755)

	bakPath, err := swapExecutable(exePath, stagedPath, storeDir)
	if err != nil {
		t.Fatalf("swapExecutable failed: %v", err)
	}
	gotNew, _ := os.ReadFile(exePath)
	gotOld, _ := os.ReadFile(bakPath)
	if string(gotNew) != "MZ_NEW" || string(gotOld) != "MZ_OLD" {
		t.Fatalf("unexpected swapped contents: new=%q old=%q", string(gotNew), string(gotOld))
	}
	cleanupOldUpdateFiles(exeDir, storeDir)
	if _, err := os.Stat(bakPath); !os.IsNotExist(err) {
		t.Fatalf("expected backup file %q to be cleaned up", bakPath)
	}
}

func TestWebViewUIChildArgsAndDataDir(t *testing.T) {
	tmp := t.TempDir()
	origLocalAppData := os.Getenv("LOCALAPPDATA")
	_ = os.Setenv("LOCALAPPDATA", tmp)
	defer func() {
		_ = os.Setenv("LOCALAPPDATA", origLocalAppData)
	}()

	dataPath := webview2DataDir()
	wantDir := filepath.Join(tmp, "KabiProxy", "webview2")
	if filepath.Clean(dataPath) != filepath.Clean(wantDir) {
		t.Fatalf("expected webview2DataDir %q, got %q", wantDir, dataPath)
	}
	if strings.EqualFold(filepath.Dir(dataPath), appDir()) {
		t.Fatalf("webview2DataDir must not sit next to executable (%q)", appDir())
	}

	args := buildUIChildArgs("http://127.0.0.1:54321/_kabi/#settings", true)
	u, dark, ok := parseUIChildArgs(args)
	if !ok || !dark || u != "http://127.0.0.1:54321/_kabi/#settings" {
		t.Fatalf("unexpected parseUIChildArgs result: url=%q dark=%v ok=%v", u, dark, ok)
	}

	argsLight := buildUIChildArgs("http://localhost:8080/_kabi/", false)
	u2, dark2, ok2 := parseUIChildArgs(argsLight)
	if !ok2 || dark2 || u2 != "http://localhost:8080/_kabi/" {
		t.Fatalf("unexpected light args parse result: url=%q dark=%v ok=%v", u2, dark2, ok2)
	}

	// 非本机回环地址或缺少 --ui-child 时应拒绝启动
	if _, _, badOK := parseUIChildArgs([]string{"--ui-child", "--ui-url=https://example.com"}); badOK {
		t.Fatalf("expected non-loopback UI URL to be rejected")
	}
	if _, _, badOK2 := parseUIChildArgs([]string{"--ui-url=http://127.0.0.1:8080/_kabi/"}); badOK2 {
		t.Fatalf("expected missing --ui-child flag to be rejected")
	}
}

func TestUpdateProgressAndProxyResolution(t *testing.T) {
	// 本机回环测试地址绝不能走系统代理
	loopCands := resolveUpdaterProxyCandidates("http://127.0.0.1:18080/asset.exe")
	if len(loopCands) != 1 || loopCands[0] != nil {
		t.Fatalf("loopback URL should bypass proxies, got %d candidates", len(loopCands))
	}

	// 验证进度的进度追踪器统计逻辑与百分比封顶
	tracker := &progressTracker{
		total:     1000,
		startedAt: time.Now().Add(-time.Second),
	}
	_, _ = tracker.Write(make([]byte, 500))
	tracker.flush(time.Now())
	p := getUpdateProgress()
	if !p.Active || p.Stage != "downloading" || p.Downloaded != 500 || p.Total != 1000 || p.Percent <= 0 || p.Percent >= 99 || p.SpeedBps <= 0 {
		t.Fatalf("unexpected progress mid-download: %+v", p)
	}

	// 验证 HTTP /_kabi/api/update/progress 接口输出
	tmp := t.TempDir()
	cfgMgr := NewConfigManager(filepath.Join(tmp, "KabiProxy.ini"))
	cfgMgr.Load()
	logger := NewLogger()
	engine := NewProxyEngine(cfgMgr, logger)
	ctrl := NewAppController(cfgMgr, logger, engine)
	defer ctrl.ShutdownAll()
	uiURL, err := ctrl.StartUI()
	if err != nil {
		t.Fatalf("StartUI failed: %v", err)
	}

	setUpdateProgress(UpdateProgress{
		Active:     true,
		Stage:      "downloading",
		Downloaded: 3 * 1024 * 1024,
		Total:      6 * 1024 * 1024,
		Percent:    49,
		SpeedBps:   2 * 1024 * 1024,
	})
	resp, err := http.Get(uiURL + "api/update/progress")
	if err != nil {
		t.Fatalf("GET update/progress failed: %v", err)
	}
	defer resp.Body.Close()
	var got UpdateProgress
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode progress failed: %v", err)
	}
	if !got.Active || got.Stage != "downloading" || got.Percent != 49 || got.Downloaded != 3*1024*1024 {
		t.Fatalf("unexpected progress API payload: %+v", got)
	}
}
