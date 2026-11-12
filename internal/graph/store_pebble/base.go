package store_pebble

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

// store selects one physical generation. Derived handles borrow its state and
// never own teardown. Pebble's native directory lock excludes another writer.
type store struct {
	*baseCore
	borrowed bool

	contractSource *contractPublicationSource

	analysisScoped bool
	analysisCtx    context.Context
}

type baseCore struct {
	identity   *storeIdentity
	generation *generationIdentity
	catalog    *catalog
	path       string

	mu        sync.Mutex
	readers   sync.WaitGroup
	closeOnce sync.Once
	resolve   sync.Mutex
	db        *pebble.DB
	closed    bool
	failureMu sync.Mutex
	failure   error
	closeErr  error
	admit     func() error
	failWrite func(error) error

	receipts mutationReceipts // guarded by mu

	fullBase       bool // owned full-base builds cannot mutate the primary corpus
	contractWrites contractReceiptWriteSequence

	writeOptions *pebble.WriteOptions // nil keeps Pebble's synchronous default
}

var _ graph.Store = (*store)(nil)
var _ graph.Reader = (*store)(nil)

func openBase(path string) (*store, error) {
	db, err := pebble.Open(path, &pebble.Options{})
	if err != nil {
		return nil, err
	}
	r := baseRows{db}
	raw, err := r.get([]byte{'V'})
	if err == nil && raw == nil {
		empty := true
		err = r.scan(nil, func(_, _ []byte) (bool, error) { empty = false; return false, nil })
		if err == nil && !empty {
			err = invalid("base has no format revision")
		}
		if err == nil {
			err = db.Set([]byte{'V'}, localBytes(baseRevision), pebble.Sync)
		}
	} else if err == nil {
		revision, e := parseLocal(raw)
		err = e
		if err == nil && revision != baseRevision {
			err = invalid(fmt.Sprintf("unsupported base revision %d", revision))
		}
	}
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return &store{baseCore: newBaseCore(db, path)}, nil
}
func (s *store) Err() error { s.failureMu.Lock(); defer s.failureMu.Unlock(); return s.failure }
func (s *store) retain(err error) error {
	if err == nil {
		return nil
	}
	var wrapped *storage.StorageError
	if !errors.As(err, &wrapped) {
		err = &storage.StorageError{Err: err}
	}
	s.failureMu.Lock()
	if s.failure == nil {
		s.failure = err
	}
	s.failureMu.Unlock()
	return err
}
func (s *store) must(err error) {
	if err != nil {
		panic(s.retain(err))
	}
}
func (s *store) Close() error {
	if s.borrowed {
		return nil
	}
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.readers.Wait()
		s.closeErr = errors.Join(s.Err(), s.db.Close())
	})
	return s.closeErr
}
func (s *store) read(visit func(baseRows) error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.must(pebble.ErrClosed)
		return
	}
	snapshot := s.db.NewSnapshot()
	s.readers.Add(1)
	s.mu.Unlock()
	// A yield may read or write the store. The snapshot, not a held lock,
	// keeps this read coherent; Close waits for all borrowed snapshots.
	defer s.readers.Done()
	defer func() { s.must(snapshot.Close()) }()
	s.must(visit(baseRows{snapshot}))
}
func (s *store) write(visit func(*baseWrite) error) error {
	s.identity.waitingWrites.Add(1)
	s.identity.writeMu.Lock()
	s.identity.waitingWrites.Add(-1)
	defer s.identity.writeMu.Unlock()
	return s.writeLocked(visit)
}

// writeLocked requires the shared physical owner write gate.
func (s *store) writeLocked(visit func(*baseWrite) error) (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.admit != nil {
		if err = s.admit(); err != nil {
			return err
		}
	}
	if s.closed {
		return s.retain(pebble.ErrClosed)
	}
	if err = s.Err(); err != nil {
		return err
	}
	s.identity.transactions.Add(1)
	b := s.db.NewIndexedBatch()
	w := &baseWrite{baseRows: baseRows{b}, b: b, publishedInputs: s.identity.publishedInputs.Load()}
	committed := false
	defer func() {
		closeErr := b.Close()
		if w.finishWrite != nil {
			w.finishWrite(committed)
		}
		var rejection *rejectedWrite
		if errors.As(err, &rejection) && closeErr == nil {
			err = rejection.error
			return
		}
		err = errors.Join(err, closeErr)
		if err != nil && s.failWrite != nil {
			err = errors.Join(err, s.failWrite(err))
		}
		err = s.retain(err)
		s.noteNativeWriteFailure(err)
	}()
	if len(s.receipts.active) != 0 {
		w.receipt = &receiptDelta{receipt: graph.MutationReceipt{Complete: true}, beforeNodes: make(map[string]*graph.Node)}
	}
	if err = visit(w); err != nil {
		return err
	}
	if err = w.finishReceiptNodes(); err != nil {
		return err
	}
	graphChanged, err := graphRowsChanged(baseRows{s.db}, w)
	if err != nil {
		return err
	}
	if graphChanged {
		if err = s.invalidateAnalysis(); err != nil {
			return err
		}
	}
	if w.beforeCommit != nil {
		if err = w.beforeCommit(); err != nil {
			return err
		}
	}
	if err = b.Commit(s.writeOptions); err != nil {
		return err
	}
	committed = true
	if graphChanged {
		s.generation.graphRevision.Add(1)
	}
	if b.Count() != 0 {
		s.generation.revision.Add(1)
		s.identity.revision.Add(1)
	}
	s.mergeReceipt(w.receipt)
	s.noteBulkCommit(w)
	return nil
}
func (s *store) ResolveMutex() *sync.Mutex { return &s.resolve }

