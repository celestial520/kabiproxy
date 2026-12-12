//go:build windows

package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

//go:embed snorlax_off.ico
var icoOffBytes []byte

var (
	modUser32   = syscall.NewLazyDLL("user32.dll")
	modShell32  = syscall.NewLazyDLL("shell32.dll")
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")
	modDwmapi   = syscall.NewLazyDLL("dwmapi.dll")

	procDwmSetWindowAttribute   = modDwmapi.NewProc("DwmSetWindowAttribute")

	procRegisterClassW          = modUser32.NewProc("RegisterClassW")
	procCreateWindowExW         = modUser32.NewProc("CreateWindowExW")
	procDestroyWindow           = modUser32.NewProc("DestroyWindow")
	procDefWindowProcW          = modUser32.NewProc("DefWindowProcW")
	procGetMessageW             = modUser32.NewProc("GetMessageW")
	procTranslateMessage        = modUser32.NewProc("TranslateMessage")
	procDispatchMessageW        = modUser32.NewProc("DispatchMessageW")
	procPostMessageW            = modUser32.NewProc("PostMessageW")
	procSendMessageW            = modUser32.NewProc("SendMessageW")
	procShowWindow              = modUser32.NewProc("ShowWindow")
	procPostQuitMessage         = modUser32.NewProc("PostQuitMessage")
	procCreatePopupMenu         = modUser32.NewProc("CreatePopupMenu")
	procDestroyMenu             = modUser32.NewProc("DestroyMenu")
	procAppendMenuW             = modUser32.NewProc("AppendMenuW")
	procTrackPopupMenu          = modUser32.NewProc("TrackPopupMenu")
	procSetForegroundWindow     = modUser32.NewProc("SetForegroundWindow")
	procGetCursorPos            = modUser32.NewProc("GetCursorPos")
	procGetSystemMetrics        = modUser32.NewProc("GetSystemMetrics")
	procRegisterWindowMessageW  = modUser32.NewProc("RegisterWindowMessageW")
	procLoadImageW              = modUser32.NewProc("LoadImageW")
	procLoadIconW               = modUser32.NewProc("LoadIconW")
	procDestroyIcon             = modUser32.NewProc("DestroyIcon")
	procFindWindowW             = modUser32.NewProc("FindWindowW")
	procGetWindowRect           = modUser32.NewProc("GetWindowRect")
	procSetWindowPos            = modUser32.NewProc("SetWindowPos")
	procIsIconic                = modUser32.NewProc("IsIconic")
	procGetWindowThreadProcId   = modUser32.NewProc("GetWindowThreadProcessId")
	procMessageBoxW             = modUser32.NewProc("MessageBoxW")
	procShellNotifyIconW        = modShell32.NewProc("Shell_NotifyIconW")
	procShellExecuteW           = modShell32.NewProc("ShellExecuteW")
	procGetModuleHandleW        = modKernel32.NewProc("GetModuleHandleW")
	procCreateMutexW            = modKernel32.NewProc("CreateMutexW")
	procOpenProcess             = modKernel32.NewProc("OpenProcess")
	procQueryFullProcessImgW    = modKernel32.NewProc("QueryFullProcessImageNameW")
	procCloseHandle             = modKernel32.NewProc("CloseHandle")
)

const (
	trayClassName = "KabiProxyTrayWnd"

	wmDestroy    = 0x0002
	wmSetIcon    = 0x0080
	wmEndSession = 0x0016
	wmCommand    = 0x0111
	wmApp        = 0x8000
	wmTray       = wmApp + 1
	wmRefresh    = wmApp + 2
	wmOpenUI     = wmApp + 3
	wmLButtonUp  = 0x0202
	wmRButtonUp  = 0x0205
	wmNull       = 0x0000

	nimAdd    = 0
	nimModify = 1
	nimDelete = 2
	nifMsg    = 0x01
	nifIcon   = 0x02
	nifTip    = 0x04

	imageIcon      = 1
	lrLoadFromFile = 0x0010

	mfString    = 0x0000
	mfGrayed    = 0x0001
	mfSeparator = 0x0800
	mfChecked   = 0x0008
	tpmRightBtn = 0x0002

	idOpen      = 1001
	idStart     = 1002
	idStop      = 1003
	idRestart   = 1004
	idLog       = 1005
	idAutostart = 1006
	idConfig    = 1007
	idExit      = 1008

	errorAlreadyExists = 183
)

