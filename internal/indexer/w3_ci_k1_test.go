package indexer

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer/merkle"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/pathkey"
	"go.uber.org/zap"
)

const (
	w3K1Go = `package sample
func intrinsic(xs []int) int { return len(xs) }
func shadowed(len func([]int) int, xs []int) int { return len(xs) }
func ordinary() { externalCall() }
`
	w3K1JS = `function sample() { [1].slice(0); }
`
	w3K1Vue = `<template><div/></template>
<script setup lang="ts">
function sample() {
  [1].slice(0);
}
</script>
`
	w3K1None = `package sample
func ordinary() { externalCall() }
`
	w3K1Stream = "parse-receipts.ndjson"
)

type w3K1Identity struct {
	Input           rebuildInput `json:"input"`
	ExtractorRecipe string       `json:"extractor_recipe"`
	Key             string       `json:"key"`
	SHA256          string       `json:"sha256"`
	PayloadBytes    int          `json:"payload_bytes"`
}

type w3K1Record struct {
	w3K1Identity
	Base   store_pebble.ParseFacts `json:"base"`
	Hints  []w3K1Hint              `json:"receiver_hints_v1"`
	Reused bool                    `json:"reused"`
}

type w3K1Witness struct {
	identity w3K1Identity
	base     store_pebble.ParseFacts
}

type w3K1FixtureReceipt struct {
	w3K1Witness
	key      rebuildDigest
	envelope []byte
	stream   []byte
	digest   [32]byte
	record   w3K1Record
}

var w3K1MissingList = errors.New("K1 missing receiver_hints_v1 list")

