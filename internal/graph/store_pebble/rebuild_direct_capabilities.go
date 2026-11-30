package store_pebble

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"path/filepath"
	"strings"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathkey"
)

const rebuildCapabilityRowLimit = 16 << 20

// RebuildDirectCapabilities lets tests exercise the direct writer in isolation.
// The worker uses RebuildCapabilities.
func (b *BuildStore) RebuildDirectCapabilities(ctx context.Context, receipts iter.Seq2[ParseFacts, error],
	processMechanism func(string) string, processImport func(string, string) (path, symbol string),
) error {
	_, err := b.rebuildCapabilities(ctx, receipts, processMechanism, processImport, nil, 0)
	return err
}

// RebuildCapabilities elects and proves both sets of winners before writing
// the combined native capability stage to the private graph. On error the
// worker discards the private graph without publishing these relations.
func (b *BuildStore) RebuildCapabilities(ctx context.Context, receipts iter.Seq2[ParseFacts, error],
	processMechanism func(string) string, processImport func(string, string) (path, symbol string),
	rules ReceiverMutationRules, spillAt int,
) (ReceiverMutationStats, error) {
	return b.rebuildCapabilities(ctx, receipts, processMechanism, processImport, &rules, spillAt)
}

// A nil rules argument is used only by the direct-only tests.
func (b *BuildStore) rebuildCapabilities(ctx context.Context, receipts iter.Seq2[ParseFacts, error],
	processMechanism func(string) string, processImport func(string, string) (path, symbol string),
	rules *ReceiverMutationRules, spillAt int,
) (stats ReceiverMutationStats, err error) {
	prefix := []byte{'g', 'c'}
	occupied, err := rebuildGuardHasPrefix(ctx, b.pending, prefix)
	if err != nil {
		return stats, err
	}
	if occupied {
		return stats, invalid("direct capability scratch range occupied")
	}
	defer func() {
		err = errors.Join(err, b.pending.DeleteRange(prefix, prefixEnd(prefix), pebble.NoSync))
		if err != nil {
			stats = ReceiverMutationStats{}
		}
	}()
	s := rebuildCapabilityScratch{db: b.pending}
	if err := s.elect(ctx, b.RebuildView(), processMechanism); err != nil {
		return stats, err
	}
	winners := rebuildCapabilityKey('w')
	hasWinners, err := rebuildGuardHasPrefix(ctx, b.pending, winners)
	if err != nil {
		return stats, err
	}
	if rules != nil {
		stats, err = b.RebuildView().visitReceiverMutations(ctx, filepath.Join(b.scratchParent, "pending"), spillAt,
			*rules, s.masksReceiver, s.receiverSink())
		if err != nil {
			return stats, err
		}
	}
	if !hasWinners && stats.Emitted == 0 {
		return stats, nil
	}
	visit := func(visit func(*graph.Edge) error) error {
		return pendingVisit(ctx, b.pending, winners, func(r row) error {
			input, err := decodeEdgeLight(r.value)
			if err != nil {
				return err
			}
			return visit(input)
		})
	}
	if err := visit(func(e *graph.Edge) error {
		keys := [][]byte{rebuildCapabilityKey('n', e.From), rebuildCapabilityKey('n', e.To), rebuildCapabilityRecorder('e', e, e.To)}
		switch e.Kind {
		case graph.EdgeCalls:
			name, err := s.resolvedCallName(e.To)
			if err != nil {
				return err
			}
			if name != "" {
				keys = append(keys, rebuildCapabilityRecorder('r', e, name))
			}
		case graph.EdgeReads, graph.EdgeWrites:
			keys = append(keys, rebuildCapabilityRecorder('r', e, ""))
		}
		for _, k := range keys {
			if err := s.put(k, []byte{rebuildCapabilityWanted}); err != nil {
				return err
			}
		}
		if e.Kind == graph.EdgeCalls {
			return s.put(rebuildCapabilityExternal(e, e.To), []byte{rebuildCapabilityWanted})
		}
		return nil
	}); err != nil {
		return stats, err
	}
	for facts, err := range receipts {
		if err != nil {
			return stats, err
		}
		if err := s.record(ctx, facts, processImport, stats.Emitted != 0); err != nil {
			return stats, err
		}
	}
	var first *graph.Edge
	var count uint64
	check := func(e *graph.Edge, proved bool, err error) error {
		if err != nil || proved {
			return err
		}
		if first == nil || rebuildCapabilityLess(e, first) {
			first = e
		}
		count++
		return nil
	}
	if err := visit(func(e *graph.Edge) error {
		proved, err := s.proves(e, processImport)
		return check(e, proved, err)
	}); err != nil {
		return stats, err
	}
	if stats.Emitted != 0 {
		if err := s.visitReceiver(ctx, func(e *graph.Edge, callKey string) error {
			proved, err := s.provesReceiver(e, []byte(callKey))
			return check(e, proved, err)
		}); err != nil {
			return stats, err
		}
	}
	if count != 0 {
		return stats, &RebuildUnknownProvenanceError{Count: count, First: graph.EdgeIdentityFor(first)}
	}
	if rules != nil && hasWinners {
		// Preserve the combined pass's previous admission limit. The input
		// and winner row checks do not charge the former key's repo prefix.
		if err := visit(s.checkDirectWinnerSize); err != nil {
			return stats, err
		}
	}
	return stats, b.withWrites(func() error {
		// Edge winners have disjoint saved keys; repeated process nodes have
		// the same payload regardless of which source is written first.
		written := make(map[string]bool)
		if err := visit(func(input *graph.Edge) error {
			e, mechanism := rebuildDirectCapability(input, processMechanism)
			if mechanism != "" && !written[mechanism] {
				n := &graph.Node{ID: e.To, Kind: graph.KindString, Name: mechanism,
					Meta: map[string]any{"context": "process", "mechanism": mechanism}}
				if err := b.writeNode(n); err != nil {
					return err
				}
				written[mechanism] = true
			}
			return b.addEdgeWithCustody(e, rebuildEdgeCustody{proof: rebuildProofDirect})
		}); err != nil {
			return err
		}
		if stats.Emitted == 0 {
			return nil
		}
		return s.visitReceiver(ctx, func(e *graph.Edge, _ string) error {
			return b.addEdgeWithCustody(e, rebuildEdgeCustody{proof: rebuildProofReceiver})
		})
	})
}

