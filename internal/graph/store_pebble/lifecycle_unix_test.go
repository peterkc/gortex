//go:build darwin || linux

package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

var baseFaultPoints = []string{
	"payload_write", "payload_sync", "seal_write", "seal_sync", "seal_dir_sync",
	"inventory_rename", "inventory_parent_sync", "manifest_write", "manifest_sync",
	"manifest_rename", "catalog_dir_sync", "pointer_write", "pointer_sync",
	"pointer_replace", "pointer_parent_sync",
}

func newCatalog(t *testing.T) *catalog {
	t.Helper()
	c, err := openCatalog(filepath.Join(t.TempDir(), "store"), catalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	return c
}
func requestFor(c *catalog, operation, version string) baseBuildRequest {
	return baseBuildRequest{Operation: operation, Inputs: baseInputs{
		Version:        versionRef{Repository: "repository-R", View: "checkout-A", Version: version},
		SourceManifest: "source-" + version, Fingerprints: map[string]string{"a.go": "bytes-" + version},
		LowerViewFingerprint: "none", Dependencies: map[string]versionRef{}, ConfigRecipe: "config-1",
		ExtractorRecipes: map[string]string{"go": "extractor-1"}, ResolverRecipe: "resolver-1",
		SourceProvenance: "commit-" + version, RequiredCapabilities: []string{"graph"}, MasksFingerprint: "none",
	}, Expected: catalogGuard{Manifest: c.pointer.Active, Records: map[string]recordGuard{}}}
}
func startBuild(t *testing.T, c *catalog, request baseBuildRequest, name string) *baseBuild {
	t.Helper()
	b, err := c.Begin(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	a := node("R:a", name, "a.go", "R", "go", graph.KindFunction)
	z := node("R:z", "Target", "z.go", "R", "go", graph.KindFunction)
	e := edge(a.ID, z.ID)
	e.CrossRepo = false
	if err := b.Store.(*store).AddBatchChecked([]*graph.Node{z, a}, []*graph.Edge{e}); err != nil {
		t.Fatal(err)
	}
	return b
}
func sealBuild(t *testing.T, c *catalog, b *baseBuild) *sealedBase {
	t.Helper()
	sealed, err := c.Seal(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}
func changesFor(version versionRef) publicationChanges {
	return publicationChanges{Routes: map[string]versionRef{"checkout-A": version}, Records: map[string]catalogRecord{}}
}
func publishBuild(t *testing.T, c *catalog, b *baseBuild, changes publicationChanges) *sealedBase {
	t.Helper()
	sealed := sealBuild(t, c, b)
	publication, err := c.Prepare(context.Background(), sealed, changes)
	if err != nil {
		t.Fatal(err)
	}
	if err = publication.Publish(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	return sealed
}
func mustPin(t *testing.T, c *catalog) *pinnedBase {
	t.Helper()
	pin, err := c.Open(context.Background(), "checkout-A")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pin.Release(); err != nil {
			t.Error(err)
		}
	})
	return pin
}
func wantKind(t *testing.T, err error, kind errorKind) {
	t.Helper()
	var typed *lifecycleError
	if !errors.As(err, &typed) || typed.Kind != kind {
		t.Fatalf("error=%v, want kind %q", err, kind)
	}
}
func fileNames(t *testing.T, root string) []string {
	t.Helper()
	var names []string
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		parts := strings.Split(relative, "/")
		// Pebble owns these DB directories and removes obsolete files after open.
		// Keep every catalog-owned path, including temporary and unexpected files.
		if entry.IsDir() && (relative == "primary" || len(parts) == 3 &&
			(parts[0] == "builds" && parts[2] == "private" || parts[0] == "objects" && parts[2] == "graph")) {
			return filepath.SkipDir
		}
		if !entry.IsDir() {
			names = append(names, relative)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(names)
	return names
}
func catalogState(t *testing.T, c *catalog) string {
	t.Helper()
	raw, err := json.Marshal(struct {
		Pointer  currentPointer
		Manifest catalogManifest
	}{c.pointer, c.manifest})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestBuildSealPublishOpenBase(t *testing.T) {
	c := newCatalog(t)
	req0 := requestFor(c, "build-E0", "V0")
	b0 := startBuild(t, c, req0, "Before")
	publishBuild(t, c, b0, changesFor(b0.Version))
	old := mustPin(t, c)
	b1 := startBuild(t, c, requestFor(c, "build-E1", "V1"), "After")
	publishBuild(t, c, b1, changesFor(b1.Version))
	current := mustPin(t, c)
	if old.Version != req0.Inputs.Version || old.Epoch != 1 || current.Version != b1.Version || current.Epoch != 2 || current.Manifest == old.Manifest {
		t.Fatal("O mixed publication identities")
	}
	for _, sample := range []struct {
		pin  *pinnedBase
		name string
	}{{old, "Before"}, {current, "After"}} {
		if got := sample.pin.Reader.GetNode("R:a"); got == nil || got.Name != sample.name {
			t.Fatalf("pinned node=%v, want %s", got, sample.name)
		}
		wantIDs(t, sample.pin.Reader.FindNodesByName(sample.name), "R:a")
		if len(sample.pin.Reader.GetOutEdges("R:a")) != 1 || len(sample.pin.Reader.GetInEdges("R:z")) != 1 {
			t.Fatal("pinned adjacency is incomplete")
		}
		if !slices.Equal(sample.pin.Capabilities, []string{"graph"}) || sample.pin.Witness.Epoch != sample.pin.Epoch {
			t.Fatal("pin omitted its bounded capability/operation status")
		}
	}
	witness, err := c.Operation(context.Background(), "build-E1")
	if err != nil || witness.Epoch != 2 || witness.Predecessor != old.Manifest || witness.Versions[b1.Version.key()] != b1.Version {
		t.Fatalf("completion witness=%+v, err=%v", witness, err)
	}
	wantKind(t, c.Close(), retained)
	if err := old.Release(); err != nil {
		t.Fatal(err)
	}
	if err := current.Release(); err != nil {
		t.Fatal(err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openCatalog(c.root, catalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	pin := mustPin(t, reopened)
	if pin.Reader.GetNode("R:a").Name != "After" || pin.Epoch != 2 {
		t.Fatal("clean reopen did not retain E1")
	}
	// Lost reply/repeat finds the durable attempt, never a new editable version.
	completed, err := reopened.Begin(context.Background(), b1.attempt.record.Request)
	if err != nil || completed.Store != nil || completed.Completed == nil || !reflect.DeepEqual(completed.Completed, witness) {
		t.Fatalf("completed replay=%+v err=%v", completed, err)
	}
}

func TestCatalogStaleMultiRecordGuardChangesNothing(t *testing.T) {
	c2 := newCatalog(t)
	req0 := requestFor(c2, "initial", "V0")
	req0.Expected.Records = map[string]recordGuard{"tracking": {}, "index": {}}
	base := startBuild(t, c2, req0, "Before")
	initial := changesFor(base.Version)
	initial.Records = map[string]catalogRecord{"tracking": {Revision: 1, Fingerprint: "tracking-0", Value: json.RawMessage(`{"enabled":true}`)}, "index": {Revision: 1, Fingerprint: "index-0", Value: json.RawMessage(`{"source":"V0"}`)}}
	publishBuild(t, c2, base, initial)
	for _, test := range []struct{ key, field string }{{"tracking", "fingerprint"}, {"index", "fingerprint"}, {"tracking", "revision"}, {"index", "revision"}} {
		badKey, name := test.key, test.key+"-"+test.field
		t.Run(name, func(t *testing.T) {
			req := requestFor(c2, "stale-"+name, "V1-"+name)
			req.Expected.Records = map[string]recordGuard{"tracking": {Revision: 1, Fingerprint: "tracking-0"}, "index": {Revision: 1, Fingerprint: "index-0"}}
			guard := req.Expected.Records[badKey]
			if test.field == "fingerprint" {
				guard.Fingerprint = "stale"
			} else {
				guard.Revision++
			}
			req.Expected.Records[badKey] = guard
			b := startBuild(t, c2, req, "Rejected")
			candidate := sealBuild(t, c2, b)
			changes := changesFor(b.Version)
			changes.Records = map[string]catalogRecord{"tracking": {Revision: 2, Fingerprint: "tracking-1", Value: json.RawMessage(`{"enabled":false}`)}, "index": {Revision: 2, Fingerprint: "index-1", Value: json.RawMessage(`{"source":"V1"}`)}}
			changedRecord := changes.Records[badKey]
			changedRecord.Revision = guard.Revision + 1
			changes.Records[badKey] = changedRecord
			p, err := c2.Prepare(context.Background(), candidate, changes)
			if err != nil {
				t.Fatal(err)
			}
			beforeState, beforeFiles := catalogState(t, c2), fileNames(t, c2.root)
			err = p.Publish(context.Background(), 200)
			wantKind(t, err, staleGuard)
			if !errors.Is(err, storage.ErrCatalogStaleGuard) || beforeState != catalogState(t, c2) || !slices.Equal(beforeFiles, fileNames(t, c2.root)) {
				t.Fatal("a stale record guard changed catalog state or files")
			}
			if mustPin(t, c2).Reader.GetNode("R:a").Name != "Before" {
				t.Fatal("stale transition changed active graph")
			}
		})
	}
}

func TestPrivateBuildIsNotServable(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "private", "V1"), "Private")
	if _, err := c.Open(context.Background(), "checkout-A"); err == nil {
		t.Fatal("private output became servable")
	}
	before := catalogState(t, c)
	fake := &sealedBase{owner: c, attempt: b.attempt}
	if _, err := c.Prepare(context.Background(), fake, changesFor(b.Version)); err == nil {
		t.Fatal("unsealed publish accepted")
	}
	if _, err := c.Prepare(context.Background(), nil, changesFor(b.Version)); err == nil {
		t.Fatal("absent seal accepted")
	}
	if before != catalogState(t, c) {
		t.Fatal("unsealed attempt changed catalog")
	}
	var pointer currentPointer
	if _, err := readJSON(filepath.Join(c.root, "current"), &pointer); err != nil || pointer.Active != "" {
		t.Fatalf("private output changed the empty current pointer: %+v %v", pointer, err)
	}
}
func TestSealedAndStaleOwnerWritesRefuse(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "seal", "V1"), "Original")
	candidate := sealBuild(t, c, b)
	err := b.Store.(*store).AddBatchChecked([]*graph.Node{node("R:extra", "Rejected", "x.go", "R", "go", graph.KindType)}, nil)
	wantKind(t, err, staleOwner)
	if !errors.Is(err, storage.ErrPayloadGenerationSealed) || b.Store.NodeCount() != 2 {
		t.Fatal("sealed write changed private payload")
	}
	if _, err = c.Seal(context.Background(), b); err == nil {
		t.Fatal("second S accepted non-building handle")
	}
	p, err := c.Prepare(context.Background(), candidate, changesFor(b.Version))
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Publish(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	wantKind(t, b.Store.(*store).AddBatchChecked(nil, nil), staleOwner)
	wantKind(t, p.Publish(context.Background(), 10), staleOwner)
	other := newCatalog(t)
	foreign := startBuild(t, other, requestFor(other, "foreign", "V2"), "Foreign")
	if _, err = c.Seal(context.Background(), foreign); err == nil {
		t.Fatal("closed/foreign S accepted")
	}
	foreign.attempt.claim.Store(&buildClaim{incarnation: other.incarnation, token: "revoked"})
	wantKind(t, foreign.Store.(*store).AddBatchChecked(nil, nil), staleOwner)
	if foreign.Store.NodeCount() != 2 {
		t.Fatal("revoked write changed rows")
	}
}

func TestBuildOperationIdentityAndPublicationReplay(t *testing.T) {
	c := newCatalog(t)
	req := requestFor(c, "repeat", "V1")
	b := startBuild(t, c, req, "One")
	repeat, err := c.Begin(context.Background(), req)
	if err != nil || repeat.attempt != b.attempt || repeat.Store != b.Store {
		t.Fatalf("B duplicated same operation: %+v %v", repeat, err)
	}
	changes := []func(*baseBuildRequest){
		func(r *baseBuildRequest) { r.Inputs.Version.Version = "other" },
		func(r *baseBuildRequest) { r.Inputs.SourceManifest = "other" },
		func(r *baseBuildRequest) { r.Inputs.Fingerprints["a.go"] = "other" },
		func(r *baseBuildRequest) { r.Inputs.ConfigRecipe = "other" },
		func(r *baseBuildRequest) { r.Inputs.ExtractorRecipes["go"] = "other" },
		func(r *baseBuildRequest) { r.Inputs.ResolverRecipe = "other" },
		func(r *baseBuildRequest) { r.Inputs.SourceProvenance = "other" },
		func(r *baseBuildRequest) { r.Expected.Manifest = strings.Repeat("1", 64) },
		func(r *baseBuildRequest) { r.Expected.Records["other"] = recordGuard{} },
		func(r *baseBuildRequest) {
			r.Inputs.Dependencies["S"] = versionRef{Repository: "S", View: "main", Version: "S1"}
		},
	}
	for index, change := range changes {
		copy, _, err := captureBuildRequest(req)
		if err != nil {
			t.Fatal(err)
		}
		change(&copy)
		before := fileNames(t, c.root)
		_, err = c.Begin(context.Background(), copy)
		wantKind(t, err, invalidInput)
		if !slices.Equal(before, fileNames(t, c.root)) || len(c.builds) != 1 {
			t.Fatalf("mismatched input %d created work", index)
		}
	}
	// Caller mutations after B do not change the captured identity.
	req.Inputs.Fingerprints["a.go"] = "caller mutation"
	if b.attempt.record.Request.Inputs.Fingerprints["a.go"] != "bytes-V1" {
		t.Fatal("B retained caller-owned map")
	}
	candidate := sealBuild(t, c, b)
	publication, err := c.Prepare(context.Background(), candidate, changesFor(b.Version))
	if err != nil {
		t.Fatal(err)
	}
	if err = publication.Publish(context.Background(), 9); err != nil {
		t.Fatal(err)
	}
	before := catalogState(t, c)
	if err = publication.Publish(context.Background(), 10); err != nil || catalogState(t, c) != before {
		t.Fatal("same P replay made another publication")
	}
	changed := changesFor(b.Version)
	changed.Routes["another"] = b.Version
	other, err := c.Prepare(context.Background(), candidate, changed)
	if err != nil {
		t.Fatal(err)
	}
	wantKind(t, other.Publish(context.Background(), 10), invalidInput)
	if before != catalogState(t, c) {
		t.Fatal("mismatched P replay changed state")
	}
	if _, err = c.Operation(context.Background(), "unknown-old-operation"); !errors.Is(err, storage.ErrCatalogNotFound) {
		t.Fatalf("unknown operation replay=%v", err)
	}
}

func TestCatalogSecondOwnerAndAliasRefuse(t *testing.T) {
	c := newCatalog(t)
	if c.opts.faultHook != nil {
		t.Fatal("component default installed a hook")
	}
	if other, err := openCatalog(c.root, catalogOptions{}); err == nil {
		other.Close()
		t.Fatal("second owner accepted")
	} else {
		wantKind(t, err, staleOwner)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(c.root, alias); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}
	if other, err := openCatalog(alias, catalogOptions{}); err == nil {
		other.Close()
		t.Fatal("alias bypassed store ownership")
	} else {
		wantKind(t, err, staleOwner)
	}
}
func TestCatalogStalePointerChangesNothing(t *testing.T) {
	c := newCatalog(t)
	initial := startBuild(t, c, requestFor(c, "initial", "V0"), "Before")
	publishBuild(t, c, initial, changesFor(initial.Version))
	loser := startBuild(t, c, requestFor(c, "loser", "V-loser"), "Loser")
	loserCandidate := sealBuild(t, c, loser)
	p, err := c.Prepare(context.Background(), loserCandidate, changesFor(loser.Version))
	if err != nil {
		t.Fatal(err)
	}
	winner := startBuild(t, c, requestFor(c, "winner", "V-winner"), "Winner")
	publishBuild(t, c, winner, changesFor(winner.Version))
	beforeState, beforeFiles := catalogState(t, c), fileNames(t, c.root)
	wantKind(t, p.Publish(context.Background(), 20), staleGuard)
	if beforeState != catalogState(t, c) || !slices.Equal(beforeFiles, fileNames(t, c.root)) {
		t.Fatal("stale pointer wrote catalog objects")
	}
	if mustPin(t, c).Reader.GetNode("R:a").Name != "Winner" {
		t.Fatal("stale pointer displaced winner")
	}
}
func TestSealRebuildsDenseSlotsAndPrunesPrivateRows(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "dense", "V1"), "Before")
	s := b.Store.(*store)
	s.AddNode(node("discarded", "UnusedDictionarySentinel", "discard.go", "R", "go", graph.KindType))
	s.EvictFile("discard.go")
	terminal := edge("R:a", "external:obsolete")
	terminal.CrossRepo = false
	s.AddEdge(terminal)
	s.RemoveEdge(terminal.From, terminal.To, terminal.Kind)
	live := node("R:a", "After", "a.go", "R", "go", graph.KindFunction)
	s.AddNode(live)
	e := edge("R:a", "R:z")
	e.CrossRepo = false
	if err := s.addCanonicalEdges([]edgeContribution{{Edge: e, Owner: "extractor"}, {Edge: e, Owner: "resolver"}}); err != nil {
		t.Fatal(err)
	}
	candidate := sealBuild(t, c, b)
	mapped, err := openSealedBase(filepath.Join(c.root, "objects", candidate.reference.Seal, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer mapped.Close()
	if !reflect.DeepEqual(mapped.GetNode("R:a"), live) || mapped.EdgeCount() != 1 {
		t.Fatal("dense rebuild changed graph fields")
	}
	r := baseRows{mapped.db}
	for _, text := range []string{"UnusedDictionarySentinel", "discard.go", "Before"} {
		id, err := r.dictID(text)
		if err != nil || id != 0 {
			t.Fatalf("stale dictionary %s survives: %d %v", text, id, err)
		}
	}
	var terminalCount int
	if err := r.scan([]byte{'T'}, func(_, _ []byte) (bool, error) { terminalCount++; return true, nil }); err != nil || terminalCount != 0 {
		t.Fatalf("stale terminals=%d, %v", terminalCount, err)
	}
	for local, id := range []string{"R:a", "R:z"} {
		n, err := r.node(uint64(local + 1))
		if err != nil || n == nil || n.ID != id {
			t.Fatalf("dense slot %d = %+v %v", local+1, n, err)
		}
	}
	eid, err := r.lookupEdge(e)
	if err != nil {
		t.Fatal(err)
	}
	owners, err := r.owners(eid)
	if err != nil || len(owners) != 2 {
		t.Fatalf("owners=%v %v", owners, err)
	}
	for _, owner := range owners {
		text, err := r.text(owner)
		if err != nil || text != "extractor" && text != "resolver" {
			t.Fatal("dense rebuild lost canonical owners")
		}
	}
}

func TestCatalogCommitOrderAndFaultStops(t *testing.T) {
	for stopIndex := -1; stopIndex < len(baseFaultPoints); stopIndex++ {
		name := "complete"
		if stopIndex >= 0 {
			name = baseFaultPoints[stopIndex]
		}
		t.Run(name, func(t *testing.T) {
			c := newCatalog(t)
			initial := startBuild(t, c, requestFor(c, "initial", "V0"), "Before")
			publishBuild(t, c, initial, changesFor(initial.Version))
			oldManifest, oldState := c.pointer.Active, catalogState(t, c)
			var seen, stoppedFiles []string
			stop := errors.New("injected stop")
			c.opts.faultHook = func(point string) error {
				index := len(seen)
				seen = append(seen, point)
				if index >= len(baseFaultPoints) || point != baseFaultPoints[index] {
					t.Fatalf("point %d=%s, expected %v", index, point, baseFaultPoints)
				}
				assertOrderedEffect(t, c, point, oldManifest)
				if index == stopIndex {
					stoppedFiles = fileNames(t, c.root)
					return stop
				}
				return nil
			}
			b := startBuild(t, c, requestFor(c, "next", "V1"), "After")
			candidate, err := c.Seal(context.Background(), b)
			if err == nil {
				var p storage.PreparedPayloadPublication
				p, err = c.Prepare(context.Background(), candidate, changesFor(b.Version))
				if err == nil {
					err = p.Publish(context.Background(), 22)
				}
			}
			if stopIndex < 0 {
				if err != nil || !slices.Equal(seen, baseFaultPoints) || c.pointer.Active == oldManifest || c.uncertain {
					t.Fatalf("complete effects=%v err=%v", seen, err)
				}
				return
			}
			if !errors.Is(err, stop) || !slices.Equal(seen, baseFaultPoints[:stopIndex+1]) {
				t.Fatalf("stop=%s got=%v err=%v", name, seen, err)
			}
			if !slices.Equal(stoppedFiles, fileNames(t, c.root)) {
				t.Fatal("operation cleaned files after the injected stop")
			}
			if c.pointer.Active != oldManifest || c.manifest.Epoch != 1 {
				t.Fatal("E1 admitted before successful pointer parent sync")
			}
			if stopIndex < 13 && catalogState(t, c) != oldState {
				t.Fatal("precommit failure changed selector/catalog")
			}
			if stopIndex >= 13 {
				wantKind(t, err, indeterminate)
				if _, err := c.Open(context.Background(), "checkout-A"); err == nil {
					t.Fatal("uncertain pointer admitted a new reader")
				} else {
					wantKind(t, err, indeterminate)
				}
				if _, err := c.Begin(context.Background(), requestFor(c, "blocked", "V2")); err == nil {
					t.Fatal("uncertain pointer admitted a build")
				} else {
					wantKind(t, err, indeterminate)
				}
				// This is one in-process reconciliation, not the slice-4 crash matrix.
				if err = c.Recover(context.Background()); err != nil {
					t.Fatal(err)
				}
				if c.uncertain || c.manifest.Epoch != 2 || mustPin(t, c).Reader.GetNode("R:a").Name != "After" {
					t.Fatal("recovery did not prove the complete installed E1")
				}
			}
		})
	}
}
func assertOrderedEffect(t *testing.T, c *catalog, point, oldManifest string) {
	t.Helper()
	names := fileNames(t, c.root)
	contains := func(part string) bool {
		for _, name := range names {
			if strings.Contains(name, part) {
				return true
			}
		}
		return false
	}
	switch point {
	case "payload_write", "payload_sync":
		entries, err := os.ReadDir(filepath.Join(c.root, "objects"))
		if err != nil {
			t.Fatal(err)
		}
		validated := false
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".inventory-") {
				nodes, edges, err := validateBase(context.Background(), filepath.Join(c.root, "objects", entry.Name(), "graph"))
				if err != nil || nodes != 2 || edges != 1 {
					t.Fatalf("payload point precedes complete bytes: nodes=%d edges=%d err=%v", nodes, edges, err)
				}
				validated = true
			}
		}
		if !validated {
			t.Fatal("payload point precedes private inventory")
		}
	case "seal_write", "seal_sync", "seal_dir_sync":
		candidateSeal := false
		for _, name := range names {
			if strings.HasPrefix(name, "objects/.inventory-") && strings.HasSuffix(name, "/seal.json") {
				candidateSeal = true
			}
		}
		if !candidateSeal {
			t.Fatal("seal point precedes candidate seal bytes")
		}
		for _, name := range names {
			if strings.HasPrefix(name, "objects/.inventory-") && strings.HasSuffix(name, "/seal.json") {
				var seal baseSeal
				if _, err := readJSON(filepath.Join(c.root, filepath.FromSlash(name)), &seal); err != nil || seal.Nodes != 2 || seal.Edges != 1 || seal.Attempt.Request.Inputs.Version.Version != "V1" {
					t.Fatalf("candidate seal is incomplete: %+v %v", seal, err)
				}
			}
		}
	case "inventory_rename", "inventory_parent_sync":
		objects, err := os.ReadDir(filepath.Join(c.root, "objects"))
		if err != nil || len(objects) != 2 {
			t.Fatalf("inventory point has objects=%d err=%v", len(objects), err)
		}
		for _, object := range objects {
			if !validDigest(object.Name()) {
				t.Fatal("inventory point precedes immutable inventory rename")
			}
		}
	case "manifest_write", "manifest_sync":
		if !contains("catalog/.manifest-") {
			t.Fatal("manifest point precedes temporary manifest bytes")
		}
		for _, name := range names {
			if strings.HasPrefix(name, "catalog/.manifest-") {
				var manifest catalogManifest
				if _, err := readJSON(filepath.Join(c.root, filepath.FromSlash(name)), &manifest); err != nil || manifest.Epoch != 2 || manifest.Predecessor != oldManifest || manifest.Routes["checkout-A"].Version != "V1" {
					t.Fatalf("temporary manifest is incomplete: %+v %v", manifest, err)
				}
			}
		}
	case "manifest_rename", "catalog_dir_sync":
		entries, err := os.ReadDir(filepath.Join(c.root, "catalog"))
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".json") {
				count++
			}
		}
		if count != 2 {
			t.Fatalf("manifest point has %d immutable manifests", count)
		}
	case "pointer_write", "pointer_sync":
		if !contains(".pointer-") {
			t.Fatal("pointer point precedes temporary pointer")
		}
		for _, name := range names {
			if strings.HasPrefix(name, ".pointer-") {
				var pointer currentPointer
				if _, err := readJSON(filepath.Join(c.root, name), &pointer); err != nil || pointer.Active == oldManifest || pointer.Previous != oldManifest || pointer.Witness.Epoch != 2 || pointer.Checksum != pointerChecksum(pointer) {
					t.Fatalf("temporary pointer is incomplete: %+v %v", pointer, err)
				}
			}
		}
	case "pointer_replace", "pointer_parent_sync":
		var pointer currentPointer
		if _, err := readJSON(filepath.Join(c.root, "current"), &pointer); err != nil || pointer.Active == oldManifest || pointer.Previous != oldManifest || pointer.Witness.Epoch != 2 || !c.uncertain {
			t.Fatalf("pointer replacement is not complete: %+v %v", pointer, err)
		}
	}
	if c.pointer.Active != oldManifest {
		t.Fatal("selector admitted E1 inside a fault point")
	}
}

