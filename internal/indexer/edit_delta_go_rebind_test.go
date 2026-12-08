package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
)

func TestEditDeltaRebindsAPackageQualifiedCaller(t *testing.T) {
	builderIsolateGit(t)
	root := builderTempDir(t, "edit-delta-go-rebind")
	builderGit(t, root, "init", "--initial-branch=main")
	const provider = "p/a.go"
	builderWriteTree(t, root, map[string]string{
		"go.mod": "module example.test/m\n\ngo 1.23\n",
		provider: "package p\n\nfunc F(x int) int { return x }\n",
		"q/b.go": "package q\n\nimport \"example.test/m/p\"\n\nfunc Caller() int { return p.F(1) }\n",
	})
	builderGit(t, root, "add", "-A")
	builderGit(t, root, "commit", "-m", "fixture")
	store := builderOpenStore(t, "edit-delta-go-rebind")
	builderIndex(t, store, root)
	const caller = "repo/q/b.go::Caller"
	const target = "repo/p/a.go::F"
	targets := func(g graph.Reader) []string {
		var got []string
		for _, e := range g.GetOutEdges(caller) {
			if e.Kind == graph.EdgeCalls {
				got = append(got, e.To)
			}
		}
		return got
	}
	require.Equal(t, []string{target}, targets(store), "initial binding")

	builder := builderNewBuilder(store)
	core, logs := observer.New(zap.WarnLevel)
	builder.Logger = zap.New(core)
	h := newDirtyChainBuilder(t, builder, store, root, true)
	save := func(src string, depth int) graph.Reader {
		t.Helper()
		builderWriteFile(t, root, provider, src)
		recordLastEditDelta(nil)
		_, _, chain := h.build()
		delta := LastEditDeltaReport()
		require.NotNil(t, delta, "save must build a delta")
		require.Equal(t, []string{provider}, delta.Paths, "only the provider was edited")
		require.Len(t, chain, depth, "restore must stand on the rename, not the initial index")
		return dirtyChainComposed(t, store, chain)
	}
	parked := targets(save("package p\n\nfunc G(x int) int { return x }\n", 1))
	t.Log("rename targets:", parked)
	require.Len(t, parked, 1)
	require.NotEqual(t, target, parked[0], "rename must remove the initial binding")
	logs.TakeAll()

	// Restore F without making the worktree byte-identical to HEAD.
	restored := targets(save("package p\n\nfunc F(x int) int { return x + 1 }\n", 2))
	t.Log("restore targets:", restored)
	for _, w := range logs.FilterMessage("resolver: incoming stub admission refused").All() {
		t.Log(w.Message, w.ContextMap())
	}
	require.Equal(t, []string{target}, restored, "restore must rebind the caller")
}
