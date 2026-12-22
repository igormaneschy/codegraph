# codegraph — architecture (our Go design)

A small, token-efficient code knowledge graph for AI agents. Inspired by
DeusData/codebase-memory-mcp (see `UPSTREAM.md`), but deliberately scoped down to
**our stack** (TypeScript/JS + Go + NestJS) and a maintainable Go codebase.

## Current operating scope

This fork is currently a personal tool used exclusively on macOS. Priorities are
controlled by [PERSONAL_MACOS_SCOPE.md](PERSONAL_MACOS_SCOPE.md): daily workflow
correctness and measured owner workloads, not platform breadth or exhaustive
external-input certification. This changes prioritization, not resolver design,
input trust, integrity or publication. Uncertified inputs still block reuse.
Existing Linux CI remains regression automation; Windows stays unsupported and
outside current milestones. No runtime/analysis/input version changes follow from
this decision.

## Design principles

1. **The storage is trivial; the value is in the edges.** Two tables (`nodes`,
   `edges`) + FTS5 — same as upstream. We do not over-invest here.
2. **Token-efficiency by construction.** Every query returns a *compact ref*
   (`name + qualified_name + label + file + line`), **never source code**. The
   agent calls `snippet` only when it must read code. That selectivity is the
   entire point — it's where the 10× token saving comes from.
3. **Borrow the type checker, don't rebuild it.** Upstream re-implemented type
   resolution in C ("Hybrid LSP") across 9 languages — months of work. Our key
   bet: **delegate call resolution to the language's own batch indexer** —
   `scip-typescript` for TS/JS, `go/packages` + `go/callgraph` for Go (the libs
   gopls itself calls), read in-process. Same type-checker accuracy as interactive
   LSP but in one pass, with no long-lived server to babysit — and we skip the
   hardest part of the port.
4. **Honest precision.** Unresolved edges are dropped (endpoints must exist in
   the graph), so we never fabricate a call edge. Better a missing edge than a
   wrong one.
5. **Small dependency surface.** Pure-Go SQLite (`modernc.org/sqlite`), stdlib MCP
   server. The heavy deps are tree-sitter (cgo — the binary needs `CGO_ENABLED=1` +
   gcc) for M1 and the SCIP bindings + `go/packages` for M2; scip-typescript is a
   build-time tool (Node), not linked into the binary.

## Storage (internal/graph)

Mirrors upstream exactly so a future `.db` is shape-compatible:

```sql
nodes(id, project, label, name, qualified_name, file_path,
      start_line, end_line, properties JSON, UNIQUE(project, qualified_name))
edges(id, project, source_id, target_id, type, properties JSON,
      UNIQUE(source_id, target_id, type))
nodes_fts  -- FTS5(name, qualified_name, label, file_path) → BM25
-- indexes on edges(source, target, type, +composite) and nodes(label, name, file)
```