type baseRows struct{ r pebble.Reader }

func (r baseRows) get(key []byte) ([]byte, error) {
	raw, closer, err := r.r.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	copied := bytes.Clone(raw)
	return copied, closer.Close()
}
func prefixEnd(prefix []byte) []byte {
	end := bytes.Clone(prefix)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] != 255 {
			end[i]++
			return end[:i+1]
		}
	}
	return nil
}
func (r baseRows) scan(prefix []byte, visit func([]byte, []byte) (bool, error)) error {
	return r.scanRange(prefix, prefixEnd(prefix), visit)
}
func (r baseRows) scanRange(lower, upper []byte, visit func([]byte, []byte) (bool, error)) (err error) {
	it, err := r.r.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	for ok := it.First(); ok; ok = it.Next() {
		more, e := visit(it.Key(), it.Value())
		if e != nil {
			return e
		}
		if !more {
			return nil
		}
	}
	return it.Error()
}
func (r baseRows) local(key []byte) (uint64, error) {
	raw, err := r.get(key)
	if err != nil || raw == nil {
		return 0, err
	}
	return parseLocal(raw)
}
func (r baseRows) dictID(text string) (uint64, error) { return r.local(append([]byte{'D'}, text...)) }
func (r baseRows) text(id uint64) (string, error) {
	raw, err := r.get(numberKey('d', id))
	if err != nil {
		return "", err
	}
	if raw == nil {
		return "", invalid("missing dictionary value")
	}
	return string(raw), nil
}
func (r baseRows) node(local uint64) (*graph.Node, error) {
	raw, err := r.get(numberKey('N', local))
	if err != nil || raw == nil {
		return nil, err
	}
	node, err := decodeNode(raw, r.text)
	if err != nil {
		return nil, err
	}
	clone, found, err := sidecarValue[graph.CloneCorpusRow](r, sidecarKey(cloneNS, node.RepoPrefix, node.ID))
	if err != nil {
		return nil, err
	}
	if found {
		delete(node.Meta, "clone_sig")
		if clone.Finalized && clone.Signature != "" {
			if node.Meta == nil {
				node.Meta = map[string]any{}
			}
			node.Meta["clone_sig"] = clone.Signature
		}
	}
	return node, nil
}
func (r baseRows) endpoint(local uint64) (string, error) {
	if local&terminalBit != 0 {
		raw, err := r.get(numberKey('T', local))
		if err != nil {
			return "", err
		}
		if raw == nil {
			return "", invalid("missing terminal")
		}
		return string(raw), nil
	}
	n, err := r.node(local)
	if err != nil {
		return "", err
	}
	if n == nil {
		return "", invalid("missing edge endpoint")
	}
	return n.ID, nil
}
func (r baseRows) edge(local uint64) (*graph.Edge, error) {
	raw, err := r.get(numberKey('E', local))
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, invalid("missing referenced edge")
	}
	return decodeEdge(raw, r.text, r.endpoint)
}

type baseWrite struct {
	baseRows
	b *pebble.Batch

	receipt *receiptDelta

	finishWrite  func(bool)
	beforeCommit func() error

	publishedInputs *map[string]bool

	bulkBatch            bool
	bulkNodes, bulkEdges int64
}

func (w *baseWrite) next(name byte) (uint64, error) {
	key := []byte{'M', name}
	previous, err := w.local(key)
	if err != nil {
		return 0, err
	}
	if previous >= terminalBit-1 {
		return 0, invalid("local ID space exhausted")
	}
	next := previous + 1
	return next, w.b.Set(key, localBytes(next), nil)
}
func (w *baseWrite) intern(text string) (uint64, error) {
	id, err := w.dictID(text)
	if err != nil || id != 0 {
		return id, err
	}
	id, err = w.next('d')
	if err != nil {
		return 0, err
	}
	if err = w.b.Set(append([]byte{'D'}, text...), localBytes(id), nil); err != nil {
		return 0, err
	}
	return id, w.b.Set(numberKey('d', id), []byte(text), nil)
}
func (w *baseWrite) endpointLocal(id string) (uint64, error) {
	local, err := w.local(logicalKey(id))
	if err != nil || local != 0 {
		return local, err
	}
	local, err = w.next('t')
	if err != nil {
		return 0, err
	}
	local |= terminalBit
	if err = w.b.Set(logicalKey(id), localBytes(local), nil); err != nil {
		return 0, err
	}
	return local, w.b.Set(numberKey('T', local), []byte(id), nil)
}
func (w *baseWrite) bump(key []byte, delta int) error {
	count, err := w.local(key)
	if err != nil {
		return err
	}
	if delta < 0 && count < uint64(-delta) {
		return invalid("counter underflow")
	}
	count = uint64(int64(count) + int64(delta))
	if count == 0 {
		return w.b.Delete(key, nil)
	}
	return w.b.Set(key, localBytes(count), nil)
}
