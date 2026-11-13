package store_pebble

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Epoch is selected by the native header, not a second serialized manifest.
type catalogPebbleScalars struct {
	Format              int
	Predecessor         string
	GenerationHighWater int64
}

func catalogPebbleValue[T any](raw []byte) (T, error) {
	var value T
	if len(raw) > maxCatalogBytes {
		return value, fail(resourceCap, "native catalog row", versionRef{}, errors.New("catalog object exceeds 64 MiB"))
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return value, err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return value, errors.New("native catalog row has trailing data")
	}
	return value, nil
}

func catalogPebbleRowKey(key string) (string, string, error) {
	family, id, ok := strings.Cut(key, "/")
	if !ok || id == "" || !utf8.ValidString(key) {
		return "", "", errors.New("invalid native catalog row key")
	}
	return family, id, nil
}
func catalogPebbleGenerationKey(id string) (int64, error) {
	value, err := strconv.ParseInt(id, 10, 64)
	if err != nil || value <= 0 || strconv.FormatInt(value, 10) != id {
		return 0, errors.New("invalid native generation row key")
	}
	return value, nil
}
func catalogPebbleMapRow[K comparable, V any](rows map[K]V, key K) ([]byte, bool, error) {
	value, ok := rows[key]
	if !ok {
		return nil, false, nil
	}
	raw, err := json.Marshal(value)
	return raw, true, err
}

// A point lookup encodes only the requested logical value. The caller owns the
// catalog exclusion; this codec retains no second raw-row current model.
func catalogPebbleManifestRow(m catalogManifest, key string) ([]byte, bool, error) {
	family, id, err := catalogPebbleRowKey(key)
	if err != nil {
		return nil, false, err
	}
	switch family {
	case "catalog":
		if id != "scalars" {
			break
		}
		raw, err := json.Marshal(catalogPebbleScalars{Format: m.Format, Predecessor: m.Predecessor, GenerationHighWater: m.GenerationHighWater})
		return raw, true, err
	case "version":
		return catalogPebbleMapRow(m.Versions, id)
	case "route":
		return catalogPebbleMapRow(m.Routes, id)
	case "record":
		return catalogPebbleMapRow(m.Records, id)
	case "witness":
		return catalogPebbleMapRow(m.Operations, id)
	case "fence":
		return catalogPebbleMapRow(m.CleanupFences, id)
	case "attachment":
		return catalogPebbleMapRow(m.Attachments, id)
	case "input":
		return catalogPebbleMapRow(m.PublishedInputs, id)
	case "source":
		return catalogPebbleMapRow(m.PublishedSources, id)
	case "generation":
		generation, err := catalogPebbleGenerationKey(id)
		if err != nil {
			return nil, false, err
		}
		return catalogPebbleMapRow(m.SealedGenerations, generation)
	}
	return nil, false, fmt.Errorf("unknown native catalog row %q", key)
}