type rebuildCapabilityScratch struct{ db *pebble.DB }

const (
	rebuildCapabilityWanted byte = 1 << iota
	rebuildCapabilityProved
	rebuildCapabilityUnproved
)

func rebuildCapabilityKey(column byte, parts ...string) []byte {
	return keyStrings([]byte{'g', 'c', column}, parts...)
}

func rebuildCapabilityRecorder(column byte, e *graph.Edge, target string) []byte {
	key := rebuildCapabilityKey(column, e.From, string(e.Kind), e.FilePath)
	if column != 'r' || target != "" {
		key = appendKeyString(key, target)
	}
	return appendKeyLine(key, e.Line)
}

func rebuildPendingCallName(target string) string {
	// Bare and wildcard-member placeholders carry a name, with or without
	// a repo prefix. Do not collapse a structured stub to its last token.
	name := strings.TrimPrefix(graph.UnresolvedName(target), "*.")
	if strings.ContainsAny(name, ".:\\") {
		return ""
	}
	return name
}

func (s rebuildCapabilityScratch) resolvedCallName(target string) (string, error) {
	if graph.IsUnresolvedTarget(target) {
		return "", nil
	}
	n, err := s.node(target, decodeNodeLight)
	if err != nil || n == nil || (n.Kind != graph.KindFunction && n.Kind != graph.KindMethod) {
		return "", err
	}
	return n.Name, nil
}

func rebuildCapabilityExternal(e *graph.Edge, target string) []byte {
	return appendKeyLine(rebuildCapabilityKey('x', e.From, e.FilePath, target), e.Line)
}

func (s rebuildCapabilityScratch) put(k, v []byte) error {
	if len(k)+len(v) > rebuildCapabilityRowLimit {
		return fmt.Errorf("%w: direct capability scratch row", ErrRebuildLinkInputSize)
	}
	return s.db.Set(k, v, pebble.NoSync)
}

