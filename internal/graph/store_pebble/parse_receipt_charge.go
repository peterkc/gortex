package store_pebble

import (
	"fmt"
	"math"
	"unsafe"

	"github.com/zzet/gortex/internal/contracts"
	"golang.org/x/text/unicode/norm"
)

func parseReceiptObject[T any](d *recordCursor) bool {
	var zero T
	return d.reserve == nil || d.charge(v3Alloc(int64(unsafe.Sizeof(zero))))
}

// Exact capacity in the checked decoder avoids pricing append growth and
// keeps the base format's zero-count slice nil. The suffix handles present
// empty separately.
func parseReceiptSlice[T any](d *recordCursor, n int) []T {
	if d.reserve == nil || n == 0 {
		return nil
	}
	var zero T
	if !d.charge(v3Array(n, int64(unsafe.Sizeof(zero)))) {
		return nil
	}
	return make([]T, 0, n)
}

func parseReceiptMapBytes(n int, valueBytes int64) int64 {
	// The shared map model multiplies the count by eight to compute the
	// load factor, and includes two table allocations per potential split.
	// Fail closed on widths outside the model's safe arithmetic range.
	if int64(n) > math.MaxInt64/(1<<20) {
		return math.MaxInt64
	}
	var scan sealDecodeScan
	scan.mapStorage(n, valueBytes, false)
	return int64(scan.shape.ChargedBytes)
}

func decodeParseReceiptRow[T any](d *recordCursor, decode func([]byte) (T, error)) (T, error) {
	row := d.bytes()
	if d.reserve != nil {
		var zero T
		if d.err != nil {
			return zero, d.err
		}
		// Parse receipts embed the node/edge codecs, not a separate copy
		// of their metadata grammar. The scan borrows row; it owns no bytes.
		price, err := sealDecodePrice(row)
		if err != nil {
			return zero, fmt.Errorf("%w: checked receipt row: %w", errInvalidRecord, err)
		}
		charge := int64(price.ChargedBytes)
		if price.JSONLeaves != 0 {
			// A normalized JSON array may box its replacement slice in
			// addition to the original box. The shared scan counts all
			// arrays; using that count bounds just the possible new boxes.
			if price.Arrays > math.MaxInt64/32 {
				charge = math.MaxInt64
			} else {
				charge = v3Add(charge, int64(price.Arrays)*32)
			}
		}
		if !d.charge(charge) {
			return zero, d.err
		}
	}
	return decode(row)
}

func receiptValidationBytes(base ParseFacts, f *contracts.FileFacts) int64 {
	// Validation inserts only after finding a decoded answer with the same
	// key. String slots borrow node IDs; Laravel class keys are detached.
	bytes := v3Add(parseReceiptMapBytes(len(f.Shapes), 8), parseReceiptMapBytes(len(f.Handlers), 8))
	if len(f.LaravelHandlerClasses) != 0 {
		bytes = v3Add(bytes, parseReceiptMapBytes(len(f.LaravelHandlerClasses), 8))
	}
	for _, c := range f.Records {
		if _, _, class := contracts.ProviderHandlerHints(c); class != "" {
			bytes = v3Add(bytes, v3Alloc(20)) // strconv.Itoa for a 64-bit line
			bytes = v3Add(bytes, v3Alloc(v3Add(int64(len(class)), 21)))
		}
	}
	path := base.File.FilePath
	for i := range len(path) {
		if path[i] >= 0x80 {
			// The pinned NFC normalizer may append a normalized chunk
			// per input byte. Include old/new backing and string copy.
			if int64(len(path)) > math.MaxInt64/(4*norm.MaxTransformChunkSize) {
				return math.MaxInt64
			}
			width := int64(len(path)) * norm.MaxTransformChunkSize
			for range 4 {
				bytes = v3Add(bytes, v3Alloc(width))
			}
			break
		}
	}
	return bytes
}
