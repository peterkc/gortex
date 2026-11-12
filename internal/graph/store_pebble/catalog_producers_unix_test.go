//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/storage"
	"path/filepath"
	"reflect"
	"testing"
)

var _ interface {
	WithdrawProducer(context.Context, int64, string, string) error
	IsNilGenerationHandle() bool
} = (*store)(nil)

func TestProducerWithdrawalMatchesSQLiteForBuildingAndPublishedGenerations(t *testing.T) {
	for _, published := range []bool{false, true} {
		t.Run(map[bool]string{false: "building", true: "published"}[published], func(t *testing.T) {
			c := newCatalog(t)
			id, s := copyDestination(t, c, "producer")
			sqlite, err := store_sqlite.Open(filepath.Join(t.TempDir(), "s.sqlite"))
			checkContract(t, err)
			t.Cleanup(func() { checkContract(t, sqlite.Close()) })
			sid, sh, err := sqlite.BeginPayloadGenerationStore(t.Context(), fullPayloadRequest())
			checkContract(t, err)
			ss := sh.(*store_sqlite.Store)
			rows := []storage.ProducerCompleteness{{Producer: "one", State: storage.ProducerStateComplete}, {Producer: "empty", State: storage.ProducerStateDisabledByConfig, Reason: "old"}}
			checkContract(t, s.SetProducerStates(rows))
			checkContract(t, ss.SetProducerStates(rows))
			if published {
				checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 20))
				checkContract(t, sqlite.PublishPayloadGeneration(t.Context(), sid, 20))
			}
			before := sidecarSnapshot(t, s)
			checkContract(t, c.primary.WithdrawProducer(t.Context(), id, "one", "source gone"))
			checkContract(t, sqlite.WithdrawProducer(t.Context(), sid, "one", "source gone"))
			got, err := s.ProducerStates()
			checkContract(t, err)
			want, err := ss.ProducerStates()
			checkContract(t, err)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v want %+v", got, want)
			}
			if !reflect.DeepEqual(before, sidecarSnapshot(t, s)) {
				t.Fatal("withdrawal mutated payload")
			}
			footprint, err := s.ContractProjectionFootprintContext(t.Context(), 1<<20)
			checkContract(t, err)
			if !reflect.DeepEqual(footprint.Producers, want) {
				t.Fatal(footprint.Producers, want)
			}
			beforePointer, files := c.pointer, fileNames(t, c.root)
			for _, producer := range []string{"one", "missing"} {
				if err := c.primary.WithdrawProducer(t.Context(), id, producer, "again"); !errors.Is(err, storage.ErrCatalogStaleGuard) {
					t.Fatal(err)
				}
				if err := sqlite.WithdrawProducer(t.Context(), sid, producer, "again"); !errors.Is(err, storage.ErrCatalogStaleGuard) {
					t.Fatal(err)
				}
				nativeUnchanged(t, c, beforePointer, files)
			}
			if !published {
				checkContract(t, s.SetProducerState(rows[0]))
				checkContract(t, ss.SetProducerState(rows[0]))
				got, err = s.ProducerStates()
				checkContract(t, err)
				want, err = ss.ProducerStates()
				checkContract(t, err)
				if !reflect.DeepEqual(got, want) {
					t.Fatal("private rewrite did not replace withdrawal", got, want)
				}
				checkContract(t, c.primary.WithdrawProducer(t.Context(), id, "one", "second"))
				checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 30))
			}
			root := c.root
			checkContract(t, c.Close())
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			t.Cleanup(func() { checkContract(t, reopened.Close()) })
			handle, err := reopened.primary.generationStore(id)
			checkContract(t, err)
			after, err := handle.ProducerStates()
			checkContract(t, err)
			if len(after) != 2 || after[1].Producer != "one" || after[1].State != storage.ProducerStateUnavailable {
				t.Fatal(after)
			}
		})
	}
}
func TestProducerWithdrawalRefusalsHaveNoCatalogEffects(t *testing.T) {
	c := newCatalog(t)
	id, s := copyDestination(t, c, "producer")
	checkContract(t, s.SetProducerState(storage.ProducerCompleteness{Producer: "one", State: storage.ProducerStateComplete}))
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, test := range []struct {
		ctx      context.Context
		id       int64
		producer string
		want     error
	}{
		{nil, id, "one", storage.ErrCatalogInvalidValue}, {cancelled, id, "one", context.Canceled}, {t.Context(), 0, "one", storage.ErrCatalogInvalidValue},
		{t.Context(), id, "", storage.ErrCatalogInvalidValue}, {t.Context(), id, "\xff", storage.ErrCatalogInvalidValue}, {t.Context(), 9999, "one", storage.ErrCatalogStaleGuard},
	} {
		before, files := c.pointer, fileNames(t, c.root)
		if err := c.primary.WithdrawProducer(test.ctx, test.id, test.producer, "why"); !errors.Is(err, test.want) {
			t.Fatalf("got %v want %v", err, test.want)
		}
		nativeUnchanged(t, c, before, files)
	}

	before, files := c.pointer, fileNames(t, c.root)
	if err := c.primary.WithdrawProducer(t.Context(), id, "one", string([]byte{255})); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	var nilStore *store
	if err := nilStore.WithdrawProducer(t.Context(), id, "one", "why"); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
}

