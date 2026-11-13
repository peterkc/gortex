//go:build darwin || linux

package store_pebble

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/zzet/gortex/internal/storage"
)

func pebbleModelAdapter(t *testing.T, initial catalogManifest) (*catalogPebbleAdapter, *catalogManifest) {
	t.Helper()
	model := new(catalogManifest)
	rows, err := catalogPebbleManifestRows(initial)
	checkContract(t, err)
	opts := pebbleSpikeOptions(vfs.NewMem())
	opts.Model = model
	opts.Validate = func(state catalogPebbleState) error { _, err := catalogPebbleManifestFromRows(state); return err }
	opts.Compare = func(before, after catalogPebbleState) bool {
		old, err := catalogPebbleManifestFromRows(before)
		if err != nil {
			return false
		}
		current, err := catalogPebbleManifestFromRows(after)
		if err != nil {
			return false
		}
		old.Epoch, current.Epoch = 0, 0
		return reflect.DeepEqual(old, current)
	}
	c, err := openCatalogPebbleAdapter("catalog", opts, &catalogPebbleState{Epoch: initial.Epoch, Rows: rows})
	checkContract(t, err)
	t.Cleanup(func() { checkContract(t, c.close()) })
	return c, model
}

func TestCatalogPebbleCommitTypedModelBinding(t *testing.T) {
	t.Run("tuple-pins-reopen-and-replay", func(t *testing.T) {
		initial := pebbleModelFixture()
		c, model := pebbleModelAdapter(t, initial)
		if !reflect.DeepEqual(*model, initial) {
			t.Fatal("open changed typed model")
		}
		pin, err := c.pin([]string{"record/nested/record", "route/nested/路径/route"})
		checkContract(t, err)
		next := catalogRecord{Revision: 2, Fingerprint: "next", Value: json.RawMessage(`{"next":true}`)}
		raw, err := json.Marshal(next)
		checkContract(t, err)
		p, err := c.begin()
		checkContract(t, err)
		request := catalogPebbleRequest{Operation: "tuple", InputDigest: "tuple-input", Expected: p.token, Changes: []catalogPebbleChange{{Key: "record/nested/record", Value: raw}, {Key: "route/nested/路径/route", Delete: true}}, Result: []byte(`["first","second"]`)}
		out, err := p.publish(t.Context(), request)
		checkContract(t, err)
		if model.Epoch != 8 || !reflect.DeepEqual(model.Records["nested/record"], next) || len(model.Routes) != 0 {
			t.Fatal("typed tuple not selected")
		}
		pebbleSpikePublish(t, c, "unrelated", catalogPebbleChange{Key: "source/unrelated", Value: []byte("true")})
		pebbleSpikePublish(t, c, "another", catalogPebbleChange{Key: "source/another", Value: []byte("true")})
		var pinned catalogRecord
		checkContract(t, json.Unmarshal(pin.rows["record/nested/record"], &pinned))
		if pinned.Fingerprint != "record" || !c.retained("route/nested/路径/route") {
			t.Fatal("typed pin lost E0 tuple")
		}
		if err = c.close(); !errors.Is(err, storage.ErrPayloadGenerationInUse) {
			t.Fatalf("close lost pin: %v", err)
		}
		pin.release()
		if c.retained("route/nested/路径/route") {
			t.Fatal("released pin retained deleted route after predecessor advance")
		}
		live, err := c.begin()
		checkContract(t, err)
		checkContract(t, c.reopen())
		if model.Epoch != 10 || !reflect.DeepEqual(model.Records["nested/record"], next) || len(model.Routes) != 0 {
			t.Fatal("reopen changed linked tuple")
		}
		if live.snapshot != nil || len(c.live) != 0 {
			t.Fatal("reopen retained live snapshot")
		}
		request.Expected.Owner = "earlier-process"
		again, err := c.publish(t.Context(), request)
		checkContract(t, err)
		if !reflect.DeepEqual(out, again) || model.Epoch != 10 {
			t.Fatal("replay changed result or typed epoch")
		}
		if len(c.rows) > 2 {
			t.Fatal("native outcome cache grew with historical operations")
		}
		for key := range c.rows {
			if !strings.HasPrefix(key, "operation/") {
				t.Fatalf("duplicate logical raw-row cache: %q", key)
			}
		}
	})
	t.Run("recorded-replay-while-uncertain", func(t *testing.T) {
		c, model := pebbleModelAdapter(t, pebbleModelFixture())
		p, err := c.begin()
		checkContract(t, err)
		completed := catalogPebbleRequest{Operation: "complete", InputDigest: "complete", Expected: p.token, Changes: []catalogPebbleChange{{Key: "source/complete", Value: []byte("true")}}, Result: []byte("completed")}
		out, err := p.publish(t.Context(), completed)
		checkContract(t, err)
		pebbleSpikePublish(t, c, "second", catalogPebbleChange{Key: "source/second", Value: []byte("true")})
		pebbleSpikePublish(t, c, "third", catalogPebbleChange{Key: "source/third", Value: []byte("true")})
		if _, cached := c.rows[catalogPebbleResultKey("complete")]; cached {
			t.Fatal("historical result retained in RAM")
		}
		c.opts.Fault = func(name string) error {
			if name == "pointer_replace" {
				return errors.New("lost reply")
			}
			return nil
		}
		pending, err := c.begin()
		checkContract(t, err)
		_, err = pending.publish(t.Context(), catalogPebbleRequest{Operation: "pending", InputDigest: "pending", Changes: []catalogPebbleChange{{Key: "source/pending", Value: []byte("true")}}})
		wantKind(t, err, indeterminate)
		again, err := c.publish(t.Context(), completed)
		checkContract(t, err)
		if !reflect.DeepEqual(out, again) || model.PublishedSources["pending"] {
			t.Fatal("pending engine rows changed admitted replay/model")
		}
		checkContract(t, c.reopen())
		if !model.PublishedSources["pending"] {
			t.Fatal("reopen lost durable pending selection")
		}
		checkContract(t, c.close())
		if !c.retained("operation/unknown-after-close") {
			t.Fatal("closed native owner authorized reclamation")
		}
	})
	t.Run("snapshot-exact-revert", func(t *testing.T) {
		c, model := pebbleModelAdapter(t, pebbleModelFixture())
		old, found, err := c.row("record/nested/record")
		checkContract(t, err)
		if !found {
			t.Fatal("record missing")
		}
		pending, err := c.begin()
		checkContract(t, err)
		changed, err := json.Marshal(catalogRecord{Revision: 2, Fingerprint: "temporary", Value: json.RawMessage(`null`)})
		checkContract(t, err)
		pebbleSpikePublish(t, c, "temporary", catalogPebbleChange{Key: "record/nested/record", Value: changed})
		pebbleSpikePublish(t, c, "revert", catalogPebbleChange{Key: "record/nested/record", Value: old})
		_, err = pending.publish(t.Context(), catalogPebbleRequest{Operation: "after-revert", InputDigest: "after-revert", Changes: []catalogPebbleChange{{Key: "source/after-revert", Value: []byte("true")}}})
		checkContract(t, err)
		if !model.PublishedSources["after-revert"] {
			t.Fatal("typed snapshot comparison rejected exact revert")
		}
		pebbleSpikeSnapshots(t, c, 0)
	})
	for _, point := range []string{"manifest_write", "pointer_replace"} {
		t.Run("fault-"+point, func(t *testing.T) {
			c, model := pebbleModelAdapter(t, pebbleModelFixture())
			old, err := json.Marshal(model)
			checkContract(t, err)
			injected := errors.New("typed transition interruption")
			c.opts.Fault = func(name string) error {
				if name == point {
					current, err := json.Marshal(model)
					checkContract(t, err)
					if !bytes.Equal(current, old) {
						t.Fatal("typed state admitted before Sync/post-Sync points")
					}
					return injected
				}
				return nil
			}
			next := catalogRecord{Revision: 2, Fingerprint: "durable", Value: json.RawMessage(`{"durable":true}`)}
			raw, err := json.Marshal(next)
			checkContract(t, err)
			p, err := c.begin()
			checkContract(t, err)
			request := catalogPebbleRequest{Operation: "fault", InputDigest: "fault", Expected: p.token, Changes: []catalogPebbleChange{{Key: "record/nested/record", Value: raw}, {Key: "route/nested/路径/route", Delete: true}}}
			_, err = p.publish(t.Context(), request)
			if !errors.Is(err, injected) {
				t.Fatalf("fault result=%v", err)
			}
			current, err := json.Marshal(model)
			checkContract(t, err)
			if !bytes.Equal(current, old) {
				t.Fatal("failed publication admitted typed state")
			}
			if point == "pointer_replace" {
				_, err = c.publish(t.Context(), request)
				wantKind(t, err, indeterminate)
			}
			checkContract(t, c.reopen())
			if point == "pointer_replace" {
				if model.Epoch != 8 || !reflect.DeepEqual(model.Records["nested/record"], next) || len(model.Routes) != 0 {
					t.Fatal("post-Sync reopen did not select complete tuple")
				}
			} else if model.Epoch != 7 || len(model.Routes) != 1 {
				t.Fatal("pre-Sync failure persisted typed change")
			}
		})
	}
	t.Run("invalid-and-no-change-have-no-effect", func(t *testing.T) {
		c, model := pebbleModelAdapter(t, pebbleModelFixture())
		for _, value := range [][]byte{[]byte(`{"unexpected":true}`), nil} {
			old, err := json.Marshal(model)
			checkContract(t, err)
			counts := c.counts
			if value == nil {
				value, _, err = c.row("record/nested/record")
				checkContract(t, err)
			}
			p, err := c.begin()
			checkContract(t, err)
			_, err = p.publish(t.Context(), catalogPebbleRequest{Operation: "no-effect", InputDigest: "no-effect", Changes: []catalogPebbleChange{{Key: "record/nested/record", Value: value}}})
			if bytes.Contains(value, []byte("unexpected")) {
				if err == nil {
					t.Fatal("malformed typed row selected")
				}
			} else {
				checkContract(t, err)
			}
			current, err := json.Marshal(model)
			checkContract(t, err)
			if !bytes.Equal(old, current) || c.counts.Writes != counts.Writes || c.counts.Syncs != counts.Syncs {
				t.Fatal("refusal/no-change changed typed model or native state")
			}
		}
		if !c.retained("generation/01") {
			t.Fatal("malformed typed key authorized reclamation")
		}
	})
	t.Run("invalid-seed-before-db-creation", func(t *testing.T) {
		fs := vfs.NewMem()
		model := pebbleModelFixture()
		old, err := json.Marshal(model)
		checkContract(t, err)
		rows, err := catalogPebbleManifestRows(model)
		checkContract(t, err)
		rows["unknown/key"] = []byte(`{}`)
		opts := pebbleSpikeOptions(fs)
		opts.Model = &model
		if _, err = openCatalogPebbleAdapter("catalog", opts, &catalogPebbleState{Epoch: 7, Rows: rows}); err == nil {
			t.Fatal("invalid typed seed selected")
		}
		pebbleSpikeNoDBFiles(t, fs)
		current, err := json.Marshal(model)
		checkContract(t, err)
		if !bytes.Equal(old, current) {
			t.Fatal("refused seed changed caller model")
		}
	})
	t.Run("complete-typed-fallback", func(t *testing.T) {
		c, model := pebbleModelAdapter(t, pebbleModelFixture())
		good := catalogRecord{Revision: 2, Fingerprint: "good", Value: json.RawMessage(`{"good":true}`)}
		raw, err := json.Marshal(good)
		checkContract(t, err)
		pebbleSpikePublish(t, c, "good", catalogPebbleChange{Key: "record/nested/record", Value: raw})
		bad := catalogRecord{Revision: 3, Fingerprint: "bad", Value: json.RawMessage(`{"bad":true}`)}
		raw, err = json.Marshal(bad)
		checkContract(t, err)
		pebbleSpikePublish(t, c, "bad", catalogPebbleChange{Key: "record/nested/record", Value: raw}, catalogPebbleChange{Key: "source/missing-external", Value: []byte("true")})
		c.opts.Validate = func(state catalogPebbleState) error {
			m, err := catalogPebbleManifestFromRows(state)
			if err != nil {
				return err
			}
			if m.PublishedSources["missing-external"] {
				return &damagedObject{errors.New("missing selected external inventory")}
			}
			return nil
		}
		checkContract(t, c.reopen())
		if model.Epoch != 10 || !reflect.DeepEqual(model.Records["nested/record"], good) || model.PublishedSources["missing-external"] || c.header.Previous != 0 {
			t.Fatal("typed fallback mixed predecessor state")
		}
	})
	t.Run("bounded-keyed-cost", func(t *testing.T) {
		var control catalogPebbleCounts
		for index, size := range []int{16, 4096} {
			t.Run(fmt.Sprint(size), func(t *testing.T) {
				initial := pebbleModelFixture()
				for i := 0; i < size; i++ {
					initial.Records[fmt.Sprint("retained/", i)] = catalogRecord{Revision: 1, Fingerprint: "retained", Value: json.RawMessage(`{"retained":true}`)}
				}
				c, model := pebbleModelAdapter(t, initial)
				bulk := make([]catalogPebbleChange, 0, size)
				for i := 0; i < size; i++ {
					raw, err := json.Marshal(catalogRecord{Revision: 2, Fingerprint: "bulk", Value: json.RawMessage(`{"bulk":true}`)})
					checkContract(t, err)
					bulk = append(bulk, catalogPebbleChange{Key: fmt.Sprint("record/retained/", i), Value: raw})
				}
				pebbleSpikePublish(t, c, "bulk", bulk...)
				// Make unrelated encodings observably wrong. A point transition
				// must not inspect or re-encode these unchanged typed values.
				for i := 0; i < size; i++ {
					key := fmt.Sprint("retained/", i)
					record := model.Records[key]
					record.Value = json.RawMessage(`not JSON`)
					model.Records[key] = record
				}
				c.counts = catalogPebbleCounts{}
				raw, err := json.Marshal(catalogRecord{Revision: 2, Fingerprint: "point", Value: json.RawMessage(`{"point":true}`)})
				checkContract(t, err)
				pebbleSpikePublish(t, c, "point", catalogPebbleChange{Key: "record/nested/record", Value: raw})
				t.Logf("retained=%d counts=%+v", size, c.counts)
				if c.counts.Reads != 4 || c.counts.Encodes != 5 || c.counts.Scans != 0 || c.counts.Writes != 4 || c.counts.Syncs != 1 {
					t.Fatal("typed point transition scanned/encoded unrelated state or repeated Sync")
				}
				if index == 0 {
					control = c.counts
				} else if c.counts != control {
					t.Fatalf("typed cost grew: %+v vs %+v", control, c.counts)
				}
				if len(c.rows) > 2 {
					t.Fatal("native outcome cache grew with transitions")
				}
				for key := range c.rows {
					if !strings.HasPrefix(key, "operation/") {
						t.Fatalf("logical raw row retained: %q", key)
					}
				}
			})
		}
	})
}
