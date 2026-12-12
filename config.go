package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	appName    = "KabiProxy"
	legacyName = "VyoProxy"
	healthPath = "/kabi-health"
	uiPrefix   = "/_kabi/"
	runRegKey  = `Software\Microsoft\Windows\CurrentVersion\Run`
)

type Config struct {
	UpstreamHost      string `json:"upstream_host"`
	UpstreamPort      int    `json:"upstream_port"`
	ListenPort        int    `json:"listen_port"`
	VerifyUpstreamTLS bool   `json:"verify_upstream_tls"`
	UIScale           int    `json:"ui_scale"`
	UITheme           string `json:"ui_theme"`
	GitHubToken       string `json:"-"`
}

func defaultConfig() Config {
	return Config{
		UpstreamHost:      "example-302.com",
		UpstreamPort:      8443,
		ListenPort:        10086,
		VerifyUpstreamTLS: false,
		UIScale:           100,
		UITheme:           "auto",
	}
}

func normalizeUIScale(n int) int {
	if n == 0 {
		return 100
	}
	if n < 80 {
		return 80
	}
	if n > 160 {
		return 160
	}
	return n
}

func normalizeUITheme(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "light", "dark", "auto":
		return strings.ToLower(strings.TrimSpace(s))
	default:
		return "auto"
	}
}

type ConfigManager struct {
	mu           sync.RWMutex
	cfg          Config
	overridePath string
	stampMod     time.Time
	stampSize    int64
	hasStamp     bool
}

func NewConfigManager(overridePath string) *ConfigManager {
	return &ConfigManager{
		cfg:          defaultConfig(),
		overridePath: overridePath,
	}
}

func appDir() string {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		wd, _ := os.Getwd()
		return wd
	}
	return filepath.Dir(exe)
}

func dataDir() string {
	if base := strings.TrimSpace(os.Getenv("LocalAppData")); base != "" {
		return filepath.Join(base, appName)
	}
	if base, err := os.UserConfigDir(); err == nil && base != "" {
		return filepath.Join(base, appName)
	}
	return filepath.Join(os.TempDir(), appName)
}

func runtimeDir() string {
	return dataDir()
}

func validPort(p int) bool {
	return p >= 1 && p <= 65535
}

func parsePort(s string, fallback int) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || !validPort(n) {
		return fallback
	}
	return n
}

func parseBoolFlag(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func resolveDefaultConfigPath(exeDir, storeDir, tmpDir string) string {
	dst := filepath.Join(storeDir, appName+".ini")
	if _, err := os.Stat(dst); err == nil {
		return dst
	}

	migrateFrom := func(src string, removeSrc bool) bool {
		if src == "" || filepath.Clean(src) == filepath.Clean(dst) {
			return false
		}
		if _, err := os.Stat(src); err != nil {
			return false
		}
		if err := os.MkdirAll(storeDir, 0o755); err != nil {
			return false
		}
		if copyFile(src, dst) != nil {
			return false
		}
		if removeSrc {
			_ = os.Remove(src)
		}
		return true
	}

	candidates := []struct {
		path      string
		removeSrc bool
	}{
		{filepath.Join(exeDir, appName+".ini"), true},
		{filepath.Join(exeDir, legacyName+".ini"), false},
		{filepath.Join(tmpDir, appName, appName+".ini"), true},
		{filepath.Join(tmpDir, legacyName, appName+".ini"), false},
		{filepath.Join(tmpDir, legacyName, legacyName+".ini"), false},
	}
	for _, c := range candidates {
		if migrateFrom(c.path, c.removeSrc) {
			return dst
		}
	}
	return dst
}

func (m *ConfigManager) ConfigPath() string {
	m.mu.RLock()
	ov := m.overridePath
	m.mu.RUnlock()
	if ov != "" {
		return ov
	}
	return resolveDefaultConfigPath(appDir(), dataDir(), os.TempDir())
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func decodeConfigText(raw []byte) string {
	// 去除 UTF-8 BOM
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	return string(raw)
}

func (m *ConfigManager) Load() (verifyChanged bool) {
	def := defaultConfig()
	next := def
	p := m.ConfigPath()

	var mod time.Time
	var size int64
	var hasStamp bool

	if st, err := os.Stat(p); err == nil {
		mod = st.ModTime()
		size = st.Size()
		hasStamp = true
		if raw, err := os.ReadFile(p); err == nil {
			text := decodeConfigText(raw)
			for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
					continue
				}
				parts := strings.SplitN(line, "=", 2)
				k := strings.TrimSpace(parts[0])
				v := strings.TrimSpace(parts[1])
				switch k {
				case "upstream_host":
					if v != "" {
						next.UpstreamHost = v
					}
				case "upstream_port":
					next.UpstreamPort = parsePort(v, def.UpstreamPort)
				case "listen_port":
					next.ListenPort = parsePort(v, def.ListenPort)
				case "verify_upstream_tls":
					next.VerifyUpstreamTLS = parseBoolFlag(v)
				case "ui_scale":
					if n, err := strconv.Atoi(v); err == nil {
						next.UIScale = normalizeUIScale(n)
					}
				case "ui_theme":
					next.UITheme = normalizeUITheme(v)
				case "github_token":
					next.GitHubToken = strings.TrimSpace(v)
				}
			}
		}
	}

	m.mu.Lock()
	verifyChanged = m.cfg.VerifyUpstreamTLS != next.VerifyUpstreamTLS ||
		m.cfg.UpstreamHost != next.UpstreamHost ||
		m.cfg.UpstreamPort != next.UpstreamPort
	m.cfg = next
	m.stampMod = mod
	m.stampSize = size
	m.hasStamp = hasStamp
	m.mu.Unlock()
	return verifyChanged
}

