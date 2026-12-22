package buildinfo

import (
	"runtime/debug"
	"strings"
	"testing"
)

func TestFromBuildInfo_IdentityAndFallback(t *testing.T) {
	if got := FromBuildInfo(nil).Version(); got != "unknown" {
		t.Fatalf("nil build info version=%q, want unknown", got)
	}
	if got := (Info{}).IdentityLine(); got != "build=unknown" {
		t.Fatalf("unavailable identity line=%q", got)
	}
	bi := &debug.BuildInfo{
		Main:      debug.Module{Path: "github.com/Lordymine/codegraph", Version: "(devel)"},
		GoVersion: "go1.26.0",
		Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "cfed1266f55f2fcb0426e4c8bd1bce76ebafabc2"},
			{Key: "vcs.time", Value: "2026-12-22T00:00:00Z"},
			{Key: "vcs.modified", Value: "true"},
		},
	}
	info := FromBuildInfo(bi)
	if info.Version() != "cfed1266f55f-dirty" {
		t.Fatalf("version=%q, want truncated dirty revision", info.Version())
	}
	line := info.IdentityLine()
	if !strings.Contains(line, "build=cfed1266f55f-dirty") || !strings.Contains(line, "module=github.com/Lordymine/codegraph") || !strings.Contains(line, "go=go1.26.0") {
		t.Fatalf("identity line=%q", line)
	}
	// Module version fallback when VCS metadata is absent.
	mod := FromBuildInfo(&debug.BuildInfo{Main: debug.Module{Path: "example.test/app", Version: "v1.2.3"}, GoVersion: "go1.26.0"})
	if mod.Version() != "v1.2.3" {
		t.Fatalf("module fallback=%q", mod.Version())
	}
	devel := FromBuildInfo(&debug.BuildInfo{Main: debug.Module{Path: "example.test/app", Version: "(devel)"}})
	if devel.Version() != "unknown" {
		t.Fatalf("devel fallback=%q", devel.Version())
	}
	if got := Read().Version(); got == "" {
		t.Fatal("Read().Version() must be non-empty")
	}
}
