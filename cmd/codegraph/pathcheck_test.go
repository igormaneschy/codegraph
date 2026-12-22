package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPathMismatchWarning(t *testing.T) {
	base := t.TempDir()
	exe := filepath.Join(base, "bin-a", "codegraph")
	other := filepath.Join(base, "bin-b", "codegraph")
	for _, p := range []string{exe, other} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("binary"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(base, "bin-link", "codegraph")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	look := func(target string, err error) func(string) (string, error) {
		return func(string) (string, error) { return target, err }
	}
	if got := pathMismatchWarning(exe, look(link, nil)); got != "" {
		t.Fatalf("symlink to same file warned: %q", got)
	}
	if got := pathMismatchWarning(link, look(exe, nil)); got != "" {
		t.Fatalf("running through symlink to same file warned: %q", got)
	}
	got := pathMismatchWarning(exe, look(other, nil))
	if !strings.Contains(got, "warning:") || !strings.Contains(got, "different file") || !strings.Contains(got, exe) || !strings.Contains(got, other) {
		t.Fatalf("mismatch warning=%q", got)
	}
	if got := pathMismatchWarning(exe, look("", os.ErrNotExist)); got != "" {
		t.Fatalf("missing PATH binary warned: %q", got)
	}
}
