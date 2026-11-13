//go:build darwin || linux

package store_pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/storage"
)

func pebbleSpikeCohort(t *testing.T) (*catalog, catalogManifest, catalogManifest, sealedReference, sealedReference) {
	t.Helper()
	host := newCatalog(t)
	r0, _ := recoveryVector(t, host, "0")
	beforeOld := cloneManifest(host.manifest)
	r := startBuild(t, host, requestFor(host, "R1", "R1"), "R1")
	req := requestFor(host, "S1", "S1")
	req.Inputs.Version.Repository = "repository-S"
	req.Inputs.Version.View = "checkout-S"
	s := startBuild(t, host, req, "S1")
	sr := sealBuild(t, host, s)
	rr := sealBuild(t, host, r)
	p, err := host.prepare(t.Context(), sr, publicationChanges{Routes: map[string]versionRef{}, Records: map[string]catalogRecord{}}, physicalPublication)
	checkContract(t, err)
	checkContract(t, p.Publish(t.Context(), 3))
	before := cloneManifest(host.manifest)
	m := cloneManifest(before)
	m.Epoch++
	m.Predecessor = host.pointer.Active
	m.Versions = map[string]sealedReference{r.Version.key(): rr.reference, s.Version.key(): sr.reference}
	m.SealedGenerations[rr.reference.Generation] = rr.reference
	m.Routes = map[string]versionRef{"checkout-A": r.Version, "checkout-S": s.Version}
	m.Records["guarded"] = catalogRecord{Revision: 2, Fingerprint: "new", Value: json.RawMessage(`{"value":"new"}`)}
	witness := operationWitness{Operation: "cohort", InputDigest: rr.reference.InputDigest, PublicationDigest: rr.reference.InputDigest, Epoch: m.Epoch, Predecessor: m.Predecessor, Versions: map[string]versionRef{r.Version.key(): r.Version, s.Version.key(): s.Version}}
	retainOperationWitness(&m, witness)
	checkContract(t, validateManifest(m))
	oldRef := beforeOld.Versions[r0.Version.key()]
	return host, before, m, rr.reference, oldRef
}

func pebbleSpikeDomainOptions(t *testing.T, host *catalog) catalogPebbleOptions {
	t.Helper()
	opts := pebbleSpikeOptions(vfs.Default)
	opts.Validate = func(s catalogPebbleState) error {
		m := pebbleSpikeDecode(t, s)
		if err := validateManifest(m); err != nil {
			return err
		}
		// Every startup validation gets a fresh cache, like a fresh owner.
		checker := &catalog{root: host.root, opts: host.opts}
		return checker.validateRecoverySelection(m)
	}
	opts.Compare = func(a, b catalogPebbleState) bool {
		return host.onlyAddedAttachments(pebbleSpikeDecode(t, a), pebbleSpikeDecode(t, b))
	}
	return opts
}

func pebbleSpikeRawRows(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	db, err := pebble.Open(dir, &pebble.Options{ErrorIfNotExists: true})
	checkContract(t, err)
	defer func() { checkContract(t, db.Close()) }()
	iter, err := db.NewIter(nil)
	checkContract(t, err)
	defer iter.Close()
	rows := map[string][]byte{}
	for iter.First(); iter.Valid(); iter.Next() {
		rows[string(iter.Key())] = bytes.Clone(iter.Value())
	}
	checkContract(t, iter.Error())
	return rows
}