func (s rebuildCapabilityScratch) state(k []byte) (byte, error) {
	return pendingGet(s.db, k, func(v []byte) (byte, error) {
		if len(v) != 1 {
			return 0, invalid("direct capability evidence")
		}
		return v[0], nil
	})
}

func (s rebuildCapabilityScratch) note(k []byte, proved bool) error {
	prior, err := s.state(k)
	if err != nil || prior == 0 {
		return err
	}
	bit := rebuildCapabilityUnproved
	if proved {
		bit = rebuildCapabilityProved
	}
	if prior&bit != 0 {
		return nil
	}
	return s.put(k, []byte{prior | bit})
}

// masksReceiver applies the cross-site pair priority only to empty-via
// claims. Other claims lose only at the same saved identity.
func (s rebuildCapabilityScratch) masksReceiver(e *graph.Edge) (bool, error) {
	key := rebuildCapabilityKey('w', e.From, e.To, string(e.Kind))
	direct, err := pendingGet(s.db, key, decodeEdgeLight)
	if err != nil || direct == nil {
		return false, err
	}
	via, _ := e.Meta["via"].(string)
	return via == "" || (direct.FilePath == e.FilePath && direct.Line == e.Line), nil
}

func rebuildCapabilityReceiverTags(e *graph.Edge) (string, bool) {
	field, _ := e.Meta["recv_field"].(string)
	self, _ := e.Meta["recv_self"].(bool)
	return field, self
}

func rebuildCapabilityReceiverRecorder(column byte, e *graph.Edge, target string) []byte {
	key := rebuildCapabilityRecorder(column, e, target)
	field, self := rebuildCapabilityReceiverTags(e)
	return appendBool(appendKeyString(key, field), self)
}

// receiverSink stages only unmasked winners, preserving receiver claim order.
// The call witness is not part of the output edge or its stored metadata.
func (s rebuildCapabilityScratch) receiverSink() func(*graph.Edge, string) error {
	var ordinal uint64
	return func(e *graph.Edge, callee string) error {
		id := pendingEdgeKey(&graph.Edge{From: e.From, To: callee, Kind: graph.EdgeCalls, FilePath: e.FilePath, Line: e.Line})
		call, err := s.receiverCall(id)
		if err != nil {
			return err
		}
		keys := [][]byte{
			rebuildCapabilityKey('n', e.From), rebuildCapabilityKey('n', e.To), rebuildCapabilityReceiverRecorder('b', call, call.To),
		}
		name, err := s.resolvedCallName(call.To)
		if err != nil {
			return err
		}
		if name != "" {
			keys = append(keys, rebuildCapabilityReceiverRecorder('m', call, name))
		}
		for _, key := range keys {
			if err := s.put(key, []byte{rebuildCapabilityWanted}); err != nil {
				return err
			}
		}
		value, err := encodeEdge(e)
		if err != nil {
			return err
		}
		// The live graph stays quiet until all proof is complete.
		ordinal++
		return s.put(binary.BigEndian.AppendUint64(rebuildCapabilityKey('i'), ordinal),
			append(appendKeyString(nil, string(id)), value...))
	}
}

func (s rebuildCapabilityScratch) visitReceiver(ctx context.Context, visit func(*graph.Edge, string) error) error {
	return pendingVisit(ctx, s.db, rebuildCapabilityKey('i'), func(r row) error {
		id, raw, err := readKeyString(r.value)
		if err != nil {
			return err
		}
		e, err := decodeEdge(raw)
		if err != nil {
			return err
		}
		return visit(e, id)
	})
}

func (s rebuildCapabilityScratch) receiverCall(id []byte) (*graph.Edge, error) {
	call, err := pendingGet(s.db, id, func(value []byte) (*graph.Edge, error) {
		if err := checkReceiverInput(id, value); err != nil {
			return nil, err
		}
		return decodeEdge(value)
	})
	if err != nil {
		return nil, err
	}
	if call == nil || call.Kind != graph.EdgeCalls || !bytes.Equal(id, pendingEdgeKey(call)) {
		return nil, invalid("receiver claim has no exact live call")
	}
	return call, nil
}

