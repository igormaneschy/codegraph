package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// executablePathMismatchWarning warns when PATH resolves `codegraph` to a
// different file than the running executable, catching stale mixed installs.
func executablePathMismatchWarning() string {
	exe, err := os.Executable()
	if err != nil || strings.TrimSpace(exe) == "" {
		return ""
	}
	return pathMismatchWarning(exe, exec.LookPath)
}

func pathMismatchWarning(exe string, lookPath func(string) (string, error)) string {
	if strings.TrimSpace(exe) == "" || lookPath == nil {
		return ""
	}
	pathBin, err := lookPath("codegraph")
	if err != nil || strings.TrimSpace(pathBin) == "" {
		return ""
	}
	exeResolved := resolveExecutablePath(exe)
	pathResolved := resolveExecutablePath(pathBin)
	if sameExecutableFile(exeResolved, pathResolved) {
		return ""
	}
	return fmt.Sprintf("warning: PATH resolves `codegraph` to %s, a different file from the running executable %s; invoke the PATH binary or run `make install` to avoid mixing versions", pathResolved, exeResolved)
}

func resolveExecutablePath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func sameExecutableFile(a, b string) bool {
	if a == b {
		return true
	}
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(ai, bi)
}
