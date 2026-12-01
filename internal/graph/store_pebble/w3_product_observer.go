// W3 disposable export instrumentation. Never copy to the product branch.
package store_pebble

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"

	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathkey"
)

// W3ProductCollectorsOff leaves the disposable worker and its producer settings intact.
func W3ProductCollectorsOff() bool { return os.Getenv("W3_R51_CALIBRATION") == "off" }

func W3ProductRows(name string, zipped bool, visit func(*json.Encoder) error) (err error) {
	if W3ProductCollectorsOff() { return nil }
	out := os.Getenv("W3_OUT")
	if out == "" { return fmt.Errorf("W3_OUT missing") }
	f, err := os.OpenFile(filepath.Join(out, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil { return err }
	defer func() { err = errors.Join(err, f.Close()) }()
	buffer := bufio.NewWriterSize(f, 128<<10)
	defer func() { err = errors.Join(err, buffer.Flush()) }()
	var w io.Writer = buffer
	if zipped {
		z := gzip.NewWriter(buffer)
		defer func() { err = errors.Join(err, z.Close()) }()
		w = z
	}
	return visit(json.NewEncoder(w))
}

// Response JSON omits Confidence and Meta. Keep both in logical evidence.
func w3ProductEdgeValue(e *graph.Edge) any {
	return struct {
		*graph.Edge
		ConfidenceBits uint64         `json:"confidence_bits"`
		Meta           map[string]any `json:"meta"`
	}{e, math.Float64bits(e.Confidence), e.Meta}
}

func w3EdgeKey(e *graph.Edge) []any {
	return []any{e.From, e.Kind, e.To, e.FilePath, e.Line}
}

func (b *BuildStore) W3ProductPrivate(ctx context.Context, tag string, physical bool) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" || W3ProductCollectorsOff() { return nil }
	// Visits report the live primary rows. The independently saved receipts retain
	// all producers, order and losers. A private physical scan is not publication.
	suffix:=".ndjson"
	if !physical { suffix+=".gz" }
	if err := W3ProductRows(tag+suffix, !physical, func(enc *json.Encoder) error {
		if err := b.RebuildView().VisitNodes(ctx, func(n *graph.Node) error {
			return enc.Encode([]any{"N", n.ID, n})
		}); err != nil { return err }
		return b.RebuildView().VisitEdges(ctx, func(e *graph.Edge) error {
			return enc.Encode([]any{"E", w3EdgeKey(e), w3ProductEdgeValue(e)})
		})
	}); err != nil { return err }
	if err := W3ProductRows(tag+"-edge-custody.ndjson.gz", true, func(enc *json.Encoder) error {
		return pendingVisit(ctx, b.pending, []byte{familyEdge, edgeOut}, func(r row) error {
			e, err := decodeEdge(r.value)
			if err != nil { return err }
			custody, err := readRebuildEdgeCustody(b.pending, r.key)
			if err != nil { return err }
			var rawKey []any
			if custody.raw != nil {
				id, err := decodeLinkRecorder(custody.raw)
				if err != nil { return err }
				rawKey = []any{id.From, id.Kind, id.To, id.FilePath, id.Line}
			}
			proof, err := pendingGet(b.pending, rebuildLinkRecorderKey(r.key), copyValue)
			if err != nil { return err }
			return enc.Encode([]any{"E", w3EdgeKey(e), map[string]any{
				"edge":w3ProductEdgeValue(e), "sha256":fmt.Sprintf("%x", sha256.Sum256(r.value)), "raw_key":rawKey,
				"proof_code":custody.proof, "proof_source":custody.source, "recorder_bytes":proof,
			}})
		})
	}); err != nil { return err }
	if err := b.W3R51ClonePrivate(ctx, tag); err != nil { return err }
	if !physical { return nil }
	return W3ProductRows(tag+"-physical.ndjson.gz", true, func(enc *json.Encoder) error {
		// Entire private working keyspace, including held rows, undo journal,
		// candidates, reverse indexes, recorder bytes and parse-sidecars.
		return pendingVisit(ctx, b.pending, nil, func(r row) error {
			return enc.Encode([]any{hex.EncodeToString(r.key), r.value})
		})
	})
}

func (b *BuildStore) W3ProductHeld(ctx context.Context, tag string) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" || W3ProductCollectorsOff() { return nil }
	if err := W3ProductRows(tag+"-holdout-scopes.ndjson", false, func(enc *json.Encoder) error {
		counts := map[string]int{"p": 0, "f": 0, "t": 0, "v": 0}
		for _, col := range []byte{'p', 'f', 't', 'v'} {
			prefix := rebuildHoldoutKey(col, nil)
			if err := pendingVisit(ctx, b.pending, prefix, func(r row) error {
				counts[string(col)]++
				if col == 'p' { return nil }
				if col == 't' {
					topic, tail, err := readKeyString(r.key[len(prefix):])
					if err != nil { return err }
					language, tail, err := readKeyString(tail)
					if err != nil || topic == "" || language == "" || len(tail) != 0 || len(r.value) != 0 || RebuildLinkedExtractor(language) { return invalid("W3 held event topic") }
					return enc.Encode([]any{"t", topic, language})
				}
				language, tail, err := readKeyString(r.key[len(prefix):])
				if err != nil { return err }
				key, tail, err := readKeyString(tail)
				edge, decErr := decodeEdge(r.value)
				if err != nil || decErr != nil || len(tail) != 0 || language == "" ||
					RebuildLinkedExtractor(language) || !bytes.Equal([]byte(key), pendingEdgeKey(edge)) ||
					(col == 'f' && !rebuildFrameworkBridgeMarker(edge)) ||
					(col == 'v' && (edge.Kind != graph.EdgeCalls || edge.Meta["via"] != "vuex-dispatch")) { return invalid("W3 held framework marker") }
				return enc.Encode([]any{string(col), language, w3EdgeKey(edge), edge.Meta})
			}); err != nil { return err }
		}
		// p holds temporary attribution for linked raw winners while isolation is active.
		// D26 supported isolates its declared support receipts too. All later cuts still require zero.
		d26Supported := os.Getenv("W3_CORPUS") == "gortex" && os.Getenv("W3_SCOPE") == "supported"
		if (tag != "raw-admission" || (os.Getenv("W3_SCOPE") == "supported" && !d26Supported)) && counts["p"] != 0 {
			return invalid("W3 private p custody outside authorized raw admission")
		}
		return enc.Encode(counts)
	}); err != nil { return err }

	return W3ProductRows(tag+"-held.ndjson.gz", true, func(enc *json.Encoder) error {
		if err := b.visitRebuildHeldNodes(ctx, func(n *graph.Node, receipt string, raw []byte) error {
			return enc.Encode([]any{"N", n.ID, map[string]any{"node":n, "receipt":receipt, "bytes":raw}})
		}); err != nil { return err }
		prefix := rebuildHoldoutKey('e', nil)
		if err := pendingVisit(ctx, b.pending, prefix, func(r row) error {
			key := r.key[len(prefix):]
			id, err := decodeLinkRecorder(key)
			if err != nil { return err }
			edge, err := pendingGet(b.pending, key, copyValue)
			if err != nil { return err }
			return enc.Encode([]any{"E", []any{id.From,id.Kind,id.To,id.FilePath,id.Line}, map[string]any{
				"receipt":string(r.value), "live_bytes":edge,
			}})
		}); err != nil { return err }
		prefix = rebuildHoldoutKey('r', nil)
		return pendingVisit(ctx, b.pending, prefix, func(r row) error {
			e, err := decodeEdge(r.value)
			if err != nil { return err }
			return enc.Encode([]any{"restore-E", w3EdgeKey(e), map[string]any{"edge":w3ProductEdgeValue(e), "bytes":r.value}})
		})
	})
}