// A null wire value is not the exact empty string of an optional typed hint.
func (h *w3K1Hint) UnmarshalJSON(data []byte) error {
	type plain w3K1Hint
	wire := struct {
		*plain
		Hints map[string]*string `json:"hints"`
	}{plain: (*plain)(h)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	h.Hints = make(map[string]string, len(wire.Hints))
	for key, value := range wire.Hints {
		if value == nil {
			return fmt.Errorf("K1 non-string hint %q", key)
		}
		h.Hints[key] = *value
	}
	return nil
}

// This one-receipt validator is for the synthetic CI arm, not a historical reader.
// The trusted stream digest and checked typed witness are separate from input bytes.
func w3K1CheckStream(stream []byte, digest [32]byte, witness w3K1Witness) (w3K1Record, error) {
	var record w3K1Record
	if sha256.Sum256(stream) != digest {
		return record, errors.New("K1 transport digest mismatch")
	}
	if bytes.Count(stream, []byte{'\n'}) != 1 || stream[len(stream)-1] != '\n' {
		return record, errors.New("K1 expected exactly one complete receipt line")
	}
	if err := json.Unmarshal(stream, &record); err != nil {
		return w3K1Record{}, fmt.Errorf("K1 receipt JSON: %w", err)
	}
	if record.w3K1Identity != witness.identity || record.Base.File.FilePath != witness.identity.Input.Path ||
		record.Base.EffectiveLanguage != witness.base.EffectiveLanguage {
		return w3K1Record{}, errors.New("K1 receipt identity mismatch")
	}
	if record.Hints == nil {
		return w3K1Record{}, w3K1MissingList
	}
	if len(record.Base.Edges) != len(witness.base.Edges) {
		return w3K1Record{}, errors.New("K1 receipt edge count mismatch")
	}
	for i, edge := range record.Base.Edges {
		if edge == nil || w3K1SiteOf(edge) != w3K1SiteOf(witness.base.Edges[i]) {
			return w3K1Record{}, fmt.Errorf("K1 receipt edge identity mismatch at ordinal %d", i+1)
		}
	}
	prior := 0
	for _, hint := range record.Hints {
		if hint.Ordinal <= prior || hint.Ordinal > len(witness.base.Edges) {
			return w3K1Record{}, errors.New("K1 invalid or duplicate hint ordinal")
		}
		prior = hint.Ordinal
		edge := witness.base.Edges[hint.Ordinal-1]
		if edge.Kind != graph.EdgeCalls || hint.w3K1Site != w3K1SiteOf(edge) {
			return w3K1Record{}, errors.New("K1 hint is not the Call at its ordinal")
		}
	}
	typed, err := w3K1Project(witness.base.Edges)
	if err != nil {
		return w3K1Record{}, err
	}
	if !reflect.DeepEqual(record.Hints, typed) {
		return w3K1Record{}, errors.New("K1 sparse hints differ from typed receipt")
	}
	return record, nil
}

func TestW3CIProductK1SparseHints(t *testing.T) {
	t.Setenv("W3_PRODUCT_CHILD", "1")
	t.Setenv("W3_SCOPE", "mixed")
	root, src := rebuildInputFixture(t)
	reg := parser.NewRegistry()
	goExtractor := languages.NewGoExtractor()
	reg.Register(goExtractor)
	reg.Register(languages.NewJavaScriptExtractor())
	reg.Register(languages.NewVueExtractor())
	idx := New(graph.New(), reg, config.Default().Index, zap.NewNop())
	t.Cleanup(idx.Close)
	idx.SetRootPath(root)
	idx.installRebuildParsePolicy(freezeRebuildParsePolicy(root, idx.config))
	store := rebuildParseStore{dir: t.TempDir(), limit: 1 << 20}
	bounds := rebuildTransformBounds{FileBytes: 4096, CaptureBytes: 4096}
	recipe := rebuildDigest{1}

	var goReceipt, jsReceipt, hostReceipt w3K1FixtureReceipt
	if !t.Run("cold_warm_go", func(t *testing.T) {
		goReceipt = w3K1Capture(t, idx, store, root, src, "sample.go", "go", w3K1Go, recipe, bounds)
		positive := w3K1Site{"sample.go::intrinsic", graph.EdgeCalls, "unresolved::len", "sample.go", 2}
		shadowed := w3K1Site{"sample.go::shadowed", graph.EdgeCalls, "unresolved::len", "sample.go", 3}
		ordinary := w3K1Site{"sample.go::ordinary", graph.EdgeCalls, "unresolved::externalCall", "sample.go", 4}
		w3K1AssertHints(t, goReceipt, w3K1Hint{w3K1Ordinal(t, goReceipt.base.Edges, positive), positive, map[string]string{
			"platform_receiver_language": "go", "platform_receiver_form": "unbound", "platform_receiver_name": "len",
		}}, w3K1Hint{w3K1Ordinal(t, goReceipt.base.Edges, shadowed), shadowed, map[string]string{
			"platform_receiver_language": "go", "platform_receiver_form": "shadowed", "platform_receiver_name": "len",
		}})
		w3K1Ordinal(t, goReceipt.base.Edges, ordinary)
	}) || !t.Run("cold_warm_javascript", func(t *testing.T) {
		jsReceipt = w3K1Capture(t, idx, store, root, src, "array.js", "javascript", w3K1JS, recipe, bounds)
		site := w3K1Site{"array.js::sample", graph.EdgeCalls, "unresolved::*.slice", "array.js", 1}
		w3K1AssertHints(t, jsReceipt, w3K1Hint{w3K1Ordinal(t, jsReceipt.base.Edges, site), site, map[string]string{
			"platform_receiver_language": "javascript", "platform_receiver_form": "instance", "platform_receiver_family": "array",
		}})
	}) || !t.Run("cold_warm_no_hint", func(t *testing.T) {
		none := w3K1Capture(t, idx, store, root, src, "ordinary.go", "go", w3K1None, recipe, bounds)
		w3K1Ordinal(t, none.base.Edges, w3K1Site{"ordinary.go::ordinary", graph.EdgeCalls, "unresolved::externalCall", "ordinary.go", 2})
		require.NotNil(t, none.record.Hints, "a present [] is not a missing list")
		require.Empty(t, none.record.Hints, "an ordinary Call grants no hint proof")
	}) || !t.Run("cold_warm_host", func(t *testing.T) {
		hostReceipt = w3K1Capture(t, idx, store, root, src, "View.vue", "vue", w3K1Vue, recipe, bounds)
		require.Len(t, hostReceipt.record.Hints, 1)
		hint := hostReceipt.record.Hints[0]
		require.Equal(t, graph.EdgeCalls, hint.Kind)
		require.Equal(t, "unresolved::*.slice", hint.To)
		require.Equal(t, "View.vue", hint.FilePath)
		require.Equal(t, 4, hint.Line)
		require.Equal(t, w3K1Ordinal(t, hostReceipt.base.Edges, hint.w3K1Site), hint.Ordinal)
		require.Equal(t, map[string]string{
			"platform_receiver_language": "typescript", "platform_receiver_form": "instance", "platform_receiver_family": "array",
		}, hint.Hints)
	}) {
		t.FailNow()
	}

	t.Run("absolute_occurrences", func(t *testing.T) {
		w3K1TestOccurrences(t, idx, recipe)
	})
	t.Run("stream_refusals", func(t *testing.T) {
		w3K1TestStream(t, goReceipt, jsReceipt)
	})
	t.Run("raw_refusals", func(t *testing.T) {
		// Full typed fixture rows from actual extraction, not ordinary receipt JSON.
		// The native-mode fixture runs the uninstrumented parser on the same bytes.
		product, _, err := idx.extractPreparedRebuildFileWithContractFacts(t.Context(), "sample.go", goExtractor, []byte(w3K1Go), []byte(w3K1Go))
		require.NoError(t, err)
		native, err := parser.Extract(goExtractor, "sample.go", []byte(w3K1Go), idx.extractionOptionsValue())
		require.NoError(t, err)
		defer native.ReleaseTree()
		w3K1TestRaw(t, goReceipt, product.Edges, native.Edges, hostReceipt)
	})
	t.Run("wrong_receipt", func(t *testing.T) {
		require.NotEqual(t, goReceipt.key, jsReceipt.key)
		bad := rebuildParseStore{dir: t.TempDir(), limit: store.limit}
		observation := t.TempDir()
		t.Setenv("W3_OUT", observation)
		require.NoError(t, os.WriteFile(bad.entry(goReceipt.key), jsReceipt.envelope, 0o600))
		_, _, reused, err := idx.loadRebuildFileWithContractFacts(t.Context(), nil, bad, goReceipt.identity.Input, recipe, bounds)
		require.ErrorIs(t, err, errParseEntryCorrupt)
		require.False(t, reused)
		require.NoFileExists(t, filepath.Join(observation, w3K1Stream))

		// A valid envelope for A cannot make B's fully decoded owner be A.
		bad.dir = t.TempDir()
		require.NoError(t, bad.write(goReceipt.key, jsReceipt.envelope[parseEntryHeader:]))
		_, _, reused, err = idx.loadRebuildFileWithContractFacts(t.Context(), nil, bad, goReceipt.identity.Input, recipe, bounds)
		require.ErrorIs(t, err, errParseEntryCorrupt)
		require.ErrorContains(t, err, "file identity differs")
		require.False(t, reused)
		require.NoFileExists(t, filepath.Join(observation, w3K1Stream))
	})
	t.Run("append_failure_and_disabled", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "missing")
		t.Setenv("W3_OUT", out)
		_, _, reused, err := idx.loadRebuildFileWithContractFacts(t.Context(), nil, store, goReceipt.identity.Input, recipe, bounds)
		require.ErrorIs(t, err, os.ErrNotExist)
		require.False(t, reused)
		require.NoFileExists(t, filepath.Join(out, w3K1Stream))
		t.Setenv("W3_PRODUCT_CHILD", "0")
		_, _, reused, err = idx.loadRebuildFileWithContractFacts(t.Context(), nil, store, goReceipt.identity.Input, recipe, bounds)
		require.NoError(t, err)
		require.True(t, reused)
		require.NoFileExists(t, filepath.Join(out, w3K1Stream))
	})
	if !t.Failed() {
		t.Log("W3_CI_K1_SPARSE_HINTS_COMPLETED")
	}
}

