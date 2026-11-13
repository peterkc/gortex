package store_pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/storage"
)

// This adapter spike owns only native catalog persistence. The catalog's domain
// transitions supply changed rows, the unchanged overlap guard, and its existing
// selected-external-inventory validator. It is not a second catalog service.
type catalogPebbleState struct {
	Epoch    uint64
	Previous uint64
	Result   string
	Selected bool
	Rows     map[string][]byte
}

type catalogPebbleOptions struct {
	FS              vfs.FS
	Compare         func(catalogPebbleState, catalogPebbleState) bool
	Validate        func(catalogPebbleState) error
	Fault           func(string) error
	Model           *catalogManifest
	Recover         func(catalogPebbleState, uint64, uint64) ([]catalogPebbleChange, []byte, error)
	InitializeEmpty func() (*catalogPebbleState, error)
}

type catalogPebbleHeader struct {
	Format         int
	Epoch          uint64
	Previous       uint64
	Result         string
	PreviousResult string
	BeforeKeys     []string
	BeforeDigest   string
}

type catalogPebbleOld struct {
	Present bool
	Value   []byte
}

type catalogPebbleToken struct {
	Owner string
	Epoch uint64
	Nonce string
}

type catalogPebbleChange struct {
	Key    string
	Value  []byte
	Delete bool
}

type catalogPebbleRequest struct {
	Operation   string
	InputDigest string
	Expected    catalogPebbleToken
	Changes     []catalogPebbleChange
	Auxiliary   []catalogPebbleChange
	Result      []byte
}

type catalogPebbleOutcome struct {
	Operation     string
	InputDigest   string
	Epoch         uint64
	Value         []byte
	RecoveredFrom uint64
}

type catalogPebbleCounts struct {
	Reads, Scans, Encodes, Writes, Syncs int
}

type catalogPebbleAdapter struct {
	mu        sync.Mutex
	dir       string
	opts      catalogPebbleOptions
	lock      *pebble.Lock
	db        *pebble.DB
	owner     string
	header    catalogPebbleHeader
	rows      map[string][]byte // Raw mode: current rows. Typed mode: native outcomes only.
	before    map[string]catalogPebbleOld
	live      map[string]*catalogPebblePublication
	pins      map[string]int
	uncertain atomic.Bool
	counts    catalogPebbleCounts
}

type catalogPebblePublication struct {
	owner    *catalogPebbleAdapter
	token    catalogPebbleToken
	snapshot *pebble.Snapshot
	ended    error
	assigned bool
}

type catalogPebblePin struct {
	owner    *catalogPebbleAdapter
	rows     map[string][]byte
	released bool
	witness  catalogPebbleOutcome
}

func catalogPebbleResultKey(operation string) string { return "operation/" + operation }

