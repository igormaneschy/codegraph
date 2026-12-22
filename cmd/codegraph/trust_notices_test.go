package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Lordymine/codegraph/internal/buildinfo"
	"github.com/Lordymine/codegraph/internal/graph"
	"github.com/Lordymine/codegraph/internal/index"
	"github.com/Lordymine/codegraph/internal/query"
)

func writeTrustFixture(t *testing.T) (root, dbPath string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	root = t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.py"), []byte("def hello():\n    return 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b.rb"), []byte("class B\n  def self.run; end\nend\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var err error
	dbPath, err = storePath(root)
	if err != nil {
		t.Fatal(err)
	}
	return root, dbPath
}

func mutateManifestField(t *testing.T, dbPath, key string, value any) {
	t.Helper()
	data, err := os.ReadFile(index.ManifestPath(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if value == nil {
		delete(raw, key)
	} else {
		raw[key] = value
	}
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(index.ManifestPath(dbPath), out, 0o600); err != nil {
		t.Fatal(err)
	}
}

func sessionStatusFor(t *testing.T, root, dbPath string) string {
	t.Helper()
	store, err := graph.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	project := index.ProjectName(root)
	eng := query.NewEngine(store, project, root)
	sess := newMCPSession(eng, dbPath, root, project, context.Background(), mcpIndexHooks{}, nil)
	t.Cleanup(func() { _ = sess.close() })
	sess.mu.Lock()
	sess.captureServedManifestLocked()
	sess.mu.Unlock()
	return sess.statusText()
}

func TestTrustNotices_IndexStatsChangesStatusAndBuildIdentity(t *testing.T) {
	root, dbPath := writeTrustFixture(t)
	indexOut := captureMetricsOutput(t, func() {
		if err := cmdIndex(root); err != nil {
			t.Fatal(err)
		}
	})
	for _, required := range []string{"coverage python: none", "coverage ruby: partial", "uncovered=1", "sample=a.py"} {
		if !strings.Contains(indexOut, required) {
			t.Fatalf("index output missing %q:\n%s", required, indexOut)
		}
	}

	// Rule mismatch (analysis identity differs) must surface in stats, changes
	// and status, never as a bare no-changes answer.
	mutateManifestField(t, dbPath, "analysis_version", "analysis-different")
	statsOut := captureMetricsOutput(t, func() {
		if err := cmdStats(root); err != nil {
			t.Fatal(err)
		}
	})
	for _, required := range []string{"status=unknown", "differs", "codegraph index"} {
		if !strings.Contains(statsOut, required) {
			t.Fatalf("stats output missing %q:\n%s", required, statsOut)
		}
	}
	if strings.Contains(statsOut, "/Users/") || strings.Contains(statsOut, filepath.Dir(dbPath)) {
		t.Fatalf("stats leaked cache path:\n%s", statsOut)
	}
	changesOut := captureMetricsOutput(t, func() {
		if err := cmdChanges(root); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(changesOut, "no source changes detected, but") || !strings.Contains(changesOut, "differs") {
		t.Fatalf("changes output=%q", changesOut)
	}
	if strings.TrimSpace(changesOut) == "no changes since last index" {
		t.Fatal("changes yielded bare no-changes under mismatched manifest")
	}
	status := sessionStatusFor(t, root, dbPath)
	for _, required := range []string{"manifest=different:", "differs", "build="} {
		if !strings.Contains(status, required) {
			t.Fatalf("status missing %q:\n%s", required, status)
		}
	}
	if !strings.Contains(status, "build="+buildinfo.Read().Version()) {
		t.Fatalf("status missing real build identity:\n%s", status)
	}

	// Malformed and missing manifests must also avoid bare no-changes.
	if err := os.WriteFile(index.ManifestPath(dbPath), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	statsOut = captureMetricsOutput(t, func() {
		if err := cmdStats(root); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(statsOut, "status=unknown") || !strings.Contains(statsOut, "malformed") {
		t.Fatalf("malformed stats=%q", statsOut)
	}
	for _, line := range strings.Split(statsOut, "\n") {
		if strings.TrimSpace(line) == "manifest:" {
			t.Fatalf("stats printed empty manifest notice: %q", statsOut)
		}
	}
	changesOut = captureMetricsOutput(t, func() {
		if err := cmdChanges(root); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(changesOut, "malformed") || strings.Contains(changesOut, "no changes since last index") {
		t.Fatalf("malformed changes=%q", changesOut)
	}
	if err := os.Remove(index.ManifestPath(dbPath)); err != nil {
		t.Fatal(err)
	}
	changesOut = captureMetricsOutput(t, func() {
		if err := cmdChanges(root); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(changesOut, "manifest is missing") || strings.Contains(changesOut, "no changes since last index") {
		t.Fatalf("missing changes=%q", changesOut)
	}
	status = sessionStatusFor(t, root, dbPath)
	if !strings.Contains(status, "manifest=missing:") || !strings.Contains(status, "codegraph index") {
		t.Fatalf("missing status=%q", status)
	}
}

func TestTrustNotices_NoopPreservesCoverageOutput(t *testing.T) {
	root, _ := writeTrustFixture(t)
	first := captureMetricsOutput(t, func() {
		if err := cmdIndex(root); err != nil {
			t.Fatal(err)
		}
	})
	second := captureMetricsOutput(t, func() {
		if err := cmdIndex(root); err != nil {
			t.Fatal(err)
		}
	})
	for _, out := range []string{first, second} {
		if !strings.Contains(out, "coverage python: none") || !strings.Contains(out, "coverage ruby: partial") {
			t.Fatalf("coverage output missing:\n%s", out)
		}
	}
	if !strings.Contains(second, "reused index") {
		t.Fatalf("second index did not reuse:\n%s", second)
	}
}