`Store` (internal/graph/store.go) is the only thing that touches SQL:
`InsertNodes` (keeps FTS in sync; only inserts postings after `RowsAffected`
confirms a new node, never using a retained rowid from an ignored duplicate),
`InsertEdges` (validates a single non-empty project and non-empty endpoint QNs
for the whole batch before any writes, resolves QN→id via a
Store-scoped phase map, drops unresolved), `Search` (BM25), `Neighbors` (in/out/both, the basis for
callers/callees), `Snippet` (reads file lines), `Stats`, `FileHashes`,
`ForEachCallEdge` (streaming CALLS for incremental reuse), `ReplaceProject`,
`DBPath`, `Reopen`, `Checkpoint` (finalizes WAL before an atomic file
replacement), `ValidateIntegrity` (exact SQLite/FTS/properties/endpoint
validation), `LogicalGraphDigest` (deterministic content digest), and
`BeginReadSnapshot`/`EndReadSnapshot` (pin a WAL read transaction — used by tests
to prove a live reader vetoes `RunAtomic`'s replacement while holding the WAL).
Node identity remains `UNIQUE(project, qualified_name)`: repeated declarations
keep the first stored node, without adding duplicate FTS postings. This prevents
storage corruption but does not model every legal overload, Go `init`, or Ruby
reopening as a separate declaration; richer declaration identity is separate work.
Every SQLite connection enables foreign-key enforcement through the driver's
per-connection URI pragma, including connections created after `Reopen`.
Two bounded-memory rules (P5): dead-code candidates stream in batches
(`DeadCodeCandidates` + query-side filtering — memory ∝ batch, never total),
and the QN→id map is built once per node-stable phase and invalidated
explicitly by `InsertNodes`/`ReplaceProject`/`Reopen`/`Close` (never global,
never stale: all node writes go through those methods).

## Indexing pipeline (internal/index)

One atomic core (`runAtomicContext`) backs both entry points:

- **`RunAtomicContext(dbPath, root)`** — the CLI/MCP **strict production path**
  (`RunAtomic` is its non-cancellable form). Builds into `dbPath+.building` plus a
  sidecar manifest at `dbPath+.manifest.json` (written via tmp+fsync+rename), and
  installs both only after exact validation, WAL checkpoint, and a two-file commit.
  The live graph is never erased: a failure before the commit preserves the previous
  graph+manifest pair, while a failure or cancellation after the manifest-first
  install can leave the new manifest next to the old graph — an identity mismatch
  that forces a rebuild on the next run (fail-closed). Cleanup of `.building` /
  `.manifest.building` is attempted even on failure; cleanup errors are reported
  and any leftovers are reconciled at the next start. A non-blocking per-database
  lock (`dbPath+.lock`; shared for readers, exclusive for the writer) serializes
  competing indexers — CLI vs MCP, same process or separate — and excludes readers
  for the brief two-file commit window.
- **`Run(store, root)`** — tests and direct store use. Closes the caller's store,
  runs the same atomic core with **strict freshness disabled** (lighter no-op gate,
  no post-build integrity pass), then reopens the store. It is not the production
  certification path: production no-ops are certified only by `RunAtomic`'s strict
  manifest+integrity gate.

```
prepareIndexingAtRoot(store, repositoryRoot, strict)
  scanRepositoryContext         one candidate-aware walk feeding discovery, resolver
                                scopes, and manifest inputs from a single observation;
                                soft-ignored dirs stay traversable so a config below
                                an ignored dir is still fingerprinted; tsconfig
                                extends/references are expanded (missing/circular/
                                escaping → error)
  validateRepositoryObservation re-scan until two consecutive scans agree (bounded
                                retries); an unstable repository fails closed
  no-op gate (strict)           freshManifestFor: healthy manifest, analysis/input identity matches,
                                graph file identity (native: dev/ino on Unix, file
                                indices on Windows, metadata fallback) matches,
                                logical graph digest matches, and
                                Store.ValidateIntegrity passes — the exact validator
                                is the LAST operation before a no-op is certified;
                                any miss → full rebuild
  changed scopes                per-scope CALLS reuse decision; a manifest/identity
                                mismatch invalidates ALL scopes (no old-edge reuse)
  reuseFrom = main              only when the live graph is a trusted snapshot; a
                                freshness miss keeps the live handle out of reuseFrom
                                (build from scratch; old graph untouched)
runPipelineContext(store, in)
  ReplaceProject                wipe project nodes/edges/FTS on the .building store
  → indexDefinitionsBatched     tree-sitter defs in bounded batches (memory.MaxWorkers)
  → collectImportsStreaming     IMPORTS edges flushed per file (TS/JS, Ruby, Python)
  → resolveTSCalls              scip-typescript for changed tsconfig scopes
  → resolveGoCalls              go/packages + VTA for the changed Go scope
  → resolveRubyCalls            ruby-static literal subset for the changed Ruby scope
  → resolver report             ValidateExpected — the report must cover exactly the
                                expected scopes; HasFailures → ResolverFailure
                                (existing graph preserved, status stale) or an
                                explicit degraded structural-only first graph
  → insertReusedCallEdges       unchanged scopes' CALLS from reuseFrom, in batches
  → resolveSimilarFromSpans     SIMILAR_TO from function spans (skipped on low-RAM)
  memory.Gate()                 between every heavy phase — returns freed pages to the OS
post-build (strict path only)
  validateStoreIntegrity        exact validator on the built store
  LogicalGraphDigest            deterministic content digest (no rowids/inode/WAL)
  Checkpoint + Close            WAL finalized before the file is installed
  graphIdentity + writeManifestFile    sidecar via tmp + fsync + rename
  two-file commit               main Checkpoint/Close → manifest replace FIRST →
                                commitBuiltIndex (SQLite sidecars removed, platform
                                replace = the cancellation linearization point)
  cleanup (defer)               remove .building/.manifest.building; release lock
```

### Opt-in reproducible production matrix

`bench-sample` accepts bounded strict JSON on stdin and emits a structured sample
on stdout. It measures `RunAtomicContext` in a fresh worker (wall time, Go heap
allocation deltas, OS self-RSS high-water), then checks integrity and complete
query walks against store enumeration. Index clocks exclude those checks.
`eval/perf-matrix.js` admits pinned exclusive disposable roots, prepares five
independent scenarios, checks independent source-probe CALLS and logical equality
with a fresh production rebuild, restores edits before cleanup, and atomically
publishes raw repetitions/nearest-rank summaries only for a complete successful
matrix. Cancellation waits for worker close; lost edit replies do not disarm
restoration. SIGKILL/concurrent writers need manual recovery. Self RSS excludes
children; sampled SCIP tree RSS is separate and unavailable on macOS. This is
benchmark-only observability, not input certification, an atomic shared-tree
editor, a new graph identity or a change to the existing `bench` contract.
See BENCH_MATRIX.md and VALIDATION_BENCH_MATRIX.md for scope and evidence.

### Per-run roots and work diagnostics (P5/P7)

`repositoryRoot` carries the validated physical root spelling through atomic
preparation, validating reobservations, config-reference expansion and resolver
handoff. It is an identity value, **not a filesystem authorization cache**:
reads still open no-follow descriptors; hashes, dependency-link checks, bounded
reobservation and exact integrity certification remain mandatory. Public/standalone
entry points still validate roots. The private resolver root uses its retained
descriptors instead of being canonicalized again. IMPORTS retains all files in
its target lookup, but reads only supported TS/JS/Ruby sources, not Go sources
whose imports have no file-level model.

`Result.Metrics` records per-run monotonic elapsed time and sequential phase
work (repeated phase names aggregate in first-observed order), successful staging
payload writes/bytes, decision (`noop`/`rebuild`/`undecided`), outcome
(`success`/`failed`/`cancelled`), rebuild reasons and reused resolver scopes.
`manifest-untrusted` intentionally groups fingerprint/manifest/identity/integrity
misses instead of pretending every trust miss means a config edit. Explicit
uncertified-input reason codes remain visible. On a no-op, all applicable resolver
scopes are counted as reused; the persisted report itself is not rewritten.

These diagnostics include failures and cancellation, and never participate in a
manifest, graph digest or analysis version. CLI `index`/`bench` and MCP `status`
render them along with SCIP invocation count and sampled **SCIP process-tree**
peak RSS (not indexer peak RSS). The sample/count survive a cancelled invocation;
`scip_scopes` retains its existing successful-scope meaning, not attempted runs.
Status keeps the last attempted round separate from served generation,
including when cancellation/reopen failure prevents publication. Scope detail is
quoted and capped at 20 lines / 240 bytes each, with explicit omission/truncation.

Staging counters include the private Go environment views created during each
observation: a Go no-op can copy metadata even though it never enters resolver
staging. They exclude directory/symlink entries and failed writes, and are not disk
occupancy; SQLite `.building` bytes and SCIP output artifacts are not counted.
Top-level inter-phase memory gates have their own aggregate timing;
batch gates and gates internal to resolvers remain included in those phase times.
The collector is local to the sequential run; workers never mutate it. There is
no global path/content cache and no cross-run snapshot reuse. Transport still
consumes the observed input plan and verifies copied hashes; removing those checks
would need a separate identity proof, not a performance shortcut.

### Freshness & integrity (sidecar manifest)

The graph tables are unchanged; freshness is a sidecar contract. A valid run commits
`dbPath+.manifest.json` (manifest v4, schema `nodes-edges-fts5-v1`) next to the graph,
recording: analysis identity (schema/analysis/discovery/resolver versions), the
canonical root, a **fingerprint of admitted graph-affecting sidecar inputs** (path +
sha256, sorted) — configuration, dependency, topology, and ignore files; source
files are tracked separately, by per-file hashes kept on their nodes and compared
during change observation — the **graph file identity** (native platform identity:
dev/ino on Unix, file indices on Windows, file metadata fallback — stable across
ordinary WAL writes, changes only when a different database file is installed), the
**logical content digest** (`LogicalGraphDigest` over nodes/edges with canonical
properties), and the status/resolver report. Fingerprinted inputs include every
`tsconfig*.json` /
`jsconfig*.json` (with `extends`/`references` expanded; package references resolve
through repository-local `node_modules` only, never outside the repository),
`go.mod`/`go.sum`/`go.work`, `package.json` + lockfiles, `Gemfile`/`Gemfile.lock`,
`.ruby-version`, workspace manifests (`pnpm-workspace.yaml`, `turbo.json`, `nx.json`,
`lerna.json`, `rush.json`, `workspace.json`), and the ignore rules themselves
(`.gitignore`, `.cbmignore`) — a topology change can alter resolver scopes without
touching a single source file.

### Call coverage & trust notices (manifest v4)

CALLS analysis is resolver-dependent and may legitimately cover only part of the
source tree. The manifest's required `coverage` shape records per language
(`go`, `ts`, `tsx`, `js`, `ruby`, `python`) a status (`complete` |
`partial` | `none`), the resolver, the authoritative count of discovered files
with at least one `Function`/`Method` node, and the complete strictly sorted
list of repository-relative uncovered files (display surfaces bound only the
sample they print; the persisted list is authoritative so `dead_code` never
silently treats a file beyond a bound as covered). Policy lives in
`internal/index/coverage.go`; `internal/scip` only reports document paths and
`internal/gocalls` only reports the files its single `packages.Load` compiled
(`GoFiles` union `CompiledGoFiles`, so original cgo sources and test variants
are not falsely uncovered, and paths compare across symlinked/snapshot roots).

Invariants:
- TS/JS files count as uncovered when they have callable definitions and no SCIP
  document from any scope (including files with no scope; no `tsconfig.json` or
  jsconfig-only means no resolver, status `none`). A file without callable
  definitions never counts.
- Go uncovered files are callable files the loader did not compile (nested
  modules, build-tag/GOOS exclusion); without `go.mod`/`go.work` the status is
  `none`.
- Ruby is always `partial` (static `::Const.method` subset). Python is always
  `none` (structural only, all callable Python files listed uncovered).
- Coverage is computed from the graph actually served: a degraded first graph
  deletes every CALLS edge before publication and therefore records every
  callable TS/JS/Go/Ruby file uncovered and marks `calls_discarded` so
  status/query/architecture notices say CALLS were discarded in a degraded graph
  for every language; a preserved old graph after `ResolverFailure` keeps its
  own manifest coverage; certified no-ops preserve coverage; reused incremental
  scopes carry their prior verdict forward so an incremental rebuild matches a
  fresh rebuild.
- A fully covered repo adds no extra query text. `callers`/`callees`/
  `neighbors`/`similar` return an actionable error (distinct from a real empty
  page) for a target absent from the graph and prepend one coverage line when
  the target file/language is uncovered/partial/none or same-language uncovered
  files can hide callers. `dead_code` excludes definitions in uncovered TS/JS/Go files
  and all Python definitions and warns about uncovered callers and Ruby's
  static subset. `get_architecture` prints one short coverage line when
  incomplete.

Outdated graph/binary trust: `CheckManifestCompatibility` classifies a sidecar
as `ok`/`older`/`newer`/`different`/`missing`/`unreadable`/`invalid`
without claiming age for differing analysis identities; status, stats, changes
and `detect_changes` include the actionable notice (a missing/unreadable/
unsupported manifest never yields a bare "no changes"). `internal/buildinfo`
shares the `codegraph version` identity with MCP `serverInfo.version` and
status; `version`/`install` warn when PATH resolves `codegraph` to a
different file (symlinks to the same file are recognized).

The `resolver-inputs-v5` plan additionally records admitted Go auxiliary files
(C/headers/assembly and related compiler inputs) and repository-local
`node_modules`/`vendor` trees, including below subprojects. Sorted file digests,
directory membership, and effective confined symlink targets participate in the
identity. Staging consumes this plan, never re-walks a live dependency tree:
changed bytes/links fail closed, and newly added, unobserved files do not enter
that snapshot. Auxiliary/dependency inputs do not become graph source nodes.
Private `.env` files require explicit admission and are rejected before hashing.

The v5 plan also records a **Go dependency input digest**: for repositories with
module dependencies, the observation enumerates the packages the build resolves
(`go list -deps -compiled -test`, forced offline/read-only with `GOPROXY=off`)
and hashes the dependency files it consumes — `CompiledGoFiles` plus cgo
`CgoFiles`/`CFiles`/`CXXFiles`/`HFiles`/`SFiles` — excluding repository sources
(already hashed) and `GOROOT` (toolchain identity). Generated cgo files under
`GOCACHE` are derived from the listed cgo inputs plus the observed environment.
Only a canonical digest (sorted path + sha256) and counts are persisted; any
change to the file set, a module version, or a byte forces a rebuild, and any
enumeration/read failure records `go-dependency-inputs-unobserved` instead of a
certificate. Vendored repositories skip the module-list probe (`go list -m all`
cannot compute `all` against a vendor directory) and resolve vendored packages
in place, where the existing vendor-tree hashes certify the bytes. Real
`import "C"` and `//go:embed` directives are detected from parsed imports and
comments, so unrelated string literals no longer disable reuse.

Go `//go:embed` assets also enter that plan from parsed comments in sources that
import embed: package-relative literal/glob/directory patterns, quoted/multiple
arguments, and `all:`. Directory recursion respects hidden/underscore rules and
module/VCS boundaries; matching uses a virtual package root, not a glob containing
the physical root's metacharacters. Directory listing uses no-follow descriptors,
not path validation followed by os.ReadDir. Only selected regular asset bytes are
hashed/copied; unreferenced files are not opened. Selected symlinks and private
.env inputs fail closed. The union conservatively includes inactive directives
(a superset: extra rebuilds are possible, missed inputs are not). When every
detected directive parses with the `embed` import, the observed assets certify
no-op; a directive the transport cannot handle (parse failure, missing import,
invalid pattern arguments) keeps `go-embed-inputs-unobserved`. This certifies
the local transport, not program closure beyond it.
The Go loader requests `NeedEmbedFiles` as well as syntax: otherwise a missing
embed asset may be omitted from diagnostics and incorrectly reported healthy.
Patterns invalid or without matches remain compiler diagnostics; explicitly
matched invalid filenames/module boundaries fail preparation rather than being
silently omitted from the staged program.

`analysis-v3` / `go-vta-resolver-v5` bind Go to an effective `go env` observation.
The tool runs against a private, hash-verified metadata view so it cannot follow
a subsequently replaced original `go.mod`. Only a digest is persisted; effective
settings stay in memory and are explicitly injected into `packages.Config.Env`,
with `GOENV=off`, the selected toolchain, and snapshot-local module/workspace
paths. Derived random `GOGCCFLAGS` debug-prefix paths are excluded from identity;
their semantic inputs remain included. This covers tags/GOFLAGS, GOOS/GOARCH,
CGO, selected toolchain, and persisted Go configuration, without recording auth
or proxy values in the sidecar.

`scip-typescript-bridge-v2` adds the mirrored TS/JS runtime identity
(`ts-env-v1`). Observation records the sorted process settings plus the resolved
Node and `npx` executable paths and SHA-256 digests without launching Node — a
`NODE_OPTIONS` preload must not run merely to be identified. The raw settings may
hold credentials, so only an opaque digest reaches the manifest. Every SCIP
scope invocation receives that captured environment and launcher, with the
`--max-old-space-size` heap cap still appended to `NODE_OPTIONS`; a later mutation
of the process environment cannot change the child's settings. The observed
executables are re-hashed immediately before and after each invocation, so a
substitution is a resolver failure rather than a silently trusted run. Because
the installed npm runtime, cache, and configuration are outside the admitted
boundary, a TS/JS repository records `ts-runtime-inputs-unobserved`: it never
certifies a no-op or CALLS reuse, and every explicit refresh retries the SCIP
resolvers. When Node or `npx` is absent the resolver fails explicitly; the default
Go suite and build still need no Node.

This is **not complete program-input certification**. Workspaces/GOPATH,
repositories whose own sources contain a real cgo import or an embed directive
the local transport cannot handle, external package drivers/compilers, and
unavailable environments record `no_reuse_reasons` and cannot justify no-op or
CALLS reuse, even with a healthy resolver report. Local embed assets and module
dependency bytes consumed by the build are certified by the v5 plan; the C
compiler binary/toolchain identity is not separately digested — cgo files are
hashed and `CC`/`PATH`/`CGO_ENABLED` are in the environment digest. Explicit
refresh rebuilds all applicable scopes instead; local C/header snapshots can be
healthy without certifying external native inputs. GOFLAGS follows cmd/go's whole-field quote grammar (ASCII whitespace, no shell
unescaping, one/two dashes), not `strings.Fields`. Process controls are admitted
before invoking Go; a named GOFLAGS/GOCACHEPROG probe observes effective persisted
settings without costly cache initialization. Failed control queries abort
admission with redacted diagnostics; a missing Go binary keeps the unavailable
fallback. Full observation retains controls even when cache initialization fails.
Overlay/modfile/directory-switch inputs are not admitted and fail before resolver
execution/publication in every spelling. Only a finite value-validated identity
allowlist (tags/mod/p/trimpath/compiler=gc/pgo=off/buildvcs=false) can participate
in the existing certificate. Other flags, nested compiler/assembler/linker args,
profiles and package directories add `go-build-flags-inputs-unobserved`; external
cache commands add `go-external-cache-inputs-unobserved`, and gccgo retains its
compiler reason. This policy is versioned in `resolver-inputs-v5`, forcing one
rebuild of older certificates. A hash of flag text is not a hash of inputs it
names. External-command execution is not sandboxed, and the additional control
probe is a safety cost, not a performance improvement. External inputs, complete auxiliary
coverage, and the external npm/SCIP runtime closure remain R04/R05 work;
lockfiles alone never certify the installed local bytes.