func TestCatalogPebbleCommitWholePredecessorAndRefusals(t *testing.T) {
	for _, kind := range []string{"missing", "short", "checksum", "shared", "operational", "malformed", "unsupported", "no-previous", "missing-before", "corrupt-header", "missing-catalog"} {
		t.Run(kind, func(t *testing.T) {
			host, before, current, bad, old := pebbleSpikeCohort(t)
			dir := filepath.Join(t.TempDir(), "catalog")
			opts := pebbleSpikeDomainOptions(t, host)
			initial := before
			if kind == "no-previous" {
				initial = current
			}
			c, err := openCatalogPebbleAdapter(dir, opts, &catalogPebbleState{Epoch: initial.Epoch, Rows: pebbleSpikeEncode(t, initial)})
			checkContract(t, err)
			if kind != "no-previous" {
				pebbleSpikePublish(t, c, "cohort", pebbleSpikeDiff(c.rows, pebbleSpikeEncode(t, current))...)
			}
			suspect := c.header.Epoch
			checkContract(t, c.close())
			object := filepath.Join(host.root, "objects", bad.Seal)
			switch kind {
			case "missing", "shared", "no-previous":
				checkContract(t, os.RemoveAll(filepath.Join(object, "graph")))
				if kind == "shared" {
					checkContract(t, os.RemoveAll(filepath.Join(host.root, "objects", old.Seal, "graph")))
				}
			case "short":
				checkContract(t, os.WriteFile(filepath.Join(object, "seal.json"), []byte(`{"format":`), 0600))
			case "checksum":
				raw, err := os.ReadFile(filepath.Join(object, "seal.json"))
				checkContract(t, err)
				checkContract(t, os.WriteFile(filepath.Join(object, "seal.json"), append(raw, ' '), 0600))
			case "operational":
				checkContract(t, os.Chmod(object, 0))
				defer func() { checkContract(t, os.Chmod(object, 0700)) }()
			case "malformed", "unsupported":
				raw := []byte(`{"format":`)
				if kind == "unsupported" {
					var seal baseSeal
					_, err := readJSON(filepath.Join(object, "seal.json"), &seal)
					checkContract(t, err)
					seal.Format--
					raw, err = json.Marshal(seal)
					checkContract(t, err)
				}
				replacement := bad
				replacement.Seal = digest(raw)
				checkContract(t, os.WriteFile(filepath.Join(object, "seal.json"), raw, 0600))
				checkContract(t, os.Rename(object, filepath.Join(host.root, "objects", replacement.Seal)))
				// Deliberately construct a checksum-valid external locator to malformed
				// content. This is not native DB corruption and must not fall back.
				current.Versions[replacement.Version.key()] = replacement
				current.SealedGenerations[replacement.Generation] = replacement
				db, err := pebble.Open(dir, &pebble.Options{})
				checkContract(t, err)
				batch := db.NewBatch()
				for _, ch := range pebbleSpikeDiff(pebbleSpikeEncode(t, pebbleSpikeDecode(t, pebbleSpikeState(t, c))), pebbleSpikeEncode(t, current)) {
					checkContract(t, batch.Set([]byte("d/"+ch.Key), ch.Value, nil))
				}
				checkContract(t, persistence.CommitMetadata(batch))
				checkContract(t, batch.Close())
				checkContract(t, db.Close())
			case "missing-before", "corrupt-header":
				checkContract(t, os.RemoveAll(filepath.Join(object, "graph")))
				db, err := pebble.Open(dir, &pebble.Options{})
				checkContract(t, err)
				batch := db.NewBatch()
				if kind == "missing-before" {
					checkContract(t, batch.Delete([]byte("b"), nil))
				} else {
					header := c.header
					header.Format++
					raw, err := json.Marshal(header)
					checkContract(t, err)
					checkContract(t, batch.Set([]byte("h"), raw, nil))
				}
				checkContract(t, persistence.CommitMetadata(batch))
				checkContract(t, batch.Close())
				checkContract(t, db.Close())
			case "missing-catalog":
				checkContract(t, os.RemoveAll(dir))
			}
			var stored map[string][]byte
			if kind != "missing-catalog" {
				stored = pebbleSpikeRawRows(t, dir)
			}
			var warnings bytes.Buffer
			previousLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&warnings, &slog.HandlerOptions{Level: slog.LevelWarn})))
			defer slog.SetDefault(previousLogger)
			opened, err := openCatalogPebbleAdapter(dir, opts, nil)
			wantFallback := kind == "missing" || kind == "short" || kind == "checksum"
			if !wantFallback {
				if opened != nil {
					checkContract(t, opened.close())
				}
				if err == nil {
					t.Fatal("unproven fallback accepted")
				}
				if kind != "missing-catalog" && !reflect.DeepEqual(stored, pebbleSpikeRawRows(t, dir)) {
					t.Fatal("refused fallback mutated metadata")
				}
				if warnings.Len() != 0 {
					t.Fatal("refused fallback warned as recovered")
				}
				return
			}
			checkContract(t, err)
			restored := pebbleSpikeDecode(t, pebbleSpikeState(t, opened))
			if !reflect.DeepEqual(restored.Routes, before.Routes) || !reflect.DeepEqual(restored.Versions, before.Versions) || !reflect.DeepEqual(restored.Records, before.Records) || !reflect.DeepEqual(restored.Operations, before.Operations) {
				t.Fatal("fallback mixed route/record/witness vectors")
			}
			if opened.header.Epoch != suspect+1 || opened.header.Previous != 0 || len(opened.before) != 0 {
				t.Fatal("fallback did not make a new epoch or retained suspect predecessor")
			}
			pin, err := opened.pin([]string{"manifest/scalars"})
			checkContract(t, err)
			if pin.witness.RecoveredFrom != suspect {
				t.Fatal("fallback query omitted freshness witness")
			}
			pin.release()
			if strings.Count(warnings.String(), "store_pebble recovered previous publication; derived data may be stale") != 1 {
				t.Fatalf("warning=%s", warnings.String())
			}
			checkContract(t, opened.close())
			reopened, err := openCatalogPebbleAdapter(dir, opts, nil)
			checkContract(t, err)
			checkContract(t, reopened.close())
			if strings.Count(warnings.String(), "derived data may be stale") != 1 {
				t.Fatal("reopen repeated fallback")
			}
		})
	}
}

