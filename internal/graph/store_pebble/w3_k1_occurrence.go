// Disposable CI overlay observer. Never land.
package store_pebble

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

type w3K1Site struct {
	file string
	start, end, line int
	text string
}

// Independent inventory of the pinned fixture bytes; never derive these from graph rows.
var w3K1SourceSHA = map[string]string{
	"internal/analysis/proxy_filter.go": "4cc08cda6e8c4e05501da6ca7da6de80d7d936ae15b4b6d5c54c32a45bba685f",
	"bench/fixtures/di/angular/src/app/users/users.service.ts": "a65f1b68f26fda1af740f441b6fd58bd4aabb1fc2cc10a30765291a21d50d2ff",
}

var w3K1Sites = []w3K1Site{
	{"internal/analysis/proxy_filter.go", 266, 293, 8, "make([]string, 0, len(ids))"},
	{"internal/analysis/proxy_filter.go", 284, 292, 8, "len(ids)"},
	{"internal/analysis/proxy_filter.go", 326, 345, 10, "graph.IsProxyID(id)"},
	{"internal/analysis/proxy_filter.go", 357, 372, 11, "append(out, id)"},
	{"internal/analysis/proxy_filter.go", 630, 653, 21, "graph.IsProxyID(e.From)"},
	{"internal/analysis/proxy_filter.go", 657, 678, 21, "graph.IsProxyID(e.To)"},
	{"bench/fixtures/di/angular/src/app/users/users.service.ts", 486, 504, 13, "this.store.get(id)"},
	{"bench/fixtures/di/angular/src/app/users/users.service.ts", 544, 575, 17, "Array.from(this.store.values())"},
	{"bench/fixtures/di/angular/src/app/users/users.service.ts", 555, 574, 17, "this.store.values()"},
	{"bench/fixtures/di/angular/src/app/users/users.service.ts", 698, 719, 23, "this.store.set(id, u)"},
}

type w3K1Occurrence struct {
	FilePath string `json:"file_path"`
	From string `json:"from"`
	To string `json:"to"`
	Kind graph.EdgeKind `json:"kind"`
	Line int `json:"line"`
	Start int `json:"start"`
	End int `json:"end"`
	ASTKind string `json:"ast_kind"`
	ASTOccurrence int `json:"ast_occurrence"`
	FixtureSite int `json:"fixture_site"`
	Text string `json:"source_text"`
	Extractor string `json:"extractor"`
	SourceSHA string `json:"source_sha256"`
	EmittedIndex int `json:"emitted_index"`
	EmissionOrder int `json:"emission_order"`
	Row []byte `json:"row"`
}

type w3K1Bound struct {
	Occurrence w3K1Occurrence `json:"occurrence"`
	ReceiptSHA string `json:"receipt_sha256"`
	ReceiptIndex int `json:"receipt_index"`
	Offer []byte `json:"offer_row"`
}

type w3K1Recorder struct {
	mu sync.Mutex
	out string
	emitted map[*graph.Edge]w3K1Occurrence
	receipts map[string]map[int]w3K1Bound
	replayed map[*graph.Edge]w3K1Bound
	winners map[string]w3K1Bound
	sites map[int]bool
	consumed map[int]bool
	duplicate bool
	order int
	err error
}

var w3K1 *w3K1Recorder

func W3K1Start(out string) {
	w3K1 = &w3K1Recorder{out: out, emitted: make(map[*graph.Edge]w3K1Occurrence), receipts: make(map[string]map[int]w3K1Bound), replayed: make(map[*graph.Edge]w3K1Bound), winners: make(map[string]w3K1Bound), sites: make(map[int]bool), consumed: make(map[int]bool)}
	graph.W3K1Emission = w3K1.emit
}

func w3K1SHA(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }

func w3K1File(file string) bool {
	for _, site := range w3K1Sites {
		if site.file == file { return true }
	}
	return false
}

