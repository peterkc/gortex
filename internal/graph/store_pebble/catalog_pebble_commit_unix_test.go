//go:build darwin || linux

package store_pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/cockroachdb/pebble/v2/vfs/errorfs"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func pebbleSpikeOptions(fs vfs.FS) catalogPebbleOptions {
	return catalogPebbleOptions{FS: fs, Compare: func(catalogPebbleState, catalogPebbleState) bool { return false }, Validate: func(catalogPebbleState) error { return nil }}
}

func pebbleSpikeOpen(t *testing.T, fs vfs.FS, rows map[string][]byte) *catalogPebbleAdapter {
	t.Helper()
	c, err := openCatalogPebbleAdapter("catalog", pebbleSpikeOptions(fs), &catalogPebbleState{Epoch: 1, Rows: rows})
	checkContract(t, err)
	t.Cleanup(func() { checkContract(t, c.close()) })
	return c
}

func pebbleSpikePublish(t *testing.T, c *catalogPebbleAdapter, operation string, changes ...catalogPebbleChange) catalogPebbleOutcome {
	t.Helper()
	p, err := c.begin()
	checkContract(t, err)
	out, err := p.publish(t.Context(), catalogPebbleRequest{Operation: operation, InputDigest: operation, Changes: changes, Result: []byte(operation)})
	checkContract(t, err)
	return out
}

func pebbleSpikeNoDBFiles(t *testing.T, fs vfs.FS) {
	t.Helper()
	names, err := fs.List("catalog")
	checkContract(t, err)
	for _, name := range names {
		if name != "LOCK" {
			t.Fatalf("refused initialization created native DB file %q", name)
		}
	}
}

func pebbleSpikeState(t *testing.T, c *catalogPebbleAdapter) catalogPebbleState {
	t.Helper()
	state, err := c.state()
	checkContract(t, err)
	return state
}

func pebbleSpikeRows(c *catalogPebbleAdapter) map[string][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	rows := map[string][]byte{}
	for key, value := range c.rows {
		rows[key] = bytes.Clone(value)
	}
	return rows
}

func pebbleSpikeSnapshots(t *testing.T, c *catalogPebbleAdapter, want int) {
	t.Helper()
	if got := c.db.Metrics().Snapshots.Count; got != want {
		t.Fatalf("snapshots=%d want=%d", got, want)
	}
}

