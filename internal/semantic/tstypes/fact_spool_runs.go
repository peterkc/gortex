package tstypes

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

// A pass has at most one immutable sorted run per binary level. Compaction
// streams two runs; neither the index nor the corpus is loaded into memory.
// Each fixed-width index slot points to a key, prefix and opaque class payload.
const factRunMagic = "GXFACT01"
const factRunKeyBytes = 1 << 20

type factSpool struct {
	path     string
	levels   [64]string
	sequence uint64
	closed   bool
}
type factRunState struct {
	Levels   [64]string `json:"levels"`
	Sequence uint64     `json:"sequence"`
}
type factRunRecord struct {
	key, repo string
	payload   []byte
}
type factRun struct {
	file                *os.File
	count, size         int64
	index               int64
	key, repo           string
	start, payload, end int64
}

func newFactSpool() (*factSpool, error) {
	path, err := os.MkdirTemp("", "gortex-tstypes-facts-")
	if err != nil {
		return nil, err
	}
	s, err := openFactSpool(path)
	if err != nil {
		_ = os.RemoveAll(path)
	}
	return s, err
}
func openFactSpool(path string) (*factSpool, error) {
	s := &factSpool{path: path}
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
					return nil, fmt.Errorf("fact spool CURRENT missing with existing runs")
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
	var state factRunState
	decoder := json.NewDecoder(io.LimitReader(f, 16<<10))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&state); err != nil {
		return nil, err
	}
	var extra any
	if err = decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("invalid fact spool state: %v", err)
	}
	for _, name := range state.Levels {
		if name == "" {
			continue
		}
		if filepath.Base(name) != name {
			return nil, fmt.Errorf("invalid fact run name %q", name)
		}
		run, openErr := openFactRun(filepath.Join(path, name))
		if openErr != nil {
			return nil, openErr
		}
		if err = run.file.Close(); err != nil {
			return nil, err
		}
	}
	s.levels, s.sequence = state.Levels, state.Sequence
	return s, nil
}
func (s *factSpool) close() {
	if s == nil {
		return
	}
	s.closed = true
	_ = os.RemoveAll(s.path)
}
func openFactRun(path string) (*factRun, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	r := &factRun{file: f, index: -1}
	fail := func(err error) (*factRun, error) { _ = f.Close(); return nil, err }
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
	if string(header[:8]) != factRunMagic || r.size < 16 || count > uint64((r.size-16)/8) {
		return fail(fmt.Errorf("invalid fact run header"))
	}
	r.count = int64(count)
	return r, nil
}
func (r *factRun) at(index int64) error {
	r.index = index
	r.key = ""
	if index >= r.count {
		return nil
	}
	var slot [8]byte
	if _, err := r.file.ReadAt(slot[:], 16+8*index); err != nil {
		return err
	}
	r.start = int64(binary.BigEndian.Uint64(slot[:]))
	r.end = r.size
	if index+1 < r.count {
		if _, err := r.file.ReadAt(slot[:], 16+8*(index+1)); err != nil {
			return err
		}
		r.end = int64(binary.BigEndian.Uint64(slot[:]))
	}
	if r.start < 16+8*r.count || r.end < r.start+8 || r.end > r.size {
		return fmt.Errorf("invalid fact run offset")
	}
	reader := io.NewSectionReader(r.file, r.start, r.end-r.start)
	readText := func() (string, error) {
		var size uint32
		if err := binary.Read(reader, binary.BigEndian, &size); err != nil {
			return "", err
		}
		if size > factRunKeyBytes || int64(size) > reader.Size()-readerOffset(reader) {
			return "", fmt.Errorf("invalid fact run key length")
		}
		b := make([]byte, int(size))
		_, err := io.ReadFull(reader, b)
		return string(b), err
	}
	var err error
	if r.key, err = readText(); err != nil {
		return err
	}
	if r.repo, err = readText(); err != nil {
		return err
	}
	r.payload = r.start + readerOffset(reader)
	return nil
}
func readerOffset(r *io.SectionReader) int64 { n, _ := r.Seek(0, io.SeekCurrent); return n }
func (r *factRun) seek(key string) error {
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
func (r *factRun) bytes() ([]byte, error) {
	b := make([]byte, int(r.end-r.payload))
	_, err := r.file.ReadAt(b, r.payload)
	return b, err
}

// writeFactRun reserves only disk index space. The emitter writes one record
// at a time, including during compaction, so working memory is independent of
// the number of staged files.
func writeFactRun(dir string, capacity int64, emit func(func(io.Reader, int64) error) error) (string, error) {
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
	if _, err = f.Seek(16+capacity*8, io.SeekStart); err != nil {
		return "", err
	}
	count := int64(0)
	put := func(reader io.Reader, size int64) error {
		offset, seekErr := f.Seek(0, io.SeekCurrent)
		if seekErr != nil {
			return seekErr
		}
		var slot [8]byte
		binary.BigEndian.PutUint64(slot[:], uint64(offset))
		if _, writeErr := f.WriteAt(slot[:], 16+count*8); writeErr != nil {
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
	copy(header[:8], factRunMagic)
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
func mergeFactRuns(dir, older, newer string) (string, error) {
	a, err := openFactRun(filepath.Join(dir, older))
	if err != nil {
		return "", err
	}
	defer a.file.Close()
	b, err := openFactRun(filepath.Join(dir, newer))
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
	return writeFactRun(dir, a.count+b.count, func(put func(io.Reader, int64) error) error {
		for a.index < a.count || b.index < b.count {
			selected := a
			if a.index >= a.count || (b.index < b.count && b.key <= a.key) {
				selected = b
			}
			duplicate := a.index < a.count && b.index < b.count && a.key == b.key
			if err := put(io.NewSectionReader(selected.file, selected.start, selected.end-selected.start), selected.end-selected.start); err != nil {
				return err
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
func (s *factSpool) appendRun(records []factRunRecord, sequence uint64) error {
	if s.closed {
		return os.ErrClosed
	}
	if len(records) == 0 {
		return nil
	}
	// The caller's page owns these buffers. Only this local slice is sorted.
	sort.SliceStable(records, func(i, j int) bool { return records[i].key < records[j].key })
	name, err := writeFactRun(s.path, int64(len(records)), func(put func(io.Reader, int64) error) error {
		for i, record := range records {
			if i+1 < len(records) && records[i+1].key == record.key {
				continue
			}
			if len(record.key) > factRunKeyBytes || len(record.repo) > factRunKeyBytes {
				return fmt.Errorf("fact run key too large")
			}
			var header [4]byte
			binary.BigEndian.PutUint32(header[:], uint32(len(record.key)))
			// MultiReader streams payloads without copying a whole writer page.
			var repoHeader [4]byte
			binary.BigEndian.PutUint32(repoHeader[:], uint32(len(record.repo)))
			reader := io.MultiReader(bytes.NewReader(header[:]), strings.NewReader(record.key), bytes.NewReader(repoHeader[:]), strings.NewReader(record.repo), bytes.NewReader(record.payload))
			if err := put(reader, int64(8+len(record.key)+len(record.repo)+len(record.payload))); err != nil {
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
			return fmt.Errorf("fact run levels exhausted")
		}
		if levels[level] == "" {
			levels[level] = name
			break
		}
		name, err = mergeFactRuns(s.path, levels[level], name)
		if err != nil {
			return err
		}
		created = append(created, name)
		levels[level] = ""
	}
	state, err := json.Marshal(factRunState{levels, sequence})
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
	if err = os.Rename(f.Name(), filepath.Join(s.path, "CURRENT")); err != nil {
		return err
	}
	old := append(s.levels[:0:0], s.levels[:]...)
	s.levels, s.sequence = levels, sequence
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

type factRunReaders []*factRun

func (runs factRunReaders) close() {
	for _, run := range runs {
		_ = run.file.Close()
	}
}
func (s *factSpool) readers(ctx context.Context) (factRunReaders, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.closed {
		return nil, os.ErrClosed
	}
	var runs factRunReaders
	for _, name := range s.levels {
		if name == "" {
			continue
		}
		run, err := openFactRun(filepath.Join(s.path, name))
		if err != nil {
			runs.close()
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, nil
}
func (s *factSpool) walk(ctx context.Context, lower, upper string, visit func(*factRun) (bool, error)) error {
	runs, err := s.readers(ctx)
	if err != nil {
		return err
	}
	defer runs.close()
	return runs.walk(ctx, lower, upper, visit)
}
func (runs factRunReaders) walk(ctx context.Context, lower, upper string, visit func(*factRun) (bool, error)) error {
	for _, run := range runs {
		if err := run.seek(lower); err != nil {
			return err
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var selected *factRun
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
