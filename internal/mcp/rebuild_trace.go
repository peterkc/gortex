package mcp

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/callpath"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/pathkey"
)

func (s *Server) resolveRebuildTrace(ctx context.Context, req mcp.CallToolRequest) (admittedSearchScope, error) {
	if s.hasRebuildSearchSelection != nil && !s.hasRebuildSearchSelection() {
		return admittedSearchScope{}, nil
	}
	source, sourceErr := req.RequireString("source_id")
	sink, sinkErr := req.RequireString("sink_id")
	if sourceErr != nil || sinkErr != nil {
		return admittedSearchScope{}, nil // Preserve the handler's argument error.
	}
	ids := [2]string{source, sink}
	var owners [2]string
	var selected admittedSearchScope
	for i, id := range ids {
		file, _, qualified := strings.Cut(id, "::")
		if qualified {
			owners[i] = matchedRepoPrefix(s.multiIndexer, file)
		}
		if owners[i] == "" {
			if n := s.graph.GetNode(id); n != nil {
				owners[i], file = n.RepoPrefix, n.FilePath
			}
		}
		if root := s.selectedSearchRoot(owners[i]); root != "" {
			rel, ok := strings.CutPrefix(file, owners[i]+"/")
			abs := filepath.Join(root, rel)
			if !ok || !filepath.IsLocal(rel) || filepath.ToSlash(filepath.Clean(rel)) != rel ||
				checkoutControlRootOwnsPath(root, abs) != nil || s.resolveRepoPrefix(pathkey.CanonicalPath(abs)) != owners[i] {
				return admittedSearchScope{}, &rebuildSearchScopeRefusal{code: ErrorCode(graphview.CodeSelectorConflict), message: "trace endpoint does not belong to the selected checkout"}
			}
			selected.root, selected.prefix = root, owners[i]
		}
	}
	if selected.root == "" {
		return admittedSearchScope{}, nil
	}
	for i, owner := range owners {
		if owner != "" && owner != selected.prefix {
			return admittedSearchScope{}, &rebuildSearchScopeRefusal{code: rebuildMixedRepositories, message: "trace endpoints name different repositories"}
		}
		if owner != "" && s.repoPrefixInSessionScope(ctx, owner, ids[i]) != nil {
			return admittedSearchScope{}, &rebuildSearchScopeRefusal{code: ErrorCode(graphview.CodeSelectorConflict), message: "trace endpoint conflicts with the active repository scope"}
		}
	}
	return selected, nil
}

// Route selection uses checkout ownership. Endpoint identity is checked again
// after pinning. A stale or missing Native identity cannot trigger a fallback.
type rebuildTraceReader struct {
	base    callpath.Reader
	read    *rebuildRead
	missing map[string]bool
}

func newRebuildTraceReader(base callpath.Reader, read *rebuildRead, nativeNode func(string) *graph.Node, source, sink string) rebuildTraceReader {
	projected := rebuildTraceReader{base: base, read: read, missing: make(map[string]bool, 2)}
	for _, id := range []string{source, sink} {
		native, checked := nativeNode(id), projected.GetNode(id)
		projected.missing[id] = native == nil || checked == nil || native.ID != checked.ID ||
			native.RepoPrefix != checked.RepoPrefix || native.FilePath != checked.FilePath
	}
	return projected
}

func (r rebuildTraceReader) GetNode(id string) *graph.Node {
	if r.missing[id] {
		return nil
	}
	n := r.base.GetNode(r.read.searchStoredID(id))
	if n == nil {
		return nil
	}
	copy := *n
	r.read.projectSearchRowIdentity(&copy)
	if copy.ID != id {
		return nil
	}
	return &copy
}

func (r rebuildTraceReader) projectEdges(edges []*graph.Edge) []*graph.Edge {
	out := make([]*graph.Edge, len(edges))
	for i, edge := range edges {
		copy := *edge
		copy.From, copy.To = r.projectID(edge.From), r.projectID(edge.To)
		out[i] = &copy
	}
	return out
}

func (r rebuildTraceReader) projectID(id string) string {
	if n := r.base.GetNode(id); n != nil {
		copy := *n
		r.read.projectSearchRowIdentity(&copy)
		return copy.ID
	}
	return id
}

func (r rebuildTraceReader) GetInEdges(id string) []*graph.Edge {
	return r.projectEdges(r.base.GetInEdges(r.read.searchStoredID(id)))
}

func (r rebuildTraceReader) GetOutEdges(id string) []*graph.Edge {
	return r.projectEdges(r.base.GetOutEdges(r.read.searchStoredID(id)))
}