func TestCatalogPebbleCommitAtomicReplayAndTerminalPaths(t *testing.T) {
	for _, kind := range []string{"validator", "reserved-key"} {
		t.Run("seed-refusal-"+kind, func(t *testing.T) {
			fs := vfs.NewMem()
			opts := pebbleSpikeOptions(fs)
			bad := catalogPebbleState{Epoch: 1, Rows: map[string][]byte{"route": []byte("old")}}
			if kind == "validator" {
				bad.Rows["invalid"] = []byte("x")
				opts.Validate = func(state catalogPebbleState) error {
					if _, ok := state.Rows["invalid"]; ok {
						return storage.ErrCatalogInvalidValue
					}
					return nil
				}
			} else {
				bad.Rows["operation/forged"] = []byte("x")
			}
			if _, err := openCatalogPebbleAdapter("catalog", opts, &bad); !errors.Is(err, storage.ErrCatalogInvalidValue) {
				t.Fatalf("invalid seed=%v", err)
			}
			pebbleSpikeNoDBFiles(t, fs)
			valid := catalogPebbleState{Epoch: 1, Rows: map[string][]byte{"route": []byte("old")}}
			c, err := openCatalogPebbleAdapter("catalog", opts, &valid)
			checkContract(t, err)
			checkContract(t, c.close())
		})
	}
	t.Run("reopen-close-error", func(t *testing.T) {
		fs := &pebbleSpikeCloseFS{FS: vfs.NewMem(), failure: errors.New("injected directory close")}
		c, err := openCatalogPebbleAdapter("catalog", pebbleSpikeOptions(fs), &catalogPebbleState{Epoch: 1, Rows: map[string][]byte{"route": []byte("old")}})
		checkContract(t, err)
		p, err := c.begin()
		checkContract(t, err)
		fs.fail.Store(true)
		if err = c.reopen(); !errors.Is(err, fs.failure) {
			t.Fatalf("reopen close failure=%v", err)
		}
		if c.db != nil || p.snapshot != nil || len(c.live) != 0 {
			t.Fatal("failed reopen retained a closed DB or live publication")
		}
		if _, err = p.publish(t.Context(), catalogPebbleRequest{Operation: "closed", InputDigest: "closed"}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
			t.Fatalf("publication after close failure=%v", err)
		}
		checkContract(t, c.close())
		again, err := openCatalogPebbleAdapter("catalog", pebbleSpikeOptions(fs), nil)
		checkContract(t, err)
		if string(again.rows["route"]) != "old" {
			t.Fatal("close failure changed durable state")
		}
		checkContract(t, again.close())
	})

	c := pebbleSpikeOpen(t, vfs.NewMem(), map[string][]byte{"route": []byte("old"), "record": []byte("old"), "witness": []byte("old")})
	p, err := c.begin()
	checkContract(t, err)
	pebbleSpikeSnapshots(t, c, 1)
	req := catalogPebbleRequest{Operation: "linked", InputDigest: "inputs", Expected: p.token, Changes: []catalogPebbleChange{{Key: "route", Value: []byte("new")}, {Key: "record", Value: []byte("new")}, {Key: "witness", Value: []byte("new")}}, Result: []byte(`["first","second"]`)}
	out, err := p.publish(t.Context(), req)
	checkContract(t, err)
	if out.Epoch != 2 || string(out.Value) != `["first","second"]` {
		t.Fatalf("outcome=%+v", out)
	}
	pebbleSpikeSnapshots(t, c, 0)
	before, epoch := pebbleSpikeRows(c), c.header.Epoch
	req.Expected.Owner = "old-process"
	req.Changes = nil // Mutable state is deliberately no longer applicable.
	again, err := c.publish(t.Context(), req)
	checkContract(t, err)
	if !reflect.DeepEqual(out, again) || !reflect.DeepEqual(before, pebbleSpikeRows(c)) || epoch != c.header.Epoch {
		t.Fatal("replay changed result or state")
	}
	req.InputDigest = "different"
	if _, err = c.publish(t.Context(), req); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatalf("mismatched replay=%v", err)
	}
	for _, kind := range []string{"no-change", "duplicates", "cancel", "release", "stale"} {
		t.Run(kind, func(t *testing.T) {
			p, err := c.begin()
			checkContract(t, err)
			req := catalogPebbleRequest{Operation: kind, InputDigest: kind}
			ctx := t.Context()
			switch kind {
			case "no-change":
				req.Changes = []catalogPebbleChange{{Key: "route", Value: []byte("new")}}
			case "duplicates":
				req.Changes = []catalogPebbleChange{{Key: "x", Value: []byte("a")}, {Key: "x", Value: []byte("b")}}
			case "cancel":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case "release":
				p.release()
			case "stale":
				pebbleSpikePublish(t, c, "intervening", catalogPebbleChange{Key: "unrelated", Value: []byte("x")})
			}
			before, header, counts := pebbleSpikeRows(c), c.header, c.counts
			_, err = p.publish(ctx, req)
			if kind == "no-change" {
				checkContract(t, err)
			} else if err == nil {
				t.Fatal("refusal succeeded")
			}
			if !reflect.DeepEqual(before, pebbleSpikeRows(c)) || !reflect.DeepEqual(header, c.header) || counts.Writes != c.counts.Writes || counts.Syncs != c.counts.Syncs {
				t.Fatal("rejected/no-change publication had effects")
			}
			pebbleSpikeSnapshots(t, c, 0)
		})
	}
	live, err := c.begin()
	checkContract(t, err)
	checkContract(t, c.reopen())
	pebbleSpikeSnapshots(t, c, 0)
	if _, err = live.publish(t.Context(), catalogPebbleRequest{Operation: "ended", InputDigest: "ended"}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatalf("reopen did not end publication retryably: %v", err)
	}
	// A fresh publication after the retryable end can succeed.
	pebbleSpikePublish(t, c, "retry-fresh", catalogPebbleChange{Key: "retry", Value: []byte("ok")})
	live, err = c.begin()
	checkContract(t, err)
	checkContract(t, c.close())
	if live.snapshot != nil || len(c.live) != 0 {
		t.Fatal("owner close leaked a baseline")
	}
	if _, err = live.publish(t.Context(), catalogPebbleRequest{Operation: "closed", InputDigest: "closed"}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatalf("closed publication=%v", err)
	}
}