func (m *ConfigManager) ReloadIfChanged() bool {
	p := m.ConfigPath()
	st, err := os.Stat(p)

	m.mu.RLock()
	same := false
	if err != nil {
		same = !m.hasStamp
	} else {
		same = m.hasStamp && st.ModTime().Equal(m.stampMod) && st.Size() == m.stampSize
	}
	m.mu.RUnlock()

	if same {
		return false
	}
	return m.Load()
}

func (m *ConfigManager) Get() Config {
	m.mu.RLock()
	c := m.cfg
	m.mu.RUnlock()
	return c
}

func (m *ConfigManager) SaveDefaultIfMissing() string {
	p := m.ConfigPath()
	if _, err := os.Stat(p); err == nil {
		return p
	}
	_, written, _ := m.Save(m.Get())
	return written
}

func (m *ConfigManager) Save(c Config) (bool, string, error) {
	c.UpstreamHost = strings.TrimSpace(strings.NewReplacer("\r", "", "\n", "").Replace(c.UpstreamHost))
	if c.UpstreamHost == "" || !validPort(c.UpstreamPort) || !validPort(c.ListenPort) {
		return false, "", fmt.Errorf("invalid config")
	}
	c.UIScale = normalizeUIScale(c.UIScale)
	c.UITheme = normalizeUITheme(c.UITheme)
	c.GitHubToken = strings.TrimSpace(strings.NewReplacer("\r", "", "\n", "").Replace(c.GitHubToken))

	verifyInt := 0
	if c.VerifyUpstreamTLS {
		verifyInt = 1
	}
	content := fmt.Sprintf(
		"# KabiProxy 配置文件\nupstream_host = %s\nupstream_port = %d\nlisten_port = %d\n# 1 = 校验证书；0 = 跳过（兼容 NAS 自签证书）\nverify_upstream_tls = %d\nui_scale = %d\nui_theme = %s\n",
		c.UpstreamHost, c.UpstreamPort, c.ListenPort, verifyInt, c.UIScale, c.UITheme,
	)
	if c.GitHubToken != "" {
		content += fmt.Sprintf("github_token = %s\n", c.GitHubToken)
	}

	writeAtomic := func(target string) error {
		dir := filepath.Dir(target)
		if dir == "" {
			dir = "."
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		tmp, err := os.CreateTemp(dir, ".kabi_cfg_*.tmp")
		if err != nil {
			return err
		}
		tmpName := tmp.Name()
		_, wErr := tmp.WriteString(content)
		cErr := tmp.Close()
		if wErr != nil || cErr != nil {
			_ = os.Remove(tmpName)
			if wErr != nil {
				return wErr
			}
			return cErr
		}
		if err := os.Rename(tmpName, target); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
		return nil
	}

	p := m.ConfigPath()
	written := p
	if err := writeAtomic(p); err != nil {
		q := filepath.Join(runtimeDir(), appName+".ini")
		if err2 := writeAtomic(q); err2 != nil {
			return false, q, err2
		}
		m.mu.Lock()
		m.overridePath = q
		m.mu.Unlock()
		written = q
	}

	var mod time.Time
	var size int64
	var hasStamp bool
	if st, err := os.Stat(written); err == nil {
		mod = st.ModTime()
		size = st.Size()
		hasStamp = true
	}

	m.mu.Lock()
	m.cfg = c
	m.stampMod = mod
	m.stampSize = size
	m.hasStamp = hasStamp
	m.mu.Unlock()

	return true, written, nil
}

func hostHeader(host string, port int) string {
	if port == 443 {
		return host
	}
	return fmt.Sprintf("%s:%d", host, port)
}
