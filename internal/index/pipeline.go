package index

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Lordymine/codegraph/internal/graph"
	"github.com/Lordymine/codegraph/internal/memory"
	"github.com/Lordymine/codegraph/internal/scip"
	"github.com/Lordymine/codegraph/internal/similar"
)

// Result summarizes an indexing run.
type Result struct {
	Project       string
	Files         int
	Nodes         int
	EdgesKept     int
	EdgesDropped  int
	Reused        bool // nothing changed since the last index; the pipeline was skipped
	Status        IndexStatus
	Resolver      ResolverReport
	Similar       similar.Coverage // SIMILAR_TO pass coverage (never a CALLS verdict)
	Coverage      CallCoverage     // per-language CALLS analysis coverage
	ScipScopes    int
	ScipPeakRSS   uint64
	ScipHeapCapMB int
	Metrics       RunMetrics
}

// BuildingSuffix is the suffix RunAtomic uses for in-progress index files.
const BuildingSuffix = ".building"

// ErrIndexLocked reports that another indexer already owns the per-database
// replacement lock.
var ErrIndexLocked = errors.New("index already in progress")

// These hooks are deliberately package-local test seams. They let the atomic
// tests hold a build at a deterministic point and fail replacement without
// relying on sleeps or filesystem races.
var (
	pipelinePreflightHook       func()
	pipelineContextHook         func(context.Context) error
	replaceBuiltIndexErr        error
	replaceManifestErr          error
	manifestPostWriteHook       func()
	manifestPostReplaceHook     func()
	beforeBuiltIndexReplaceHook func()
	similarPassOverride         func(context.Context, string, string, []graph.FunctionSpan) ([]graph.Edge, similar.Coverage, error)
)

// Keep the platform replacement hook linked for compatibility with platform
// recovery tests and callers; the live manifest path now uses writeManifestFile
// so the source entry is descriptor-checked before installation.
var _ = replaceManifestPlatform

// Run indexes root into an already-open store (tests/temp dirs). Prefer RunAtomic
// for CLI/MCP so a failed re-index does not wipe the previous graph.
func Run(store *graph.Store, root string) (Result, error) {
	return RunContext(context.Background(), store, root)
}

// RunContext is the cancellable form of Run. Cancellation is checked before
// mutating the target store and between pipeline phases; work already inside a
// parser or resolver is allowed to return before the caller closes the store.
func RunContext(ctx context.Context, store *graph.Store, root string) (Result, error) {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	dbPath := store.DBPath()
	if dbPath == "" {
		return Result{}, fmt.Errorf("run index: store has no database path")
	}
	if err := store.Close(); err != nil {
		return Result{}, fmt.Errorf("close store before atomic index: %w", err)
	}
	result, err := runAtomicContext(ctx, dbPath, root, false)
	if reopenErr := store.Reopen(dbPath); reopenErr != nil {
		if err != nil {
			return result, errors.Join(err, fmt.Errorf("reopen store after index: %w", reopenErr))
		}
		return result, fmt.Errorf("reopen store after index: %w", reopenErr)
	}
	return result, err
}

// RunAtomic builds into dbPath+BuildingSuffix and replaces dbPath only after a
// complete, checkpointed build. A non-blocking per-database lock serializes
// competing indexers, including CLI and MCP callers in the same process or in
// separate processes.
func RunAtomic(dbPath, root string) (res Result, err error) {
	return RunAtomicContext(context.Background(), dbPath, root)
}

// RunAtomicContext is the cancellable production indexing path. Cancellation
// observed before the final replacement linearization point prevents the live
// database rename. Once that point starts, the filesystem commit may complete
// even if cancellation is observed concurrently; the caller still waits for
// the in-process work to return before releasing the index lock.
func RunAtomicContext(ctx context.Context, dbPath, root string) (res Result, err error) {
	return runAtomicContext(ctx, dbPath, root, true)
}

