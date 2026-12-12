//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var (
	modAdvapi32        = syscall.NewLazyDLL("advapi32.dll")
	procRegOpenKeyExW  = modAdvapi32.NewProc("RegOpenKeyExW")
	procRegCloseKey    = modAdvapi32.NewProc("RegCloseKey")
	procRegQueryValExW = modAdvapi32.NewProc("RegQueryValueExW")
	procRegSetValExW   = modAdvapi32.NewProc("RegSetValueExW")
	procRegDeleteValW  = modAdvapi32.NewProc("RegDeleteValueW")
)

const (
	hkeyCurrentUser = uintptr(0x80000001)
	keyRead         = 0x20019
	keySetValue     = 0x0002
	regSZ           = 1
)

func autostartValue() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	abs, err := filepath.Abs(exe)
	if err != nil {
		abs = exe
	}
	return fmt.Sprintf(`"%s"`, abs)
}

func regOpenRunKey(access uint32) (syscall.Handle, error) {
	subKey, _ := syscall.UTF16PtrFromString(runRegKey)
	var hKey syscall.Handle
	r1, _, _ := procRegOpenKeyExW.Call(
		hkeyCurrentUser,
		uintptr(unsafe.Pointer(subKey)),
		0,
		uintptr(access),
		uintptr(unsafe.Pointer(&hKey)),
	)
	if r1 != 0 {
		return 0, syscall.Errno(r1)
	}
	return hKey, nil
}

func regQueryString(hKey syscall.Handle, name string) (string, bool) {
	valName, _ := syscall.UTF16PtrFromString(name)
	var typ uint32
	var cbData uint32
	r1, _, _ := procRegQueryValExW.Call(
		uintptr(hKey),
		uintptr(unsafe.Pointer(valName)),
		0,
		uintptr(unsafe.Pointer(&typ)),
		0,
		uintptr(unsafe.Pointer(&cbData)),
	)
	if r1 != 0 || cbData == 0 || cbData > 65536 {
		return "", false
	}
	buf := make([]uint16, cbData/2+1)
	r1, _, _ = procRegQueryValExW.Call(
		uintptr(hKey),
		uintptr(unsafe.Pointer(valName)),
		0,
		uintptr(unsafe.Pointer(&typ)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&cbData)),
	)
	if r1 != 0 {
		return "", false
	}
	return syscall.UTF16ToString(buf), true
}

func IsAutostart() bool {
	hKey, err := regOpenRunKey(keyRead)
	if err != nil {
		return false
	}
	defer procRegCloseKey.Call(uintptr(hKey))

	exe, _ := os.Executable()
	absExe, _ := filepath.Abs(exe)

	if val, ok := regQueryString(hKey, appName); ok {
		cleaned := strings.Trim(strings.TrimSpace(val), `"`)
		if cleaned != "" {
			if absVal, err := filepath.Abs(cleaned); err == nil {
				if strings.EqualFold(absVal, absExe) {
					return true
				}
			}
		}
	}
	if val, ok := regQueryString(hKey, legacyName); ok && strings.TrimSpace(val) != "" {
		return true
	}
	return false
}

func SetAutostart(on bool) bool {
	hKey, err := regOpenRunKey(keySetValue)
	if err != nil {
		return false
	}
	defer procRegCloseKey.Call(uintptr(hKey))

	if on {
		val := autostartValue()
		if val == "" {
			return false
		}
		namePtr, _ := syscall.UTF16PtrFromString(appName)
		valUTF16, _ := syscall.UTF16FromString(val)
		cb := uint32(len(valUTF16) * 2)
		r1, _, _ := procRegSetValExW.Call(
			uintptr(hKey),
			uintptr(unsafe.Pointer(namePtr)),
			0,
			regSZ,
			uintptr(unsafe.Pointer(&valUTF16[0])),
			uintptr(cb),
		)
		if r1 != 0 {
			return false
		}
	} else {
		namePtr, _ := syscall.UTF16PtrFromString(appName)
		_, _, _ = procRegDeleteValW.Call(uintptr(hKey), uintptr(unsafe.Pointer(namePtr)))
	}

	// 顺带清理旧版 VyoProxy 自启项，避免开机拉两个进程
	legacyPtr, _ := syscall.UTF16PtrFromString(legacyName)
	_, _, _ = procRegDeleteValW.Call(uintptr(hKey), uintptr(unsafe.Pointer(legacyPtr)))
	return true
}
