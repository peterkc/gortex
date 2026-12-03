package mcp

import (
	"context"
	"errors"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/indexer"
)

// errStructuralReplaceMoved reports that a file replacement began or ended
// while a delete read the graph, so its reads may hold an empty file.
var errStructuralReplaceMoved = errors.New("a file replacement ran during the safe-delete reads")

// structuralReplaceSnapshot is each indexer's replace sequence, observed with
// no replacement in flight (indexer.StructuralReplaceState).
type structuralReplaceSnapshot map[*indexer.Indexer]uint64

// unchanged reports whether no replacement began or ended since the snapshot.
// The snapshot is taken with every indexer idle and begin advances the
// sequence, so an equal sequence also means no replacement is in flight.
func (snapshot structuralReplaceSnapshot) unchanged() bool {
	for idx, seq := range snapshot {
		if now, _ := idx.StructuralReplaceState(); now != seq {
			return false
		}
	}
	return true
}

// safeDeleteReplaceTestHooks lets tests act at the two points of the guard:
// right after an idle snapshot, and when the guard waits on a replacement.
var safeDeleteReplaceTestHooks struct {
	snapshotted, waiting func()
}

func (s *Server) structuralReplaceIndexers() []*indexer.Indexer {
	if s.multiIndexer != nil {
		var out []*indexer.Indexer
		for _, prefix := range s.multiIndexer.RepoPrefixes() {
			if idx := s.multiIndexer.GetIndexer(prefix); idx != nil {
				out = append(out, idx)
			}
		}
		return out
	}
	if s.indexer != nil {
		return []*indexer.Indexer{s.indexer}
	}
	return nil
}

// safeDeleteOutsideStructuralReplace runs a non-dry-run delete only on reads
// taken while no indexer was between a file's eviction and its re-add: an
// external save's reindex empties the caller's file for that gap, and a
// reference count read there would wrongly allow the delete. It waits for an
// in-flight replacement until the request's relation deadline, starts the
// reads over when one began or ended during them, and refuses with a typed
// retriable error when the deadline passes first. It never deletes on a read
// that overlapped a file replacement. A whole-repository re-index evicts
// outside these windows and is not covered.
func (s *Server) safeDeleteOutsideStructuralReplace(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	deadline := relationWaitDeadline(ctx, takeRequestFreshness(&req))
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	indexers := s.structuralReplaceIndexers()
	for {
		snapshot := make(structuralReplaceSnapshot, len(indexers))
		var busy <-chan struct{}
		for _, idx := range indexers {
			seq, idle := idx.StructuralReplaceState()
			snapshot[idx] = seq
			if idle != nil && busy == nil {
				busy = idle
			}
		}
		if busy != nil {
			if hook := safeDeleteReplaceTestHooks.waiting; hook != nil {
				hook()
			}
			select {
			case <-busy:
				continue
			case <-timer.C:
				return reindexInFlightRefusal(), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if hook := safeDeleteReplaceTestHooks.snapshotted; hook != nil {
			hook()
		}
		result, err := s.safeDeleteSymbolOnce(ctx, req, snapshot)
		if !errors.Is(err, errStructuralReplaceMoved) {
			return result, err
		}
		select {
		case <-timer.C:
			return reindexInFlightRefusal(), nil
		default:
		}
	}
}

func reindexInFlightRefusal() *mcp.CallToolResult {
	return metadataTransientResult(ErrCodeFileViewPending,
		"a file is being re-indexed; references cannot be counted until it is re-added", "reindex_in_flight")
}