func TestCatalogPebbleCommitEarlierProcessToken(t *testing.T) {
	if root := os.Getenv("GX_PEBBLE_TOKEN_CHILD"); root != "" {
		raw, err := os.ReadFile(filepath.Join(root, "request.json"))
		checkContract(t, err)
		var req catalogPebbleRequest
		checkContract(t, json.Unmarshal(raw, &req))
		c, err := openCatalogPebbleAdapter(filepath.Join(root, "catalog"), pebbleSpikeOptions(vfs.Default), nil)
		checkContract(t, err)
		defer func() { checkContract(t, c.close()) }()
		before := pebbleSpikeRows(c)
		if req.Expected.Owner == c.owner {
			t.Fatal("child reused the previous process incarnation")
		}
		if _, err = c.publish(t.Context(), req); !errors.Is(err, storage.ErrCatalogStaleGuard) || !reflect.DeepEqual(before, pebbleSpikeRows(c)) {
			t.Fatalf("earlier-process request accepted or mutated: %v", err)
		}
		req.Operation, req.InputDigest = "complete", "complete"
		out, err := c.publish(t.Context(), req)
		checkContract(t, err)
		if string(out.Value) != "complete" {
			t.Fatal("completed replay lost before old-token check")
		}
		fmt.Println("TOKEN_REFUSED_AND_REPLAYED")
		return
	}
	root := t.TempDir()
	opts := pebbleSpikeOptions(vfs.Default)
	c, err := openCatalogPebbleAdapter(filepath.Join(root, "catalog"), opts, &catalogPebbleState{Epoch: 1, Rows: map[string][]byte{"route": []byte("old")}})
	checkContract(t, err)
	p, err := c.begin()
	checkContract(t, err)
	req := catalogPebbleRequest{Operation: "new-after-restart", InputDigest: "new", Expected: p.token, Changes: []catalogPebbleChange{{Key: "route", Value: []byte("bad")}}}
	raw, err := json.Marshal(req)
	checkContract(t, err)
	checkContract(t, os.WriteFile(filepath.Join(root, "request.json"), raw, 0600))
	p.release()
	pebbleSpikePublish(t, c, "complete", catalogPebbleChange{Key: "record", Value: []byte("complete")})
	checkContract(t, c.close())
	cmd := exec.Command(os.Args[0], "-test.run=^TestCatalogPebbleCommitEarlierProcessToken$", "-test.v")
	cmd.Env = append(os.Environ(), "GX_PEBBLE_TOKEN_CHILD="+root)
	output, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("TOKEN_REFUSED_AND_REPLAYED")) {
		t.Fatalf("token child: %v\n%s", err, output)
	}
}

