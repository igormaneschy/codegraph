package mcp

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Lordymine/codegraph/internal/buildinfo"
	"github.com/Lordymine/codegraph/internal/index"
)

func TestServer_InitializeReportsBuildIdentity(t *testing.T) {
	req := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}` + "\n"
	var out bytes.Buffer
	srv := NewServer(stubEngine{}, strings.NewReader(req), &out)
	if err := srv.Serve(); err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Result struct {
			ServerInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatal(err)
	}
	want := buildinfo.Version()
	if want == "" {
		t.Fatal("buildinfo.Version() empty")
	}
	if resp.Result.ServerInfo.Version != want {
		t.Fatalf("serverInfo.version=%q, want %q", resp.Result.ServerInfo.Version, want)
	}
}

func TestServer_DetectChangesSurfacesManifestNotice(t *testing.T) {
	notice := "graph analysis identity differs from this codegraph binary: run codegraph index <repo>"
	got := driveNamedToolCall(t, stubEngine{changes: index.Changes{ManifestNotice: notice}}, "detect_changes", `{}`)
	if !strings.Contains(got, "no source changes detected, but "+notice) || strings.Contains(got, "no source or recorded-config changes") {
		t.Fatalf("empty changes with notice=%q", got)
	}
	got = driveNamedToolCall(t, stubEngine{changes: index.Changes{Changed: []string{"a.go"}, ManifestNotice: notice}}, "detect_changes", `{}`)
	if !strings.Contains(got, "note: "+notice) || !strings.Contains(got, "changed\ta.go") {
		t.Fatalf("changed with notice=%q", got)
	}
}
