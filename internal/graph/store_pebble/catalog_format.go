package store_pebble

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

// Format 8 moves retained catalog histories to bounded digest-addressed pages.
// Format 7 keeps proof headers in memory, with exact index/epoch summaries.
// Format 6 stores attachment proof bodies in content-addressed catalog objects.
// Format 5 adds the complete native payload request to immutable attempt/seal
// records. Older readers cannot interpret this build identity.
// Format 4 adds immutable exact contract attachments and their source indexes,
// and changes build digests through contract_witnesses. The pre-generation
// predecessor was format 1, not 2. Format 3 changed build digests by preserving
// contract_inputs nil versus explicit empty.
// Earlier formats cannot certify this publication authority.
const catalogFormat = 8
const maxCatalogBytes = 64 << 20

type errorKind string

const (
	invalidInput   errorKind = "invalid input"
	unsupported    errorKind = "unsupported format/capability"
	staleGuard     errorKind = "stale guard"
	staleOwner     errorKind = "stale owner"
	cancelled      errorKind = "cancelled/deadline"
	resourceCap    errorKind = "resource cap"
	corruptPayload errorKind = "corrupt/missing payload"
	retained       errorKind = "pinned or referenced retention"
	ioFailure      errorKind = "I/O failure"
	indeterminate  errorKind = "indeterminate completion"
)

type lifecycleError struct {
	Kind      errorKind
	Operation string
	Version   versionRef
	Err       error
}

func (e *lifecycleError) Error() string {
	return fmt.Sprintf("store_pebble: %s %s/%s/%s: %s: %v", e.Operation, e.Version.Repository, e.Version.View, e.Version.Version, e.Kind, e.Err)
}
func (e *lifecycleError) Unwrap() error { return e.Err }
func fail(kind errorKind, operation string, version versionRef, err error) error {
	if kind != indeterminate {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			kind = cancelled
		}
		var nested *lifecycleError
		if errors.As(err, &nested) && (nested.Kind == resourceCap || nested.Kind == unsupported) {
			kind = nested.Kind
		}
	}
	return &lifecycleError{Kind: kind, Operation: operation, Version: version, Err: err}
}
func contextError(ctx context.Context, operation string, version versionRef) error {
	if ctx == nil {
		return fail(invalidInput, operation, version, storage.ErrCatalogInvalidValue)
	}
	if err := ctx.Err(); err != nil {
		return fail(cancelled, operation, version, err)
	}
	return nil
}

type versionRef struct {
	Repository string `json:"repository"`
	View       string `json:"view"`
	Version    string `json:"version"`
}

func (v versionRef) valid() bool { return v.Repository != "" && v.View != "" && v.Version != "" }
func (v versionRef) key() string { raw, _ := json.Marshal(v); return string(raw) }

type recordGuard struct {
	Revision    uint64 `json:"revision"`
	Fingerprint string `json:"fingerprint"`
}
type catalogRecord struct {
	Revision    uint64          `json:"revision"`
	Fingerprint string          `json:"fingerprint"`
	Value       json.RawMessage `json:"value"`
}
type catalogGuard struct {
	Owner    string `json:"owner"`
	live     *catalogPebblePublication
	Manifest string                 `json:"manifest"`
	Records  map[string]recordGuard `json:"records"`
}
type operationWitness struct {
	CatalogTransition  bool `json:"catalog_transition,omitempty"`
	AdapterPublication bool `json:"adapter_publication,omitempty"`

	Operation         string                `json:"operation"`
	InputDigest       string                `json:"input_digest"`
	PublicationDigest string                `json:"publication_digest"`
	PublishedAt       int64                 `json:"published_at"`
	RecoveredFrom     string                `json:"recovered_from,omitempty"`
	Epoch             uint64                `json:"epoch"`
	Versions          map[string]versionRef `json:"versions"`
	Predecessor       string                `json:"predecessor"`
}
type sealedReference struct {
	Generation  int64      `json:"generation"`
	Version     versionRef `json:"version"`
	Seal        string     `json:"seal"`
	InputDigest string     `json:"input_digest"`
}
type catalogManifest struct {
	pending     *catalogChangeSet
	HistoryRoot string `json:"history_root,omitempty"`

	Format        int                         `json:"format"`
	Epoch         uint64                      `json:"epoch"`
	Predecessor   string                      `json:"predecessor"`
	Versions      map[string]sealedReference  `json:"versions"`
	Routes        map[string]versionRef       `json:"routes"`
	Records       map[string]catalogRecord    `json:"records"`
	Operations    map[string]operationWitness `json:"operations"`
	CleanupFences map[string]string           `json:"cleanup_fences"`

	GenerationHighWater int64                     `json:"generation_high_water"`
	SealedGenerations   map[int64]sealedReference `json:"sealed_generations"`

	Attachments      map[string]contractAttachmentRecord `json:"contract_attachments"`
	PublishedInputs  map[string]bool                     `json:"published_contract_inputs"`
	PublishedSources map[string]bool                     `json:"published_contract_sources"`
}

// Attachment proofs are catalog records, not mutable generation sidecars.
type contractAttachmentRecord struct {
	Epoch             uint64                       `json:"epoch"`
	InputKeys         []string                     `json:"input_keys"`
	SourceKeys        []string                     `json:"source_keys"`
	SourceGenerations []int64                      `json:"source_generations"`
	Attachment        graph.ContractAttachment     `json:"attachment"`
	Witnesses         []graph.ContractInputWitness `json:"witnesses,omitempty"`
	Work              []graph.ContractWork         `json:"work,omitempty"`
	PublishedAt       int64                        `json:"published_at"`
	ProofDigest       string                       `json:"proof_digest,omitempty"`
}

