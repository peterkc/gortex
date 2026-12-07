package mcp

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/exporter"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func rebuildInlineCypher(args map[string]any) bool {
	return strings.ToLower(stringArgOrDefault(args, "format", "cypher")) == "cypher" &&
		stringArg(args, "output_path") == "" && stringArg(args, "output_dir") == ""
}

func (s *Server) handleRebuildInlineCypher(ctx context.Context, req mcp.CallToolRequest, read *rebuildRead, opts exporter.Options) (*mcp.CallToolResult, error) {
	snap := read.snapshot
	if err := snap.RequireStage(store_pebble.StageRelations); err != nil {
		return nil, err
	}
	if err := snap.RequireRelationCoverageContext(ctx, nil, nil); err != nil {
		return nil, err
	}
	if err := snap.RequireStage(store_pebble.StageContracts); err != nil {
		return nil, err
	}
	owner := read.checkout.RepoPrefix
	if _, err := snap.ContractCoverageContext(ctx, contracts.ReadScope{RepoPrefixes: []string{owner}}, true); err != nil {
		return nil, err
	}
	var rows *rebuildCypherRows
	session, bound := s.scopeOptionsWithRepoNarrow(ctx, repoAllowFromContext(ctx))
	if (opts.Repo == "" || opts.Repo == owner) && (!bound || rebuildFileScopeAllows(session, read.checkout)) {
		var nodes []*graph.Node
		for n := range snap.NodesInScopeSeq([]string{owner}, nil) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			nodes = append(nodes, n)
		}
		var edges []*graph.Edge
		if len(nodes) != 0 {
			// Read this checkout's pinned head, not other workspace heads. Keep
			// edges from detached sources and preserve scan order for builtin
			// attribution and Cypher's duplicate-edge choice.
			edges = snap.AllEdges()
		}
		rows = rebuildExportGraph(owner, nodes, edges)
	} else {
		rows = &rebuildCypherRows{}
	}
	if err := errors.Join(ctx.Err(), snap.ReadError()); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if _, err := exporter.WriteCypher(&out, rows, opts); err != nil {
		return nil, err
	}
	if s.rebuildWorkspaceHasOtherRepo(read.checkout) {
		read.partial, read.coverage = true, rebuildCountCrossRepoCoverage
	}
	return mcp.NewToolResultText(out.String()), nil
}

// The native Cypher writer uses only AllNodes and AllEdges. It still owns
// ordering, option filtering and ordinary placeholder rendering.
type rebuildCypherRows struct {
	graph.Reader
	nodes []*graph.Node
	edges []*graph.Edge
}

func (g *rebuildCypherRows) AllNodes() []*graph.Node { return g.nodes }
func (g *rebuildCypherRows) AllEdges() []*graph.Edge { return g.edges }

func rebuildExportGraph(owner string, nodes []*graph.Node, edges []*graph.Edge) *rebuildCypherRows {
	byID := make(map[string]*graph.Node, len(nodes))
	rows := &rebuildCypherRows{nodes: append([]*graph.Node(nil), nodes...)}
	for _, n := range nodes {
		byID[n.ID] = n
	}
	boundary := make(map[string]*graph.Node)
	for _, e := range edges {
		if _, cross := graph.BaseKindForCrossRepo(e.Kind); cross || e.CrossRepo {
			continue
		}
		builtin := graph.IsBuiltinStub(e.To)
		fromBuiltin := graph.IsBuiltinStub(e.From)
		if builtin && graph.StubRepoPrefix(e.To) != owner || fromBuiltin && graph.StubRepoPrefix(e.From) != owner {
			continue
		}
		// Detached builtin/placeholder sources must still belong to the
		// lease. A recorded check in Relations proves the builtin target.
		detached := graph.IsStub(e.From) || strings.Contains(e.From, graph.UnresolvedMarker)
		sourceRepo := rebuildExportSourceRepo(e.From)
		source := rebuildExportBoundary(byID, e, detached, sourceRepo)
		if byID[e.From] == nil && byID[e.To] == nil && source == nil && (!builtin || !detached || sourceRepo != owner) {
			continue
		}
		if builtin && source != nil {
			old := boundary[e.To]
			if old == nil || old.WorkspaceID == "" && old.ProjectID == "" {
				boundary[e.To] = source
			}
		}
		if _, stored := e.Meta[graph.MetaLinkStatus]; stored && (e.Kind != graph.EdgeCalls || !builtin) {
			clean := *e
			clean.Meta = maps.Clone(e.Meta)
			delete(clean.Meta, graph.MetaLinkStatus)
			e = &clean
		}
		rows.edges = append(rows.edges, e)
	}
	for _, n := range graph.BuiltinStubNodes(rows.edges) {
		if source := boundary[n.ID]; source != nil {
			n.WorkspaceID, n.ProjectID = source.WorkspaceID, source.ProjectID
		}
		rows.nodes = append(rows.nodes, n)
	}
	return rows
}

// Match native Go attribution's source lookup without replaying its ordering.
// byID contains only nodes checked for this exact owner.
func rebuildExportBoundary(byID map[string]*graph.Node, e *graph.Edge, detached bool, sourceRepo string) *graph.Node {
	if n := byID[e.From]; n != nil {
		return n
	}
	if i := strings.IndexByte(e.From, '#'); i > 0 {
		if n := byID[e.From[:i]]; n != nil {
			return n
		}
	}
	if detached {
		if n := byID[e.FilePath]; n != nil && n.Kind == graph.KindFile && n.Language == "go" && n.FilePath == e.FilePath &&
			(sourceRepo == "" || sourceRepo == n.RepoPrefix) {
			return n
		}
	}
	return nil
}

func rebuildExportSourceRepo(from string) string {
	if repo := graph.StubRepoPrefix(from); repo != "" {
		return repo
	}
	if i := strings.Index(from, "/"+graph.UnresolvedMarker); i > 0 && !strings.Contains(from[:i], "::") {
		return from[:i]
	}
	return ""
}