func w3K1Capture(t *testing.T, idx *Indexer, store rebuildParseStore, root string, src source.ContentSource,
	path, language, text string, recipe rebuildDigest, bounds rebuildTransformBounds,
) w3K1FixtureReceipt {
	t.Helper()
	ctx := t.Context()
	raw := []byte(text)
	writeFile(t, filepath.Join(root, path), text)
	input, frozen, err := readRebuildInput(ctx, src, path, language, int64(bounds.FileBytes))
	require.NoError(t, err)
	require.Equal(t, raw, frozen)
	require.Equal(t, rebuildInput{Path: path, Language: language, Kind: merkle.RegularFile,
		Size: int64(len(raw)), Content: blake3.Sum256(raw)}, input)
	extractorRecipe := idx.rebuildExtractorRecipe(recipe, input)
	key := input.parseKey(extractorRecipe)
	coldOut := t.TempDir()
	t.Setenv("W3_OUT", coldOut)
	_, _, reused, err := idx.loadRebuildFileWithContractFacts(ctx, src, store, input, recipe, bounds)
	require.NoError(t, err, "cold loader setup")
	require.False(t, reused)
	cold, err := os.ReadFile(filepath.Join(coldOut, w3K1Stream))
	require.NoError(t, err, "cold receipt append")

	payload, err := store.read(key)
	require.NoError(t, err)
	envelope, err := os.ReadFile(store.entry(key))
	require.NoError(t, err)
	require.Len(t, envelope, 65+len(payload))
	require.Equal(t, byte(1), envelope[0])
	require.Equal(t, key[:], envelope[1:33])
	checksum := blake3.Sum256(payload)
	require.Equal(t, checksum[:], envelope[33:65])
	require.Equal(t, payload, envelope[65:])
	base, facts, _, err := store_pebble.DecodeContractParseFacts(payload)
	require.NoError(t, err)
	require.NotNil(t, facts)
	require.Equal(t, input.Path, base.File.FilePath)
	require.Equal(t, language, base.EffectiveLanguage)
	witness := w3K1Witness{w3K1Identity{input, fmt.Sprintf("%x", extractorRecipe), fmt.Sprintf("%x", key), fmt.Sprintf("%x", sha256.Sum256(payload)), len(payload)}, base}
	digest := sha256.Sum256(cold) // pinned before any control mutates candidate bytes
	record, err := w3K1CheckStream(cold, digest, witness)
	require.NoError(t, err, "cold receipt projection")
	require.False(t, record.Reused)

	require.NoError(t, os.Remove(filepath.Join(root, path)))
	warmOut := t.TempDir()
	t.Setenv("W3_OUT", warmOut)
	before := parser.ParseCount()
	_, _, reused, err = idx.loadRebuildFileWithContractFacts(ctx, nil, store, input, recipe, bounds)
	require.NoError(t, err)
	require.True(t, reused)
	require.Equal(t, before, parser.ParseCount(), "warm loader must not parse")
	warm, err := os.ReadFile(filepath.Join(warmOut, w3K1Stream))
	require.NoError(t, err)
	warmRecord, err := w3K1CheckStream(warm, sha256.Sum256(warm), witness)
	require.NoError(t, err)
	require.True(t, warmRecord.Reused)
	coldFields, warmFields := w3K1Fields(t, cold), w3K1Fields(t, warm)
	require.Len(t, coldFields, 9)
	require.Equal(t, w3K1JSON(t, base), coldFields["base"], "preserve the legacy base projection")
	require.Equal(t, w3K1JSON(t, facts), coldFields["contract_facts"], "preserve the full legacy contract projection")
	delete(coldFields, "reused")
	delete(warmFields, "reused")
	require.Equal(t, coldFields, warmFields, "warm replay changes only reused")
	return w3K1FixtureReceipt{witness, key, envelope, cold, digest, record}
}

