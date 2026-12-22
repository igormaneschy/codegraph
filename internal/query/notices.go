package query

import (
	"fmt"
	"strings"

	"github.com/Lordymine/codegraph/internal/graph"
	"github.com/Lordymine/codegraph/internal/index"
)

const coverageUnavailableNotice = "call coverage unavailable (graph manifest missing or unreadable): callers/callees/dead_code may miss edges; run codegraph index (or MCP refresh) to rebuild the graph"

// CallCoverage returns the coverage captured with the served manifest.
func (e *Engine) CallCoverage() (index.CallCoverage, error) {
	if e.manifestErr != nil {
		return index.CallCoverage{}, e.manifestErr
	}
	return e.manifest.Coverage, nil
}

func stringProp(props map[string]any, key string) string {
	if v, ok := props[key].(string); ok {
		return v
	}
	return ""
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// neighborNotice returns the one-line coverage notice for callers/callees/
// neighbors/similar, or "" when the target's language is fully covered. It is
// computed from the manifest captured with the served generation.
func (e *Engine) neighborNotice(tool string, node graph.Node) string {
	if e.manifestErr != nil {
		return coverageUnavailableNotice
	}
	cov := e.manifest.Coverage
	if cov.Languages == nil {
		return coverageUnavailableNotice
	}
	if cov.CallsDiscarded {
		return degradedCallsNotice(tool)
	}
	lang := stringProp(node.Props, "lang")
	if lang == "" {
		if l, ok := index.LangForPath(node.FilePath); ok {
			lang = string(l)
		}
	}
	fc := cov.Family(lang)
	if !fc.Present {
		return ""
	}
	targetUncovered := containsString(fc.Uncovered, node.FilePath)
	if fc.Status == index.CoverageStatusComplete && !targetUncovered {
		return ""
	}
	return coverageQueryNotice(fc, node.FilePath, targetUncovered, tool)
}

func degradedCallsNotice(tool string) string {
	return fmt.Sprintf("call coverage: CALLS were discarded in a degraded graph (resolver failed): %s results are not authoritative — fix the resolver failure and reindex", tool)
}

func coverageQueryNotice(fc index.CoverageFamily, file string, targetUncovered bool, tool string) string {
	if fc.Status == index.CoverageStatusNone || fc.Kind == "ruby" {
		return coverageLanguageNotice(fc, tool)
	}
	if targetUncovered {
		return coverageTargetUncoveredNotice(fc, file, tool)
	}
	return coveragePartialNotice(fc, tool)
}

func coverageLanguageNotice(fc index.CoverageFamily, tool string) string {
	switch fc.Kind {
	case "python":
		return fmt.Sprintf("call coverage: %s %s — %s: %s results are not authoritative", fc.Label, fc.Status, fc.Limitation(), tool)
	case "ruby":
		return fmt.Sprintf("call coverage: %s %s — %s: %s may be incomplete", fc.Label, fc.Status, fc.Limitation(), tool)
	default:
		return fmt.Sprintf("call coverage: %s %s — %s: %s may be empty or incomplete%s%s", fc.Label, fc.Status, fc.Limitation(), tool, callerHint(fc, tool), actionSuffix(fc))
	}
}

func coveragePartialNotice(fc index.CoverageFamily, tool string) string {
	return fmt.Sprintf("call coverage: %s partial — %d uncovered file(s); %s: %s may be incomplete%s%s",
		fc.Label, fc.UncoveredCount, fc.Limitation(), tool, callerHint(fc, tool), actionSuffix(fc))
}

func coverageTargetUncoveredNotice(fc index.CoverageFamily, file, tool string) string {
	return fmt.Sprintf("call coverage: target file %s is uncovered (%s partial — %d uncovered file(s); %s): %s may be incomplete%s%s",
		file, fc.Label, fc.UncoveredCount, fc.Limitation(), tool, callerHint(fc, tool), actionSuffix(fc))
}

func callerHint(fc index.CoverageFamily, tool string) string {
	if tool == "callers" && (fc.Kind == "ts" || fc.Kind == "go") && fc.UncoveredCount > 0 {
		return "; callers may sit in uncovered files"
	}
	return ""
}

func actionSuffix(fc index.CoverageFamily) string {
	if action := fc.Action(); action != "" {
		return " — " + action
	}
	return ""
}

// deadCodeCoverage returns the dead_code coverage notice and the file set whose
// definitions must be excluded: every uncovered file (uncovered TS/JS/Go, all
// Python callable files, and Ruby files when CALLS were discarded).
func (e *Engine) deadCodeCoverage() (string, map[string]bool) {
	if e.manifestErr != nil {
		return coverageUnavailableNotice, nil
	}
	cov := e.manifest.Coverage
	if cov.Languages == nil {
		return coverageUnavailableNotice, nil
	}
	excluded := cov.DeadCodeExcludedFiles()
	if !cov.Incomplete() && len(excluded) == 0 && !cov.CallsDiscarded {
		return "", excluded
	}
	var parts []string
	if cov.CallsDiscarded {
		parts = append(parts, "CALLS were discarded in a degraded graph")
	}
	if len(excluded) > 0 {
		parts = append(parts, fmt.Sprintf("excluded definitions in %d uncovered file(s)", len(excluded)))
	}
	rubyPartial := false
	for lang, lc := range cov.Languages {
		if index.Lang(lang) == index.LangRuby && lc.Status != index.CoverageStatusComplete {
			rubyPartial = true
		}
	}
	if rubyPartial {
		parts = append(parts, "Ruby CALLS are a static subset")
	}
	if len(parts) == 0 {
		parts = append(parts, "call coverage is incomplete")
	}
	return "dead_code coverage: " + strings.Join(parts, "; ") +
		"; any candidate shown may still be called from an uncovered file or, for Ruby, outside the static subset", excluded
}

// architectureCoverageNotice returns one short line for get_architecture when
// call coverage is incomplete, or "" when every present language is complete.
func (e *Engine) architectureCoverageNotice() string {
	if e.manifestErr != nil {
		return "coverage: unavailable (graph manifest missing or unreadable) — callers/callees/dead_code may be incomplete"
	}
	cov := e.manifest.Coverage
	if cov.Languages == nil {
		return "coverage: unavailable (manifest has no call coverage) — callers/callees/dead_code may be incomplete"
	}
	if cov.CallsDiscarded {
		return "coverage: CALLS were discarded in a degraded graph — callers/callees/dead_code may be incomplete"
	}
	if !cov.Incomplete() {
		return ""
	}
	var parts []string
	for _, lang := range cov.SortedLanguages() {
		lc := cov.Languages[lang]
		if lc.Status == index.CoverageStatusComplete {
			continue
		}
		part := fmt.Sprintf("%s %s", lang, lc.Status)
		if lc.UncoveredCount > 0 {
			part += fmt.Sprintf(" (%d uncovered)", lc.UncoveredCount)
		}
		if note := lc.Limitation(lang); note != "" {
			part += " [" + note + "]"
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return ""
	}
	return "coverage: " + strings.Join(parts, ", ") + " — callers/callees/dead_code may be incomplete"
}
