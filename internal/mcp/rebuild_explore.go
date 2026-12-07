package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/search/rerank"
)

const (
	rebuildExploreHitInstruction  = "These are provisional source declaration matches. No ranked or relationship result is claimed. Continue the task."
	rebuildExploreMissInstruction = "No matching source declarations in this scope. This is not a ranked or relationship result. Continue the task."
)

func (s *Server) handleRebuildExplore(ctx context.Context, req mcp.CallToolRequest, read *rebuildRead, task string) (*mcp.CallToolResult, error) {
	if err := read.snapshot.RequireStage(store_pebble.StageFileGraph); err != nil {
		return nil, err
	}
	resolved, refusal := s.resolveScope(ctx, req, IntentLocate)
	if refusal != nil {
		return refusal, nil
	}
	if classifyExploreArtifactIntent(task).active {
		return nil, fmt.Errorf("pinned Explore artifact or content evidence: %w", errors.ErrUnsupported)
	}
	needle := shapeExploreQuery(task)
	class := exploreQueryClass(needle)
	switch class {
	case rerank.QueryClassSymbol:
		// The folded candidate index matches bare names, not paths or qualified names.
		if !sourceDeclarationQueryText(needle) || strings.ContainsAny(needle, ".:") {
			return nil, fmt.Errorf("pinned Explore declaration query shape: %w", errors.ErrUnsupported)
		}
	case rerank.QueryClassConcept:
		if read.witness.Stage == store_pebble.StageSearch {
			return nil, fmt.Errorf("pinned Explore ranked retrieval: %w", errors.ErrUnsupported)
		}
	default:
		return nil, fmt.Errorf("pinned Explore declaration query shape: %w", errors.ErrUnsupported)
	}
	read.partial = true
	opts := queryOptionsForResolvedScope(resolved)
	session, bound := s.sessionScopeOptions(ctx)
	var nodes []*graph.Node
	if class == rerank.QueryClassSymbol && rebuildFileScopeAllows(opts, read.checkout) &&
		(!bound || rebuildFileScopeAllows(session, read.checkout)) {
		// Intersect the resolved and session scopes with the selected checkout before limiting matches.
		if read.checkout.RepoPrefix != "" {
			opts.RepoAllow = map[string]bool{read.checkout.RepoPrefix: true}
		}
		opts.SearchNodeFilter = func(n *graph.Node) bool {
			if n.FilePath == "" || (n.RepoPrefix == "") != (read.checkout.RepoPrefix == "") || !exploreLocalizableKind(n.Kind) {
				return false
			}
			switch n.Kind {
			case graph.KindContract, graph.KindContractBridge, graph.KindConfigKey:
				return false
			default:
				return true
			}
		}
		limit := clampInt(req.GetInt("max_symbols", exploreDefaultMaxSymbols), 1, exploreMaxMaxSymbols)
		var err error
		nodes, _, err = nameOnlySymbolCandidates(ctx, read.snapshot, needle, limit, opts)
		if err != nil {
			return nil, err
		}
	}
	if len(nodes) > 0 && read.witness.Stage != store_pebble.StageFileGraph {
		var missing *store_pebble.ErrLinksNotAvailable
		if err := read.snapshot.RequireRelationCoverageContext(ctx, nil, nil); errors.As(err, &missing) {
			read.coverage = missing.Error()
		} else if err != nil {
			return nil, err
		}
	}
	if err := errors.Join(ctx.Err(), read.snapshot.ReadError()); err != nil {
		return nil, err
	}
	instruction := rebuildExploreHitInstruction
	if len(nodes) == 0 {
		instruction = rebuildExploreMissInstruction
	}
	if !req.GetBool("localize", false) {
		var body strings.Builder
		fmt.Fprintf(&body, "EXPLORE — %s\n\nDECLARATION-ONLY\n%s", truncateOneLine(task, 200), instruction)
		for i, n := range nodes {
			sep := "\n"
			if i == 0 {
				sep = "\n\n"
			}
			fmt.Fprintf(&body, "%s%d. %s  %s  ·  %s  ·  id: %s", sep, i+1, n.Name, n.Kind, nodeLoc(n), n.ID)
			if sig := compactLocalizationField(n.RetrievalMetadata().Signature, localizationMaxSignatureRunes); sig != "" {
				fmt.Fprintf(&body, "\n```%s\n%s\n```", fenceLang(n.Language), sig)
			}
		}
		return mcp.NewToolResultText(body.String()), nil
	}

	completion := newLocalizationAdvisoryCompletion()
	completion.Instruction = instruction
	envelope := localizationExploreEnvelope{
		Completion: completion,
		Files:      make([]string, 0, len(nodes)),
		Symbols:    make([]string, 0, len(nodes)),
		Evidence:   make([]localizationEvidence, 0, len(nodes)),
	}
	for i, n := range nodes {
		meta := n.RetrievalMetadata()
		path := nodeDisplayPath(n)
		envelope.Files = append(envelope.Files, path)
		envelope.Symbols = append(envelope.Symbols, n.ID)
		envelope.Evidence = append(envelope.Evidence, localizationEvidence{
			Rank: i + 1, ID: n.ID, Name: compactLocalizationField(n.Name, localizationMaxNameRunes),
			Kind: string(n.Kind), File: path, Line: n.StartLine, EndLine: n.EndLine,
			QualName:   compactLocalizationField(meta.QualName, localizationMaxQualNameRunes),
			Signature: compactLocalizationField(meta.Signature, localizationMaxSignatureRunes),
		})
	}
	body, err := json.Marshal(struct {
		localizationExploreEnvelope
		Scope string `json:"scope"`
	}{envelope, "declarations"})
	if err != nil {
		return nil, err
	}
	s.localizationFor(ctx).keepOpenForTask(task)
	return attachLocalizationHostEnvelope(mcp.NewToolResultText(string(body)), completion, nil), nil
}