func openCatalogPebbleAdapter(dir string, opts catalogPebbleOptions, seed *catalogPebbleState) (_ *catalogPebbleAdapter, err error) {
	if opts.FS == nil {
		opts.FS = vfs.Default
	}
	if opts.Compare == nil || opts.Validate == nil {
		return nil, storage.ErrCatalogInvalidValue
	}
	if seed != nil {
		if err := opts.FS.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	// Pebble's in-process lock table is keyed by path, while its Unix lock is
	// process-scoped. Resolve real-FS aliases before either lock is acquired.
	if vfs.Root(opts.FS) == vfs.Default {
		dir, err = filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		dir, err = filepath.EvalSymlinks(dir)
		if err != nil {
			return nil, err
		}
	}
	lock, err := pebble.LockDirectory(dir, opts.FS)
	if err != nil {
		if err.Error() == "lock held by current process" || err == syscall.EAGAIN || err == syscall.EACCES {
			return nil, fail(staleOwner, "open native catalog", versionRef{}, err)
		}
		return nil, fail(ioFailure, "open native catalog", versionRef{}, err)
	}
	c := &catalogPebbleAdapter{dir: dir, opts: opts, lock: lock, live: map[string]*catalogPebblePublication{}, pins: map[string]int{}}
	defer func() {
		if err != nil {
			if c.db != nil {
				err = errors.Join(err, c.db.Close())
			}
			err = errors.Join(err, lock.Close())
		}
	}()
	if seed != nil {
		if err = opts.Validate(*seed); err != nil {
			return nil, err
		}
		if opts.Model != nil {
			if _, err = catalogPebbleManifestFromRows(*seed); err != nil {
				return nil, err
			}
		}
		for key := range seed.Rows {
			if key == "" || strings.HasPrefix(key, "operation/") {
				return nil, storage.ErrCatalogInvalidValue
			}
		}
	}
	c.db, err = pebble.Open(dir, &pebble.Options{FS: opts.FS, Lock: lock, DisableWAL: false, ErrorIfExists: seed != nil, ErrorIfNotExists: seed == nil})
	if err != nil {
		return nil, err
	}
	if seed == nil && opts.InitializeEmpty != nil {
		iter, scanErr := c.db.NewIter(nil)
		if scanErr != nil {
			return nil, scanErr
		}
		empty := !iter.First()
		scanErr = errors.Join(iter.Error(), iter.Close())
		if scanErr != nil {
			return nil, scanErr
		}
		if empty {
			seed, err = opts.InitializeEmpty()
			if err != nil {
				return nil, err
			}
			if seed == nil {
				return nil, storage.ErrCatalogInvalidValue
			}
			if err = opts.Validate(*seed); err != nil {
				return nil, err
			}
		}
	}
	if seed != nil {
		batch := c.db.NewBatch()
		defer batch.Close()
		for key, value := range seed.Rows {
			if err = batch.Set([]byte("d/"+key), value, nil); err != nil {
				return nil, err
			}
		}
		initial := catalogPebbleOutcome{Operation: "catalog:init", InputDigest: "catalog:init", Epoch: seed.Epoch}
		raw, e := json.Marshal(initial)
		if e != nil {
			return nil, e
		}
		if err = batch.Set([]byte("d/"+catalogPebbleResultKey(initial.Operation)), raw, nil); err != nil {
			return nil, err
		}
		header := catalogPebbleHeader{Format: 1, Epoch: seed.Epoch, Result: catalogPebbleResultKey(initial.Operation)}
		raw, err = json.Marshal(header)
		if err != nil {
			return nil, err
		}
		if err = batch.Set([]byte("h"), raw, nil); err != nil {
			return nil, err
		}
		if err = persistence.CommitMetadata(batch); err != nil {
			return nil, err
		}
		if opts.Model != nil {
			for index, name := range []string{"pointer_write", "pointer_sync", "pointer_replace", "pointer_parent_sync"} {
				if err = c.point(name); err != nil {
					if index < 2 {
						return nil, err
					}
					return nil, fail(indeterminate, "initialize native catalog; reopen catalog", versionRef{}, err)
				}
			}
		}
	}
	if err = c.load(); err != nil {
		return nil, err
	}
	if err = c.recoverSelection(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *catalogPebbleAdapter) row(key string) ([]byte, bool, error) {
	c.counts.Reads++
	if c.opts.Model == nil {
		raw, ok := c.rows[key]
		return raw, ok, nil
	}
	if strings.HasPrefix(key, "operation/") {
		if raw, ok := c.rows[key]; ok {
			return raw, true, nil
		}
		if c.db == nil {
			return nil, false, storage.ErrCatalogStaleGuard
		}
		raw, closer, err := c.db.Get([]byte("d/" + key))
		if errors.Is(err, pebble.ErrNotFound) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		value := bytes.Clone(raw)
		if err = closer.Close(); err != nil {
			return nil, false, err
		}
		if c.uncertain.Load() {
			var out catalogPebbleOutcome
			if err = json.Unmarshal(value, &out); err != nil {
				return nil, false, err
			}
			if out.Epoch > c.header.Epoch {
				return nil, false, fail(indeterminate, "native catalog commit; reopen catalog", versionRef{}, storage.ErrCatalogStaleGuard)
			}
		}
		return value, true, nil
	}
	raw, ok, err := catalogPebbleManifestRow(*c.opts.Model, key)
	if ok {
		c.counts.Encodes++
	}
	return raw, ok, err
}

// Full projection is for open/recovery and live-snapshot comparison, not commit.
func (c *catalogPebbleAdapter) state() (catalogPebbleState, error) {
	rows := c.rows
	if c.opts.Model != nil {
		c.counts.Scans++
		var err error
		rows, err = catalogPebbleManifestRows(*c.opts.Model)
		if err != nil {
			return catalogPebbleState{}, err
		}
		c.counts.Encodes += len(rows)
		for key, value := range c.rows {
			rows[key] = value
		}
		c.counts.Reads += len(rows)
	}
	return catalogPebbleState{Epoch: c.header.Epoch, Previous: c.header.Previous, Result: c.header.Result, Selected: true, Rows: rows}, nil
}

func catalogPebbleReadState(reader interface {
	NewIter(*pebble.IterOptions) (*pebble.Iterator, error)
}) (catalogPebbleHeader, map[string][]byte, map[string]catalogPebbleOld, error) {
	iter, err := reader.NewIter(nil)
	if err != nil {
		return catalogPebbleHeader{}, nil, nil, err
	}
	defer iter.Close()
	var header catalogPebbleHeader
	haveHeader := false
	rows, before := map[string][]byte{}, map[string]catalogPebbleOld{}
	for iter.First(); iter.Valid(); iter.Next() {
		key := string(iter.Key())
		if catalogPebbleAuxiliaryKey(key) {
			continue
		}
		value := iter.Value()
		switch {
		case key == "h":
			if err = decodeCatalogMetadata(value, &header); err != nil {
				return header, nil, nil, err
			}
			haveHeader = true
		case strings.HasPrefix(key, "d/") && len(key) > 2:
			rows[key[2:]] = bytes.Clone(value)
		case key == "b":
			if err = json.Unmarshal(value, &before); err != nil {
				return header, nil, nil, err
			}
			for _, old := range before {
				if !old.Present && old.Value != nil {
					return header, nil, nil, errors.New("invalid absent before-image")
				}
			}
		default:
			return header, nil, nil, fmt.Errorf("unknown native catalog key %q", key)
		}
	}
	if err = iter.Error(); err != nil {
		return header, nil, nil, err
	}
	if !haveHeader {
		return header, nil, nil, fail(corruptPayload, "open native catalog", versionRef{}, errors.New("native catalog header is missing; rebuild derived data"))
	}
	if header.Format != 1 {
		return header, nil, nil, fail(unsupported, "open native catalog", versionRef{}, errors.New("unsupported catalog header"))
	}
	keys := make([]string, 0, len(before))
	for key := range before {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	raw, err := json.Marshal(before)
	if err != nil {
		return header, nil, nil, err
	}
	if len(keys) != len(header.BeforeKeys) {
		return header, nil, nil, errors.New("incomplete native predecessor")
	}
	for i, key := range keys {
		if key != header.BeforeKeys[i] {
			return header, nil, nil, errors.New("incomplete native predecessor")
		}
	}
	if header.Previous == 0 {
		if len(before) != 0 || header.BeforeDigest != "" || header.PreviousResult != "" {
			return header, nil, nil, errors.New("unexpected predecessor state")
		}
	} else if header.Previous >= header.Epoch || header.BeforeDigest != digest(raw) {
		return header, nil, nil, errors.New("invalid native predecessor digest or epoch")
	}
	if _, err = catalogPebbleReadOutcome(rows, header.Result, header.Epoch); err != nil {
		return header, nil, nil, err
	}
	return header, rows, before, nil
}

func catalogPebbleReadOutcome(rows map[string][]byte, key string, epoch uint64) (catalogPebbleOutcome, error) {
	var outcome catalogPebbleOutcome
	raw, ok := rows[key]
	if !ok {
		return outcome, errors.New("native publication result is missing")
	}
	if err := decodeCatalogMetadata(raw, &outcome); err != nil {
		return outcome, err
	}
	if outcome.Operation == "" || key != catalogPebbleResultKey(outcome.Operation) || outcome.InputDigest == "" || outcome.Epoch != epoch {
		return outcome, errors.New("native publication result is malformed")
	}
	return outcome, nil
}

func catalogPebbleLoadError(err error) error {
	var failure *lifecycleError
	if errors.As(err, &failure) {
		return err
	}
	return fail(corruptPayload, "open native catalog", versionRef{}, fmt.Errorf("native catalog metadata is invalid; rebuild derived data: %w", err))
}

func (c *catalogPebbleAdapter) load() error {
	header, rows, before, err := catalogPebbleReadState(c.db)
	if err != nil {
		return catalogPebbleLoadError(err)
	}
	var model catalogManifest
	if c.opts.Model != nil {
		model, err = catalogPebbleManifestFromRows(catalogPebbleState{Epoch: header.Epoch, Previous: header.Previous, Result: header.Result, Selected: true, Rows: rows})
		if err != nil {
			return catalogPebbleLoadError(err)
		}
	}
	owner, err := randomToken()
	if err != nil {
		return err
	}
	if c.opts.Model != nil {
		*c.opts.Model = model
		for key := range rows {
			if key != header.Result && key != header.PreviousResult {
				delete(rows, key)
			}
		}
	}
	c.header, c.rows, c.before, c.owner = header, rows, before, owner
	c.uncertain.Store(false)
	return nil
}

func (c *catalogPebbleAdapter) begin() (*catalogPebblePublication, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil || c.uncertain.Load() {
		return nil, fail(indeterminate, "begin native publication; reopen catalog", versionRef{}, storage.ErrCatalogStaleGuard)
	}
	nonce, err := randomToken()
	if err != nil {
		return nil, err
	}
	p := &catalogPebblePublication{owner: c, token: catalogPebbleToken{Owner: c.owner, Epoch: c.header.Epoch, Nonce: nonce}, snapshot: c.db.NewSnapshot()}
	c.live[nonce] = p
	return p, nil
}

func (p *catalogPebblePublication) finish(err error) {
	p.ended = err
	delete(p.owner.live, p.token.Nonce)
	if p.snapshot != nil {
		// Pinned Pebble Snapshot.Close returns only nil; it cannot fail C.
		p.snapshot.Close()
		p.snapshot = nil
	}
}

func (p *catalogPebblePublication) release() {
	c := p.owner
	c.mu.Lock()
	defer c.mu.Unlock()
	p.finish(fail(staleOwner, "publication released; retry with a fresh catalog version", versionRef{}, storage.ErrCatalogStaleGuard))
}

func (p *catalogPebblePublication) publish(ctx context.Context, request catalogPebbleRequest) (catalogPebbleOutcome, error) {
	c := p.owner
	c.mu.Lock()
	defer c.mu.Unlock()
	if p.ended != nil {
		return catalogPebbleOutcome{}, p.ended
	}
	request.Expected = p.token
	return c.publishLocked(ctx, request)
}

// publish also accepts a serialized request, so exact completed replay precedes
// token validation. New requests cannot turn an earlier owner's token into a writer.
func (c *catalogPebbleAdapter) publish(ctx context.Context, request catalogPebbleRequest) (catalogPebbleOutcome, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.publishLocked(ctx, request)
}

func (c *catalogPebbleAdapter) publishLocked(ctx context.Context, request catalogPebbleRequest) (out catalogPebbleOutcome, err error) {
	p := c.live[request.Expected.Nonce]
	if p != nil && p.token != request.Expected {
		p = nil
	}
	if p != nil {
		defer func() { p.finish(err) }()
	}
	if err = contextError(ctx, "publish native catalog", versionRef{}); err != nil {
		return out, err
	}
	if c.db == nil {
		return out, fail(staleOwner, "publish native catalog", versionRef{}, storage.ErrCatalogStaleGuard)
	}
	if request.Operation == "" || request.InputDigest == "" || strings.HasPrefix(request.Operation, "catalog:") {
		return out, storage.ErrCatalogInvalidValue
	}
	rawResult, recorded, e := c.row(catalogPebbleResultKey(request.Operation))
	if e != nil {
		return out, e
	}
	if recorded {
		if err = json.Unmarshal(rawResult, &out); err != nil {
			return out, err
		}
		if out.Operation != request.Operation || out.Epoch > c.header.Epoch || out.InputDigest == "" {
			return out, fail(corruptPayload, "replay native catalog", versionRef{}, errors.New("malformed recorded result"))
		}
		if out.InputDigest != request.InputDigest {
			return out, storage.ErrCatalogStaleGuard
		}
		out.Value = bytes.Clone(out.Value)
		return out, nil
	}
	if c.uncertain.Load() {
		return out, fail(indeterminate, "publish native catalog; reopen catalog", versionRef{}, storage.ErrCatalogStaleGuard)
	}
	// Exact-token lookup above carries ownership. Only begin inserts live
	// entries, and close/reopen removes every entry before changing owner.
	if p == nil {
		return out, storage.ErrCatalogStaleGuard
	}
	if c.header.Epoch != p.token.Epoch {
		c.counts.Scans++
		header, rows, before, e := catalogPebbleReadState(p.snapshot)
		if e != nil {
			return out, e
		}
		c.counts.Reads += len(rows) + len(before) + 1
		current, e := c.state()
		if e != nil {
			return out, e
		}
		if !c.opts.Compare(catalogPebbleState{Epoch: header.Epoch, Previous: header.Previous, Result: header.Result, Selected: true, Rows: rows}, current) {
			return out, storage.ErrCatalogStaleGuard
		}
	}
	seen := map[string]bool{}
	changes := make([]catalogPebbleChange, 0, len(request.Changes)+1)
	for _, change := range request.Changes {
		if change.Key == "" || strings.HasPrefix(change.Key, "operation/") || seen[change.Key] {
			return out, storage.ErrCatalogInvalidValue
		}
		seen[change.Key] = true
		old, present, e := c.row(change.Key)
		if e != nil {
			return out, e
		}
		if change.Delete && !present || !change.Delete && present && bytes.Equal(old, change.Value) {
			continue
		}
		change.Value = bytes.Clone(change.Value)
		changes = append(changes, change)
	}
	if len(changes) == 0 {
		if len(request.Auxiliary) != 0 {
			return out, storage.ErrCatalogInvalidValue
		}
		return out, nil
	}
	if c.header.Epoch == math.MaxUint64 {
		return out, fail(resourceCap, "publish native catalog", versionRef{}, errors.New("publication epoch exhausted"))
	}
	out = catalogPebbleOutcome{Operation: request.Operation, InputDigest: request.InputDigest, Epoch: c.header.Epoch + 1, Value: bytes.Clone(request.Result)}
	raw, err := json.Marshal(out)
	if err != nil {
		return out, err
	}
	c.counts.Encodes++
	changes = append(changes, catalogPebbleChange{Key: catalogPebbleResultKey(request.Operation), Value: raw})
	err = c.commit(changes, out, c.header.Epoch, request.Auxiliary)
	return out, err
}

func (c *catalogPebbleAdapter) point(name string) error {
	if c.opts.Fault != nil {
		return c.opts.Fault(name)
	}
	return nil
}

func (c *catalogPebbleAdapter) commit(changes []catalogPebbleChange, out catalogPebbleOutcome, previous uint64, auxiliary []catalogPebbleChange) error {
	if err := catalogPebbleValidateAuxiliary(auxiliary); err != nil {
		return err
	}
	for _, change := range auxiliary {
		if !strings.HasPrefix(change.Key, "a/proof/") {
			return storage.ErrCatalogInvalidValue
		}
	}
	var applyModel func()
	if c.opts.Model != nil {
		logical := make([]catalogPebbleChange, 0, len(changes))
		for _, change := range changes {
			if !strings.HasPrefix(change.Key, "operation/") {
				logical = append(logical, change)
			}
		}
		var err error
		applyModel, err = catalogPebbleStageManifest(c.opts.Model, out.Epoch, logical)
		if err != nil {
			return err
		}
	}
	batch := c.db.NewBatch()
	defer batch.Close()
	for _, change := range auxiliary {
		var err error
		if change.Delete {
			err = batch.Delete([]byte(change.Key), nil)
		} else {
			err = batch.Set([]byte(change.Key), change.Value, nil)
		}
		if err != nil {
			return err
		}
		c.counts.Writes++
	}
	before := map[string]catalogPebbleOld{}
	for _, change := range changes {
		old, present, err := c.row(change.Key)
		if err != nil {
			return err
		}
		if previous != 0 {
			before[change.Key] = catalogPebbleOld{Present: present, Value: old}
		}
		if change.Delete {
			err = batch.Delete([]byte("d/"+change.Key), nil)
		} else {
			err = batch.Set([]byte("d/"+change.Key), change.Value, nil)
		}
		if err != nil {
			return err
		}
		c.counts.Writes++
	}
	// One fixed before-image value contains only this transition's changes.
	// Replacing it must not walk/delete the preceding transition's key set.
	header := catalogPebbleHeader{Format: 1, Epoch: out.Epoch, Result: catalogPebbleResultKey(out.Operation)}
	if previous != 0 {
		header.Previous, header.PreviousResult = previous, c.header.Result
		for key := range before {
			header.BeforeKeys = append(header.BeforeKeys, key)
		}
		sort.Strings(header.BeforeKeys)
		raw, err := json.Marshal(before)
		if err != nil {
			return err
		}
		c.counts.Encodes++
		header.BeforeDigest = digest(raw)
		if err = batch.Set([]byte("b"), raw, nil); err != nil {
			return err
		}
	} else if err := batch.Delete([]byte("b"), nil); err != nil {
		return err
	}
	c.counts.Writes++
	raw, err := json.Marshal(header)
	if err != nil {
		return err
	}
	c.counts.Encodes++
	if err = c.point("manifest_write"); err != nil {
		return err
	}
	for _, name := range []string{"manifest_sync", "manifest_rename", "catalog_dir_sync"} {
		if err = c.point(name); err != nil {
			return err
		}
	}
	if err = batch.Set([]byte("h"), raw, nil); err != nil {
		return err
	}
	c.counts.Writes++
	for _, name := range []string{"pointer_write", "pointer_sync"} {
		if err = c.point(name); err != nil {
			return err
		}
	}
	c.counts.Syncs++
	if err = persistence.CommitMetadata(batch); err != nil {
		c.uncertain.Store(true)
		return fail(indeterminate, "native catalog commit; reopen catalog", versionRef{}, err)
	}
	for _, name := range []string{"pointer_replace", "pointer_parent_sync"} {
		if err = c.point(name); err != nil {
			c.uncertain.Store(true)
			return fail(indeterminate, "native catalog commit; reopen catalog", versionRef{}, err)
		}
	}
	if applyModel != nil {
		applyModel()
	}
	for _, change := range changes {
		if c.opts.Model != nil && change.Key != header.Result && change.Key != header.PreviousResult {
			continue
		}
		if change.Delete {
			delete(c.rows, change.Key)
		} else {
			c.rows[change.Key] = change.Value
		}
	}
	if c.opts.Model != nil {
		for _, key := range []string{c.header.Result, c.header.PreviousResult} {
			if key != header.Result && key != header.PreviousResult {
				delete(c.rows, key)
			}
		}
	}
	c.header, c.before = header, before
	return nil
}

func (c *catalogPebbleAdapter) recoverSelection() error {
	current, err := c.state()
	if err != nil {
		return err
	}
	cause := c.opts.Validate(current)
	if cause == nil {
		out, err := catalogPebbleReadOutcome(current.Rows, current.Result, current.Epoch)
		if err != nil {
			return err
		}
		if c.opts.Model != nil && out.RecoveredFrom != 0 {
			var witness operationWitness
			if err = decodeCatalogMetadata(out.Value, &witness); err != nil {
				return err
			}
			slog.Warn("store_pebble selected recovered publication; derived data may be stale", "suspect_manifest", witness.RecoveredFrom, "recovered_manifest", witness.PublicationDigest)
		}
		return nil
	}
	var damage *damagedObject
	if !errors.As(cause, &damage) {
		return cause
	}
	if c.header.Previous == 0 {
		return previousRecoveryRefusal(corruptPayload, cause, errors.New("no previous publication"))
	}
	previous := make(map[string][]byte, len(current.Rows))
	for key, value := range current.Rows {
		previous[key] = value
	}
	changes := make([]catalogPebbleChange, 0, len(c.before)+1)
	for key, old := range c.before {
		if old.Present {
			previous[key] = old.Value
		} else {
			delete(previous, key)
		}
		changes = append(changes, catalogPebbleChange{Key: key, Value: old.Value, Delete: !old.Present})
	}
	prior, err := catalogPebbleReadOutcome(previous, c.header.PreviousResult, c.header.Previous)
	if err != nil {
		return previousRecoveryRefusal(corruptPayload, cause, err)
	}
	if err := c.opts.Validate(catalogPebbleState{Epoch: c.header.Previous, Result: c.header.PreviousResult, Rows: previous}); err != nil {
		return previousRecoveryRefusal(corruptPayload, cause, err)
	}
	if c.header.Epoch == math.MaxUint64 {
		return previousRecoveryRefusal(resourceCap, cause, errors.New("publication epoch exhausted"))
	}
	nonce, err := randomToken()
	if err != nil {
		return err
	}
	suspect, predecessor := c.header.Epoch, c.header.Previous
	out := catalogPebbleOutcome{Operation: "catalog:recovery:" + nonce, InputDigest: fmt.Sprint(predecessor), Epoch: suspect + 1, RecoveredFrom: suspect, Value: bytes.Clone(prior.Value)}
	if c.opts.Recover != nil {
		extra, value, err := c.opts.Recover(catalogPebbleState{Epoch: predecessor, Result: c.header.PreviousResult, Rows: previous}, out.Epoch, suspect)
		if err != nil {
			return err
		}
		merged := make(map[string]catalogPebbleChange, len(changes)+len(extra))
		for _, change := range changes {
			merged[change.Key] = change
		}
		for _, change := range extra {
			merged[change.Key] = change
		}
		changes = changes[:0]
		for _, key := range slices.Sorted(maps.Keys(merged)) {
			changes = append(changes, merged[key])
		}
		out.Value = value
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return err
	}
	changes = append(changes, catalogPebbleChange{Key: catalogPebbleResultKey(out.Operation), Value: raw})
	if err = c.commit(changes, out, 0, nil); err != nil {
		return err
	}
	slog.Warn("store_pebble recovered previous publication; derived data may be stale", "suspect_manifest", suspect, "recovered_manifest", predecessor, "cause", cause)
	return nil
}

func (c *catalogPebbleAdapter) pin(keys []string) (*catalogPebblePin, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil || c.uncertain.Load() {
		return nil, fail(indeterminate, "pin native catalog; reopen catalog", versionRef{}, storage.ErrCatalogStaleGuard)
	}
	rows := map[string][]byte{}
	for _, key := range keys {
		value, ok, err := c.row(key)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, storage.ErrCatalogNotFound
		}
		rows[key] = bytes.Clone(value)
	}
	witness, err := catalogPebbleReadOutcome(c.rows, c.header.Result, c.header.Epoch)
	if err != nil {
		return nil, err
	}
	for key := range rows {
		c.pins[key]++
	}
	return &catalogPebblePin{owner: c, rows: rows, witness: witness}, nil
}

func (p *catalogPebblePin) release() {
	c := p.owner
	c.mu.Lock()
	defer c.mu.Unlock()
	if p.released {
		return
	}
	p.released = true
	for key := range p.rows {
		c.pins[key]--
		if c.pins[key] == 0 {
			delete(c.pins, key)
		}
	}
}

func (c *catalogPebbleAdapter) retained(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, current, err := c.row(key)
	old := c.before[key]
	// Failure to encode a typed row cannot authorize external reclamation.
	return err != nil || current || old.Present || c.pins[key] != 0
}

func (c *catalogPebbleAdapter) reopen() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil {
		return storage.ErrCatalogStaleGuard
	}
	for _, p := range c.live {
		p.finish(fail(staleOwner, "catalog reopened; retry with a fresh publication", versionRef{}, storage.ErrCatalogStaleGuard))
	}
	closing := c.db
	c.db = nil
	if err := closing.Close(); err != nil {
		c.uncertain.Store(true)
		return err
	}
	db, err := pebble.Open(c.dir, &pebble.Options{FS: c.opts.FS, Lock: c.lock, DisableWAL: false, ErrorIfNotExists: true})
	if err != nil {
		c.uncertain.Store(true)
		return err
	}
	c.db = db
	if err = c.load(); err != nil {
		c.uncertain.Store(true)
		return err
	}
	if err = c.recoverSelection(); err != nil {
		c.uncertain.Store(true)
		return err
	}
	return nil
}

func (c *catalogPebbleAdapter) close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pins) != 0 {
		return fail(retained, "close native catalog", versionRef{}, storage.ErrPayloadGenerationInUse)
	}
	for _, p := range c.live {
		p.finish(fail(staleOwner, "catalog closed; retry with a fresh publication", versionRef{}, storage.ErrCatalogStaleGuard))
	}
	if c.db == nil {
		if c.lock != nil {
			err := c.lock.Close()
			c.lock = nil
			return err
		}
		return nil
	}
	err := c.db.Close()
	c.db = nil
	err = errors.Join(err, c.lock.Close())
	c.lock = nil
	return err
}
