package index

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// Call coverage contract.
//
// CALLS analysis is resolver-dependent and can legitimately cover only part of
// the discovered source tree (a restricted tsconfig include, a nested Go module,
// build-tag/GOOS excluded Go files, Ruby's static subset, or Python with no
// resolver). An empty or dead-looking answer must never look authoritative when
// the resolver did not analyse the code, so every graph records which languages
// were analysed and exactly which discovered files with callable definitions
// received no resolver analysis.
//
// The persisted uncovered path list is complete and sorted (authoritative for
// dead_code exclusion); display surfaces bound only the sample they print.
const (
	CoverageStatusComplete = "complete"
	CoverageStatusPartial  = "partial"
	CoverageStatusNone     = "none"

	CoverageResolverSCIP = "scip-typescript"
	CoverageResolverGo   = "go-vta"
	CoverageResolverRuby = "ruby-static"
	CoverageResolverNone = "none"

	CoverageSampleLimit = 5
)

// CallCoverage records per-language call-analysis coverage for the served graph.
// Languages maps a graph language name (go, ts, tsx, js, ruby, python) to its
// coverage. A language with no callable definitions is omitted.
type CallCoverage struct {
	Languages map[string]LanguageCoverage `json:"languages"`
	// CallsDiscarded marks a degraded first graph whose resolver CALLS were all
	// deleted before publication: every callable file is uncovered and notices
	// must say CALLS were discarded rather than blaming a language limitation.
	CallsDiscarded bool `json:"calls_discarded"`
}

// LanguageCoverage records one language's CALLS coverage.
type LanguageCoverage struct {
	Status         string `json:"status"`   // complete | partial | none
	Resolver       string `json:"resolver"` // resolver that ran, or "none"
	Files          int    `json:"files"`    // discovered files with >=1 Function/Method node
	UncoveredCount int    `json:"uncovered_count"`
	// Uncovered is the complete, strictly sorted list of repository-relative
	// files with callable definitions that the resolver did not analyse. It is
	// persisted in full so dead_code can exclude every affected definition.
	Uncovered []string `json:"uncovered"`
}

// coverageInput is the data the pipeline hands to computeCallCoverage. Policy
// lives here; resolvers only report what they ran or loaded.
type coverageInput struct {
	files         []SourceFile
	callableFiles []string
	tsdirs        []string
	changed       map[string]bool
	scipDocs      []string
	goScope       ResolverScopeStatus
	goLoaded      []string
	previous      *CallCoverage
	// callsDiscarded is true for a degraded first graph where the pipeline
	// deletes every resolver CALLS edge before publication: no file may be
	// reported as covered because the served graph has no CALLS at all.
	callsDiscarded bool
}

var coverageLanguageOrder = []string{
	string(LangGo), string(LangTS), string(LangTSX), string(LangJS), string(LangRuby), string(LangPython),
}

type coverageContext struct {
	in                  coverageInput
	docs                map[string]bool
	scopeSet            map[string]bool
	reusedScopes        map[string]bool
	goLoaded            map[string]bool
	goResolverAvailable bool
}

func newCoverageContext(in coverageInput) coverageContext {
	ctx := coverageContext{
		in:                  in,
		docs:                make(map[string]bool, len(in.scipDocs)),
		scopeSet:            make(map[string]bool, len(in.tsdirs)),
		reusedScopes:        make(map[string]bool),
		goLoaded:            make(map[string]bool, len(in.goLoaded)),
		goResolverAvailable: in.goScope.Resolver != "",
	}
	for _, doc := range in.scipDocs {
		ctx.docs[doc] = true
	}
	for _, dir := range in.tsdirs {
		ctx.scopeSet[dir] = true
		if in.changed != nil && !in.changed[dir] {
			ctx.reusedScopes[dir] = true
		}
	}
	for _, rel := range in.goLoaded {
		ctx.goLoaded[rel] = true
	}
	return ctx
}

