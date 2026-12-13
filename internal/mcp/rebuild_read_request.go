package mcp

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	wire "github.com/gortexhq/gcx-go"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/query"
)

// RebuildSnapshotPin binds a snapshot and its namespace to the same checkout lease.
// Empty RepoPrefix denotes the unprefixed native file namespace.
type RebuildSnapshotPin struct {
	Snapshot    *store_pebble.Snapshot
	Release     func()
	RepoPrefix  string
	WorkspaceID string
	ProjectID   string

	// CheckoutRoot is the absolute root of this lease, not the live indexer root.
	CheckoutRoot                                 string
	pilot                                        bool
	searchPrefix, searchWorkspace, searchProject string // wire attribution, not a graph namespace
}

type rebuildReadKey struct{}

const unavailableRebuildHeadID = "unavailable"

type rebuildRead struct {
	snapshot           *store_pebble.Snapshot
	engine             *query.Engine
	witness            store_pebble.Witness
	checkout           RebuildSnapshotPin
	headID             string
	nameOnly           bool
	manifestOnly       bool
	budgetTOON         bool
	symbolPageRendered bool
	graphReplyRendered bool

	exploreRankRequired      bool
	exploreRelationsRequired bool
	counts                   *rebuildCountGraph

	architectureContractsRequired bool

	// partial and coverage describe a successful reply with withheld sections.
	partial  bool
	coverage string
}

func (r *rebuildRead) selectedSearch() bool {
	return r != nil && r.checkout.searchPrefix != ""
}

func rebuildReadFromContext(ctx context.Context) *rebuildRead {
	read, _ := ctx.Value(rebuildReadKey{}).(*rebuildRead)
	return read
}

// Only the handler worker owns the snapshot. The deadline firewall may
// return to the client before this worker finishes reading it.
func (s *Server) serveRebuildRead(ctx context.Context, req mcp.CallToolRequest, pin RebuildSnapshotPin, pinErr error, unsupported bool, capabilities capabilityRequest, h server.ToolHandlerFunc) (*mcp.CallToolResult, error) {
	leaf := s.contractConsumerRequest(req)
	// The legacy view guard applies to fixture exports. Selected pins use
	// their own open faults and admission rules.
	if !pin.pilot && leaf.Params.Name == "export_graph" && rebuildInlineCypher(leaf.GetArguments()) {
		if refused := s.refuseRoutedViewMutation(ctx, req.Params.Name); refused != nil {
			return refused, nil
		}
	}
	if pinErr != nil {
		return finishRebuildRead(ctx, leaf, nil, nil, pinErr)
	}
	snap := pin.Snapshot
	if snap == nil {
		return finishRebuildRead(ctx, leaf, nil, nil, store_pebble.ErrNotPublished)
	}
	var witness store_pebble.Witness
	var head store_pebble.PublicationID
	var err error
	if pin.pilot {
		witness, head, err = snap.PublicationWithID()
	} else {
		witness, err = snap.Publication()
	}
	if err != nil {
		return finishRebuildRead(ctx, leaf, nil, nil, err)
	}
	read := &rebuildRead{snapshot: snap, witness: witness, checkout: pin}
	if pin.pilot {
		read.headID = unavailableRebuildHeadID
		if head != (store_pebble.PublicationID{}) {
			read.headID = hex.EncodeToString(head[:])
		}
	}
	leaf, capabilities, invalid, err := s.prepareRebuildLeaf(req, leaf, read, capabilities)
	if invalid != nil || err != nil {
		return finishRebuildRead(ctx, leaf, read, invalid, err)
	}
	if err := checkRebuildReadCapabilities(ctx, leaf, read, capabilities, unsupported); err != nil {
		return finishRebuildRead(ctx, leaf, read, nil, err)
	}
	overlay, err := s.snapshotOverlayRequestForCtx(ctx)
	if err != nil {
		return finishRebuildRead(ctx, leaf, read, nil, err)
	}
	if overlay != nil && len(overlay.files) != 0 {
		return finishRebuildRead(ctx, leaf, read, nil, fmt.Errorf("buffer overlay: %w", errors.ErrUnsupported))
	}
	read.engine = s.engine.WithSnapshotSearch(ctx, snap)
	// Generic renderers can negotiate TOON when a GCX encoder is absent.
	// The fixed Explore and Cypher renderers do not negotiate either format.
	read.budgetTOON = leaf.Params.Name != "explore" && leaf.Params.Name != "export_graph" &&
		!isCompact(leaf) && (s.isTOON(ctx, leaf) || s.isGCX(ctx, leaf))
	if pin.pilot && leaf.Params.Name == "get_file_summary" {
		if summary, _ := ctx.Value(rebuildSummaryResultKey{}).(*rebuildSummaryResult); summary != nil {
			summary.leaf, summary.read = leaf, read
		}
	}
	ctx = context.WithValue(ctx, rebuildReadKey{}, read)
	res, err := s.invokeAcknowledgedLeaf(ctx, req, h)
	return finishRebuildRead(ctx, leaf, read, res, err)
}