type notifyIconDataW struct {
	CbSize           uint32
	HWnd             syscall.Handle
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            syscall.Handle
	SzTip            [128]uint16
}

type wndClassW struct {
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     syscall.Handle
	HIcon         syscall.Handle
	HCursor       syscall.Handle
	HbrBackground syscall.Handle
	LpszMenuName  *uint16
	LpszClassName *uint16
}

type winPoint struct {
	X int32
	Y int32
}

type winMsg struct {
	HWnd     syscall.Handle
	Message  uint32
	WParam   uintptr
	LParam   uintptr
	Time     uint32
	Pt       winPoint
	LPrivate uint32
}

type winRect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type uiWindowRect struct {
	X int32 `json:"x"`
	Y int32 `json:"y"`
	W int32 `json:"w"`
	H int32 `json:"h"`
}

var (
	uiWatchRunning atomic.Bool
	uiThemeDark    atomic.Bool
)

func isWindowsDarkTheme() bool {
	subKey, _ := syscall.UTF16PtrFromString(`Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`)
	var hKey syscall.Handle
	r1, _, _ := procRegOpenKeyExW.Call(hkeyCurrentUser, uintptr(unsafe.Pointer(subKey)), 0, keyRead, uintptr(unsafe.Pointer(&hKey)))
	if r1 != 0 {
		return false
	}
	defer procRegCloseKey.Call(uintptr(hKey))

	valName, _ := syscall.UTF16PtrFromString("AppsUseLightTheme")
	var typ uint32
	var val uint32
	cb := uint32(unsafe.Sizeof(val))
	r1, _, _ = procRegQueryValExW.Call(
		uintptr(hKey),
		uintptr(unsafe.Pointer(valName)),
		0,
		uintptr(unsafe.Pointer(&typ)),
		uintptr(unsafe.Pointer(&val)),
		uintptr(unsafe.Pointer(&cb)),
	)
	if r1 != 0 {
		return false
	}
	return val == 0
}

func applyEdgeTitlebarTheme(hwnd uintptr, dark bool) {
	if hwnd == 0 || procDwmSetWindowAttribute.Find() != nil {
		return
	}
	const (
		dwmwaUseImmersiveDarkMode = 20
		dwmwaCaptionColor         = 35
		dwmwaTextColor            = 36
	)
	var darkFlag int32
	// COLORREF 格式为 0x00BBGGRR，与 ui.html 浅/深色背景严格同色
	caption := uint32(0x00E8F1F5) // #F5F1E8 浅色卡比兽暖米白
	text := uint32(0x00463726)    // #263746
	if dark {
		darkFlag = 1
		caption = 0x00211911 // #111921 深色卡比兽深夜蓝
		text = 0x00F5F0E8    // #E8F0F5
	}
	_, _, _ = procDwmSetWindowAttribute.Call(hwnd, dwmwaUseImmersiveDarkMode, uintptr(unsafe.Pointer(&darkFlag)), unsafe.Sizeof(darkFlag))
	_, _, _ = procDwmSetWindowAttribute.Call(hwnd, dwmwaCaptionColor, uintptr(unsafe.Pointer(&caption)), unsafe.Sizeof(caption))
	_, _, _ = procDwmSetWindowAttribute.Call(hwnd, dwmwaTextColor, uintptr(unsafe.Pointer(&text)), unsafe.Sizeof(text))
}

func uiWindowRectPath() string {
	return filepath.Join(runtimeDir(), "ui_window.json")
}

