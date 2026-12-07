package store_pebble

import (
	"bytes"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/objstorage/objstorageprovider"
	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/zeebo/blake3"
)

const goldBufferBytes = 64 << 20
const goldFileCap = 1024
const goldLevel = 6

type row struct{ key, value []byte }

func newTable(path string, opts sstable.WriterOptions) (*sstable.Writer, error) {
	file, err := vfs.Default.Create(path, vfs.WriteCategoryUnspecified)
	if err != nil {
		return nil, err
	}
	return sstable.NewWriter(objstorageprovider.NewFileWritable(file), opts), nil
}

func openGoldTable(ctx context.Context, path string, opts *pebble.Options) (*sstable.Reader, error) {
	f, err := vfs.Default.Open(path)
	if err != nil {
		return nil, err
	}
	readable, err := sstable.NewSimpleReadable(f)
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	table, err := sstable.NewReader(ctx, readable, opts.MakeReaderOptions())
	if err != nil {
		return nil, errors.Join(err, readable.Close())
	}
	return table, nil
}

// sortedRuns owns its private scratch SSTs. The caller removes their scratch
// directory on success or failure. Unchecked add transfers slices; addCopy
// clones borrowed rows. Checked add always owns a separately charged copy.
type sortedRuns struct {
	dir, name string
	options   *pebble.Options
	format    sstable.TableFormat
	limit     int
	rows      []row
	bytes     int
	paths     []string

	budget       *contractsSealBudget
	payloadBytes uint64
	pathBytes    uint64
	outputBytes  uint64
	widths       []sealedTableWidths
	trackWidths  bool
	outputWidths []sealedTableWidths
	sstStats     *ContractsSealSSTStats
}

func (s *sortedRuns) add(key, value []byte) error {
	if s.budget != nil {
		return s.addChecked(key, value)
	}
	size := len(key) + len(value) + sealRowSlotBytes
	if len(s.rows) != 0 && s.bytes+size > s.limit {
		if err := s.flush(); err != nil {
			return err
		}
	}
	s.rows = append(s.rows, row{key, value})
	s.bytes += size
	return nil
}

func (s *sortedRuns) addCopy(key, value []byte) error {
	if s.budget != nil {
		return s.addChecked(key, value)
	}
	return s.add(bytes.Clone(key), bytes.Clone(value))
}

// Check before either allocating a detached row or flushing an existing run.
// make/copy gives exact logical payload capacity regardless of the input cap.
func (s *sortedRuns) addChecked(key, value []byte) error {
	return s.addSized(len(key), len(value), func(r row) {
		copy(r.key, key)
		copy(r.value, value)
	})
}

func (s *sortedRuns) addSized(keyBytes, valueBytes int, fill func(row)) error {
	if err := s.budget.checkRow(keyBytes, valueBytes); err != nil {
		return err
	}
	size := keyBytes + valueBytes + sealRowSlotBytes
	if len(s.rows) != 0 && (size > s.limit-s.bytes || size > goldBufferBytes-s.bytes || len(s.rows) == sealTableRows) {
		if err := s.flush(); err != nil {
			return err
		}
		if s.sstStats != nil {
			s.sstStats.ThresholdRuns++
		}
		s.budget.sample("threshold-spill")
	}
	payload := uint64(keyBytes + valueBytes)
	if err := s.budget.reserve("sort row payload", payload); err != nil {
		return err
	}
	var slots uint64
	defer func() { s.budget.release(payload + slots) }()
	rows := s.rows
	if len(rows) == cap(rows) {
		next := min(sealTableRows, max(8, 2*cap(rows)))
		charge := uint64(next * sealRowSlotBytes)
		if err := s.budget.reserve("sort row slots", charge); err != nil {
			return err
		}
		slots = charge
		rows = make([]row, len(rows), next)
		copy(rows, s.rows)
	}
	r := row{key: make([]byte, keyBytes), value: make([]byte, valueBytes)}
	fill(r)
	if slots != 0 {
		slots = uint64(cap(s.rows) * sealRowSlotBytes)
	}
	s.rows = append(rows, r)
	s.payloadBytes += payload
	payload = 0
	s.bytes += size
	return nil
}