func TestCatalogPebbleCommitAllFaultBoundariesAndLostReply(t *testing.T) {
	for stopIndex, point := range baseFaultPoints {
		t.Run(point, func(t *testing.T) {
			host := newCatalog(t)
			mem := vfs.NewCrashableMem()
			n := pebbleSpikeOpen(t, mem, map[string][]byte{"route": []byte("old"), "record": []byte("old"), "witness": []byte("old")})
			req := requestFor(host, "external-work", "new")
			raw, err := json.Marshal(req)
			checkContract(t, err)
			pebbleSpikePublish(t, n, "reserve", catalogPebbleChange{Key: "attempt/" + req.Operation, Value: raw})
			// The native reservation is already durable before Begin creates any
			// private payload files. It survives every external fault as orphan ID.
			clone := mem.CrashClone(vfs.CrashCloneCfg{})
			reservation, err := openCatalogPebbleAdapter("catalog", pebbleSpikeOptions(clone), nil)
			checkContract(t, err)
			if !bytes.Equal(reservation.rows["attempt/"+req.Operation], raw) {
				t.Fatal("attempt not synced before external work")
			}
			checkContract(t, reservation.close())
			seen := []string{}
			stop := errors.New("stop at " + point)
			hook := func(name string) error {
				seen = append(seen, name)
				if name == point {
					return &faultStop{stop}
				}
				return nil
			}
			host.opts.faultHook = hook
			n.opts.Fault = hook
			p, beginErr := n.begin()
			checkContract(t, beginErr)
			b := startBuild(t, host, req, "new")
			sealed, err := host.Seal(t.Context(), b)
			request := catalogPebbleRequest{Operation: "select", InputDigest: "select", Expected: p.token, Changes: []catalogPebbleChange{{Key: "route", Value: []byte("new")}, {Key: "record", Value: []byte("new")}, {Key: "witness", Value: []byte("new")}}, Result: []byte("original-result")}
			if err == nil {
				if sealed == nil {
					t.Fatal("selection lacks sealed inventory")
				}
				_, err = p.publish(t.Context(), request)
			} else {
				p.release()
			}
			if !errors.Is(err, stop) || !slices.Equal(seen, baseFaultPoints[:stopIndex+1]) {
				t.Fatalf("fault/order=%v seen=%v", err, seen)
			}
			pebbleSpikeSnapshots(t, n, 0)
			if string(n.rows["route"]) != "old" {
				t.Fatal("fault admitted pending state")
			}
			if stopIndex >= 13 {
				if !n.uncertain.Load() {
					t.Fatal("post-Sync error did not fence admission")
				}
				if _, err = n.pin([]string{"route"}); err == nil {
					t.Fatal("uncertain owner admitted a selector")
				}
				if _, err = n.begin(); err == nil {
					t.Fatal("uncertain owner admitted mutation")
				}
			}
			recovered, err := openCatalogPebbleAdapter("catalog", pebbleSpikeOptions(mem.CrashClone(vfs.CrashCloneCfg{})), nil)
			checkContract(t, err)
			defer func() { checkContract(t, recovered.close()) }()
			want := "old"
			if stopIndex >= 13 {
				want = "new"
			}
			for _, key := range []string{"route", "record", "witness"} {
				if string(recovered.rows[key]) != want {
					t.Fatalf("%s=%q want=%s", key, recovered.rows[key], want)
				}
			}
			if stopIndex >= 13 {
				before := pebbleSpikeRows(recovered)
				result, err := recovered.publish(t.Context(), request)
				checkContract(t, err)
				if string(result.Value) != "original-result" || !reflect.DeepEqual(before, pebbleSpikeRows(recovered)) {
					t.Fatal("lost-reply replay changed result/state")
				}
			}
			t.Logf("recovery class=%s selected=%s", func() string {
				if stopIndex < 7 {
					return point
				}
				if stopIndex < 13 {
					return "pre-commit"
				}
				return "post-sync"
			}(), want)
		})
	}
}