Freshness is **fail-closed**: a missing, malformed, version-mismatched, or
identity-mismatched manifest is an ordinary freshness miss that forces a rebuild,
never a certified no-op. The no-op gate runs the **exact validator** — SQLite
`PRAGMA integrity_check`, FTS5's own integrity-check, nodes↔FTS row-id
correspondence, FTS postings compared against a freshly rebuilt index, valid JSON
`properties`, and project-consistent edge endpoints — as the last operation before
certifying. Resolver reports must cover **exactly the expected scopes**
(`ValidateExpected`): a healthy manifest recording a failed resolver scope is
rejected, and a degraded manifest must record a failure. A degraded first graph
remains readable but is never a no-op or CALLS reuse source: every explicit refresh
retries all applicable resolver scopes, including previously successful scopes
whose edges were discarded. If the retry fails, the prior graph is preserved and
the failure is surfaced; a successful recovery installs the healthy rebuilt graph.
There is no automatic retry loop or watcher. A repository that keeps
mutating during the validating re-scan fails closed after the bounded retries. The
linearization point is explicit: mutations after it are not claimed impossible —
they are observed by the next run. No probabilistic validation is involved anywhere.
As a point-in-time fact, `go test -race ./... -timeout 20m` passed after the
FTS-optimized integrity validator landed; that single run is not a guarantee for
future or timeout-less executions.

