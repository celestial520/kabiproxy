package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const logLimitBytes = 2 * 1024 * 1024

var tokenMaskRe = regexp.MustCompile(`(?i)((?:api_key|x-emby-token|x-mediabrowser-token|access_token|token)=)[^&\s"]+`)

type Logger struct {
	mu      sync.Mutex
	path    string
	file    *os.File
	ring    []string
	maxRing int
}

func NewLogger() *Logger {
	return &Logger{
		maxRing: 200,
	}
}

func MaskTokens(s string) string {
	return tokenMaskRe.ReplaceAllString(s, `${1}***`)
}

func resolveLogPath(exeDir, storeDir, tmpDir string) string {
	migrateDirLogs := func(oldDir, targetDir string) {
		if oldDir == "" || filepath.Clean(oldDir) == filepath.Clean(targetDir) {
			return
		}
		for _, name := range []string{appName + ".log", appName + ".log.1"} {
			oldP := filepath.Join(oldDir, name)
			if _, err := os.Stat(oldP); err != nil {
				continue
			}
			newP := filepath.Join(targetDir, name)
			if _, err := os.Stat(newP); err != nil {
				if os.Rename(oldP, newP) == nil {
					continue
				}
				_ = copyFile(oldP, newP)
			}
			_ = os.Remove(oldP)
		}
	}

	if storeDir != "" && os.MkdirAll(storeDir, 0o755) == nil {
		probe := filepath.Join(storeDir, ".wtest")
		if f, err := os.Create(probe); err == nil {
			_ = f.Close()
			_ = os.Remove(probe)
			migrateDirLogs(exeDir, storeDir)
			migrateDirLogs(filepath.Join(tmpDir, appName), storeDir)
			return filepath.Join(storeDir, appName+".log")
		}
	}

	rd := filepath.Join(tmpDir, appName)
	_ = os.MkdirAll(rd, 0o755)
	migrateDirLogs(exeDir, rd)
	return filepath.Join(rd, appName+".log")
}

func writableLogPath() string {
	return resolveLogPath(appDir(), dataDir(), os.TempDir())
}

func (l *Logger) Init() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.path == "" {
		l.path = writableLogPath()
	}
	l.rotateLocked()
	if l.file == nil {
		f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err == nil {
			l.file = f
		}
	}
	return l.path
}

func (l *Logger) Path() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.path == "" {
		l.path = writableLogPath()
	}
	return l.path
}

func (l *Logger) rotateLocked() {
	if l.path == "" {
		return
	}
	st, err := os.Stat(l.path)
	if err != nil || st.Size() <= logLimitBytes {
		return
	}
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
	_ = os.Rename(l.path, l.path+".1")
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err == nil {
		l.file = f
	}
}

func (l *Logger) Logf(format string, args ...any) {
	msg := MaskTokens(fmt.Sprintf(format, args...))
	line := fmt.Sprintf("[%s] %s", time.Now().Format("2006-01-02 15:04:05"), msg)

	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.ring) >= l.maxRing {
		copy(l.ring, l.ring[1:])
		l.ring[len(l.ring)-1] = line
	} else {
		l.ring = append(l.ring, line)
	}

	if l.file == nil && l.path != "" {
		if f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			l.file = f
		}
	}
	if l.file != nil {
		_, _ = fmt.Fprintln(l.file, line)
		l.rotateLocked()
	}
}

func (l *Logger) Recent() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.ring))
	copy(out, l.ring)
	return out
}

func (l *Logger) RecentText() string {
	return strings.Join(l.Recent(), "\n")
}

func (l *Logger) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}
