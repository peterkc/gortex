// Packet-v2 test-only observer. Installed only in a disposable export.
package store_pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/graph"
)

type w3ClosureVisit func(prefix []byte, visit func(key, value []byte) error) error
type w3ClosureGet func(key []byte) ([]byte, error)

type w3ClosureFacts struct {
	Nodes    int `json:"node_lookups"`
	Out      int `json:"edge_out_in"`
	In       int `json:"edge_in_out"`
	Counters int `json:"counters"`
	Families int `json:"witness_families"`
}

func w3ClosureRequire(get w3ClosureGet, key, value []byte, message string) error {
	got, err := get(key)
	if err != nil {
		return err
	}
	if got == nil || !bytes.Equal(got, value) {
		return invalid(message)
	}
	return nil
}

// The pending store uses an older primary key and its incoming value is a
// primary-key pointer. Published edges use a content identity and inline bytes.
// Reconcile both directions so agreement between arms cannot hide an orphan.
func w3CheckClosure(visit w3ClosureVisit, get w3ClosureGet, private bool) (facts w3ClosureFacts, err error) {
	if err := visit([]byte{familyNode}, func(key, raw []byte) error {
		n, err := decodeNode(raw)
		if err != nil {
			return err
		}
		want := keyStrings([]byte{familyNode}, n.ID)
		if n.ID == "" || !bytes.Equal(key, want) {
			return invalid("closure: node key/ID mismatch")
		}
		if err := w3ClosureRequire(get, want, raw, "closure: node exact lookup"); err != nil {
			return err
		}
		facts.Nodes++
		return nil
	}); err != nil {
		return facts, err
	}
	keys := func(e *graph.Edge) ([]byte, []byte) {
		if private {
			out := appendKeyLine(keyStrings([]byte{familyEdge, edgeOut}, e.From, string(e.Kind), e.To, e.FilePath), e.Line)
			return out, append(keyStrings([]byte{familyEdge, edgeIn}, e.To), out...)
		}
		id := edgeIdentity(e)
		out := append(appendKeyLine(keyStrings([]byte{familyEdge, edgeOut}, e.From), e.Line), id[:]...)
		return out, append(keyStrings([]byte{familyEdge, edgeIn}, e.To, string(e.Kind)), id[:]...)
	}
	if err := visit([]byte{familyEdge, edgeOut}, func(key, raw []byte) error {
		e, err := decodeEdge(raw)
		if err != nil {
			return err
		}
		primary, reverse := keys(e)
		if !bytes.Equal(key, primary) {
			return invalid("closure: outgoing edge identity")
		}
		want := raw
		if private {
			want = primary
		}
		if err := w3ClosureRequire(get, reverse, want, "closure: outgoing edge missing/mismatched incoming row"); err != nil {
			return err
		}
		facts.Out++
		return nil
	}); err != nil {
		return facts, err
	}
	if err := visit([]byte{familyEdge, edgeIn}, func(key, raw []byte) error {
		payload := raw
		if private {
			if !bytes.HasPrefix(raw, []byte{familyEdge, edgeOut}) {
				return invalid("closure: incoming edge pointer prefix")
			}
			var err error
			payload, err = get(raw)
			if err != nil {
				return err
			}
			if payload == nil {
				return invalid("closure: orphan private incoming edge")
			}
		}
		e, err := decodeEdge(payload)
		if err != nil {
			return err
		}
		primary, reverse := keys(e)
		if !bytes.Equal(key, reverse) || private && !bytes.Equal(raw, primary) {
			return invalid("closure: incoming edge identity")
		}
		if err := w3ClosureRequire(get, primary, payload, "closure: orphan or unequal incoming edge"); err != nil {
			return err
		}
		facts.In++
		return nil
	}); err != nil {
		return facts, err
	}
	if facts.In != facts.Out {
		return facts, invalid("closure: edge direction counts differ")
	}
	if private {
		// Private views have no authoritative derived node/edge counters. A raw
		// revision row, if present, still must decode. Do not compare it to edges.
		value, err := get(revisionKey)
		if err == nil && value != nil {
			_, err = decodeCount(value)
			facts.Counters++
		}
		return facts, err
	}
	for _, group := range []struct {
		label string
		count int
	}{{"nodes", facts.Nodes}, {"edges", facts.Out}} {
		value, err := get(countKey(group.label))
		if err != nil {
			return facts, err
		}
		if value == nil && group.count == 0 {
			continue
		}
		count, err := decodeCount(value)
		if err != nil {
			return facts, err
		}
		if count != group.count {
			return facts, invalid("closure: stored graph total differs from live rows: " + group.label)
		}
		facts.Counters++
	}
	return facts, nil
}