func (s *Snapshot) W3ProductPublished(ctx context.Context, tag string) error {
	if W3ProductCollectorsOff() { return nil }
	if err := s.W3R51ClonePublished(ctx, tag); err != nil { return err }
	if tag == "published-relations" || tag == "published-contracts" || tag == "publication" {
		if err := s.w3AC54SealedScopes(ctx, tag); err != nil { return err }
	}
	if err := W3ProductRows(tag+".ndjson", false, func(enc *json.Encoder) error {
		return scanRange(ctx, s, nil, nil, func(key, value []byte) (bool,error) {
			if len(key)==0 { return false, invalid("empty publication key") }
			if bytes.HasPrefix(key, rebuildHoldoutPrefix) { return false, invalid("W3 private holdout published") }
			switch {
			case key[0]==familyNode:
				n, err := decodeNode(value)
				if err != nil { return false, err }
				return true, enc.Encode([]any{"N", n.ID, n})
			case len(key)>=2 && key[0]==familyEdge && key[1]==edgeOut:
				e, err := decodeEdge(value)
				if err != nil { return false, err }
				if tag=="published-file_graph" { return false, fmt.Errorf("file_graph published edge %v", w3EdgeKey(e)) }
				return true, enc.Encode([]any{"E", w3EdgeKey(e), w3ProductEdgeValue(e)})
			default:
				return true,nil
			}
		})
	}); err != nil { return err }
	if err := W3ProductRows(tag+"-physical.ndjson.gz", true, func(enc *json.Encoder) error {
		return scanRange(ctx, s, nil,nil, func(key,value []byte)(bool,error){
			return true,enc.Encode([]any{hex.EncodeToString(key),value})
		})
	}); err != nil { return err }
	return W3ProductRows(tag+"-families.ndjson.gz", true, func(enc *json.Encoder) error {
		return scanRange(ctx,s,nil,nil,func(key,value []byte)(bool,error){
			switch {
			case key[0]==familyNode:
                n,err:=decodeNode(value)
                if err!=nil{return false,err}
                if n.Kind==graph.KindContract || n.Kind==graph.KindConfigKey {
                    return true,enc.Encode([]any{"typed-N-meta",n.ID,W3ProductMetaTypes(n.Meta)})
                }
                return true,nil
            case len(key)>=2&&key[0]==familyEdge&&key[1]==edgeOut:
                e,err:=decodeEdge(value)
                if err!=nil{return false,err}
                if e.Kind==graph.EdgeProvides||e.Kind==graph.EdgeConsumes||e.Kind==graph.EdgeHandlesRoute||e.Kind==graph.EdgeReadsConfig{
                    return true,enc.Encode([]any{"typed-E-meta",w3EdgeKey(e),W3ProductMetaTypes(e.Meta)})
                }
                return true,nil
            case key[0]==familyShape:
				id, tail, err := readKeyString(key[1:])
				if err != nil { return false,err }
				if len(tail)!=0 { return false,invalid("shape key tail") }
				shape,err := decodeContractShape(value)
				if err != nil { return false,err }
				if err:=enc.Encode([]any{"shape",id,shape});err!=nil{return false,err}
                full,err:=s.projectedContractNode(ctx,id)
                if err!=nil{return false,err}
                if full==nil{return false,invalid("missing shape owner")}
                if err := enc.Encode([]any{"shape-owner-meta", id, W3ProductMetaTypes(full.Meta)}); err != nil { return false,err }
                return true,enc.Encode([]any{"shape-owner-full-N",id,full})
			case key[0]==familyOmission:
				o,err := decodeContractOmission(key,value)
				if err != nil { return false,err }
				return true,enc.Encode([]any{"omission",[]any{o.RepoPrefix,o.FilePath,o.Type,o.ID,o.RecordKey},o})
			case bytes.HasPrefix(key,searchKey("doc")):
				doc, err := searchReadDoc(value)
				if err != nil { return false,err }
				return true,enc.Encode([]any{"search-doc",doc.ID,doc})
			case bytes.Equal(key,searchKey("stats")):
				stats,err := searchReadStats(value)
				if err != nil { return false,err }
				return true,enc.Encode([]any{"search-stats","global",stats})
			case key[0]==familyCount:
                count,err:=decodeCount(value)
                if err!=nil{return false,err}
                return true,enc.Encode([]any{"counter-physical",hex.EncodeToString(key),count})
			default:
				return true,nil
			}
		})
	})
}