type currentPointer struct {
	Format   int              `json:"format"`
	Active   string           `json:"active"`
	Previous string           `json:"previous"`
	Witness  operationWitness `json:"witness"`
	Checksum string           `json:"checksum"`
}

// faultHook belongs to one component owner. Production open paths leave it nil.
// A hook error leaves files in place; it never starts a later step or deletes work.
type catalogOptions struct {
	faultHook func(string) error
	// Private native-I/O test seam; nil uses Pebble's default filesystem.
	metadataFS vfs.FS
	// Native tests observe completed page I/O, not additional fault boundaries.
	historyIO func(string)
	// Private collection I/O seam; nil uses os.Remove.
	historyRemove func(string) error
}

func emptyManifest() catalogManifest {
	return catalogManifest{Format: catalogFormat, Attachments: map[string]contractAttachmentRecord{}, PublishedInputs: map[string]bool{}, PublishedSources: map[string]bool{}, SealedGenerations: map[int64]sealedReference{}, Versions: map[string]sealedReference{}, Routes: map[string]versionRef{}, Records: map[string]catalogRecord{}, Operations: map[string]operationWitness{}, CleanupFences: map[string]string{}}
}
func randomToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}
func digest(raw []byte) string { sum := sha256.Sum256(raw); return hex.EncodeToString(sum[:]) }
func validDigest(value string) bool {
	raw, err := hex.DecodeString(value)
	return err == nil && len(raw) == sha256.Size && hex.EncodeToString(raw) == value
}
func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
func readJSON(path string, out any) (raw []byte, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	raw, err = io.ReadAll(io.LimitReader(f, maxCatalogBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxCatalogBytes {
		return nil, fail(resourceCap, "read JSON", versionRef{}, errors.New("catalog object exceeds 64 MiB"))
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(out); err != nil {
		return raw, err
	}
	if err = decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return raw, errors.New("catalog object has trailing data")
	}
	return raw, nil
}

// writeSyncedJSON installs a complete private marker atomically. The store's
// exclusive owner and attempt exclusion serialize final-name creation.
func writeSyncedJSON(path string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(path); err == nil {
		return os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	return syncDirectory(dir)
}
func pointerChecksum(p currentPointer) string {
	p.Checksum = ""
	raw, _ := json.Marshal(p)
	return digest(raw)
}
func validateManifest(m catalogManifest) error {
	if m.Format != catalogFormat {
		return fail(unsupported, "manifest", versionRef{}, errors.New("unsupported catalog format"))
	}
	if m.Attachments == nil || m.PublishedInputs == nil || m.PublishedSources == nil || m.SealedGenerations == nil || m.GenerationHighWater < 0 || m.Versions == nil || m.Routes == nil || m.Records == nil || m.Operations == nil || m.CleanupFences == nil || m.Epoch == 0 {
		return fail(corruptPayload, "manifest", versionRef{}, errors.New("incomplete catalog manifest"))
	}
	for key, reference := range m.Versions {
		if reference.Generation <= 0 || reference.Generation > m.GenerationHighWater || !reference.Version.valid() || key != reference.Version.key() || !validDigest(reference.Seal) || !validDigest(reference.InputDigest) || m.CleanupFences[key] != "" {
			return fail(corruptPayload, "manifest", reference.Version, errors.New("invalid or fenced selected version"))
		}
	}
	for generation, reference := range m.SealedGenerations {
		if generation <= 0 || generation != reference.Generation || generation > m.GenerationHighWater || !reference.Version.valid() || !validDigest(reference.Seal) || !validDigest(reference.InputDigest) {
			return fail(corruptPayload, "manifest", reference.Version, errors.New("invalid numeric generation reference"))
		}
	}
	for _, reference := range m.Versions {
		if m.SealedGenerations[reference.Generation] != reference {
			return fail(corruptPayload, "manifest", reference.Version, errors.New("selected version has no numeric generation reference"))
		}
	}
	for route, version := range m.Routes {
		if route == "" || !version.valid() || m.Versions[version.key()].Version != version {
			return fail(corruptPayload, "manifest", version, errors.New("route has no selected full base"))
		}
	}
	for key, record := range m.Records {
		if key == "" || record.Revision == 0 || record.Fingerprint == "" || !json.Valid(record.Value) {
			return fail(corruptPayload, "manifest", versionRef{}, errors.New("invalid catalog record"))
		}
	}
	if err := validateNativeCatalog(m); err != nil {
		return fail(corruptPayload, "native catalog", versionRef{}, err)
	}
	return validateContractAttachments(m)
}
func cloneManifest(m catalogManifest) catalogManifest {
	m.pending = &catalogChangeSet{keys: map[string]bool{}, proofs: map[string][]byte{}}
	m.Attachments, m.PublishedInputs, m.PublishedSources = maps.Clone(m.Attachments), maps.Clone(m.PublishedInputs), maps.Clone(m.PublishedSources)
	m.SealedGenerations = maps.Clone(m.SealedGenerations)
	m.Versions, m.Routes, m.Records, m.Operations, m.CleanupFences = maps.Clone(m.Versions), maps.Clone(m.Routes), maps.Clone(m.Records), maps.Clone(m.Operations), maps.Clone(m.CleanupFences)
	return m
}