func TestCatalogPebbleCommitForgedTokenDoesNotReleaseAnotherBaseline(t *testing.T) {
	c := pebbleSpikeOpen(t, vfs.NewMem(), map[string][]byte{"route": []byte("old")})
	p, err := c.begin()
	checkContract(t, err)
	token := p.token
	token.Owner = "forged"
	_, err = c.publish(context.Background(), catalogPebbleRequest{Operation: "forged", InputDigest: "forged", Expected: token, Changes: []catalogPebbleChange{{Key: "route", Value: []byte("new")}}})
	if !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatalf("forged token=%v", err)
	}
	pebbleSpikeSnapshots(t, c, 1)
	p.release()
	pebbleSpikeSnapshots(t, c, 0)
}

func TestCatalogPebbleCommitLockLifetimeThroughPinsAndAlias(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "nested", "catalog")
	opts := pebbleSpikeOptions(vfs.Default)
	c, err := openCatalogPebbleAdapter(dir, opts, &catalogPebbleState{Epoch: 1, Rows: map[string][]byte{"route": []byte("old")}})
	checkContract(t, err)
	alias := filepath.Join(root, "alias")
	checkContract(t, os.Symlink(dir, alias))
	pin, err := c.pin([]string{"route"})
	checkContract(t, err)
	if err = c.close(); !errors.Is(err, storage.ErrPayloadGenerationInUse) {
		t.Fatal("pin did not retain owner")
	}
	other, err := openCatalogPebbleAdapter(alias, opts, nil)
	if other != nil {
		checkContract(t, other.close())
	}
	if err == nil {
		t.Fatal("alias opened while external pin retained owner lock")
	}
	checkContract(t, c.reopen()) // The same owner lock stays held across DB reopen.
	other, err = openCatalogPebbleAdapter(alias, opts, nil)
	if other != nil {
		checkContract(t, other.close())
	}
	if err == nil {
		t.Fatal("alias opened after DB reopen released owner lock")
	}
	pin.release()
	checkContract(t, c.close())
	other, err = openCatalogPebbleAdapter(alias, opts, nil)
	checkContract(t, err)
	checkContract(t, other.close())
}

func TestCatalogPebbleCommitE0QueriesKeepRealImmutablePayload(t *testing.T) {
	host, before, current, _, _ := pebbleSpikeCohort(t)
	c, err := openCatalogPebbleAdapter(filepath.Join(t.TempDir(), "catalog"), pebbleSpikeDomainOptions(t, host), &catalogPebbleState{Epoch: before.Epoch, Rows: pebbleSpikeEncode(t, before)})
	checkContract(t, err)
	readers := []*store{}
	pins := []*catalogPebblePin{}
	defer func() {
		for _, reader := range readers {
			checkContract(t, reader.Close())
		}
		for _, pin := range pins {
			pin.release()
		}
		checkContract(t, c.close())
	}()
	selectReader := func(route string) (*store, *catalogPebblePin) {
		routeJSON, err := json.Marshal(route)
		checkContract(t, err)
		routeKey := "manifest/Routes/" + string(routeJSON)
		var version versionRef
		checkContract(t, json.Unmarshal(c.rows[routeKey], &version))
		versionJSON, err := json.Marshal(version.key())
		checkContract(t, err)
		versionKey := "manifest/Versions/" + string(versionJSON)
		pin, err := c.pin([]string{routeKey, versionKey})
		checkContract(t, err)
		pins = append(pins, pin)
		var reference sealedReference
		checkContract(t, json.Unmarshal(pin.rows[versionKey], &reference))
		reader, err := openSealedBase(filepath.Join(host.root, "objects", reference.Seal, "graph"))
		checkContract(t, err)
		readers = append(readers, reader)
		return reader, pin
	}
	r0, rpin := selectReader("checkout-A")
	s0, spin := selectReader("checkout-S")
	pebbleSpikePublish(t, c, "cohort", pebbleSpikeDiff(c.rows, pebbleSpikeEncode(t, current))...)
	pebbleSpikePublish(t, c, "unrelated", catalogPebbleChange{Key: "manifest/Records/\"other\"", Value: []byte(`{"revision":1,"fingerprint":"other","value":{}}`)})
	if r0.GetNode("R:a").Name != "R0" || s0.GetNode("R:a").Name != "S0" || rpin.witness.Epoch != before.Epoch || spin.witness.Epoch != before.Epoch {
		t.Fatal("E0 real queries changed across E1 and unrelated C")
	}
	r1, _ := selectReader("checkout-A")
	s1, _ := selectReader("checkout-S")
	if r1.GetNode("R:a").Name != "R1" || s1.GetNode("R:a").Name != "S1" {
		t.Fatal("new selectors did not see the complete new payload cohort")
	}
}