func w3K1TestOccurrences(t *testing.T, idx *Indexer, recipe rebuildDigest) {
	t.Helper()
	input := rebuildInput{Path: "occurrences.go", Language: "go"}
	extractorRecipe := idx.rebuildExtractorRecipe(recipe, input)
	key := input.parseKey(extractorRecipe)
	site := w3K1Site{"occurrences.go::caller", graph.EdgeCalls, "unresolved::method", "occurrences.go", 7}
	call := graph.Edge{From: site.From, Kind: site.Kind, To: site.To, FilePath: site.FilePath, Line: site.Line}
	first, second, nonCall := call, call, call
	first.Meta = map[string]any{
		"platform_receiver_language": "go", "platform_receiver_form": "instance",
		"platform_receiver_family": "tranche", "platform_receiver_name": "méthod",
		"platform_receiver_module": "", "platform_receiver_decoy": "not part of K1",
	}
	second.Meta = maps.Clone(first.Meta)
	delete(second.Meta, "platform_receiver_module")
	second.Meta["platform_receiver_family"] = "other"
	nonCall.Kind = graph.EdgeImports
	nonCall.Meta = first.Meta // Even all five fields do not make this a Call.
	base := store_pebble.ParseFacts{
		File: graph.FileMetaRow{FilePath: input.Path}, EffectiveLanguage: input.Language,
		Edges: []*graph.Edge{&nonCall, &first, &call, &nonCall, &second},
	}
	facts := &contracts.FileFacts{
		Shapes: map[string]*contracts.Shape{}, Handlers: map[string]contracts.HandlerFacts{},
	}
	payload, err := store_pebble.EncodeContractParseFacts(base, facts)
	require.NoError(t, err)
	checked, checkedFacts, err := idx.decodeRebuildFileReceipt(input, payload)
	require.NoError(t, err)
	out := t.TempDir()
	t.Setenv("W3_OUT", out)
	require.NoError(t, w3ProductReceipt(input, extractorRecipe, key, payload, checked, checkedFacts, false))
	stream, err := os.ReadFile(filepath.Join(out, w3K1Stream))
	require.NoError(t, err)
	witness := w3K1Witness{w3K1Identity{input, fmt.Sprintf("%x", extractorRecipe), fmt.Sprintf("%x", key), fmt.Sprintf("%x", sha256.Sum256(payload)), len(payload)}, checked}
	record, err := w3K1CheckStream(stream, sha256.Sum256(stream), witness)
	require.NoError(t, err)
	require.Equal(t, []w3K1Hint{
		{2, site, map[string]string{
			"platform_receiver_language": "go", "platform_receiver_form": "instance",
			"platform_receiver_family": "tranche", "platform_receiver_name": "méthod",
			"platform_receiver_module": "",
		}},
		{5, site, map[string]string{
			"platform_receiver_language": "go", "platform_receiver_form": "instance",
			"platform_receiver_family": "other", "platform_receiver_name": "méthod",
		}},
	}, record.Hints)
	restored, err := store_pebble.EncodeContractParseFacts(checked, checkedFacts)
	require.NoError(t, err)
	require.Equal(t, payload, restored, "observation must not change the checked typed values")

	t.Run("malformed_observer_input", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*graph.Edge)
			cause  string
		}{
			{"non_string", func(e *graph.Edge) { e.Meta["platform_receiver_module"] = 42 }, "platform_receiver_module is not a string"},
			{"unknown_form", func(e *graph.Edge) { e.Meta["platform_receiver_form"] = "unknown" }, "malformed Call or required hint"},
			{"invalid_hint_utf8", func(e *graph.Edge) { e.Meta["platform_receiver_name"] = "\xff" }, "platform_receiver_name is not valid UTF-8"},
			{"invalid_key_utf8", func(e *graph.Edge) { e.From += "\xff" }, "Call key is not valid UTF-8"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				candidate := base
				bad := first
				bad.Meta = maps.Clone(first.Meta)
				tc.mutate(&bad)
				candidate.Edges = slices.Clone(base.Edges)
				candidate.Edges[1] = &bad
				badPayload, err := store_pebble.EncodeContractParseFacts(candidate, facts)
				require.NoError(t, err)
				badBase, badFacts, err := idx.decodeRebuildFileReceipt(input, badPayload)
				require.NoError(t, err)
				badOut := t.TempDir()
				t.Setenv("W3_OUT", badOut)
				err = w3ProductReceipt(input, extractorRecipe, key, badPayload, badBase, badFacts, false)
				require.ErrorContains(t, err, "receiver hint ordinal 2: "+tc.cause)
				require.NoFileExists(t, filepath.Join(badOut, w3K1Stream))
			})
		}
		t.Run("invalid_owner_utf8", func(t *testing.T) {
			owner := input
			owner.Path += "\xff"
			candidate := base
			candidate.File.FilePath = owner.Path
			badPayload, err := store_pebble.EncodeContractParseFacts(candidate, facts)
			require.NoError(t, err)
			badBase, badFacts, err := idx.decodeRebuildFileReceipt(owner, badPayload)
			require.NoError(t, err)
			badOut := t.TempDir()
			t.Setenv("W3_OUT", badOut)
			err = w3ProductReceipt(owner, extractorRecipe, owner.parseKey(extractorRecipe), badPayload, badBase, badFacts, false)
			require.ErrorContains(t, err, "is not valid UTF-8")
			require.NoFileExists(t, filepath.Join(badOut, w3K1Stream))
		})
	})
}

