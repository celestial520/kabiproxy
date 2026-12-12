//go:build windows

package main

import (
	"encoding/binary"
	"syscall"
	"unsafe"
)

func regQueryDWORD(hKey syscall.Handle, name string) (uint32, bool) {
	valName, _ := syscall.UTF16PtrFromString(name)
	var typ uint32
	var data [4]byte
	cbData := uint32(4)
	r1, _, _ := procRegQueryValExW.Call(
		uintptr(hKey),
		uintptr(unsafe.Pointer(valName)),
		0,
		uintptr(unsafe.Pointer(&typ)),
		uintptr(unsafe.Pointer(&data[0])),
		uintptr(unsafe.Pointer(&cbData)),
	)
	if r1 != 0 || cbData < 4 {
		return 0, false
	}
	return binary.LittleEndian.Uint32(data[:4]), true
}

func systemProxyURL() string {
	subKey, _ := syscall.UTF16PtrFromString(`Software\Microsoft\Windows\CurrentVersion\Internet Settings`)
	var hKey syscall.Handle
	r1, _, _ := procRegOpenKeyExW.Call(
		hkeyCurrentUser,
		uintptr(unsafe.Pointer(subKey)),
		0,
		uintptr(keyRead),
		uintptr(unsafe.Pointer(&hKey)),
	)
	if r1 != 0 {
		return ""
	}
	defer procRegCloseKey.Call(uintptr(hKey))

	enabled, ok := regQueryDWORD(hKey, "ProxyEnable")
	if !ok || enabled == 0 {
		return ""
	}
	srv, ok := regQueryString(hKey, "ProxyServer")
	if !ok {
		return ""
	}
	return parseProxyServerString(srv)
}
