package index

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeRawManifest(t *testing.T, dbPath string, manifest map[string]any) {
	t.Helper()
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ManifestPath(dbPath), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestManifestCompatibility_Classifies(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "graph.db")
	if _, err := RunAtomic(dbPath, root); err != nil {
		t.Fatalf("empty index: %v", err)
	}
	original, err := ReadManifest(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	originalData, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	base := func() map[string]any {
		var raw map[string]any
		if err := json.Unmarshal(originalData, &raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}

	raw := base()
	raw["manifest_version"] = manifestVersion + 1
	writeRawManifest(t, dbPath, raw)
	if got := CheckManifestCompatibility(dbPath); got.Status != ManifestCompatNewer || !strings.Contains(got.Notice, "newer") || strings.Contains(got.Notice, "older") {
		t.Fatalf("newer compat=%+v", got)
	}

	raw = base()
	raw["manifest_version"] = manifestVersion - 1
	writeRawManifest(t, dbPath, raw)
	if got := CheckManifestCompatibility(dbPath); got.Status != ManifestCompatOlder || !strings.Contains(got.Notice, "older") || !strings.Contains(got.Notice, "codegraph index") {
		t.Fatalf("older compat=%+v", got)
	}

	raw = base()
	raw["analysis_version"] = "analysis-different"
	writeRawManifest(t, dbPath, raw)
	if got := CheckManifestCompatibility(dbPath); got.Status != ManifestCompatDifferent || !strings.Contains(got.Notice, "differs") || strings.Contains(got.Notice, "older") {
		t.Fatalf("analysis-different compat=%+v", got)
	}

	raw = base()
	raw["discovery_rule_version"] = "discovery-different"
	writeRawManifest(t, dbPath, raw)
	if got := CheckManifestCompatibility(dbPath); got.Status != ManifestCompatDifferent || !strings.Contains(got.Notice, "differs") {
		t.Fatalf("discovery-different compat=%+v", got)
	}

	// A current-version manifest with empty required identity fields is
	// invalid, not "different".
	for _, field := range []string{"schema_version", "analysis_version", "discovery_rule_version"} {
		raw = base()
		raw[field] = ""
		writeRawManifest(t, dbPath, raw)
		if got := CheckManifestCompatibility(dbPath); got.Status != ManifestCompatInvalid || !strings.Contains(got.Notice, "missing analysis identity") {
			t.Fatalf("empty %s compat=%+v", field, got)
		}
		if manifest, compat := InspectManifest(dbPath); manifest.ManifestVersion != 0 || compat.Status != ManifestCompatInvalid {
			t.Fatalf("InspectManifest empty %s = %+v %+v", field, manifest, compat)
		}
	}

	// Old format (v3) is rejected by ReadManifest and classified as older.
	raw = base()
	raw["manifest_version"] = 3
	delete(raw, "coverage")
	writeRawManifest(t, dbPath, raw)
	if _, err := ReadManifest(dbPath); err == nil || !strings.Contains(err.Error(), "unsupported manifest version") {
		t.Fatalf("ReadManifest old format err=%v", err)
	}
	if got := CheckManifestCompatibility(dbPath); got.Status != ManifestCompatOlder {
		t.Fatalf("old-format compat=%+v", got)
	}

	// Current version missing the required coverage shape.
	raw = base()
	delete(raw, "coverage")
	writeRawManifest(t, dbPath, raw)
	if _, err := ReadManifest(dbPath); err == nil || !strings.Contains(err.Error(), "missing call coverage") {
		t.Fatalf("ReadManifest missing coverage err=%v", err)
	}
	if got := CheckManifestCompatibility(dbPath); got.Status != ManifestCompatInvalid {
		t.Fatalf("missing coverage compat=%+v", got)
	}

	if err := os.WriteFile(ManifestPath(dbPath), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := CheckManifestCompatibility(dbPath); got.Status != ManifestCompatInvalid || !strings.Contains(got.Notice, "malformed") {
		t.Fatalf("malformed compat=%+v", got)
	}

	if err := os.Remove(ManifestPath(dbPath)); err != nil {
		t.Fatal(err)
	}
	if got := CheckManifestCompatibility(dbPath); got.Status != ManifestCompatMissing || !strings.Contains(got.Notice, "missing") {
		t.Fatalf("missing compat=%+v", got)
	}

	// Restore the valid manifest for hygiene.
	if err := writeManifestFile(ManifestPath(dbPath), original); err != nil {
		t.Fatal(err)
	}
	if got := CheckManifestCompatibility(dbPath); got.Status != ManifestCompatOK || got.Notice != "" {
		t.Fatalf("valid compat=%+v", got)
	}
}

func TestValidateCallCoverage(t *testing.T) {
	valid := []CallCoverage{
		{Languages: map[string]LanguageCoverage{}},
		{Languages: map[string]LanguageCoverage{"ts": {Status: CoverageStatusComplete, Resolver: CoverageResolverSCIP, Files: 2, UncoveredCount: 0, Uncovered: []string{}}}},
		{Languages: map[string]LanguageCoverage{"go": {Status: CoverageStatusPartial, Resolver: CoverageResolverGo, Files: 2, UncoveredCount: 1, Uncovered: []string{"b.go"}}}},
		{Languages: map[string]LanguageCoverage{"python": {Status: CoverageStatusNone, Resolver: CoverageResolverNone, Files: 1, UncoveredCount: 1, Uncovered: []string{"a.py"}}}},
		{Languages: map[string]LanguageCoverage{"ruby": {Status: CoverageStatusPartial, Resolver: CoverageResolverRuby, Files: 1, UncoveredCount: 0, Uncovered: []string{}}}},
		{CallsDiscarded: true, Languages: map[string]LanguageCoverage{"ruby": {Status: CoverageStatusPartial, Resolver: CoverageResolverRuby, Files: 1, UncoveredCount: 1, Uncovered: []string{"a.rb"}}}},
	}
	for i, cov := range valid {
		if err := validateCallCoverage(cov); err != nil {
			t.Errorf("valid[%d] rejected: %v", i, err)
		}
	}
	invalid := []CallCoverage{
		{},
		{Languages: map[string]LanguageCoverage{"rust": {Status: CoverageStatusComplete, Resolver: "none"}}},
		{Languages: map[string]LanguageCoverage{"ts": {Status: "weird", Resolver: CoverageResolverSCIP}}},
		{Languages: map[string]LanguageCoverage{"ts": {Status: CoverageStatusPartial, Resolver: CoverageResolverSCIP, Files: 1, UncoveredCount: 2, Uncovered: []string{"a.ts", "b.ts"}}}},
		{Languages: map[string]LanguageCoverage{"ts": {Status: CoverageStatusPartial, Resolver: CoverageResolverSCIP, Files: 2, UncoveredCount: 2, Uncovered: []string{"b.ts", "a.ts"}}}},
		{Languages: map[string]LanguageCoverage{"ts": {Status: CoverageStatusComplete, Resolver: CoverageResolverSCIP, Files: 1, UncoveredCount: 1, Uncovered: []string{"a.ts"}}}},
		{Languages: map[string]LanguageCoverage{"python": {Status: CoverageStatusNone, Resolver: CoverageResolverNone, Files: 2, UncoveredCount: 1, Uncovered: []string{"a.py"}}}},
		{Languages: map[string]LanguageCoverage{"go": {Status: CoverageStatusPartial, Resolver: CoverageResolverGo, Files: 1, UncoveredCount: 1, Uncovered: []string{"/abs/a.go"}}}},
		{Languages: map[string]LanguageCoverage{"go": {Status: CoverageStatusPartial, Resolver: CoverageResolverGo, Files: 1, UncoveredCount: 1, Uncovered: []string{"../a.go"}}}},
		{Languages: map[string]LanguageCoverage{"go": {Status: CoverageStatusPartial, Resolver: CoverageResolverGo, Files: 1, UncoveredCount: 1, Uncovered: []string{""}}}},
		{CallsDiscarded: true, Languages: map[string]LanguageCoverage{"ruby": {Status: CoverageStatusPartial, Resolver: CoverageResolverRuby, Files: 2, UncoveredCount: 1, Uncovered: []string{"a.rb"}}}},
	}
	for i, cov := range invalid {
		if err := validateCallCoverage(cov); err == nil {
			t.Errorf("invalid[%d] accepted: %+v", i, cov)
		}
	}
}

func TestRunAtomic_OldManifestFormatRebuildsWithCoverage(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "graph.db")
	if _, err := RunAtomic(dbPath, root); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(ManifestPath(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	raw["manifest_version"] = 3
	delete(raw, "coverage")
	writeRawManifest(t, dbPath, raw)

	res, err := RunAtomic(dbPath, root)
	if err != nil {
		t.Fatal(err)
	}
	if res.Reused {
		t.Fatal("old manifest format incorrectly took no-op path")
	}
	manifest, err := ReadManifest(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.ManifestVersion != manifestVersion || manifest.Coverage.Languages == nil {
		t.Fatalf("rebuilt manifest=%+v", manifest)
	}
}