func TestBaseBuildInputRefusals(t *testing.T) {
	c := newCatalog(t)
	cases := []struct {
		name   string
		change func(*baseBuildRequest)
		kind   errorKind
	}{
		{"operation", func(r *baseBuildRequest) { r.Operation = "" }, invalidInput},
		{"repository", func(r *baseBuildRequest) { r.Inputs.Version.Repository = "" }, invalidInput},
		{"view", func(r *baseBuildRequest) { r.Inputs.Version.View = "" }, invalidInput},
		{"version", func(r *baseBuildRequest) { r.Inputs.Version.Version = "" }, invalidInput},
		{"source", func(r *baseBuildRequest) { r.Inputs.SourceManifest = "" }, invalidInput},
		{"fingerprints", func(r *baseBuildRequest) { r.Inputs.Fingerprints = nil }, invalidInput},
		{"empty-fingerprint", func(r *baseBuildRequest) { r.Inputs.Fingerprints["a.go"] = "" }, invalidInput},
		{"empty-fingerprint-key", func(r *baseBuildRequest) { r.Inputs.Fingerprints[""] = "value" }, invalidInput},
		{"lower", func(r *baseBuildRequest) { r.Inputs.LowerViewFingerprint = "" }, invalidInput},
		{"sparse-parent", func(r *baseBuildRequest) { r.Inputs.LowerViewFingerprint = "parent" }, unsupported},
		{"dependencies", func(r *baseBuildRequest) { r.Inputs.Dependencies = nil }, invalidInput},
		{"invalid-dependency", func(r *baseBuildRequest) { r.Inputs.Dependencies["S"] = versionRef{} }, invalidInput},
		{"config", func(r *baseBuildRequest) { r.Inputs.ConfigRecipe = "" }, invalidInput},
		{"extractors", func(r *baseBuildRequest) { r.Inputs.ExtractorRecipes = nil }, invalidInput},
		{"extractor-version", func(r *baseBuildRequest) { r.Inputs.ExtractorRecipes["go"] = "" }, invalidInput},
		{"resolver", func(r *baseBuildRequest) { r.Inputs.ResolverRecipe = "" }, invalidInput},
		{"provenance", func(r *baseBuildRequest) { r.Inputs.SourceProvenance = "" }, invalidInput},
		{"capabilities", func(r *baseBuildRequest) { r.Inputs.RequiredCapabilities = nil }, invalidInput},
		{"not-built", func(r *baseBuildRequest) { r.Inputs.RequiredCapabilities = []string{"text search"} }, unsupported},
		{"duplicate-capability", func(r *baseBuildRequest) { r.Inputs.RequiredCapabilities = []string{"graph", "graph"} }, invalidInput},
		{"masks", func(r *baseBuildRequest) { r.Inputs.MasksFingerprint = "" }, invalidInput},
		{"sparse-masks", func(r *baseBuildRequest) { r.Inputs.MasksFingerprint = "masks" }, unsupported},
		{"record-guards", func(r *baseBuildRequest) { r.Expected.Records = nil }, invalidInput},
		{"manifest-digest", func(r *baseBuildRequest) { r.Expected.Manifest = "../outside" }, invalidInput},
		{"record-key", func(r *baseBuildRequest) { r.Expected.Records[""] = recordGuard{} }, invalidInput},
		{"absent-with-fingerprint", func(r *baseBuildRequest) { r.Expected.Records["R"] = recordGuard{Fingerprint: "value"} }, invalidInput},
		{"revision-without-fingerprint", func(r *baseBuildRequest) { r.Expected.Records["R"] = recordGuard{Revision: 1} }, invalidInput},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := requestFor(c, "invalid-"+tc.name, "V1")
			tc.change(&req)
			before := fileNames(t, c.root)
			_, err := c.Begin(context.Background(), req)
			wantKind(t, err, tc.kind)
			if len(c.builds) != 0 || !slices.Equal(before, fileNames(t, c.root)) {
				t.Fatal("rejected B changed files/attempts")
			}
		})
	}
	//nolint:staticcheck // Nil context is the invalid input under test.
	if _, err := c.Begin(nil, requestFor(c, "nil", "V1")); err == nil {
		t.Fatal("nil context accepted")
	} else {
		wantKind(t, err, invalidInput)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Begin(ctx, requestFor(c, "cancelled", "V1")); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	} else {
		wantKind(t, err, cancelled)
	}
}
func TestBaseLifecycleRefusals(t *testing.T) {
	c := newCatalog(t)
	if _, err := c.Seal(context.Background(), nil); err == nil {
		t.Fatal("nil S accepted")
	} else {
		wantKind(t, err, invalidInput)
	}
	b := startBuild(t, c, requestFor(c, "first", "V1"), "One")
	other := newCatalog(t)
	foreign := startBuild(t, other, requestFor(other, "foreign", "V2"), "Foreign")
	if _, err := c.Seal(context.Background(), foreign); err == nil {
		t.Fatal("foreign S accepted")
	}
	candidate := sealBuild(t, c, b)
	foreignCandidate := sealBuild(t, other, foreign)
	if _, err := c.Prepare(context.Background(), foreignCandidate, changesFor(foreign.Version)); err == nil {
		t.Fatal("foreign P accepted")
	}
	badChanges := []publicationChanges{
		{Routes: nil, Records: map[string]catalogRecord{}},
		{Routes: map[string]versionRef{}, Records: nil},
		{Routes: map[string]versionRef{"unknown": {Repository: "R", View: "A", Version: "missing"}}, Records: map[string]catalogRecord{}},
		{Routes: map[string]versionRef{"": b.Version}, Records: map[string]catalogRecord{}},
		{Routes: map[string]versionRef{"checkout-A": b.Version}, Records: map[string]catalogRecord{"unguarded": {Revision: 1, Fingerprint: "value", Value: json.RawMessage(`{}`)}}},
	}
	for _, changes := range badChanges {
		before := catalogState(t, c)
		if _, err := c.Prepare(context.Background(), candidate, changes); err == nil {
			t.Fatal("invalid publication accepted")
		}
		if before != catalogState(t, c) {
			t.Fatal("invalid publication mutated state")
		}
	}
	p, err := c.Prepare(context.Background(), candidate, changesFor(b.Version))
	if err != nil {
		t.Fatal(err)
	}
	wantKind(t, p.Publish(context.Background(), -1), invalidInput)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	wantKind(t, p.Publish(ctx, 1), cancelled)
	b.attempt.claim.Store(&buildClaim{incarnation: c.incarnation, token: "replaced"})
	wantKind(t, p.Publish(context.Background(), 1), staleOwner)
	// An abandoned attempt is found, but not transferred to a new incarnation.
	path := c.root
	req := b.attempt.record.Request
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openCatalog(path, catalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err = reopened.Begin(context.Background(), req); err == nil {
		t.Fatal("restart transferred a live/abandoned writer implicitly")
	} else {
		wantKind(t, err, staleOwner)
	}
	wrong, _, _ := captureBuildRequest(req)
	wrong.Inputs.SourceManifest = "wrong"
	if _, err = reopened.Begin(context.Background(), wrong); err == nil {
		t.Fatal("restart adopted mismatched inputs")
	} else {
		wantKind(t, err, invalidInput)
	}
}
func TestSealRetainsPrivateFailureAndRejectsStaleDependency(t *testing.T) {
	root := filepath.Join(t.TempDir(), "failure")
	c, err := openCatalog(root, catalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	b := startBuild(t, c, requestFor(c, "failed", "V1"), "One")
	bad := node("bad", "Bad", "bad.go", "R", "go", graph.KindType)
	bad.Meta = map[string]any{"channel": make(chan int)}
	if err = b.Store.(*store).AddBatchChecked([]*graph.Node{bad}, nil); err == nil {
		t.Fatal("bad write accepted")
	}
	if _, err = c.Seal(context.Background(), b); !errors.Is(err, storage.ErrPayloadGenerationIncomplete) {
		t.Fatalf("S lost private write failure: %v", err)
	}
	if _, err = c.Open(context.Background(), "checkout-A"); err == nil {
		t.Fatal("failed private bytes served")
	}
	var durable buildFailure
	failurePath := filepath.Join(c.root, "builds", digest([]byte(b.Operation)), "failure.json")
	if _, err = readJSON(failurePath, &durable); err != nil || durable.Operation != b.Operation || durable.InputDigest != b.attempt.record.InputDigest {
		t.Fatalf("private failure is not durable: %+v %v", durable, err)
	}
	if err = c.Close(); err == nil {
		t.Fatal("close lost the retained failure")
	}
	reopened, err := openCatalog(root, catalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err = reopened.Begin(context.Background(), b.attempt.record.Request); !errors.Is(err, storage.ErrPayloadGenerationIncomplete) {
		t.Fatalf("restart lost durable incomplete status: %v", err)
	}
	c2 := newCatalog(t)
	req := requestFor(c2, "stale-dependency", "V1")
	req.Inputs.Dependencies["S"] = versionRef{Repository: "S", View: "main", Version: "S0"}
	dependent := startBuild(t, c2, req, "Dependent")
	candidate := sealBuild(t, c2, dependent)
	publication, err := c2.Prepare(context.Background(), candidate, changesFor(dependent.Version))
	if err != nil {
		t.Fatal(err)
	}
	before := catalogState(t, c2)
	err = publication.Publish(context.Background(), 1)
	wantKind(t, err, staleGuard)
	if !errors.Is(err, storage.ErrPayloadInputChanged) || before != catalogState(t, c2) {
		t.Fatal("stale input witness changed catalog")
	}
}
func TestCatalogManifestAndJSONRefusals(t *testing.T) {
	root := t.TempDir()
	for _, raw := range []string{`{`, `{"format":1,"unknown":true}`, `{} {}`} {
		name := filepath.Join(root, "bad.json")
		if err := os.WriteFile(name, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		var pointer currentPointer
		if _, err := readJSON(name, &pointer); err == nil {
			t.Fatalf("bad JSON accepted: %s", raw)
		}
	}
	cases := []struct {
		name   string
		change func(*catalogManifest)
		kind   errorKind
	}{
		{"format", func(m *catalogManifest) { m.Format = 2 }, unsupported},
		{"versions", func(m *catalogManifest) { m.Versions = nil }, corruptPayload},
		{"routes", func(m *catalogManifest) { m.Routes = nil }, corruptPayload},
		{"records", func(m *catalogManifest) { m.Records = nil }, corruptPayload},
		{"operations", func(m *catalogManifest) { m.Operations = nil }, corruptPayload},
		{"fences", func(m *catalogManifest) { m.CleanupFences = nil }, corruptPayload},
		{"epoch", func(m *catalogManifest) { m.Epoch = 0 }, corruptPayload},
		{"bad-version", func(m *catalogManifest) { m.Versions["bad"] = sealedReference{} }, corruptPayload},
		{"missing-route", func(m *catalogManifest) { m.Routes["missing"] = versionRef{} }, corruptPayload},
		{"bad-record", func(m *catalogManifest) { m.Records["bad"] = catalogRecord{} }, corruptPayload},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := emptyManifest()
			m.Epoch = 1
			tc.change(&m)
			wantKind(t, validateManifest(m), tc.kind)
		})
	}
	c := newCatalog(t)
	before := fileNames(t, c.root)
	wantKind(t, c.writeObject(c.root, "too-large", make([]byte, maxCatalogBytes+1), "manifest_write", "manifest_sync"), resourceCap)
	if !slices.Equal(before, fileNames(t, c.root)) {
		t.Fatal("oversized write created a file")
	}
	name := filepath.Join(root, "large")
	f, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Truncate(maxCatalogBytes + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	var out currentPointer
	_, err = readJSON(name, &out)
	wantKind(t, err, resourceCap)
}

func TestCrossVersionOutputsRefuseGraphOnlySeal(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "cross-link", "V1"), "One")
	e := edge("R:a", "S:b")
	if err := b.Store.(*store).AddBatchChecked(nil, []*graph.Edge{e}); err != nil {
		t.Fatal(err)
	}
	_, err := c.Seal(context.Background(), b)
	wantKind(t, err, unsupported)
	if _, err = c.Open(context.Background(), "checkout-A"); err == nil {
		t.Fatal("graph-only component served unbound cross-version outputs")
	}
}
func TestCatalogPointerAndSealRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*currentPointer)
	}{
		{"format", func(p *currentPointer) { p.Format = 2 }},
		{"active-digest", func(p *currentPointer) { p.Active = "../outside" }},
		{"previous-digest", func(p *currentPointer) { p.Previous = "../outside" }},
		{"checksum", func(p *currentPointer) { p.Checksum = "wrong" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "store")
			c, err := openCatalog(root, catalogOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if err = c.Close(); err != nil {
				t.Fatal(err)
			}
			pointer := currentPointer{Format: catalogFormat, Active: strings.Repeat("a", 64)}
			pointer.Checksum = pointerChecksum(pointer)
			tc.change(&pointer)
			if err = os.Remove(filepath.Join(root, "current")); err != nil {
				t.Fatal(err)
			}
			if err = writeSyncedJSON(filepath.Join(root, "current"), pointer); err != nil {
				t.Fatal(err)
			}
			opened, err := openCatalog(root, catalogOptions{})
			if err == nil {
				opened.Close()
				t.Fatal("bad pointer accepted")
			}
			if tc.name == "format" {
				wantKind(t, err, unsupported)
			} else {
				wantKind(t, err, corruptPayload)
			}
		})
	}
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "sealed", "V1"), "One")
	candidate := sealBuild(t, c, b)
	for _, ref := range []sealedReference{
		{Version: b.Version, Seal: "../outside", InputDigest: candidate.reference.InputDigest},
		{Version: b.Version, Seal: strings.Repeat("a", 64), InputDigest: candidate.reference.InputDigest},
		{Version: b.Version, Seal: candidate.reference.Seal, InputDigest: strings.Repeat("a", 64)},
	} {
		wantKind(t, c.validateSeal(ref), corruptPayload)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c, err := openCatalog(c.root, catalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	}()
	sealPath := filepath.Join(c.root, "objects", candidate.reference.Seal, "seal.json")
	file, err := os.OpenFile(sealPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteString(" "); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	wantKind(t, c.validateSeal(candidate.reference), corruptPayload)
}

func TestMissingCurrentPointerDoesNotLookLikeEmptyStorage(t *testing.T) {
	c := newCatalog(t)
	b := startBuild(t, c, requestFor(c, "published", "V1"), "Retained")
	publishBuild(t, c, b, changesFor(b.Version))
	old := mustPin(t, c)
	if err := os.Remove(filepath.Join(c.root, "current")); err != nil {
		t.Fatal(err)
	}
	wantKind(t, c.Recover(context.Background()), corruptPayload)
	if _, err := c.Open(context.Background(), "checkout-A"); err == nil {
		t.Fatal("failed recovery admitted a new reader")
	} else {
		wantKind(t, err, indeterminate)
	}
	if old.Reader.GetNode("R:a").Name != "Retained" {
		t.Fatal("failed recovery damaged a retained pin")
	}
	if err := old.Release(); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if reopened, err := openCatalog(c.root, catalogOptions{}); err == nil {
		reopened.Close()
		t.Fatal("missing current pointer was reported as an empty store")
	} else {
		wantKind(t, err, corruptPayload)
	}
}
