package index

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	scippb "github.com/scip-code/scip/bindings/go/scip"

	"github.com/Lordymine/codegraph/internal/graph"
	"github.com/Lordymine/codegraph/internal/scip"
)

func writeCoverageFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func fakeSCIPDocs(t *testing.T, docsByScope map[string][]string) *int {
	t.Helper()
	original := scipRunAndRead
	t.Cleanup(func() { scipRunAndRead = original })
	calls := 0
	scipRunAndRead = func(_ context.Context, dir, _ string, _ *scip.ExecutionEnvironment) (*scippb.Index, scip.RunStats, error) {
		calls++
		scope := "."
		if docs, ok := docsByScope[dir]; ok {
			_ = docs
		}
		// Tests pass scope keys as filepath.Base(dir) for subprojects, or "."
		// for the root scope.
		base := filepath.Base(dir)
		if _, ok := docsByScope[base]; ok {
			scope = base
		}
		idx := &scippb.Index{}
		for _, rel := range docsByScope[scope] {
			idx.Documents = append(idx.Documents, &scippb.Document{RelativePath: rel})
		}
		return idx, scip.RunStats{}, nil
	}
	return &calls
}

func fakeGoLoaded(t *testing.T, loaded []string, err error) {
	t.Helper()
	original := goCallEdges
	t.Cleanup(func() { goCallEdges = original })
	goCallEdges = func(context.Context, string, string, func(string) bool, []string) (goCallResolution, error) {
		if err != nil {
			return goCallResolution{}, err
		}
		return goCallResolution{LoadedFiles: loaded}, nil
	}
}

func assertCoverageEqual(t *testing.T, got, want CallCoverage) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("coverage = %+v, want %+v", got, want)
	}
}