func computeCallCoverage(in coverageInput) CallCoverage {
	langByPath := make(map[string]Lang, len(in.files))
	for _, f := range in.files {
		langByPath[f.RelPath] = f.Lang
	}
	byLang := make(map[string][]string)
	for _, rel := range in.callableFiles {
		if lang, ok := langByPath[rel]; ok {
			byLang[string(lang)] = append(byLang[string(lang)], rel)
		}
	}
	ctx := newCoverageContext(in)
	out := CallCoverage{Languages: map[string]LanguageCoverage{}, CallsDiscarded: in.callsDiscarded}
	for _, lang := range coverageLanguageOrder {
		files := byLang[lang]
		if len(files) == 0 {
			continue
		}
		sort.Strings(files)
		out.Languages[lang] = ctx.languageCoverage(lang, files)
	}
	return out
}

func (ctx coverageContext) languageCoverage(lang string, files []string) LanguageCoverage {
	lc := LanguageCoverage{Files: len(files), Uncovered: []string{}}
	switch Lang(lang) {
	case LangTS, LangTSX, LangJS:
		ctx.tsCoverage(&lc, lang, files)
	case LangGo:
		ctx.goCoverage(&lc, lang, files)
	case LangRuby:
		// Ruby CALLS is deliberately a static subset, not a document/load
		// boundary: every Ruby file is analysed, but only ::Const.method calls
		// resolve. No file is wholly uncovered, so dead_code does not exclude
		// Ruby definitions; the partial status carries the warning.
		lc.Status = CoverageStatusPartial
		lc.Resolver = CoverageResolverRuby
		if ctx.in.callsDiscarded {
			lc.Uncovered = append(lc.Uncovered, files...)
		}
	case LangPython:
		lc.Status = CoverageStatusNone
		lc.Resolver = CoverageResolverNone
		lc.Uncovered = append(lc.Uncovered, files...)
	}
	lc.UncoveredCount = len(lc.Uncovered)
	return lc
}

func (ctx coverageContext) tsCoverage(lc *LanguageCoverage, lang string, files []string) {
	if len(ctx.in.tsdirs) == 0 {
		lc.Status = CoverageStatusNone
		lc.Resolver = CoverageResolverNone
		lc.Uncovered = append(lc.Uncovered, files...)
		return
	}
	lc.Resolver = CoverageResolverSCIP
	for _, rel := range files {
		covered := ctx.docs[rel]
		if !covered && !ctx.in.callsDiscarded {
			dir := scopeOf(rel, ctx.in.tsdirs)
			covered = ctx.scopeSet[dir] && ctx.reusedScopes[dir] && previousCovers(ctx.in.previous, lang, rel)
		}
		if !covered || ctx.in.callsDiscarded {
			lc.Uncovered = append(lc.Uncovered, rel)
		}
	}
	lc.Status = CoverageStatusComplete
	if len(lc.Uncovered) > 0 {
		lc.Status = CoverageStatusPartial
	}
}

func (ctx coverageContext) goCoverage(lc *LanguageCoverage, lang string, files []string) {
	if !ctx.goResolverAvailable {
		lc.Status = CoverageStatusNone
		lc.Resolver = CoverageResolverNone
		lc.Uncovered = append(lc.Uncovered, files...)
		return
	}
	lc.Resolver = CoverageResolverGo
	for _, rel := range files {
		covered := false
		if !ctx.in.callsDiscarded {
			if ctx.in.goScope.Reused {
				covered = previousCovers(ctx.in.previous, lang, rel)
			} else {
				covered = ctx.goLoaded[rel]
			}
		}
		if !covered {
			lc.Uncovered = append(lc.Uncovered, rel)
		}
	}
	lc.Status = CoverageStatusComplete
	if len(lc.Uncovered) > 0 {
		lc.Status = CoverageStatusPartial
	}
}