func w3K1AssertHints(t *testing.T, receipt w3K1FixtureReceipt, want ...w3K1Hint) {
	t.Helper()
	slices.SortFunc(want, func(a, b w3K1Hint) int { return a.Ordinal - b.Ordinal })
	require.Equal(t, want, receipt.record.Hints, "fixture literals and absolute ordinals")
}

func w3K1Ordinal(t *testing.T, edges []*graph.Edge, site w3K1Site) int {
	t.Helper()
	ordinal, count := w3K1Occurrences(edges, site)
	require.Equal(t, 1, count, "fixture must have one occurrence of %+v", site)
	return ordinal
}

func w3K1Fields(t *testing.T, stream []byte) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(stream, &fields))
	return fields
}

func w3K1JSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	wire, err := json.Marshal(v)
	require.NoError(t, err)
	return wire
}

func w3K1TestStream(t *testing.T, goReceipt, foreign w3K1FixtureReceipt) {
	t.Helper()
	t.Run("transport_digest", func(t *testing.T) {
		changed := bytes.Clone(goReceipt.stream)
		changed[len(changed)-1] = ' '
		_, err := w3K1CheckStream(changed, goReceipt.digest, goReceipt.w3K1Witness)
		require.EqualError(t, err, "K1 transport digest mismatch")
	})
	t.Run("duplicated_receipt", func(t *testing.T) {
		changed := append(bytes.Clone(goReceipt.stream), goReceipt.stream...)
		_, err := w3K1CheckStream(changed, sha256.Sum256(changed), goReceipt.w3K1Witness)
		require.EqualError(t, err, "K1 expected exactly one complete receipt line")
	})

	// These bytes deliberately pass only the transport check. They are not seals.
	check := func(t *testing.T, fields map[string]json.RawMessage, want string) {
		t.Helper()
		candidate := append(w3K1JSON(t, fields), '\n')
		_, err := w3K1CheckStream(candidate, sha256.Sum256(candidate), goReceipt.w3K1Witness)
		require.EqualError(t, err, want)
	}
	t.Run("missing_list", func(t *testing.T) {
		fields := w3K1Fields(t, goReceipt.stream)
		delete(fields, "receiver_hints_v1")
		check(t, fields, w3K1MissingList.Error())
	})
	t.Run("foreign_identity", func(t *testing.T) {
		// Preserve A's actual Call and ordinal; use well-formed B receipt references.
		foreignFields := w3K1Fields(t, foreign.stream)
		for _, key := range []string{"input", "extractor_recipe", "key", "sha256", "payload_bytes"} {
			t.Run(key, func(t *testing.T) {
				fields := w3K1Fields(t, goReceipt.stream)
				require.NotEqual(t, fields[key], foreignFields[key])
				fields[key] = foreignFields[key]
				check(t, fields, "K1 receipt identity mismatch")
			})
		}
	})

	first := goReceipt.record.Hints[0]
	t.Run("null_optional_value", func(t *testing.T) {
		wire := w3K1Fields(t, w3K1JSON(t, first))
		values := w3K1Fields(t, wire["hints"])
		values["platform_receiver_module"] = json.RawMessage("null")
		wire["hints"] = w3K1JSON(t, values)
		fields := w3K1Fields(t, goReceipt.stream)
		fields["receiver_hints_v1"] = w3K1JSON(t, []json.RawMessage{
			w3K1JSON(t, wire), w3K1JSON(t, goReceipt.record.Hints[1]),
		})
		check(t, fields, `K1 receipt JSON: K1 non-string hint "platform_receiver_module"`)
	})
	t.Run("null_list", func(t *testing.T) {
		fields := w3K1Fields(t, goReceipt.stream)
		fields["receiver_hints_v1"] = json.RawMessage("null")
		check(t, fields, w3K1MissingList.Error())
	})
	positive := w3K1Positive(t, goReceipt.record.Hints)
	missingPositive := slices.DeleteFunc(slices.Clone(goReceipt.record.Hints), func(h w3K1Hint) bool {
		return h.Ordinal == positive.Ordinal
	})
	wrongValue := first
	wrongValue.Hints = maps.Clone(first.Hints)
	wrongValue.Hints["platform_receiver_name"] = "cap"
	wrongPresence := first
	wrongPresence.Hints = maps.Clone(first.Hints)
	wrongPresence.Hints["platform_receiver_module"] = ""
	nonCall := first
	for i, edge := range goReceipt.base.Edges {
		if edge.Kind != graph.EdgeCalls {
			nonCall.Ordinal, nonCall.w3K1Site = i+1, w3K1SiteOf(edge)
			break
		}
	}
	require.NotEqual(t, graph.EdgeCalls, nonCall.Kind, "fixture has non-Call edges")
	wrongOrdinal := first
	wrongOrdinal.Ordinal = nonCall.Ordinal
	foreignCall := first
	foreignCall.From = "another.go::intrinsic"
	for _, tc := range []struct {
		name  string
		hints []w3K1Hint
		cause string
	}{
		{"missing_positive", missingPositive, "K1 sparse hints differ from typed receipt"},
		{"duplicate_ordinal", []w3K1Hint{first, first}, "K1 invalid or duplicate hint ordinal"},
		{"changed_value", []w3K1Hint{wrongValue, goReceipt.record.Hints[1]}, "K1 sparse hints differ from typed receipt"},
		{"changed_optional_presence", []w3K1Hint{wrongPresence, goReceipt.record.Hints[1]}, "K1 sparse hints differ from typed receipt"},
		{"wrong_ordinal_same_coordinates", []w3K1Hint{wrongOrdinal}, "K1 hint is not the Call at its ordinal"},
		{"non_call", []w3K1Hint{nonCall}, "K1 hint is not the Call at its ordinal"},
		{"wrong_full_key", []w3K1Hint{foreignCall}, "K1 hint is not the Call at its ordinal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := w3K1Fields(t, goReceipt.stream)
			fields["receiver_hints_v1"] = w3K1JSON(t, tc.hints)
			check(t, fields, tc.cause)
		})
	}
}

