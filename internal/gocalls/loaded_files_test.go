package gocalls

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

func TestLoadedGoFiles_IncludesGoFilesCompiledVariantsAndSymlinkedRoots(t *testing.T) {
	base := t.TempDir()
	physical := filepath.Join(base, "physical")
	if err := os.MkdirAll(physical, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cgo_orig.go", "main.go", "main_test.go", "tagged.go"} {
		if err := os.WriteFile(filepath.Join(physical, name), []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(physical, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	generated := filepath.Join(base, "gocache", "generated_cgo.go")
	pkgs := []*packages.Package{
		{
			// GoFiles carries the original cgo source; CompiledGoFiles carries
			// the generated cgo file outside the repository.
			GoFiles:         []string{filepath.Join(physical, "cgo_orig.go"), filepath.Join(physical, "tagged.go")},
			CompiledGoFiles: []string{generated, filepath.Join(physical, "main.go")},
		},
		{
			// Test variant lists test files.
			GoFiles:         []string{filepath.Join(physical, "main_test.go")},
			CompiledGoFiles: []string{filepath.Join(physical, "main_test.go")},
		},
	}
	got := loadedGoFiles(pkgs, alias)
	want := []string{"cgo_orig.go", "main.go", "main_test.go", "tagged.go"}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("loadedGoFiles(alias)=%v, want %v", got, want)
	}
	// Reverse direction: physical root with symlinked file paths.
	linkFile := filepath.Join(alias, "main.go")
	pkgs2 := []*packages.Package{{GoFiles: []string{linkFile}}}
	if got := loadedGoFiles(pkgs2, physical); !reflect.DeepEqual(got, []string{"main.go"}) {
		t.Fatalf("loadedGoFiles(symlinked file)=%v", got)
	}
}

func TestResolveWithEnvironmentContext_LoadedFilesBuildTagsAndNestedModule(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.test/coverage\n\ngo 1.26\n")
	write("main.go", "package main\n\nfunc main() { helper() }\nfunc helper() {}\n")
	write("tagged.go", "//go:build ignore\n\npackage main\n\nfunc tagged() {}\n")
	write("main_test.go", "package main\n\nimport \"testing\"\n\nfunc TestHelper(t *testing.T) { helper() }\n")
	write("nested/go.mod", "module example.test/nested\n\ngo 1.26\n")
	write("nested/x.go", "package nested\n\nfunc Nested() {}\n")

	res, err := ResolveWithEnvironmentContext(context.Background(), "proj", root, func(string) bool { return true }, nil)
	if err != nil {
		t.Fatalf("ResolveWithEnvironmentContext: %v", err)
	}
	joined := strings.Join(res.LoadedFiles, ",")
	for _, want := range []string{"main.go", "main_test.go"} {
		found := false
		for _, f := range res.LoadedFiles {
			if f == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("loaded files %s missing %s", joined, want)
		}
	}
	for _, excluded := range []string{"tagged.go", "nested/x.go"} {
		for _, f := range res.LoadedFiles {
			if f == excluded {
				t.Fatalf("loaded files %s unexpectedly include %s", joined, excluded)
			}
		}
	}
}