func previousCovers(previous *CallCoverage, lang, rel string) bool {
	if previous == nil {
		return false
	}
	lc, ok := previous.Languages[lang]
	if !ok {
		return false
	}
	for _, uncovered := range lc.Uncovered {
		if uncovered == rel {
			return false
		}
	}
	return true
}

func validateCallCoverage(c CallCoverage) error {
	if c.Languages == nil {
		return errors.New("manifest is missing call coverage")
	}
	for lang, lc := range c.Languages {
		if err := validateLanguageCoverage(lang, lc); err != nil {
			return err
		}
		if c.CallsDiscarded && lc.UncoveredCount != lc.Files {
			return fmt.Errorf("call coverage for %q is marked discarded but does not list every callable file", lang)
		}
	}
	return nil
}

func validateLanguageCoverage(lang string, lc LanguageCoverage) error {
	switch Lang(lang) {
	case LangGo, LangTS, LangTSX, LangJS, LangRuby, LangPython:
	default:
		return fmt.Errorf("call coverage has unknown language %q", lang)
	}
	switch lc.Status {
	case CoverageStatusComplete, CoverageStatusPartial, CoverageStatusNone:
	default:
		return fmt.Errorf("call coverage for %q has invalid status %q", lang, lc.Status)
	}
	if lc.Files < 0 || lc.UncoveredCount < 0 || lc.UncoveredCount > lc.Files {
		return fmt.Errorf("call coverage for %q has invalid counts", lang)
	}
	if lc.UncoveredCount != len(lc.Uncovered) {
		return fmt.Errorf("call coverage for %q uncovered count does not match its path list", lang)
	}
	if lc.Status == CoverageStatusComplete && lc.UncoveredCount != 0 {
		return fmt.Errorf("call coverage for %q is complete but lists uncovered files", lang)
	}
	if lc.Status == CoverageStatusNone && lc.UncoveredCount != lc.Files {
		return fmt.Errorf("call coverage for %q has no resolver but does not list every callable file", lang)
	}
	return validateUncoveredPaths(lang, lc.Uncovered)
}

func validateUncoveredPaths(lang string, paths []string) error {
	last := ""
	for _, p := range paths {
		if p == "" || filepath.IsAbs(p) || strings.Contains(p, "\\") || p == ".." || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/") {
			return fmt.Errorf("call coverage for %q has invalid uncovered path %q", lang, p)
		}
		if last != "" && p <= last {
			return fmt.Errorf("call coverage for %q uncovered paths are not strictly sorted", lang)
		}
		last = p
	}
	return nil
}

// SortedLanguages returns the recorded language names in deterministic order.
func (c CallCoverage) SortedLanguages() []string {
	keys := make([]string, 0, len(c.Languages))
	for lang := range c.Languages {
		keys = append(keys, lang)
	}
	sort.Strings(keys)
	return keys
}

// Incomplete reports whether any present language is not fully analysed.
func (c CallCoverage) Incomplete() bool {
	for _, lc := range c.Languages {
		if lc.Status != CoverageStatusComplete {
			return true
		}
	}
	return false
}

var coverageLimitations = map[string]string{
	"ruby:partial": "static ::Const.method subset only",
	"ts:none":      "no tsconfig.json scope (jsconfig-only unsupported)",
	"ts:partial":   "files with callable definitions lack SCIP documents (e.g. tsconfig include gap)",
	"go:none":      "no go.mod/go.work",
	"go:partial":   "files with callable definitions were not loaded (nested module or build-tag/GOOS exclusion)",
	"python:none":  "no CALLS resolver (structural only)",
}

var coverageActions = map[string]string{
	"ts:none":    "adjust tsconfig include and reindex",
	"ts:partial": "adjust tsconfig include and reindex",
	"go:none":    "add a Go module and reindex",
}

func coverageLimitation(kind, status string) string {
	return coverageLimitations[kind+":"+status]
}