func (s rebuildCapabilityScratch) provesReceiver(e *graph.Edge, id []byte) (bool, error) {
	const exact = rebuildCapabilityWanted | rebuildCapabilityProved
	for _, id := range [...]string{e.From, e.To} {
		state, err := s.state(rebuildCapabilityKey('n', id))
		if err != nil || state != exact {
			return false, err
		}
	}
	call, err := s.receiverCall(id)
	if err != nil {
		return false, err
	}
	stationary, err := s.state(rebuildCapabilityReceiverRecorder('b', call, call.To))
	if err != nil {
		return false, err
	}
	name, err := s.resolvedCallName(call.To)
	if err != nil || name == "" {
		// A pending target is not a move. Only its exact recorder counts.
		return stationary == exact, err
	}
	moving, err := s.state(rebuildCapabilityReceiverRecorder('m', call, name))
	return stationary|moving == exact, err
}

func (s rebuildCapabilityScratch) checkDirectWinnerSize(e *graph.Edge) error {
	n, err := s.node(e.From, decodeNodeLight)
	if err != nil || n == nil {
		return err // A successful proof already required the live source.
	}
	value, err := encodeEdge(e)
	if err != nil {
		return err
	}
	// The old key used a three-byte prefix instead of the two-byte
	// pending edge prefix, plus a terminated repository string.
	keySize := len(pendingEdgeKey(e)) + 3 + len(n.RepoPrefix) + strings.Count(n.RepoPrefix, "\x00")
	if keySize+len(value) > rebuildCapabilityRowLimit {
		return fmt.Errorf("%w: direct capability scratch row", ErrRebuildLinkInputSize)
	}
	return nil
}

func (s rebuildCapabilityScratch) node(id string, decode func([]byte) (*graph.Node, error)) (*graph.Node, error) {
	k := pendingNodeKey(id)
	return pendingGet(s.db, k, func(v []byte) (*graph.Node, error) {
		if len(k)+len(v) > rebuildCapabilityRowLimit {
			return nil, fmt.Errorf("%w: direct capability endpoint", ErrRebuildLinkInputSize)
		}
		n, err := decode(v)
		if err == nil && n.ID != id {
			return nil, invalid("direct capability node identity does not match key")
		}
		return n, err
	})
}

func (s rebuildCapabilityScratch) elect(ctx context.Context, view RebuildView, process func(string) string) error {
	return view.visit(ctx, []byte{familyEdge, edgeOut}, func(_ *pebble.Snapshot, r row) error {
		kind, err := rebuildAttributionEdgeKind(r.key)
		if err != nil || !rebuildDirectCapabilityKind(kind) {
			return err
		}
		if len(r.key)+len(r.value) > rebuildCapabilityRowLimit {
			return fmt.Errorf("%w: direct capability input", ErrRebuildLinkInputSize)
		}
		e, err := guardLightEdge(r)
		if err != nil {
			return err
		}
		out, _ := rebuildDirectCapability(e, process)
		if out == nil {
			return nil
		}
		if out.Kind == graph.EdgeAccessesField {
			n, err := s.node(e.To, decodeNodeLight)
			if err != nil || n == nil || n.Kind != graph.KindField {
				return err
			}
		}
		k := rebuildCapabilityKey('w', out.From, out.To, string(out.Kind))
		prior, err := pendingGet(s.db, k, decodeEdgeLight)
		if err != nil || prior != nil && !rebuildCapabilityLess(e, prior) {
			return err
		}
		v, err := encodeEdge(e)
		if err != nil {
			return err
		}
		return s.put(k, v)
	})
}