func runAtomicContext(ctx context.Context, dbPath, root string, strictFreshness bool) (res Result, err error) {
	ctx = nonNilContext(ctx)
	started := time.Now()
	metrics := &RunMetrics{Decision: "undecided"}
	ctx = context.WithValue(ctx, runMetricsKey{}, metrics)
	clock := newPhaseClock(ctx, "admission")
	defer func() {
		clock.stop()
		finishRunMetrics(metrics, res, err, started)
		res.Metrics = *metrics
	}()
	if err = ctx.Err(); err != nil {
		return Result{}, err
	}
	repository, err := validateRoot(root)
	if err != nil {
		return Result{}, err
	}
	if err = ctx.Err(); err != nil {
		return Result{}, err
	}
	dbPath, err = normalizeIndexPath(dbPath)
	if err != nil {
		return Result{}, err
	}
	lock, err := acquireIndexLock(dbPath)
	if err != nil {
		return Result{}, err
	}
	defer func() {
		if lockErr := lock.Release(); lockErr != nil {
			err = errors.Join(err, fmt.Errorf("release index lock: %w", lockErr))
		}
	}()

	building := dbPath + BuildingSuffix
	manifestBuilding := manifestBuildingPath(dbPath)
	var main, store *graph.Store
	defer func() {
		clock.next("cleanup")
		if store != nil {
			_ = store.Close()
		}
		if main != nil {
			_ = main.Close()
		}
		if cleanupErr := removeIndexArtifacts(building); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("cleanup failed build: %w", cleanupErr))
		}
		if cleanupErr := removeManifestArtifacts(manifestBuilding); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("cleanup failed manifest: %w", cleanupErr))
		}
	}()

	if err = ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := recoverIndexReplacement(dbPath); err != nil {
		return Result{}, fmt.Errorf("recover interrupted replacement: %w", err)
	}
	if err := removeIndexArtifacts(building); err != nil {
		return Result{}, fmt.Errorf("remove stale build: %w", err)
	}
	if err := removeManifestArtifacts(manifestBuilding); err != nil {
		return Result{}, fmt.Errorf("remove stale manifest build: %w", err)
	}
	if err = ctx.Err(); err != nil {
		return Result{}, err
	}
	liveGraphPresent := false
	if _, statErr := os.Stat(dbPath); statErr == nil || !os.IsNotExist(statErr) {
		liveGraphPresent = true
	}
	var openErr error
	main, openErr = graph.Open(dbPath)
	if openErr != nil {
		// A graph that cannot be opened is a freshness miss, not a repository
		// or resolver failure. The old path is deliberately left in place while
		// the independent .building graph is created.
		main = nil
	}
	clock.stop()
	in, reused, err := prepareIndexingAtRoot(ctx, main, repository, strictFreshness)
	if err != nil {
		return Result{}, err
	}
	if openErr != nil {
		in.existingGraph = liveGraphPresent
		in.graphFreshnessMiss = true
	}
	if reused != nil {
		clock.next("close-unchanged")
		if err := main.Close(); err != nil {
			main = nil
			return Result{}, fmt.Errorf("close unchanged index: %w", err)
		}
		main = nil
		return *reused, nil
	}
	if !in.graphFreshnessMiss {
		in.reuseFrom = main
	}
	// A freshness miss deliberately keeps the live handle out of reuseFrom so
	// runPipelineContext cannot stream old CALLS. Keep the handle open only until
	// the final checkpoint below: an active WAL reader must still be able to veto
	// replacement, while the independent .building graph can proceed.

	if err = ctx.Err(); err != nil {
		return Result{}, err
	}
	clock.next("build-open")
	store, err = graph.Open(building)
	if err != nil {
		return Result{}, err
	}
	clock.stop()
	res, err = runPipelineContext(ctx, store, in)
	if err != nil {
		return res, err
	}
	clock.next("validation")
	if strictFreshness {
		// RunAtomic's replacement gate keeps the exact SQLite/FTS/endpoint
		// validation. Run's benchmark/test path deliberately skips this heavy
		// post-build pass; callers can still invoke Store.ValidateIntegrity
		// directly when they need the full diagnostic.
		if err := validateStoreIntegrity(store); err != nil {
			return res, fmt.Errorf("validate built index: %w", err)
		}
	}
	resManifest := in.manifest
	resManifest.Status = res.Status
	resManifest.Resolver = res.Resolver
	resManifest.Similar = res.Similar
	resManifest.Coverage = res.Coverage
	resManifest.GraphContentDigest, err = store.LogicalGraphDigest(in.project)
	if err != nil {
		return res, fmt.Errorf("digest built index: %w", err)
	}
	if err = ctx.Err(); err != nil {
		return res, err
	}
	clock.next("publication")
	if err := store.Checkpoint(); err != nil {
		return res, fmt.Errorf("checkpoint built index: %w", err)
	}
	if err = ctx.Err(); err != nil {
		return res, err
	}
	if err := store.Close(); err != nil {
		store = nil
		return res, fmt.Errorf("close built index: %w", err)
	}
	store = nil
	resManifest.GraphIdentity, err = graphIdentity(building)
	if err != nil {
		return res, fmt.Errorf("identify built index: %w", err)
	}
	if err := writeManifestFile(manifestBuilding, resManifest); err != nil {
		return res, fmt.Errorf("write index manifest: %w", err)
	}
	if manifestPostWriteHook != nil {
		manifestPostWriteHook()
	}
	if err = ctx.Err(); err != nil {
		return res, err
	}
	if main != nil {
		if err := main.Checkpoint(); err != nil {
			return res, fmt.Errorf("checkpoint existing index: %w", err)
		}
		if err := main.Close(); err != nil {
			main = nil
			return res, fmt.Errorf("close existing index: %w", err)
		}
		main = nil
	}

	if err = ctx.Err(); err != nil {
		return res, err
	}
	// Install the manifest before replacing the live graph. If manifest
	// installation fails, the old graph and its old manifest remain paired. If
	// graph replacement fails after this point, the new manifest intentionally
	// mismatches the preserved old graph, which is fail-closed on the next start.
	// Readers are excluded by the shared/exclusive index lock for this brief
	// two-file commit window.
	if replaceManifestErr != nil {
		return res, fmt.Errorf("commit index manifest: %w", replaceManifestErr)
	}
	// Install the live sidecar through securefile's descriptor-anchored atomic
	// boundary. Do not rename the prebuilt sidecar by path: a substituted
	// *.manifest.building entry could otherwise be moved into the live name.
	if err := writeManifestFile(ManifestPath(dbPath), resManifest); err != nil {
		return res, fmt.Errorf("commit index manifest: %w", err)
	}
	if manifestPostReplaceHook != nil {
		manifestPostReplaceHook()
	}
	if err = ctx.Err(); err != nil {
		return res, err
	}
	if err := commitBuiltIndex(ctx, building, dbPath); err != nil {
		return res, fmt.Errorf("commit index: %w", err)
	}
	return res, nil
}

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// resolverHandoff binds paths, scope decisions, and effective Go environment
// to the same observed snapshot, with explicit resource ownership.
type resolverHandoff struct {
	files         []SourceFile
	tsdirs        []string
	root          string
	verify        func() error
	cleanup       func() error
	changed       map[string]bool
	goEnvironment []string
	tsEnvironment *scip.ExecutionEnvironment
}