func w3K1Positive(t *testing.T, hints []w3K1Hint) w3K1Hint {
	t.Helper()
	for _, hint := range hints {
		if hint.Hints["platform_receiver_form"] == "unbound" {
			return hint
		}
	}
	t.Fatal("fixture lacks its positive Go hint")
	return w3K1Hint{}
}

func w3K1Occurrences(edges []*graph.Edge, site w3K1Site) (ordinal, count int) {
	for i, e := range edges {
		if w3K1SiteOf(e) == site {
			ordinal = i + 1
			count++
		}
	}
	return ordinal, count
}

// Compare complete logical fixture values at the stationary raw site only.
// The checked typed receipt is the witness for the five claimed fields, not a
// source for unrelated Product or native values. Do not mutate either arm.
func w3K1CheckRaw(base store_pebble.ParseFacts, hint w3K1Hint, productRows, nativeRows []*graph.Edge) error {
	if !rebuildLinkedExtractor(base.EffectiveLanguage) || hint.Hints["platform_receiver_language"] != base.EffectiveLanguage {
		return errors.New("K1 raw proof requires a linked effective extractor")
	}
	if hint.Kind != graph.EdgeCalls || hint.FilePath != pathkey.Normalize(base.File.FilePath) ||
		hint.Ordinal <= 0 || hint.Ordinal > len(base.Edges) || w3K1SiteOf(base.Edges[hint.Ordinal-1]) != hint.w3K1Site {
		return errors.New("K1 raw Call does not match its checked owner and ordinal")
	}
	_, receiptCount := w3K1Occurrences(base.Edges, hint.w3K1Site)
	if receiptCount != 1 {
		return errors.New("K1 raw site is not unique in the checked receipt")
	}
	productOrdinal, productCount := w3K1Occurrences(productRows, hint.w3K1Site)
	nativeOrdinal, nativeCount := w3K1Occurrences(nativeRows, hint.w3K1Site)
	if productCount != 1 || nativeCount != 1 {
		return errors.New("K1 raw site is not unique in both arms")
	}
	checked := base.Edges[hint.Ordinal-1]
	product, native := productRows[productOrdinal-1], nativeRows[nativeOrdinal-1]
	stripped := *product
	stripped.Meta = maps.Clone(product.Meta)
	for _, key := range w3K1HintKeys {
		if _, exists := native.Meta[key]; exists {
			return errors.New("K1 native raw Call already has a receiver hint")
		}
		want, present := hint.Hints[key]
		for _, edge := range []*graph.Edge{checked, product} {
			got, exists := edge.Meta[key]
			value, isString := got.(string)
			if exists != present || (present && (!isString || value != want)) {
				return errors.New("K1 raw hint differs from checked receipt")
			}
		}
		if present {
			delete(stripped.Meta, key)
		}
	}
	if len(stripped.Meta) == 0 && native.Meta == nil {
		stripped.Meta = nil // no unrelated metadata survives in this logical comparison
	}
	if !reflect.DeepEqual(&stripped, native) {
		return errors.New("K1 raw delta includes unrelated fields")
	}
	return nil
}

