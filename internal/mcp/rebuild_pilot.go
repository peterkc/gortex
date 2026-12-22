package mcp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/search/rerank"
)

// WithPilotAdmission marks a pin selected by the checkout owner. Keep this
// marker even when opening that selected pin fails, so the request cannot fall
// through to Native. No request option or path spelling confers admission.
func (p RebuildSnapshotPin) WithPilotAdmission() RebuildSnapshotPin {
	p.pilot = true
	return p
}

// The metadata compatibility operation is deliberately absent from public
// dispatch. Recognize it here only to refuse it on an owner-selected pin.
func pilotMetadataCompat(req mcp.CallToolRequest) bool {
	spec := symbolMetadataCompat
	return req.Params.Name == spec.Facade && facadeRequestOperation(spec.Facade, req) == spec.Operation
}

func (s *Server) rebuildPilotLeaf(req, leaf mcp.CallToolRequest) (mcp.CallToolRequest, *mcp.CallToolResult) {
	if !pilotMetadataCompat(req) {
		return leaf, nil
	}
	spec := symbolMetadataCompat
	input := req.GetArguments()
	if invalid := s.validateFacadeInput(spec, input); invalid != nil {
		return leaf, invalid
	}
	leaf.Params.Name = spec.Legacy
	leaf.Params.Arguments = normalizeFacadeArguments(spec, input)
	leaf.Params.RawArguments = nil
	if _, err := leaf.RequireString("id"); err != nil {
		return leaf, mcp.NewToolResultError("id is required")
	}
	return leaf, nil
}

func pilotReadLeaf(leaf string) bool {
	return leaf == "find_usages" || leaf == "get_callers" || leaf == "get_file_summary" || pilotSymbolRefusal(leaf)
}

func pilotSymbolRefusal(leaf string) bool {
	return leaf == "get_symbol" || leaf == "get_symbol_source"
}

// Decide before invoking the direct handler or any facade target lookup.
func rebuildPilotLeafError(leaf string, profile store_pebble.Profile) error {
	if pilotSymbolRefusal(leaf) {
		return fmt.Errorf("%s on the pilot pin: %w", leaf, errors.ErrUnsupported)
	}
	if (leaf == "find_usages" || leaf == "get_file_summary") && profile != store_pebble.FullProfile {
		return fmt.Errorf("%s needs the Full profile (head profile: %s): %w", leaf, profile, errors.ErrUnsupported)
	}
	return nil
}

// The registry is broader than D164. Decide on the lowered request, not
// the facade name, and refuse unknown tools and modes by default.
func rebuildPilotAllowsRequest(req, leaf mcp.CallToolRequest, read *rebuildRead, capabilities capabilityRequest) bool {
	switch leaf.Params.Name {
	case "search_symbols", "get_callers", "find_usages", "get_file_summary", "trace_path":
		return true
	case "explore":
		// An unknown facade mode may retain the same tool name when lowering.
		switch facadeRequestOperation(req.Params.Name, req) {
		case "task", "localize":
		default:
			return false
		}
		task := strings.TrimSpace(leaf.GetString("task", ""))
		if task == "" || classifyExploreArtifactIntent(task).active {
			return false
		}
		needle := shapeExploreQuery(task)
		requireRank := slices.Contains(capabilities.required, graphview.CapSearchSymbols)
		switch exploreQueryClass(needle) {
		case rerank.QueryClassConcept:
			return requireRank || read.witness.Stage == store_pebble.StageSearch
		case rerank.QueryClassSymbol:
			return (requireRank || read.selectedSearch()) && sourceDeclarationQueryText(needle) && !strings.ContainsAny(needle, ".:")
		}
	}
	return false
}

