package mcp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	wire "github.com/gortexhq/gcx-go"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/search/trigram"
	"github.com/zzet/gortex/internal/storage"
)

type nativeMarkerOwnership uint8

const (
	nativeMarkerUnproven nativeMarkerOwnership = iota
	nativeMarkerOtherOwner
	nativeMarkerOwned
)

// roots contains all catalog records for the independently witnessed source
// path, including ancestors and duplicate roots. A lexical winner is not
// enough: a nested checkout and distinct registrations at one root are both
// ambiguous for this reply.
func markerSourceOwner(stamped storage.Checkout, roots []storage.Checkout, sourceWitness bool) nativeMarkerOwnership {
	if !sourceWitness || stamped.CheckoutID == "" || stamped.Incarnation == "" || len(roots) != 1 {
		return nativeMarkerUnproven
	}
	owner := roots[0]
	if owner.CheckoutID != stamped.CheckoutID || owner.Incarnation != stamped.Incarnation {
		return nativeMarkerOtherOwner
	}
	return nativeMarkerOwned
}

func nativeMarkerSourceNode(n *graph.Node) bool {
	return n != nil && n.Kind != graph.KindModule && !graph.IsStub(n.ID) &&
		!graph.IsUnresolvedTarget(n.ID) && !strings.HasPrefix(n.ID, "external::") &&
		!strings.HasPrefix(n.ID, "dep::")
}

type nativeMarkerFileReader interface {
	FileMetasByPathsContext(context.Context, string, []string) (map[string]graph.FileMetaRow, error)
}