`ExtractDefinitions` (definitions.go + treesitter.go) parses each file with the
official **tree-sitter** (cgo, one parser per goroutine) and emits `File`/`Function`/
`Method`/`Class`/`Interface`/`Type`/`Enum`/`Variable` nodes + `DEFINES` edges — with
real end lines, `is_exported`, and class/method decorators. `ResolveImports`
(imports.go) resolves relative TS/JS imports to File nodes → `IMPORTS` edges (package
and unresolved imports drop). `ResolveCalls` (calls.go) emits `CALLS` edges via the M2
batch indexers — scip-typescript for TS/JS (`internal/scip`) and go/packages + a VTA
call graph for Go (`internal/gocalls`) — dropping callees that aren't known graph symbols.
The SCIP runner captures resolver stdout/stderr into a bounded tail buffer (only a
short error tail is ever shown) and samples peak RSS over the whole child process
tree, so the process npx spawns is measured rather than the npx shim (P7).
The Go resolver identifies a function by its nominal declaration: an instantiated
generic call (`Box[int].Get`) is mapped to the declared origin (`Box.Get`), and a
generic receiver `Box[T]` yields the node QN `<file>.Box.Get`, so generic methods
and functions keep their CALLS instead of being dropped as synthetic. A `go.work`
workspace is loaded module-by-module (`./<use-dir>/...` per `use` entry) rather than
the root `./...`, which fails when the workspace has no root module and omits nested
modules when it does; workspace inputs stay uncertified for reuse
(`go-workspace-inputs-unobserved`). A repository with nested modules and no root
`go.mod`/`go.work` has no workspace to enumerate, so the Go resolver stays disabled
and no Go CALLS are emitted — the supported way to resolve multiple modules is a
`go.work` at the repository root.
Incremental (M3, incremental.go): `DetectChanges` gates a no-op when nothing changed, and
a re-index re-resolves only the changed scopes, reusing the stored CALLS edges of the rest
via `forEachReusableCallEdge` + batched `insertReusedCallEdges`. TS invalidation (R03,
tsdeps.go) is conservative: every changed, added, or deleted TS/JS source invalidates
all current TS/JS scopes and forbids reuse of older TS/JS CALLS, even for callers
outside the current scope enumeration. Relative IMPORTS and project references
are not a complete dependency proof for aliases, packages, reexports, or includes.
The `ts-conservative-all-v2` policy version forces a rebuild of previously narrowed
indices. Unchanged TS/JS inputs can still reuse CALLS during other-language edits.
Config/analysis identity changes continue to invalidate all resolvers. Ruby File nodes carry a
`ruby_analysis_version`; changing it forces one full Ruby analysis rebuild even when source
hashes are unchanged, so parser/resolver upgrades are visible without requiring an edit.
Python File nodes carry a `python_analysis_version` with the same one-rebuild semantics;
because no Python CALLS resolver exists yet, its outdated state invalidates the Python
structural analysis without dropping CALLS reuse for other scopes.