func loadUIWindowRect() (uiWindowRect, bool) {
	p := uiWindowRectPath()
	raw, err := os.ReadFile(p)
	if err != nil {
		legacy := filepath.Join(os.TempDir(), appName, "ui_window.json")
		if filepath.Clean(legacy) != filepath.Clean(p) {
			if legacyRaw, lerr := os.ReadFile(legacy); lerr == nil {
				_ = os.MkdirAll(filepath.Dir(p), 0o755)
				_ = os.WriteFile(p, legacyRaw, 0o644)
				raw = legacyRaw
				err = nil
			}
		}
	}
	if err != nil {
		return uiWindowRect{}, false
	}
	var r uiWindowRect
	if json.Unmarshal(raw, &r) != nil || r.W < 360 || r.H < 300 || r.W > 8000 || r.H > 8000 {
		return uiWindowRect{}, false
	}
	return r, true
}

func saveUIWindowRect(r uiWindowRect) {
	if r.W < 360 || r.H < 300 || r.W > 8000 || r.H > 8000 {
		return
	}
	_ = os.MkdirAll(runtimeDir(), 0o755)
	if data, err := json.Marshal(r); err == nil {
		_ = os.WriteFile(uiWindowRectPath(), data, 0o644)
	}
}

func readHwndRect(hwnd uintptr) (uiWindowRect, bool) {
	iconic, _, _ := procIsIconic.Call(hwnd)
	if iconic != 0 {
		return uiWindowRect{}, false
	}
	var rc winRect
	ok, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rc)))
	if ok == 0 {
		return uiWindowRect{}, false
	}
	w := rc.Right - rc.Left
	h := rc.Bottom - rc.Top
	if w < 360 || h < 300 {
		return uiWindowRect{}, false
	}
	return uiWindowRect{X: rc.Left, Y: rc.Top, W: w, H: h}, true
}

func isRectOnVirtualScreen(r uiWindowRect) bool {
	vx, _, _ := procGetSystemMetrics.Call(76) // SM_XVIRTUALSCREEN
	vy, _, _ := procGetSystemMetrics.Call(77) // SM_YVIRTUALSCREEN
	vw, _, _ := procGetSystemMetrics.Call(78) // SM_CXVIRTUALSCREEN
	vh, _, _ := procGetSystemMetrics.Call(79) // SM_CYVIRTUALSCREEN
	if vw == 0 || vh == 0 {
		return true
	}
	xMin, yMin := int32(vx), int32(vy)
	xMax, yMax := xMin+int32(vw), yMin+int32(vh)
	return !(r.X < xMin-r.W+80 || r.X > xMax-80 || r.Y < yMin || r.Y > yMax-60)
}

func absDiff32(a, b int32) int32 {
	if a > b {
		return a - b
	}
	return b - a
}

func restoreHwndRect(hwnd uintptr, r uiWindowRect) {
	if cur, ok := readHwndRect(hwnd); ok {
		if absDiff32(cur.X, r.X) <= 12 && absDiff32(cur.Y, r.Y) <= 12 &&
			absDiff32(cur.W, r.W) <= 12 && absDiff32(cur.H, r.H) <= 12 {
			return
		}
	}
	const (
		swpNoMove   = 0x0002
		swpNoZOrder = 0x0004
	)
	flags := uintptr(swpNoZOrder)
	if !isRectOnVirtualScreen(r) {
		flags |= swpNoMove
	}
	_, _, _ = procSetWindowPos.Call(hwnd, 0, uintptr(r.X), uintptr(r.Y), uintptr(r.W), uintptr(r.H), flags)
}

func startUIWindowWatcher() {
	if !uiWatchRunning.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer uiWatchRunning.Store(false)
		titlePtr, _ := syscall.UTF16PtrFromString("KabiProxy 控制面板")
		var last uiWindowRect
		hasLast := false
		for {
			time.Sleep(450 * time.Millisecond)
			hwnd, _, _ := procFindWindowW.Call(0, uintptr(unsafe.Pointer(titlePtr)))
			if hwnd == 0 {
				return
			}
			if cur, ok := readHwndRect(hwnd); ok {
				if !hasLast || cur != last {
					last = cur
					hasLast = true
					saveUIWindowRect(cur)
				}
			}
		}
	}()
}