func checkRebuildReadCapabilities(ctx context.Context, leaf mcp.CallToolRequest, read *rebuildRead, capabilities capabilityRequest, unsupported bool) error {
	if (leaf.Params.Name == "search_symbols" || leaf.Params.Name == "walk_graph" || leaf.Params.Name == "get_symbol" || leaf.Params.Name == "get_repo_outline" || leaf.Params.Name == "explore") && contractConsumerForRequest(leaf, capabilities) == contractConsumerRequired {
		if err := read.snapshot.RequireStage(store_pebble.StageContracts); err != nil {
			return err
		}
		// Contract reads are not part of this pinned reader slice.
		return fmt.Errorf("pinned contract reads: %w", errors.ErrUnsupported)
	}
	read.exploreRankRequired = leaf.Params.Name == "explore" && slices.Contains(capabilities.required, graphview.CapSearchSymbols)
	if read.exploreRankRequired {
		if err := read.snapshot.RequireStage(store_pebble.StageSearch); err != nil {
			return err
		}
	}
	read.exploreRelationsRequired = leaf.Params.Name == "explore" && slices.Contains(capabilities.required, graphview.CapIncomingEdges)
	read.architectureContractsRequired = leaf.Params.Name == "get_architecture" && slices.Contains(capabilities.required, graphview.CapContracts)
	otherRequired := slices.ContainsFunc(capabilities.required, func(id graphview.CapabilityID) bool {
		return (!read.exploreRelationsRequired || id != graphview.CapIncomingEdges) &&
			(!read.exploreRankRequired || id != graphview.CapSearchSymbols) &&
			(!read.architectureContractsRequired || id != graphview.CapContracts)
	})
	if unsupported || capabilities.requireComplete || len(capabilities.optional) != 0 || otherRequired || OverlayViewFromContext(ctx) != nil {
		return fmt.Errorf("view, overlay or freshness capability: %w", errors.ErrUnsupported)
	}
	return nil
}

func (s *Server) handleRebuildSymbol(ctx context.Context, req mcp.CallToolRequest, read *rebuildRead) (*mcp.CallToolResult, error) {
	id, err := req.RequireString("id")
	if err != nil {
		return mcp.NewToolResultError("id is required"), nil
	}
	if err := read.snapshot.RequireStage(store_pebble.StageFileGraph); err != nil {
		return nil, err
	}
	resolved, refusal := s.resolveScope(ctx, req, toolIntentForName(req.Params.Name))
	if refusal != nil {
		return refusal, nil
	}
	read.partial = read.witness.Stage == store_pebble.StageFileGraph
	miss := func() *mcp.CallToolResult {
		if !read.partial {
			return symbolNotFoundGuidance(id)
		}
		return newRecoverableResult(RecoverableGuidance{
			Condition:      ErrCodeSymbolNotFound,
			Message:        fmt.Sprintf("no source declaration matches symbol id %q", id),
			SuggestedTools: []string{"search_symbols"},
			Scope:          "declarations",
			Data:           map[string]any{"id": id},
		})
	}
	session, bound := s.sessionScopeOptions(ctx)
	if !read.allowsScopes(queryOptionsForResolvedScope(resolved), session, bound) {
		return miss(), nil
	}
	for _, candidate := range read.symbolIDs(id) {
		node, err := read.snapshot.GetNodeContext(ctx, candidate)
		if err != nil {
			return nil, err
		}
		if node == nil || (node.RepoPrefix != "" && node.RepoPrefix != read.checkout.RepoPrefix) ||
			!resolvedScopeAllowsNode(resolved, node) || !s.nodeInSessionScope(ctx, node) {
			continue
		}
		s.sessionFor(ctx).recordSymbol(node.ID)
		brief := s.withAbsPath(ctx, node).Brief()
		if read.partial {
			brief["scope"] = "declarations"
		}
		return s.respondScopedJSONOrTOON(ctx, req, brief, resolved)
	}
	return miss(), nil
}

// allowsScopes intersects the request and session predicates with the one
// checked owner. A literal empty owner is not a wildcard for a named owner.
func (r *rebuildRead) allowsScopes(request, session query.QueryOptions, sessionBound bool) bool {
	return rebuildFileScopeAllows(request, r.checkout) && (!sessionBound || rebuildFileScopeAllows(session, r.checkout))
}