### Memory budget (internal/memory)

Indexing auto-tunes at process start from the **effective** memory budget (P7:
the leaf cgroup memory limit when it is smaller than installed RAM, else
`/proc/meminfo`) and WSL detection: worker count, definition batch size, Go
`debug.SetMemoryLimit`, scip-typescript `--max-old-space-size`, and optional
`SkipSimilar` on constrained hosts. An operator-set `GOMEMLIMIT` is respected —
auto-tuning never overwrites it. `CODEGRAPH_*` env vars override for debugging
only — users need not set anything.
`memory.Gate()` runs between pipeline phases (and after each scip scope) to hand freed
heap back to the OS, which matters for the long-running MCP server after a large index.
It calls `debug.FreeOSMemory` alone: that already forces a collection, so an extra
`runtime.GC` only doubled the stop-the-world pause (P1). The similarity signature
pass gates once per `similarGateFiles` (64), not once per file, so a many-small-file
repo no longer pays a full GC per file while the accumulation peak stays bounded.

Both similarity entry points read sources through `securefile.ReadFile`, using
the same descriptor-based, no-follow boundary as definitions. A symlink leaf or
parent substituted between passes, or a non-regular input (including a FIFO),
fails visibly rather than contributing external bytes or silently omitting evidence;
the atomic pipeline preserves the previous graph on such a read failure.

M4 enrichment: similarity emits `SIMILAR_TO` near-clone edges from a
MinHash signature + LSH banding over each function's token shingles (`internal/similar`,
no embeddings). The LSH pass runs under a resource budget (P4 — `similar.Limits`:
pair budget + edge cap, env-overridable for debugging): buckets are processed in
sorted order over QN-sorted docs, so a binding budget keeps a deterministic,
stable prefix instead of a map-random sample, and cancellation is honored
between pairs. Retention is bounded during the scan (P4): only the `MaxEdges`
smallest `(source, target)` edges are held in a max-heap, which is exactly the set
the old collect-everything-then-sort-then-truncate produced — so the output and
coverage are unchanged while the memory bound is `MaxEdges`, not `MaxPairs`.
Coverage (`complete`/`partial`/`omitted`) travels in `Result`
and the manifest — a partial pass never degrades CALLS trust, and the
algorithm+budget+effective skip policy participates in the no-op fingerprint, so a
budget or enabled/omitted transition rebuilds instead of certifying another policy's
output. In production, the policy is `memory.SkipSimilar()` (explicit override or
host auto-tuning); worker counts and other non-semantic scheduling knobs are not
part of this identity.
`similar` answers and `status` surface the coverage with an actionable notice. The definitions pass also stamps McCabe cyclomatic complexity onto each
Function/Method (`complexity.go`, one tree-sitter subtree walk) into `properties.complexity`.
The Go/TS call resolvers credit calls inside closures to the enclosing named function and
keep recursive self-edges — recall fixes that took intra-repo callers to ~100% (see
`docs/QUALITY.md`).

