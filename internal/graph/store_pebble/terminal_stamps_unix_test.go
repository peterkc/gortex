//go:build darwin || linux

package store_pebble

import (
	"github.com/zzet/gortex/internal/graph"
	"testing"
)

func TestTerminalStampsSurviveSeal(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "terminal-stamps", "V1"), "One")
	s := b.Store.(*store)
	e := s.GetOutEdges("R:a")[0]
	e.Meta["resolve_terminal"] = true
	e.Meta["resolve_terminal_reason"] = "resolved"
	s.PersistEdgeTerminalStamps([]*graph.Edge{e})
	publishBuild(t, c, b, changesFor(b.Version))
	got := mustPin(t, c).Reader.GetOutEdges("R:a")[0]
	if got.Meta["resolve_terminal"] != true || got.Meta["resolve_terminal_reason"] != "resolved" {
		t.Fatalf("seal lost terminal stamps=%+v", got.Meta)
	}
}
