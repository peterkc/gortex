//go:build linux

package indexer

import (
	"crypto/sha256"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/parser"
	"golang.org/x/sys/unix"
)

const t182ReceiptLimit = uint64(4 << 30)
const t182ReceiptFileLimit = uint64(32 << 20)
const t182ReceiptCountLimit = 3500

// Charge all visible payload bytes and conservatively reserve allocation
// overhead. This is a logical, not allocator/RSS, bound; D20 is independent.
// A finite depth and restricted kinds refuse unknown or cyclic metadata.
func t182Charge(v reflect.Value, left *uint64, depth int) error {
	if depth > 32 {
		return fmt.Errorf("receipt metadata depth exceeds 32")
	}
	if !v.IsValid() {
		return nil
	}
	take := func(n uint64) error {
		if n > *left {
			return fmt.Errorf("receipt logical byte cap")
		}
		*left -= n
		return nil
	}
	if err := take(uint64(v.Type().Size()) + 32); err != nil {
		return err
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if !v.IsNil() {
			return t182Charge(v.Elem(), left, depth+1)
		}
	case reflect.String:
		return take(uint64(v.Len()))
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			return nil
		}
		for i := 0; i < v.NumField(); i++ {
			if err := t182Charge(v.Field(i), left, depth+1); err != nil {
				return err
			}
		}
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			return fmt.Errorf("receipt map key type %s", v.Type())
		}
		it := v.MapRange()
		for it.Next() {
			if err := t182Charge(it.Key(), left, depth+1); err != nil {
				return err
			}
			if err := t182Charge(it.Value(), left, depth+1); err != nil {
				return err
			}
		}
	case reflect.Array, reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			if err := t182Charge(v.Index(i), left, depth+1); err != nil {
				return err
			}
		}
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
	default:
		return fmt.Errorf("unsupported receipt payload type %s", v.Type())
	}
	return nil
}

type t182Input struct {
	path, lang, mode string
	size, mtime      int64
	sum              [32]byte
}
type t182Receipt struct {
	input     t182Input
	facts     *parser.ExtractionResult
	locations []string
	hasTree   bool
	charge    uint64
}
type t182FreshTree struct {
	Calls, Nil, Bytes uint64
	CPU, Elapsed      time.Duration
}
type t182Receipts struct {
	rows               map[string]t182Receipt
	bytes, peak        uint64
	files, replayed    uint64
	rawNodes, rawEdges uint64
	fresh              t182FreshTree
	last               *parser.ParseTree
	order              []string
}

func (p *t182Receipts) checkPrevious() error {
	if p.last != nil && p.last.Tree() != nil {
		return fmt.Errorf("native consumer retained prior Go lease")
	}
	p.last = nil
	return nil
}
func (p *t182Receipts) capture(in t182Input, f *parser.ExtractionResult) error {
	if f == nil || in.path == "" || in.lang == "" || in.mtime <= 0 {
		return fmt.Errorf("invalid native receipt %s", in.path)
	}
	if _, ok := p.rows[in.path]; ok || len(p.rows) >= t182ReceiptCountLimit {
		return fmt.Errorf("duplicate/oversized receipt population %s", in.path)
	}
	if err := p.checkPrevious(); err != nil {
		return err
	}
	ft := *f
	ft.Tree = nil
	loc := f.Tree.ParseErrorLocations()
	left := t182ReceiptFileLimit
	for _, v := range []reflect.Value{reflect.ValueOf(in), reflect.ValueOf(ft), reflect.ValueOf(loc)} {
		if err := t182Charge(v, &left, 0); err != nil {
			return fmt.Errorf("receipt %s: %w", in.path, err)
		}
	}
	charge := t182ReceiptFileLimit - left
	if charge > t182ReceiptLimit-p.bytes {
		return fmt.Errorf("receipt population exceeds %d charged bytes", t182ReceiptLimit)
	}
	copy, err := copyRebuildFixtureFacts(f)
	if err != nil {
		return fmt.Errorf("receipt %s: %w", in.path, err)
	}
	if !reflect.DeepEqual(&ft, copy) {
		return fmt.Errorf("typed receipt copy differs: %s", in.path)
	}
	if p.rows == nil {
		p.rows = make(map[string]t182Receipt)
	}
	p.rows[in.path] = t182Receipt{in, copy, slices.Clone(loc), f.Tree != nil, charge}
	p.bytes += charge
	p.peak = max(p.peak, p.bytes)
	p.files++
	p.rawNodes += uint64(len(f.Nodes))
	p.rawEdges += uint64(len(f.Edges))
	p.last = f.Tree
	return nil
}
func (p *t182Receipts) replay(in t182Input, src []byte) (*parser.ExtractionResult, error) {
	if err := p.checkPrevious(); err != nil {
		return nil, err
	}
	r, ok := p.rows[in.path]
	if !ok || r.input != in {
		return nil, fmt.Errorf("receipt mismatch %s", in.path)
	}
	if r.hasTree {
		if in.lang != "go" || len(src) == 0 || sha256.Sum256(src) != in.sum {
			return nil, fmt.Errorf("unproved fresh AST source %s", in.path)
		}
		runtime.LockOSThread()
		var start, end unix.Timespec
		err := unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &start)
		if err != nil {
			runtime.UnlockOSThread()
			return nil, err
		}
		clock := time.Now()
		tree := contracts.ParseTreeForLang(in.lang, src)
		elapsed := time.Since(clock)
		err = unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &end)
		runtime.UnlockOSThread()
		p.fresh.Calls++
		p.fresh.Bytes += uint64(len(src))
		p.fresh.Elapsed += elapsed
		if err != nil {
			if tree != nil {
				tree.Release()
			}
			return nil, err
		}
		p.fresh.CPU += time.Duration(end.Nano() - start.Nano())
		if tree == nil {
			p.fresh.Nil++
			return nil, fmt.Errorf("nil fresh AST %s", in.path)
		}
		checked, count := parser.ParseErrorVerdict(tree.Tree().RootNode())
		if checked != r.facts.ParseChecked || count != r.facts.ParseErrors || !slices.Equal(tree.ParseErrorLocations(), r.locations) {
			tree.Release()
			return nil, fmt.Errorf("AST verdict mismatch %s", in.path)
		}
		r.facts.Tree = tree
		p.last = tree
	}
	// Transfer the sole immutable decoded receipt into the second native arm.
	delete(p.rows, in.path)
	p.bytes -= r.charge
	p.replayed++
	return r.facts, nil
}

func TestT182ReceiptPopulationBounds(t *testing.T) {
	p := t182Receipts{}
	b := []byte("package p\n")
	in := t182Input{path: "a.go", lang: "go", mode: "bytes", mtime: 1, size: int64(len(b)), sum: sha256.Sum256(b)}
	f := &parser.ExtractionResult{ParseChecked: true}
	require.NoError(t, p.capture(in, f))
	require.Positive(t, p.bytes)
	require.Error(t, p.capture(in, f))
	bad := in
	bad.sum = sha256.Sum256([]byte("wrong"))
	_, err := p.replay(bad, b)
	require.Error(t, err)
	out, err := p.replay(in, b)
	require.NoError(t, err)
	require.Equal(t, f, out)
	require.Zero(t, p.bytes)
	require.Empty(t, p.rows)
	_, err = p.replay(in, b)
	require.Error(t, err)
	var left uint64 = 1
	require.Error(t, t182Charge(reflect.ValueOf(strings.Repeat("x", 2)), &left, 0))
}
