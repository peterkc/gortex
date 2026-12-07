package store_pebble

import (
	"bytes"
	"encoding/binary"
	"math/bits"
	"runtime"
	"unicode/utf8"
	"unsafe"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
)

// ContractsSealDecode reports the encoded shapes of all active decode scopes.
// A bound from the input is not a measurement of inherited pool or map depth.
type ContractsSealDecode struct {
	ChargedBytes         uint64 `json:"charged_bytes"`
	EncodedBytes         uint64 `json:"encoded_bytes"`
	MetadataBytes        uint64 `json:"metadata_bytes"`
	JSONBytes            uint64 `json:"json_bytes"`
	JSONLeaves           uint64 `json:"json_leaves"`
	DecoderBorrowerBound uint64 `json:"decoder_borrower_bound"`
	Maps                 uint64 `json:"maps"`
	Arrays               uint64 `json:"arrays"`
	MaxMapEntries        uint64 `json:"max_map_entries"`
	MaxDepth             uint64 `json:"max_depth"`
	DirectoryPointers    uint64 `json:"nominal_directory_pointers"`
	SplitMaps            uint64 `json:"split_maps"`
	Scopes               uint64 `json:"scopes"`
}

type contractsDecodeCapacityError struct{ cause error }

func (e *contractsDecodeCapacityError) Error() string { return e.cause.Error() }
func (e *contractsDecodeCapacityError) Unwrap() error { return e.cause }

// Borrow from the one balance before the codec constructs anything. The
// release belongs to the caller: an older value can outlive a nested lookup.
func borrowSealValue[T any](b *contractsSealBudget, path string, r row, decode func([]byte) (T, error)) (T, func(), error) {
	if b == nil {
		v, err := decode(r.value)
		return v, func() {}, err
	}
	var zero T
	if err := b.checkRow(len(r.key), len(r.value)); err != nil {
		return zero, nil, &contractsDecodeCapacityError{err}
	}
	shape, err := sealDecodePrice(r.value)
	if err != nil {
		return zero, nil, err
	}
	if err := b.reserve("decoded Contracts value", shape.ChargedBytes); err != nil {
		return zero, nil, &contractsDecodeCapacityError{err}
	}
	v, err := decode(r.value)
	if err != nil {
		outerPath := b.decodePath
		b.decodePath = ""
		b.release(shape.ChargedBytes)
		b.decodePath = outerPath
		return zero, nil, err
	}
	outer, outerPath := b.decode, b.decodePath
	b.decodePath = path
	b.decode = ContractsSealDecode{
		ChargedBytes:         outer.ChargedBytes + shape.ChargedBytes,
		EncodedBytes:         outer.EncodedBytes + shape.EncodedBytes,
		MetadataBytes:        outer.MetadataBytes + shape.MetadataBytes,
		JSONBytes:            outer.JSONBytes + shape.JSONBytes,
		JSONLeaves:           outer.JSONLeaves + shape.JSONLeaves,
		DecoderBorrowerBound: max(outer.DecoderBorrowerBound, shape.DecoderBorrowerBound),
		Maps:                 outer.Maps + shape.Maps,
		Arrays:               outer.Arrays + shape.Arrays,
		MaxMapEntries:        max(outer.MaxMapEntries, shape.MaxMapEntries),
		MaxDepth:             max(outer.MaxDepth, shape.MaxDepth),
		DirectoryPointers:    outer.DirectoryPointers + shape.DirectoryPointers,
		SplitMaps:            outer.SplitMaps + shape.SplitMaps,
		Scopes:               outer.Scopes + 1,
	}
	b.sampleDecode()
	release := func() {
		b.sampleDecode()
		runtime.KeepAlive(v)
		b.decodePath = ""
		b.release(shape.ChargedBytes)
		b.decode, b.decodePath = outer, outerPath
	}
	return v, release, nil
}

func pendingSealValue[T any](db pendingGetter, budget *contractsSealBudget, path string, key []byte, decode func([]byte) (T, error)) (v T, release func(), err error) {
	v, err = pendingGet(db, key, func(raw []byte) (T, error) {
		var err error
		var value T
		value, release, err = borrowSealValue(budget, path, row{key, raw}, decode)
		return value, err
	})
	if err != nil && release != nil {
		release()
		release = nil
	}
	if release == nil {
		release = func() {}
	}
	return v, release, err
}

