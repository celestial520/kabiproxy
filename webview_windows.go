//go:build windows

package main

import (
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/jchv/go-webview2/pkg/edge"
	"github.com/jchv/go-webview2/webviewloader"
)

var (
	modOle32 = syscall.NewLazyDLL("ole32.dll")
	modGdi32 = syscall.NewLazyDLL("gdi32.dll")

	procCoInitializeEx            = modOle32.NewProc("CoInitializeEx")
	procCoUninitialize            = modOle32.NewProc("CoUninitialize")
	procCreateSolidBrush          = modGdi32.NewProc("CreateSolidBrush")
	procDeleteObject              = modGdi32.NewProc("DeleteObject")
	procRegisterClassExW          = modUser32.NewProc("RegisterClassExW")
	procUpdateWindow              = modUser32.NewProc("UpdateWindow")
	procSetFocus                  = modUser32.NewProc("SetFocus")
	procIsZoomed                  = modUser32.NewProc("IsZoomed")
	procSystemParametersInfoW     = modUser32.NewProc("SystemParametersInfoW")
	procSetProcessDpiAwarenessCtx = modUser32.NewProc("SetProcessDpiAwarenessContext")
	procSetProcessDPIAware        = modUser32.NewProc("SetProcessDPIAware")
	procGetDpiForSystem           = modUser32.NewProc("GetDpiForSystem")
	procLoadCursorW               = modUser32.NewProc("LoadCursorW")
)

type wndClassExW struct {
	CbSize        uint32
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
	HIconSm       syscall.Handle
}

type minMaxInfo struct {
	PtReserved     winPoint
	PtMaxSize      winPoint
	PtMaxPosition  winPoint
	PtMinTrackSize winPoint
	PtMaxTrackSize winPoint
}

type webviewWindowState struct {
	hwnd     uintptr
	chromium *edge.Chromium
	dpi      int32
	dark     bool
	closed   bool
}

var (
	wvWindowsMu sync.RWMutex
	wvWindows   = map[uintptr]*webviewWindowState{}
)

func getWVWindowState(hwnd uintptr) *webviewWindowState {
	wvWindowsMu.RLock()
	defer wvWindowsMu.RUnlock()
	return wvWindows[hwnd]
}

func setWVWindowState(hwnd uintptr, st *webviewWindowState) {
	wvWindowsMu.Lock()
	defer wvWindowsMu.Unlock()
	if st == nil {
		delete(wvWindows, hwnd)
		return
	}
	wvWindows[hwnd] = st
}

type webviewBridgeMsg struct {
	Type string `json:"type"`
	URL  string `json:"url"`
	Dark bool   `json:"dark"`
}

func enablePerMonitorDPI() {
	if procSetProcessDpiAwarenessCtx.Find() == nil {
		// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = (DPI_AWARENESS_CONTEXT)-4
		if r, _, _ := procSetProcessDpiAwarenessCtx.Call(^uintptr(3)); r != 0 {
			return
		}
	}
	if procSetProcessDPIAware.Find() == nil {
		_, _, _ = procSetProcessDPIAware.Call()
	}
}

func systemDPI() int32 {
	if procGetDpiForSystem.Find() == nil {
		if r, _, _ := procGetDpiForSystem.Call(); r >= 72 && r <= 480 {
			return int32(r)
		}
	}
	return 96
}

func computeInitialUIWindowRect(dpi int32) uiWindowRect {
	var wa winRect
	hasWA := false
	if r, _, _ := procSystemParametersInfoW.Call(0x0030 /* SPI_GETWORKAREA */, 0, uintptr(unsafe.Pointer(&wa)), 0); r != 0 {
		if wa.Right > wa.Left+300 && wa.Bottom > wa.Top+300 {
			hasWA = true
		}
	}

	if saved, ok := loadUIWindowRect(); ok {
		if isRectOnVirtualScreen(saved) {
			return saved
		}
		if hasWA {
			x := wa.Left + ((wa.Right-wa.Left)-saved.W)/2
			y := wa.Top + ((wa.Bottom-wa.Top)-saved.H)/2
			return uiWindowRect{X: x, Y: y, W: saved.W, H: saved.H}
		}
		return saved
	}

	w := (720 * dpi) / 96
	h := (780 * dpi) / 96
	if hasWA {
		maxW := ((wa.Right - wa.Left) * 88) / 100
		maxH := ((wa.Bottom - wa.Top) * 88) / 100
		if w > maxW {
			w = maxW
		}
		if h > maxH {
			h = maxH
		}
		x := wa.Left + ((wa.Right-wa.Left)-w)/2
		y := wa.Top + ((wa.Bottom-wa.Top)-h)/2
		return uiWindowRect{X: x, Y: y, W: w, H: h}
	}
	return uiWindowRect{X: 120, Y: 80, W: w, H: h}
}

