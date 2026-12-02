//go:build !linux

package main

func nativeSystemUpdateHelperSecure(string) bool {
	return false
}