func sealDecodePrice(raw []byte) (ContractsSealDecode, error) {
	if len(raw) == 0 {
		return ContractsSealDecode{}, invalid("missing decoded row format")
	}
	d := sealDecodeScan{recordCursor: recordCursor{buf: raw[1:]}}
	d.shape.EncodedBytes = uint64(len(raw))
	switch raw[0] {
	case nodeFormat:
		d.add(int64(unsafe.Sizeof(graph.Node{})))
		d.strings(5)
		for range 4 {
			_ = d.integer()
		}
		d.strings(6)
		_ = d.boolean()
		if stamp := d.bytes(); len(stamp) != 0 && stamp[0] == 2 {
			// time.UnmarshalBinary may allocate FixedZone("", offset).
			// Go 1.27.3 time/zoneinfo.go:23–61,130–139: a 104 B
			// Location, one 32 B zone and one 16 B transition.
			// The empty name has no separate backing.
			d.add(104)
			d.add(32)
			d.add(16)
		}
	case edgeFormat:
		d.add(int64(unsafe.Sizeof(graph.Edge{})))
		d.strings(4)
		_ = d.integer()
		_ = d.float()
		d.strings(3)
		_ = d.boolean()
		d.strings(4)
		_ = d.boolean()
		_ = d.boolean()
	case contractShapeFormat:
		d.typed = true
		d.binaryShape()
		return d.shape, d.finish()
	default:
		return d.shape, invalid("unsupported decoded row format")
	}
	if d.boolean() {
		rawMeta := d.bytes()
		if d.err == nil && (len(rawMeta) < 2 || rawMeta[0] != metaFlatMagic0) {
			return d.shape, invalid("metadata revision")
		}
		if d.err == nil {
			if err := d.finish(); err != nil {
				return d.shape, err
			}
			d.shape.MetadataBytes = uint64(len(rawMeta))
			d.typed = rawMeta[1] == contractRowMetaVersion
			if !d.typed && rawMeta[1] != metaFlatVersion {
				return d.shape, invalid("metadata revision")
			}
			d.buf = rawMeta[2:]
			d.mapBody(0, metaTagMap)
		}
	}
	return d.shape, d.finish()
}

type sealDecodeScan struct {
	recordCursor
	typed bool
	shape ContractsSealDecode
}

func (d *sealDecodeScan) add(size int64) {
	d.shape.ChargedBytes = uint64(v3Add(int64(d.shape.ChargedBytes), v3Alloc(size)))
}

func (d *sealDecodeScan) strings(n int) {
	for range n {
		d.add(int64(len(d.bytes())))
	}
}

func (d *sealDecodeScan) skip(n int) {
	if d.err != nil {
		return
	}
	if n > len(d.buf) {
		d.err = errMetaTruncated
		return
	}
	d.buf = d.buf[n:]
}

func (d *sealDecodeScan) unsigned() uint64 {
	if d.err != nil {
		return 0
	}
	n, size := binary.Uvarint(d.buf)
	if size <= 0 {
		d.err = invalid("metadata unsigned integer")
		return 0
	}
	d.buf = d.buf[size:]
	return n
}

func (d *sealDecodeScan) count() int {
	if d.typed {
		return factCount(&d.recordCursor)
	}
	n := d.unsigned()
	if n > uint64(len(d.buf)) {
		d.err = errMetaTruncated
		return 0
	}
	return int(n)
}

// Go 1.27.3 growslice chooses at most twice the requested element count
// before allocator rounding. Include both backing arrays for the copy.
func (d *sealDecodeScan) array(n int, elem int64, growing bool) {
	if n < 0 {
		return
	}
	d.shape.Arrays++
	d.add(int64(n) * elem)
	if growing {
		d.add(2 * int64(n) * elem)
	}
}

// No decoded map deletes entries. At each Swiss table depth at most n/896
// disjoint tables can have the 896 live entries needed to split. Bound every
// split's two table allocations, and count the old capacity as well. A hash
// index cannot use more than 64 bits. Directory backing is not charged here.
func (d *sealDecodeScan) mapStorage(n int, elem int64, hinted bool) {
	if n < 0 {
		return
	}
	d.shape.Maps++
	d.shape.MaxMapEntries = max(d.shape.MaxMapEntries, uint64(n))
	d.add(48) // Go 1.27.3 maps.Map, excluding directory backing.
	group := 8 + 8*(16+elem)
	switch {
	case n == 0:
	case n <= 8:
		d.add(group)
	default:
		// A table with an inline string key has 8 slots per group and
		// a 7/8 max average load, except for the one small-map group.
		slots := int64(1) << bits.Len64(uint64((n*8+6)/7-1))
		tables := max(int64(1), slots/1024)
		capacity := min(slots, 1024)
		table := int64(32)
		groups := capacity / 8 * group
		d.shape.DirectoryPointers += uint64(tables)
		if hinted {
			d.shape.ChargedBytes = uint64(v3Add(int64(d.shape.ChargedBytes), tables*(v3Alloc(table)+v3Alloc(groups))))
		} else {
			// First small group plus every table before the final one.
			d.add(group)
			for s := int64(16); s <= capacity; s *= 2 {
				d.add(table)
				d.add(s / 8 * group)
			}
		}
		if n > 896 {
			d.shape.SplitMaps++
			splits := int64(64) * int64((n-1)/896)
			both := 2 * (v3Alloc(table) + v3Alloc(128*group))
			d.shape.ChargedBytes = uint64(v3Add(int64(d.shape.ChargedBytes), splits*both))
		}
	}
}