func saveWindowRectIfNormal(hwnd uintptr) {
	if hwnd == 0 {
		return
	}
	iconic, _, _ := procIsIconic.Call(hwnd)
	zoomed, _, _ := procIsZoomed.Call(hwnd)
	if iconic != 0 || zoomed != 0 {
		return
	}
	if rect, ok := readHwndRect(hwnd); ok {
		saveUIWindowRect(rect)
	}
}

func webviewBgColor(dark bool) edge.COREWEBVIEW2_COLOR {
	if dark {
		return edge.COREWEBVIEW2_COLOR{A: 255, R: 0x11, G: 0x19, B: 0x21} // #111921
	}
	return edge.COREWEBVIEW2_COLOR{A: 255, R: 0xF5, G: 0xF1, B: 0xE8} // #F5F1E8
}

func webviewWndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	const (
		wmMove          = 0x0003
		wmSize          = 0x0005
		wmActivate      = 0x0006
		wmSetFocus      = 0x0007
		wmClose         = 0x0010
		wmGetMinMaxInfo = 0x0024
		wmNCLButtonDown = 0x00A1
		wmMoving        = 0x0216
		wmExitSizeMove  = 0x0232
		sizeMinimized   = 1
	)

	st := getWVWindowState(hwnd)
	if st != nil {
		switch msg {
		case wmMove, wmMoving:
			if st.chromium != nil {
				_ = st.chromium.NotifyParentWindowPositionChanged()
			}
			return 0
		case wmNCLButtonDown:
			_, _, _ = procSetFocus.Call(hwnd)
			r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
			return r
		case wmSize:
			if wParam != sizeMinimized && st.chromium != nil {
				st.chromium.Resize()
			}
			return 0
		case wmExitSizeMove:
			saveWindowRectIfNormal(hwnd)
			return 0
		case wmActivate:
			if wParam&0xFFFF != 0 && st.chromium != nil {
				st.chromium.Focus()
			}
			return 0
		case wmSetFocus:
			if st.chromium != nil {
				st.chromium.Focus()
			}
			return 0
		case wmGetMinMaxInfo:
			lpmmi := *(**minMaxInfo)(unsafe.Pointer(&lParam))
			lpmmi.PtMinTrackSize.X = (440 * st.dpi) / 96
			lpmmi.PtMinTrackSize.Y = (500 * st.dpi) / 96
			return 0
		case wmClose:
			saveWindowRectIfNormal(hwnd)
			_, _, _ = procDestroyWindow.Call(hwnd)
			return 0
		case wmDestroy:
			st.closed = true
			setWVWindowState(hwnd, nil)
			_, _, _ = procPostQuitMessage.Call(0)
			return 0
		}
	}

	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}