// Look up only known lexical ancestors of the source. The catalog stores
// canonical roots. In particular, no stat or unregistered Git discovery is
// part of deciding who owns an already-indexed file.
func nativeMarkerFileRoots(ctx context.Context, catalog checkoutCatalog, paths []string) ([]storage.Checkout, error) {
	ancestors := make(map[string]struct{})
	for _, file := range paths {
		for dir := filepath.Dir(file); ; dir = filepath.Dir(dir) {
			if _, exists := ancestors[dir]; exists {
				break
			}
			ancestors[dir] = struct{}{}
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	keys := make([]string, 0, len(ancestors))
	for k := range ancestors {
		keys = append(keys, k)
	}
	var roots []storage.Checkout
	for len(keys) > 0 {
		n := min(len(keys), 128)
		batch, err := catalog.CheckoutsByRootPaths(ctx, keys[:n])
		if err != nil {
			return nil, err
		}
		roots = append(roots, batch...)
		keys = keys[n:]
	}
	return roots, nil
}

func (s *Server) nativeMarkerOn() bool {
	return s.hasRebuildSearchSelection != nil && s.hasRebuildSearchSelection()
}

func (s *Server) nativeGraphMarker(ctx context.Context, nodes []*graph.Node) bool {
	catalog := s.checkoutCatalog()
	files, fileReceipts := s.requestBaseReader(ctx).(nativeMarkerFileReader)
	if catalog == nil || !fileReceipts || s.multiIndexer == nil || s.isRebuildSearchSelected == nil {
		return false
	}
	var editor graph.OverlayLayerReader
	if view := OverlayViewFromContext(ctx); view != nil {
		editor = view.LayerReader()
	}
	pathsByRepo := make(map[string][]string)
	for _, node := range nodes {
		if !nativeMarkerSourceNode(node) {
			continue
		}
		// Only stored rows can vote or fail the stored-receipt check.
		if editor != nil && (editor.HasFile(node.FilePath) || editor.OwnsNodeIdentity(node.ID)) {
			continue
		}
		if node.RepoPrefix == "" || node.FilePath == "" {
			return false
		}
		pathsByRepo[node.RepoPrefix] = append(pathsByRepo[node.RepoPrefix], node.FilePath)
	}
	owned := false
	for prefix, paths := range pathsByRepo {
		root, ok := s.multiIndexer.RepoRoot(prefix)
		if !ok || !s.isRebuildSearchSelected(root) {
			continue
		}
		stamps, err := catalog.CheckoutsByRootPaths(ctx, []string{root})
		if err != nil || len(stamps) != 1 || s.repoPrefixForCheckout(ctx, stamps[0]) != prefix {
			return false
		}
		indexed, err := files.FileMetasByPathsContext(ctx, prefix, paths)
		if err != nil {
			return false
		}
		sources := make([]string, 0, len(paths))
		for _, path := range paths {
			row := indexed[path]
			if row.ContentHash == "" {
				return false
			}
			// Only the independently indexed receipt can turn the graph's
			// relative spelling into an indexed file path. Do not use the
			// absolute display path, which was projected from the node stamp.
			source := row.FilePath
			if !filepath.IsAbs(source) {
				rel, rooted := strings.CutPrefix(source, prefix+"/")
				if !rooted {
					return false
				}
				source = filepath.Join(root, filepath.FromSlash(rel))
			}
			sources = append(sources, source)
		}
		roots, err := nativeMarkerFileRoots(ctx, catalog, sources)
		if err != nil {
			return false
		}
		for _, path := range sources {
			var containing []storage.Checkout
			for _, checkout := range roots {
				if pathkey.HasPathPrefix(path, checkout.RootPath) {
					containing = append(containing, checkout)
				}
			}
			switch markerSourceOwner(stamps[0], containing, true) {
			case nativeMarkerUnproven:
				return false
			case nativeMarkerOwned:
				owned = true
			}
		}
	}
	return owned
}

type nativeMarkerSearchObservationKey struct{}

type nativeMarkerSearchObservation struct {
	scope   ResolvedScope
	nodes   []*graph.Node
	literal storage.Checkout
}

func observeNativeSymbolMarker(ctx context.Context, nodes []*graph.Node, scope ResolvedScope) {
	if observer, _ := ctx.Value(nativeMarkerSearchObservationKey{}).(*nativeMarkerSearchObservation); observer != nil {
		observer.nodes, observer.scope = nodes, scope
	}
}

func (s *Server) nativeMarkerSearchBroad(ctx context.Context, req mcp.CallToolRequest, scope ResolvedScope) bool {
	fq := parseFieldQuery(req.GetString("query", ""))
	return fq.Project == "" && s.nativeMarkerBroad(ctx, req, scope, fq.Repo)
}

func (s *Server) nativeMarkerBroad(ctx context.Context, req mcp.CallToolRequest, scope ResolvedScope, defaultRepo string) bool {
	if rebuildReadFromContext(ctx) != nil || requestViewFromContext(ctx).routed() ||
		req.GetString("project", "") != "" || req.GetString("ref", "") != "" || req.GetString("scope", "") != "" {
		return false
	}
	repo := strings.TrimSpace(req.GetString("repo", defaultRepo))
	if repo == "*" {
		return true
	}
	return repo == "" && (scope.implicitParentCeiling || scope.Applied == "workspace" || strings.HasPrefix(scope.Applied, "workspace:"))
}

func (s *Server) nativeMarkerLiteralProducer(ctx context.Context, root, prefix string, matches []trigram.Match) storage.Checkout {
	catalog := s.checkoutCatalog()
	if catalog == nil || len(matches) == 0 {
		return storage.Checkout{}
	}
	stamps, err := catalog.CheckoutsByRootPaths(ctx, []string{root})
	if err != nil || len(stamps) != 1 || (prefix != "" && s.repoPrefixForCheckout(ctx, stamps[0]) != prefix) {
		return storage.Checkout{}
	}
	for _, hit := range matches {
		rel := hit.Path
		if prefix != "" {
			var rooted bool
			rel, rooted = strings.CutPrefix(rel, prefix+"/")
			if !rooted {
				return storage.Checkout{}
			}
		}
		path := filepath.Join(root, filepath.FromSlash(rel))
		roots, err := nativeMarkerFileRoots(ctx, catalog, []string{path})
		if err != nil || markerSourceOwner(stamps[0], roots, true) != nativeMarkerOwned {
			return storage.Checkout{}
		}
	}
	return stamps[0]
}

func nativeMarkerText(res *mcp.CallToolResult, edit func(string) string) *mcp.CallToolResult {
	if res != nil && !res.IsError && len(res.Content) > 0 {
		if body, ok := res.Content[0].(mcp.TextContent); ok {
			body.Text = edit(body.Text)
			res.Content[0] = body
		}
	}
	return res
}

func nativeMarkerLine(text string) string { return "index_backend: native\n" + text }

func nativeMarkerGCX(text string) string {
	header, body, found := strings.Cut(text, "\n")
	if !found || !strings.HasPrefix(header, "GCX1 tool=") {
		return text
	}
	return header + " index_backend=native\n" + body
}

func nativeSymbolTextNodes(page []*graph.Node) []*graph.Node {
	rows := make([]*graph.Node, 0, len(page))
	for _, node := range page {
		if !shouldSkipGraphNode(node) {
			rows = append(rows, node)
		}
	}
	return rows
}

func nativeGCXSymbolRows(res *mcp.CallToolResult, candidates []*graph.Node) []*graph.Node {
	if len(res.Content) == 0 {
		return nil
	}
	body, ok := res.Content[0].(mcp.TextContent)
	if !ok {
		return nil
	}
	decoder := wire.NewDecoder(strings.NewReader(body.Text))
	header, err := decoder.Header()
	if err != nil || header.Tool != "search_symbols" {
		return nil
	}
	rows, err := decoder.All()
	if err != nil || len(rows) > len(candidates) {
		return nil
	}
	// Budget fitting trims a suffix. A short decoded row could be decorator prose.
	for i, row := range rows {
		if row["id"] != candidates[i].ID {
			return nil
		}
	}
	return candidates[:len(rows)]
}

func (s *Server) nativeExploreMarker(ctx context.Context, task string, targets []exploreTarget) bool {
	var printed []*graph.Node
	for _, target := range targets {
		printed = append(printed, target.node)
		printed = append(printed, target.callers...)
		printed = append(printed, target.callees...)
	}
	for _, entry := range exploreAnswerDraft(task, targets) {
		printed = append(printed, entry.node)
	}
	return s.nativeGraphMarker(ctx, printed)
}

type nativeLocalizationProjection struct {
	Files    []string
	Symbols  []string
	Evidence []localizationEvidence
}

func (s *Server) nativeLocalizeMarker(ctx context.Context, reader graph.NodeGetter, targets []exploreTarget, before, after nativeLocalizationProjection) bool {
	rows := make([]*graph.Node, 0, len(before.Evidence))
	for i, original := range before.Evidence {
		// The renderer aligns these three lists, but freshness fitting trims
		// their suffixes independently. A file or symbol can still be visible
		// when its evidence row is gone. Its displayed path is not custody.
		evidence := i < len(after.Evidence) && after.Evidence[i].ID == original.ID && after.Evidence[i].File == original.File
		symbol := i < len(after.Symbols) && after.Symbols[i] == original.ID
		file := i < len(after.Files) && after.Files[i] == original.File
		if evidence || symbol || file {
			if n := reader.GetNode(original.ID); n != nil && original.File == nodeDisplayPath(n) {
				rows = append(rows, n)
			}
		}
		if !evidence || len(after.Evidence[i].Callers)+len(after.Evidence[i].Callees) == 0 {
			continue
		}
		for _, target := range targets {
			if target.node == nil || target.node.ID != original.ID {
				continue
			}
			row := after.Evidence[i]
			rows = appendNativeLocalizeNeighbors(rows, target.callers, row.Callers)
			rows = appendNativeLocalizeNeighbors(rows, target.callees, row.Callees)
			break
		}
	}
	return s.nativeGraphMarker(ctx, rows)
}

// Use the hydrated producer endpoints in rendered order, not a lookup by the
// displayed ID. The formatter can clip an ID before emitting it.
func appendNativeLocalizeNeighbors(rows, nodes []*graph.Node, printed []string) []*graph.Node {
	for _, node := range nodes {
		if node == nil || node.ID == "" {
			continue
		}
		if len(printed) == 0 {
			break
		}
		if compactLocalizationField(node.ID, localizationMaxNeighborIDRunes) == printed[0] {
			rows = append(rows, node)
		}
		printed = printed[1:]
	}
	return rows
}

// Identity is copied into the terminal reservation, never into replay evidence.
type nativeLocalizeReplayIdentity struct {
	valid, selected    bool
	generation         uint64
	route, scope, head string
}

func (s *Server) nativeLocalizeReplayIdentity(ctx context.Context, facade string) nativeLocalizeReplayIdentity {
	if s.rebuildMarkerGeneration == nil || !localizationNavigationFacade(facade) {
		return nativeLocalizeReplayIdentity{}
	}
	identity := nativeLocalizeReplayIdentity{valid: true, selected: s.nativeMarkerOn(), generation: s.rebuildMarkerGeneration()}
	if read := rebuildReadFromContext(ctx); read != nil {
		identity.route, identity.scope, identity.head = "rebuild", read.checkout.CheckoutRoot, read.headID
	} else if view := requestViewFromContext(ctx); view.routed() && view.rider != nil {
		identity.route, identity.scope, identity.head = "view", view.rider.CheckoutID, view.rider.ViewFingerprint
	}
	return identity
}

func (s *localizationTerminalState) discardStaleNativeReplayLocked(current []nativeLocalizeReplayIdentity) {
	if s.state != localizationStateAnswerReady || s.reservation != nil || !s.nativeReplay.valid || len(current) == 0 || !current[0].valid {
		return
	}
	old, now := s.nativeReplay, current[0]
	if old.generation != now.generation || ((old.selected || now.selected) && old != now) {
		s.commitLocalizationLocked(newLocalizationOpenCompletion(), "")
	}
}

// The leaf registers how to identify its printed occurrences. Only the final
// reply, after all freshness fitting and refusal paths, gets decorated.
type nativeMarkerReplyKey struct{}
type nativeMarkerReply struct {
	decorate func(context.Context, *mcp.CallToolResult) *mcp.CallToolResult
}

func captureNativeMarkerReply(ctx context.Context, legacy string) (context.Context, *nativeMarkerReply) {
	switch legacy {
	case "search_symbols", "get_callers", "find_usages", "explore":
		reply := &nativeMarkerReply{}
		return context.WithValue(ctx, nativeMarkerReplyKey{}, reply), reply
	}
	return ctx, nil
}

func (r *nativeMarkerReply) finish(ctx context.Context, res *mcp.CallToolResult) *mcp.CallToolResult {
	if r == nil || r.decorate == nil || res == nil || res.IsError {
		return res
	}
	return r.decorate(ctx, res)
}

func placeNativeMarker(ctx context.Context, res *mcp.CallToolResult, decorate func(context.Context, *mcp.CallToolResult) *mcp.CallToolResult) *mcp.CallToolResult {
	if reply, _ := ctx.Value(nativeMarkerReplyKey{}).(*nativeMarkerReply); reply != nil {
		reply.decorate = decorate
		return res
	}
	if res == nil || res.IsError {
		return res
	}
	return decorate(ctx, res)
}

func appendNativeJSONMarker(result *mcp.CallToolResult) *mcp.CallToolResult {
	return nativeMarkerText(result, func(text string) string {
		if !strings.HasPrefix(text, "{") || !strings.HasSuffix(text, "}") {
			return text
		}
		if text == "{}" {
			text = `{"index_backend":"native"}`
		} else {
			text = strings.TrimSuffix(text, "}") + `,"index_backend":"native"}`
		}
		if result.StructuredContent != nil {
			result.StructuredContent = json.RawMessage(text)
		}
		return text
	})
}

func (s *Server) markNativeSymbolJSON(ctx context.Context, result *mcp.CallToolResult, observer *nativeMarkerSearchObservation) *mcp.CallToolResult {
	body, ok := singleTextContent(result)
	var fitted struct {
		Results        []json.RawMessage
		ContentMatches struct{ Matches []json.RawMessage } `json:"content_matches"`
	}
	if !ok || json.Unmarshal([]byte(body), &fitted) != nil {
		return result
	}
	rows := observer.nodes[:min(len(observer.nodes), len(fitted.Results))]
	source := observer.literal
	if s.nativeGraphMarker(ctx, rows) || (len(fitted.ContentMatches.Matches) > 0 && source.CheckoutID != "" && s.isRebuildSearchSelected != nil && s.isRebuildSearchSelected(source.RootPath)) {
		return appendNativeJSONMarker(result)
	}
	return result
}

func (s *Server) markNativeSymbolText(ctx context.Context, res *mcp.CallToolResult, nodes []*graph.Node) *mcp.CallToolResult {
	printed := nativeSymbolTextNodes(nodes)
	original, _ := singleTextContent(res)
	return placeNativeMarker(ctx, res, func(ctx context.Context, final *mcp.CallToolResult) *mcp.CallToolResult {
		body, ok := singleTextContent(final)
		if ok && body == original && s.nativeGraphMarker(ctx, printed) {
			return nativeMarkerText(final, nativeMarkerLine)
		}
		return final
	})
}
