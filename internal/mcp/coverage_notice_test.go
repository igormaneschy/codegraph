package mcp

import (
	"strings"
	"testing"

	"github.com/Lordymine/codegraph/internal/query"
)

func TestServer_PrependsCoverageNoticeForCallTools(t *testing.T) {
	page := query.RefPage{Generation: "gen", Cursor: "-", Notice: "call coverage: ts/js partial — 1 uncovered file"}
	for _, tool := range []string{"callers", "callees", "neighbors", "dead_code", "similar"} {
		args := `{"qualified_name":"a.go.fn"}`
		if tool == "dead_code" || tool == "similar" {
			args = `{}`
			if tool == "similar" {
				args = `{"qualified_name":"a.go.fn"}`
			}
		}
		got := driveNamedToolCall(t, stubEngine{page: page, notice: page.Notice}, tool, args)
		if !strings.HasPrefix(got, page.Notice+"\n\n") {
			t.Errorf("%s did not prepend coverage notice: %q", tool, got)
		}
	}
}