func TestCatalogPebbleCommitPinsPredecessorAndGrowth(t *testing.T) {
	c := pebbleSpikeOpen(t, vfs.NewMem(), map[string][]byte{"route/R": []byte("one"), "route/S": []byte("one"), "record": []byte("one"), "inventory/one": []byte("one")})
	pin, err := c.pin([]string{"route/R", "route/S", "record", "inventory/one"})
	checkContract(t, err)
	pebbleSpikePublish(t, c, "replace", catalogPebbleChange{Key: "route/R", Value: []byte("two")}, catalogPebbleChange{Key: "route/S", Value: []byte("two")}, catalogPebbleChange{Key: "record", Value: []byte("two")}, catalogPebbleChange{Key: "inventory/one", Delete: true}, catalogPebbleChange{Key: "inventory/two", Value: []byte("two")})
	if !c.retained("inventory/one") {
		t.Fatal("predecessor/pin not retained")
	}
	pebbleSpikePublish(t, c, "unrelated", catalogPebbleChange{Key: "other", Value: []byte("value")})
	if !c.retained("inventory/one") || string(pin.rows["route/R"]) != "one" || string(pin.rows["route/S"]) != "one" || string(pin.rows["record"]) != "one" {
		t.Fatal("E0 query changed across E1 and unrelated C")
	}
	if err = c.close(); !errors.Is(err, storage.ErrPayloadGenerationInUse) {
		t.Fatalf("close did not preserve pin/lock: %v", err)
	}
	pin.release()
	if c.retained("inventory/one") {
		t.Fatal("released external inventory remained rooted after predecessor advance")
	}
	var control catalogPebbleCounts
	for i, size := range []int{16, 4096} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			rows := map[string][]byte{}
			for j := 0; j < size; j++ {
				rows[fmt.Sprintf("retained/%08d", j)] = []byte("retained")
			}
			n := pebbleSpikeOpen(t, vfs.NewMem(), rows)
			bulk := make([]catalogPebbleChange, 0, size)
			for key := range rows {
				bulk = append(bulk, catalogPebbleChange{Key: key, Value: []byte("replaced")})
			}
			pebbleSpikePublish(t, n, "bulk", bulk...)
			n.counts = catalogPebbleCounts{}
			pebbleSpikePublish(t, n, "one-key", catalogPebbleChange{Key: "changed", Value: []byte("new")})
			t.Logf("retained=%d counts=%+v", size, n.counts)
			if n.counts.Scans != 0 || n.counts.Syncs != 1 || n.counts.Reads != 4 {
				t.Fatal("one-key commit scanned/read unrelated state or repeated Sync")
			}
			if i == 0 {
				control = n.counts
			} else if n.counts != control {
				t.Fatalf("cost grew: %+v vs %+v", control, n.counts)
			}
		})
	}
}

// The test projection encodes real catalog fields one map entry per native key.
// Only the scalar fields share a bounded header row; no complete manifest blob.
func pebbleSpikeEncode(t *testing.T, m catalogManifest) map[string][]byte {
	t.Helper()
	rows := map[string][]byte{}
	copy := m
	v := reflect.ValueOf(&copy).Elem()
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i)
		if f.Kind() != reflect.Map {
			continue
		}
		name := v.Type().Field(i).Name
		iter := f.MapRange()
		for iter.Next() {
			key, err := json.Marshal(iter.Key().Interface())
			checkContract(t, err)
			value, err := json.Marshal(iter.Value().Interface())
			checkContract(t, err)
			rows["manifest/"+name+"/"+string(key)] = value
		}
		f.Set(reflect.Zero(f.Type()))
	}
	copy.Epoch, copy.Predecessor = 0, ""
	raw, err := json.Marshal(copy)
	checkContract(t, err)
	rows["manifest/scalars"] = raw
	return rows
}

func pebbleSpikeDecode(t *testing.T, state catalogPebbleState) catalogManifest {
	t.Helper()
	var m catalogManifest
	checkContract(t, json.Unmarshal(state.Rows["manifest/scalars"], &m))
	v := reflect.ValueOf(&m).Elem()
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i)
		if f.Kind() == reflect.Map {
			f.Set(reflect.MakeMap(f.Type()))
		}
	}
	for key, raw := range state.Rows {
		if key == "manifest/scalars" || strings.HasPrefix(key, "operation/") {
			continue
		}
		parts := strings.SplitN(key, "/", 3)
		if len(parts) != 3 || parts[0] != "manifest" {
			t.Fatalf("unknown projection key %q", key)
		}
		f := v.FieldByName(parts[1])
		if !f.IsValid() || f.Kind() != reflect.Map {
			t.Fatalf("unknown map %q", parts[1])
		}
		k := reflect.New(f.Type().Key())
		value := reflect.New(f.Type().Elem())
		checkContract(t, json.Unmarshal([]byte(parts[2]), k.Interface()))
		checkContract(t, json.Unmarshal(raw, value.Interface()))
		f.SetMapIndex(k.Elem(), value.Elem())
	}
	m.Epoch = state.Epoch
	if state.Previous != 0 {
		m.Predecessor = strconv.FormatUint(state.Previous, 10)
	}
	return m
}

