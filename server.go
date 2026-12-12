package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

//go:embed ui.html
var uiHTML []byte

//go:embed snorlax_on.ico
var icoOnBytes []byte

type AppController struct {
	cfgMgr *ConfigManager
	logger *Logger
	engine *ProxyEngine

	mu        sync.Mutex
	proxySrv  *http.Server
	proxyLn   net.Listener
	running   bool
	listenOn  int

	uiSrv *http.Server
	uiURL string

	pendingTab       string
	releaseAPIURL    string
	onStateChange    func()
	onThemeChange    func(dark bool)
	onRequestRestart func(exePath string)
}

func NewAppController(cfgMgr *ConfigManager, logger *Logger, engine *ProxyEngine) *AppController {
	return &AppController{
		cfgMgr: cfgMgr,
		logger: logger,
		engine: engine,
	}
}

func (a *AppController) SetOnStateChange(fn func()) {
	a.mu.Lock()
	a.onStateChange = fn
	a.mu.Unlock()
}

func (a *AppController) SetOnThemeChange(fn func(dark bool)) {
	a.mu.Lock()
	a.onThemeChange = fn
	a.mu.Unlock()
}

func (a *AppController) SetOnRequestRestart(fn func(exePath string)) {
	a.mu.Lock()
	a.onRequestRestart = fn
	a.mu.Unlock()
}

func (a *AppController) notifyRequestRestart(exePath string) {
	a.mu.Lock()
	fn := a.onRequestRestart
	a.mu.Unlock()
	if fn != nil {
		fn(exePath)
	}
}

func (a *AppController) RequestTab(tab string) {
	if tab == "" {
		return
	}
	a.mu.Lock()
	a.pendingTab = tab
	a.mu.Unlock()
}

func (a *AppController) consumePendingTab() string {
	a.mu.Lock()
	tab := a.pendingTab
	a.pendingTab = ""
	a.mu.Unlock()
	return tab
}

func (a *AppController) notifyThemeChange(dark bool) {
	a.mu.Lock()
	fn := a.onThemeChange
	a.mu.Unlock()
	if fn != nil {
		fn(dark)
	}
}

func (a *AppController) notifyStateChange() {
	a.mu.Lock()
	fn := a.onStateChange
	a.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (a *AppController) StartUI() (string, error) {
	a.mu.Lock()
	if a.uiURL != "" {
		u := a.uiURL
		a.mu.Unlock()
		return u, nil
	}
	a.mu.Unlock()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	mux := a.buildUIMux()
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	u := fmt.Sprintf("http://%s%s", ln.Addr().String(), uiPrefix)
	a.mu.Lock()
	a.uiSrv = srv
	a.uiURL = u
	a.mu.Unlock()

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			if a.logger != nil {
				a.logger.Logf("ui server error: %v", err)
			}
		}
	}()
	return u, nil
}

func (a *AppController) UIURL() string {
	a.mu.Lock()
	u := a.uiURL
	a.mu.Unlock()
	return u
}

func (a *AppController) StartProxy() error {
	a.cfgMgr.Load()
	cfg := a.cfgMgr.Get()

	a.mu.Lock()
	if a.running {
		a.mu.Unlock()
		return nil
	}
	addr := fmt.Sprintf("127.0.0.1:%d", cfg.ListenPort)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		a.mu.Unlock()
		if a.logger != nil {
			a.logger.Logf("listen %s failed: %v", addr, err)
		}
		return err
	}

	uiMux := a.buildUIMux()
	rootHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, uiPrefix) || r.URL.Path == "/_kabi" {
			if r.URL.Path == "/_kabi" {
				http.Redirect(w, r, uiPrefix, http.StatusMovedPermanently)
				return
			}
			uiMux.ServeHTTP(w, r)
			return
		}
		a.engine.ServeHTTP(w, r)
	})

	srv := &http.Server{
		Handler:           rootHandler,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	a.proxySrv = srv
	a.proxyLn = ln
	a.running = true
	a.listenOn = cfg.ListenPort
	a.mu.Unlock()

	if a.logger != nil {
		a.logger.Logf("KabiProxy listening on http://127.0.0.1:%d -> https://%s:%d",
			cfg.ListenPort, cfg.UpstreamHost, cfg.UpstreamPort)
	}

	go func() {
		err := srv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			if a.logger != nil {
				a.logger.Logf("proxy serve error: %v", err)
			}
		}
		a.mu.Lock()
		if a.proxySrv == srv {
			a.running = false
			a.proxySrv = nil
			a.proxyLn = nil
		}
		a.mu.Unlock()
		a.notifyStateChange()
	}()

	a.notifyStateChange()
	return nil
}