func TestRequiredProducerWithdrawalFencesSealAndPreparedPublication(t *testing.T) {
	for _, sealedFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "before-seal", true: "after-seal"}[sealedFirst], func(t *testing.T) {
			c := newCatalog(t)
			r := requestFor(c, "producer", "v")
			r.Inputs.RequiredProducers = []string{"required"}
			b := startBuild(t, c, r, "producer")
			s := b.Store.(*store)
			checkContract(t, s.SetProducerState(storage.ProducerCompleteness{Producer: "required", State: storage.ProducerStateComplete}))
			if sealedFirst {
				_, err := c.Seal(t.Context(), b)
				checkContract(t, err)
			}
			checkContract(t, c.primary.WithdrawProducer(t.Context(), s.ViewGeneration(), "required", "source gone"))
			before, files := c.pointer, fileNames(t, c.root)
			if sealedFirst {
				if err := c.primary.PublishPayloadGeneration(t.Context(), s.ViewGeneration(), 30); !errors.Is(err, storage.ErrPayloadGenerationIncomplete) {
					t.Fatal(err)
				}
				nativeUnchanged(t, c, before, files)
			} else {
				if _, err := c.Seal(t.Context(), b); !errors.Is(err, storage.ErrPayloadGenerationIncomplete) {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(c.pointer, before) {
					t.Fatal("seal changed catalog")
				}
			}
		})
	}
}
func TestGenerationCopyCarriesEffectiveWithdrawalNotOldPayloadState(t *testing.T) {
	c := newCatalog(t)
	from, s := copyDestination(t, c, "source")
	checkContract(t, s.SetProducerState(storage.ProducerCompleteness{Producer: "one", State: storage.ProducerStateComplete}))
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), from, 20))
	checkContract(t, c.primary.WithdrawProducer(t.Context(), from, "one", "gone"))
	to, dest := copyDestination(t, c, "dest")
	_, err := c.primary.CopyGenerationPayloadWhole(t.Context(), from, to)
	checkContract(t, err)
	got, err := dest.ProducerStates()
	checkContract(t, err)
	if len(got) != 1 || got[0].State != storage.ProducerStateUnavailable || got[0].Reason != "gone" {
		t.Fatal(got)
	}
}

func TestProducerWithdrawalFaultsRecoverOldOrNewState(t *testing.T) {
	for _, point := range []string{"manifest_write", "manifest_sync", "manifest_rename", "catalog_dir_sync", "pointer_write", "pointer_sync", "pointer_replace", "pointer_parent_sync"} {
		t.Run(point, func(t *testing.T) {
			c := newCatalog(t)
			id, s := copyDestination(t, c, "producer-fault")
			checkContract(t, s.SetProducerState(storage.ProducerCompleteness{Producer: "one", State: storage.ProducerStateComplete}))
			checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 20))
			beforePayload := sidecarSnapshot(t, s)
			c.opts.faultHook = func(name string) error {
				if name == point {
					return errors.New("stop")
				}
				return nil
			}
			if err := c.primary.WithdrawProducer(t.Context(), id, "one", "gone"); err == nil {
				t.Fatal("fault ignored")
			}
			root := c.root
			checkContract(t, c.Close())
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			handle, err := reopened.primary.generationStore(id)
			checkContract(t, err)
			rows, err := handle.ProducerStates()
			checkContract(t, err)
			want := storage.ProducerStateComplete
			if point == "pointer_replace" || point == "pointer_parent_sync" {
				want = storage.ProducerStateUnavailable
			}
			if len(rows) != 1 || rows[0].State != want {
				t.Fatal(rows, want)
			}
			if !reflect.DeepEqual(beforePayload, sidecarSnapshot(t, handle)) {
				t.Fatal("payload mutated during control write")
			}
		})
	}
}