func pebbleSpikeDiff(before, after map[string][]byte) []catalogPebbleChange {
	changes := []catalogPebbleChange{}
	for key, old := range before {
		if strings.HasPrefix(key, "operation/") {
			continue
		}
		value, ok := after[key]
		if !ok {
			changes = append(changes, catalogPebbleChange{Key: key, Delete: true})
		} else if !bytes.Equal(old, value) {
			changes = append(changes, catalogPebbleChange{Key: key, Value: value})
		}
	}
	for key, value := range after {
		if _, ok := before[key]; !ok && !strings.HasPrefix(key, "operation/") {
			changes = append(changes, catalogPebbleChange{Key: key, Value: value})
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Key < changes[j].Key })
	return changes
}

func TestCatalogPebbleCommitSnapshotClosedComparator(t *testing.T) {
	host := newCatalog(t)
	r, rs, rw := contractCore(t, host, "R", "r", "one")
	s, ss, sw := contractCore(t, host, "S", "s", "one")
	old, oldState, oldWork := contractCore(t, host, "T", "t", "one")
	oldTarget := contractTarget(t, host, old, oldState, []graph.ContractWork{oldWork}, "snapshot-old")
	_, err := host.primary.PublishContractAttachmentsWithInputsContext(t.Context(), []storage.ContractAttachmentPublishTarget{oldTarget}, 1)
	checkContract(t, err)
	first := contractTarget(t, host, r, rs, []graph.ContractWork{rw}, "snapshot-first")
	second := contractTarget(t, host, s, ss, []graph.ContractWork{sw}, "snapshot-second")
	_, _ = baseReplacementForAttachment(t, host, rs)
	before := cloneManifest(host.manifest)
	_, err = host.primary.PublishContractAttachmentsWithInputsContext(t.Context(), []storage.ContractAttachmentPublishTarget{first}, 2)
	checkContract(t, err)
	middle := cloneManifest(host.manifest)
	_, err = host.primary.PublishContractAttachmentsWithInputsContext(t.Context(), []storage.ContractAttachmentPublishTarget{second}, 3)
	checkContract(t, err)
	current := cloneManifest(host.manifest)
	if current.Epoch != before.Epoch+2 {
		t.Fatal("fixture not two transitions beyond baseline")
	}
	for _, kind := range []string{"permitted", "route", "record", "old caller witness", "old attachment", "malformed proof", "index", "forged latest witness", "uncovered epoch", "exact revert"} {
		t.Run(kind, func(t *testing.T) {
			state, intermediate := cloneManifest(current), cloneManifest(middle)
			want := kind == "permitted" || kind == "exact revert"
			switch kind {
			case "route":
				state.Routes["unrelated"] = before.Routes["R"]
			case "record":
				state.Records["unrelated"] = catalogRecord{Revision: 1, Fingerprint: "unrelated", Value: json.RawMessage(`{}`)}
			case "old caller witness":
				for key, row := range state.Operations {
					if !row.AdapterPublication {
						row.PublishedAt++
						state.Operations[key] = row
						break
					}
				}
			case "old attachment":
				key := contractAttachmentKey(attachmentKeyOf(oldTarget.Attachment))
				row := state.Attachments[key]
				row.PublishedAt++
				state.Attachments[key] = row
			case "malformed proof":
				key := contractAttachmentKey(attachmentKeyOf(second.Attachment))
				row := state.Attachments[key]
				row.ProofDigest = digest([]byte("forged"))
				state.Attachments[key] = row
			case "index":
				state.PublishedInputs["unrelated"] = true
			case "forged latest witness":
				for key, row := range state.Operations {
					if row.Epoch == state.Epoch {
						row.PublicationDigest = "forged"
						state.Operations[key] = row
					}
				}
			case "uncovered epoch":
				for key, row := range state.Attachments {
					if row.Epoch == state.Epoch {
						row.Epoch--
						state.Attachments[key] = row
					}
				}
			case "exact revert":
				intermediate.Records["transient"] = catalogRecord{Revision: 1, Fingerprint: "transient", Value: json.RawMessage(`{}`)}
			}
			if kind == "old attachment" || kind == "malformed proof" || kind == "uncovered epoch" {
				raw, err := json.Marshal(attachmentReferences(state.Attachments))
				checkContract(t, err)
				for key, row := range state.Operations {
					if row.AdapterPublication && row.Epoch == state.Epoch {
						delete(state.Operations, key)
						row.InputDigest, row.PublicationDigest = digest(raw), digest(raw)
						row.Operation = "contract-attachments-" + row.InputDigest
						state.Operations[row.Operation] = row
						break
					}
				}
			}
			opts := pebbleSpikeOptions(vfs.NewMem())
			opts.Compare = func(a, b catalogPebbleState) bool {
				return host.onlyAddedAttachments(pebbleSpikeDecode(t, a), pebbleSpikeDecode(t, b))
			}
			opts.Validate = func(s catalogPebbleState) error { return validateManifest(pebbleSpikeDecode(t, s)) }
			n, err := openCatalogPebbleAdapter("catalog", opts, &catalogPebbleState{Epoch: before.Epoch, Rows: pebbleSpikeEncode(t, before)})
			checkContract(t, err)
			defer func() { checkContract(t, n.close()) }()
			pending, err := n.begin()
			checkContract(t, err)
			pebbleSpikePublish(t, n, "first", pebbleSpikeDiff(n.rows, pebbleSpikeEncode(t, intermediate))...)
			if kind == "exact revert" && host.onlyAddedAttachments(before, pebbleSpikeDecode(t, pebbleSpikeState(t, n))) {
				t.Fatal("intermediate edit unexpectedly accepted")
			}
			pebbleSpikePublish(t, n, "second", pebbleSpikeDiff(n.rows, pebbleSpikeEncode(t, state))...)
			if got := host.onlyAddedAttachments(before, state); got != want {
				t.Fatalf("closed comparator oracle=%v want=%v", got, want)
			}
			oldRows, oldEpoch := pebbleSpikeRows(n), n.header.Epoch
			_, err = pending.publish(t.Context(), catalogPebbleRequest{Operation: "pending", InputDigest: "pending", Changes: []catalogPebbleChange{{Key: "manifest/Records/\"pending\"", Value: []byte(`{"revision":1,"fingerprint":"pending","value":{}}`)}}})
			if want {
				checkContract(t, err)
				checkContract(t, opts.Validate(pebbleSpikeState(t, n)))
			} else if !errors.Is(err, storage.ErrCatalogStaleGuard) || !reflect.DeepEqual(oldRows, pebbleSpikeRows(n)) || n.header.Epoch != oldEpoch {
				t.Fatalf("guard error/state=%v", err)
			}
			if n.counts.Scans != 1 {
				t.Fatalf("baseline scans=%d", n.counts.Scans)
			}
			pebbleSpikeSnapshots(t, n, 0)
		})
	}
}