func w3CheckCutWitness(visit w3ClosureVisit, w Witness, tag string) (int, error) {
	want := "published-" + w.Stage.String()
	if w.Stage == StageSearch {
		want = "publication"
	}
	if w.Stage.rank() < StageManifest.rank() || w.Stage.rank() > StageSearch.rank() || want != tag {
		return 0, invalid("closure: wrong publication cut stage")
	}
	seen := make(map[byte]bool, len(w.Families))
	for _, family := range w.Families {
		h := blake3.New()
		var count uint64
		if err := visit([]byte{family.Family}, func(key, raw []byte) error {
			count++
			writeWitnessRow(h, key, raw)
			return nil
		}); err != nil {
			return len(seen), err
		}
		if count != family.Count || HeadDigest(h.Sum(nil)) != family.Digest {
			return len(seen), invalid("closure: stage witness differs from live rows")
		}
		seen[family.Family] = true
	}
	return len(seen), visit(nil, func(key, _ []byte) error {
		if len(key) == 0 || !seen[key[0]] && !bytes.Equal(key, publicationWitnessKey) {
			return invalid("closure: live row outside stage witness")
		}
		return nil
	})
}

type w3ClosureWork struct {
	started    time.Time
	rows       int
	pointReads int
}

func (work *w3ClosureWork) countVisit(visit w3ClosureVisit) w3ClosureVisit {
	return func(prefix []byte, yield func(key, raw []byte) error) error {
		return visit(prefix, func(key, raw []byte) error {
			work.rows++
			return yield(key, raw)
		})
	}
}

func (work *w3ClosureWork) countGet(get w3ClosureGet) w3ClosureGet {
	return func(key []byte) ([]byte, error) {
		work.pointReads++
		return get(key)
	}
}

func (work *w3ClosureWork) write(tag, view string, facts w3ClosureFacts) error {
	elapsed := time.Since(work.started).Nanoseconds()
	return W3ProductRows(tag+"-local-closure.ndjson", false, func(enc *json.Encoder) error {
		return enc.Encode(map[string]any{
			"cut": tag, "view": view, "facts": facts, "status": "PASS",
			"elapsed_ns": elapsed, "rows_scanned": work.rows, "point_reads": work.pointReads,
		})
	})
}

func (b *BuildStore) w3PrivateClosure(ctx context.Context, tag string) (err error) {
	work := w3ClosureWork{started: time.Now()}
	snap := b.pending.NewSnapshot()
	defer func() { err = errors.Join(err, snap.Close()) }()
	visit := func(prefix []byte, yield func(key, raw []byte) error) error {
		return pendingVisit(ctx, snap, prefix, func(r row) error { return yield(r.key, r.value) })
	}
	get := func(key []byte) ([]byte, error) { return pendingGet(snap, key, copyValue) }
	facts, err := w3CheckClosure(work.countVisit(visit), work.countGet(get), true)
	if err != nil {
		return err
	}
	return work.write(tag, "working", facts)
}

func w3PublishedClosureRead(ctx context.Context, s *Snapshot) (w3ClosureVisit, w3ClosureGet) {
	visit := func(prefix []byte, yield func(key, raw []byte) error) error {
		return scan(ctx, s, prefix, func(key, raw []byte) (bool, error) { return true, yield(key, raw) })
	}
	get := func(key []byte) ([]byte, error) { return point(s, key, copyValue) }
	return visit, get
}

func (s *Snapshot) w3PublishedClosure(ctx context.Context, tag string) error {
	work := w3ClosureWork{started: time.Now()}
	w, err := s.Publication()
	if err != nil {
		return err
	}
	visit, get := w3PublishedClosureRead(ctx, s)
	visit = work.countVisit(visit)
	facts, err := w3CheckClosure(visit, work.countGet(get), false)
	if err != nil {
		return err
	}
	facts.Families, err = w3CheckCutWitness(visit, w, tag)
	if err != nil {
		return err
	}
	return work.write(tag, "published", facts)
}
