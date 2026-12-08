package mcp

import (
	"context"
	"errors"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/zzet/gortex/internal/graph/store_pebble"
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

func (s *Server) tryRebuildRead(ctx context.Context, req mcp.CallToolRequest, fixture, unsupported bool, capabilities capabilityRequest, h server.ToolHandlerFunc) (*mcp.CallToolResult, error, bool) {
	if read := rebuildReadFromContext(ctx); read != nil {
		if read.checkout.pilot {
			leaf, invalid := s.rebuildPilotLeaf(req, s.contractConsumerRequest(req))
			if invalid != nil {
				res, err := finishRebuildRead(ctx, leaf, read, invalid, nil)
				return res, err, true
			}
			if err := rebuildPilotLeafError(leaf.Params.Name, read.witness.Profile); err != nil {
				res, finishErr := finishRebuildRead(ctx, leaf, read, nil, err)
				return res, finishErr, true
			}
		}
		res, err := s.invokeAcknowledgedLeaf(ctx, req, h)
		return res, err, true
	}
	// An ordinary opener cannot return a pilot pin. Keep Native-only modes
	// from opening and releasing an unrelated rebuild snapshot.
	if !fixture && !s.pinRebuildAllowsPilot {
		return nil, nil, false
	}
	pin, err := s.pinRebuildSnapshot(ctx)
	if pin.Release != nil {
		defer pin.Release()
	}
	if pin.Snapshot != nil {
		defer pin.Snapshot.Close()
	}
	if !fixture && !pin.pilot {
		return nil, nil, false
	}
	res, serveErr := s.serveRebuildRead(ctx, req, pin, err, unsupported, capabilities, h)
	return res, serveErr, true
}