func setUTF16Tip(dst *[128]uint16, text string) {
	u := syscall.StringToUTF16(text)
	for i := range dst {
		dst[i] = 0
	}
	copy(dst[:len(dst)-1], u)
}

func extractEmbeddedIcons() (string, string) {
	rd := runtimeDir()
	_ = os.MkdirAll(rd, 0o755)
	onPath := filepath.Join(rd, "snorlax_on.ico")
	offPath := filepath.Join(rd, "snorlax_off.ico")
	writeIfNeeded(onPath, icoOnBytes)
	writeIfNeeded(offPath, icoOffBytes)
	return onPath, offPath
}

func writeIfNeeded(path string, data []byte) {
	if st, err := os.Stat(path); err == nil && st.Size() == int64(len(data)) {
		return
	}
	_ = os.WriteFile(path, data, 0o644)
}

func warnIfOtherTrayInstance(hwndExist syscall.Handle, initialTab string) {
	if hwndExist == 0 {
		return
	}
	var pid uint32
	_, _, _ = procGetWindowThreadProcId.Call(uintptr(hwndExist), uintptr(unsafe.Pointer(&pid)))
	if pid != 0 {
		hProc, _, _ := procOpenProcess.Call(0x1000, 0, uintptr(pid))
		if hProc != 0 {
			defer procCloseHandle.Call(hProc)
			buf := make([]uint16, 1024)
			sz := uint32(len(buf))
			r1, _, _ := procQueryFullProcessImgW.Call(hProc, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&sz)))
			if r1 != 0 {
				other := syscall.UTF16ToString(buf[:sz])
				me, _ := os.Executable()
				if other != "" && me != "" && !strings.EqualFold(filepath.Clean(other), filepath.Clean(me)) {
					msg, _ := syscall.UTF16PtrFromString(
						fmt.Sprintf("检测到另一个 KabiProxy 正在运行：\n\n%s\n\n请先在右下角托盘图标上右键 → 退出，\n再运行本程序。", other))
					title, _ := syscall.UTF16PtrFromString("KabiProxy 已在运行")
					_, _, _ = procMessageBoxW.Call(0, uintptr(unsafe.Pointer(msg)), uintptr(unsafe.Pointer(title)), 0x40)
					return
				}
			}
		}
	}
	// 同路径二次启动时（如 --status / --settings），通知已有托盘打开对应界面
	if initialTab == "status" {
		_, _, _ = procPostMessageW.Call(uintptr(hwndExist), wmOpenUI, 0, 0)
	} else if initialTab == "settings" {
		_, _, _ = procPostMessageW.Call(uintptr(hwndExist), wmOpenUI, 1, 0)
	}
}

func applyEdgeWindowIcon(iconSmall, iconBig syscall.Handle) uintptr {
	titlePtr, _ := syscall.UTF16PtrFromString("KabiProxy 控制面板")
	hwnd, _, _ := procFindWindowW.Call(0, uintptr(unsafe.Pointer(titlePtr)))
	if hwnd == 0 {
		return 0
	}
	if iconSmall != 0 {
		_, _, _ = procSendMessageW.Call(hwnd, wmSetIcon, 0, uintptr(iconSmall))
	}
	if iconBig != 0 {
		_, _, _ = procSendMessageW.Call(hwnd, wmSetIcon, 1, uintptr(iconBig))
	}
	applyEdgeTitlebarTheme(hwnd, uiThemeDark.Load())
	return hwnd
}

