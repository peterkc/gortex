package graphview

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
)

// gtx-9b859: a contract analysis payload whose owner row names a source
// node the selected core no longer has (a rebase moved or renamed the
// handler while the payload still describes the earlier input) fails the
// checked registry load with the bare ErrContractProjectionIncomplete, the
// "contract projection owner source missing" text the pr_context call
// returned. The same payload over a core that still has the source loads.
func TestContractRegistryOwnerSourceMissingFromSelectedCore(t *testing.T) {
	for _, tc := range []struct {
		name    string
		core    func(source *graph.Node) graph.Reader
		missing bool
	}{
		{name: "source_present", core: func(source *graph.Node) graph.Reader {
			g := graph.New()
			g.AddNode(source)
			return g
		}},
		{name: "source_moved_by_rebase", missing: true, core: func(source *graph.Node) graph.Reader {
			g := graph.New()
			moved := *source
			moved.ID, moved.FilePath = "repo/server/handler.go::serve", "repo/server/handler.go"
			g.AddNode(&moved)
			return g
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t)
			handle, source, _ := isolatedContractPayload(t, s, "/route", true)
			m := newTestMaterializer(s)
			m.contractAttachmentReader = contractAttachmentReadFunc(func(context.Context, graph.ContractAttachmentKey) (*graph.ContractAttachment, error) {
				return &graph.ContractAttachment{RepoPrefix: "repo", CheckoutID: "linked", PayloadGeneration: handle.ViewGeneration(), InputVersion: "v", InputFingerprint: "fp"}, nil
			})
			v, err := m.OpenContractAnalysis(t.Context(), tc.core(source), ContractAnalysisInput{RepoPrefix: "repo", CheckoutID: "linked", InputVersion: "v", InputFingerprint: "fp"})
			require.NoError(t, err, "the attachment opens: nothing checks owner sources before the registry load")
			defer v.Close()

			registry, err := contracts.LoadRegistryFromGraphChecked(t.Context(), v.RegistryReader, contracts.RegistryLoadOptions{RepoPrefix: "repo"})
			if !tc.missing {
				require.NoError(t, err)
				require.Len(t, registry.All(), 1)
				return
			}
			require.Nil(t, registry)
			require.ErrorIs(t, err, graph.ErrContractOwnerSourceMissing)
			require.ErrorIs(t, err, graph.ErrContractProjectionIncomplete)
			require.EqualError(t, err, "contract projection owner source missing")
		})
	}
}