func (r *rebuildRead) symbolIDs(id string) []string {
	path, name, ok := strings.Cut(id, "::")
	if !ok {
		return []string{id}
	}
	if filepath.IsAbs(path) {
		if !filepath.IsAbs(r.checkout.CheckoutRoot) {
			return nil
		}
		rel, err := filepath.Rel(r.checkout.CheckoutRoot, path)
		if err != nil {
			return nil
		}
		path = rel
	}
	if !filepath.IsLocal(path) || filepath.Clean(path) == "." {
		return nil
	}
	id = filepath.ToSlash(filepath.Clean(path)) + "::" + name
	prefix := r.checkout.RepoPrefix
	if prefix != "" && !strings.HasPrefix(id, prefix+"/") {
		return []string{id, prefix + "/" + id}
	}
	return []string{id}
}

func (r *rebuildRead) absoluteFilePath(n *graph.Node) string {
	if !filepath.IsAbs(r.checkout.CheckoutRoot) || n.RepoPrefix != r.checkout.RepoPrefix || n.FilePath == "" {
		return ""
	}
	rel := filepath.FromSlash(repoRelativePath(n))
	if !filepath.IsLocal(rel) || filepath.Clean(rel) == "." {
		return ""
	}
	return filepath.Join(r.checkout.CheckoutRoot, rel)
}

func (r *rebuildRead) markDeclarationSearch(fq fieldQuery) bool {
	nameOnly := fq.Text == "" && fq.Name != ""
	r.nameOnly = nameOnly && r.witness.Stage != store_pebble.StageSearch
	return nameOnly
}

func (r *rebuildRead) checkSearch(ctx context.Context, req mcp.CallToolRequest, fq fieldQuery, corpus searchCorpus) error {
	if corpus.includesContent() {
		return fmt.Errorf("content search family is not built: %w", errors.ErrUnsupported)
	}
	kind := strings.TrimSpace(req.GetString("kind", ""))
	if kind == "" {
		kind = fq.Kind
	}
	kind, _ = reclassifyKindFlavor(kind)
	for raw := range strings.SplitSeq(kind, ",") {
		if err := r.snapshot.RequireNodeGroups(graph.NodeKind(strings.ToLower(strings.TrimSpace(raw)))); err != nil {
			return err
		}
	}
	if r.markDeclarationSearch(fq) {
		return r.snapshot.RequireStage(store_pebble.StageFileGraph)
	}
	if err := r.snapshot.RequireStage(store_pebble.StageSearch); err != nil {
		return err
	}
	// A ranked answer depends on the selected graph's link coverage. Until
	// partial-result projection is migrated, admit only fully checked scope.
	return r.snapshot.RequireRelationCoverageContext(ctx, nil, nil)
}

func finishRebuildRead(ctx context.Context, req mcp.CallToolRequest, read *rebuildRead, res *mcp.CallToolResult, err error) (*mcp.CallToolResult, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == nil && read != nil {
		err = read.snapshot.ReadError()
	}
	profile := err == nil && res != nil && !res.IsError
	incomplete := false
	coverage := ""
	if read != nil {
		incomplete, coverage = read.partial, read.coverage
	}
	if err != nil {
		var pending *store_pebble.ErrStagePending
		var links *store_pebble.ErrLinksNotAvailable
		refusal := StructuredError{Message: err.Error()}
		switch {
		case errors.Is(err, store_pebble.ErrStaleBase):
			refusal.ErrorCode = "stale_base"
		case errors.As(err, &pending):
			refusal.ErrorCode = "stage_pending"
			refusal.Data = map[string]any{"need": pending.Need.String(), "published": pending.Published.String()}
			incomplete = true
		case errors.As(err, &links):
			refusal.ErrorCode = "links_not_available"
			refusal.Data = map[string]any{"languages": append([]string{}, links.Languages...)}
			incomplete, coverage = true, links.Error()
		case errors.Is(err, contracts.ErrContractCoverageIncomplete):
			refusal.ErrorCode = "contract_coverage_incomplete"
			refusal.Message = contracts.ErrContractCoverageIncomplete.Error()
			incomplete, coverage = true, refusal.Message
		case errors.Is(err, store_pebble.ErrGroupOff):
			refusal.ErrorCode, profile = "group_off", true
		case errors.Is(err, store_pebble.ErrNotPublished):
			refusal.ErrorCode = "not_published"
		case errors.Is(err, errors.ErrUnsupported):
			refusal.ErrorCode = "unsupported"
		default:
			refusal.ErrorCode = "read_error"
		}
		res = NewStructuredErrorResult(refusal)
	}
	if read == nil || res == nil {
		return res, nil
	}
	// Pinned symbol pages and graph replies can already include a fitted
	// rider. Errors still go through normal decoration.
	if profile && !res.IsError && (req.Params.Name == "search_symbols" && read.symbolPageRendered || (req.Params.Name == "get_callers" || req.Params.Name == "find_usages" || req.Params.Name == "get_file_summary") && read.graphReplyRendered) {
		return res, nil
	}
	return read.decorate(req, res, profile, incomplete || read.nameOnly || read.manifestOnly, coverage), nil
}