M5: the definitions pass also emits **`Route` nodes** from NestJS decorators
(`routes.go`) — `@Controller` base + `@Get/@Post/...` path → `<VERB> <path>`, located at
the handler. A decorator path argument is tri-state: absent (`@Get()`), a single
string literal (`@Get('users')`), or unknown (`@Get(PATH)`, arrays, interpolation,
multiple arguments). Only absent and literal produce a Route. An unknown
controller base or handler path omits the Route instead of inventing a literal
`GET /`, and a literal empty string (`@Get('')`) remains a valid root path — the
states are not conflated. `get_architecture` (`query/architecture.go`) aggregates the stored graph
into a one-shot repo map (languages, node/edge counts, top packages, complexity/call
hotspots) — the orientation call. `HTTP_CALLS` (client → route) is deferred to M6: it
would be heuristic string matching, not type-checker-delegated.

Ruby source (`.rb`, `.rake`, `.ru`, `.rbi`) uses the official tree-sitter Ruby grammar.
The definitions pass emits explicit `Module`, `Class`, `Constant`, and instance
(`Owner#method`) or singleton (`Owner.method`) `Method` nodes. It does not infer
Rails-generated methods or metaprogrammed declarations. Literal `get`/`post`/`put`/
`patch`/`delete`/`options` calls in `config/routes.rb` emit `Route` nodes; literal
hash-rocket verb forms and `root "controller#action"` emit routes too. Only calls
inside `Rails.application.routes.draw` with non-empty, non-interpolated literal paths
are accepted. The extractor also recognizes raw `head` calls, but Rails 8 exposes that
verb through `match ... via:` rather than a direct DSL method, which remains out of
scope. Literal `namespace` and `scope` path prefixes compose with
nested routes. Resourceful, interpolated, and dynamically prefixed routes are
deliberately skipped until a Rails-aware resolver can validate them. Non-nested
`resources` and `resource` declarations expand their literal `only`, `except`, `path`,
and `path_names` options through a fixed REST table; literal `%i[...]` action lists
are accepted. Nested and shallow resources stay
out of scope because their parent parameter names require Rails-compatible inflection.
Ruby also emits a deliberately narrow static `CALLS` subset: an absolute constant
receiver (for example, `::Payments::Gateway.authorize`) maps only to one explicit
repository singleton-method declaration. The resolver runs after definitions are
stored, attributes the source location to its containing method span, and tags the
edge `resolver=ruby-static`, `confidence=high`. Lexical constants, variables,
instance receivers, bare calls, `send`, and duplicate declarations are dropped; an
optional type-aware resolver remains future work for broader coverage.
Literal Ruby `require_relative` calls resolve to existing repository-local `.rb` files
as `IMPORTS` edges in a Ruby-specific pass. Literal `require` resolves only through
paths explicitly proven in `config/application.rb`: Rails must enable
`config.add_autoload_paths_to_load_path` and append a literal `Rails.root.join(...)`
path to `config.autoload_paths`. Package, dynamic, and ambiguous load paths remain
excluded.
Literal Rails `to: "controller#action"` values emit `HANDLES` edges from Route nodes to
conventionally located controller methods. Literal root targets and hash-rocket verb
targets use the same mapping. Namespace and `scope module:` blocks retain their route
nodes but drop `HANDLES` until their controller context is modeled; the same applies
to `scope controller:`. Missing, dynamic, and malformed targets drop.

Python source (`.py`, `.pyi`) uses the official tree-sitter Python grammar. The
definitions pass emits module/class-level `Function` (async included), `Method`,
`Class` (nested classes stay in scope), and `Constant` nodes: only assignments to
`UPPER_SNAKE_CASE` identifiers claim constants, and attribute/tuple targets claim
nothing. Declaration wrappers are descended — a `TYPE_CHECKING` guard or module-level
try/with block still declares real symbols — but function bodies are never descended:
a `def` nested inside another `def` is runtime-composed, not a stable module member.
`is_exported` follows the leading-underscore convention, with dunder names exported
as runtime entry points. Cyclomatic complexity counts `if_statement`, `elif_clause`,
`while_statement`, `for_statement`, `except_clause`, `conditional_expression`,
`boolean_operator`, `case_clause`, and match `if_clause` guards over the same
full-subtree semantic TypeScript closures already set. Literal repo-local imports
claim `IMPORTS` edges against the indexed file set: absolute `import a.b.c` claims
every resolvable dotted prefix as module file or `__init__.py` package (both shapes
resolve modules), re-probing prefixes under `src/` when they miss at the repository
root (packaging src-layout; root-level hits are kept, never duplicated);
`from x import sym` claims only the module chain, because the
symbol may equally be an attribute; `from . import sym` resolves sibling submodules
of the importing file's package; and only module-level statements claim files —
conditional imports and relative dots that climb above the repository claim nothing
instead of guessing. Python has no CALLS resolver yet: `.py` edits invalidate the
"python" CALLS scope (inert until a resolver lands) rather than the root TS scope,
and an optional scip-python resolver is conditional on demonstrated owner use.

## Query layer (internal/query)

`Engine` exposes the agent-facing operations as **pages**: `SearchPage`,
`CallersPage`, `CalleesPage`, `NeighborsPage`, `SimilarPage`, `DeadCodePage`
(each returning a `RefPage`), `SnippetPage`, plus `Architecture` (the repo map
— languages/counts/packages/hotspots, rendered compactly, with its top-N clamped
to `MaxArchitectureTopN` so a giant `limit` cannot force an unbounded render, and
cached per served generation + clamped top-N so repeated orientation calls skip the
aggregate queries entirely; `Reopen` bumps the epoch and invalidates it) and
`DetectChanges`.
`Close`/`Reopen` wrap the underlying `Store`. This is the contract both the CLI
and the MCP server use, so behavior is identical across entry points.

