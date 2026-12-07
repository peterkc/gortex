package store_pebble

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"os"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/sstable"
)

const (
	contractsSealWorkspaceBytes = 512 << 20
	contractsSealRowBytes       = 64 << 20
	sealRowSlotBytes            = 48
	sealTableRows               = goldBufferBytes / sealRowSlotBytes
	sealBlockBytes              = 4096
	sealBlockMetadataBytes      = 336
	sealPropertiesBytes         = 16 << 10 // Fixed schema, no user collectors.
)

type contractsSealLimits struct {
	workspaceBytes uint64
	rowBytes       int
	spillBytes     int
	observe        func(cut string, used, peak uint64)
}

type contractsSealBudget struct {
	limit, used, peak     uint64
	rowLimit              int
	observe               func(cut string, used, peak uint64)
	report                func(ContractsSealCut)
	receipt               *ContractsSealReceipt
	writers, iters        uint64
	decode                ContractsSealDecode
	decodePath            string
	decodePeaks           [12]sealDecodePeak
	tableBytes, tableRows uint64 // Tighter diff limits for focused tests only.
}

func (b *contractsSealBudget) sample(cut string) {
	if b == nil {
		return
	}
	if b.observe != nil {
		b.observe(cut, b.used, b.peak)
	}
	if b.report != nil {
		sample := ContractsSealCut{Name: cut, UsedBytes: b.used, PeakBytes: b.peak, CapBytes: b.limit, Writers: b.writers, Iterators: b.iters}
		if b.decode.Scopes != 0 {
			shape := b.decode
			sample.Decode = &shape
		}
		if cut == "exit" {
			sample.Receipt = b.receipt
		}
		b.report(sample)
	}
}

type sealDecodePeak struct {
	used, decoded uint64
}

func (b *contractsSealBudget) sampleDecode() {
	if b.report == nil || b.decodePath == "" {
		return
	}
	paths := [...]string{"batch-node", "batch-edge", "match-node", "endpoint-edge", "endpoint-node", "collect-node", "collect-edge", "shape-owner", "gold-node", "gold-edge", "gold-shape", "diff-edge"}
	for i, path := range paths {
		if path != b.decodePath {
			continue
		}
		p := &b.decodePeaks[i]
		if b.used > p.used || b.decode.ChargedBytes > p.decoded {
			p.used = max(p.used, b.used)
			p.decoded = max(p.decoded, b.decode.ChargedBytes)
			b.sample("decode-overlap-" + path)
		}
		return
	}
}

func (b *contractsSealBudget) trackIterator() func() {
	if b == nil || b.report == nil {
		return nil
	}
	b.iters++
	return func() { b.iters-- }
}

func (b *contractsSealBudget) reserve(what string, n uint64) error {
	if n > b.limit-b.used {
		return fmt.Errorf("contracts seal workspace: %s needs %d bytes with %d used (limit %d)", what, n, b.used, b.limit)
	}
	b.used += n
	b.peak = max(b.peak, b.used)
	return nil
}

func (b *contractsSealBudget) release(n uint64) {
	if n > b.used {
		panic("Contracts seal workspace underflow")
	}
	if n != 0 {
		b.sampleDecode()
	}
	b.used -= n
}

func (b *contractsSealBudget) checkRow(keyBytes, valueBytes int) error {
	if b != nil && (keyBytes > b.rowLimit-sealRowSlotBytes || valueBytes > b.rowLimit-sealRowSlotBytes-keyBytes) {
		return fmt.Errorf("contracts seal singleton exceeds %d bytes (key %d, value %d, slots %d)", b.rowLimit, keyBytes, valueBytes, sealRowSlotBytes)
	}
	return nil
}

// These maxima describe the actual points in a closed SST (DELETE has zero
// value bytes). info identifies the file before and after the private hard link.
// Incomplete provenance does not change predecessor publication; Contracts refuses it.
type sealedTableWidths struct {
	path               string
	info               os.FileInfo
	keyBytes, rowBytes int
}

func (w *sealedTableWidths) add(key, value []byte) {
	w.keyBytes = max(w.keyBytes, len(key))
	w.rowBytes = max(w.rowBytes, len(key)+len(value))
}

