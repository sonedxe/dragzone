//go:build darwin

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// universalBinary reports whether the running executable contains both arm64
// and x86_64 slices (a macOS universal build). It is best-effort: if lipo is
// unavailable the answer is simply false.
func universalBinary() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	if resolved, e := filepath.EvalSymlinks(exe); e == nil {
		exe = resolved
	}
	out, err := exec.Command("/usr/bin/lipo", "-archs", exe).Output()
	if err != nil {
		return false
	}
	s := string(out)
	return strings.Contains(s, "arm64") && strings.Contains(s, "x86_64")
}
