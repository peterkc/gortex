// This file is installed only in the disposable R51 native evidence overlay.
package graph

import (
	"bufio"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

type R51Header struct {
	Run string `json:"run"`
	Route string `json:"route"`
	Native string `json:"native"`
	Corpus string `json:"corpus"`
	Profile string `json:"profile"`
	Manifest string `json:"manifest_sha256"`
	Observer string `json:"observer_sha256"`
	Selection string `json:"selection_sha256"`
	SitesSHA  string           `json:"sites_sha256,omitempty"`
	Sites     map[R51Site]bool `json:"-"`
}

type R51Site struct {
	File string `json:"file"`
	Line int    `json:"line"`
}

type R51Limits struct {
	Rows uint64
	Bytes uint64
	RowBytes int
}

type r51Recorder struct {
	mu sync.Mutex
	file *os.File
	buf *bufio.Writer
	sites       map[R51Site]bool
	limits R51Limits
	windows atomic.Uint64
	rows, bytes uint64
	closed bool
	counts map[string]map[string]uint64
	err error
}

var r51Active atomic.Pointer[r51Recorder]
var r51Lifecycle sync.Mutex

// R51Start owns a fresh file for a single native arm. The outer packet must
// seal the exact result alongside the admission, occurrence and cut streams.
func R51Start(path string, header R51Header, limits R51Limits) error {
	r51Lifecycle.Lock()
	defer r51Lifecycle.Unlock()
	if r51Active.Load() != nil || !filepath.IsAbs(path) || header.Run == "" || header.Corpus == "" || header.Profile == "" ||
		(header.Route != "shadow" && header.Route != "direct") || header.Native != "1a742a090f940dfcd9469f7bebda56352fc5edf3" ||
		limits.Rows == 0 || limits.Bytes == 0 || limits.RowBytes < 1024 || limits.RowBytes > 16<<20 {
		return errors.New("R51 lineage: invalid capture configuration")
	}
	for _, h := range []string{header.Manifest, header.Observer, header.Selection} {
		if data, err := hex.DecodeString(h); err != nil || len(data) != 32 {
			return errors.New("R51 lineage: missing identity digest")
		}
	}
	schema := "w3-r51-native-lineage/v1"
	if header.Sites != nil {
		if b, err := hex.DecodeString(header.SitesSHA); err != nil || len(b) != 32 {
			return errors.New("b+ missing site binding")
		}
		schema = "w3-bplus-native-writers/v1"
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil { return err }
	r := &r51Recorder{sites: header.Sites, file: file, buf: bufio.NewWriterSize(file, 128<<10), limits: limits, counts: make(map[string]map[string]uint64)}
	r.write(map[string]any{"type": "header", "schema": schema, "binding": header, "limits": limits})
	if r.err != nil { return errors.Join(r.err, file.Close()) }
	r51Active.Store(r)
	return nil
}

// R51Abort marks the capture incomplete without changing the native outcome.
func R51Abort(err error) {
	if r := r51Active.Load(); r != nil {
		r.mu.Lock()
		if r.err == nil { r.err = err }
		r.mu.Unlock()
	}
}

func R51Capturing() bool { return r51Active.Load() != nil }

// The site set selects observation windows, never winners. Keep the whole
// native batch when any offered edge touches a selected site.
func R51FloorActive() bool { r := r51Active.Load(); return r != nil && r.sites != nil }

func R51ObserveEdges(edges []*Edge) bool {
	r := r51Active.Load()
	if r == nil || r.sites == nil {
		return true
	}
	for _, e := range edges {
		if e != nil && r.sites[R51Site{e.FilePath, e.Line}] {
			return true
		}
	}
	return false
}

// Moving a selected lineage across the observation boundary needs a wider
// witness. Never silently drop its successor or its previous incumbent.
func R51ObserveMove(old, next R51Site) bool {
	r := r51Active.Load()
	if r == nil || r.sites == nil {
		return true
	}
	if r.sites[old] != r.sites[next] {
		R51Abort(fmt.Errorf("b+ rekey crosses site boundary: %v => %v", old, next))
	}
	return r.sites[old] || r.sites[next]
}

func R51ElectionWindow() uint64 {
	if R51FloorActive() {
		return 0
	}
	return R51Window()
}

func R51Window() uint64 {
	if r := r51Active.Load(); r != nil { return r.windows.Add(1) }
	return 0
}

// R51Observe snapshots at the real producer/writer call site. The callback is
// not evaluated while disabled and must not call a store or this recorder.
func R51Observe(producer, op string, data func() map[string]any) {
	r := r51Active.Load()
	if r == nil { return }
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.err != nil { return }
	if r.sites != nil {
		switch producer {
		case "resolver.main":
			if op != "kept" && op != "reindex-begin" && op != "reindex-end" {
				return
			}
		case "packet.cut", "graph.reindex", "shadow.add-batch", "shadow.add-edge", "shadow.drain", "shadow.remove-exact", "shadow.remove-edge", "shadow.evict-scoped", "sqlite.add-batch", "sqlite.reindex-write", "sqlite.reindex", "sqlite.remove-exact", "sqlite.evict-scoped":
		default:
			return
		}
	}
	if r.rows >= r.limits.Rows {
		r.err = errors.New("R51 lineage: row count limit")
		return
	}
	r.rows++
	r.write(map[string]any{"type":"event", "seq":r.rows, "producer":producer, "op":op, "data":data()})
	byOp := r.counts[producer]
	if byOp == nil { byOp = make(map[string]uint64); r.counts[producer] = byOp }
	byOp[op]++
}

// R51Finish is called after producers have joined and all requested cuts are
// recorded. A footer closes capture, not adjudication. A failed file is not a
// partial success and must never be passed to the comparator as complete.
func R51Finish() error {
	r51Lifecycle.Lock()
	defer r51Lifecycle.Unlock()
	r := r51Active.Swap(nil)
	if r == nil { return errors.New("R51 lineage: no open capture") }
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.err == nil {
		r.write(map[string]any{"type":"footer", "events":r.rows, "counts":r.counts, "windows":r.windows.Load()})
	}
	return errors.Join(r.err, r.buf.Flush(), r.file.Sync(), r.file.Close())
}

func (r *r51Recorder) write(value any) {
	row, err := json.Marshal(value)
	if err != nil { r.err = fmt.Errorf("R51 lineage encode: %w", err); return }
	size := uint64(len(row)) + 1
	if size > uint64(r.limits.RowBytes) || size > r.limits.Bytes-r.bytes {
		r.err = errors.New("R51 lineage: byte limit")
		return
	}
	if _, err = r.buf.Write(row); err == nil { err = r.buf.WriteByte('\n') }
	if err != nil { r.err = err; return }
	r.bytes += size
}

func R51Edge(e *Edge) any {
	if e == nil { return nil }
	copy := *e
	copy.Meta = nil
	// Edge's normal JSON omits confidence and metadata. Preserve both.
	return struct {
		Edge
		ConfidenceBits uint64 `json:"confidence_bits"`
		Meta r51Meta `json:"meta"`
	}{copy, math.Float64bits(e.Confidence), r51Meta{e.Meta}}
}

func R51Node(n *Node) any {
	if n == nil { return nil }
	copy := *n
	copy.Meta = nil
	return struct {
		Node
		Meta r51Meta `json:"meta"`
	}{copy, r51Meta{n.Meta}}
}

// R51Meta is also used for the exact typed value of a deciding field.
func R51Meta(value any) any { return r51Meta{value} }

type r51Meta struct{ value any }

func (m r51Meta) MarshalJSON() ([]byte,error) {
	budget := 1<<20
	v, err := r51MetaValue(reflect.ValueOf(m.value), 0, &budget)
	if err != nil { return nil, err }
	return json.Marshal(v)
}

// Type and nilness survive JSON, including slot integers, NaN/zero bits,
// aliases and byte strings. An unrepresentable type fails capture, not proof.
func r51MetaValue(v reflect.Value, depth int, budget *int) (any,error) {
	*budget -= 1
	if depth > 64 || *budget < 0 { return nil, errors.New("R51 lineage: metadata limit") }
	if !v.IsValid() { return nil,nil }
	if v.Kind() == reflect.Interface && !v.IsNil() { return r51MetaValue(v.Elem(), depth+1, budget) }
	var value any
	var err error
	switch v.Kind() {
	case reflect.Interface:
	case reflect.Bool: value = v.Bool()
	case reflect.String:
		s := v.String()
		*budget -= len(s)
		if *budget < 0 { return nil, errors.New("R51 lineage: metadata byte limit") }
		if utf8.ValidString(s) { value = s } else { value = map[string]string{"base64":base64.StdEncoding.EncodeToString([]byte(s))} }
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64: value = v.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr: value = v.Uint()
	case reflect.Float32: value = math.Float32bits(float32(v.Float()))
	case reflect.Float64: value = math.Float64bits(v.Float())
	case reflect.Pointer:
		if !v.IsNil() { value, err = r51MetaValue(v.Elem(), depth+1, budget) }
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() { break }
		if v.Len() > *budget { return nil, errors.New("R51 lineage: metadata element limit") }
		values := make([]any, v.Len())
		for i := range values {
			values[i], err = r51MetaValue(v.Index(i), depth+1, budget)
			if err != nil { return nil,err }
		}
		value = values
	case reflect.Map:
		if v.IsNil() { break }
		if v.Type().Key().Kind() != reflect.String || v.Len() > *budget { return nil, errors.New("R51 lineage: metadata map limit or non-string key") }
		values := make(map[string]any, v.Len())
		iter := v.MapRange()
		for iter.Next() {
			key := iter.Key().String()
			*budget -= len(key)
			if *budget < 0 || !utf8.ValidString(key) { return nil, errors.New("R51 lineage: invalid metadata key") }
			values[key], err = r51MetaValue(iter.Value(), depth+1, budget)
			if err != nil { return nil,err }
		}
		value = values
	case reflect.Struct:
		values := make(map[string]any, v.NumField())
		for i := range v.NumField() {
			f := v.Type().Field(i)
			if !f.IsExported() { return nil, fmt.Errorf("R51 lineage: unexported metadata field %s.%s", v.Type(), f.Name) }
			values[f.Name], err = r51MetaValue(v.Field(i), depth+1, budget)
			if err != nil { return nil,err }
		}
		value = values
	default: return nil, fmt.Errorf("R51 lineage: unsupported metadata type %v", v.Type())
	}
	return [3]any{v.Type().PkgPath(), v.Type().String(), value}, err
}
