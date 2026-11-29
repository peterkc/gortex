package store_pebble

import (
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRebuildContractHeldCallableSignatureGuards(t *testing.T) {
	for _, mode := range []string{"before cut", "wrong requested kind", "wrong name", "wrong kind", "wrong ID", "empty receipt", "valid"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			b := newBuild(t, FullProfile)
			const file, id, name, signature = "held.py", "held.py::Read", "Read", "func Read() Payload"
			n := &graph.Node{ID: id, FilePath: file, Name: name, Kind: graph.KindFunction, Language: "python", StartLine: 1, Meta: map[string]any{"signature": signature}}
			facts := ParseFacts{EffectiveLanguage: "python", File: graph.FileMetaRow{FilePath: file, NodeCount: 1}, Nodes: []*graph.Node{n}}
			require.NoError(t, b.AddRebuildDeferredFile("", facts, func(string) (bool, error) { return true, nil }))
			view := b.RebuildView()
			if mode == "before cut" {
				_, _, err := view.RebuildHeldCallableSignature(ctx, id, name, graph.KindFunction)
				require.ErrorIs(t, err, ErrRebuildLinkIsolation)
				return
			}
			require.NoError(t, b.IsolateRebuildLinks(ctx))
			read := func(id, name string, kind graph.NodeKind) (string, string, error) {
				return view.RebuildHeldCallableSignature(ctx, id, name, kind)
			}
			switch mode {
			case "wrong requested kind":
				_, _, err := read(id, name, graph.KindType)
				require.ErrorIs(t, err, ErrRebuildLinkIsolation)
			case "wrong name":
				_, _, err := read(id, "Other", graph.KindFunction)
				require.ErrorContains(t, err, "held callable name or identity differs from capture")
			case "wrong kind":
				_, _, err := read(id, name, graph.KindMethod)
				require.ErrorContains(t, err, "held callable name or identity differs from capture")
			case "wrong ID":
				raw, err := pendingGet(b.pending, rebuildHoldoutKey('n', pendingNodeKey(id)), copyValue)
				require.NoError(t, err)
				const wrong = "held.py::Other"
				require.NoError(t, b.pending.Set(rebuildHoldoutKey('n', pendingNodeKey(wrong)), raw, pebble.NoSync))
				_, _, err = read(wrong, name, graph.KindFunction)
				require.ErrorContains(t, err, "held callable name or identity differs from capture")
			case "empty receipt":
				key := rebuildHoldoutKey('n', pendingNodeKey(id))
				raw, err := pendingGet(b.pending, key, copyValue)
				require.NoError(t, err)
				d := recordCursor{buf: raw}
				require.NotEmpty(t, d.str())
				require.NoError(t, d.err)
				require.NoError(t, b.pending.Set(key, append([]byte{0}, d.buf...), pebble.NoSync))
				_, _, err = read(id, name, graph.KindFunction)
				require.ErrorContains(t, err, "held callable without receipt")
			case "valid":
				got, language, err := read(id, name, graph.KindFunction)
				require.NoError(t, err)
				require.Equal(t, signature, got)
				require.Equal(t, "python", language)
			}
		})
	}
}
