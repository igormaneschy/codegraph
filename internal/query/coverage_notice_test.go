package query

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Lordymine/codegraph/internal/graph"
	"github.com/Lordymine/codegraph/internal/index"
)

func coverageNode(name, file string, props map[string]any) graph.Node {
	if props == nil {
		props = map[string]any{"is_exported": false}
	}
	return graph.Node{
		Project: "proj", Label: graph.LabelFunction, Name: name,
		QualifiedName: "proj:" + file + "." + name,
		FilePath:      file, StartLine: 1, EndLine: 2, Props: props,
	}
}

func newCoverageEngine(t *testing.T, nodes []graph.Node, cov index.CallCoverage) *Engine {
	t.Helper()
	store, err := graph.Open(filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertNodes(nodes); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(store, "proj", t.TempDir())
	eng.manifest = index.Manifest{Coverage: cov}
	eng.manifestErr = nil
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

func TestNeighborsPage_UnknownTargetVsRealEmpty(t *testing.T) {
	cov := index.CallCoverage{Languages: map[string]index.LanguageCoverage{
		"go": {Status: index.CoverageStatusComplete, Resolver: index.CoverageResolverGo, Files: 1, UncoveredCount: 0, Uncovered: []string{}},
	}}
	eng := newCoverageEngine(t, []graph.Node{
		coverageNode("hub", "a.go", map[string]any{"is_exported": true, "lang": "go"}),
	}, cov)
	for _, tool := range []string{"callers", "callees", "neighbors"} {
		var page RefPage
		var err error
		switch tool {
		case "callers":
			page, err = eng.CallersPage("a.go.hub", 5, "")
		case "callees":
			page, err = eng.CalleesPage("a.go.hub", 5, "")
		case "neighbors":
			page, err = eng.NeighborsPage("a.go.hub", 5, "")
		}
		if err != nil {
			t.Fatalf("%s known empty target errored: %v", tool, err)
		}
		if len(page.Refs) != 0 || page.HasMore || page.Cursor != "-" {
			t.Fatalf("%s known empty page=%+v", tool, page)
		}
		if page.Notice != "" {
			t.Fatalf("%s fully covered page notice=%q", tool, page.Notice)
		}
	}
	for _, tool := range []string{"callers", "callees", "neighbors"} {
		var err error
		switch tool {
		case "callers":
			_, err = eng.CallersPage("a.go.missing", 5, "")
		case "callees":
			_, err = eng.CalleesPage("a.go.missing", 5, "")
		case "neighbors":
			_, err = eng.NeighborsPage("a.go.missing", 5, "")
		}
		if err == nil || !strings.Contains(err.Error(), "not in the graph") || !strings.Contains(err.Error(), "search") {
			t.Fatalf("%s unknown target err=%v, want actionable search guidance", tool, err)
		}
	}
}

func TestNeighborsPage_CoverageNotices(t *testing.T) {
	tsPartial := index.CallCoverage{Languages: map[string]index.LanguageCoverage{
		"ts": {Status: index.CoverageStatusPartial, Resolver: index.CoverageResolverSCIP, Files: 2, UncoveredCount: 1, Uncovered: []string{"src/other.ts"}},
	}}
	eng := newCoverageEngine(t, []graph.Node{
		coverageNode("covered", "src/a.ts", map[string]any{"is_exported": true, "lang": "ts"}),
		coverageNode("uncovered", "src/other.ts", map[string]any{"is_exported": true, "lang": "ts"}),
	}, tsPartial)
	page, err := eng.CallersPage("src/a.ts.covered", 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if page.Notice == "" || !strings.Contains(page.Notice, "partial") || !strings.Contains(page.Notice, "callers may sit in uncovered files") || strings.Contains(page.Notice, "\n") {
		t.Fatalf("callers covered-target notice=%q", page.Notice)
	}
	page, err = eng.CalleesPage("src/a.ts.covered", 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if page.Notice == "" || !strings.Contains(page.Notice, "partial") {
		t.Fatalf("callees partial-language notice=%q", page.Notice)
	}
	page, err = eng.NeighborsPage("src/other.ts.uncovered", 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if page.Notice == "" || !strings.Contains(page.Notice, "target file src/other.ts is uncovered") {
		t.Fatalf("neighbors uncovered-target notice=%q", page.Notice)
	}

	py := newCoverageEngine(t, []graph.Node{
		coverageNode("fn", "lib/a.py", map[string]any{"is_exported": true, "lang": "python"}),
	}, index.CallCoverage{Languages: map[string]index.LanguageCoverage{
		"python": {Status: index.CoverageStatusNone, Resolver: index.CoverageResolverNone, Files: 1, UncoveredCount: 1, Uncovered: []string{"lib/a.py"}},
	}})
	page, err = py.CallersPage("lib/a.py.fn", 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if page.Notice == "" || !strings.Contains(page.Notice, "no CALLS resolver") || !strings.Contains(page.Notice, "not authoritative") {
		t.Fatalf("python notice=%q", page.Notice)
	}

	ruby := newCoverageEngine(t, []graph.Node{
		coverageNode("run", "lib/a.rb", map[string]any{"is_exported": true, "lang": "ruby"}),
	}, index.CallCoverage{Languages: map[string]index.LanguageCoverage{
		"ruby": {Status: index.CoverageStatusPartial, Resolver: index.CoverageResolverRuby, Files: 1, UncoveredCount: 0, Uncovered: []string{}},
	}})
	page, err = ruby.CallersPage("lib/a.rb.run", 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if page.Notice == "" || !strings.Contains(page.Notice, "static ::Const.method subset") {
		t.Fatalf("ruby notice=%q", page.Notice)
	}
}

func TestDeadCodePage_ExcludesUncoveredAndPythonAcrossPages(t *testing.T) {
	var nodes []graph.Node
	for i := 0; i < 6; i++ {
		nodes = append(nodes, coverageNode("deadGo"+string(rune('a'+i)), "a.go", map[string]any{"is_exported": false, "lang": "go"}))
	}
	for i := 0; i < 5; i++ {
		nodes = append(nodes, coverageNode("deadTS"+string(rune('a'+i)), "b.ts", map[string]any{"is_exported": false, "lang": "ts"}))
	}
	for i := 0; i < 3; i++ {
		nodes = append(nodes, coverageNode("deadPy"+string(rune('a'+i)), "p.py", map[string]any{"is_exported": false, "lang": "python"}))
	}
	for i := 0; i < 2; i++ {
		nodes = append(nodes, coverageNode("deadRb"+string(rune('a'+i)), "r.rb", map[string]any{"is_exported": false, "lang": "ruby"}))
	}
	cov := index.CallCoverage{Languages: map[string]index.LanguageCoverage{
		"go":     {Status: index.CoverageStatusComplete, Resolver: index.CoverageResolverGo, Files: 1, UncoveredCount: 0, Uncovered: []string{}},
		"ts":     {Status: index.CoverageStatusPartial, Resolver: index.CoverageResolverSCIP, Files: 1, UncoveredCount: 1, Uncovered: []string{"b.ts"}},
		"python": {Status: index.CoverageStatusNone, Resolver: index.CoverageResolverNone, Files: 1, UncoveredCount: 1, Uncovered: []string{"p.py"}},
		"ruby":   {Status: index.CoverageStatusPartial, Resolver: index.CoverageResolverRuby, Files: 1, UncoveredCount: 0, Uncovered: []string{}},
	}}
	eng := newCoverageEngine(t, nodes, cov)
	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		page, err := eng.DeadCodePage(2, cursor)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		if page.Notice == "" || !strings.Contains(page.Notice, "excluded") || !strings.Contains(page.Notice, "uncovered file") || !strings.Contains(page.Notice, "Ruby") {
			t.Fatalf("dead_code notice=%q", page.Notice)
		}
		for _, r := range page.Refs {
			if seen[r.QualifiedName] {
				t.Fatalf("duplicate %q", r.QualifiedName)
			}
			seen[r.QualifiedName] = true
			if r.File == "b.ts" || r.File == "p.py" {
				t.Fatalf("excluded file leaked into dead_code: %+v", r)
			}
		}
		if !page.HasMore {
			if page.Cursor != "-" {
				t.Fatalf("final cursor=%q", page.Cursor)
			}
			break
		}
		cursor = page.Cursor
		if pages > 20 {
			t.Fatal("dead_code walk did not terminate")
		}
	}
	if len(seen) != 8 || pages != 4 {
		t.Fatalf("seen=%d pages=%d, want 8 refs over 4 pages", len(seen), pages)
	}
	for _, want := range []string{"proj:a.go.deadGoa", "proj:r.rb.deadRba", "proj:r.rb.deadRbb"} {
		if !seen[want] {
			t.Errorf("expected %s in dead_code results", want)
		}
	}
}

func TestQuery_FullyCoveredRepoEmitsNoCoverageNotice(t *testing.T) {
	eng := indexGoClones(t, 3)
	defer eng.Close()
	cov, err := eng.CallCoverage()
	if err != nil {
		t.Fatal(err)
	}
	if cov.Languages["go"].Status != index.CoverageStatusComplete {
		t.Fatalf("go coverage=%+v, want complete", cov)
	}
	page, err := eng.CallersPage("f00.go.clone0", 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if page.Notice != "" {
		t.Fatalf("fully covered callers notice=%q", page.Notice)
	}
	dead, err := eng.DeadCodePage(50, "")
	if err != nil {
		t.Fatal(err)
	}
	if dead.Notice != "" {
		t.Fatalf("fully covered dead_code notice=%q", dead.Notice)
	}
	arch, err := eng.Architecture(5)
	if err != nil {
		t.Fatal(err)
	}
	if arch.CoverageNotice != "" || strings.Contains(RenderArchitecture(arch), "coverage:") {
		t.Fatalf("fully covered architecture coverage notice=%q", arch.CoverageNotice)
	}
}

func TestQuery_DegradedCoverageNoticesAndExcludedDeadCode(t *testing.T) {
	cov := index.CallCoverage{
		CallsDiscarded: true,
		Languages: map[string]index.LanguageCoverage{
			"ts":     {Status: index.CoverageStatusPartial, Resolver: index.CoverageResolverSCIP, Files: 1, UncoveredCount: 1, Uncovered: []string{"a.ts"}},
			"go":     {Status: index.CoverageStatusPartial, Resolver: index.CoverageResolverGo, Files: 1, UncoveredCount: 1, Uncovered: []string{"b.go"}},
			"ruby":   {Status: index.CoverageStatusPartial, Resolver: index.CoverageResolverRuby, Files: 1, UncoveredCount: 1, Uncovered: []string{"c.rb"}},
			"python": {Status: index.CoverageStatusNone, Resolver: index.CoverageResolverNone, Files: 1, UncoveredCount: 1, Uncovered: []string{"d.py"}},
		},
	}
	// Real Ruby definitions are always is_exported=true (ruby.go:46,105,130), so
	// dead_code never lists them in practice; the Ruby node mirrors that. The
	// coverage-level exclusion of Ruby's Uncovered is asserted here and in the
	// index degraded test.
	if !cov.DeadCodeExcludedFiles()["c.rb"] {
		t.Fatal("coverage-level exclusions must include Ruby when CALLS were discarded")
	}
	nodes := []graph.Node{
		coverageNode("tsFn", "a.ts", map[string]any{"is_exported": false, "lang": "ts"}),
		coverageNode("goFn", "b.go", map[string]any{"is_exported": false, "lang": "go"}),
		coverageNode("rbFn", "c.rb", map[string]any{"is_exported": true, "lang": "ruby"}),
		coverageNode("pyFn", "d.py", map[string]any{"is_exported": false, "lang": "python"}),
	}
	eng := newCoverageEngine(t, nodes, cov)
	eng.manifest.Status = index.StatusDegraded
	for _, qn := range []string{"a.ts.tsFn", "b.go.goFn", "c.rb.rbFn", "d.py.pyFn"} {
		page, err := eng.CallersPage(qn, 5, "")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(page.Notice, "CALLS were discarded in a degraded graph") {
			t.Fatalf("callers %s notice=%q, want degraded CALLS wording", qn, page.Notice)
		}
	}
	arch, err := eng.Architecture(5)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(arch.CoverageNotice, "CALLS were discarded in a degraded graph") {
		t.Fatalf("architecture notice=%q", arch.CoverageNotice)
	}
	for _, line := range cov.StatusLines() {
		if !strings.Contains(line, "CALLS discarded in degraded graph") {
			t.Fatalf("status line=%q, want degraded marker", line)
		}
	}
	dead, err := eng.DeadCodePage(50, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(dead.Refs) != 0 {
		t.Fatalf("degraded dead_code leaked excluded definitions: %+v", dead.Refs)
	}
	if !strings.Contains(dead.Notice, "CALLS were discarded in a degraded graph") || !strings.Contains(dead.Notice, "any candidate shown") || strings.Contains(dead.Notice, "remaining candidates") {
		t.Fatalf("degraded dead_code notice=%q", dead.Notice)
	}
}

func TestQuery_DetectChangesUsesCapturedCompatibility(t *testing.T) {
	eng := indexGoClones(t, 1)
	defer eng.Close()
	dbPath := eng.store.DBPath()
	manifest, err := index.ReadManifest(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest.AnalysisVersion = "analysis-different"
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(index.ManifestPath(dbPath), data, 0o600); err != nil {
		t.Fatal(err)
	}
	ch, err := eng.DetectChanges()
	if err != nil {
		t.Fatal(err)
	}
	if ch.ManifestNotice != "" {
		t.Fatalf("DetectChanges re-read disk manifest instead of captured compat: %q", ch.ManifestNotice)
	}
	if err := eng.Reopen(dbPath); err != nil {
		t.Fatal(err)
	}
	ch, err = eng.DetectChanges()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ch.ManifestNotice, "differs") {
		t.Fatalf("reopened DetectChanges notice=%q, want captured different compat", ch.ManifestNotice)
	}
}

func rewriteManifestCoverage(t *testing.T, dbPath string, cov index.CallCoverage) {
	t.Helper()
	manifest, err := index.ReadManifest(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest.Coverage = cov
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(index.ManifestPath(dbPath), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestQuery_ReopenServesMatchingCoverage(t *testing.T) {
	eng := indexGoClones(t, 3)
	defer eng.Close()
	dbPath := eng.store.DBPath()
	page, err := eng.CallersPage("f00.go.clone0", 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if page.Notice != "" {
		t.Fatalf("initial complete coverage notice=%q", page.Notice)
	}
	partial := index.CallCoverage{Languages: map[string]index.LanguageCoverage{
		"go": {Status: index.CoverageStatusPartial, Resolver: index.CoverageResolverGo, Files: 3, UncoveredCount: 1, Uncovered: []string{"f00.go"}},
	}}
	rewriteManifestCoverage(t, dbPath, partial)
	// The open engine keeps serving its captured manifest snapshot.
	page, err = eng.CallersPage("f00.go.clone0", 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if page.Notice != "" {
		t.Fatalf("unreopened engine picked up disk coverage: %q", page.Notice)
	}
	if err := eng.Reopen(dbPath); err != nil {
		t.Fatal(err)
	}
	page, err = eng.CallersPage("f00.go.clone0", 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if page.Notice == "" || !strings.Contains(page.Notice, "target file f00.go is uncovered") {
		t.Fatalf("reopened engine notice=%q", page.Notice)
	}
	arch, err := eng.Architecture(5)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(arch.CoverageNotice, "coverage:") || !strings.Contains(RenderArchitecture(arch), "coverage:") {
		t.Fatalf("architecture coverage notice=%q", arch.CoverageNotice)
	}
}
