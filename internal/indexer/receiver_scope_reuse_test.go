package indexer

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestCapabilityScopeChangeDoesNotReuseIndirectMutation(t *testing.T) {
	g := graph.New()
	caller := receiverScopeNode("caller", graph.KindMethod, "Caller", "Node.java", "java", "before")
	field := receiverScopeNode("field", graph.KindField, "inner", "Field.java", "java", "before")
	g.AddBatch([]*graph.Node{caller, field}, []*graph.Edge{{From: caller.ID, To: "external::Lock", Kind: graph.EdgeCalls,
		FilePath: caller.FilePath, Meta: map[string]any{"recv_field": "inner"}}})
	synthesizeCapabilityEdgesForFiles(g, []string{caller.FilePath})
	out := g.GetOutEdges(caller.ID)
	prior := captureCapabilityPrior([]*incrementalBatchStage{{graphPath: caller.FilePath, priorNodes: []*graph.Node{caller}}},
		incrementalPriorView{outByNode: map[string][]*graph.Edge{caller.ID: out}, nodesByID: map[string]*graph.Node{field.ID: field}}, nil)
	count := func() int {
		n := 0
		for _, edge := range g.GetOutEdges(caller.ID) {
			if edge.Kind == graph.EdgeAccessesField && edge.Meta["indirect"] == true {
				n++
			}
		}
		return n
	}
	if got := count(); got != 1 {
		t.Fatalf("fixture has %d indirect mutations, want 1", got)
	}
	changed := *caller
	changed.Meta = map[string]any{"receiver": "Node", "scope_pkg": "after"}
	g.AddNode(&changed)
	synthesizeCapabilityEdgesForFilesWithPrior(g, prior, []string{caller.FilePath})
	if got := count(); got != 0 {
		t.Fatalf("scope-only edit retained %d mutations of another package's field", got)
	}
}

func TestCapabilityWriteSignatureIncludesReceiverScope(t *testing.T) {
	field := receiverScopeNode("field", graph.KindField, "inner", "Field.java", "java", "before")
	edges := []*graph.Edge{{From: "method", To: field.ID, Kind: graph.EdgeWrites}}
	lookup := func(string) *graph.Node { return field }
	before := capabilityInputSignature(edges, lookup)
	field.Meta["scope_pkg"] = "after"
	if after := capabilityInputSignature(edges, lookup); after == before {
		t.Fatal("field scope changed without changing the capability write signature")
	}
}
