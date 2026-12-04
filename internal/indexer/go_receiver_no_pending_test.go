package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
)

func TestIndex_GoMethodReceiverWithoutPending(t *testing.T) {
	for _, route := range []string{"memory", "shadow", "direct"} {
		t.Run(route, func(t *testing.T) {
			var g graph.Store = graph.New()
			if route != "memory" {
				t.Setenv("GORTEX_SHADOW_MAX_FILES", "100")
				if route == "direct" {
					t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
				}
				g = newFTSStore(t)
			}
			dir := t.TempDir()
			methods := filepath.Join(dir, "methods.go")
			types := filepath.Join(dir, "types.go")
			writeFile(t, methods, "package sample\n\nfunc (owner *MethodOwner) Touch() {}\n")
			writeFile(t, types, "package sample\n\ntype MethodOwner struct{}\n")
			idx := newTestIndexer(g)
			core, logs := observer.New(zap.InfoLevel)
			idx.logger = zap.New(core)
			idx.resolver.SetLogger(idx.logger)
			t.Cleanup(idx.Close)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			decisions := logs.FilterMessage("indexer: shadow-swap decision").All()
			require.Len(t, decisions, 1)
			require.Equal(t, route == "shadow", decisions[0].ContextMap()["shadow_taken"])
			passes := logs.FilterMessage("indexer: resolve pass").All()
			require.Len(t, passes, 1)
			require.Zero(t, passes[0].ContextMap()["pending_scanned"])
			memberTargets := func() []string {
				var targets []string
				for _, e := range g.GetOutEdges("methods.go::MethodOwner.Touch") {
					if e.Kind == graph.EdgeMemberOf {
						targets = append(targets, e.To)
					}
				}
				return targets
			}
			checkOwner := func(stage string) {
				const ownerID = "types.go::MethodOwner"
				owner := g.GetNode(ownerID)
				require.NotNil(t, owner, stage)
				require.Equal(t, graph.KindType, owner.Kind, stage)
				require.Equal(t, []string{ownerID}, memberTargets(), stage)
			}
			checkOwner("cold index")
			save := func(path, content string) {
				logs.TakeAll()
				writeFile(t, path, content)
				require.NoError(t, idx.IndexFile(path))
				passes := logs.FilterMessage("resolver: incremental files phases").All()
				require.Len(t, passes, 1)
				require.Equal(t, "no_pending", passes[0].ContextMap()["outcome"])
			}

			save(methods, "package sample\n\nfunc (owner *MethodOwner) Touch() { /* edited */ }\n")
			checkOwner("method save")

			save(types, "package sample\n\ntype MethodOwner struct{}\ntype Other struct{}\n")
			require.NotNil(t, g.GetNode("types.go::Other"))
			checkOwner("type save")

			save(types, "package sample\n\ntype Other struct{}\n")
			require.NotNil(t, g.GetNode("methods.go::MethodOwner.Touch"))
			require.Nil(t, g.GetNode("types.go::MethodOwner"))
			require.Empty(t, memberTargets(), "removing the owner must not carry its old edge")
		})
	}
}