type sortedRunLimitError struct{ name string }

func (e *sortedRunLimitError) Error() string {
	return fmt.Sprintf("pebble %s exceeds %d sorted runs", e.name, goldFileCap)
}

func (s *sortedRuns) flush() error {
	if len(s.rows) == 0 {
		return nil
	}
	if len(s.paths) >= goldFileCap {
		return &sortedRunLimitError{name: s.name}
	}
	var inventory uint64
	if s.budget != nil {
		// Covers the path, both slots, and transient old/new slice capacity.
		inventory = uint64(len(s.dir) + len(s.name) + 256)
		if err := s.budget.reserve("sort run inventory", inventory); err != nil {
			return err
		}
		defer func() { s.budget.release(inventory) }()
	}
	path := filepath.Join(s.dir, fmt.Sprintf("%s-%04d.sst", s.name, len(s.paths)))
	if err := s.writeRun(path); err != nil {
		return err
	}
	s.paths = append(s.paths, path)
	s.pathBytes += inventory
	inventory = 0
	return nil
}

// release ends the checked sorter's ownership, including on refusal.
func (s *sortedRuns) release() {
	s.budget.release(s.payloadBytes + uint64(cap(s.rows)*sealRowSlotBytes) + s.pathBytes + s.outputBytes)
	s.rows, s.paths, s.widths = nil, nil, nil
	s.payloadBytes, s.pathBytes, s.outputBytes, s.bytes = 0, 0, 0, 0
}

// writeRun writes just one buffer. The owner tracks its path for a merge or
// reconstructs the name when runs already have disjoint ordered ranges.
func (s *sortedRuns) writeRun(path string) (err error) {
	slices.SortFunc(s.rows, func(a, b row) int { return bytes.Compare(a.key, b.key) })
	opts := s.options.MakeWriterOptions(goldLevel, s.format)
	var widths sealedTableWidths
	var charge sealWriterCharge
	if s.budget != nil {
		if s.format != sstable.TableFormatPebblev3 || (opts.Comparer != nil && opts.Comparer != pebble.DefaultComparer) {
			return invalid("unsupported Contracts scratch SST format or comparer")
		}
		opts.Compression = sstable.NoCompression
		opts.DisableValueBlocks = true
		charge = sealWriterCharge{budget: s.budget}
		next := charge
		widths.path = path
		var prev []byte
		for _, r := range s.rows {
			next = next.prospective(prev, r.key, r.value)
			prev = r.key
			widths.add(r.key, r.value)
		}
		if err := charge.reserve(next); err != nil {
			return err
		}
		defer charge.release()
	}
	w, err := newTable(path, opts)
	if err != nil {
		return err
	}
	if s.sstStats != nil {
		s.budget.writers++
		defer func() { s.budget.writers-- }()
	}
	defer func() {
		closeErr := w.Close()
		s.budget.sample(s.name + "-run-close")
		if s.sstStats != nil {
			if closeErr == nil {
				s.sstStats.addWriter(w, charge)
			}
		}
		runtime.KeepAlive(w)
		err = errors.Join(err, closeErr)
		if err == nil && s.budget != nil {
			s.widths = append(s.widths, widths)
			s.budget.release(s.payloadBytes)
			s.payloadBytes = 0
		}
	}()
	var last []byte
	for _, row := range s.rows {
		if bytes.Equal(last, row.key) {
			return invalid("duplicate canonical key in sorted run")
		}
		if err := w.Set(row.key, row.value); err != nil {
			return err
		}
		last = row.key
	}
	clear(s.rows)
	s.rows = s.rows[:0]
	s.bytes = 0
	return nil
}

type runCursor struct {
	iter sstable.Iterator
	row  row
}