Paged wire format (P2): every ref/snippet answer ends with one `#` trailer
line carrying `has_more`, an opaque `cursor`, and the served `generation`
(short manifest digest). A truncated answer therefore never looks exhaustive —
the client passes the cursor back for the next page. Cursors bind to the exact
query (tool + normalized target + page size) and generation: a cursor from
another question or a post-refresh graph is rejected with orientation to
restart, never mixing snapshots. The query engine captures generation and
similarity coverage when it opens or
reopens the graph, so an external writer cannot relabel pages from an older
open SQLite handle with a newer on-disk manifest.
`has_more` is derived from a limit+1 probe
row (no COUNT); byte budgets (32 KiB text per page) prevail over counts
(500 refs / 200 snippet lines default, giants clamp before any allocation);
single oversize refs/lines go whole, never split into invalid references, up to
an absolute 1 MiB per-line ceiling beyond which the page fails with range/
read-directly guidance instead of allocating without bound.
Compact answers never decode what they do not return (P3): search and neighbor
pages select only the ref columns (`graph.RefNode`) instead of every node column,
so the properties JSON is neither read from SQLite nor unmarshalled. Neighbor
pages (callers/callees/neighbors/similar) continue by **keyset** on the last
served `qualified_name` (a V=2 cursor) rather than an `OFFSET`, so a deep page
costs the same as the first; search keeps its offset cursor (rank order) and
`dead_code` its raw-candidate cursor. A V=1 offset cursor replayed against a
neighbor tool is rejected with orientation to restart. `EXPLAIN QUERY PLAN`
confirms the existing `idx_edges_target_type` index is already used and no
composite index is needed: the keyset filter shrinks the pre-sort row set.
Snippet pages stream incrementally (memory ∝ page, not file) and resume at
line starts; the fast-forward counts skipped lines in chunks without
materializing a string per line (still hashing them for the digest and
enforcing the line ceiling), so a page deep in a file costs about the same as
the first. The cursor carries the sha256 of the whole file the page read, so
any byte change between pages — a same-size edit, a line-break shift, or a
rename-replacement — fails the next page instead of shifting lines silently
(size, inode, and mtime are not proof of content). Source files are opened
through a descriptor-based,
no-follow path traversal after repository confinement; a symlink swapped into
the resolved path before open cannot redirect a read outside the repository.
Relationship rows come back in stable
`qualified_name` order with LIMIT/OFFSET over the immutable generation, and the
`both`-direction UNION (not UNION ALL) still dedups bidirectional hits,
self-edges and cross-type duplicates.
`dead_code` cursors additionally retain the next raw candidate offset, avoiding
a full rescan of prior filtered pages; old cursors without that field still work.
`dead_code` also skips definitions in uncovered TS/JS/Go files and Python while
preserving raw-position cursor semantics, and prepends a coverage notice when
incomplete. Caller/callee/neighbor pages prepend their one-line coverage notice
from the manifest captured at open/reopen, never from a later disk read.

## MCP refresh protocol (P1 — per-operation locks + generation revalidation)

Refresh ownership: any client may own an update — the MCP `refresh` tool
(explicit, async, deduped per process: a second call while one is in flight
answers "already updating") or an external `codegraph index` (the writer).
There is deliberately **no file watcher**; staleness is never promised
continuously. A session converges by running `refresh` (which re-runs the
atomic core — a no-op when another process already committed — and reopens the
winner). `status` never mutates the session: when the disk holds a newer
generation it reports the lag and orients the caller to `refresh`.

Locking (chosen design — per-operation, not lifetime): readers hold the shared
per-database lock only around `reopen`, i.e. the brief two-file commit window
they must not straddle. Writers hold the exclusive lock for the whole
`RunAtomic`. Consequences:

- Never two writers: the second fails fast with `index already in progress`.
- No client blocks a refresh indefinitely: a live MCP session holds **no**
  lock while idle, so an external writer proceeds on Unix. On Windows the OS
  still forbids replacing the open SQLite file — the writer then fails with an
  actionable error (stop the other client or run `refresh` inside it).
- Fail-safe for old clients: a pre-P1 reader that still holds a lifetime lock
  makes a writer fail fast with the same actionable error, never corrupt data.

Engine lifetime: one mutex per session serializes each complete query against
close/reopen. Query admission and execution run atomically under it, so a query
can never touch a closed engine (closed → actionable error, never a panic).
The `similar` page and its coverage notice are composed within that same query.
During `updating` the old graph is **not** served — tools answer the update
state instead of mixing generations. Handshake (`initialize`, `tools/list`)
and `status` are never gated, so they stay responsive mid-refresh.

Observable states (`status` tool): `ready` (serving generation G),
`updating` (refresh in flight), `degraded` (serving a graph whose manifest is
`degraded`, or serving the previous graph after a failed refresh — answers
carry the failure/resolver context, never silent staleness), `failed` (round
failed and no queryable graph), `unavailable` (no graph ever committed).
Generation = the manifest's `graph_content_digest` (short 12 chars); it changes
iff the logical graph changes, so two cooperating sessions converge if and only
if they report the same generation. A round captures the generation, status,
similarity coverage, call coverage and manifest compatibility from the engine
**at reopen** (under the same shared lock that pins the commit), and `publish`
reports that captured snapshot — never a later disk manifest. If an external writer commits a newer generation between reopen
and publish, the session keeps reporting the graph it actually serves and status
surfaces the divergence as `lag`, so `status` and page trailers can never
disagree. Cursor/continuation binding to generations
is P2's job; P1 only reports them.

Cancellation: refresh runs under the session context; stdin close cancels it
before the linearization point, and cleanup/recovery semantics are unchanged
(failure or cancel after manifest-first install still fails closed to a
rebuild, never to a certified no-op).

## MCP server (internal/mcp)

