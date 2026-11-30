package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// callSitesSource is a file whose A calls the in-repo B on two lines. edit
// "" is the indexed form; "after" adds a statement after both calls, "move"
// puts a statement between them, so the second call moves down a line.
func callSitesSource(edit string) string {
	body := "\tx := B()\n\ty := B()\n"
	switch edit {
	case "after":
		body += "\tx++\n"
	case "move":
		body = "\tx := B()\n\tx++\n\ty := B()\n"
	}
	return "package ab\n\n// B is called twice.\nfunc B() int { return 1 }\n\n// A calls B on two lines.\nfunc A() int {\n" + body + "\treturn x + y\n}\n"
}

// callSiteEdges renders A's calls edges to B, one row per edge: line,
// confidence, origin, confidence label and the provider's confirmation meta.
func callSiteEdges(r graph.Reader) []string {
	var out []string
	for _, e := range r.AllEdges() {
		if e == nil || e.Kind != graph.EdgeCalls || !strings.HasSuffix(e.From, "ab/ab.go::A") || !strings.HasSuffix(e.To, "ab/ab.go::B") {
			continue
		}
		out = append(out, fmt.Sprintf("line %d conf %.2f origin %s label %s semantic_source %v confirmed_from_origin %v",
			e.Line, e.Confidence, e.Origin, e.ConfidenceLabel, e.Meta["semantic_source"], e.Meta["confirmed_from_origin"]))
	}
	slices.Sort(out)
	return out
}

// Given a Go repo whose A calls the in-repo B on two lines, indexed with
// the go/types pass, when A's body changes in a chained child layer (a
// statement after both calls, or one between them, which moves the second
// call down a line), then A's calls edges to B, per line (confidence,
// origin, confidence label, confirmation meta), equal those of a clean index
// plus go/types pass of the edited source.
func TestDirtyChainChildKeepsPerSiteCallConfirmation(t *testing.T) {
	for _, edit := range []string{"after", "move"} {
		for _, handleRoots := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/handleRoots=%v", edit, handleRoots), func(t *testing.T) {
				tree := semanticBindingTree()
				tree["ab/ab.go"] = callSitesSource("")
				f, c, mgr := semanticGoChainFixture(t, tree, handleRoots)
				coordinatorReconcile(t, c)
				base := chainMaterialize(t, f)
				t.Logf("indexed: %v", callSiteEdges(base.Reader))
				base.Close()

				// A direct chain root, as in TestDirtyChainChildRunsSemanticEnrichment.
				for i := 0; i < 8; i++ {
					semanticWriteUnit(t, f.worktree, accumulatedDirtyIndependent, i, true)
				}
				if root := coordinatorReconcile(t, c); root.DirtyParentGenerationID != 0 || !goTypesRan(root.DirtyWork) {
					t.Fatalf("chain root = %+v, want a direct build that ran go/types", root)
				}

				if err := os.WriteFile(filepath.Join(f.worktree, "ab", "ab.go"), []byte(callSitesSource(edit)), 0o644); err != nil {
					t.Fatal(err)
				}
				child := coordinatorReconcile(t, c)
				if child.DirtyParentGenerationID == 0 || !goTypesRan(child.DirtyWork) {
					t.Fatalf("edit = %+v, want a chained build that ran go/types", child)
				}

				view := chainMaterialize(t, f)
				defer view.Close()
				clean := builderOpenStore(t, "call-sites-clean")
				semanticIndexOver(mgr, builderGoRegistry)(t, clean, f.worktree)
				served, want := callSiteEdges(view.Reader), callSiteEdges(clean)
				t.Logf("served: %v", served)
				t.Logf("clean:  %v", want)
				if !slices.Equal(served, want) {
					t.Errorf("A's calls to B differ from a clean index:\n  served %v\n  clean  %v", served, want)
				}
			})
		}
	}
}

// Given the same repo indexed without a semantic pass, so both of A's calls
// to B are the same heuristic bind, when A's body changes in a chained child
// layer, then A's calls edges to B equal those of a clean index: the reuse
// key is not poisoned, and both sites keep their bind
// (TestReuseCaptureKeepsOneBindPerKeyOnlyWhenEverySiteAgrees pins the reuse
// count).
func TestDirtyChainChildKeepsIdenticalCallSitesWithoutSemanticPass(t *testing.T) {
	for _, edit := range []string{"after", "move"} {
		t.Run(edit, func(t *testing.T) {
			tree := semanticBindingTree()
			tree["ab/ab.go"] = callSitesSource("")
			index := semanticIndexOver(nil, builderGoRegistry)
			f := newCoordinatorFixtureIndexedBy(t, tree, index)
			c := f.inertCoordinator(t, CheckoutCoordinatorConfig{Builder: builderNewBuilderOver(f.store, builderGoRegistry)})
			c.compaction.quiet = -1
			coordinatorReconcile(t, c)
			for i := 0; i < 8; i++ {
				semanticWriteUnit(t, f.worktree, accumulatedDirtyIndependent, i, true)
			}
			coordinatorReconcile(t, c)
			if err := os.WriteFile(filepath.Join(f.worktree, "ab", "ab.go"), []byte(callSitesSource(edit)), 0o644); err != nil {
				t.Fatal(err)
			}
			if child := coordinatorReconcile(t, c); child.DirtyParentGenerationID == 0 {
				t.Fatalf("edit = %+v, want a chained build", child)
			}
			view := chainMaterialize(t, f)
			defer view.Close()
			clean := builderOpenStore(t, "call-sites-plain-clean")
			index(t, clean, f.worktree)
			served, want := callSiteEdges(view.Reader), callSiteEdges(clean)
			t.Logf("served: %v", served)
			if len(want) != 2 || !slices.Equal(served, want) {
				t.Errorf("A's calls to B: served %v, clean %v (want two equal heuristic sites)", served, want)
			}
		})
	}
}