type runQueue []*runCursor

func (q runQueue) Len() int           { return len(q) }
func (q runQueue) Less(i, j int) bool { return bytes.Compare(q[i].row.key, q[j].row.key) < 0 }
func (q runQueue) Swap(i, j int)      { q[i], q[j] = q[j], q[i] }
func (q *runQueue) Push(v any)        { *q = append(*q, v.(*runCursor)) }
func (q *runQueue) Pop() any {
	last := len(*q) - 1
	v := (*q)[last]
	(*q)[last] = nil
	*q = (*q)[:last]
	return v
}

func (s *sortedRuns) sealReaderCharge(ctx context.Context) (uint64, error) {
	if len(s.paths) != len(s.widths) {
		return 0, invalid("Contracts run widths do not match paths")
	}
	var readers, transition, keyCopy uint64
	for i, path := range s.paths {
		width := s.widths[i]
		live, moving, err := sealReaderBytes(ctx, path, width, s.options, s.budget, nil)
		if err != nil {
			return 0, err
		}
		readers += live
		transition = max(transition, moving)
		keyCopy = max(keyCopy, 2*sealSliceCapacity(uint64(width.keyBytes)))
	}
	return readers + transition + keyCopy + 2*sealSliceCapacity(uint64(len(s.paths)*8)), nil
}

func (s *sortedRuns) merge(ctx context.Context, visit func(row) error) (err error) {
	if s.budget != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := s.flush(); err != nil {
		return err
	}
	if s.budget != nil {
		required, err := s.sealReaderCharge(ctx)
		if err != nil {
			return err
		}
		if err := s.budget.reserve("run readers", required); err != nil {
			return err
		}
		defer s.budget.release(required)
		s.budget.sample(s.name + "-merge")
	}
	var q runQueue
	for _, path := range s.paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		table, openErr := openGoldTable(ctx, path, s.options)
		if openErr != nil {
			return openErr
		}
		defer func() { err = errors.Join(err, table.Close()) }()
		i, iterErr := table.NewIter(sstable.NoTransforms, nil, nil, sstable.TableBlobContext{})
		if iterErr != nil {
			return iterErr
		}
		if stop := s.budget.trackIterator(); stop != nil {
			defer stop()
		}
		defer func() { err = errors.Join(err, i.Close()) }()
		if kv := i.First(); kv != nil {
			value, _, err := kv.Value(nil)
			if err != nil {
				return err
			}
			heap.Push(&q, &runCursor{iter: i, row: row{kv.K.UserKey, value}})
		} else if err := i.Error(); err != nil {
			return err
		}
	}
	s.budget.sample(s.name + "-readers-live")
	// All run iterators remain open. Sample one move per live base-reader
	// and diff-writer multiplicity, not every row in a large merge.
	var transition [3][2]bool
	var last []byte
	for q.Len() > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		c := heap.Pop(&q).(*runCursor)
		if bytes.Equal(last, c.row.key) {
			return invalid("duplicate canonical key across sorted runs")
		}
		if err := visit(c.row); err != nil {
			return err
		}
		last = append(last[:0], c.row.key...)
		kv := c.iter.Next()
		if s.sstStats != nil {
			i, w := s.budget.iters-uint64(len(s.paths)), s.budget.writers
			if i < uint64(len(transition)) && w < uint64(len(transition[0])) && !transition[i][w] {
				transition[i][w] = true
				s.budget.sample(s.name + "-transition")
			}
		}
		if kv != nil {
			value, _, err := kv.Value(nil)
			if err != nil {
				return err
			}
			c.row = row{kv.K.UserKey, value}
			heap.Push(&q, c)
		} else if err := c.iter.Error(); err != nil {
			return err
		}
	}
	return nil
}

