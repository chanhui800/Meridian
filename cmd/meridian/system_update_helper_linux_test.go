//go:build linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestNativeSystemUpdateHelperSecurity(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, systemUpdateHelperName)
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nexit 0\n"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(helper, 0o777); err != nil {
		t.Fatal(err)
	}
	if nativeSystemUpdateHelperSecure(helper) {
		t.Fatal("writable helper reported as trusted")
	}
	link := filepath.Join(dir, "helper-link")
	if err := os.Symlink(helper, link); err != nil {
		t.Fatal(err)
	}
	if nativeSystemUpdateHelperSecure(link) || nativeSystemUpdateHelperSecure(dir) {
		t.Fatal("symlink or directory reported as an executable helper")
	}

	// A distribution-owned executable exercises the trusted path without
	// writing root-owned directories during the test.
	trusted, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no distribution-owned true executable available")
	}
	trusted, err = filepath.EvalSymlinks(trusted)
	if err != nil {
		t.Fatal(err)
	}
	if trusted != "/usr/bin/true" && trusted != "/bin/true" {
		t.Skip("true executable is outside a standard distribution path")
	}
	if !nativeSystemUpdateHelperSecure(trusted) {
		t.Fatal("distribution-owned executable and parents reported as untrusted")
	}
}
