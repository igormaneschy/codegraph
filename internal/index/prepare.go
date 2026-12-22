package index

import (
	"context"
	"fmt"

	"github.com/Lordymine/codegraph/internal/graph"
)

// pipelineInput carries incremental state shared by Run and RunAtomic.
type pipelineInput struct {
	project    string
	repository repositoryRoot
	changed    map[string]bool
	files      []SourceFile
	tsdirs     []string
	// repositoryScanned means files, source identity, tsdirs, and manifest were
	// captured by the same validated observation. The pipeline must use this
	// handoff rather than rediscovering the repository after freshness checks.
	repositoryScanned bool
	reuseFrom         *graph.Store // pre-reindex DB; CALLS streamed via insertReusedCallEdgesContext
	manifest          Manifest
	// previousCoverage is the persisted coverage of the same healthy analysis
	// identity, used only to carry forward scopes the incremental pass reused.
	previousCoverage *CallCoverage
	// servedCoverage is the coverage of the graph currently on disk (which stays
	// served if this rebuild fails with ResolverFailure).
	servedCoverage *CallCoverage
	existingGraph  bool
	// graphFreshnessMiss means the old graph could not be trusted as a CALLS
	// snapshot. The production caller must build without reuseFrom, while the
	// live path remains untouched until the new build commits.
	graphFreshnessMiss bool
}

const repositoryObservationRetries = 3

// repositoryObservationHook is a deterministic test seam for changing the
// repository between the first and validating observations. Production leaves
// it nil; an unstable repository fails closed after the bounded retry policy.
var repositoryObservationHook func()

// prepareIndexing detects changes and builds pipelineInput. When the repo is
// unchanged and already indexed, reused is non-nil and input is nil.
func prepareIndexing(store *graph.Store, root string) (input pipelineInput, reused *Result, err error) {
	repository, err := validateRoot(root)
	if err != nil {
		return pipelineInput{}, nil, err
	}
	return prepareIndexingAtRoot(context.Background(), store, repository, true)
}