func (r *rebuildRead) pendingStages() []string {
	pending := []string{}
	later := false
	for _, next := range store_pebble.CoreStages() {
		if later {
			pending = append(pending, next.String())
		}
		later = later || next == r.witness.Stage
	}
	return pending
}

func (r *rebuildRead) freshnessFields(incomplete bool, coverage string) map[string]any {
	fields := map[string]any{"stage": r.witness.Stage.String(), "pending": r.pendingStages()}
	if r.headID != "" {
		fields["head_id"] = r.headID
	}
	// TODO(b2M build_failed): render the failure marker from this same checkout lease.
	if incomplete {
		fields["complete"] = false
	}
	if coverage != "" {
		fields["coverage"] = coverage
	}
	return fields
}

func (r *rebuildRead) decorate(req mcp.CallToolRequest, res *mcp.CallToolResult, profile, incomplete bool, coverage string) *mcp.CallToolResult {
	fields := r.freshnessFields(incomplete, coverage)
	pending := fields["pending"]
	index := map[string]any{}
	if profile {
		index["profile"] = string(r.witness.Profile)
	}
	text, ok := singleTextContent(res)
	if !ok {
		return res
	}
	if req.Params.Name == "export_graph" && profile {
		fields["index"] = index
		header, _ := json.Marshal(fields)
		return rebuildTextResult(res, "// freshness: "+string(header)+"\n"+text)
	}
	var obj map[string]any
	jsonObject := strings.HasPrefix(strings.TrimSpace(text), "{") && json.Unmarshal([]byte(text), &obj) == nil && obj != nil
	if res.IsError && !jsonObject {
		// The legacy handler may reject arguments with plain text. A
		// pinned refusal uses JSON regardless of the requested format.
		obj = map[string]any{"error_code": string(ErrCodeInvalidArgument), "message": text}
		jsonObject = true
	}
	if jsonObject {
		if existing, ok := obj["freshness"].(map[string]any); ok {
			maps.Copy(existing, fields)
		} else {
			obj["freshness"] = fields
		}
		if profile {
			if existing, ok := obj["index"].(map[string]any); ok {
				existing["profile"] = index["profile"]
			} else {
				obj["index"] = index
			}
		}
		body, err := json.Marshal(obj)
		if err != nil {
			return res
		}
		if !profile {
			return rebuildTextResult(res, string(body))
		}
		return fitRebuildJSONBudget(req, res, body, obj, index)
	}
	pendingJSON, _ := json.Marshal(pending)
	if strings.HasPrefix(text, wire.Tag) {
		gcxFields := maps.Clone(fields)
		gcxFields["pending"] = string(pendingJSON)
		delete(gcxFields, "coverage")
		if profile {
			gcxFields["index.profile"] = index["profile"]
		}
		body, _ := injectGCXHeaderMeta(text, gcxFields)
		return fitRebuildGCXBudget(req, res, body, coverage, fields, index)
	}
	return fitRebuildPrefixedBudget(req, res, r.textPrefix(req, profile, incomplete, coverage), text, r.budgetTOON, fields, index)
}

// textPrefix is shared with the diagram renderer so its row fit reserves the
// same bytes that decoration will publish.
func (r *rebuildRead) textPrefix(req mcp.CallToolRequest, profile, incomplete bool, coverage string) string {
	pendingJSON, _ := json.Marshal(r.pendingStages())
	line := "stage=" + r.witness.Stage.String() + " pending=" + string(pendingJSON)
	if r.headID != "" {
		line += " head_id=" + r.headID
	}
	if incomplete {
		line += " complete=false"
	}
	if coverage != "" {
		line += " " + coverage
	}
	if profile {
		line += " index.profile=" + string(r.witness.Profile)
	}
	switch req.GetString("format", "") {
	case "mermaid":
		line = "%% " + line
	case "dot":
		line = "// " + line
	}
	return line + "\n"
}