// stableResolverHandoff rejects input/environment drift since preparation,
// updates source invalidation, and stages only the observed private snapshot.
func stableResolverHandoff(ctx context.Context, in pipelineInput) (resolverHandoff, error) {
	ctx = nonNilContext(ctx)
	clock := newPhaseClock(ctx, "handoff-observation")
	defer clock.stop()
	if err := ctx.Err(); err != nil {
		return resolverHandoff{}, err
	}
	changed := cloneChangedScopes(in.changed)
	if !resolverHandoffRequired(in) {
		return resolverHandoff{files: in.files, tsdirs: in.tsdirs, root: in.repository.path, changed: changed}, nil
	}
	scan, err := scanRepositoryAtRoot(ctx, in.repository)
	if err != nil {
		return resolverHandoff{}, fmt.Errorf("resolver handoff scan: %w", err)
	}
	if !sameManifestFingerprint(in.manifest, scan.manifest) {
		return resolverHandoff{}, errors.New("repository configuration or resolver inputs changed before handoff")
	}
	if !sameResolverSourceShape(in.files, scan.files) || !sameStringSlice(in.tsdirs, scan.tsdirs) {
		return resolverHandoff{}, errors.New("repository source or resolver scope changed before resolver handoff")
	}
	if err := mergeObservedChangedScopes(ctx, in, scan, changed); err != nil {
		return resolverHandoff{}, err
	}
	clock.next("staging")
	root, verify, cleanup, err := resolverSnapshotForScan(ctx, scan)
	if err != nil {
		return resolverHandoff{}, fmt.Errorf("stage resolver handoff: %w", err)
	}
	return resolverHandoff{files: sourceFilesAtResolverRoot(root, scan.files), tsdirs: scan.tsdirs, root: root,
		verify: verify, cleanup: cleanup, changed: changed, goEnvironment: goEnvironmentForRoot(scan.goEnvironment, in.repository.path, root), tsEnvironment: scan.tsEnvironment}, nil
}