func (b *BuildStore) W3ProductSearchInputs(ctx context.Context) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" || W3ProductCollectorsOff() { return nil }
	return W3ProductRows("search-inputs.ndjson.gz",true,func(enc *json.Encoder)error{
		return pendingVisit(ctx,b.pending,[]byte{familySymbol},func(r row)error{
			id,tail,err:=readKeyString(r.key[1:])
			if err!=nil { return err }
			if len(tail)!=0 || id=="" { return invalid("search input key") }
			return enc.Encode([]any{"search-text",id,string(r.value)})
		})
	})
}

// Keep the exact Go value type of metadata in a parallel, not normalized row.
func W3ProductMetaTypes(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = W3ProductMetaTypes(item)
		}
		return []any{fmt.Sprintf("%T", v), x == nil, out}
	case []map[string]any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = W3ProductMetaTypes(item)
		}
		return []any{fmt.Sprintf("%T", v), x == nil, out}
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = W3ProductMetaTypes(item)
		}
		return []any{fmt.Sprintf("%T", v), x == nil, out}
	default:
		return []any{fmt.Sprintf("%T", v), v}
	}
}


func W3ProductContractBatch(batch RebuildContractBatch) (err error) {
    if os.Getenv("W3_PRODUCT_CHILD")!="1" || W3ProductCollectorsOff(){return nil}
    f,err:=os.OpenFile(filepath.Join(os.Getenv("W3_OUT"),"contract-batches.ndjson"),os.O_WRONLY|os.O_APPEND|os.O_CREATE,0600)
    if err!=nil{return err}
    defer func(){err=errors.Join(err,f.Close())}()
    enc:=json.NewEncoder(f)
    for _,n:=range batch.Nodes {
        if err:=enc.Encode([]any{"N",n.ID,map[string]any{"node":n,"meta_types":W3ProductMetaTypes(n.Meta)}});err!=nil{return err}
    }
    for _,e:=range batch.Edges{
        if err:=enc.Encode([]any{"E",w3EdgeKey(e),map[string]any{"edge":w3ProductEdgeValue(e),"meta_types":W3ProductMetaTypes(e.Meta)}});err!=nil{return err}
    }
    for id,shape:=range batch.Shapes{
        if err:=enc.Encode([]any{"shape",id,shape});err!=nil{return err}
    }
    for _,o:=range batch.Omitted{
        if err:=enc.Encode([]any{"omission",[]any{o.RepoPrefix,o.FilePath,o.Type,o.ID,o.RecordKey},o});err!=nil{return err}
    }
    return nil
}

