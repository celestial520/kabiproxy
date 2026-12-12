package main

import (
	"path/filepath"
	"strings"
)

const (
	uiWindowTitle = "KabiProxy 控制面板"
	uiChildFlag   = "--ui-child"
)

// buildUIChildArgs constructs the CLI flags for launching the isolated WebView2 UI child process.
func buildUIChildArgs(targetURL string, dark bool) []string {
	darkVal := "0"
	if dark {
		darkVal = "1"
	}
	return []string{
		uiChildFlag,
		"--ui-url=" + targetURL,
		"--ui-dark=" + darkVal,
	}
}

// parseUIChildArgs parses and validates CLI flags for `--ui-child` mode.
// Only loopback HTTP URLs (127.0.0.1 / localhost) are accepted.
func parseUIChildArgs(args []string) (uiURL string, dark bool, ok bool) {
	hasChild := false
	for _, a := range args {
		switch {
		case a == uiChildFlag:
			hasChild = true
		case strings.HasPrefix(a, "--ui-url="):
			uiURL = strings.TrimPrefix(a, "--ui-url=")
		case strings.HasPrefix(a, "--ui-dark="):
			v := strings.TrimPrefix(a, "--ui-dark=")
			dark = v == "1" || strings.EqualFold(v, "true")
		}
	}
	if !hasChild || !isAllowedLoopbackUIURL(uiURL) {
		return "", false, false
	}
	return uiURL, dark, true
}

func isAllowedLoopbackUIURL(raw string) bool {
	return strings.HasPrefix(raw, "http://127.0.0.1:") ||
		strings.HasPrefix(raw, "http://localhost:") ||
		strings.HasPrefix(raw, "http://[::1]:")
}

// webview2DataDir returns the dedicated user data directory for WebView2 inside runtimeDir(),
// preventing EdgeWebView2 from creating `KabiProxy.exe.WebView2` next to the executable.
func webview2DataDir() string {
	return filepath.Join(runtimeDir(), "webview2")
}
