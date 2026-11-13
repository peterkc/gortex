//go:build darwin || linux

package store_pebble

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"testing"
)

func TestCatalogPebbleCommitAuxiliaryState(t *testing.T) {
	t.Run("reservation-does-not-select", func(t *testing.T) {
		c, model := pebbleModelAdapter(t, pebbleModelFixture())
		pebbleSpikePublish(t, c, "selected", catalogPebbleChange{Key: "source/selected", Value: []byte("true")})
		oldHeader := c.header
		oldModel, err := json.Marshal(model)
		checkContract(t, err)
		oldBefore, err := json.Marshal(c.before)
		checkContract(t, err)
		key := "a/attempt/" + digest([]byte("attempt"))
		c.counts = catalogPebbleCounts{}
		checkContract(t, c.commitAuxiliary(t.Context(), []catalogPebbleChange{{Key: key, Value: []byte(`{"attempt":true}`)}, {Key: "a/reservation", Value: []byte("99")}}))
		current, err := json.Marshal(model)
		checkContract(t, err)
		before, err := json.Marshal(c.before)
		checkContract(t, err)
		if !reflect.DeepEqual(c.header, oldHeader) || !bytes.Equal(current, oldModel) || !bytes.Equal(before, oldBefore) || c.counts.Syncs != 1 {
			t.Fatal("reservation selected a version or replaced the predecessor")
		}
		rows, err := c.auxiliaryAttempts()
		checkContract(t, err)
		if len(rows) != 1 || string(rows[digest([]byte("attempt"))]) != `{"attempt":true}` {
			t.Fatal("native attempts missing")
		}
		checkContract(t, c.reopen())
		if !reflect.DeepEqual(c.header, oldHeader) {
			t.Fatal("auxiliary restart changed selected header")
		}
		raw, err := c.auxiliary("a/reservation")
		checkContract(t, err)
		if string(raw) != "99" {
			t.Fatal("reservation lost across reopen")
		}
	})
	for _, point := range []string{"manifest_write", "pointer_replace"} {
		t.Run("proof-and-selection-"+point, func(t *testing.T) {
			c, model := pebbleModelAdapter(t, pebbleModelFixture())
			key := "a/proof/" + digest([]byte("proof body"))
			body := []byte(`{"proof":"body"}`)
			injected := errors.New("stop proof selection")
			c.opts.Fault = func(name string) error {
				if name == point {
					return injected
				}
				return nil
			}
			p, err := c.begin()
			checkContract(t, err)
			_, err = p.publish(t.Context(), catalogPebbleRequest{Operation: "proof", InputDigest: "proof", Changes: []catalogPebbleChange{{Key: "source/proof", Value: []byte("true")}}, Auxiliary: []catalogPebbleChange{{Key: key, Value: body}}})
			if !errors.Is(err, injected) {
				t.Fatalf("fault=%v", err)
			}
			if model.PublishedSources["proof"] {
				t.Fatal("uncertain proof selection admitted model")
			}
			checkContract(t, c.reopen())
			raw, err := c.auxiliary(key)
			if point == "manifest_write" {
				if !errors.Is(err, os.ErrNotExist) || model.PublishedSources["proof"] {
					t.Fatal("pre-Sync proof or header became durable")
				}
			} else {
				checkContract(t, err)
				if !bytes.Equal(raw, body) || !model.PublishedSources["proof"] {
					t.Fatal("proof body/header split across Sync")
				}
			}
			for k := range c.rows {
				if catalogPebbleAuxiliaryKey(k) {
					t.Fatal("auxiliary body loaded into current model")
				}
			}
		})
	}
	t.Run("auxiliary-refusals-have-no-effect", func(t *testing.T) {
		c, model := pebbleModelAdapter(t, pebbleModelFixture())
		before, err := json.Marshal(model)
		checkContract(t, err)
		for _, changes := range [][]catalogPebbleChange{
			{{Key: "h", Value: []byte(`{}`)}},
			{{Key: "a/attempt/not-a-digest", Value: []byte(`{}`)}},
			{{Key: "a/reservation", Value: []byte("1")}, {Key: "a/reservation", Value: []byte("2")}},
			{{Key: "a/reservation", Value: []byte("invalid JSON")}},
		} {
			counts := c.counts
			if err := c.commitAuxiliary(t.Context(), changes); err == nil {
				t.Fatal("invalid auxiliary write accepted")
			}
			if c.counts.Writes != counts.Writes || c.counts.Syncs != counts.Syncs {
				t.Fatal("invalid auxiliary request staged writes/Sync")
			}
		}
		current, err := json.Marshal(model)
		checkContract(t, err)
		if !bytes.Equal(before, current) {
			t.Fatal("auxiliary refusal changed logical model")
		}
	})
}