func (a *AppController) StopProxy() {
	a.mu.Lock()
	srv := a.proxySrv
	wasRunning := a.running
	a.proxySrv = nil
	a.proxyLn = nil
	a.running = false
	a.mu.Unlock()

	if !wasRunning || srv == nil {
		a.notifyStateChange()
		return
	}

	_, _ = a.engine.cancelActiveStream()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = srv.Shutdown(ctx)
	cancel()
	_ = srv.Close()
	a.engine.CloseIdle()
	if a.logger != nil {
		a.logger.Logf("KabiProxy stopped")
	}
	a.notifyStateChange()
}

func (a *AppController) RestartProxy() error {
	a.StopProxy()
	return a.StartProxy()
}

func (a *AppController) ShutdownAll() {
	a.StopProxy()
	a.mu.Lock()
	uiSrv := a.uiSrv
	a.uiSrv = nil
	a.mu.Unlock()
	if uiSrv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = uiSrv.Shutdown(ctx)
		cancel()
		_ = uiSrv.Close()
	}
	if a.logger != nil {
		a.logger.Close()
	}
}

func (a *AppController) StatusSnapshot() (running bool, port int) {
	a.mu.Lock()
	running = a.running
	port = a.listenOn
	a.mu.Unlock()
	if !running {
		port = a.cfgMgr.Get().ListenPort
	}
	return running, port
}