func (s rebuildCapabilityScratch) record(ctx context.Context, facts ParseFacts,
	processImport func(string, string) (string, string), receiver bool,
) error {
	file, language := pathkey.Normalize(facts.File.FilePath), facts.EffectiveLanguage
	supported := language == "go" || language == "javascript" || language == "typescript"
	// Borrow only these structured import paths from one bounded receipt.
	var imports map[string]bool
	for _, n := range facts.Nodes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if supported && n.Kind == graph.KindImport && n.FilePath == file && n.Language == language {
			if path, ok := n.Meta["path"].(string); ok {
				if imports == nil {
					imports = make(map[string]bool)
				}
				imports[path] = true
			}
		}
		k := rebuildCapabilityKey('n', n.ID)
		state, err := s.state(k)
		if err != nil {
			return err
		}
		if state == 0 || state&rebuildCapabilityUnproved != 0 {
			continue
		}
		if !supported || n.FilePath != file {
			if err := s.note(k, false); err != nil {
				return err
			}
			continue
		}
		live, err := s.node(n.ID, decodeNodeLight)
		if err != nil {
			return err
		}
		// Test stamping may have changed metadata. Prove the definition
		// attributes this pass reads, not a stale copy of the entire node.
		if live != nil && live.FilePath == file && live.Kind == n.Kind && live.Name == n.Name &&
			live.Language == n.Language && live.RepoPrefix == n.RepoPrefix {
			if err := s.note(k, true); err != nil {
				return err
			}
		}
	}
	for _, e := range facts.Edges {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !rebuildDirectCapabilityKind(e.Kind) {
			continue
		}
		proved := supported && e.FilePath == file
		var callName string
		if e.Kind == graph.EdgeCalls {
			callName = rebuildPendingCallName(e.To)
		}
		if receiver && e.Kind == graph.EdgeCalls {
			field, self := rebuildCapabilityReceiverTags(e)
			if field != "" || self {
				if err := s.note(rebuildCapabilityReceiverRecorder('b', e, e.To), proved); err != nil {
					return err
				}
				if callName != "" {
					if err := s.note(rebuildCapabilityReceiverRecorder('m', e, callName), proved); err != nil {
						return err
					}
				}
			}
		}
		if err := s.note(rebuildCapabilityRecorder('e', e, e.To), proved); err != nil {
			return err
		}
		// Field evidence keeps its existing site key. A moving call must
		// name the same callee; structured process externs are proved below.
		if callName != "" || ((e.Kind == graph.EdgeReads || e.Kind == graph.EdgeWrites) && graph.IsUnresolvedTarget(e.To)) {
			if err := s.note(rebuildCapabilityRecorder('r', e, callName), proved); err != nil {
				return err
			}
		}
		if e.Kind != graph.EdgeCalls {
			continue
		}
		// A stationary raw call cannot certify attribution of the same key.
		if proved {
			if err := s.note(rebuildCapabilityExternal(e, e.To), false); err != nil {
				return err
			}
		}
		name := graph.UnresolvedName(e.To)
		if !strings.HasPrefix(name, "extern::") {
			continue
		}
		path, symbol := processImport(language, e.To)
		if proved && !imports[path] {
			continue
		}
		caller, err := s.node(e.From, decodeNodeLight)
		if err != nil {
			return err
		}
		if caller == nil || (proved && caller.Language != language) {
			continue
		}
		if !proved {
			path, symbol = processImport(caller.Language, graph.UnresolvedMarker+name)
		}
		if path == "" {
			continue
		}
		// Match the native extern terminal rule: the first path component
		// decides stdlib vs dep. The Go classifier only admits stdlib paths.
		target := graph.StubID(caller.RepoPrefix, graph.StubKindStdlib, path, symbol)
		if first, _, _ := strings.Cut(path, "/"); first == "" || strings.Contains(first, ".") {
			target = "dep::" + path + "::" + symbol
		}
		if err := s.note(rebuildCapabilityExternal(e, target), proved); err != nil {
			return err
		}
	}
	return nil
}

