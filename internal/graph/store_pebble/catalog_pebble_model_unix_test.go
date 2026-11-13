//go:build darwin || linux

package store_pebble

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
)

func pebbleModelFixture() catalogManifest {
	m := emptyManifest()
	m.Epoch = 7
	m.Predecessor = digest([]byte("previous"))
	m.GenerationHighWater = 2
	version := versionRef{Repository: "R", View: "nested/路径", Version: "v1"}
	reference := sealedReference{Generation: 1, Version: version, Seal: digest([]byte("seal")), InputDigest: digest([]byte("inputs"))}
	m.Versions[version.key()] = reference
	m.SealedGenerations[1] = reference
	m.Routes["nested/路径/route"] = version
	m.Records["nested/record"] = catalogRecord{Revision: 1, Fingerprint: "record", Value: json.RawMessage(`{"kept":true}`)}
	m.Operations["op"] = operationWitness{Operation: "op", InputDigest: "inputs", PublicationDigest: "publication", Epoch: m.Epoch, Predecessor: m.Predecessor, Versions: map[string]versionRef{"first": version}}
	m.CleanupFences["retired"] = "fence"
	m.Attachments["attachment"] = contractAttachmentRecord{Epoch: 7, InputKeys: []string{"input"}, SourceKeys: []string{}, SourceGenerations: []int64{1}, ProofDigest: digest([]byte("proof"))}
	m.PublishedInputs["input"] = true
	m.PublishedSources["source"] = true
	return m
}
func TestCatalogPebbleCommitTypedModelCodec(t *testing.T) {
	t.Run("complete-keyed-roundtrip", func(t *testing.T) {
		original := pebbleModelFixture()
		rows, err := catalogPebbleManifestRows(original)
		checkContract(t, err)
		if len(rows) != 10 {
			t.Fatalf("keyed rows=%d", len(rows))
		}
		rows["operation/catalog:init"] = []byte(`{"system":"not-a-logical-row"}`)
		reopened, err := catalogPebbleManifestFromRows(catalogPebbleState{Epoch: original.Epoch, Rows: rows})
		checkContract(t, err)
		if !reflect.DeepEqual(original, reopened) {
			t.Fatal("keyed model changed map, scalar, nil/empty or witness state")
		}
		for key, want := range rows {
			if key == "operation/catalog:init" {
				continue
			}
			got, found, err := catalogPebbleManifestRow(reopened, key)
			checkContract(t, err)
			if !found || !bytes.Equal(got, want) {
				t.Fatalf("point row differs: %q", key)
			}
		}
		original.HistoryRoot = digest([]byte("obsolete"))
		if _, err := catalogPebbleManifestRows(original); err == nil {
			t.Fatal("old history root encoded")
		}
	})
	t.Run("stage-does-not-admit", func(t *testing.T) {
		model := pebbleModelFixture()
		before, err := json.Marshal(model)
		checkContract(t, err)
		next := catalogRecord{Revision: 2, Fingerprint: "next", Value: json.RawMessage(`{"next":true}`)}
		raw, err := json.Marshal(next)
		checkContract(t, err)
		apply, err := catalogPebbleStageManifest(&model, 8, []catalogPebbleChange{{Key: "record/nested/record", Value: raw}, {Key: "route/nested/路径/route", Delete: true}})
		checkContract(t, err)
		stillOld, err := json.Marshal(model)
		checkContract(t, err)
		if !bytes.Equal(stillOld, before) {
			t.Fatal("staging admitted pending state")
		}
		apply()
		if model.Epoch != 8 || !reflect.DeepEqual(model.Records["nested/record"], next) || len(model.Routes) != 0 {
			t.Fatal("prepared tuple not applied together")
		}
	})
	t.Run("refusals-have-no-effect", func(t *testing.T) {
		for name, changes := range map[string][]catalogPebbleChange{
			"unknown-family": {{Key: "unknown/row", Value: []byte(`{}`)}},
			"invalid-utf8":   {{Key: "record/" + string([]byte{0xff}), Delete: true}},
			"numeric-alias":  {{Key: "generation/01", Delete: true}},
			"bad-number":     {{Key: "generation/-1", Delete: true}},
			"unknown-field":  {{Key: "record/nested/record", Value: []byte(`{"unexpected":true}`)}},
			"trailing":       {{Key: "record/nested/record", Value: []byte(`{} {}`)}},
			"duplicate":      {{Key: "record/nested/record", Delete: true}, {Key: "record/nested/record", Delete: true}},
			"scalar-delete":  {{Key: "catalog/scalars", Delete: true}},
			"late-invalid":   {{Key: "record/nested/record", Delete: true}, {Key: "unknown/row", Value: []byte(`{}`)}},
		} {
			t.Run(name, func(t *testing.T) {
				model := pebbleModelFixture()
				before, err := json.Marshal(model)
				checkContract(t, err)
				if apply, err := catalogPebbleStageManifest(&model, 8, changes); err == nil || apply != nil {
					t.Fatal("invalid tuple staged")
				}
				after, err := json.Marshal(model)
				checkContract(t, err)
				if !bytes.Equal(before, after) {
					t.Fatal("refused tuple changed model")
				}
			})
		}
		model := pebbleModelFixture()
		rows, err := catalogPebbleManifestRows(model)
		checkContract(t, err)
		delete(rows, "catalog/scalars")
		if _, err := catalogPebbleManifestFromRows(catalogPebbleState{Epoch: 7, Rows: rows}); err == nil {
			t.Fatal("missing scalar row admitted")
		}
	})
	t.Run("scalar-error-identities", func(t *testing.T) {
		for _, test := range []struct {
			scalar catalogPebbleScalars
			kind   errorKind
		}{
			{catalogPebbleScalars{Format: catalogFormat + 1}, unsupported},
			{catalogPebbleScalars{Format: catalogFormat, GenerationHighWater: -1}, corruptPayload},
		} {
			model := pebbleModelFixture()
			before, err := json.Marshal(model)
			checkContract(t, err)
			raw, err := json.Marshal(test.scalar)
			checkContract(t, err)
			apply, err := catalogPebbleStageManifest(&model, 8, []catalogPebbleChange{{Key: "catalog/scalars", Value: raw}})
			wantKind(t, err, test.kind)
			if apply != nil {
				t.Fatal("invalid scalars staged")
			}
			after, err := json.Marshal(model)
			checkContract(t, err)
			if !bytes.Equal(before, after) {
				t.Fatal("scalar refusal changed model")
			}
		}
	})
	t.Run("resource-cap-precedes-decoding", func(t *testing.T) {
		raw := bytes.Repeat([]byte{'a'}, maxCatalogBytes+1)
		raw[0], raw[len(raw)-1] = '"', '"'
		raw[maxCatalogBytes-1] = '"'
		_, err := catalogPebbleValue[string](raw[:maxCatalogBytes])
		checkContract(t, err)
		raw[maxCatalogBytes-1] = 'a'
		_, err = catalogPebbleValue[string](raw)
		wantKind(t, err, resourceCap)
	})
	t.Run("one-row-does-not-encode-unrelated-values", func(t *testing.T) {
		for _, size := range []int{16, 4096} {
			t.Run(fmt.Sprint(size), func(t *testing.T) {
				model := pebbleModelFixture()
				for i := 0; i < size; i++ {
					model.Records[fmt.Sprint("unrelated/", i)] = catalogRecord{Revision: 1, Fingerprint: "unrelated", Value: json.RawMessage(`not JSON`)}
				}
				row, found, err := catalogPebbleManifestRow(model, "record/nested/record")
				checkContract(t, err)
				if !found {
					t.Fatal("target row missing")
				}
				apply, err := catalogPebbleStageManifest(&model, 8, []catalogPebbleChange{{Key: "record/nested/record", Value: row}})
				checkContract(t, err)
				apply()
				if len(model.Records) != size+1 || model.Epoch != 8 {
					t.Fatal("point operation changed unrelated rows")
				}
			})
		}
	})
}
