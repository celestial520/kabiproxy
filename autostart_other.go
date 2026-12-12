//go:build !windows

package main

func IsAutostart() bool {
	return false
}

func SetAutostart(on bool) bool {
	return false
}