func openWebUI(ctrl *AppController, baseURL, hash string, iconSmall, iconBig syscall.Handle) {
	titlePtr, _ := syscall.UTF16PtrFromString(uiWindowTitle)
	if hwnd, _, _ := procFindWindowW.Call(0, uintptr(unsafe.Pointer(titlePtr))); hwnd != 0 {
		if hash != "" && ctrl != nil {
			ctrl.RequestTab(hash)
		}
		iconic, _, _ := procIsIconic.Call(hwnd)
		if iconic != 0 {
			_, _, _ = procShowWindow.Call(hwnd, 9) // SW_RESTORE
		} else {
			_, _, _ = procShowWindow.Call(hwnd, 5) // SW_SHOW
		}
		_, _, _ = procSetForegroundWindow.Call(hwnd)
		applyEdgeWindowIcon(iconSmall, iconBig)
		return
	}

	target := baseURL
	if hash != "" {
		target += "#" + hash
	}

	// 优先以独立原生 WebView2 子进程打开控制面板（与后台代理完全隔离，不启动 msedge.exe）
	if exePath, err := os.Executable(); err == nil && exePath != "" {
		childCmd := exec.Command(exePath, buildUIChildArgs(target, uiThemeDark.Load())...)
		if childCmd.Start() == nil {
			done := make(chan error, 1)
			go func() {
				done <- childCmd.Wait()
			}()
			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()
			deadline := time.NewTimer(2500 * time.Millisecond)
			defer deadline.Stop()
			for {
				select {
				case waitErr := <-done:
					// 若 WebView2 初始化失败（例如精简版系统未安装 WebView2 Runtime），则降级到 Edge / 默认浏览器
					if waitErr != nil {
						goto fallbackEdge
					}
					return
				case <-ticker.C:
					if hwnd, _, _ := procFindWindowW.Call(0, uintptr(unsafe.Pointer(titlePtr))); hwnd != 0 {
						return
					}
				case <-deadline.C:
					return
				}
			}
		}
	}

fallbackEdge:
	savedRect, hasSaved := loadUIWindowRect()
	winSizeArg := "--window-size=700,760"
	edgeArgs := []string{
		"--app=" + target,
		"--user-data-dir=" + filepath.Join(runtimeDir(), "edge_app"),
		"--no-first-run",
		"--no-default-browser-check",
	}
	if hasSaved {
		winSizeArg = fmt.Sprintf("--window-size=%d,%d", savedRect.W, savedRect.H)
		if isRectOnVirtualScreen(savedRect) {
			edgeArgs = append(edgeArgs, fmt.Sprintf("--window-position=%d,%d", savedRect.X, savedRect.Y))
		}
	}
	edgeArgs = append(edgeArgs, winSizeArg)

	// 兜底用系统 Edge --app 模式（仅当 WebView2 Runtime 不可用时启用）
	edgeCandidates := []string{
		filepath.Join(os.Getenv("ProgramFiles(x86)"), "Microsoft", "Edge", "Application", "msedge.exe"),
		filepath.Join(os.Getenv("ProgramFiles"), "Microsoft", "Edge", "Application", "msedge.exe"),
		filepath.Join(os.Getenv("LocalAppData"), "Microsoft", "Edge", "Application", "msedge.exe"),
	}
	for _, edge := range edgeCandidates {
		if edge == "" {
			continue
		}
		if _, err := os.Stat(edge); err == nil {
			cmd := exec.Command(edge, edgeArgs...)
			if cmd.Start() == nil {
				for i := 0; i < 120; i++ {
					time.Sleep(25 * time.Millisecond)
					if hwnd := applyEdgeWindowIcon(iconSmall, iconBig); hwnd != 0 {
						if hasSaved {
							restoreHwndRect(hwnd, savedRect)
						}
						time.Sleep(350 * time.Millisecond)
						applyEdgeWindowIcon(iconSmall, iconBig)
						startUIWindowWatcher()
						break
					}
				}
				return
			}
		}
	}

	// 最终兜底使用系统默认浏览器打开
	verb, _ := syscall.UTF16PtrFromString("open")
	urlPtr, _ := syscall.UTF16PtrFromString(target)
	_, _, _ = procShellExecuteW.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(urlPtr)), 0, 0, 1)
}

func openFileWithShell(path string) {
	verb, _ := syscall.UTF16PtrFromString("open")
	pPtr, _ := syscall.UTF16PtrFromString(path)
	_, _, _ = procShellExecuteW.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(pPtr)), 0, 0, 1)
}