// Only the WAL sync is delayed. The engine remains responsible for the real
// write, sync and crash clone; these channels are deterministic observation points.
type pebbleSpikeSyncFS struct {
	vfs.FS
	enabled     atomic.Bool
	before      chan struct{}
	allowSync   chan struct{}
	after       chan struct{}
	allowReturn chan struct{}
	once        sync.Once
}
type pebbleSpikeSyncFile struct {
	vfs.File
	fs  *pebbleSpikeSyncFS
	wal bool
}

func (f *pebbleSpikeSyncFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	file, err := f.FS.Create(name, category)
	if err != nil {
		return nil, err
	}
	return &pebbleSpikeSyncFile{File: file, fs: f, wal: strings.HasSuffix(name, ".log")}, nil
}
func (f *pebbleSpikeSyncFile) Sync() error {
	if f.wal && f.fs.enabled.Load() {
		first := false
		f.fs.once.Do(func() { first = true })
		if first {
			close(f.fs.before)
			<-f.fs.allowSync
			err := f.File.Sync()
			close(f.fs.after)
			<-f.fs.allowReturn
			return err
		}
	}
	return f.File.Sync()
}
func (f *pebbleSpikeSyncFile) SyncData() error                   { return f.Sync() }
func (f *pebbleSpikeSyncFile) SyncTo(length int64) (bool, error) { return true, f.Sync() }

