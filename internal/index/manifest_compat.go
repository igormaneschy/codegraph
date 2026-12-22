package index

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/Lordymine/codegraph/internal/securefile"
)

// Manifest compatibility statuses. They are deliberately distinct: a graph
// written by a newer binary is not "older", and an unreadable/malformed manifest
// is not evidence of anything about the graph's age.
const (
	ManifestCompatOK         = "ok"
	ManifestCompatOlder      = "older"
	ManifestCompatNewer      = "newer"
	ManifestCompatDifferent  = "different"
	ManifestCompatMissing    = "missing"
	ManifestCompatUnreadable = "unreadable"
	ManifestCompatInvalid    = "invalid"
)

// ManifestCompatibility is the actionable verdict for whether the graph's
// manifest identity matches this binary.
type ManifestCompatibility struct {
	Status string `json:"status"`
	Notice string `json:"notice,omitempty"`
}

func manifestCompatibilityNotice(status, notice string) ManifestCompatibility {
	return ManifestCompatibility{Status: status, Notice: notice}
}

// ManifestCompatibilityFor compares a decoded manifest's format and analysis
// identity with this binary without assuming direction for differing analysis
// versions.
func ManifestCompatibilityFor(m Manifest) ManifestCompatibility {
	switch {
	case m.ManifestVersion > manifestVersion:
		return manifestCompatibilityNotice(ManifestCompatNewer,
			fmt.Sprintf("graph manifest version %d is newer than this codegraph binary supports (%d): upgrade codegraph or reindex this repository with a compatible binary", m.ManifestVersion, manifestVersion))
	case m.ManifestVersion < manifestVersion:
		return manifestCompatibilityNotice(ManifestCompatOlder,
			fmt.Sprintf("graph manifest version %d is older than this codegraph binary's (%d): run codegraph index <repo> (or MCP refresh) to rebuild the graph with this binary", m.ManifestVersion, manifestVersion))
	case m.SchemaVersion == "" || m.AnalysisVersion == "" || m.DiscoveryRuleVersion == "":
		return manifestCompatibilityNotice(ManifestCompatInvalid,
			"graph manifest is missing analysis identity: run codegraph index <repo> (or MCP refresh) to rebuild the graph")
	case m.SchemaVersion != graphSchemaVersion || m.AnalysisVersion != analysisVersion || m.DiscoveryRuleVersion != discoveryRuleVersion:
		return manifestCompatibilityNotice(ManifestCompatDifferent,
			fmt.Sprintf("graph analysis identity differs from this codegraph binary (manifest schema=%s analysis=%s discovery=%s; binary schema=%s analysis=%s discovery=%s): run codegraph index <repo> (or MCP refresh) to rebuild the graph",
				m.SchemaVersion, m.AnalysisVersion, m.DiscoveryRuleVersion,
				graphSchemaVersion, analysisVersion, discoveryRuleVersion))
	}
	return ManifestCompatibility{Status: ManifestCompatOK}
}

// CheckManifestCompatibility classifies the sidecar on disk against this binary.
// It never prints or returns the manifest path (which contains the user's cache
// directory): callers get an actionable notice instead.
func CheckManifestCompatibility(dbPath string) ManifestCompatibility {
	_, compat := InspectManifest(dbPath)
	return compat
}

// InspectManifest reads, classifies and validates the sidecar in one pass. When
// compat is ok the returned Manifest is the validated snapshot; otherwise it is
// zero and compat.Notice is always non-empty.
func InspectManifest(dbPath string) (Manifest, ManifestCompatibility) {
	data, err := securefile.ReadFile(ManifestPath(dbPath))
	if err != nil {
		if os.IsNotExist(err) {
			return Manifest{}, manifestCompatibilityNotice(ManifestCompatMissing,
				"graph manifest is missing: run codegraph index <repo> (or MCP refresh) to build the graph before trusting changes, callers or dead_code")
		}
		return Manifest{}, manifestCompatibilityNotice(ManifestCompatUnreadable,
			"graph manifest is unreadable: run codegraph index <repo> (or MCP refresh) to rebuild the graph")
	}
	var raw struct {
		ManifestVersion      int    `json:"manifest_version"`
		SchemaVersion        string `json:"schema_version"`
		AnalysisVersion      string `json:"analysis_version"`
		DiscoveryRuleVersion string `json:"discovery_rule_version"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return Manifest{}, manifestCompatibilityNotice(ManifestCompatInvalid,
			"graph manifest is malformed or unreadable: run codegraph index <repo> (or MCP refresh) to rebuild the graph")
	}
	if raw.ManifestVersion == 0 {
		return Manifest{}, manifestCompatibilityNotice(ManifestCompatInvalid,
			"graph manifest is missing its version: run codegraph index <repo> (or MCP refresh) to rebuild the graph")
	}
	compat := ManifestCompatibilityFor(Manifest{
		ManifestVersion:      raw.ManifestVersion,
		SchemaVersion:        raw.SchemaVersion,
		AnalysisVersion:      raw.AnalysisVersion,
		DiscoveryRuleVersion: raw.DiscoveryRuleVersion,
	})
	if compat.Status != ManifestCompatOK {
		return Manifest{}, compat
	}
	manifest, err := decodeAndValidateManifest(dbPath, data)
	if err != nil {
		return Manifest{}, manifestCompatibilityNotice(ManifestCompatInvalid,
			"graph manifest is invalid or does not match the adjacent graph: run codegraph index <repo> (or MCP refresh) to rebuild the graph")
	}
	return manifest, ManifestCompatibility{Status: ManifestCompatOK}
}
