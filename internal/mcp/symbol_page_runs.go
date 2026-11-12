package mcp

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// A sequence has at most one immutable sorted run per binary level. Compaction
// streams two runs; neither the index nor the corpus is loaded into memory.
// Fixed-width disk index slots allow keyset and point reads without loading
// candidate or replay history. Empty queue values are emitted tombstones.
const symbolRunMagic = "GXSYMB02"

type symbolPageDisk struct {
	path                 string
	levels               [64]string
	total, pending, head int
}
type symbolRunState struct {
	Levels  [64]string `json:"levels"`
	Total   int        `json:"total"`
	Pending int        `json:"pending"`
	Head    int        `json:"head"`
}
type symbolRunRecord struct {
	key     string
	payload []byte
}
type symbolRun struct {
	file                *os.File
	reader              io.ReaderAt
	count, size         int64
	index               int64
	key                 string
	start, payload, end int64
}

func openSymbolPageDisk(path string) (*symbolPageDisk, error) {
	s := &symbolPageDisk{path: path}
	f, err := os.Open(filepath.Join(path, "CURRENT"))
	if errors.Is(err, os.ErrNotExist) {
		dir, openErr := os.Open(path)
		if openErr != nil {
			return nil, openErr
		}
		defer dir.Close()
		for {
			entries, readErr := dir.ReadDir(64)
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), "run-") {
					return nil, fmt.Errorf("symbol-page spool CURRENT missing with existing runs")
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				return nil, readErr
			}
		}
		// Verify the private directory, even when the first batch is empty.
		probe, createErr := os.CreateTemp(path, ".open-")
		if createErr != nil {
			return nil, createErr
		}
		closeErr := probe.Close()
		_ = os.Remove(probe.Name())
		return s, closeErr
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var state symbolRunState
	decoder := json.NewDecoder(io.LimitReader(f, 16<<10))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&state); err != nil {
		return nil, err
	}
	var extra any
	if err = decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("invalid symbol-page spool state: %v", err)
	}
	for _, name := range state.Levels {
		if name == "" {
			continue
		}
		if filepath.Base(name) != name {
			return nil, fmt.Errorf("invalid symbol-page run name %q", name)
		}
		run, openErr := openSymbolRun(filepath.Join(path, name))
		if openErr != nil {
			return nil, openErr
		}
		if err = run.file.Close(); err != nil {
			return nil, err
		}
	}
	if state.Total < 0 || state.Pending < 0 || state.Pending > state.Total || state.Head < 0 || state.Head > state.Total {
		return nil, fmt.Errorf("invalid symbol-page counts")
	}
	s.levels, s.total, s.pending, s.head = state.Levels, state.Total, state.Pending, state.Head
	return s, nil
}
func openSymbolRun(path string) (*symbolRun, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	r := &symbolRun{file: f, reader: f, index: -1}
	fail := func(err error) (*symbolRun, error) { _ = f.Close(); return nil, err }
	st, err := f.Stat()
	if err != nil {
		return fail(err)
	}
	r.size = st.Size()
	var header [16]byte
	if _, err = io.ReadFull(f, header[:]); err != nil {
		return fail(err)
	}
	count := binary.BigEndian.Uint64(header[8:])
	if string(header[:8]) != symbolRunMagic || r.size < 16 || count > uint64((r.size-16)/16) {
		return fail(fmt.Errorf("invalid symbol-page run header"))
	}
	r.count = int64(count)
	return r, nil
}
func (r *symbolRun) at(index int64) error {
	r.index = index
	r.key = ""
	if index >= r.count {
		return nil
	}
	// One index read supplies this record's metadata size and the next offset.
	var slots [32]byte
	size := 16
	if index+1 < r.count {
		size = 32
	}
	if _, err := r.reader.ReadAt(slots[:size], 16+16*index); err != nil {
		return err
	}
	r.start = int64(binary.BigEndian.Uint64(slots[:8]))
	metadataSize := int64(binary.BigEndian.Uint64(slots[8:16]))
	r.end = r.size
	if size == 32 {
		r.end = int64(binary.BigEndian.Uint64(slots[16:24]))
	}
	if r.start < 16+16*r.count || r.end < r.start || r.end > r.size {
		return fmt.Errorf("invalid symbol-page run offset")
	}
	if metadataSize < 4 || metadataSize > r.end-r.start {
		return fmt.Errorf("invalid symbol-page run key length")
	}
	// Payloads stay on disk. Read both length prefixes and keys in one pread.
	metadata := make([]byte, int(metadataSize))
	if _, err := r.reader.ReadAt(metadata, r.start); err != nil {
		return err
	}
	keySize := int64(binary.BigEndian.Uint32(metadata[:4]))
	if keySize > int64(len(metadata))-4 {
		return fmt.Errorf("invalid symbol-page run key length")
	}
	if keySize != int64(len(metadata))-4 {
		return fmt.Errorf("invalid symbol-page run key length")
	}
	r.key = string(metadata[4 : 4+keySize])
	r.payload = r.start + metadataSize
	return nil
}
func (r *symbolRun) seek(key string) error {
	lo, hi := int64(0), r.count
	for lo < hi {
		mid := lo + (hi-lo)/2
		if err := r.at(mid); err != nil {
			return err
		}
		if r.key < key {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return r.at(lo)
}

// advance keeps dense probes at their current cursor and skips sparse gaps
// with exponential probes followed by a binary search inside the bracket.
func (r *symbolRun) advance(ctx context.Context, key string) error {
	if r.index >= r.count || r.key >= key {
		return nil
	}
	lo, hi := r.index+1, r.index+1
	for step := int64(1); hi < r.count; step *= 2 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.at(hi); err != nil {
			return err
		}
		if r.key >= key {
			break
		}
		lo, hi = hi+1, min(hi+step, r.count)
	}
	for lo < hi {
		if err := ctx.Err(); err != nil {
			return err
		}
		mid := lo + (hi-lo)/2
		if err := r.at(mid); err != nil {
			return err
		}
		if r.key < key {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return r.at(lo)
}
func (r *symbolRun) bytes() ([]byte, error) {
	b := make([]byte, int(r.end-r.payload))
	_, err := r.reader.ReadAt(b, r.payload)
	return b, err
}

// writeSymbolRun reserves only disk index space. The emitter writes one record
// at a time, including during compaction, so working memory is independent of
// the number of staged files.
func writeSymbolRun(dir string, capacity int64, emit func(func(io.Reader, int64, int64) error) error) (string, error) {
	f, err := os.CreateTemp(dir, "run-")
	if err != nil {
		return "", err
	}
	ok := false
	defer func() {
		_ = f.Close()
		if !ok {
			_ = os.Remove(f.Name())
		}
	}()
	if _, err = f.Seek(16+capacity*16, io.SeekStart); err != nil {
		return "", err
	}
	count := int64(0)
	put := func(reader io.Reader, size, metadataSize int64) error {
		offset, seekErr := f.Seek(0, io.SeekCurrent)
		if seekErr != nil {
			return seekErr
		}
		var slot [16]byte
		binary.BigEndian.PutUint64(slot[:8], uint64(offset))
		binary.BigEndian.PutUint64(slot[8:], uint64(metadataSize))
		if _, writeErr := f.WriteAt(slot[:], 16+count*16); writeErr != nil {
			return writeErr
		}
		if _, copyErr := io.CopyN(f, reader, size); copyErr != nil {
			return copyErr
		}
		count++
		return nil
	}
	if err = emit(put); err != nil {
		return "", err
	}
	var header [16]byte
	copy(header[:8], symbolRunMagic)
	binary.BigEndian.PutUint64(header[8:], uint64(count))
	if _, err = f.WriteAt(header[:], 0); err != nil {
		return "", err
	}
	if err = f.Close(); err != nil {
		return "", err
	}
	ok = true
	return filepath.Base(f.Name()), nil
}
func (s *symbolPageDisk) mergeRuns(ctx context.Context, older, newer string) (string, error) {
	// Only the oldest level has no earlier value that a tombstone must hide.
	oldest := ""
	for _, name := range s.levels {
		if name != "" {
			oldest = name
		}
	}
	dir := s.path
	a, err := openSymbolRun(filepath.Join(dir, older))
	if err != nil {
		return "", err
	}
	defer a.file.Close()
	b, err := openSymbolRun(filepath.Join(dir, newer))
	if err != nil {
		return "", err
	}
	defer b.file.Close()
	if err = a.at(0); err != nil {
		return "", err
	}
	if err = b.at(0); err != nil {
		return "", err
	}
	return writeSymbolRun(dir, a.count+b.count, func(put func(io.Reader, int64, int64) error) error {
		for a.index < a.count || b.index < b.count {
			if err := ctx.Err(); err != nil {
				return err
			}
			selected := a
			if a.index >= a.count || (b.index < b.count && b.key <= a.key) {
				selected = b
			}
			duplicate := a.index < a.count && b.index < b.count && a.key == b.key
			if older != oldest || selected.end != selected.payload {
				if err := put(io.NewSectionReader(selected.file, selected.start, selected.end-selected.start), selected.end-selected.start, selected.payload-selected.start); err != nil {
					return err
				}
			}
			if duplicate {
				if err := a.at(a.index + 1); err != nil {
					return err
				}
			}
			if err := selected.at(selected.index + 1); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *symbolPageDisk) appendRun(ctx context.Context, records []symbolRunRecord, total, pending, head int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(records) == 0 {
		return nil
	}
	// Only this call's new records are sorted, never the sequence history.
	sort.SliceStable(records, func(i, j int) bool { return records[i].key < records[j].key })
	name, err := writeSymbolRun(s.path, int64(len(records)), func(put func(io.Reader, int64, int64) error) error {
		for i, record := range records {
			if i+1 < len(records) && records[i+1].key == record.key {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			var header [4]byte
			binary.BigEndian.PutUint32(header[:], uint32(len(record.key)))
			// Stream each payload without copying the caller's page.
			reader := io.MultiReader(bytes.NewReader(header[:]), strings.NewReader(record.key), bytes.NewReader(record.payload))
			if err := put(reader, int64(4+len(record.key)+len(record.payload)), int64(4+len(record.key))); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	created := []string{name}
	committed := false
	defer func() {
		if !committed {
			for _, n := range created {
				_ = os.Remove(filepath.Join(s.path, n))
			}
		}
	}()
	levels := s.levels
	for level := 0; ; level++ {
		if level == len(levels) {
			return fmt.Errorf("symbol-page run levels exhausted")
		}
		if levels[level] == "" {
			levels[level] = name
			break
		}
		name, err = s.mergeRuns(ctx, levels[level], name)
		if err != nil {
			return err
		}
		created = append(created, name)
		levels[level] = ""
	}
	state, err := json.Marshal(symbolRunState{levels, total, pending, head})
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.path, ".current-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(state)
	closeErr := f.Close()
	if err = errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(s.path, "CURRENT")); err != nil {
		return err
	}
	old := append(s.levels[:0:0], s.levels[:]...)
	s.levels, s.total, s.pending, s.head = levels, total, pending, head
	committed = true
	keep := map[string]bool{}
	for _, n := range levels {
		keep[n] = true
	}
	for _, n := range append(old, created...) {
		if n != "" && !keep[n] {
			_ = os.Remove(filepath.Join(s.path, n))
		}
	}
	return nil
}

type symbolRunReaders []*symbolRun

func (runs symbolRunReaders) close() {
	for _, run := range runs {
		_ = run.file.Close()
	}
}
func (s *symbolPageDisk) readers(ctx context.Context) (symbolRunReaders, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var runs symbolRunReaders
	for _, name := range s.levels {
		if name == "" {
			continue
		}
		run, err := openSymbolRun(filepath.Join(s.path, name))
		if err != nil {
			runs.close()
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, nil
}
func (runs symbolRunReaders) walk(ctx context.Context, lower, upper string, visit func(*symbolRun) (bool, error)) error {
	for _, run := range runs {
		if err := run.seek(lower); err != nil {
			return err
		}
	}
	return runs.walkFrom(ctx, upper, visit)
}

type symbolRunRange struct{ lower, upper string }

// join merge-joins sorted, disjoint probe ranges with each run. Unlike walk,
// later probes advance their cursors instead of repeating a binary search.
func (runs symbolRunReaders) join(ctx context.Context, ranges []symbolRunRange, visit func(int, *symbolRun) (bool, error)) error {
	for i, probe := range ranges {
		for _, run := range runs {
			if i == 0 {
				if err := run.seek(probe.lower); err != nil {
					return err
				}
			} else if err := run.advance(ctx, probe.lower); err != nil {
				return err
			}
		}
		if err := runs.walkFrom(ctx, probe.upper, func(row *symbolRun) (bool, error) { return visit(i, row) }); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (runs symbolRunReaders) walkFrom(ctx context.Context, upper string, visit func(*symbolRun) (bool, error)) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var selected *symbolRun
		for _, run := range runs {
			if run.index < run.count && (selected == nil || run.key < selected.key) {
				selected = run
			}
		}
		if selected == nil || selected.key >= upper {
			return nil
		}
		key := selected.key
		stop, err := visit(selected)
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
		for _, run := range runs {
			if run.index < run.count && run.key == key {
				if err = run.at(run.index + 1); err != nil {
					return err
				}
			}
		}
	}
}
