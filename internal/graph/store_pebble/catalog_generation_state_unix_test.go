//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/storage"
)

type generationStateCatalog interface {
	GetViewGeneration(context.Context, int64) (storage.ViewGeneration, bool, error)
	ListViewGenerations(context.Context, storage.ViewGenerationFilter) ([]storage.ViewGeneration, error)
	FindReusableViewGenerations(context.Context, storage.ViewGeneration, int) ([]storage.ViewGeneration, error)
	SetViewGenerationState(context.Context, int64, storage.ViewGenerationState, ...storage.ViewGenerationState) error
}

var _ generationStateCatalog = (*catalog)(nil)
var _ generationStateCatalog = (*store_sqlite.Catalog)(nil)
var _ interface {
	GenerationsWithStaleDerivation(context.Context, string, int) ([]storage.StaleDerivationGeneration, error)
} = (*store)(nil)

func generationStateFixture(t *testing.T, backend string) (generationStateCatalog, func(storage.PayloadGenerationRequest, bool) int64) {
	t.Helper()
	if backend == "sqlite" {
		s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
		checkContract(t, err)
		t.Cleanup(func() { checkContract(t, s.Close()) })
		c := s.Catalog()
		return c, func(r storage.PayloadGenerationRequest, ready bool) int64 {
			g := generationFromRequest(1, r)
			g.GenerationID = 0
			id, err := c.CreateViewGeneration(t.Context(), g)
			checkContract(t, err)
			if ready {
				checkContract(t, c.PublishViewGeneration(t.Context(), id, 30))
			}
			return id
		}
	}
	c := newCatalog(t)
	return c, func(r storage.PayloadGenerationRequest, ready bool) int64 {
		id, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), r)
		checkContract(t, err)
		if ready {
			checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 30))
		}
		return id
	}
}
func generationIDs(rows []storage.ViewGeneration) []int64 {
	var out []int64
	for _, g := range rows {
		out = append(out, g.GenerationID)
	}
	return out
}
func TestGenerationListFiltersAndStateCASMatchSQLite(t *testing.T) {
	for _, backend := range []string{"sqlite", "pebble"} {
		t.Run(backend, func(t *testing.T) {
			c, create := generationStateFixture(t, backend)
			r := fullPayloadRequest()
			a := create(r, true)
			b := create(r, true)
			checkContract(t, c.SetViewGenerationState(t.Context(), a, storage.ViewGenerationSuperseded, storage.ViewGenerationReady))
			r.LayerID = "other/字"
			r.GraphID = "missing"
			d := create(r, false)
			checkContract(t, c.SetViewGenerationState(t.Context(), d, storage.ViewGenerationFailed, storage.ViewGenerationBuilding))
			cases := []struct {
				filter storage.ViewGenerationFilter
				want   []int64
			}{
				{storage.ViewGenerationFilter{}, []int64{d, b, a}},
				{storage.ViewGenerationFilter{GraphID: "graph-R", States: []storage.ViewGenerationState{storage.ViewGenerationReady, storage.ViewGenerationReady}}, []int64{b}},
				{storage.ViewGenerationFilter{BeforeGenerationID: b}, []int64{a}},
				{storage.ViewGenerationFilter{Limit: 1}, []int64{d}},
				{storage.ViewGenerationFilter{OwnerKind: "unknown"}, nil},
				{storage.ViewGenerationFilter{CheckoutID: "unknown"}, nil},
				{storage.ViewGenerationFilter{MissingGraph: true, States: []storage.ViewGenerationState{storage.ViewGenerationFailed}}, []int64{d}},
				{storage.ViewGenerationFilter{GraphID: "graph-R", CheckoutID: r.CheckoutID, OwnerKind: r.OwnerKind}, []int64{b, a}},
			}
			for _, tc := range cases {
				rows, err := c.ListViewGenerations(t.Context(), tc.filter)
				checkContract(t, err)
				if !reflect.DeepEqual(generationIDs(rows), tc.want) {
					t.Fatalf("filter %+v got %v want %v", tc.filter, generationIDs(rows), tc.want)
				}
			}
			before, _, err := c.GetViewGeneration(t.Context(), b)
			checkContract(t, err)
			checkContract(t, c.SetViewGenerationState(t.Context(), b, storage.ViewGenerationSuperseded))
			after, _, err := c.GetViewGeneration(t.Context(), b)
			checkContract(t, err)
			before.State = storage.ViewGenerationSuperseded
			if before != after {
				t.Fatalf("state writer changed other fields: %+v %+v", before, after)
			}
			if err := c.SetViewGenerationState(t.Context(), b, storage.ViewGenerationFailed, storage.ViewGenerationBuilding); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal(err)
			}
			if err := c.SetViewGenerationState(t.Context(), 9999, storage.ViewGenerationFailed); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal(err)
			}
		})
	}
}
func TestGenerationReuseMatchesEveryBuildIdentityFieldAndBounds(t *testing.T) {
	for _, backend := range []string{"sqlite", "pebble"} {
		t.Run(backend, func(t *testing.T) {
			c, create := generationStateFixture(t, backend)
			r := fullPayloadRequest()
			var ids []int64
			for i := range 18 {
				r.CreatedAt = int64(i + 1)
				id := create(r, true)
				ids = append([]int64{id}, ids...)
				if i%2 == 0 {
					checkContract(t, c.SetViewGenerationState(t.Context(), id, storage.ViewGenerationSuperseded))
				}
			}
			identity, _, err := c.GetViewGeneration(t.Context(), ids[0])
			checkContract(t, err)
			for _, limit := range []int{0, 17, 1000, 1, 3, 16} {
				rows, err := c.FindReusableViewGenerations(t.Context(), identity, limit)
				checkContract(t, err)
				n := limit
				if n == 0 || n > 16 {
					n = 16
				}
				if !reflect.DeepEqual(generationIDs(rows), ids[:n]) {
					t.Fatalf("limit %d got %v want %v", limit, generationIDs(rows), ids[:n])
				}
			}
			for _, field := range []string{"OwnerKind", "GraphID", "GenerationKind", "LayerID", "CheckoutID", "BaseGenerationID", "LowerViewFingerprint", "TreeOID", "ProvenanceCommitOID", "ConfigHash", "ExtractorVersions", "ResolverVersion", "DependencyRevision"} {
				changed := identity
				v := reflect.ValueOf(&changed).Elem().FieldByName(field)
				if v.Kind() == reflect.Int64 {
					v.SetInt(7)
				} else {
					v.SetString(v.String() + "different")
				}
				rows, err := c.FindReusableViewGenerations(t.Context(), changed, 0)
				checkContract(t, err)
				if len(rows) != 0 {
					t.Fatalf("ignored %s: %v", field, generationIDs(rows))
				}
			}
			identity.CreatedAt = 999
			identity.GenerationID = 999
			identity.Error = "ignored result"
			rows, err := c.FindReusableViewGenerations(t.Context(), identity, 1)
			checkContract(t, err)
			if len(rows) != 1 || rows[0].GenerationID != ids[0] {
				t.Fatal(rows)
			}
			failedID := create(r, false)
			checkContract(t, c.SetViewGenerationState(t.Context(), failedID, storage.ViewGenerationFailed))
			r.LayerID = "other"
			_ = create(r, false)
			rows, err = c.FindReusableViewGenerations(t.Context(), identity, 1)
			checkContract(t, err)
			if len(rows) != 1 || rows[0].GenerationID != ids[0] {
				t.Fatal(rows)
			}
		})
	}
}
func TestGenerationListCapsAndMissingGraphUseSelectedRecords(t *testing.T) {
	c := newCatalog(t)
	f, _, g := nativeCatalogFixture(t, c)
	checkContract(t, c.changeRecords(t.Context(), "fixture generations", func(m *catalogManifest) error {
		c.generationHighWater = 520
		m.GenerationHighWater = 520
		for id := int64(1); id <= 520; id++ {
			r := fullPayloadRequest()
			if id%2 == 0 {
				r.GraphID = "missing"
			}
			v := generationFromRequest(id, r)
			if err := nativeCatalogPut(m, nativeGenerationKey(id), v); err != nil {
				return err
			}
		}
		return nil
	}))
	for _, limit := range []int{0, 512, 1000} {
		rows, err := c.ListViewGenerations(t.Context(), storage.ViewGenerationFilter{Limit: limit})
		checkContract(t, err)
		if len(rows) != 512 || rows[0].GenerationID != 520 || rows[511].GenerationID != 9 {
			t.Fatalf("cap %d: %v", limit, generationIDs(rows))
		}
	}
	rows, err := c.ListViewGenerations(t.Context(), storage.ViewGenerationFilter{MissingGraph: true})
	checkContract(t, err)
	if len(rows) != 260 || rows[0].GenerationID != 520 || rows[259].GenerationID != 2 {
		t.Fatal(generationIDs(rows))
	}
	if g.FamilyID != f.FamilyID {
		t.Fatal("bad fixture")
	}
}
func TestGenerationStateAndLookupRefusalsPreserveCatalog(t *testing.T) {
	c := newCatalog(t)
	id, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), fullPayloadRequest())
	checkContract(t, err)
	before, files := c.pointer, fileNames(t, c.root)
	for _, f := range []storage.ViewGenerationFilter{{Limit: -1}, {BeforeGenerationID: -1}, {GraphID: "x", MissingGraph: true}, {States: []storage.ViewGenerationState{"bad"}}} {
		if _, err := c.ListViewGenerations(t.Context(), f); !errors.Is(err, storage.ErrCatalogInvalidValue) {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		id       int64
		next     storage.ViewGenerationState
		expected []storage.ViewGenerationState
		want     error
	}{
		{0, storage.ViewGenerationFailed, nil, storage.ErrCatalogInvalidValue},
		{id, "bad", nil, storage.ErrCatalogInvalidValue},
		{id, storage.ViewGenerationFailed, []storage.ViewGenerationState{"bad"}, storage.ErrCatalogInvalidValue},
		{id, storage.ViewGenerationFailed, []storage.ViewGenerationState{storage.ViewGenerationReady}, storage.ErrCatalogStaleGuard},
		{9999, storage.ViewGenerationFailed, nil, storage.ErrCatalogStaleGuard},
	} {
		if err := c.SetViewGenerationState(t.Context(), tc.id, tc.next, tc.expected...); !errors.Is(err, tc.want) {
			t.Fatal(tc, err)
		}
	}
	err = c.SetViewGenerationState(t.Context(), id, storage.ViewGenerationRetiring)
	var notBuilt *notBuiltError
	if !errors.As(err, &notBuilt) || notBuilt.Capability != "retire" {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		identity storage.ViewGeneration
		limit    int
	}{{storage.ViewGeneration{}, 0}, {storage.ViewGeneration{LayerID: "named"}, -1}} {
		if _, err := c.FindReusableViewGenerations(t.Context(), tc.identity, tc.limit); !errors.Is(err, storage.ErrCatalogInvalidValue) {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.ListViewGenerations(ctx, storage.ViewGenerationFilter{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := c.FindReusableViewGenerations(ctx, storage.ViewGeneration{LayerID: "layer"}, 1); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := c.SetViewGenerationState(ctx, id, storage.ViewGenerationFailed); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
}
func TestFailedGenerationLabelFencesOwnedWriterSealAndPublish(t *testing.T) {
	c := newCatalog(t)
	r := fullPayloadRequest()
	id, h, err := c.primary.BeginPayloadGenerationStore(t.Context(), r)
	checkContract(t, err)
	checkContract(t, c.SetViewGenerationState(t.Context(), id, storage.ViewGenerationFailed, storage.ViewGenerationBuilding))
	before, files := c.pointer, fileNames(t, c.root)
	s := h.(*store)
	if err := s.AddBatchChecked([]*graph.Node{node("R:no", "No", "R/no.go", "R", "go", graph.KindFunction)}, nil); !errors.Is(err, storage.ErrPayloadGenerationSealed) {
		t.Fatal(err)
	}
	b := c.generations[id].attempt
	if _, err := c.Seal(t.Context(), &baseBuild{Operation: b.record.Request.Operation, Store: b.payload, attempt: b}); !errors.Is(err, storage.ErrPayloadGenerationSealed) {
		t.Fatal(err)
	}
	if err := c.primary.PublishPayloadGeneration(t.Context(), id, 10); !errors.Is(err, storage.ErrPayloadGenerationSealed) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	next, _, adopted, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), r)
	checkContract(t, err)
	if next == id || adopted {
		t.Fatal("coalesced failed label")
	}
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), next, 20))
	checkContract(t, c.SetViewGenerationState(t.Context(), next, storage.ViewGenerationBuilding))
	sealed := c.primary.AtGenerationStore(next).(*store)
	if err := sealed.AddBatchChecked(nil, nil); !errors.Is(err, storage.ErrPayloadGenerationSealed) {
		t.Fatal("state label reopened a sealed payload", err)
	}
}
func TestStaleDerivationsReadActualGenerationAndSurviveRestart(t *testing.T) {
	c := newCatalog(t)
	checkContract(t, c.primary.WriteDerivationStamps(t.Context(), map[string]int{"pass": 99}))
	var ids []int64
	for i := range 4 {
		r := fullPayloadRequest()
		r.LayerID = fmt.Sprint("layer", i)
		id, h, err := c.primary.BeginPayloadGenerationStore(t.Context(), r)
		checkContract(t, err)
		ids = append(ids, id)
		if i != 1 {
			checkContract(t, h.(*store).WriteDerivationStamps(t.Context(), map[string]int{"pass": i + 1}))
		}
		checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 30))
	}
	checkContract(t, c.SetViewGenerationState(t.Context(), ids[0], storage.ViewGenerationSuperseded))
	checkContract(t, c.SetViewGenerationState(t.Context(), ids[2], storage.ViewGenerationFailed))
	want := []storage.StaleDerivationGeneration{{GenerationID: ids[0], State: storage.ViewGenerationSuperseded, Version: 1}, {GenerationID: ids[1], State: storage.ViewGenerationReady, Version: 0}}
	verify := func(s *store) {
		rows, err := s.GenerationsWithStaleDerivation(t.Context(), "pass", 4)
		checkContract(t, err)
		if !reflect.DeepEqual(rows, want) {
			t.Fatalf("got %+v want %+v", rows, want)
		}
	}
	verify(c.primary)
	verify(c.primary.AtGenerationStore(ids[3]).(*store))
	root := c.root
	checkContract(t, c.Close())
	c, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, c.Close()) }()
	verify(c.primary)
	privateRequest := fullPayloadRequest()
	privateRequest.LayerID = "private/字"
	privateID, private, err := c.primary.BeginPayloadGenerationStore(t.Context(), privateRequest)
	checkContract(t, err)
	checkContract(t, private.(*store).WriteDerivationStamps(t.Context(), map[string]int{"pass": 2}))
	want = append(want, storage.StaleDerivationGeneration{GenerationID: privateID, State: storage.ViewGenerationBuilding, Version: 2})
	verify(c.primary)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.primary.GenerationsWithStaleDerivation(ctx, "pass", 4); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		pass    string
		version int
	}{{"", 1}, {"pass", 0}} {
		if _, err := c.primary.GenerationsWithStaleDerivation(t.Context(), tc.pass, tc.version); !errors.Is(err, storage.ErrDerivationStampInvalid) {
			t.Fatal(err)
		}
	}
	var nilStore *store
	if _, err := nilStore.GenerationsWithStaleDerivation(t.Context(), "pass", 1); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
}