func w3K1TestRaw(t *testing.T, goReceipt w3K1FixtureReceipt, productRows, nativeRows []*graph.Edge, host w3K1FixtureReceipt) {
	t.Helper()
	base := goReceipt.base
	hint := w3K1Positive(t, goReceipt.record.Hints)
	t.Run("stationary_call", func(t *testing.T) {
		require.NoError(t, w3K1CheckRaw(base, hint, productRows, nativeRows))
		for _, h := range goReceipt.record.Hints {
			if h.Hints["platform_receiver_form"] == "shadowed" {
				require.NoError(t, w3K1CheckRaw(base, h, productRows, nativeRows), "shadowed is raw evidence, not resolved status")
			}
		}
	})
	t.Run("unhinted_duplicate_in_receipt", func(t *testing.T) {
		dupe := *base.Edges[hint.Ordinal-1]
		dupe.Meta = nil
		candidate := base
		candidate.Edges = append(slices.Clone(base.Edges), &dupe)
		sparse, err := w3K1Project(candidate.Edges)
		require.NoError(t, err)
		require.Equal(t, goReceipt.record.Hints, sparse, "sparse rows do not expose the duplicate")
		require.EqualError(t, w3K1CheckRaw(candidate, hint, productRows, nativeRows), "K1 raw site is not unique in the checked receipt")
	})
	t.Run("duplicate_product_or_native_row", func(t *testing.T) {
		product := productRows[w3K1Ordinal(t, productRows, hint.w3K1Site)-1]
		native := nativeRows[w3K1Ordinal(t, nativeRows, hint.w3K1Site)-1]
		const cause = "K1 raw site is not unique in both arms"
		require.EqualError(t, w3K1CheckRaw(base, hint, append(slices.Clone(productRows), product), nativeRows), cause)
		require.EqualError(t, w3K1CheckRaw(base, hint, productRows, append(slices.Clone(nativeRows), native)), cause)
	})
	t.Run("native_hint", func(t *testing.T) {
		changed := w3K1ChangeRow(t, nativeRows, hint, func(e *graph.Edge) {
			e.Meta["platform_receiver_language"] = "go"
		})
		require.EqualError(t, w3K1CheckRaw(base, hint, productRows, changed), "K1 native raw Call already has a receiver hint")
	})
	t.Run("foreign_checked_owner", func(t *testing.T) {
		foreign := base
		foreign.File.FilePath = "another.go"
		require.EqualError(t, w3K1CheckRaw(foreign, hint, productRows, nativeRows), "K1 raw Call does not match its checked owner and ordinal")
	})
	t.Run("host_delegate", func(t *testing.T) {
		require.EqualError(t, w3K1CheckRaw(host.base, host.record.Hints[0], host.base.Edges, host.base.Edges), "K1 raw proof requires a linked effective extractor")
	})
	for _, tc := range []struct {
		name   string
		mutate func(*graph.Edge)
		cause  string
	}{
		{"missing_product_hint", func(e *graph.Edge) { delete(e.Meta, "platform_receiver_name") }, "K1 raw hint differs from checked receipt"},
		{"other_meta", func(e *graph.Edge) { e.Meta["platform_receiver_decoy"] = "do not strip" }, "K1 raw delta includes unrelated fields"},
		{"confidence", func(e *graph.Edge) { e.Confidence += 0.01 }, "K1 raw delta includes unrelated fields"},
		{"link_status", func(e *graph.Edge) { e.Meta[graph.MetaLinkStatus] = "different" }, "K1 raw delta includes unrelated fields"},
		{"retarget", func(e *graph.Edge) { e.To = "builtin::go::len" }, "K1 raw site is not unique in both arms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := w3K1ChangeRow(t, productRows, hint, tc.mutate)
			require.EqualError(t, w3K1CheckRaw(base, hint, changed, nativeRows), tc.cause)
		})
	}
	t.Run("malformed_applicable_hint", func(t *testing.T) {
		changed := w3K1ChangeRow(t, base.Edges, hint, func(e *graph.Edge) {
			e.Meta["platform_receiver_name"] = 42
		})
		_, err := w3K1Project(changed)
		require.ErrorContains(t, err, "platform_receiver_name is not a string")
	})
}

func w3K1ChangeRow(t *testing.T, rows []*graph.Edge, hint w3K1Hint, mutate func(*graph.Edge)) []*graph.Edge {
	t.Helper()
	out := slices.Clone(rows)
	i := w3K1Ordinal(t, rows, hint.w3K1Site) - 1
	row := *rows[i]
	row.Meta = maps.Clone(row.Meta)
	if row.Meta == nil {
		row.Meta = make(map[string]any)
	}
	mutate(&row)
	out[i] = &row
	return out
}