func prepareIndexingAtRoot(ctx context.Context, store *graph.Store, repository repositoryRoot, strictFreshness bool) (input pipelineInput, reused *Result, err error) {
	ctx = nonNilContext(ctx)
	clock := newPhaseClock(ctx, "observation")
	defer clock.stop()
	if err := ctx.Err(); err != nil {
		return pipelineInput{}, nil, err
	}
	root := repository.path
	project := projectNameAtRoot(root)
	scan, err := scanRepositoryAtRoot(ctx, repository)
	if err != nil {
		return pipelineInput{}, nil, err
	}

	// scanRepositoryContext establishes all repository-side boundaries before
	// interpreting a graph read failure as a freshness miss. Discovery, source
	// reads, manifest inputs, and resolver config errors remain visible rather
	// than being hidden by a rebuild attempt.
	if err := ctx.Err(); err != nil {
		return pipelineInput{}, nil, err
	}
	if store == nil {
		scan, err = validateRepositoryObservation(ctx, repository, scan)
		if err != nil {
			return pipelineInput{}, nil, err
		}
		scan.sourceObservations = nil
		recordIndexDecision(ctx, freshnessDecision{graphUnreadable: true, rubyCurrent: true, pythonCurrent: true, uncertified: scan.manifest.ResolverInputs.NoReuseReasons})
		return pipelineInput{
			project: project, repository: repository, changed: allResolverScopesChanged(scan.tsdirs),
			files: scan.files, tsdirs: scan.tsdirs,
			repositoryScanned: true, manifest: scan.manifest, graphFreshnessMiss: true,
		}, nil, nil
	}

	// A readable SQLite handle is not enough to certify a production no-op.
	// Structural, FTS, endpoint, and JSON validation is the final gate inside
	// freshManifestFor for the strict path. Run is the legacy in-place/test path
	// and keeps its lighter preparation contract for large memory-budget
	// exercises.
	graphFreshnessMiss := false
	existingGraph := false
	var storedHashes map[string]string
	haveStoredHashes := false

	if !graphFreshnessMiss {
		storedHashes, err = store.FileHashes(project)
		if err != nil {
			graphFreshnessMiss = true
			existingGraph = true
		} else {
			haveStoredHashes = true
		}
	}

	rubyAnalysisCurrent := false
	if !graphFreshnessMiss {
		rubyAnalysisCurrent, err = store.RubyAnalysisCurrent(project, rubyAnalysisVersion)
		if err != nil {
			graphFreshnessMiss = true
			existingGraph = true
		}
	}
	pythonAnalysisCurrent := false
	if !graphFreshnessMiss {
		pythonAnalysisCurrent, err = store.PythonAnalysisCurrent(project, pythonAnalysisVersion)
		if err != nil {
			graphFreshnessMiss = true
			existingGraph = true
		}
	}
	if err := ctx.Err(); err != nil {
		return pipelineInput{}, nil, err
	}

	n, e := 0, 0
	if !graphFreshnessMiss {
		n, e, err = store.Stats(project)
		if err != nil {
			graphFreshnessMiss = true
			existingGraph = true
		} else {
			existingGraph = n > 0
		}
	}
	if err := ctx.Err(); err != nil {
		return pipelineInput{}, nil, err
	}

	// This is the final repository observation before the no-op decision or
	// pipeline handoff. It includes source membership/content, resolver scopes,
	// and manifest inputs from one scan and retries only a bounded number of
	// times when the repository changes while it is being observed. Its return is
	// the freshness linearization point; later filesystem mutations are observed
	// by the next run rather than being claimed impossible to race.
	scan, err = validateRepositoryObservation(ctx, repository, scan)
	if err != nil {
		return pipelineInput{}, nil, err
	}
	files, tsdirs, currentManifest := scan.files, scan.tsdirs, scan.manifest
	expectedScopes := expectedResolverScopesAtRoot(repository, files, tsdirs)

	var changes Changes
	if haveStoredHashes {
		changes = changesFromRepositoryScan(scan, storedHashes)
	}
	scan.sourceObservations = nil
	clock.next("freshness")
	var storedManifest Manifest
	var manifestFresh bool
	if !graphFreshnessMiss {
		if strictFreshness {
			storedManifest, manifestFresh = freshManifestFor(store, project, currentManifest)
		} else {
			// Run is the legacy in-place/test entry point. Its callers may deliberately
			// add graph sentinels between runs to verify scope reuse; RunAtomic is the
			// production freshness boundary and always performs the full integrity and
			// logical-digest certification above.
			storedManifest, manifestFresh = manifestFingerprintFor(store, currentManifest)
		}
	}
	if manifestFresh {
		if err := storedManifest.Resolver.ValidateExpected(expectedScopes); err != nil {
			manifestFresh = false
		}
	}
	fresh := !graphFreshnessMiss && !changes.Any() && rubyAnalysisCurrent && pythonAnalysisCurrent && manifestFresh
	recordIndexDecision(ctx, freshnessDecision{
		unchanged: fresh, existingGraph: existingGraph, graphUnreadable: graphFreshnessMiss,
		manifestTrusted: manifestFresh, rubyCurrent: rubyAnalysisCurrent,
		pythonCurrent: pythonAnalysisCurrent,
		changes:       changes, uncertified: currentManifest.ResolverInputs.NoReuseReasons,
	})
	if fresh {
		return pipelineInput{}, &Result{
			Project: project, Files: len(files), Nodes: n, EdgesKept: e,
			Reused: true, Status: storedManifest.Status, Resolver: storedManifest.Resolver,
			Similar: storedManifest.Similar, Coverage: storedManifest.Coverage,
		}, nil
	}

	var changed map[string]bool
	if graphFreshnessMiss || !haveStoredHashes {
		changed = allResolverScopesChanged(tsdirs)
	} else {
		changed, err = changedResolverScopes(ctx, changes, tsdirs)
		if err != nil {
			return pipelineInput{}, nil, err
		}
	}
	if !manifestFresh {
		// A config, dependency, discovery, parser, or resolver identity change
		// invalidates every resolver environment. Reusing a caller from any
		// TypeScript scope would otherwise certify a callee under an old type
		// environment. The explicit marker also prevents an old edge from a
		// removed/renamed scope being remapped into a new root scope.
		changed[allCallScopesMarker] = true
		for _, dir := range tsdirs {
			changed[dir] = true
		}
		changed["go"] = true
		changed["ruby"] = true
	}
	if !rubyAnalysisCurrent {
		// A Ruby analysis-version mismatch is a graph freshness miss, not merely
		// a Ruby resolver scope change. The old graph cannot remain a CALLS
		// snapshot while the structural Ruby analysis is rebuilt.
		changed["ruby"] = true
	}
	var previousCoverage *CallCoverage
	if manifestFresh {
		cov := storedManifest.Coverage
		previousCoverage = &cov
	}
	var servedCoverage *CallCoverage
	if existingGraph {
		if served, readErr := ReadManifest(store.DBPath()); readErr == nil {
			cov := served.Coverage
			servedCoverage = &cov
		}
	}
	return pipelineInput{
		project: project, repository: repository, changed: changed, files: files,
		tsdirs:            tsdirs,
		repositoryScanned: true,
		manifest:          currentManifest, previousCoverage: previousCoverage,
		servedCoverage: servedCoverage, existingGraph: existingGraph,
		graphFreshnessMiss: graphFreshnessMiss || !manifestFresh || !rubyAnalysisCurrent,
	}, nil, nil
}

func validateRepositoryObservation(ctx context.Context, repository repositoryRoot, initial repositoryScan) (repositoryScan, error) {
	previous := initial
	for attempt := 0; attempt < repositoryObservationRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return repositoryScan{}, err
		}
		if repositoryObservationHook != nil {
			repositoryObservationHook()
		}
		current, err := scanRepositoryAtRoot(ctx, repository)
		if err != nil {
			return repositoryScan{}, err
		}
		if sameRepositoryScan(previous, current) {
			return current, nil
		}
		previous = current
	}
	return repositoryScan{}, fmt.Errorf("repository observation unstable after %d validation attempts", repositoryObservationRetries)
}

func allResolverScopesChanged(tsdirs []string) map[string]bool {
	changed := map[string]bool{
		allCallScopesMarker:   true,
		allTSCallScopesMarker: true,
		"go":                  true,
		"ruby":                true,
	}
	for _, dir := range tsdirs {
		changed[dir] = true
	}
	return changed
}

func changesFromRepositoryScan(scan repositoryScan, stored map[string]string) Changes {
	var changes Changes
	seen := make(map[string]bool, len(scan.sourceObservations))
	for _, observation := range scan.sourceObservations {
		seen[observation.path] = true
		if previous, ok := stored[observation.path]; !ok {
			changes.Added = append(changes.Added, observation.path)
		} else if previous != observation.hash {
			changes.Changed = append(changes.Changed, observation.path)
		}
	}
	for path := range stored {
		if !seen[path] {
			changes.Deleted = append(changes.Deleted, path)
		}
	}
	changes.files = scan.files
	return changes
}