func retainedSealWidths(widths []sealedTableWidths, original []string, retained []string) []sealedTableWidths {
	if len(widths) != len(original) || len(original) != len(retained) {
		return nil
	}
	out := make([]sealedTableWidths, len(widths))
	for i, path := range retained {
		w := widths[i]
		if w.path != original[i] {
			return nil
		}
		w.path = path
		out[i] = w
	}
	return out
}

// sealReaderBytes checks one worker-produced row-format SST without opening a
// point iterator. IndexSize is pre-compression and includes all partitions.
// Reserve both compressed input and decoded output (plus the still-live block
// on a move). Borrowed capacity from the Pebble iterator pool is not charged;
// any fresh key reconstruction is charged from the width evidence.
func sealReaderBytes(ctx context.Context, path string, widths sealedTableWidths, opts *pebble.Options, budget *contractsSealBudget, stats *ContractsSealSSTStats) (live, moving uint64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if widths.path != path || widths.keyBytes < 1 || widths.keyBytes > widths.rowBytes || widths.rowBytes > contractsSealWorkspaceBytes {
		return 0, 0, invalid("predecessor width provenance or SST row width")
	}
	if err := budget.reserve("SST properties", sealPropertiesBytes); err != nil {
		return 0, 0, err
	}
	defer budget.release(sealPropertiesBytes)
	if widths.info != nil {
		info, err := os.Lstat(path)
		if err != nil {
			return 0, 0, err
		}
		if !os.SameFile(widths.info, info) {
			return 0, 0, invalid("predecessor width provenance")
		}
	}
	table, err := openGoldTable(ctx, path, opts)
	if err != nil {
		return 0, 0, err
	}
	defer func() { err = errors.Join(err, table.Close()) }()
	format, err := table.TableFormat()
	if err != nil {
		return 0, 0, err
	}
	p, err := table.ReadPropertiesBlock(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	if format != sstable.TableFormatPebblev3 || (p.CompressionName != "Snappy" && p.CompressionName != "NoCompression") ||
		p.NumEntries == 0 || p.IndexSize == 0 || p.IndexPartitions > p.NumDataBlocks || p.NumValueBlocks != 0 ||
		p.NumValuesInBlobFiles != 0 || p.NumRangeDeletions != 0 || p.NumRangeKeySets|p.NumRangeKeyUnsets|p.NumRangeKeyDels != 0 ||
		p.NumMergeOperands != 0 || p.FilterSize != 0 || p.IndexSize > budget.limit || p.IndexPartitions > budget.limit {
		return 0, 0, invalid("unsupported Contracts seal SST properties")
	}
	stats.addProperties(&p, uint64(widths.keyBytes), uint64(widths.rowBytes))
	const trailerBytes = 5
	const blockFixed = sealBlockMetadataBytes + trailerBytes + 32
	data := uint64(sealBlockBytes + widths.rowBytes + 32)
	live = p.IndexSize + uint64(blockFixed)*(1+p.IndexPartitions) + data + blockFixed + sealPropertiesBytes
	live += 2 * sealSliceCapacity(uint64(widths.keyBytes+8))
	moving = max(p.IndexSize+blockFixed, 2*(data+blockFixed))
	return live, moving, nil
}

// sealSliceCapacity allows Go 1.27.3's at-most-double growth and size class /
// page rounding. Charge both old and new where this operation grows a slice.
func sealSliceCapacity(n uint64) uint64 { return 2*n + 16 + 8192 }

// Add x+15 to cover rowblk.Writer's worst-case varint reservation before it
// trims the encoded entry. Finish can separately append the restart footer.
func sealEncoderCapacity(n uint64) uint64 {
	return sealSliceCapacity(uint64(1) << bits.Len64(max(uint64(1024), n+15)-1))
}

type sealWriterCharge struct {
	budget                          *contractsSealBudget
	used, rows, raw, keys, key, row uint64
	sepBytes, maxSep, lastSep       uint64
	compressed                      bool
}

// A v3 data block ends between consecutive input keys, or at EOF. The
// default comparer can use just the common prefix and the first differing
// byte when there is room to increment it (Pebble base/comparer.go:322–366).
// Fall back to the full preceding key for all other separator cases.
func sealSeparatorWidth(prev, next []byte) uint64 {
	for i := range min(len(prev), len(next)) {
		if prev[i] == next[i] {
			continue
		}
		if prev[i] < next[i] && (i < len(next)-1 || int(prev[i])+1 < int(next[i])) {
			return uint64(i + 1)
		}
		break
	}
	return uint64(len(prev))
}

func sealSuccessorWidth(key []byte) uint64 {
	for i, b := range key {
		if b != 0xff {
			return uint64(i + 1)
		}
	}
	return uint64(len(key))
}

func (w *sealWriterCharge) prospective(prev, key, value []byte) sealWriterCharge {
	next := *w
	sep := sealSeparatorWidth(prev, key)
	next.sepBytes += sep
	next.maxSep = max(next.maxSep, sep)
	next.lastSep = sealSuccessorWidth(key)
	k, r := uint64(len(key)), uint64(len(key))+uint64(len(value))
	next.rows++
	next.raw += r + sealRowSlotBytes
	next.keys += k
	next.key = max(next.key, k)
	next.row = max(next.row, r)
	return next
}

func (w *sealWriterCharge) reserve(next sealWriterCharge) error {
	if next.raw > goldBufferBytes || next.rows > sealTableRows {
		return invalid("Contracts seal writer raw table charge")
	}
	need := next.workspace()
	if need > w.used {
		if err := w.budget.reserve("fresh writer and close", need-w.used); err != nil {
			return err
		}
	}
	next.used = max(w.used, need)
	*w = next
	return nil
}

func (w *sealWriterCharge) release() {
	w.budget.release(w.used)
	*w = sealWriterCharge{budget: w.budget, compressed: w.compressed}
}

// Model the pinned v3 row writer before write/Close, not its physical table
// estimate. Each nonfinal block consumes >= low bytes of the raw provision.
// Keys of distinct terminal data rows bound all separators, even if they are
// long. Root separators are a subset of the lower separators. Starting with
// n=1 also reserves the empty writer's forced block on Close.
func (w *sealWriterCharge) workspace() uint64 {
	const low = 3687 - 4
	n := min(max(w.rows, 1), (w.raw+8)/low+1)
	key := w.key + 8
	data := sealBlockBytes + w.row + 32
	// Index keys are a subset of adjacent separators, not a copy of every
	// raw key. A partition contributes only its last separator to the root.
	sep := max(w.maxSep, w.lastSep)
	lowerKeys := min(w.sepBytes+w.lastSep, n*sep)
	lower := lowerKeys + 48*n
	parts := min(n, (lower+8)/low+1)
	maxPart := min(lower+8, sealBlockBytes+sep+56)
	rootKeys := min(lowerKeys, parts*sep)
	root := rootKeys + 48*parts + 8

	// Superseded 16-block slabs waste less than the next partition's
	// length. The last slab adds at most sixteen maximum partitions.
	slabs := 2*(lower+8*parts) + 16*maxPart
	separators := 2*rootKeys + max(512<<10, sep)
	partSlots := 2 * sealSliceCapacity(64*max(parts, 32))
	copyBytes := func(size uint64) uint64 {
		if w.compressed {
			size += 32 + size/6 // pinned Snappy MaxEncodedLen
		}
		return 2 * sealSliceCapacity(size)
	}
	// Allow old/new slice backing, two index encoders at rollover, and
	// the root while the partitions still live. Use no record density guess.
	dataBuffers := 2*sealEncoderCapacity(data) + 2*sealSliceCapacity(4*(min(w.rows, data)/16+2)) + copyBytes(data)
	indexBuffers := 4*sealEncoderCapacity(maxPart) + 4*sealSliceCapacity(4*(min(n, maxPart)+2))
	rootBuffers := 2*sealEncoderCapacity(root) + 2*sealSliceCapacity(4*(parts+1)) + copyBytes(max(maxPart, root, 4096))
	ownedPrevKey := uint64(0)
	if w.compressed {
		// The streaming diff owns its preceding user key across cursor moves.
		// Scratch input is already owned by the sorter and needs no copy.
		ownedPrevKey = 2 * sealSliceCapacity(w.key)
	}
	return 128<<10 + dataBuffers + indexBuffers + rootBuffers + slabs + separators + partSlots + 16*sealSliceCapacity(key) + ownedPrevKey
}