func TestCatalogPebbleCommitNativeCrashAndAdmission(t *testing.T) {
	mem := vfs.NewCrashableMem()
	fs := &pebbleSpikeSyncFS{FS: mem, before: make(chan struct{}), allowSync: make(chan struct{}), after: make(chan struct{}), allowReturn: make(chan struct{})}
	rows := map[string][]byte{"route": []byte("old"), "record": []byte("old"), "witness": []byte("old")}
	c := pebbleSpikeOpen(t, fs, rows)
	release := func(ch chan struct{}) {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
	pin, err := c.pin([]string{"route", "record", "witness"})
	checkContract(t, err)
	var selector chan *catalogPebblePin
	defer func() {
		// Release the writer before releasing pins that acquire its mutex.
		release(fs.allowSync)
		release(fs.allowReturn)
		if selector != nil {
			selected := <-selector
			if selected != nil {
				selected.release()
			}
		}
		pin.release()
	}()
	p, err := c.begin()
	checkContract(t, err)
	fs.enabled.Store(true)
	committed := make(chan error, 1)
	go func() {
		_, err := p.publish(t.Context(), catalogPebbleRequest{Operation: "linked", InputDigest: "linked", Changes: []catalogPebbleChange{{Key: "route", Value: []byte("new")}, {Key: "record", Value: []byte("new")}, {Key: "witness", Value: []byte("new")}}, Result: []byte("new")})
		committed <- err
	}()
	// A missing Sync must fail, not hang this test or inherit the package timeout.
	wait := func(ch <-chan struct{}, label string) {
		t.Helper()
		select {
		case <-ch:
		case err := <-committed:
			t.Fatalf("commit returned before %s: %v", label, err)
		case <-time.After(10 * time.Second):
			t.Fatalf("no %s", label)
		}
	}
	wait(fs.before, "WAL sync")
	verify := func(clone *vfs.MemFS, want string, epoch uint64) {
		t.Helper()
		n, err := openCatalogPebbleAdapter("catalog", pebbleSpikeOptions(clone), nil)
		checkContract(t, err)
		defer func() { checkContract(t, n.close()) }()
		for _, key := range []string{"route", "record", "witness"} {
			if string(n.rows[key]) != want {
				t.Fatalf("torn native linked state: %s=%q want=%s", key, n.rows[key], want)
			}
		}
		if n.header.Epoch != epoch {
			t.Fatalf("epoch=%d want=%d", n.header.Epoch, epoch)
		}
		if epoch == 2 {
			out, err := catalogPebbleReadOutcome(n.rows, catalogPebbleResultKey("linked"), 2)
			checkContract(t, err)
			if string(out.Value) != "new" {
				t.Fatal("linked result missing")
			}
		}
	}
	verify(mem.CrashClone(vfs.CrashCloneCfg{}), "old", 1)
	selector = make(chan *catalogPebblePin, 1)
	go func() {
		p, err := c.pin([]string{"route"})
		if err != nil {
			selector <- nil
		} else {
			selector <- p
		}
	}()
	close(fs.allowSync)
	wait(fs.after, "sync effect")
	verify(mem.CrashClone(vfs.CrashCloneCfg{}), "new", 2)
	if c.header.Epoch != 1 || string(pin.rows["route"]) != "old" {
		t.Fatal("RAM/pinned reader advanced before Sync return")
	}
	select {
	case selected := <-selector:
		selector = nil
		if selected != nil {
			selected.release()
		}
		t.Fatal("selector escaped writer exclusion before Sync return")
	default:
	}
	close(fs.allowReturn)
	checkContract(t, <-committed)
	selected := <-selector
	selector = nil
	if selected == nil || string(selected.rows["route"]) != "new" {
		t.Fatal("selector did not admit complete new state")
	}
	selected.release()
	pin.release()
	pebbleSpikeSnapshots(t, c, 0)
}

func TestCatalogPebbleCommitErrorFSFatalAndReopen(t *testing.T) {
	if root := os.Getenv("GX_PEBBLE_ERROR_CHILD"); root != "" {
		var enabled atomic.Bool
		kind := os.Getenv("GX_PEBBLE_ERROR_KIND")
		fs := errorfs.Wrap(vfs.Default, errorfs.InjectorFunc(func(op errorfs.Op) error {
			write := kind == "write" && op.Kind == errorfs.OpFileWrite
			sync := kind == "sync" && (op.Kind == errorfs.OpFileSync || op.Kind == errorfs.OpFileSyncData || op.Kind == errorfs.OpFileSyncTo)
			if enabled.Load() && strings.HasSuffix(op.Path, ".log") && (write || sync) {
				return errorfs.ErrInjected
			}
			return nil
		}))
		c, err := openCatalogPebbleAdapter(filepath.Join(root, "catalog"), pebbleSpikeOptions(fs), nil)
		checkContract(t, err)
		p, err := c.begin()
		checkContract(t, err)
		enabled.Store(true)
		_, err = p.publish(t.Context(), catalogPebbleRequest{Operation: "uncertain", InputDigest: "uncertain", Changes: []catalogPebbleChange{{Key: "route", Value: []byte("new")}, {Key: "record", Value: []byte("new")}, {Key: "witness", Value: []byte("new")}}, Result: []byte("new")})
		t.Fatalf("default Pebble fatal unexpectedly returned: %v", err)
	}
	for _, kind := range []string{"write", "sync"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			c, err := openCatalogPebbleAdapter(filepath.Join(root, "catalog"), pebbleSpikeOptions(vfs.Default), &catalogPebbleState{Epoch: 1, Rows: map[string][]byte{"route": []byte("old"), "record": []byte("old"), "witness": []byte("old")}})
			checkContract(t, err)
			checkContract(t, c.close())
			cmd := exec.Command(os.Args[0], "-test.run=^TestCatalogPebbleCommitErrorFSFatalAndReopen$", "-test.v")
			cmd.Env = append(os.Environ(), "GX_PEBBLE_ERROR_CHILD="+root, "GX_PEBBLE_ERROR_KIND="+kind)
			output, err := cmd.CombinedOutput()
			var exited *exec.ExitError
			if !errors.As(err, &exited) || exited.ExitCode() != 1 || !bytes.Contains(output, []byte("fatal commit error")) || !bytes.Contains(output, []byte("injected error")) {
				t.Fatalf("not the native fatal path: %v\n%s", err, output)
			}
			c, err = openCatalogPebbleAdapter(filepath.Join(root, "catalog"), pebbleSpikeOptions(vfs.Default), nil)
			checkContract(t, err)
			defer func() { checkContract(t, c.close()) }()
			want := string(c.rows["route"])
			if want != "old" && want != "new" {
				t.Fatalf("state=%q", want)
			}
			for _, key := range []string{"record", "witness"} {
				if string(c.rows[key]) != want {
					t.Fatal("fatal recovery exposed a mixed linked update")
				}
			}
			if want == "new" {
				if _, err = catalogPebbleReadOutcome(c.rows, catalogPebbleResultKey("uncertain"), 2); err != nil {
					t.Fatal(err)
				}
			} else if _, ok := c.rows[catalogPebbleResultKey("uncertain")]; ok {
				t.Fatal("old vector gained a new result")
			}
			t.Logf("native %s fatal exited; reopen recovered complete %s state", kind, want)
		})
	}
}

type pebbleSpikeCloseFS struct {
	vfs.FS
	fail    atomic.Bool
	failure error
}
type pebbleSpikeCloseFile struct {
	vfs.File
	owner *pebbleSpikeCloseFS
}

func (fs *pebbleSpikeCloseFS) OpenDir(name string) (vfs.File, error) {
	file, err := fs.FS.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return &pebbleSpikeCloseFile{File: file, owner: fs}, nil
}
func (file *pebbleSpikeCloseFile) Close() error {
	err := file.File.Close()
	if file.owner.fail.Swap(false) {
		return errors.Join(err, file.owner.failure)
	}
	return err
}