// Limitation returns the short reason a language is not complete, or "".
func (lc LanguageCoverage) Limitation(lang string) string {
	return coverageLimitation(CoverageFamilyKind(lang), lc.Status)
}

// CoverageFamily is the aggregated view of one language family (ts/tsx/js or a
// single language). Family aggregation and limitation/action text live here so
// query notices and status surfaces share one owner.
type CoverageFamily struct {
	Kind           string // ts, go, ruby, python
	Label          string // ts/js, go, ruby, python
	Status         string
	Resolver       string
	Files          int
	UncoveredCount int
	Uncovered      []string
	Present        bool
}

// CoverageFamilyKind maps a graph language to its resolver family.
func CoverageFamilyKind(lang string) string {
	switch Lang(lang) {
	case LangTS, LangTSX, LangJS:
		return "ts"
	default:
		return lang
	}
}

func coverageStatusRank(status string) int {
	switch status {
	case CoverageStatusNone:
		return 2
	case CoverageStatusPartial:
		return 1
	default:
		return 0
	}
}

// Family aggregates coverage for the language family of lang.
func (c CallCoverage) Family(lang string) CoverageFamily {
	kind := CoverageFamilyKind(lang)
	out := CoverageFamily{Kind: kind, Label: lang, Uncovered: []string{}}
	langs := []string{lang}
	if kind == "ts" {
		out.Label = "ts/js"
		langs = []string{string(LangTS), string(LangTSX), string(LangJS)}
	}
	best := -1
	for _, l := range langs {
		lc, ok := c.Languages[l]
		if !ok {
			continue
		}
		if !out.Present {
			out.Present, out.Resolver = true, lc.Resolver
		}
		if rank := coverageStatusRank(lc.Status); rank > best {
			out.Status, best = lc.Status, rank
		}
		out.Files += lc.Files
		out.UncoveredCount += lc.UncoveredCount
		out.Uncovered = append(out.Uncovered, lc.Uncovered...)
	}
	sort.Strings(out.Uncovered)
	if out.Present && out.Status == CoverageStatusNone {
		out.Resolver = CoverageResolverNone
	}
	return out
}

// Limitation returns the reason/context for a family's incomplete coverage.
func (f CoverageFamily) Limitation() string {
	return coverageLimitation(f.Kind, f.Status)
}

// Action returns the remediation hint for a family's incomplete coverage.
func (f CoverageFamily) Action() string {
	return coverageActions[f.Kind+":"+f.Status]
}

// StatusLines renders one compact line per present language for status/stats/index
// output, with an authoritative count and a bounded sample of uncovered paths.
func (c CallCoverage) StatusLines() []string {
	lines := make([]string, 0, len(c.Languages))
	for _, lang := range c.SortedLanguages() {
		lc := c.Languages[lang]
		line := fmt.Sprintf("coverage %s: %s files=%d uncovered=%d", lang, lc.Status, lc.Files, lc.UncoveredCount)
		note := lc.Limitation(lang)
		if c.CallsDiscarded {
			note = "CALLS discarded in degraded graph"
		}
		if note != "" {
			line += " (" + note + ")"
		}
		if lc.UncoveredCount > 0 {
			sample := lc.Uncovered
			if len(sample) > CoverageSampleLimit {
				sample = sample[:CoverageSampleLimit]
			}
			line += " sample=" + strings.Join(sample, ", ")
		}
		lines = append(lines, line)
	}
	return lines
}

// DeadCodeExcludedFiles returns the set of files whose definitions dead_code
// must not report: every uncovered file (uncovered TS/JS/Go, all Python callable
// files, and Ruby files when a degraded graph discarded all CALLS). In the
// normal Ruby partial case Uncovered is empty, so Ruby definitions are kept and
// the static-subset warning applies instead.
func (c CallCoverage) DeadCodeExcludedFiles() map[string]bool {
	out := map[string]bool{}
	for _, lc := range c.Languages {
		for _, p := range lc.Uncovered {
			out[p] = true
		}
	}
	return out
}