// publishGold is the b1 private full-result writer. The staged path uses the
// same merge to hand sealed tables to the process that owns the live head.
func publishGold(ctx context.Context, db *pebble.DB, rows *sortedRuns, seal *goldSeal) (err error) {
	base := db.NewSnapshot()
	defer func() { err = errors.Join(err, base.Close()) }()
	paths, err := writeGoldTables(ctx, base, rows, goldFileCap, seal.visit, seal.finish)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return ctx.Err()
	}
	return db.Ingest(ctx, paths)
}

// writeGoldTables streams an exact difference. With no base, it emits sets
// only. Visit and finish validate the final logical stream, not the delta.
func writeGoldTables(
	ctx context.Context, base pebble.Reader, rows *sortedRuns, maxTables int,
	visit func(row) error, finish func(context.Context) error,
) ([]string, error) {
	var old goldBaseCursor
	if base != nil {
		it, err := base.NewIterWithContext(ctx, nil)
		if err != nil {
			return nil, err
		}
		old = it
	}
	return writeGoldDiff(ctx, old, rows, maxTables, visit, finish)
}

// goldBaseCursor covers a private Pebble snapshot or ordered, retained SSTs.
// Key and value are borrowed until the next move. The diff owns the cursor.
type goldBaseCursor interface {
	First() bool
	Next() bool
	Key() []byte
	ValueAndErr() ([]byte, error)
	Error() error
	Close() error
}

func writeGoldDiff(
	ctx context.Context, old goldBaseCursor, rows *sortedRuns, maxTables int,
	visit func(row) error, finish func(context.Context) error,
) ([]string, error) {
	return writeCheckedGoldDiff(ctx, old, rows, maxTables, visit, finish, nil)
}