// Verify only the L/O families on the same serving snapshot used by the
// logical observer. The SHA-256 binds the transport rows to this read;
// acceptance of the family still uses the product's BLAKE3 witness.
func (s *Snapshot) w3AC54SealedScopes(ctx context.Context, tag string) error {
	w, err := s.Publication()
	if err != nil { return err }
	if err := checkIsolationWitness(w); err != nil { return err }
	return W3ProductRows(tag+"-ac54.ndjson", false, func(enc *json.Encoder) error {
		coverage := newIsolationVerification(w)
		omissions := blake3.New()
		wire := sha256.New()
		wireEncoder := json.NewEncoder(wire)
		var n, o uint64
		var wantO FamilyWitness
		for _, f := range w.Families {
			if f.Family == familyOmission { wantO = f }
		}
		for _, family := range []byte{familyIsolation, familyOmission} {
			if err := scan(ctx, s, []byte{family}, func(k, v []byte) (bool, error) {
				if family == familyIsolation {
					if _, err := coverage.visit(k, v); err != nil { return false, err }
				} else {
					omission, err := decodeContractOmission(k, v)
					if err != nil { return false, err }
					if !contractOmissionIDMatchesType(omission) { return false, invalid("AC54 omission type") }
					writeWitnessRow(omissions, k, v)
					o++
				}
				// A JSON line is safe to frame here: both fields are canonical hex.
				row := [2]string{hex.EncodeToString(k), hex.EncodeToString(v)}
				if err := wireEncoder.Encode(row); err != nil { return false, err }
				n++
				return true, enc.Encode(row)
			}); err != nil { return err }
		}
		if err := coverage.finish(); err != nil { return err }
		if o != wantO.Count || (o != 0 && HeadDigest(omissions.Sum(nil)) != wantO.Digest) ||
			(w.Contracts == nil && o != 0) || (w.Contracts != nil && w.Contracts.OmittedRecords != o) {
			return invalid("AC54 omission rows differ from witness")
		}
		return enc.Encode(map[string]any{"witness": w, "rows": n, "sha256": hex.EncodeToString(wire.Sum(nil))})
	})
}

func w3AC54Append(name string, row any) (err error) {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" || W3ProductCollectorsOff() { return nil }
	f, err := os.OpenFile(filepath.Join(os.Getenv("W3_OUT"), name), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil { return err }
	defer func() { err = errors.Join(err, f.Close()) }()
	return json.NewEncoder(f).Encode(row)
}

func w3AC54HeldEndpoint(file, supported, deferred, receipt string, edge *graph.Edge) error {
	return w3AC54Append("ac54-held-endpoints.ndjson", map[string]any{"file": file, "supported": supported,
		"deferred": deferred, "receipt": receipt, "key": w3EdgeKey(edge), "row": w3ProductEdgeValue(edge)})
}

func w3AC54Framework(ctx context.Context, p rebuildFrameworkIsolation, deferred, cause string, edge *graph.Edge) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" || W3ProductCollectorsOff() { return nil }
	var files []string
	add := func(file string) {
		file = pathkey.Normalize(file)
		if file == "" || !RebuildLinkedExtractor(p.language(file)) { return }
		for _, prior := range files { if file == prior { return } }
		files = append(files, file)
	}
	add(edge.FilePath)
	for _, id := range []string{edge.From, edge.To} {
		n, err := p.b.RebuildView().Node(ctx, id)
		if err != nil { return err }
		if n != nil { add(n.FilePath) }
	}
	if len(files) == 0 { return nil }
	return w3AC54Append("ac54-framework.ndjson", map[string]any{
		"files": files, "deferred": deferred, "cause": cause, "pass": p.cause, "key": w3EdgeKey(edge),
	})
}