func TestCallCoverage_TSIncludeGapNoopAndPersist(t *testing.T) {
	root := t.TempDir()
	writeCoverageFile(t, root, "tsconfig.json", `{"compilerOptions":{"target":"es2020","module":"commonjs"},"include":["index.ts"]}`)
	writeCoverageFile(t, root, "index.ts", "export function run() { return 1; }\n")
	writeCoverageFile(t, root, "helper.ts", "export function helper() { return 2; }\n")
	writeCoverageFile(t, root, "types.ts", "export type X = string;\n")
	calls := fakeSCIPDocs(t, map[string][]string{".": {"index.ts"}})

	dbPath := filepath.Join(t.TempDir(), "graph.db")
	res, err := RunAtomic(dbPath, root)
	if err != nil {
		t.Fatalf("RunAtomic: %v", err)
	}
	if res.Status != StatusHealthy || res.Reused {
		t.Fatalf("result=%+v, want fresh healthy", res)
	}
	want := CallCoverage{Languages: map[string]LanguageCoverage{
		"ts": {
			Status: CoverageStatusPartial, Resolver: CoverageResolverSCIP,
			Files: 2, UncoveredCount: 1, Uncovered: []string{"helper.ts"},
		},
	}}
	assertCoverageEqual(t, res.Coverage, want)
	if *calls != 1 {
		t.Fatalf("scip invocations=%d, want 1", *calls)
	}
	manifest, err := ReadManifest(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	assertCoverageEqual(t, manifest.Coverage, want)

	// A second run without source changes re-derives the same coverage
	// (ts-runtime-inputs-unobserved intentionally prevents a TS no-op).
	res2, err := RunAtomic(dbPath, root)
	if err != nil {
		t.Fatalf("second RunAtomic: %v", err)
	}
	assertCoverageEqual(t, res2.Coverage, want)
	manifest2, err := ReadManifest(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	assertCoverageEqual(t, manifest2.Coverage, want)
}

func TestCallCoverage_NoopPreservesCoverage(t *testing.T) {
	root := t.TempDir()
	writeCoverageFile(t, root, "a.py", "def hello():\n    return 1\n")
	writeCoverageFile(t, root, "b.rb", "class B\n  def self.run; end\nend\n")
	dbPath := filepath.Join(t.TempDir(), "graph.db")
	first, err := RunAtomic(dbPath, root)
	if err != nil {
		t.Fatal(err)
	}
	if first.Reused {
		t.Fatal("initial index reused")
	}
	want := first.Coverage
	if want.Languages["python"].Status != CoverageStatusNone || want.Languages["ruby"].Status != CoverageStatusPartial {
		t.Fatalf("coverage=%+v", want)
	}
	second, err := RunAtomic(dbPath, root)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Reused {
		t.Fatalf("unchanged Python/Ruby repo did not take no-op: %+v", second)
	}
	assertCoverageEqual(t, second.Coverage, want)
	manifest, err := ReadManifest(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	assertCoverageEqual(t, manifest.Coverage, want)
}

func TestCallCoverage_NoTSConfigAndJSConfigOnly(t *testing.T) {
	t.Run("no-tsconfig", func(t *testing.T) {
		root := t.TempDir()
		writeCoverageFile(t, root, "a.ts", "export function a() { return 1; }\n")
		calls := fakeSCIPDocs(t, nil)
		dbPath := filepath.Join(t.TempDir(), "graph.db")
		res, err := RunAtomic(dbPath, root)
		if err != nil {
			t.Fatal(err)
		}
		want := CallCoverage{Languages: map[string]LanguageCoverage{
			"ts": {Status: CoverageStatusNone, Resolver: CoverageResolverNone, Files: 1, UncoveredCount: 1, Uncovered: []string{"a.ts"}},
		}}
		assertCoverageEqual(t, res.Coverage, want)
		if *calls != 0 {
			t.Fatalf("scip ran without tsconfig: calls=%d", *calls)
		}
	})
	t.Run("jsconfig-only", func(t *testing.T) {
		root := t.TempDir()
		writeCoverageFile(t, root, "jsconfig.json", "{}\n")
		writeCoverageFile(t, root, "a.ts", "export function a() { return 1; }\n")
		calls := fakeSCIPDocs(t, nil)
		dbPath := filepath.Join(t.TempDir(), "graph.db")
		res, err := RunAtomic(dbPath, root)
		if err != nil {
			t.Fatal(err)
		}
		want := CallCoverage{Languages: map[string]LanguageCoverage{
			"ts": {Status: CoverageStatusNone, Resolver: CoverageResolverNone, Files: 1, UncoveredCount: 1, Uncovered: []string{"a.ts"}},
		}}
		assertCoverageEqual(t, res.Coverage, want)
		if *calls != 0 {
			t.Fatalf("scip ran for jsconfig-only repo: calls=%d", *calls)
		}
	})
	t.Run("file-without-callables", func(t *testing.T) {
		root := t.TempDir()
		writeCoverageFile(t, root, "types.ts", "export type X = string;\n")
		dbPath := filepath.Join(t.TempDir(), "graph.db")
		res, err := RunAtomic(dbPath, root)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Coverage.Languages) != 0 {
			t.Fatalf("file without callables counted in coverage: %+v", res.Coverage)
		}
	})
}

func TestCallCoverage_TwoScopesAndIncrementalRebuildMatchesFresh(t *testing.T) {
	root := t.TempDir()
	writeCoverageFile(t, root, "tsconfig.json", `{"compilerOptions":{"target":"es2020","module":"commonjs"},"include":["root.ts"]}`)
	writeCoverageFile(t, root, "root.ts", "export function root() { return 1; }\n")
	writeCoverageFile(t, root, "outside.ts", "export function outside() { return 1; }\n")
	writeCoverageFile(t, root, "app/tsconfig.json", `{"compilerOptions":{"target":"es2020","module":"commonjs"},"include":["index.ts"]}`)
	writeCoverageFile(t, root, "app/index.ts", "export function index() { return 1; }\n")
	writeCoverageFile(t, root, "app/extra.ts", "export function extra() { return 1; }\n")

	docs := map[string][]string{".": {"root.ts"}, "app": {"index.ts"}}
	calls := fakeSCIPDocs(t, docs)
	dbPath := filepath.Join(t.TempDir(), "graph.db")
	res, err := RunAtomic(dbPath, root)
	if err != nil {
		t.Fatal(err)
	}
	want := CallCoverage{Languages: map[string]LanguageCoverage{
		"ts": {
			Status: CoverageStatusPartial, Resolver: CoverageResolverSCIP,
			Files: 4, UncoveredCount: 2, Uncovered: []string{"app/extra.ts", "outside.ts"},
		},
	}}
	assertCoverageEqual(t, res.Coverage, want)
	if *calls != 2 {
		t.Fatalf("scip scopes ran=%d, want 2", *calls)
	}

	compareFresh := func(label string) {
		t.Helper()
		freshDB := filepath.Join(t.TempDir(), "fresh.db")
		fresh, err := RunAtomic(freshDB, root)
		if err != nil {
			t.Fatalf("%s fresh rebuild: %v", label, err)
		}
		inc, err := RunAtomic(dbPath, root)
		if err != nil {
			t.Fatalf("%s incremental rebuild: %v", label, err)
		}
		if inc.Reused {
			t.Fatalf("%s incremental unexpectedly reused", label)
		}
		assertCoverageEqual(t, inc.Coverage, fresh.Coverage)
	}

	// TS runtime inputs stay uncertified, so every TS scope re-runs on an
	// incremental rebuild; coverage must still match a fresh build.
	writeCoverageFile(t, root, "app/new.ts", "export function added() { return 1; }\n")
	docs["app"] = []string{"index.ts", "new.ts"}
	compareFresh("add")

	// Delete it again.
	if err := os.Remove(filepath.Join(root, "app/new.ts")); err != nil {
		t.Fatal(err)
	}
	docs["app"] = []string{"index.ts"}
	compareFresh("delete")

	// Move a file out of the app scope into the root scope.
	if err := os.Remove(filepath.Join(root, "app/extra.ts")); err != nil {
		t.Fatal(err)
	}
	writeCoverageFile(t, root, "extra.ts", "export function moved() { return 1; }\n")
	docs["."] = []string{"root.ts", "extra.ts"}
	compareFresh("move")
}

func TestCallCoverage_DegradedFirstGraphAndPreservedGraph(t *testing.T) {
	t.Run("degraded-first-graph", func(t *testing.T) {
		root := t.TempDir()
		writeCoverageFile(t, root, "tsconfig.json", `{"compilerOptions":{"target":"es2020","module":"commonjs"},"include":["index.ts"]}`)
		writeCoverageFile(t, root, "index.ts", "export function run() { return 1; }\n")
		writeCoverageFile(t, root, "helper.ts", "export function helper() { return 2; }\n")
		original := scipRunAndRead
		t.Cleanup(func() { scipRunAndRead = original })
		scipRunAndRead = func(context.Context, string, string, *scip.ExecutionEnvironment) (*scippb.Index, scip.RunStats, error) {
			return nil, scip.RunStats{}, errors.New("scip unavailable")
		}
		dbPath := filepath.Join(t.TempDir(), "graph.db")
		res, err := RunAtomic(dbPath, root)
		if err != nil {
			t.Fatalf("first degraded index should commit structural data: %v", err)
		}
		if res.Status != StatusDegraded || res.Coverage.Languages["ts"].Status != CoverageStatusPartial {
			t.Fatalf("result=%+v", res)
		}
		got := res.Coverage.Languages["ts"]
		if got.UncoveredCount != 2 || !reflect.DeepEqual(got.Uncovered, []string{"helper.ts", "index.ts"}) {
			t.Fatalf("degraded coverage=%+v, want every callable TS file uncovered", got)
		}
		manifest, err := ReadManifest(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		assertCoverageEqual(t, manifest.Coverage, res.Coverage)
		store, err := graph.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		edges, err := store.CallEdges(ProjectName(root))
		if err != nil {
			t.Fatal(err)
		}
		if len(edges) != 0 {
			t.Fatalf("degraded first graph has CALLS edges: %+v", edges)
		}
	})

	t.Run("preserved-old-graph", func(t *testing.T) {
		root := t.TempDir()
		writeCoverageFile(t, root, "tsconfig.json", `{"compilerOptions":{"target":"es2020","module":"commonjs"},"include":["index.ts"]}`)
		writeCoverageFile(t, root, "index.ts", "export function run() { return 1; }\n")
		writeCoverageFile(t, root, "helper.ts", "export function helper() { return 2; }\n")
		original := scipRunAndRead
		t.Cleanup(func() { scipRunAndRead = original })
		scipRunAndRead = func(context.Context, string, string, *scip.ExecutionEnvironment) (*scippb.Index, scip.RunStats, error) {
			return &scippb.Index{Documents: []*scippb.Document{{RelativePath: "index.ts"}}}, scip.RunStats{}, nil
		}
		dbPath := filepath.Join(t.TempDir(), "graph.db")
		first, err := RunAtomic(dbPath, root)
		if err != nil {
			t.Fatal(err)
		}
		oldCoverage := first.Coverage
		if oldCoverage.Languages["ts"].UncoveredCount != 1 {
			t.Fatalf("initial coverage=%+v", oldCoverage)
		}
		// Force a rebuild, then fail the resolver. The old graph and manifest
		// stay served, so the returned and persisted coverage must remain old.
		writeCoverageFile(t, root, "index.ts", "export function run() { return 42; }\n")
		scipRunAndRead = func(context.Context, string, string, *scip.ExecutionEnvironment) (*scippb.Index, scip.RunStats, error) {
			return nil, scip.RunStats{}, errors.New("scip unavailable")
		}
		res, err := RunAtomic(dbPath, root)
		var failure *ResolverFailure
		if !errors.As(err, &failure) {
			t.Fatalf("err=%v, want ResolverFailure", err)
		}
		assertCoverageEqual(t, res.Coverage, oldCoverage)
		manifest, err := ReadManifest(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		assertCoverageEqual(t, manifest.Coverage, oldCoverage)
	})
}

func TestCallCoverage_GoLoadedSetPythonAndRuby(t *testing.T) {
	root := t.TempDir()
	writeCoverageFile(t, root, "go.mod", "module example.test/cov\ngo 1.26\n")
	writeCoverageFile(t, root, "main.go", "package main\nfunc main() {}\n")
	writeCoverageFile(t, root, "excluded.go", "//go:build ignore\npackage main\nfunc excluded() {}\n")
	writeCoverageFile(t, root, "nested/go.mod", "module example.test/nested\ngo 1.26\n")
	writeCoverageFile(t, root, "nested/x.go", "package nested\nfunc Nested() {}\n")
	writeCoverageFile(t, root, "a.py", "def hello():\n    return 1\n")
	writeCoverageFile(t, root, "b.rb", "class B\n  def self.run; end\nend\n")
	fakeGoLoaded(t, []string{"main.go"}, nil)
	dbPath := filepath.Join(t.TempDir(), "graph.db")
	res, err := RunAtomic(dbPath, root)
	if err != nil {
		t.Fatal(err)
	}
	wantGo := LanguageCoverage{
		Status: CoverageStatusPartial, Resolver: CoverageResolverGo,
		Files: 3, UncoveredCount: 2, Uncovered: []string{"excluded.go", "nested/x.go"},
	}
	if got := res.Coverage.Languages["go"]; !reflect.DeepEqual(got, wantGo) {
		t.Fatalf("go coverage=%+v, want %+v", got, wantGo)
	}
	wantPy := LanguageCoverage{
		Status: CoverageStatusNone, Resolver: CoverageResolverNone,
		Files: 1, UncoveredCount: 1, Uncovered: []string{"a.py"},
	}
	if got := res.Coverage.Languages["python"]; !reflect.DeepEqual(got, wantPy) {
		t.Fatalf("python coverage=%+v, want %+v", got, wantPy)
	}
	wantRuby := LanguageCoverage{Status: CoverageStatusPartial, Resolver: CoverageResolverRuby, Files: 1, UncoveredCount: 0, Uncovered: []string{}}
	if got := res.Coverage.Languages["ruby"]; !reflect.DeepEqual(got, wantRuby) {
		t.Fatalf("ruby coverage=%+v, want %+v", got, wantRuby)
	}
}

func TestComputeCallCoverage_ReusedScopeCarriesPreviousCoverage(t *testing.T) {
	files := []SourceFile{
		{RelPath: "a.ts", Lang: LangTS},
		{RelPath: "app/covered.ts", Lang: LangTS},
		{RelPath: "app/uncovered.ts", Lang: LangTS},
	}
	callable := []string{"a.ts", "app/covered.ts", "app/uncovered.ts"}
	previous := &CallCoverage{Languages: map[string]LanguageCoverage{
		"ts": {Status: CoverageStatusPartial, Resolver: CoverageResolverSCIP, Files: 3, UncoveredCount: 1, Uncovered: []string{"app/uncovered.ts"}},
	}}
	in := coverageInput{
		files: files, callableFiles: callable, tsdirs: []string{"", "app"},
		changed:  map[string]bool{"": true, "app": false},
		scipDocs: []string{"a.ts"}, previous: previous,
	}
	got := computeCallCoverage(in)
	want := CallCoverage{Languages: map[string]LanguageCoverage{
		"ts": {Status: CoverageStatusPartial, Resolver: CoverageResolverSCIP, Files: 3, UncoveredCount: 1, Uncovered: []string{"app/uncovered.ts"}},
	}}
	assertCoverageEqual(t, got, want)

	// Without prior coverage a reused scope must not claim covered files.
	in.previous = nil
	got = computeCallCoverage(in)
	wantTS := want.Languages["ts"]
	wantTS.Uncovered = []string{"app/covered.ts", "app/uncovered.ts"}
	wantTS.UncoveredCount = 2
	want.Languages["ts"] = wantTS
	assertCoverageEqual(t, got, want)

	// When the scope re-runs, its fresh SCIP documents decide coverage.
	in.changed = map[string]bool{"": true, "app": true}
	in.scipDocs = []string{"a.ts", "app/covered.ts"}
	got = computeCallCoverage(in)
	wantTS.Uncovered = []string{"app/uncovered.ts"}
	wantTS.UncoveredCount = 1
	want.Languages["ts"] = wantTS
	assertCoverageEqual(t, got, want)
}

func TestCallCoverage_DegradedFirstGraphIncludesRubyUncovered(t *testing.T) {
	root := t.TempDir()
	writeCoverageFile(t, root, "tsconfig.json", `{"compilerOptions":{"target":"es2020","module":"commonjs"},"include":["index.ts"]}`)
	writeCoverageFile(t, root, "index.ts", "export function run() { return 1; }\n")
	writeCoverageFile(t, root, "lib/gateway.rb", "class Gateway\n  def self.authorize\n  end\nend\n")
	original := scipRunAndRead
	t.Cleanup(func() { scipRunAndRead = original })
	scipRunAndRead = func(context.Context, string, string, *scip.ExecutionEnvironment) (*scippb.Index, scip.RunStats, error) {
		return nil, scip.RunStats{}, errors.New("scip unavailable")
	}
	dbPath := filepath.Join(t.TempDir(), "graph.db")
	res, err := RunAtomic(dbPath, root)
	if err != nil {
		t.Fatalf("degraded first index: %v", err)
	}
	if res.Status != StatusDegraded || !res.Coverage.CallsDiscarded {
		t.Fatalf("result=%+v, want degraded with CallsDiscarded", res)
	}
	ruby := res.Coverage.Languages["ruby"]
	if ruby.Status != CoverageStatusPartial || ruby.UncoveredCount != 1 || !reflect.DeepEqual(ruby.Uncovered, []string{"lib/gateway.rb"}) {
		t.Fatalf("ruby degraded coverage=%+v", ruby)
	}
	excluded := res.Coverage.DeadCodeExcludedFiles()
	if !excluded["lib/gateway.rb"] || !excluded["index.ts"] {
		t.Fatalf("degraded exclusions=%v, want Ruby and TS files", excluded)
	}
	for _, line := range res.Coverage.StatusLines() {
		if !strings.Contains(line, "CALLS discarded in degraded graph") {
			t.Fatalf("status line lacks degraded marker: %q", line)
		}
	}
	manifest, err := ReadManifest(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	assertCoverageEqual(t, manifest.Coverage, res.Coverage)
}

func TestCallCoverage_GoReuseCarriesForwardCoverage(t *testing.T) {
	root := t.TempDir()
	writeCoverageFile(t, root, "go.mod", "module example.test/goreuse\n\ngo 1.26\n")
	writeCoverageFile(t, root, "main.go", "package main\n\nfunc main() {}\nfunc helper() {}\n")
	writeCoverageFile(t, root, "lib.rb", "class Lib\n  def self.run; end\nend\n")
	original := goCallEdges
	t.Cleanup(func() { goCallEdges = original })
	calls := 0
	goCallEdges = func(context.Context, string, string, func(string) bool, []string) (goCallResolution, error) {
		calls++
		return goCallResolution{LoadedFiles: []string{"main.go"}}, nil
	}
	dbPath := filepath.Join(t.TempDir(), "graph.db")
	first, err := RunAtomic(dbPath, root)
	if err != nil {
		t.Fatal(err)
	}
	if first.Coverage.Languages["go"].Status != CoverageStatusComplete || calls != 1 {
		t.Fatalf("initial go coverage=%+v calls=%d", first.Coverage.Languages["go"], calls)
	}
	// Change only Ruby: Go CALLS are reused without invoking the resolver and
	// Go coverage carries forward.
	writeCoverageFile(t, root, "lib.rb", "class Lib\n  def self.run; end\n  def self.stop; end\nend\n")
	second, err := RunAtomic(dbPath, root)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("go resolver invoked %d times, want reuse without invocation (reasons=%v)", calls, second.Metrics.InvalidationReasons)
	}
	reused := false
	for _, sc := range second.Resolver.Scopes {
		if sc.Resolver == "go-vta" && sc.Reused {
			reused = true
		}
	}
	if !reused {
		t.Fatalf("go scope not reused: %+v", second.Resolver.Scopes)
	}
	if got := second.Coverage.Languages["go"]; got.Status != CoverageStatusComplete || got.UncoveredCount != 0 {
		t.Fatalf("reused go coverage=%+v, want complete carried forward", got)
	}
}