func writeCheckedGoldDiff(
	ctx context.Context, old goldBaseCursor, rows *sortedRuns, maxTables int,
	visit func(row) error, finish func(context.Context) error, change func(row) error,
) (paths []string, err error) {
	var w *sstable.Writer
	var widths sealedTableWidths
	var outputPath string
	var diffStats *ContractsSealSSTStats
	if rows.sstStats != nil {
		diffStats = &rows.budget.receipt.Diff
	}
	charge := sealWriterCharge{budget: rows.budget, compressed: true}
	var diffPrev []byte
	closeTable := func() error {
		if w == nil {
			return nil
		}
		old := w
		w = nil // Do not close again if an observer panics after Close.
		if rows.budget != nil {
			defer func() {
				diffPrev = nil
				charge.release()
			}()
		}
		if diffStats != nil {
			defer func() { rows.budget.writers-- }()
		}
		err := old.Close()
		rows.budget.sample("contracts-diff-close")
		if diffStats != nil && err == nil {
			diffStats.addWriter(old, charge)
		}
		runtime.KeepAlive(old)
		if rows.trackWidths && err == nil {
			widths.info, _ = os.Lstat(outputPath) // Missing provenance refuses only in Contracts.
			rows.outputWidths = append(rows.outputWidths, widths)
		}
		return err
	}
	defer func() { err = errors.Join(err, closeTable()) }()
	live := false
	checkOldPosition := func(ok bool) error {
		for ok && bytes.Equal(old.Key(), publicationWitnessKey) {
			ok = old.Next()
		}
		live = ok
		if !live {
			// A failed read is not EOF: the remaining rows are not additions.
			return old.Error()
		}
		return nil
	}
	if old != nil {
		defer func() { err = errors.Join(err, old.Close()) }()
		if err := checkOldPosition(old.First()); err != nil {
			return nil, err
		}
	}
	write := func(key, value []byte, remove bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if change != nil {
			if remove {
				var err error
				value, err = old.ValueAndErr()
				if err != nil {
					return err
				}
			}
			if err := change(row{key, value}); err != nil {
				return err
			}
		}
		if remove {
			value = nil // DELETE has no value in the output table.
		}
		rotate := w == nil || w.Raw().EstimatedSize() >= goldBufferBytes
		var next sealWriterCharge
		if rows.budget != nil {
			next = charge.prospective(diffPrev, key, value)
			rawLimit, rowLimit := uint64(goldBufferBytes), uint64(sealTableRows)
			if rows.budget.tableBytes != 0 {
				rawLimit = min(rawLimit, rows.budget.tableBytes)
			}
			if rows.budget.tableRows != 0 {
				rowLimit = min(rowLimit, rows.budget.tableRows)
			}
			rotate = rotate || next.raw > rawLimit || next.rows > rowLimit
		}
		if rotate {
			if err := closeTable(); err != nil {
				return err
			}
			if len(paths) >= maxTables {
				return fmt.Errorf("%w: at most %d data tables", ErrStageTableLimit, maxTables)
			}
			opts := rows.options.MakeWriterOptions(goldLevel, rows.format)
			var inventory uint64
			if rows.budget != nil {
				if rows.format != sstable.TableFormatPebblev3 || (opts.Comparer != nil && opts.Comparer != pebble.DefaultComparer) {
					return invalid("unsupported Contracts diff SST format or comparer")
				}
				inventory = uint64(len(rows.dir) + 256)
				if err := rows.budget.reserve("Contracts output path", inventory); err != nil {
					return err
				}
				defer func() { rows.budget.release(inventory) }()
				if err := charge.reserve(charge.prospective(nil, key, value)); err != nil {
					return err
				}
			}
			path := filepath.Join(rows.dir, fmt.Sprintf("gold-%04d.sst", len(paths)))
			w, err = newTable(path, opts)
			if err != nil {
				if rows.budget != nil {
					charge.release()
				}
				return err
			}
			if diffStats != nil {
				rows.budget.writers++
			}
			paths = append(paths, path)
			rows.outputBytes += inventory
			inventory = 0
			if rows.trackWidths {
				outputPath = path
				widths = sealedTableWidths{path: filepath.Base(path)}
			}
		} else if rows.budget != nil {
			if err := charge.reserve(next); err != nil {
				return err
			}
		}
		if rows.budget != nil {
			diffPrev = append(diffPrev[:0], key...)
		}
		if rows.trackWidths {
			widths.add(key, value)
		}
		if remove {
			return w.Delete(key)
		}
		return w.Set(key, value)
	}
	if err := rows.merge(ctx, func(r row) error {
		if err := visit(r); err != nil {
			return err
		}
		for live && bytes.Compare(old.Key(), r.key) < 0 {
			if err := write(old.Key(), nil, true); err != nil {
				return err
			}
			if err := checkOldPosition(old.Next()); err != nil {
				return err
			}
		}
		if live && bytes.Equal(old.Key(), r.key) {
			value, err := old.ValueAndErr()
			if err != nil {
				return err
			}
			if !bytes.Equal(value, r.value) {
				if err := write(r.key, r.value, false); err != nil {
					return err
				}
			}
			return checkOldPosition(old.Next())
		}
		return write(r.key, r.value, false)
	}); err != nil {
		return nil, err
	}
	for live {
		if err := write(old.Key(), nil, true); err != nil {
			return nil, err
		}
		if err := checkOldPosition(old.Next()); err != nil {
			return nil, err
		}
	}
	if err := closeTable(); err != nil {
		return nil, err
	}
	if err := finish(ctx); err != nil {
		return nil, err
	}
	return paths, nil
}

// goldWitness records one digest per family in a complete ordered stream.
type goldWitness struct {
	digest   *blake3.Hasher
	families []FamilyWitness
	current  FamilyWitness
}

func (w *goldWitness) add(r row) {
	if r.key[0] != w.current.Family {
		w.flush()
		w.current = FamilyWitness{Family: r.key[0]}
		w.digest.Reset()
	}
	w.current.Count++
	writeWitnessRow(w.digest, r.key, r.value)
}

func (w *goldWitness) flush() {
	if w.current.Count != 0 {
		w.current.Digest = HeadDigest(w.digest.Sum(nil))
		w.families = append(w.families, w.current)
		w.current = FamilyWitness{}
	}
}