func mergeObservedChangedScopes(ctx context.Context, in pipelineInput, scan repositoryScan, changed map[string]bool) error {
	if in.reuseFrom == nil {
		return nil
	}
	storedHashes, err := in.reuseFrom.FileHashes(in.project)
	if err != nil {
		return fmt.Errorf("read pre-reindex source hashes: %w", err)
	}
	observed, err := changedResolverScopes(ctx, changesFromRepositoryScan(scan, storedHashes), scan.tsdirs)
	if err != nil {
		return err
	}
	for scope, isChanged := range observed {
		if isChanged {
			changed[scope] = true
		}
	}
	return nil
}

func resolverHandoffRequired(in pipelineInput) bool {
	if len(in.tsdirs) > 0 {
		return true
	}
	return hasGo(in.files) && hasGoResolverConfigAtRoot(in.repository.path)
}

func cloneChangedScopes(changed map[string]bool) map[string]bool {
	if len(changed) == 0 {
		return make(map[string]bool)
	}
	out := make(map[string]bool, len(changed))
	for scope, isChanged := range changed {
		out[scope] = isChanged
	}
	return out
}

func sameResolverSourceShape(a, b []SourceFile) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].RelPath != b[i].RelPath || a[i].Lang != b[i].Lang {
			return false
		}
	}
	return true
}