Minimal stdio JSON-RPC 2.0 (newline-delimited — the MCP convention), stdlib only.
Handles `initialize`, `tools/list`, `tools/call`. Tools: `search`, `callers`,
`callees`, `neighbors`, `similar`, `dead_code`, `snippet`, `detect_changes`,
plus `refresh` and `status` (P1, wired by the host command). `detect_changes`
reports source changes plus recorded sidecar-input (config) changes as `config`
lines, so a tsconfig/go.mod/ignore edit is not mistaken for a fresh index;
environment identity (GOFLAGS, toolchain) is explicitly out of that comparison.
Manifest incompatibility/missing manifests are reported with the reindex action
instead of a bare no-changes line. `initialize` reports the real build identity
(`internal/buildinfo`, shared with `codegraph version`) in
`serverInfo.version`, and status includes that identity plus any manifest
compatibility notice. A `snippet` cursor also carries the file digest described
above.

The transport is strict JSON-RPC: a malformed line is answered with a -32700
parse error (null id) and the loop continues, a request without an `id` is a
notification and never gets a reply, per-tool required fields (`query`,
`qualified_name`, `file`) are validated as -32602 before any query, and an
output-write failure ends `Serve` with the error instead of being swallowed.
`initialize` negotiates the protocol version: a version this server supports
(`2024-11-05`, `2025-03-26`) is echoed, anything else gets the supported default.

The `mcp` command auto-indexes in a background goroutine on startup and gates
tool calls behind a state check — the handshake answers
immediately, tools report `updating` until the graph is built, never a half-written
store. On index failure, `RunAtomic` leaves the previous graph on disk; the server
attempts to reopen it and keeps serving it while reporting `degraded`/`failed`
with the failure context; if the reopen itself
fails, the server reports the error and serves nothing. A `codegraph index`
in another process no longer has to wait for a lifetime reader lock — it
contends only with an in-flight refresh (fail fast) or, on Windows, with an
open SQLite handle (actionable error). The repo is resolved from `$CLAUDE_PROJECT_DIR` (set by Claude Code) or cwd, so one
registration serves any repo. `codegraph install` (`internal/install`) registers the
server into detected agents — Claude Code/Codex via their add-CLI, opencode via a
config-file merge — and prints a manual snippet for the rest.

## CLI (cmd/codegraph)

```
codegraph index   <path>               atomic build (RunAtomic; no-op only when the
                                       strict manifest+integrity gate certifies freshness)
codegraph stats   <path>               node/edge counts, status, call coverage
codegraph changes <path>               files changed since the last index (+ manifest notice)
codegraph install                      register the MCP server into detected agents
codegraph version                      binary path/build identity + PATH-mismatch warning
codegraph mcp     <path>               serve MCP over stdio (auto-indexes in background)
codegraph cli     <tool> <path> <json> run one query tool (no MCP)
```

Store path: `~/.cache/codegraph/<project>.db`. Project slug derived from the
absolute repo path (matches upstream convention).

## Evaluation identity and completeness (R13)

`internal/quality` admits the whole run before scoring: a nonempty unique question
set, one independent truth per ID, and one answer per declared question×mode
(default graph+baseline; graph-only is explicit). Missing/duplicate/unknown rows,
null structural items, invalid open rubric/text/judge, negative/overflowing costs
produce an error, never a partial denominator or replacement report.

Default `qualified-name-v1` uses exact case-sensitive project-stripped QN sets,
without name/path shortening, prefix guessing or graph-derived truth. Symbol
suffixes remain opaque, including Ruby `#`/`.`/`::` and quoted TS method names.
Definitions require full canonical relative path:exact positive declaration line
and a single matching answer. Explicit `name-v1` retains historical normalized
name and basename/±3-line identity; reports label it as noncomparable to strict
results. This changes evaluation semantics only, not analysis/graph identity.

The graph producer extracts TSV column 4 and only publishes after a terminal,
progressing, generation-stable pagination walk. Page-cap exhaustion is an error,
not an implicit subset. The deterministic producer accepts explicit call-only
questions; the workflow handles full graph+baseline experiments and fails missing
agent/judge/pipeline results instead of fabricating empty evidence. CLI admission
checks actual files, not write acknowledgements; independent oracle correctness,
source freshness and LLM self-reported costs still require external evidence.
See QUALITY.md and VALIDATION_R13.md; pinned-Node producer tests remain separate
from the Node-independent default Go suite.

## Package layout

```
cmd/codegraph/        CLI entrypoint + subcommands (index/stats/mcp/bench/quality/cli)
internal/graph/       model.go (Node/Edge/labels/edge-types) + store.go (SQLite)
internal/index/       discover.go, path.go, manifest.go, manifest_compat.go, coverage.go, resolver.go, lock.go (+ platform files), atomic_helpers.go, definitions.go + treesitter.go + complexity.go + routes.go + python.go, imports.go, calls.go, ruby_calls.go, similar.go, incremental.go, prepare.go, pipeline.go, tsdeps.go
internal/buildinfo/   shared build identity (version command, MCP serverInfo/status)
internal/memory/      auto-tuned indexing RAM budget + Gate() between phases
internal/scip/        scip-typescript runner + SCIP→CALLS attribution (TS/JS, M2)
internal/gocalls/     go/packages + VTA call graph → CALLS (Go, M2; cha.go = generics-safe)
internal/similar/     MinHash signature + LSH banding → SIMILAR_TO near-clone edges (M4)
internal/query/       query.go (Engine → compact Refs), notices.go (coverage/trust notices)
internal/mcp/         server.go (stdio JSON-RPC + auto-index readiness gate)
internal/install/     register the MCP server into detected agents (M5)
internal/bench/       token/tool-call/speed + production matrix worker
internal/quality/     answer-quality harness (question gen + scoring)
docs/                 UPSTREAM.md, ARCHITECTURE.md, ROADMAP.md, QUALITY.md, BENCHMARK.md
_upstream/            shallow clone of the original (gitignored, reference only)
```

## What we deliberately are NOT building (yet)

158 languages (→ just our stack), the in-binary embeddings + `semantic_query`
(was the 20-min bottleneck; MinHash/LSH is enough for SIMILAR_TO), the full
Cypher engine (→ fixed query shapes cover ~90% of agent use), C-style arena
allocators (Go GC + goroutines is simpler and fast enough at our repo scale).