// prepareRebuildLeaf applies the same lowered mode check to a fresh or held
// pin. For an unmarked pin it only extracts the existing facade controls.
func (s *Server) prepareRebuildLeaf(req, leaf mcp.CallToolRequest, read *rebuildRead, capabilities capabilityRequest) (mcp.CallToolRequest, capabilityRequest, *mcp.CallToolResult, error) {
	if read.checkout.pilot {
		var invalid *mcp.CallToolResult
		leaf, invalid = s.rebuildPilotLeaf(req, leaf)
		if invalid != nil {
			return leaf, capabilities, invalid, nil
		}
		if err := rebuildPilotLeafError(leaf.Params.Name, read.witness.Profile); err != nil {
			return leaf, capabilities, nil, err
		}
	}
	// Outer controls were removed. Read controls lowered from a facade
	// even if the facade and leaf share a name, as Explore does.
	if leaf.Params.Name != req.Params.Name || isFacadeToolName(req.Params.Name) {
		nested, err := takeCapabilityRequest(&leaf)
		if err != nil {
			return leaf, capabilities, mcp.NewToolResultError(err.Error()), nil
		}
		capabilities.required = append(capabilities.required, nested.required...)
		capabilities.optional = append(capabilities.optional, nested.optional...)
		capabilities.requireComplete = capabilities.requireComplete || nested.requireComplete
	}
	if read.checkout.pilot && !rebuildPilotAllowsRequest(req, leaf, read, capabilities) {
		return leaf, capabilities, nil, fmt.Errorf("%s not served on the pilot pin: %w", leaf.Params.Name, errors.ErrUnsupported)
	}
	return leaf, capabilities, nil, nil
}

func (s *Server) tryRebuildRead(ctx context.Context, req mcp.CallToolRequest, fixture, unsupported bool, capabilities capabilityRequest, h server.ToolHandlerFunc) (*mcp.CallToolResult, error, bool) {
	if read := rebuildReadFromContext(ctx); read != nil {
		if read.checkout.pilot {
			leaf, caps, invalid, err := s.prepareRebuildLeaf(req, s.contractConsumerRequest(req), read, capabilities)
			if invalid != nil || err != nil {
				res, finishErr := finishRebuildRead(ctx, leaf, read, invalid, err)
				return res, finishErr, true
			}
			// Keep per-call capability flags separate from the held read.
			current := *read
			if err := checkRebuildReadCapabilities(ctx, leaf, &current, caps, unsupported); err != nil {
				res, finishErr := finishRebuildRead(ctx, leaf, &current, nil, err)
				return res, finishErr, true
			}
			ctx = context.WithValue(ctx, rebuildReadKey{}, &current)
		}
		res, err := s.invokeAcknowledgedLeaf(ctx, req, h)
		return res, err, true
	}
	// An ordinary opener cannot return a pilot pin. Keep Native-only modes
	// from opening and releasing an unrelated rebuild snapshot.
	var pin RebuildSnapshotPin
	var err error
	if scope, ok := ctx.Value(admittedSearchScopeKey{}).(admittedSearchScope); ok && s.pinRebuildSearch != nil {
		if scope.root == "" {
			return nil, nil, false
		}
		pin, err = s.pinRebuildSearch(ctx, scope.root)
		if !pin.pilot && pin.Snapshot == nil {
			if err == nil {
				err = store_pebble.ErrStaleBase // Selection changed after admission.
			}
			pin = pin.WithPilotAdmission()
		}
		if pin.pilot {
			pin.searchPrefix = scope.prefix
			if idx := s.multiIndexer.GetIndexer(scope.prefix); idx != nil {
				pin.searchWorkspace, pin.searchProject = idx.WorkspaceID(), idx.ProjectID()
			}
		}
	} else {
		if !fixture && !s.pinRebuildAllowsPilot {
			return nil, nil, false
		}
		pin, err = s.pinRebuildSnapshot(ctx)
	}
	if pin.Release != nil {
		defer pin.Release()
	}
	if pin.Snapshot != nil {
		defer pin.Snapshot.Close()
	}
	// An empty successful pin selects Native, even for a tool with a fixture
	// renderer. A marked pin owns the request even when its open failed.
	if !pin.pilot && (!fixture || pin.Snapshot == nil && err == nil) {
		return nil, nil, false
	}
	res, serveErr := s.serveRebuildRead(ctx, req, pin, err, unsupported, capabilities, h)
	return res, serveErr, true
}