func (s rebuildCapabilityScratch) proves(e *graph.Edge, processImport func(string, string) (string, string)) (bool, error) {
	const exact = rebuildCapabilityWanted | rebuildCapabilityProved
	owner, err := s.state(rebuildCapabilityKey('n', e.From))
	if err != nil || owner != exact {
		return false, err
	}
	recorder, err := s.state(rebuildCapabilityRecorder('e', e, e.To))
	if err != nil || recorder&rebuildCapabilityUnproved != 0 {
		return false, err
	}
	target, err := s.state(rebuildCapabilityKey('n', e.To))
	if err != nil {
		return false, err
	}
	if e.Kind != graph.EdgeCalls {
		if e.Kind != graph.EdgeReadsConfig {
			moving, err := s.state(rebuildCapabilityRecorder('r', e, ""))
			return target == exact && recorder|moving == exact, err
		}
		return target == exact && recorder == exact, nil
	}
	n, err := s.node(e.To, decodeNode)
	if err != nil {
		return false, err
	}
	// Native also derives a process effect from a stationary bare/member
	// placeholder with no callee node. Only the exact raw call can prove it;
	// a same-name moving recorder or a classified extern cannot substitute.
	if n == nil && rebuildPendingCallName(e.To) != "" {
		return target == rebuildCapabilityWanted && recorder == exact, nil
	}
	if target == exact && n != nil && (n.Kind == graph.KindFunction || n.Kind == graph.KindMethod) {
		if n.Name == "" || graph.IsUnresolvedTarget(e.To) {
			return recorder == exact, nil
		}
		moving, err := s.state(rebuildCapabilityRecorder('r', e, n.Name))
		return recorder|moving == exact, err
	}
	// This key names the full attributed target and is proved by the
	// classified import receipt, not by the plain callee name.
	proof, err := s.state(rebuildCapabilityExternal(e, e.To))
	if err != nil || proof != exact || target != rebuildCapabilityWanted {
		return false, err
	}
	caller, err := s.node(e.From, decodeNodeLight)
	if err != nil || caller == nil {
		return false, err
	}
	// Decode the same exact settled spelling that the receipt matched. Go
	// additionally requires the live symbol materialized by the prior tail.
	prefix := graph.StubID(caller.RepoPrefix, graph.StubKindStdlib) + "::"
	if caller.Language != "go" && strings.HasPrefix(e.To, "dep::") {
		prefix = "dep::"
	}
	name, ok := strings.CutPrefix(e.To, prefix)
	if !ok {
		return false, nil
	}
	path, symbol := processImport(caller.Language, "unresolved::extern::"+name)
	if path == "" {
		return false, nil
	}
	if caller.Language != "go" {
		// JS/TS stdlib and dep externs are node-less at this cut.
		return n == nil, nil
	}
	return n != nil && n.Kind == graph.KindFunction && n.FilePath == "" && n.Name == symbol &&
		n.Language == "go" && n.RepoPrefix == caller.RepoPrefix && n.Meta["external"] == true &&
		n.Meta["module_path"] == path && n.Meta["module_role"] == "stdlib", nil
}

func rebuildDirectCapabilityKind(k graph.EdgeKind) bool {
	return k == graph.EdgeReadsConfig || k == graph.EdgeReads || k == graph.EdgeWrites || k == graph.EdgeCalls
}

func rebuildDirectCapability(input *graph.Edge, process func(string) string) (*graph.Edge, string) {
	e := &graph.Edge{From: input.From, To: input.To, FilePath: input.FilePath, Line: input.Line, Origin: graph.OriginASTResolved}
	switch input.Kind {
	case graph.EdgeReadsConfig:
		if !strings.Contains(input.To, "cfg::env::") {
			return nil, ""
		}
		e.Kind = graph.EdgeReadsEnv
	case graph.EdgeReads:
		e.Kind, e.Meta = graph.EdgeAccessesField, map[string]any{"access": "read"}
	case graph.EdgeWrites:
		e.Kind, e.Meta = graph.EdgeAccessesField, map[string]any{"access": "write"}
	case graph.EdgeCalls:
		mechanism := process(input.To)
		if mechanism == "" {
			return nil, ""
		}
		e.Kind, e.To, e.Origin = graph.EdgeExecutesProcess, "string::process::"+mechanism, graph.OriginASTInferred
		return e, mechanism
	}
	return e, ""
}

func rebuildCapabilityLess(a, b *graph.Edge) bool {
	if a.From != b.From {
		return a.From < b.From
	}
	if a.To != b.To {
		return a.To < b.To
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	if a.FilePath != b.FilePath {
		return a.FilePath < b.FilePath
	}
	return a.Line < b.Line
}