func catalogPebbleAddMap[K comparable, V any](rows map[string][]byte, family string, values map[K]V, key func(K) string) error {
	for id, value := range values {
		name := family + "/" + key(id)
		if _, _, err := catalogPebbleRowKey(name); err != nil {
			return err
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		rows[name] = raw
	}
	return nil
}

// Full projection belongs only to open, snapshot comparison and fallback.
func catalogPebbleManifestRows(m catalogManifest) (map[string][]byte, error) {
	if m.HistoryRoot != "" {
		return nil, errors.New("native catalog cannot retain a history root")
	}
	if m.Versions == nil || m.Routes == nil || m.Records == nil || m.Operations == nil || m.CleanupFences == nil || m.SealedGenerations == nil || m.Attachments == nil || m.PublishedInputs == nil || m.PublishedSources == nil {
		return nil, errors.New("incomplete native catalog maps")
	}
	scalars, _, err := catalogPebbleManifestRow(m, "catalog/scalars")
	if err != nil {
		return nil, err
	}
	rows := map[string][]byte{"catalog/scalars": scalars}
	text := func(key string) string { return key }
	if err := catalogPebbleAddMap(rows, "version", m.Versions, text); err != nil {
		return nil, err
	}
	if err := catalogPebbleAddMap(rows, "route", m.Routes, text); err != nil {
		return nil, err
	}
	if err := catalogPebbleAddMap(rows, "record", m.Records, text); err != nil {
		return nil, err
	}
	if err := catalogPebbleAddMap(rows, "witness", m.Operations, text); err != nil {
		return nil, err
	}
	if err := catalogPebbleAddMap(rows, "fence", m.CleanupFences, text); err != nil {
		return nil, err
	}
	if err := catalogPebbleAddMap(rows, "attachment", m.Attachments, text); err != nil {
		return nil, err
	}
	if err := catalogPebbleAddMap(rows, "input", m.PublishedInputs, text); err != nil {
		return nil, err
	}
	if err := catalogPebbleAddMap(rows, "source", m.PublishedSources, text); err != nil {
		return nil, err
	}
	if err := catalogPebbleAddMap(rows, "generation", m.SealedGenerations, func(id int64) string { return strconv.FormatInt(id, 10) }); err != nil {
		return nil, err
	}
	return rows, nil
}

func catalogPebbleStageMap[K comparable, V any](rows map[K]V, key K, change catalogPebbleChange) (func(), error) {
	if change.Delete {
		return func() { delete(rows, key) }, nil
	}
	value, err := catalogPebbleValue[V](change.Value)
	if err != nil {
		return nil, err
	}
	return func() { rows[key] = value }, nil
}

// Parse every changed value before any effect. Applying the prepared edits
// cannot fail after Sync, and does not copy or walk unrelated maps.
func catalogPebbleStageManifest(m *catalogManifest, epoch uint64, changes []catalogPebbleChange) (func(), error) {
	edits := make([]func(), 0, len(changes))
	seen := make(map[string]bool, len(changes))
	for _, change := range changes {
		if seen[change.Key] {
			return nil, errors.New("duplicate native catalog row")
		}
		seen[change.Key] = true
		family, id, err := catalogPebbleRowKey(change.Key)
		if err != nil {
			return nil, err
		}
		var edit func()
		switch family {
		case "catalog":
			if id != "scalars" || change.Delete {
				return nil, errors.New("invalid native catalog scalar row")
			}
			var scalar catalogPebbleScalars
			scalar, err = catalogPebbleValue[catalogPebbleScalars](change.Value)
			if err == nil && scalar.Format != catalogFormat {
				err = fail(unsupported, "manifest", versionRef{}, errors.New("unsupported catalog format"))
			}
			if err == nil && scalar.GenerationHighWater < 0 {
				err = fail(corruptPayload, "manifest", versionRef{}, errors.New("incomplete catalog manifest"))
			}
			edit = func() {
				m.Format, m.Predecessor, m.GenerationHighWater = scalar.Format, scalar.Predecessor, scalar.GenerationHighWater
			}
		case "version":
			edit, err = catalogPebbleStageMap(m.Versions, id, change)
		case "route":
			edit, err = catalogPebbleStageMap(m.Routes, id, change)
		case "record":
			edit, err = catalogPebbleStageMap(m.Records, id, change)
		case "witness":
			edit, err = catalogPebbleStageMap(m.Operations, id, change)
		case "fence":
			edit, err = catalogPebbleStageMap(m.CleanupFences, id, change)
		case "attachment":
			edit, err = catalogPebbleStageMap(m.Attachments, id, change)
		case "input":
			edit, err = catalogPebbleStageMap(m.PublishedInputs, id, change)
		case "source":
			edit, err = catalogPebbleStageMap(m.PublishedSources, id, change)
		case "generation":
			generation, keyErr := catalogPebbleGenerationKey(id)
			if keyErr != nil {
				return nil, keyErr
			}
			edit, err = catalogPebbleStageMap(m.SealedGenerations, generation, change)
		default:
			return nil, fmt.Errorf("unknown native catalog row %q", change.Key)
		}
		if err != nil {
			return nil, fmt.Errorf("native catalog row %q: %w", change.Key, err)
		}
		edits = append(edits, edit)
	}
	return func() {
		for _, edit := range edits {
			edit()
		}
		m.Epoch = epoch
	}, nil
}
func catalogPebbleManifestFromRows(state catalogPebbleState) (catalogManifest, error) {
	m := emptyManifest()
	changes := make([]catalogPebbleChange, 0, len(state.Rows))
	if _, ok := state.Rows["catalog/scalars"]; !ok {
		return m, errors.New("native catalog scalar row is missing")
	}
	for key, value := range state.Rows {
		if strings.HasPrefix(key, "operation/") {
			continue
		}
		changes = append(changes, catalogPebbleChange{Key: key, Value: value})
	}
	apply, err := catalogPebbleStageManifest(&m, state.Epoch, changes)
	if err != nil {
		return m, err
	}
	apply()
	return m, nil
}