func (a *AppController) buildUIMux() *http.ServeMux {
	mux := http.NewServeMux()
	serveFavicon := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/x-icon")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(icoOnBytes)
	}
	mux.HandleFunc("/favicon.ico", serveFavicon)
	mux.HandleFunc(uiPrefix+"favicon.ico", serveFavicon)
	mux.HandleFunc(uiPrefix, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != uiPrefix {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		cfg := a.cfgMgr.Get()
		prefsJSON, _ := json.Marshal(map[string]any{
			"ui_scale": normalizeUIScale(cfg.UIScale),
			"ui_theme": normalizeUITheme(cfg.UITheme),
			"version":  appVersion,
		})
		rendered := strings.Replace(string(uiHTML), "/*KABI_PREFS*/", "window.__KABI_PREFS__="+string(prefsJSON)+";", 1)
		_, _ = w.Write([]byte(rendered))
	})

	mux.HandleFunc(uiPrefix+"api/status", func(w http.ResponseWriter, r *http.Request) {
		a.cfgMgr.ReloadIfChanged()
		cfg := a.cfgMgr.Get()
		running, activePort := a.StatusSnapshot()
		if !running {
			activePort = cfg.ListenPort
		}

		upAlive := false
		if r.URL.Query().Get("probe") != "0" {
			c, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", cfg.UpstreamHost, cfg.UpstreamPort), 2*time.Second)
			if err == nil {
				upAlive = true
				_ = c.Close()
			}
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"running":             running,
			"listen_port":         activePort,
			"config_listen_port":  cfg.ListenPort,
			"upstream_host":       cfg.UpstreamHost,
			"upstream_port":       cfg.UpstreamPort,
			"verify_upstream_tls": cfg.VerifyUpstreamTLS,
			"ui_scale":            normalizeUIScale(cfg.UIScale),
			"ui_theme":            normalizeUITheme(cfg.UITheme),
			"upstream_reachable":  upAlive,
			"pid":                 os.Getpid(),
			"total_requests":      a.engine.totalRequests.Load(),
			"range_hits":          a.engine.rangeHits.Load(),
			"image_hits":          a.engine.imageHits.Load(),
			"config_path":         a.cfgMgr.ConfigPath(),
			"log_path":            a.logger.Path(),
			"autostart":           IsAutostart(),
			"has_github_token":    strings.TrimSpace(cfg.GitHubToken) != "",
			"version":             appVersion,
			"switch_tab":          a.consumePendingTab(),
		})
	})

	mux.HandleFunc(uiPrefix+"api/control", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Action string `json:"action"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		var err error
		switch req.Action {
		case "start":
			err = a.StartProxy()
		case "stop":
			a.StopProxy()
		case "restart":
			err = a.RestartProxy()
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "unknown action"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		running, port := a.StatusSnapshot()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "running": running, "listen_port": port})
	})

	mux.HandleFunc(uiPrefix+"api/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			UpstreamHost      string `json:"upstream_host"`
			UpstreamPort      int    `json:"upstream_port"`
			ListenPort        int    `json:"listen_port"`
			VerifyUpstreamTLS bool   `json:"verify_upstream_tls"`
			GitHubToken       string `json:"github_token"`
			ClearGitHubToken  bool   `json:"clear_github_token"`
			Restart           bool   `json:"restart"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
			return
		}
		host := strings.TrimSpace(req.UpstreamHost)
		if host == "" || strings.ContainsAny(host, ":/ \t?#") {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "请只填 302 域名，不要带 https:// 或路径"})
			return
		}
		if !validPort(req.UpstreamPort) || !validPort(req.ListenPort) {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "端口必须在 1~65535 之间"})
			return
		}
		if req.ListenPort == req.UpstreamPort && isLocalHost(host) {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "本机端口不能与本地上游端口相同"})
			return
		}

		cur := a.cfgMgr.Get()
		ghTok := cur.GitHubToken
		if req.ClearGitHubToken {
			ghTok = ""
		} else if t := strings.TrimSpace(req.GitHubToken); t != "" {
			ghTok = t
		}
		next := Config{
			UpstreamHost:      host,
			UpstreamPort:      req.UpstreamPort,
			ListenPort:        req.ListenPort,
			VerifyUpstreamTLS: req.VerifyUpstreamTLS,
			UIScale:           cur.UIScale,
			UITheme:           cur.UITheme,
			GitHubToken:       ghTok,
		}
		ok, path, err := a.cfgMgr.Save(next)
		if !ok {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": fmt.Sprintf("保存失败：%v", err)})
			return
		}
		a.engine.rebuildUpstreamClient(next.VerifyUpstreamTLS)
		a.engine.ClearCaches()

		if req.Restart {
			if err := a.RestartProxy(); err != nil {
				writeJSON(w, http.StatusOK, map[string]any{
					"ok":    false,
					"saved": true,
					"path":  path,
					"error": fmt.Sprintf("配置已保存，但端口 %d 启动失败：%v", next.ListenPort, err),
				})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "saved": true, "path": path})
	})

	mux.HandleFunc(uiPrefix+"api/test", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			UpstreamHost      string `json:"upstream_host"`
			UpstreamPort      int    `json:"upstream_port"`
			VerifyUpstreamTLS bool   `json:"verify_upstream_tls"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		code, err := a.engine.TestUpstream(ctx, strings.TrimSpace(req.UpstreamHost), req.UpstreamPort, req.VerifyUpstreamTLS)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": code})
	})

	mux.HandleFunc(uiPrefix+"api/autostart", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false})
			return
		}
		ok := SetAutostart(req.Enabled)
		writeJSON(w, http.StatusOK, map[string]any{"ok": ok, "autostart": IsAutostart()})
	})

	mux.HandleFunc(uiPrefix+"api/logs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"path":  a.logger.Path(),
			"lines": a.logger.Recent(),
		})
	})

	mux.HandleFunc(uiPrefix+"api/theme", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Dark bool `json:"dark"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false})
			return
		}
		a.notifyThemeChange(req.Dark)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dark": req.Dark})
	})

	mux.HandleFunc(uiPrefix+"api/prefs", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			UIScale *int    `json:"ui_scale"`
			UITheme *string `json:"ui_theme"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false})
			return
		}
		cur := a.cfgMgr.Get()
		if req.UIScale != nil {
			cur.UIScale = normalizeUIScale(*req.UIScale)
		}
		if req.UITheme != nil {
			cur.UITheme = normalizeUITheme(*req.UITheme)
		}
		ok, _, err := a.cfgMgr.Save(cur)
		if !ok {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": fmt.Sprintf("%v", err)})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"ui_scale": cur.UIScale,
			"ui_theme": cur.UITheme,
		})
	})

	mux.HandleFunc(uiPrefix+"api/update/check", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		tok := strings.TrimSpace(a.cfgMgr.Get().GitHubToken)
		res, err := checkLatestRelease(ctx, a.releaseAPIURL, tok)
		if err != nil {
			res.OK = false
			res.Error = err.Error()
		}
		writeJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc(uiPrefix+"api/update/progress", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, getUpdateProgress())
	})

	mux.HandleFunc(uiPrefix+"api/update/apply", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			DownloadURL  string `json:"download_url"`
			ExpectedSize int64  `json:"expected_size"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 180*time.Second)
		defer cancel()
		exePath, err := a.ApplyUpdateWithSize(ctx, req.DownloadURL, req.ExpectedSize)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		go func() {
			time.Sleep(350 * time.Millisecond)
			a.notifyRequestRestart(exePath)
		}()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "restarting": true})
	})

	return mux
}

func isLocalHost(h string) bool {
	lh := strings.ToLower(strings.TrimSpace(h))
	return lh == "127.0.0.1" || lh == "localhost" || lh == "::1" || lh == "0.0.0.0" || strings.HasPrefix(lh, "127.")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
