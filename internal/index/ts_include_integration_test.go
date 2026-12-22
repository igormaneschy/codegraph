//go:build integration

package index

import (
	"path/filepath"
	"reflect"
	"testing"
)

// TestTSInvalidation_RealResolverIncludeGapCoverage pins the real-resolver
// contract for a restricted tsconfig include: scip-typescript emits documents
// only for config.fileNames, so production files outside include must be
// reported as uncovered rather than silently looking like a complete call graph.
// The name matches CI's ^TestTSInvalidation_RealResolver filter.
func TestTSInvalidation_RealResolverIncludeGapCoverage(t *testing.T) {
	root := securityPhysicalTempDir(t)
	writeSecurityFile(t, root, "package.json", `{"name":"include-gap","version":"1.0.0"}`)
	writeSecurityFile(t, root, "tsconfig.json", `{"compilerOptions":{"target":"es2020","module":"commonjs","strict":true},"include":["index.ts"]}`)
	writeSecurityFile(t, root, "index.ts", "import { helper } from './helper';\nexport function run() { return helper(); }\n")
	writeSecurityFile(t, root, "helper.ts", "export function helper() { return 1; }\n")
	writeSecurityFile(t, root, "extra.ts", "export function extra() { return 2; }\n")
	writeSecurityFile(t, root, "lib/other.ts", "export function other() { return 3; }\n")
	dbPath := filepath.Join(securityPhysicalTempDir(t), "graph.db")

	res, err := RunAtomic(dbPath, root)
	if err != nil {
		t.Fatalf("RunAtomic: %v", err)
	}
	if res.Status != StatusHealthy || res.Reused {
		t.Fatalf("result=%+v, want fresh healthy", res)
	}
	cov, ok := res.Coverage.Languages["ts"]
	if !ok {
		t.Fatalf("missing ts coverage: %+v", res.Coverage)
	}
	wantUncovered := []string{"extra.ts", "helper.ts", "lib/other.ts"}
	if cov.Status != CoverageStatusPartial || cov.Resolver != CoverageResolverSCIP || cov.Files != 4 || cov.UncoveredCount != 3 || !reflect.DeepEqual(cov.Uncovered, wantUncovered) {
		t.Fatalf("ts coverage=%+v, want partial with uncovered %v", cov, wantUncovered)
	}
	manifest, err := ReadManifest(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(manifest.Coverage, res.Coverage) {
		t.Fatalf("manifest coverage=%+v, want %+v", manifest.Coverage, res.Coverage)
	}
}