func TestGenerationStateFaultsRecoverCompleteLabelAndWriterFence(t *testing.T) {
	for _, point := range []string{"manifest_write", "manifest_sync", "manifest_rename", "catalog_dir_sync", "pointer_write", "pointer_sync", "pointer_replace", "pointer_parent_sync"} {
		t.Run(point, func(t *testing.T) {
			c := newCatalog(t)
			r := fullPayloadRequest()
			id, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), r)
			checkContract(t, err)
			c.opts.faultHook = func(name string) error {
				if name == point {
					return errors.New("stop")
				}
				return nil
			}
			if err := c.SetViewGenerationState(t.Context(), id, storage.ViewGenerationFailed, storage.ViewGenerationBuilding); err == nil {
				t.Fatal("missing interruption")
			}
			c.opts.faultHook = nil
			checkContract(t, c.Recover(t.Context()))
			row, found, err := c.GetViewGeneration(t.Context(), id)
			checkContract(t, err)
			want := storage.ViewGenerationBuilding
			if point == "pointer_replace" || point == "pointer_parent_sync" {
				want = storage.ViewGenerationFailed
			}
			if !found || row.State != want {
				t.Fatalf("state=%+v want %s", row, want)
			}
			if (c.checkGenerationLabel(c.generations[id].attempt) == nil) != (want == storage.ViewGenerationBuilding) {
				t.Fatal("recovery admission differs from selected label")
			}
			root := c.root
			checkContract(t, c.Close())
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			row, found, err = reopened.GetViewGeneration(t.Context(), id)
			checkContract(t, err)
			if !found || row.State != want {
				t.Fatal(row)
			}
		})
	}
}
func TestGenerationLabelChangedDuringSealRefusesSeal(t *testing.T) {
	c := newCatalog(t)
	id, _, err := c.primary.BeginPayloadGenerationStore(t.Context(), fullPayloadRequest())
	checkContract(t, err)
	changed := false
	c.opts.faultHook = func(point string) error {
		if point == "seal_sync" && !changed {
			changed = true
			return c.SetViewGenerationState(t.Context(), id, storage.ViewGenerationFailed, storage.ViewGenerationBuilding)
		}
		return nil
	}
	b := c.generations[id].attempt
	_, err = c.Seal(t.Context(), &baseBuild{Operation: b.record.Request.Operation, Store: b.payload, attempt: b})
	c.opts.faultHook = nil
	if !changed || !errors.Is(err, storage.ErrPayloadGenerationSealed) {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if b.result != nil {
		t.Fatal("failed generation got a sealed result")
	}
}