func (r *w3K1Recorder) event(value any) (err error) {
	f, err := os.OpenFile(filepath.Join(r.out, "k1-events.ndjson"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil { return err }
	defer func() { err = errors.Join(err, f.Close()) }()
	return json.NewEncoder(f).Encode(value)
}

func (r *w3K1Recorder) emit(lang string, src []byte, start, end int, ast string, occurrence, index int, e *graph.Edge) {
	if !w3K1File(e.FilePath) { return }
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil { return }
	r.order++
	for i, site := range w3K1Sites {
		if site.file != e.FilePath || site.start != start { continue }
		if w3K1SHA(src) != w3K1SourceSHA[site.file] || end != site.end || e.Line != site.line || ast != "call_expression" || start < 0 || end > len(src) || string(src[start:end]) != site.text || e.Kind != graph.EdgeCalls || r.sites[i] {
			r.err = fmt.Errorf("K1_BAD_SPAN: %s:%d:%d", e.FilePath, start, end)
			return
		}
		raw, err := encodeEdge(e)
		if err != nil { r.err = err; return }
		o := w3K1Occurrence{e.FilePath, e.From, e.To, e.Kind, e.Line, start, end, ast, occurrence, i, site.text, lang, w3K1SHA(src), index, r.order, raw}
		r.sites[i] = true
		r.emitted[e] = o
		r.err = r.event(map[string]any{"event":"emission", "occurrence":o})
		return
	}
}

func W3K1CheckSource(file string, raw, prepared []byte) error {
	if w3K1 == nil || !w3K1File(file) { return nil }
	if !bytes.Equal(raw, prepared) { return fmt.Errorf("K1_TRANSFORMED_SOURCE: %s", file) }
	return nil
}

// EncodeParseFacts writes every edge in slice order, without sorting or dedup.
// Bind the same pointer at its actual codec slot to the complete receipt hash.
func W3K1BindReceipt(f ParseFacts, payload []byte) error {
	if w3K1 == nil || !w3K1File(f.File.FilePath) { return nil }
	r := w3K1
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil { return r.err }
	sha := w3K1SHA(payload)
	if _, ok := r.receipts[sha]; ok { return fmt.Errorf("K1_DUP_RECEIPT: %s", f.File.FilePath) }
	slots := make(map[int]w3K1Bound)
	for i, e := range f.Edges {
		if occurrence, ok := r.emitted[e]; ok {
			raw, err := encodeEdge(e)
			if err != nil { return err }
			if occurrence.FilePath != f.File.FilePath || occurrence.SourceSHA == "" { return fmt.Errorf("K1_FOREIGN_IDENTITY: %s", f.File.FilePath) }
			slots[i] = w3K1Bound{occurrence, sha, i, raw}
			if err := r.event(map[string]any{"event":"receipt-slot", "bound":slots[i]}); err != nil { return err }
		}
	}
	for _, o := range r.emitted {
		if o.FilePath != f.File.FilePath { continue }
		n := 0
		for _, b := range slots { if b.Occurrence.EmissionOrder == o.EmissionOrder { n++ } }
		if n != 1 { return fmt.Errorf("K1_LOST_EMISSION_POINTER: %s emission %d matched %d slots", o.FilePath, o.EmissionOrder, n) }
	}
	r.receipts[sha] = slots
	return nil
}

// DecodeParseFacts appends each encoded edge in the same order. This function
// runs after the checked parse-store read, using its full receipt payload.
// It transfers identity to the new pointer at the known ordinal, not a row search.
func W3K1Replay(f ParseFacts, payload []byte) error {
	if w3K1 == nil || !w3K1File(f.File.FilePath) { return nil }
	r := w3K1
	r.mu.Lock()
	defer r.mu.Unlock()
	sha := w3K1SHA(payload)
	slots, ok := r.receipts[sha]
	if !ok { return fmt.Errorf("K1_FOREIGN_RECEIPT: %s", f.File.FilePath) }
	for i, b := range slots {
		if i < 0 || i >= len(f.Edges) || b.Occurrence.FilePath != f.File.FilePath { return fmt.Errorf("K1_FOREIGN_IDENTITY: %s", f.File.FilePath) }
		e := f.Edges[i]
		raw, err := encodeEdge(e)
		if err != nil { return err }
		if !bytes.Equal(raw, b.Offer) { return fmt.Errorf("K1_RECEIPT_SLOT_CHANGED: %s index %d", f.File.FilePath, i) }
		r.replayed[e] = b
	}
	return nil
}

func w3K1ValidateClaim(claim, actual w3K1Bound) error {
	a, c := actual.Occurrence, claim.Occurrence
	if c.Start != a.Start || c.End != a.End || c.ASTKind != a.ASTKind || c.Text != a.Text { return fmt.Errorf("K1_BAD_SPAN") }
	if c.ASTOccurrence != a.ASTOccurrence || c.FixtureSite != a.FixtureSite || c.EmittedIndex != a.EmittedIndex || c.EmissionOrder != a.EmissionOrder || c.FilePath != a.FilePath || claim.ReceiptSHA != actual.ReceiptSHA || claim.ReceiptIndex != actual.ReceiptIndex || c.From != a.From || c.To != a.To || c.Kind != a.Kind || c.Line != a.Line || c.Extractor != a.Extractor || c.SourceSHA != a.SourceSHA || !bytes.Equal(c.Row,a.Row) || !bytes.Equal(claim.Offer,actual.Offer) { return fmt.Errorf("K1_FOREIGN_IDENTITY") }
	return nil
}

func (b *BuildStore) w3K1Offer(f ParseFacts, e *graph.Edge, winner bool) error {
	if w3K1 == nil { return nil }
	r := w3K1
	r.mu.Lock()
	defer r.mu.Unlock()
	key := pendingEdgeKey(e)
	raw, err := encodeEdge(e)
	if err != nil { return err }
	live, err := pendingGet(b.pending, key, copyValue)
	if err != nil { return err }
	if live == nil || (winner && !bytes.Equal(raw, live)) { return fmt.Errorf("K1_WRITER_WINNER_BYTES: %x", key) }
	record := map[string]any{"event":"raw-offer", "file_path":f.File.FilePath,"from":e.From,"to":e.To,"kind":e.Kind,"line":e.Line,"winner":winner,"key":key,"row":raw,"live_row":live}
	if actual, ok := r.replayed[e]; ok {
		if r.consumed[actual.Occurrence.FixtureSite] || !bytes.Equal(actual.Offer, raw) { return fmt.Errorf("K1_FOREIGN_IDENTITY: %s", e.FilePath) }
		claim := actual
		// These controls mutate only the observation copied from the actual writer.
		// The real Product offer, pending rows and receipt are untouched.
		if winner {
			for _, control := range []string{"K1_BAD_SPAN", "K1_FOREIGN_IDENTITY"} {
				bad := claim
				if control == "K1_BAD_SPAN" { bad.Occurrence.End = 0 } else { bad.Occurrence.EmissionOrder++ }
				if err := w3K1ValidateClaim(bad, actual); err == nil || err.Error() != control { return fmt.Errorf("K1_CONTROL_NOT_REFUSED: %s: %v", control, err) }
				if err := r.event(map[string]any{"event":"negative-control", "refusal":control, "bad":bad, "actual":actual}); err != nil { return err }
			}
		}
		if err := w3K1ValidateClaim(claim, actual); err != nil { return err }
		r.consumed[actual.Occurrence.FixtureSite] = true
		record["bound"] = actual
		if winner {
			r.winners[string(key)] = actual
		} else if _, ok := r.winners[string(key)]; !ok {
			return fmt.Errorf("K1_UNPROVED_WINNER: %s", e.FilePath)
		}
		selected := r.winners[string(key)]
		if !winner && selected.Occurrence.EmissionOrder != actual.Occurrence.EmissionOrder { r.duplicate = true }
				record["winner_occurrence"] = selected.Occurrence
		// Inspect the real recorder after all of this offer's writer operations.
		custody, err := readRebuildEdgeCustody(b.pending, key)
		if err != nil { return err }
		stored, err := pendingGet(b.pending, rebuildLinkRecorderKey(key), copyValue)
		if err != nil { return err }
		record["recorder_bytes"] = stored
		record["custody_raw_key"] = custody.raw
		record["custody_proof"] = custody.proof
		record["custody_source"] = custody.source
	}
	return r.event(record)
}

func (b *BuildStore) W3K1Raw(ctx context.Context) error {
	if w3K1 == nil { return nil }
	r := w3K1
	if r.err != nil { return r.err }
	if len(r.consumed) != len(w3K1Sites) { return fmt.Errorf("K1_MISSING_OCCURRENCE: consumed %d of %d", len(r.consumed),len(w3K1Sites)) }
	if !r.duplicate { return fmt.Errorf("K1_MISSING_DUPLICATE_CONTROL") }
	return w3K1Rows(r.out, "k1-raw-pending.ndjson", func(enc *json.Encoder) error {
		return pendingVisit(ctx,b.pending,[]byte{familyEdge,edgeOut},func(item row) error {
			return enc.Encode([]any{item.key,item.value})
		})
	})
}

// A later refresh reports actual bytes and custody, not an inferred occurrence.
func (b *BuildStore) w3K1Refresh(e *graph.Edge, before []byte) error {
	if !w3K1File(e.FilePath) { return nil }
	r := w3K1
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil { return r.err }
	key := pendingEdgeKey(e)
	after, err := pendingGet(b.pending,key,copyValue)
	if err != nil { r.err = err; return err }
	stored, err := pendingGet(b.pending,rebuildLinkRecorderKey(key),copyValue)
	if err != nil { r.err = err; return err }
	r.err = r.event(map[string]any{"event":"same-key-refresh", "file_path":e.FilePath, "from":e.From,"to":e.To,"kind":e.Kind,"line":e.Line,"key":key,"before":before,"after":after,"recorder_bytes":stored})
	return r.err
}

func w3K1Rows(out,name string, visit func(*json.Encoder) error) (err error) {
	f,err:=os.OpenFile(filepath.Join(out,name),os.O_CREATE|os.O_EXCL|os.O_WRONLY,0600)
	if err!=nil { return err }
	defer func(){err=errors.Join(err,f.Close())}()
	return visit(json.NewEncoder(f))
}

// Publication is an actual owner snapshot, not the pending store or the offer.
func (s *Snapshot) W3K1Published(ctx context.Context, out, tag string) error {
	return w3K1Rows(out, "k1-published-"+tag+".ndjson", func(enc *json.Encoder) error {
		return scanRange(ctx,s,nil,nil,func(key,value []byte)(bool,error) {
			if len(key)<2 || key[0]!=familyEdge || key[1]!=edgeOut { return true,nil }
			e, err := decodeEdge(value)
			if err!=nil { return false,err }
			return true,enc.Encode(map[string]any{"file_path":e.FilePath,"from":e.From,"to":e.To,"kind":e.Kind,"line":e.Line,"row":value,"key":key,"confidence_bits":math.Float64bits(e.Confidence),"meta":e.Meta})
		})
	})
}