func runUIChildWindow(args []string) int {
	uiURL, dark, ok := parseUIChildArgs(args)
	if !ok {
		return 2
	}

	// Verify WebView2 Runtime is installed before creating/showing any native window.
	ver, err := webviewloader.GetInstalledVersion()
	if err != nil || strings.TrimSpace(ver) == "" {
		return 2
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	enablePerMonitorDPI()
	dpi := systemDPI()

	hrCo, _, _ := procCoInitializeEx.Call(0, 0x2) // COINIT_APARTMENTTHREADED
	if hrCo == 0 || hrCo == 1 {
		defer procCoUninitialize.Call()
	}

	onPath, _ := extractEmbeddedIcons()
	cxSmall, _, _ := procGetSystemMetrics.Call(49) // SM_CXSMICON
	if cxSmall == 0 {
		cxSmall = 16
	}
	cxBig, _, _ := procGetSystemMetrics.Call(11) // SM_CXICON
	if cxBig == 0 {
		cxBig = 32
	}
	loadIconSize := func(sz uintptr) syscall.Handle {
		if onPath != "" {
			pPtr, _ := syscall.UTF16PtrFromString(onPath)
			if h, _, _ := procLoadImageW.Call(0, uintptr(unsafe.Pointer(pPtr)), imageIcon, sz, sz, lrLoadFromFile); h != 0 {
				return syscall.Handle(h)
			}
		}
		h, _, _ := procLoadIconW.Call(0, 32516)
		return syscall.Handle(h)
	}
	iconSmall := loadIconSize(cxSmall)
	iconBig := loadIconSize(cxBig)
	defer func() {
		if iconSmall != 0 {
			_, _, _ = procDestroyIcon.Call(uintptr(iconSmall))
		}
		if iconBig != 0 {
			_, _, _ = procDestroyIcon.Call(uintptr(iconBig))
		}
	}()

	bgColorRef := uintptr(0x00E8F1F5)
	if dark {
		bgColorRef = uintptr(0x00211911)
	}
	bgBrush, _, _ := procCreateSolidBrush.Call(bgColorRef)
	if bgBrush != 0 {
		defer procDeleteObject.Call(bgBrush)
	}

	hInstance, _, _ := procGetModuleHandleW.Call(0)
	cursor, _, _ := procLoadCursorW.Call(0, 32512) // IDC_ARROW
	className, _ := syscall.UTF16PtrFromString("KabiProxyUIWindow")
	titlePtr, _ := syscall.UTF16PtrFromString(uiWindowTitle)

	wc := wndClassExW{
		CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		LpfnWndProc:   syscall.NewCallback(webviewWndProc),
		HInstance:     syscall.Handle(hInstance),
		HIcon:         iconBig,
		HIconSm:       iconSmall,
		HCursor:       syscall.Handle(cursor),
		HbrBackground: syscall.Handle(bgBrush),
		LpszClassName: className,
	}
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	initRect := computeInitialUIWindowRect(dpi)
	const (
		wsOverlappedWindow = 0x00CF0000
		wsExAppWindow      = 0x00040000
	)
	hwnd, _, _ := procCreateWindowExW.Call(
		wsExAppWindow,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(titlePtr)),
		wsOverlappedWindow,
		uintptr(initRect.X),
		uintptr(initRect.Y),
		uintptr(initRect.W),
		uintptr(initRect.H),
		0,
		0,
		hInstance,
		0,
	)
	if hwnd == 0 {
		return 2
	}

	// Apply DWM titlebar dark/light theme before showing window so frame 0 has zero white flash.
	applyEdgeTitlebarTheme(hwnd, dark)

	chromium := edge.NewChromium()
	dataPath := webview2DataDir()
	_ = os.MkdirAll(dataPath, 0o755)
	chromium.DataPath = dataPath

	state := &webviewWindowState{
		hwnd:     hwnd,
		chromium: chromium,
		dpi:      dpi,
		dark:     dark,
	}
	setWVWindowState(hwnd, state)

	chromium.MessageCallback = func(raw string) {
		var msg webviewBridgeMsg
		if json.Unmarshal([]byte(raw), &msg) != nil {
			return
		}
		switch msg.Type {
		case "open_url":
			if strings.HasPrefix(msg.URL, "https://") || strings.HasPrefix(msg.URL, "http://") {
				openFileWithShell(msg.URL)
			}
		case "close":
			_, _, _ = procPostMessageW.Call(hwnd, 0x0010 /* WM_CLOSE */, 0, 0)
		case "theme":
			state.dark = msg.Dark
			applyEdgeTitlebarTheme(hwnd, msg.Dark)
			if ctrl := chromium.GetController(); ctrl != nil {
				if c2 := ctrl.GetICoreWebView2Controller2(); c2 != nil {
					_ = c2.PutDefaultBackgroundColor(webviewBgColor(msg.Dark))
				}
			}
		}
	}

	_, _, _ = procShowWindow.Call(hwnd, 5) // SW_SHOW
	_, _, _ = procUpdateWindow.Call(hwnd)

	if !chromium.Embed(hwnd) {
		setWVWindowState(hwnd, nil)
		_, _, _ = procDestroyWindow.Call(hwnd)
		return 2
	}
	if state.closed || chromium.GetController() == nil {
		return 0
	}

	if ctrl := chromium.GetController(); ctrl != nil {
		if c2 := ctrl.GetICoreWebView2Controller2(); c2 != nil {
			_ = c2.PutDefaultBackgroundColor(webviewBgColor(dark))
		}
	}

	if settings, err := chromium.GetSettings(); err == nil && settings != nil {
		_ = settings.PutAreDevToolsEnabled(false)
		_ = settings.PutAreDefaultContextMenusEnabled(false)
		_ = settings.PutIsStatusBarEnabled(false)
		_ = settings.PutIsZoomControlEnabled(false)
		_ = settings.PutAreBrowserAcceleratorKeysEnabled(false)
		_ = settings.PutIsPinchZoomEnabled(false)
		_ = settings.PutIsSwipeNavigationEnabled(false)
	}

	chromium.Init(`(function(){
  if (window.__kabiWVInit) return;
  window.__kabiWVInit = true;
  window.addEventListener('click', function(e) {
    var a = e.target && e.target.closest ? e.target.closest('a[href]') : null;
    if (!a) return;
    var href = a.href || '';
    if (/^https?:\/\//i.test(href) && (a.target === '_blank' || !href.startsWith(location.origin))) {
      e.preventDefault();
      if (window.external && window.external.invoke) {
        window.external.invoke(JSON.stringify({type: 'open_url', url: href}));
      }
    }
  }, true);
  window.close = function() {
    if (window.external && window.external.invoke) {
      window.external.invoke(JSON.stringify({type: 'close'}));
    }
  };
})();`)

	chromium.Resize()
	chromium.Navigate(uiURL)
	chromium.Focus()

	var msg winMsg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
	return 0
}