func runTrayApp(ctrl *AppController, initialTab string, afterUpdate bool) int {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	mutexName, _ := syscall.UTF16PtrFromString(`Local\KabiProxyTrayMutex`)
	var mutex uintptr
	var alreadyExists bool
	var hwndExist uintptr
	classPtr, _ := syscall.UTF16PtrFromString(trayClassName)

	maxWait := 1
	if afterUpdate {
		maxWait = 120
	}
	for i := 0; i < maxWait; i++ {
		m, _, callErr := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(mutexName)))
		exists := m != 0 && callErr == syscall.Errno(errorAlreadyExists)
		hEx, _, _ := procFindWindowW.Call(uintptr(unsafe.Pointer(classPtr)), 0)
		if !exists && hEx == 0 {
			mutex = m
			alreadyExists = false
			hwndExist = 0
			break
		}
		if i+1 >= maxWait {
			mutex = m
			alreadyExists = exists
			hwndExist = hEx
			break
		}
		if m != 0 {
			_, _, _ = procCloseHandle.Call(m)
		}
		time.Sleep(50 * time.Millisecond)
	}

	if alreadyExists || hwndExist != 0 {
		warnIfOtherTrayInstance(syscall.Handle(hwndExist), initialTab)
		if mutex != 0 {
			_, _, _ = procCloseHandle.Call(mutex)
		}
		return 0
	}
	releaseMutex := func() {
		if mutex != 0 {
			_, _, _ = procCloseHandle.Call(mutex)
			mutex = 0
		}
	}
	defer releaseMutex()

	uiURL, err := ctrl.StartUI()
	if err != nil && ctrl.logger != nil {
		ctrl.logger.Logf("start ui failed: %v", err)
	}
	_ = ctrl.StartProxy()

	onPath, offPath := extractEmbeddedIcons()
	cx, _, _ := procGetSystemMetrics.Call(49) // SM_CXSMICON
	if cx == 0 {
		cx = 16
	}
	cxBig, _, _ := procGetSystemMetrics.Call(11) // SM_CXICON
	if cxBig == 0 {
		cxBig = 32
	}
	loadIconSize := func(p string, sz uintptr) syscall.Handle {
		if p != "" {
			pPtr, _ := syscall.UTF16PtrFromString(p)
			h, _, _ := procLoadImageW.Call(0, uintptr(unsafe.Pointer(pPtr)), imageIcon, sz, sz, lrLoadFromFile)
			if h != 0 {
				return syscall.Handle(h)
			}
		}
		h, _, _ := procLoadIconW.Call(0, 32516)
		return syscall.Handle(h)
	}

	iconOn := loadIconSize(onPath, cx)
	iconOnBig := loadIconSize(onPath, cxBig)
	iconOff := loadIconSize(offPath, cx)
	defer func() {
		if iconOn != 0 {
			_, _, _ = procDestroyIcon.Call(uintptr(iconOn))
		}
		if iconOnBig != 0 {
			_, _, _ = procDestroyIcon.Call(uintptr(iconOnBig))
		}
		if iconOff != 0 {
			_, _, _ = procDestroyIcon.Call(uintptr(iconOff))
		}
	}()

	taskbarStr, _ := syscall.UTF16PtrFromString("TaskbarCreated")
	wmTaskbarCreated, _, _ := procRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(taskbarStr)))

	var (
		stateMu        sync.Mutex
		hwnd           syscall.Handle
		nid            notifyIconDataW
		lastKey        string
		lastOpen       time.Time
		actionMu       sync.Mutex
		restartExePath string
	)

	refreshTray := func() {
		running, port := ctrl.StatusSnapshot()
		key := fmt.Sprintf("%v:%d:%s", running, port, appVersion)

		stateMu.Lock()
		defer stateMu.Unlock()
		if key == lastKey || nid.HWnd == 0 {
			return
		}
		lastKey = key
		if running {
			nid.HIcon = iconOn
			setUTF16Tip(&nid.SzTip, fmt.Sprintf("KabiProxy %s 运行中 · 127.0.0.1:%d", appVersion, port))
		} else {
			nid.HIcon = iconOff
			setUTF16Tip(&nid.SzTip, fmt.Sprintf("KabiProxy %s 未运行 · 右键启动", appVersion))
		}
		_, _, _ = procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
	}

	ctrl.SetOnRequestRestart(func(exePath string) {
		titlePtr, _ := syscall.UTF16PtrFromString("KabiProxy 控制面板")
		if hwndUI, _, _ := procFindWindowW.Call(0, uintptr(unsafe.Pointer(titlePtr))); hwndUI != 0 {
			_, _, _ = procPostMessageW.Call(hwndUI, 0x0010, 0, 0) // WM_CLOSE
		}
		stateMu.Lock()
		restartExePath = exePath
		h := hwnd
		stateMu.Unlock()
		if h != 0 {
			_, _, _ = procPostMessageW.Call(uintptr(h), wmCommand, idExit, 0)
		}
	})

	initDark := isWindowsDarkTheme()
	if snap := ctrl.cfgMgr.Snapshot(); snap.UITheme == "dark" {
		initDark = true
	} else if snap.UITheme == "light" {
		initDark = false
	}
	uiThemeDark.Store(initDark)
	ctrl.SetOnThemeChange(func(dark bool) {
		uiThemeDark.Store(dark)
		titlePtr, _ := syscall.UTF16PtrFromString("KabiProxy 控制面板")
		if hwndUI, _, _ := procFindWindowW.Call(0, uintptr(unsafe.Pointer(titlePtr))); hwndUI != 0 {
			applyEdgeTitlebarTheme(hwndUI, dark)
		}
	})

	ctrl.SetOnStateChange(func() {
		stateMu.Lock()
		h := hwnd
		stateMu.Unlock()
		if h != 0 {
			_, _, _ = procPostMessageW.Call(uintptr(h), wmRefresh, 0, 0)
		}
	})

	openPanel := func(hash string) {
		stateMu.Lock()
		now := time.Now()
		if now.Sub(lastOpen) < 600*time.Millisecond {
			stateMu.Unlock()
			return
		}
		lastOpen = now
		stateMu.Unlock()
		if uiURL != "" {
			go openWebUI(ctrl, uiURL, hash, iconOn, iconOnBig)
		}
	}

	showMenu := func(h syscall.Handle) {
		menu, _, _ := procCreatePopupMenu.Call()
		if menu == 0 {
			return
		}
		defer procDestroyMenu.Call(menu)

		running, port := ctrl.StatusSnapshot()
		statusTxt := fmt.Sprintf("● 未运行    (%s)", appVersion)
		if running {
			statusTxt = fmt.Sprintf("● 运行中    127.0.0.1:%d    (%s)", port, appVersion)
		}
		addItem := func(flags uint32, id uintptr, label string) {
			var ptr uintptr
			if label != "" {
				u16, _ := syscall.UTF16PtrFromString(label)
				ptr = uintptr(unsafe.Pointer(u16))
			}
			_, _, _ = procAppendMenuW.Call(menu, uintptr(flags), id, ptr)
		}

		addItem(mfString|mfGrayed, 0, statusTxt)
		addItem(mfSeparator, 0, "")
		addItem(mfString, idOpen, "打开控制面板")
		addItem(mfSeparator, 0, "")
		addItem(mfString, idStart, "启动代理")
		addItem(mfString, idStop, "停止代理")
		addItem(mfString, idRestart, "重启代理")
		addItem(mfSeparator, 0, "")
		autoFlags := uint32(mfString)
		if IsAutostart() {
			autoFlags |= mfChecked
		}
		addItem(autoFlags, idAutostart, "开机自动启动")
		addItem(mfString, idConfig, "设置…（域名 / 端口）")
		addItem(mfString, idLog, "查看日志")
		addItem(mfSeparator, 0, "")
		addItem(mfString, idExit, "退出（并停止代理）")

		var pt winPoint
		_, _, _ = procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
		_, _, _ = procSetForegroundWindow.Call(uintptr(h))
		_, _, _ = procTrackPopupMenu.Call(menu, tpmRightBtn, uintptr(pt.X), uintptr(pt.Y), 0, uintptr(h), 0)
		_, _, _ = procPostMessageW.Call(uintptr(h), wmNull, 0, 0)
	}

	runAction := func(fn func()) {
		go func() {
			actionMu.Lock()
			defer actionMu.Unlock()
			fn()
		}()
	}

	wndProc := syscall.NewCallback(func(h syscall.Handle, msg uint32, wParam, lParam uintptr) uintptr {
		if wmTaskbarCreated != 0 && uintptr(msg) == wmTaskbarCreated {
			stateMu.Lock()
			if nid.HWnd != 0 {
				_, _, _ = procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
				lastKey = ""
			}
			stateMu.Unlock()
			refreshTray()
			return 0
		}

		switch msg {
		case wmTray:
			low := lParam & 0xFFFF
			if low == wmRButtonUp {
				showMenu(h)
			} else if low == wmLButtonUp {
				openPanel("")
			}
			return 0
		case wmRefresh:
			refreshTray()
			return 0
		case wmOpenUI:
			if wParam == 1 {
				openPanel("settings")
			} else {
				openPanel("")
			}
			return 0
		case wmCommand:
			cmd := wParam & 0xFFFF
			switch cmd {
			case idOpen:
				openPanel("")
			case idConfig:
				openPanel("settings")
			case idStart:
				runAction(func() { _ = ctrl.StartProxy() })
			case idStop:
				runAction(func() { ctrl.StopProxy() })
			case idRestart:
				runAction(func() { _ = ctrl.RestartProxy() })
			case idAutostart:
				SetAutostart(!IsAutostart())
			case idLog:
				lp := ctrl.logger.Init()
				go openFileWithShell(lp)
			case idExit:
				stateMu.Lock()
				if nid.HWnd != 0 {
					_, _, _ = procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
				}
				stateMu.Unlock()
				ctrl.ShutdownAll()
				_, _, _ = procDestroyWindow.Call(uintptr(h))
				return 0
			}
			return 0
		case wmEndSession:
			if wParam != 0 {
				ctrl.ShutdownAll()
			}
			return 0
		case wmDestroy:
			stateMu.Lock()
			if nid.HWnd != 0 {
				_, _, _ = procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
				nid.HWnd = 0
			}
			stateMu.Unlock()
			_, _, _ = procPostQuitMessage.Call(0)
			return 0
		}
		ret, _, _ := procDefWindowProcW.Call(uintptr(h), uintptr(msg), wParam, lParam)
		return ret
	})

	hInst, _, _ := procGetModuleHandleW.Call(0)
	wc := wndClassW{
		LpfnWndProc:   wndProc,
		HInstance:     syscall.Handle(hInst),
		LpszClassName: classPtr,
	}
	_, _, _ = procRegisterClassW.Call(uintptr(unsafe.Pointer(&wc)))

	wndTitle, _ := syscall.UTF16PtrFromString("KabiProxyTray")
	hCreated, _, _ := procCreateWindowExW.Call(
		0, uintptr(unsafe.Pointer(classPtr)), uintptr(unsafe.Pointer(wndTitle)),
		0, 0, 0, 0, 0, 0, 0, hInst, 0,
	)
	if hCreated == 0 {
		ctrl.ShutdownAll()
		return 1
	}

	stateMu.Lock()
	hwnd = syscall.Handle(hCreated)
	nid = notifyIconDataW{
		CbSize:           uint32(unsafe.Sizeof(nid)),
		HWnd:             hwnd,
		UID:              1,
		UFlags:           nifMsg | nifIcon | nifTip,
		UCallbackMessage: wmTray,
		HIcon:            iconOff,
	}
	setUTF16Tip(&nid.SzTip, "KabiProxy 启动中")
	_, _, _ = procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	stateMu.Unlock()

	refreshTray()

	if initialTab == "status" {
		openPanel("")
	} else if initialTab == "settings" {
		openPanel("settings")
	}

	var m winMsg
	for {
		r1, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r1) <= 0 {
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}

	stateMu.Lock()
	nextExe := restartExePath
	stateMu.Unlock()
	if nextExe != "" {
		releaseMutex()
		_ = exec.Command(nextExe, "--after-update", "--status").Start()
	}
	return 0
}
