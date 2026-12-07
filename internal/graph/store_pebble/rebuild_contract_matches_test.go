package store_pebble

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
)

func TestRebuildContractMatchPolicy(t *testing.T) {
	makeRecord := func(id, symbol string, role contracts.Role) contracts.Contract {
		return contracts.Contract{ID: id, SymbolID: symbol, Role: role,
			Type: contracts.ContractHTTP, RepoPrefix: "repo", WorkspaceID: "ws", ProjectID: "project", FilePath: "site.go", Line: 12}
	}
	c, p := makeRecord("http::GET::/items", "client", contracts.RoleConsumer), makeRecord("http::GET::/items", "handler", contracts.RoleProvider)
	b, err := OpenBuild(t.TempDir(), FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	check := func(t *testing.T, records []contracts.Contract, want ...[2]string) RebuildContractMatchStats {
		t.Helper()
		var pairs [][2]string
		var stats RebuildContractMatchStats
		err := b.WithRebuildContractRecords(t.Context(), func(r *RebuildContractRecords) error {
			for _, c := range records {
				if err := r.AddMatchRecord(c); err != nil {
					return err
				}
			}
			var err error
			stats, err = r.VisitMatchEdges(func(e *graph.Edge, repo string) error {
				require.Equal(t, "repo", repo)
				pairs = append(pairs, [2]string{e.From, e.To})
				return nil
			})
			return err
		})
		require.NoError(t, err, "valid scoped records must not refuse")
		require.ElementsMatch(t, want, pairs, "exact selected pairs")
		return stats
	}
	pair := [2]string{"client", "handler"}
	t.Run("duplicate-target-and-multiple-consumers", func(t *testing.T) {
		duplicate, next := p, c
		duplicate.FilePath = "other.go"
		next.SymbolID = "clientTwo"
		stats := check(t, []contracts.Contract{p, next, duplicate, c}, pair, [2]string{"clientTwo", "handler"})
		require.Equal(t, 4, stats.ExactBucketMax)
	})
	t.Run("distinct-targets-stay-unresolved", func(t *testing.T) {
		other := p
		other.SymbolID = "otherHandler"
		check(t, []contracts.Contract{p, c, other})
	})
	for _, name := range []string{"repo", "workspace", "project"} {
		t.Run("different-"+name, func(t *testing.T) {
			other := p
			switch name {
			case "repo":
				other.RepoPrefix = "foreign"
			case "workspace":
				other.WorkspaceID = "foreign"
			case "project":
				other.ProjectID = "foreign"
			}
			check(t, []contracts.Contract{c, other})
		})
	}
	for _, name := range []string{"empty-consumer", "empty-provider", "self"} {
		t.Run(name, func(t *testing.T) {
			consumer, provider := c, p
			switch name {
			case "empty-consumer":
				consumer.SymbolID = ""
				check(t, []contracts.Contract{consumer, provider})
			case "empty-provider":
				provider.SymbolID = ""
				check(t, []contracts.Contract{consumer, provider, p}, pair)
			case "self":
				provider.SymbolID = c.SymbolID
				check(t, []contracts.Contract{consumer, provider, p}, pair)
			}
		})
	}
	rpc := func(id, symbol string, role contracts.Role, service, method string) contracts.Contract {
		r := makeRecord(id, symbol, role)
		r.Type = contracts.ContractGRPC
		r.Meta = map[string]any{"service": service, "method": method}
		return r
	}
	t.Run("exact-method-with-service-registration", func(t *testing.T) {
		c := rpc("grpc::v1.Items::Get", "client", contracts.RoleConsumer, "v1.Items", "Get")
		p := rpc(c.ID, "handler", contracts.RoleProvider, "v1.Items", "Get")
		reg := rpc("grpc::Items", "register", contracts.RoleProvider, "Items", "")
		stats := check(t, []contracts.Contract{reg, c, p}, pair)
		require.Equal(t, 3, stats.RPCServiceMax)
		require.Equal(t, 1, stats.ServiceProviders)
		require.Zero(t, stats.ServiceConsumers)
	})
	t.Run("service-client-outside-coverage", func(t *testing.T) {
		c := rpc("grpc::v1.Items", "client", contracts.RoleConsumer, "v1.Items", "")
		p := rpc("grpc::Items::Get", "handler", contracts.RoleProvider, "Items", "Get")
		other := rpc("grpc::Items::Put", "handlerTwo", contracts.RoleProvider, "Items", "Put")
		stats := check(t, []contracts.Contract{c, p, other})
		require.Equal(t, 1, stats.ServiceConsumers, "count one excluded client site, not two candidate pairs")
		require.Zero(t, stats.ServiceProviders)
	})
	t.Run("canonical-method-from-captured-metadata", func(t *testing.T) {
		c := rpc("grpc::fallback::no", "client", contracts.RoleConsumer, "v1.Items", "get")
		p := rpc("thrift::different::spelling", "handler", contracts.RoleProvider, "Items", "Get")
		p.Type = contracts.ContractThrift
		other := rpc("grpc::Items::Put", "otherMethod", contracts.RoleProvider, "Items", "Put")
		check(t, []contracts.Contract{c, p, other}, pair)
		// Both buckets have an exact counterpart, so neither side is a
		// canonical orphan. A symbol-less exact still consumes its bucket.
		unbound := rpc(c.ID, "", contracts.RoleProvider, "Items", "Get")
		neutral := rpc(p.ID, "neutral", contracts.RoleConsumer, "Items", "Get")
		check(t, []contracts.Contract{c, p, other, unbound, neutral}, [2]string{"neutral", "handler"})
	})
	t.Run("already-joined-provider-is-not-replayed", func(t *testing.T) {
		orphan := rpc("grpc::v1.Items::Get", "client", contracts.RoleConsumer, "v1.Items", "Get")
		exact := rpc("grpc::Items::Get", "exact", contracts.RoleConsumer, "Items", "Get")
		winner := rpc(exact.ID, "winner", contracts.RoleProvider, "Items", "Get")
		orphanProvider := rpc("grpc::v2.Items::Get", "handler", contracts.RoleProvider, "v2.Items", "Get")
		// The orphan consumer joins both provider symbols and stays
		// unresolved. Its join still prevents the orphan provider from
		// replaying onto the exact consumer and spoiling its winner.
		check(t, []contracts.Contract{orphan, exact, winner, orphanProvider}, [2]string{"exact", "winner"})
	})
	t.Run("trpc-canonical-and-ambiguous", func(t *testing.T) {
		c := makeRecord("trpc::client.get", "client", contracts.RoleConsumer)
		p := makeRecord("trpc::server.Get", "handler", contracts.RoleProvider)
		other := makeRecord("trpc::backup.Get", "otherRouter", contracts.RoleProvider)
		c.Type, p.Type, other.Type = contracts.ContractTRPC, contracts.ContractTRPC, contracts.ContractTRPC
		foreign := other
		foreign.RepoPrefix = "foreign"
		check(t, []contracts.Contract{c, p, foreign}, pair)
		check(t, []contracts.Contract{c, p, other})
		c.ID = p.ID
		check(t, []contracts.Contract{c, p, other}, pair)
	})
}

func TestRebuildContractMatchEndpointProof(t *testing.T) {
	b, err := OpenBuild(t.TempDir(), FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	consumer := &graph.Node{ID: "c.go::Call", Name: "Call", Kind: graph.KindFunction, FilePath: "c.go", Language: "go", StartLine: 2}
	provider := &graph.Node{ID: "p.go::Serve", Name: "Serve", Kind: graph.KindFunction, FilePath: "p.go", Language: "go", StartLine: 2}
	e := &graph.Edge{From: consumer.ID, To: provider.ID, Kind: graph.EdgeMatches, FilePath: "c.go", Line: 3,
		Origin: graph.OriginASTResolved, Confidence: 1, ConfidenceLabel: "EXTRACTED"}
	b.AddNode(consumer)
	require.NoError(t, b.WithRebuildContractRecords(t.Context(), func(r *RebuildContractRecords) error {
		present, err := r.RememberMatchEndpoints(e, "")
		require.NoError(t, err)
		require.False(t, present, "absence before selection is unresolved")
		b.AddNode(provider)
		require.ErrorContains(t, b.checkMatchEndpoints(nil, e), "missing selected endpoint proof")
		t.Run("rejects-bad-payload", func(t *testing.T) {
			wrong := *e
			wrong.Confidence = 0.5
			_, err := r.RememberMatchEndpoints(&wrong, "")
			require.ErrorContains(t, err, "invalid cold contract match payload")
		})
		t.Run("rejects-foreign-declaration", func(t *testing.T) {
			foreign := *provider
			foreign.ID = "foreign/p.go::Serve"
			foreign.FilePath = "foreign/p.go"
			foreign.RepoPrefix = "foreign"
			b.AddNode(&foreign)
			wrong := *e
			wrong.To = foreign.ID
			_, err := r.RememberMatchEndpoints(&wrong, "")
			require.ErrorContains(t, err, "invalid contract match endpoint")
		})
		present, err = r.RememberMatchEndpoints(e, "")
		require.NoError(t, err)
		require.True(t, present)
		seenDecode := false
		budget := &contractsSealBudget{limit: contractsSealWorkspaceBytes, rowLimit: contractsSealRowBytes, report: func(c ContractsSealCut) {
			seenDecode = c.Name == "decode-overlap-match-node" && c.Decode != nil && c.Decode.ChargedBytes > 0
		}}
		require.NoError(t, b.checkMatchEndpoints(budget, e))
		require.True(t, seenDecode, "selected Match proof must use a charged decode")
		require.Zero(t, budget.used)
		moved := *provider
		moved.StartLine++
		b.AddNode(&moved)
		require.ErrorContains(t, b.checkMatchEndpoints(budget, e), "endpoint or payload changed")
		require.Zero(t, budget.used)
		return nil
	}))
}

func TestRebuildContractMatchColdPayloadGuards(t *testing.T) {
	base := graph.Edge{From: "c.go::Call", To: "p.go::Serve", Kind: graph.EdgeMatches,
		FilePath: "c.go", Line: 3, Origin: graph.OriginASTResolved, Confidence: 1, ConfidenceLabel: "EXTRACTED"}
	require.NoError(t, checkColdMatchPayload(&base))
	for _, tc := range []struct {
		name   string
		change func(*graph.Edge)
	}{
		{"kind", func(e *graph.Edge) { e.Kind = graph.EdgeCalls }},
		{"empty-source", func(e *graph.Edge) { e.From = "" }},
		{"empty-target", func(e *graph.Edge) { e.To = "" }},
		{"self", func(e *graph.Edge) { e.To = e.From }},
		{"empty-file", func(e *graph.Edge) { e.FilePath = "" }},
		{"line", func(e *graph.Edge) { e.Line = 0 }},
		{"cross-repo", func(e *graph.Edge) { e.CrossRepo = true }},
		{"meta", func(e *graph.Edge) { e.Meta = map[string]any{} }},
		{"origin", func(e *graph.Edge) { e.Origin = "" }},
		{"confidence", func(e *graph.Edge) { e.Confidence = 0.5 }},
		{"confidence-label", func(e *graph.Edge) { e.ConfidenceLabel = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := base
			tc.change(&e)
			require.ErrorContains(t, checkColdMatchPayload(&e), "invalid cold contract match payload")
		})
	}
}

func TestRebuildContractMatchDeclarationGuards(t *testing.T) {
	repo := "repo"
	base := graph.Node{ID: "p.go::Serve", Kind: graph.KindFunction, FilePath: "p.go", RepoPrefix: repo}
	require.NoError(t, checkMatchDeclaration(&base, base.ID, &repo))
	for _, tc := range []struct {
		name   string
		id     string
		change func(*graph.Node)
	}{
		{"different-id", "p.go::Other", nil},
		{"empty-file", base.ID, func(n *graph.Node) { n.FilePath = "" }},
		{"builtin-kind", base.ID, func(n *graph.Node) { n.Kind = graph.KindBuiltin }},
		{"file-kind", base.ID, func(n *graph.Node) { n.Kind = graph.KindFile }},
		{"contract-kind", base.ID, func(n *graph.Node) { n.Kind = graph.KindContract }},
		{"proxy-node", base.ID, func(n *graph.Node) { n.Stub, n.Origin = true, "other" }},
		{"proxy-id", graph.ProxyNodeID("other", base.ID), func(n *graph.Node) { n.ID = graph.ProxyNodeID("other", n.ID) }},
		{"unresolved-id", graph.UnresolvedMarker + "unknown", func(n *graph.Node) { n.ID = graph.UnresolvedMarker + "unknown" }},
		{"external-id", "external::other", func(n *graph.Node) { n.ID = "external::other" }},
		{"repo", base.ID, func(n *graph.Node) { n.RepoPrefix = "other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := base
			if tc.change != nil {
				tc.change(&n)
			}
			require.ErrorContains(t, checkMatchDeclaration(&n, tc.id, &repo), "invalid contract match endpoint")
		})
	}
}