func (d *sealDecodeScan) mapBody(depth int, tag byte) {
	n := d.count()
	elem := int64(16)
	if tag == metaTagIntMap {
		elem = 8
	}
	d.mapStorage(n, elem, !d.typed)
	var previous []byte
	for i := 0; i < n && d.err == nil; i++ {
		key := d.bytes()
		d.add(int64(len(key)))
		if i != 0 && bytes.Compare(key, previous) <= 0 && d.err == nil {
			d.err = invalid("metadata keys not unique and sorted")
		}
		previous = key
		switch tag {
		case metaTagIntMap:
			_ = d.integer()
		case contractMetaStringMap:
			d.strings(1)
		default:
			d.value(depth + 1)
		}
	}
}

func (d *sealDecodeScan) value(depth int) {
	if d.err != nil {
		return
	}
	if len(d.buf) == 0 {
		d.err = errMetaTruncated
		return
	}
	tag := d.buf[0]
	d.buf = d.buf[1:]
	if depth > metaMaxNativeDepth && (d.typed || tag != metaTagJSON) {
		d.err = invalid("metadata nesting exceeds native depth")
		return
	}
	d.shape.MaxDepth = max(d.shape.MaxDepth, uint64(depth))
	switch tag {
	case metaTagNil:
	case metaTagString:
		d.add(16) // An interface holds the boxed string header.
		d.strings(1)
	case metaTagBool:
		_ = d.boolean()
	case metaTagInt, metaTagInt64:
		d.add(8)
		_ = d.integer()
	case metaTagUint64:
		d.add(8)
		_ = d.unsigned()
	case metaTagFloat64:
		d.add(8)
		d.skip(8)
	case metaTagMap, metaTagIntMap, contractMetaStringMap:
		if !d.typed && tag == contractMetaStringMap {
			d.err = invalid("legacy metadata map tag")
			return
		}
		d.mapBody(d.mapDepth(depth), tag)
	case metaTagShape:
		if d.typed {
			d.binaryShape()
		} else {
			d.jsonLeaf(d.bytes(), depth, true)
		}
	case metaTagJSON:
		if d.typed {
			d.err = invalid("contract metadata JSON tag")
			return
		}
		d.jsonLeaf(d.bytes(), depth, false)
	case metaTagStrSlice, metaTagMapSlice, metaTagAnySlice, metaTagIntSlice, metaTagI64Slice, metaTagU64Slice, metaTagF64Slice, metaTagBools, contractMetaStringMapSlice:
		d.slice(tag, depth)
	default:
		d.err = invalid("unknown decoded metadata tag")
	}
}

func (d *sealDecodeScan) slice(tag byte, depth int) {
	if !d.typed && tag == contractMetaStringMapSlice {
		d.err = invalid("legacy metadata slice tag")
		return
	}
	n := d.count()
	if n < 0 {
		return
	}
	elem := int64(8)
	switch tag {
	case metaTagStrSlice, metaTagAnySlice:
		elem = 16
	case metaTagBools:
		elem = 1
	}
	d.add(24) // Interface's boxed slice header.
	d.array(n, elem, d.typed)
	if tag == metaTagF64Slice {
		d.skip(n * 8)
		return
	}
	for i := 0; i < n && d.err == nil; i++ {
		switch tag {
		case metaTagStrSlice:
			d.strings(1)
		case metaTagMapSlice:
			d.mapBody(d.mapDepth(depth), metaTagMap)
		case contractMetaStringMapSlice:
			d.mapBody(d.mapDepth(depth), contractMetaStringMap)
		case metaTagAnySlice:
			d.value(depth + 1)
		case metaTagIntSlice, metaTagI64Slice:
			_ = d.integer()
		case metaTagU64Slice:
			_ = d.unsigned()
		case metaTagBools:
			_ = d.boolean()
		}
	}
}

func (d *sealDecodeScan) binaryShape() {
	if !d.boolean() {
		return
	}
	d.add(int64(unsafe.Sizeof(contracts.Shape{})))
	d.strings(1)
	n := d.count()
	d.array(n, int64(unsafe.Sizeof(contracts.ShapeField{})), true)
	for i := 0; i < n && d.err == nil; i++ {
		d.strings(4)
		_ = d.boolean()
		_ = d.boolean()
	}
	n = d.count()
	d.array(n, 16, true)
	for i := 0; i < n && d.err == nil; i++ {
		d.strings(1)
	}
}

func (d *sealDecodeScan) mapDepth(depth int) int {
	if d.typed {
		return depth
	}
	return depth + 1
}

