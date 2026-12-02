//go:build linux

package main

import (
	"os"
	"path/filepath"
	"syscall"
)

func nativeSystemUpdateHelperSecure(path string) bool {
	for first := true; ; first = false {
		// #nosec G703 -- path is the installer-configured helper or an ancestor.
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&0o022 != 0 {
			return false
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 {
			return false
		}
		if first {
			if !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
				return false
			}
		} else if !info.IsDir() {
			return false
		}
		parent := filepath.Dir(path)
		if parent == path {
			return true
		}
		path = parent
	}
}
