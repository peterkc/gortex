package store_pebble

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/storage"
)

// Native catalog rows use the existing guarded record envelope. The versioned
// namespace is reserved from graph publication; only catalog transitions own it.
const nativeCatalogPrefix = "native/v1/"

func nativeCatalogKey(kind string, ids ...string) string {
	key := nativeCatalogPrefix + kind
	for _, id := range ids {
		key += "/" + hex.EncodeToString([]byte(id))
	}
	return key
}

func nativeCatalogInvalid(reason string) error {
	return fail(invalidInput, "catalog", versionRef{}, fmt.Errorf("%w: %s", storage.ErrCatalogInvalidValue, reason))
}
func nativeCatalogStale(reason string) error {
	return fail(staleGuard, "catalog", versionRef{}, fmt.Errorf("%w: %s", storage.ErrCatalogStaleGuard, reason))
}
func nativeCatalogText(values ...string) error {
	for _, value := range values {
		if !utf8.ValidString(value) {
			return nativeCatalogInvalid("invalid UTF-8")
		}
	}
	return nil
}
func nativeCatalogIDs(values ...string) error {
	for _, value := range values {
		if value == "" {
			return nativeCatalogInvalid("empty identifier")
		}
	}
	return nativeCatalogText(values...)
}

func nativeCatalogRead[T any](m catalogManifest, key string) (T, bool, error) {
	var out T
	row, found := m.Records[key]
	if !found {
		return out, false, nil
	}
	if row.Revision == 0 || row.Fingerprint != digest(row.Value) {
		return out, false, fail(corruptPayload, "catalog record", versionRef{}, errors.New("invalid native record envelope"))
	}
	decoder := json.NewDecoder(bytes.NewReader(row.Value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&out); err != nil {
		return out, false, fail(corruptPayload, "catalog record", versionRef{}, err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return out, false, fail(corruptPayload, "catalog record", versionRef{}, errors.New("native record has trailing data"))
	}
	return out, true, nil
}

func nativeCatalogPut(m *catalogManifest, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return nativeCatalogInvalid(err.Error())
	}
	old := m.Records[key]
	if bytes.Equal(old.Value, raw) {
		return nil
	}
	if old.Revision == math.MaxUint64 {
		return fail(resourceCap, "catalog record", versionRef{}, errors.New("native record revision exhausted"))
	}
	m.Records[key] = catalogRecord{Revision: old.Revision + 1, Fingerprint: digest(raw), Value: raw}
	m.changed("record/" + key)
	return nil
}

func nativeCatalogGet[T any](ctx context.Context, c *catalog, key string) (T, bool, error) {
	var zero T
	if err := contextError(ctx, "catalog read", versionRef{}); err != nil {
		return zero, false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("catalog read"); err != nil {
		return zero, false, err
	}
	return nativeCatalogRead[T](c.manifest, key)
}

// changeRecords is private to the native catalog, not a consumer transaction API.
// It holds the same owner/write exclusion through guard checks and pointer sync.
func (c *catalog) changeRecords(ctx context.Context, operation string, change func(*catalogManifest) error) error {
	if err := contextError(ctx, operation, versionRef{}); err != nil {
		return err
	}
	c.identity.writeMu.Lock()
	defer c.identity.writeMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check(operation); err != nil {
		return err
	}
	next := cloneManifest(c.manifest)
	if err := change(&next); err != nil {
		return err
	}
	if len(next.pending.keys) == 0 {
		return nil
	}
	if next.Epoch == math.MaxUint64 {
		return fail(resourceCap, operation, versionRef{}, errors.New("catalog epoch exhausted"))
	}
	next.Epoch++
	next.Predecessor = c.pointer.Active
	next.GenerationHighWater = c.generationHighWater
	token, err := randomToken()
	if err != nil {
		return fail(ioFailure, operation, versionRef{}, err)
	}
	fingerprint, err := catalogCandidateFingerprint(next)
	if err != nil {
		return fail(invalidInput, operation, versionRef{}, err)
	}
	witness := operationWitness{CatalogTransition: true, Operation: "catalog:" + token, InputDigest: fingerprint, PublicationDigest: fingerprint, PublishedAt: time.Now().Unix(), Epoch: next.Epoch, Predecessor: next.Predecessor, Versions: map[string]versionRef{}}
	for key, ref := range next.Versions {
		witness.Versions[key] = ref.Version
	}
	for key, old := range next.Operations {
		if old.CatalogTransition {
			delete(next.Operations, key)
			next.changed("witness/" + key)
		}
	}
	retainOperationWitness(&next, witness)
	if err := validateManifest(next); err != nil {
		return err
	}
	if err := contextError(ctx, operation, versionRef{}); err != nil {
		return err
	}
	return c.commitManifest(ctx, next, witness, versionRef{})
}

func nativeCatalogList[T any](ctx context.Context, c *catalog, kind string) ([]T, error) {
	if err := contextError(ctx, "catalog list", versionRef{}); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("catalog list"); err != nil {
		return nil, err
	}
	var keys []string
	for key := range c.manifest.Records {
		if strings.HasPrefix(key, nativeCatalogPrefix+kind+"/") {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	var out []T
	for _, key := range keys {
		value, _, err := nativeCatalogRead[T](c.manifest, key)
		if err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, nil
}

func nativeCatalogIndexKind(kind string) bool {
	switch kind {
	case "common", "admin", "owner", "prefix", "primary", "ref-selector", "ref-token", "ref-slot", "root-exact", "root-folded", "intent-source", "transition-id":
		return true
	default:
		return false
	}
}

func validateNativeCatalog(m catalogManifest) error {
	indexes := map[string]string{}
	roots := map[string][]string{}
	for key := range m.Records {
		if !strings.HasPrefix(key, nativeCatalogPrefix) {
			continue
		}
		kind := strings.Split(strings.TrimPrefix(key, nativeCatalogPrefix), "/")[0]
		if nativeCatalogIndexKind(kind) {
			continue
		}
		var expectedKey string
		var err error
		switch kind {
		case "cleanup":
			value, _, readErr := nativeCatalogRead[storage.CleanupEntry](m, key)
			if readErr != nil {
				return readErr
			}
			err = validateNativeCleanupEntry(value)
			expectedKey = nativeCatalogKey(kind, value.CleanupID)
		case "recovered-generation":
			value, _, readErr := nativeCatalogRead[recoveredGenerationClaim](m, key)
			if readErr != nil {
				return readErr
			}
			err = validateRecoveredGenerationClaim(m, value)
			expectedKey = nativeCatalogKey(kind, fmt.Sprint(value.Reference.Generation))
		case "family":
			value, _, readErr := nativeCatalogRead[storage.RepositoryFamily](m, key)
			if readErr != nil {
				return readErr
			}
			err = validateNativeFamily(value)
			expectedKey = nativeCatalogKey(kind, value.FamilyID)
			if prior := indexes[nativeCatalogKey("common", value.CommonDirIdentity)]; prior != "" && prior != value.FamilyID {
				return nativeCatalogInvalid("duplicate common directory identity")
			}
			indexes[nativeCatalogKey("common", value.CommonDirIdentity)] = value.FamilyID
		case "checkout":
			value, _, readErr := nativeCatalogRead[storage.Checkout](m, key)
			if readErr != nil {
				return readErr
			}
			err = validateNativeCheckout(value)
			expectedKey = nativeCatalogKey(kind, value.CheckoutID)
			for _, folded := range []bool{false, true} {
				index := nativeCheckoutRootKey(value.RootPath, folded)
				roots[index] = append(roots[index], value.CheckoutID)
			}
			if _, found := m.Records[nativeCatalogKey("family", value.FamilyID)]; !found {
				return nativeCatalogInvalid("checkout family missing")
			}
			index := nativeCatalogKey("admin", value.FamilyID, value.AdminName)
			if prior := indexes[index]; prior != "" && prior != value.CheckoutID {
				return nativeCatalogInvalid("duplicate administrative name")
			}
			indexes[index] = value.CheckoutID
		case "intent":
			value, _, readErr := nativeCatalogRead[storage.TrackingIntent](m, key)
			if readErr != nil {
				return readErr
			}
			err = validateNativeTrackingIntent(value)
			expectedKey = nativeCatalogKey(kind, value.IntentID)
			if _, found := m.Records[nativeCatalogKey("checkout", value.CheckoutID)]; !found {
				return nativeCatalogInvalid("tracking intent checkout missing")
			}
			index := nativeIntentSource(value)
			if prior := indexes[index]; prior != "" && prior != value.IntentID {
				return nativeCatalogInvalid("duplicate tracking intent source")
			}
			indexes[index] = value.IntentID
		case "transition":
			value, _, readErr := nativeCatalogRead[storage.IntentTransition](m, key)
			if readErr != nil {
				return readErr
			}
			err = validateNativeIntentTransition(value)
			expectedKey = nativeCatalogKey(kind, value.CheckoutID)
			if _, found := m.Records[nativeCatalogKey("checkout", value.CheckoutID)]; !found {
				return nativeCatalogInvalid("transition checkout missing")
			}
			index := nativeCatalogKey("transition-id", value.TransitionID)
			if prior := indexes[index]; prior != "" && prior != value.CheckoutID {
				return nativeCatalogInvalid("duplicate transition id")
			}
			indexes[index] = value.CheckoutID
		case "path-evidence":
			value, _, readErr := nativeCatalogRead[storage.CheckoutPathEvidence](m, key)
			if readErr != nil {
				return readErr
			}
			err = validateNativePathEvidence(value)
			expectedKey = nativeCatalogKey(kind, value.CheckoutID)
			if _, found := m.Records[nativeCatalogKey("checkout", value.CheckoutID)]; !found {
				return nativeCatalogInvalid("path evidence checkout missing")
			}
		case "graph":
			value, _, readErr := nativeCatalogRead[storage.DedicatedGraph](m, key)
			if readErr != nil {
				return readErr
			}
			err = validateNativeDedicatedGraph(value)
			expectedKey = nativeCatalogKey(kind, value.GraphID)
			if _, found := m.Records[nativeCatalogKey("family", value.FamilyID)]; !found {
				return nativeCatalogInvalid("graph family missing")
			}
			if value.OwnerCheckoutID != "" {
				if _, found := m.Records[nativeCatalogKey("checkout", value.OwnerCheckoutID)]; !found {
					return nativeCatalogInvalid("graph owner missing")
				}
				index := nativeCatalogKey("owner", value.OwnerCheckoutID)
				if prior := indexes[index]; prior != "" && prior != value.GraphID {
					return nativeCatalogInvalid("duplicate graph owner")
				}
				indexes[index] = value.GraphID
			}
			index := nativeCatalogKey("prefix", value.RepoPrefix)
			if prior := indexes[index]; prior != "" && prior != value.GraphID {
				return nativeCatalogInvalid("duplicate graph prefix")
			}
			indexes[index] = value.GraphID
			if value.IsPrimaryBase {
				index := nativeCatalogKey("primary", value.FamilyID)
				if prior := indexes[index]; prior != "" && prior != value.GraphID {
					return nativeCatalogInvalid("duplicate family primary")
				}
				indexes[index] = value.GraphID
			}
		case "withdrawn-producer":
			value, _, readErr := nativeCatalogRead[producerWithdrawal](m, key)
			if readErr != nil {
				return readErr
			}
			if value.Generation <= 0 || !validDigest(value.PayloadFingerprint) {
				return nativeCatalogInvalid("invalid producer withdrawal")
			}
			if err := nativeCatalogIDs(value.Producer); err != nil {
				return err
			}
			if err := nativeCatalogText(value.Reason); err != nil {
				return err
			}
			expectedKey = producerWithdrawalKey(value.Generation, value.Producer)
		case "generation":
			value, _, readErr := nativeCatalogRead[storage.ViewGeneration](m, key)
			if readErr != nil {
				return readErr
			}
			err = validateNativeGeneration(m, value)
			expectedKey = nativeGenerationKey(value.GenerationID)
		case "publication":
			value, _, readErr := nativeCatalogRead[storage.DedicatedBasePublication](m, key)
			if readErr != nil {
				return readErr
			}
			expectedKey = nativeCatalogKey(kind, value.Desire.Authority.GraphID)
			err = validateNativeDedicatedPublication(m, value)
		case "route":
			value, _, readErr := nativeCatalogRead[storage.CheckoutRoute](m, key)
			if readErr != nil {
				return readErr
			}
			err = validateNativeRoute(value)
			expectedKey = nativeCatalogKey(kind, value.CheckoutID)
			if _, found := m.Records[nativeCatalogKey("checkout", value.CheckoutID)]; !found {
				return nativeCatalogInvalid("route checkout missing")
			}
		case "ref":
			value, _, readErr := nativeCatalogRead[storage.RefView](m, key)
			if readErr != nil {
				return readErr
			}
			err = validateNativeRefView(value)
			expectedKey = nativeCatalogKey(kind, value.RefViewID)
			index := nativeRefSelector(value)
			if prior := indexes[index]; prior != "" && prior != value.RefViewID {
				return nativeCatalogInvalid("duplicate ref selector")
			}
			indexes[index] = value.RefViewID
		case "ref-build":
			value, _, readErr := nativeCatalogRead[storage.RefViewBuild](m, key)
			if readErr != nil {
				return readErr
			}
			err = validateNativeRefBuild(value)
			expectedKey = nativeCatalogKey(kind, value.BuildID)
			if _, found := m.Records[nativeCatalogKey("ref", value.RefViewID)]; !found {
				return nativeCatalogInvalid("ref build view missing")
			}
			index := nativeCatalogKey("ref-token", value.BuildToken)
			if prior := indexes[index]; prior != "" && prior != value.BuildID {
				return nativeCatalogInvalid("duplicate ref token")
			}
			indexes[index] = value.BuildID
			if value.State == storage.ViewGenerationBuilding {
				index = nativeRefSlot(value)
				if prior := indexes[index]; prior != "" && prior != value.BuildID {
					return nativeCatalogInvalid("duplicate ref build slot")
				}
				indexes[index] = value.BuildID
			}
		default:
			return nativeCatalogInvalid("unknown native catalog row kind")
		}
		if err != nil {
			return fail(corruptPayload, "native catalog", versionRef{}, err)
		}
		if key != expectedKey {
			return fail(corruptPayload, "native catalog", versionRef{}, errors.New("native record key/identity mismatch"))
		}
	}
	if err := validateNativeCheckoutRoots(m, roots); err != nil {
		return err
	}
	for key, value := range indexes {
		actual, found, err := nativeCatalogRead[string](m, key)
		if err != nil {
			return err
		}
		if !found || actual != value {
			return fail(corruptPayload, "native catalog", versionRef{}, errors.New("native catalog index mismatch"))
		}
	}
	for key := range m.Records {
		if !strings.HasPrefix(key, nativeCatalogPrefix) {
			continue
		}
		kind := strings.Split(strings.TrimPrefix(key, nativeCatalogPrefix), "/")[0]
		if !nativeCatalogIndexKind(kind) {
			continue
		}
		if kind == "root-exact" || kind == "root-folded" {
			if _, found := roots[key]; !found {
				return nativeCatalogInvalid("dangling checkout root index")
			}
			continue
		}
		if _, found := indexes[key]; !found {
			return fail(corruptPayload, "native catalog", versionRef{}, errors.New("dangling native catalog index"))
		}
	}
	return nil
}