func commitBuiltIndex(ctx context.Context, building, dbPath string) error {
	// Build sidecars must not survive a replacement: SQLite sidecars are named
	// after the destination path and could otherwise be paired with the wrong
	// main database after the rename.
	if err := removeSQLiteSidecars(building); err != nil {
		return fmt.Errorf("remove build sidecars: %w", err)
	}
	if replaceBuiltIndexErr != nil {
		return replaceBuiltIndexErr
	}
	if beforeBuiltIndexReplaceHook != nil {
		beforeBuiltIndexReplaceHook()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Linearization point: once the platform replacement begins, cancellation
	// may race with the rename and the commit is allowed to finish. The check
	// immediately above is the last cancellation gate before substitution.
	return replaceBuiltIndexPlatform(building, dbPath)
}

func runPipelineContext(ctx context.Context, store *graph.Store, in pipelineInput) (result Result, err error) {
	ctx = nonNilContext(ctx)
	clock := newPhaseClock(ctx, "preflight")
	defer clock.stop()
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if pipelineContextHook != nil {
		if err := pipelineContextHook(ctx); err != nil {
			return Result{}, err
		}
	}
	if pipelinePreflightHook != nil {
		pipelinePreflightHook()
	}
	if err := pipelinePreflight(); err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if !in.repositoryScanned {
		return Result{}, errors.New("pipeline requires a validated repository observation")
	}
	clock.stop()
	handoff, err := stableResolverHandoff(ctx, in)
	if err != nil {
		return Result{}, err
	}
	files, tsdirs, resolverRoot := handoff.files, handoff.tsdirs, handoff.root
	verifyResolverRoot, resolverCleanup, changed := handoff.verify, handoff.cleanup, handoff.changed
	if resolverCleanup != nil {
		defer func() {
			clock.next("snapshot-cleanup")
			if cleanupErr := resolverCleanup(); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("cleanup resolver snapshot: %w", cleanupErr))
			}
		}()
	}
	if verifyResolverRoot != nil {
		if verifyErr := verifyResolverRoot(); verifyErr != nil {
			return Result{}, fmt.Errorf("verify resolver snapshot before pipeline: %w", verifyErr)
		}
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	clock.next("definitions")
	if err := store.ReplaceProject(in.project); err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	nodeCount, defEdges, err := indexDefinitionsBatchedContext(ctx, store, in.project, files)
	if err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	k, d, err := store.InsertEdges(defEdges)
	if err != nil {
		return Result{}, fmt.Errorf("insert defines edges: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	edgesKept, edgesDropped := k, d
	clock.next("memory-release")
	memory.Gate()
	clock.next("imports")

	importEdges, err := collectImportsStreamingContext(ctx, in.project, files)
	if err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	k, d, err = store.InsertEdges(importEdges)
	if err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	edgesKept += k
	edgesDropped += d
	clock.next("memory-release")
	memory.Gate()

	clock.next("symbols")
	spans, err := store.FunctionSpans(in.project)
	if err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	enc := scip.BuildEnclosingFromSpans(spans)
	expectedScopes := expectedResolverScopesAtRoot(in.repository, files, tsdirs)

	clock.next("ts-calls")
	scipRep, err := resolveTSCallsWithDirs(ctx, store, in.project, resolverRoot, verifyResolverRoot, tsdirs, enc, changed, handoff.tsEnvironment)
	if err != nil {
		return Result{}, fmt.Errorf("ts calls: %w", err)
	}
	resolverReport := ResolverReport{Scopes: append([]ResolverScopeStatus(nil), scipRep.Scopes...)}
	resolverEdgesKept := scipRep.EdgesKept
	edgesKept += scipRep.EdgesKept
	edgesDropped += scipRep.EdgesDropped
	clock.next("memory-release")
	memory.Gate()
	clock.next("go-calls")

	goEdges, goLoaded, goScope, err := resolveGoCallsAtRoot(ctx, in.project, resolverRoot, verifyResolverRoot, files, enc, changed, handoff.goEnvironment)
	if err != nil {
		return Result{}, fmt.Errorf("go calls: %w", err)
	}
	if goScope.Resolver != "" {
		resolverReport.Scopes = append(resolverReport.Scopes, goScope)
	}
	k, d, err = store.InsertEdges(goEdges)
	if err != nil {
		return Result{}, fmt.Errorf("insert go call edges: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	edgesKept += k
	edgesDropped += d
	resolverEdgesKept += k
	clock.next("memory-release")
	memory.Gate()

	clock.next("ruby-calls")
	// A Ruby scope is either re-resolved here or streamed unchanged below; changed
	// scope gating makes the two paths mutually exclusive.
	rubyEdges, rubyScope, err := resolveRubyCalls(ctx, store, in.project, files, enc, changed)
	if err != nil {
		return Result{}, fmt.Errorf("ruby calls: %w", err)
	}
	if rubyScope.Resolver != "" {
		resolverReport.Scopes = append(resolverReport.Scopes, rubyScope)
	}
	k, d, err = store.InsertEdges(rubyEdges)
	if err != nil {
		return Result{}, fmt.Errorf("insert ruby call edges: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	edgesKept += k
	edgesDropped += d
	resolverEdgesKept += k
	clock.next("memory-release")
	memory.Gate()
	clock.next("coverage")

	callableFiles, err := store.FilesWithCallableDefinitions(in.project)
	if err != nil {
		return Result{}, fmt.Errorf("list callable definitions for coverage: %w", err)
	}
	coverage := computeCallCoverage(coverageInput{
		files: files, callableFiles: callableFiles, tsdirs: tsdirs, changed: changed,
		scipDocs: scipRep.Documents, goScope: goScope, goLoaded: goLoaded,
		previous: in.previousCoverage,
	})
	clock.next("resolver-report")

	if err := resolverReport.ValidateExpected(expectedScopes); err != nil {
		return Result{}, fmt.Errorf("validate resolver report: %w", err)
	}
	if resolverReport.HasFailures() {
		failedResult := Result{
			Project: in.project, Files: len(files), Nodes: nodeCount,
			EdgesKept: edgesKept, EdgesDropped: edgesDropped,
			Status: StatusStale, Resolver: resolverReport, Coverage: coverage,
			ScipScopes: scipRep.ScopesRun, ScipPeakRSS: scipRep.PeakRSS, ScipHeapCapMB: scipRep.HeapCapMB,
		}
		if in.existingGraph {
			// The previous graph remains served unchanged; its own manifest
			// coverage describes what queries will actually see.
			if in.servedCoverage != nil {
				failedResult.Coverage = *in.servedCoverage
			} else {
				failedResult.Coverage = CallCoverage{Languages: map[string]LanguageCoverage{}}
			}
			return failedResult, &ResolverFailure{Report: resolverReport}
		}
		// A first index may commit structural data, but never a partial CALLS
		// set. Successful resolver edges from this attempt are removed as one
		// class, leaving a graph whose degraded status is explicit. Coverage
		// must describe that served graph: with all CALLS discarded, no
		// TS/JS/Go/Ruby file may look covered.
		if err := store.DeleteEdgesByType(in.project, graph.EdgeCalls); err != nil {
			return failedResult, fmt.Errorf("discard partial resolver edges: %w", err)
		}
		edgesKept -= resolverEdgesKept
		coverage = computeCallCoverage(coverageInput{
			files: files, callableFiles: callableFiles, tsdirs: tsdirs, changed: changed,
			scipDocs: nil, goScope: goScope, goLoaded: nil,
			previous: in.previousCoverage, callsDiscarded: true,
		})
	}

	clock.next("call-reuse")
	if in.reuseFrom != nil {
		k, d, err = insertReusedCallEdgesContext(ctx, store, in.reuseFrom, in.project, changed, tsdirs)
		if err != nil {
			return Result{}, fmt.Errorf("insert reused call edges: %w", err)
		}
		edgesKept += k
		edgesDropped += d
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
	}
	clock.next("memory-release")
	memory.Gate()

	clock.next("similarity")
	similarCoverage := similar.Coverage{Status: similar.StatusOmitted}
	if !memory.SkipSimilar() || similarPassOverride != nil {
		if verifyResolverRoot != nil {
			if verifyErr := verifyResolverRoot(); verifyErr != nil {
				return Result{}, fmt.Errorf("verify resolver snapshot before similarity pass: %w", verifyErr)
			}
		}
		similarPass := resolveSimilarFromSpans
		if similarPassOverride != nil {
			similarPass = similarPassOverride
		}
		var simEdges []graph.Edge
		var err error
		simEdges, similarCoverage, err = similarPass(ctx, in.project, resolverRoot, spans)
		if err != nil {
			return Result{}, err
		}
		k, d, err = store.InsertEdges(simEdges)
		if err != nil {
			return Result{}, fmt.Errorf("insert similar edges: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if verifyResolverRoot != nil {
			if verifyErr := verifyResolverRoot(); verifyErr != nil {
				return Result{}, fmt.Errorf("verify resolver snapshot after similarity pass: %w", verifyErr)
			}
		}
		edgesKept += k
		edgesDropped += d
	}
	clock.next("memory-release")
	memory.Gate()
	clock.next("result")

	status := StatusHealthy
	if resolverReport.HasFailures() {
		status = StatusDegraded
	}
	if err := validateResolverStatus(status, resolverReport); err != nil {
		return Result{}, fmt.Errorf("validate resolver status: %w", err)
	}
	// A partial similarity pass never degrades CALLS trust: coverage travels in
	// its own field (manifest + Result) and surfaces on `similar`/status, so a
	// budgeted clone pass is not misrepresented as a resolver failure.
	return Result{
		Project: in.project, Files: len(files), Nodes: nodeCount,
		EdgesKept: edgesKept, EdgesDropped: edgesDropped,
		Status: status, Resolver: resolverReport, Similar: similarCoverage, Coverage: coverage,
		ScipScopes: scipRep.ScopesRun, ScipPeakRSS: scipRep.PeakRSS, ScipHeapCapMB: scipRep.HeapCapMB,
	}, nil
}

// indexDefinitionsBatchedContext extracts definitions with bounded parallelism,
// flushes nodes to SQLite per batch, and returns DEFINES edges to insert in one
// shot (edges are tiny vs nodes — holding them all is cheap; reloading idByQN
// per batch is not).
func indexDefinitionsBatchedContext(ctx context.Context, store *graph.Store, project string, files []SourceFile) (nodes int, defEdges []graph.Edge, err error) {
	ctx = nonNilContext(ctx)
	workers := memory.MaxWorkers()
	batchSize := memory.BatchSize()

	for start := 0; start < len(files); start += batchSize {
		if err := ctx.Err(); err != nil {
			return nodes, defEdges, err
		}
		end := start + batchSize
		if end > len(files) {
			end = len(files)
		}
		batch := files[start:end]

		type out struct {
			nodes []graph.Node
			edges []graph.Edge
			err   error
		}
		results := make([]out, len(batch))
		sem := make(chan struct{}, workers)
		var wg sync.WaitGroup
		for i, f := range batch {
			wg.Add(1)
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				wg.Done()
				wg.Wait()
				return nodes, defEdges, ctx.Err()
			}
			go func(i int, f SourceFile) {
				defer wg.Done()
				defer func() { <-sem }()
				n, e, readErr := ExtractDefinitionsChecked(project, f)
				results[i] = out{nodes: n, edges: e, err: readErr}
			}(i, f)
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return nodes, defEdges, err
		}

		var batchNodes []graph.Node
		var batchEdges []graph.Edge
		for _, r := range results {
			if r.err != nil {
				return nodes, defEdges, r.err
			}
			batchNodes = append(batchNodes, r.nodes...)
			batchEdges = append(batchEdges, r.edges...)
		}
		results = nil
		if err := store.InsertNodes(batchNodes); err != nil {
			return nodes, defEdges, fmt.Errorf("insert nodes: %w", err)
		}
		nodes += len(batchNodes)
		defEdges = append(defEdges, batchEdges...)
		batchNodes, batchEdges = nil, nil
		memory.Gate()
	}
	return nodes, defEdges, nil
}

// ProjectName derives a stable project key from the repo root (matches the
// upstream convention of slugging the absolute path).
func ProjectName(root string) string {
	if canonical, err := CanonicalPath(root); err == nil {
		root = canonical
	} else if absolute, err := filepath.Abs(root); err == nil {
		root = absolute
	}
	return projectNameAtRoot(root)
}

func projectNameAtRoot(root string) string {
	slug := filepath.ToSlash(root)
	repl := func(r rune) rune {
		switch r {
		case '/', ':', '\\', ' ':
			return '-'
		}
		return r
	}
	out := []rune{}
	for _, r := range slug {
		out = append(out, repl(r))
	}
	s := string(out)
	for len(s) > 0 && s[0] == '-' {
		s = s[1:]
	}
	return s
}