// A read-only token walk over a JSON leaf. It counts structure and text
// spans without materializing tokens. The existing decoder still validates
// escapes, UTF-8, numbers, field types, and the complete JSON grammar.
func (d *sealDecodeScan) jsonLeaf(raw []byte, depth int, typedShape bool) {
	if d.err != nil {
		return
	}
	d.shape.JSONLeaves++
	d.shape.DecoderBorrowerBound = 1
	d.shape.JSONBytes += uint64(len(raw))
	d.add(int64(len(raw))) // String copy in readString.
	d.add(1024)            // Current-call decoder, reader and options headers.
	d.add(4096)            // String-cache backing if allocated by this call.
	if typedShape {
		d.add(int64(len(raw))) // []byte(s) passed to Unmarshal.
		d.add(int64(unsafe.Sizeof(contracts.Shape{})))
	} else {
		// The fresh reader decoder doubles from 64 B at 3/4 full.
		// Include old + new capacity when the entire value is buffered.
		cap := int64(1) << bits.Len64(uint64(max(64, len(raw)+1)-1))
		d.add(3 * cap)
	}
	j := sealJSONScan{owner: d, raw: raw, typedShape: typedShape}
	if !j.value(0) || j.peek() != 0 || len(j.raw) != 0 {
		d.err = invalid("metadata JSON framing")
		return
	}
	// Current-input token and object-name stacks, including old backing
	// at growth. Do not price idle or inherited pooled capacity here.
	for range 2 {
		d.add(16 * int64(j.depth+1))
		d.add(8 * int64(j.depth+1))
	}
	d.shape.MaxDepth = max(d.shape.MaxDepth, uint64(depth+j.depth))
}

type sealJSONScan struct {
	owner      *sealDecodeScan
	raw        []byte
	depth      int
	typedShape bool
}

func (j *sealJSONScan) peek() byte {
	for len(j.raw) != 0 {
		switch j.raw[0] {
		case ' ', '\t', '\r', '\n':
			j.raw = j.raw[1:]
		default:
			return j.raw[0]
		}
	}
	return 0
}

func (j *sealJSONScan) take(want byte) bool {
	if j.peek() != want {
		return false
	}
	j.raw = j.raw[1:]
	return true
}

func (j *sealJSONScan) string() bool {
	if !j.take('"') {
		return false
	}
	escaped := false
	for i := 0; i < len(j.raw); i++ {
		switch j.raw[i] {
		case '\\':
			escaped = true
			i++
		case '"':
			// Allow invalid UTF-8 replacement (3 B per raw byte), a
			// separate temporary unquote buffer, and a boxed string.
			if escaped || !utf8.Valid(j.raw[:i]) {
				j.owner.add(3 * int64(i))
				j.owner.add(6 * int64(i))
			} else {
				j.owner.add(int64(i))
			}
			j.owner.add(16)
			j.raw = j.raw[i+1:]
			return true
		}
	}
	return false
}

func (j *sealJSONScan) value(depth int) bool {
	switch j.peek() {
	case '{', '[':
		if depth == 10000 { // Go JSON nesting limit.
			return false
		}
		j.depth = max(j.depth, depth+1)
		object := j.raw[0] == '{'
		j.raw = j.raw[1:]
		end := byte(']')
		if object {
			end = '}'
		}
		n := 0
		if !j.take(end) {
			for {
				if object && (!j.string() || !j.take(':')) {
					return false
				}
				if !j.value(depth + 1) {
					return false
				}
				n++
				if j.take(end) {
					break
				}
				if !j.take(',') {
					return false
				}
			}
		}
		if object && !j.typedShape {
			j.owner.mapStorage(n, 16, false)
		}
		if !object {
			elem := int64(16)
			if j.typedShape {
				// Shape.Notes' string slots are smaller than ShapeField.
				elem = int64(unsafe.Sizeof(contracts.ShapeField{}))
			}
			j.owner.add(24)
			j.owner.array(n, elem, true)
			if !j.typedShape {
				// Value normalization may allocate a replacement string
				// or map slice even when conversion eventually fails.
				j.owner.add(16 * int64(n))
			}
		}
		return true
	case '"':
		return j.string()
	default:
		n := 0
		for n < len(j.raw) {
			b := j.raw[n]
			if b != '-' && b != '+' && b != '.' && !(b >= '0' && b <= '9') && !(b >= 'a' && b <= 'z') && b != 'E' {
				break
			}
			n++
		}
		if n == 0 {
			return false
		}
		// Non-string tokens are literals or numbers. Price numbers'
		// text, raw-number box, and normalized scalar box.
		if b := j.raw[0]; b == '-' || (b >= '0' && b <= '9') {
			j.owner.add(int64(n))
			j.owner.add(16)
			j.owner.add(8)
		}
		j.raw = j.raw[n:]
		return true
	}
}
