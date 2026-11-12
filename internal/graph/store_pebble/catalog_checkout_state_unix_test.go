//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/storage"
)

// Exact D signatures from indexer.CheckoutCatalog/reconcile.Catalog and recovery.
var _ interface {
	UpdateCheckoutObservation(context.Context, storage.UpdateCheckoutObservationRequest) error
	UpdateCheckoutRecoveryState(context.Context, string, string, storage.CheckoutState, storage.CheckoutState, string, int64) error
	UpdateCheckoutState(context.Context, storage.UpdateCheckoutStateRequest) error
	GetCheckoutPathEvidence(context.Context, string) (storage.CheckoutPathEvidence, bool, error)
	UpsertCheckoutPathEvidence(context.Context, storage.CheckoutPathEvidence) error
	CheckoutsByRootPaths(context.Context, []string) ([]storage.Checkout, error)
} = (*catalog)(nil)

func checkoutRow(t *testing.T, c *catalog, id string) storage.Checkout {
	t.Helper()
	row, found, err := c.GetCheckout(t.Context(), id)
	if err != nil || !found {
		t.Fatalf("checkout: %+v %v %v", row, found, err)
	}
	return row
}
func checkoutSample(row storage.Checkout, clock int64) storage.UpdateCheckoutObservationRequest {
	return storage.UpdateCheckoutObservationRequest{CheckoutID: row.CheckoutID, Incarnation: row.Incarnation, State: storage.CheckoutStateRemovalGrace,
		RootPath: "/moved/cafe\u0301/./child/..", GitDir: "/moved/git", Locked: true, Prunable: true, HeadRef: "refs/heads/new", HeadCommit: "new-commit", HeadTree: "new-tree",
		LastAccessible: 11, UnavailableSince: 12, AvailabilityDeadline: 13, RemovalDetectedAt: 14, RemovalDeadline: 15, RemovalEvidence: "git-list", LastSeen: clock, LastError: "sample diagnosis"}
}
func expectedSample(row storage.Checkout, r storage.UpdateCheckoutObservationRequest) storage.Checkout {
	row.State, row.RootPath, row.GitDir, row.Locked, row.Prunable = r.State, r.RootPath, r.GitDir, r.Locked, r.Prunable
	row.HeadRef, row.HeadCommit, row.HeadTree = r.HeadRef, r.HeadCommit, r.HeadTree
	row.LastAccessible, row.UnavailableSince, row.AvailabilityDeadline = r.LastAccessible, r.UnavailableSince, r.AvailabilityDeadline
	row.RemovalDetectedAt, row.RemovalDeadline, row.RemovalEvidence = r.RemovalDetectedAt, r.RemovalDeadline, r.RemovalEvidence
	row.LastSeen, row.LastError = max(row.LastSeen, r.LastSeen), r.LastError
	return row
}
func TestCheckoutWritersKeepTheirOwnFieldsAndRestart(t *testing.T) {
	for _, observationFirst := range []bool{false, true} {
		t.Run(map[bool]string{true: "observation-first", false: "mode-first"}[observationFirst], func(t *testing.T) {
			c := newCatalog(t)
			_, row, _ := nativeCatalogFixture(t, c)
			sample := checkoutSample(row, 100)
			mode := storage.UpdateCheckoutStateRequest{CheckoutID: row.CheckoutID, Incarnation: row.Incarnation, State: storage.CheckoutStateReady, DesiredMode: storage.CheckoutModeAutomatic, EffectiveMode: storage.CheckoutModeDedicated, LastSeen: 99, LastError: "mode"}
			if observationFirst {
				checkContract(t, c.UpdateCheckoutObservation(t.Context(), sample))
			}
			checkContract(t, c.UpdateCheckoutState(t.Context(), mode))
			row.State, row.DesiredMode, row.EffectiveMode, row.LastSeen, row.LastError = mode.State, mode.DesiredMode, mode.EffectiveMode, mode.LastSeen, mode.LastError
			if observationFirst {
				// Mode writes its state and LastSeen verbatim, but cannot undo observation facts.
				observed := expectedSample(row, sample)
				observed.State, observed.LastSeen, observed.LastError = mode.State, mode.LastSeen, mode.LastError
				row = observed
			} else {
				checkContract(t, c.UpdateCheckoutObservation(t.Context(), sample))
				row = expectedSample(row, sample)
			}
			if got := checkoutRow(t, c, row.CheckoutID); got != row {
				t.Fatalf("got %+v want %+v", got, row)
			}
			checkContract(t, c.UpdateCheckoutRecoveryState(t.Context(), row.CheckoutID, row.Incarnation, row.State, storage.CheckoutStateReconciling, "recover", 80))
			row.State, row.LastError = storage.CheckoutStateReconciling, "recover"
			if got := checkoutRow(t, c, row.CheckoutID); got != row {
				t.Fatalf("recovery %+v want %+v", got, row)
			}
			evidence := storage.CheckoutPathEvidence{CheckoutID: row.CheckoutID, RootPathIdentity: "root/字", RootVolumeKind: "volume", RootVolumeToken: "token", NearestExistingAncestorPath: "/ancestor", AncestorVolumeKind: "ancestor-kind", AncestorVolumeToken: "ancestor-token", CommonDirVolumeKind: "common-kind", CommonDirVolumeToken: "common-token", SampledAt: 31, SampleGeneration: 8}
			checkContract(t, c.UpsertCheckoutPathEvidence(t.Context(), evidence))
			before, files := c.pointer, fileNames(t, c.root)
			checkContract(t, c.UpsertCheckoutPathEvidence(t.Context(), evidence))
			nativeUnchanged(t, c, before, files)
			evidence.SampleGeneration++
			evidence.RootVolumeToken = "replacement"
			checkContract(t, c.UpsertCheckoutPathEvidence(t.Context(), evidence))
			root := c.root
			checkContract(t, c.Close())
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			if got := checkoutRow(t, reopened, row.CheckoutID); got != row {
				t.Fatal(got, row)
			}
			got, found, err := reopened.GetCheckoutPathEvidence(t.Context(), row.CheckoutID)
			if err != nil || !found || got != evidence {
				t.Fatal(got, found, err)
			}
			got, found, err = reopened.GetCheckoutPathEvidence(t.Context(), "missing")
			if err != nil || found || got != (storage.CheckoutPathEvidence{}) {
				t.Fatal(got, found, err)
			}
			oldRoots, err := reopened.CheckoutsByRootPaths(t.Context(), []string{"/R"})
			checkContract(t, err)
			if len(oldRoots) != 0 {
				t.Fatal("stale root", oldRoots)
			}
			roots, err := reopened.CheckoutsByRootPaths(t.Context(), []string{sample.RootPath})
			checkContract(t, err)
			if !reflect.DeepEqual(roots, []storage.Checkout{row}) {
				t.Fatal(roots, row)
			}
		})
	}
}
func TestCheckoutObservationOrdersEveryAxisAndRebasesClock(t *testing.T) {
	c := newCatalog(t)
	_, row, _ := nativeCatalogFixture(t, c)
	fresh := checkoutSample(row, 100)
	checkContract(t, c.UpdateCheckoutObservation(t.Context(), fresh))
	row = expectedSample(row, fresh)
	beforeRepeat, repeatFiles := c.pointer, fileNames(t, c.root)
	checkContract(t, c.UpdateCheckoutObservation(t.Context(), fresh))
	nativeUnchanged(t, c, beforeRepeat, repeatFiles)
	old := checkoutSample(row, 90)
	old.State = storage.CheckoutStateReady
	old.RootPath = "/old"
	old.LastError = "old"
	before, files := c.pointer, fileNames(t, c.root)
	for range 2 {
		err := c.UpdateCheckoutObservation(t.Context(), old)
		if !errors.Is(err, storage.ErrCatalogObservationFenced) || !errors.Is(err, storage.ErrCatalogStaleGuard) {
			t.Fatal(err)
		}
		nativeUnchanged(t, c, before, files)
		if got := checkoutRow(t, c, row.CheckoutID); got != row {
			t.Fatal("stale sample changed an axis", got)
		}
	}
	// The third nondecreasing old sample rebases immediately.
	checkContract(t, c.UpdateCheckoutObservation(t.Context(), old))
	row = expectedSample(row, old)
	if got := checkoutRow(t, c, row.CheckoutID); got != row {
		t.Fatal(got, row)
	}
	checkContract(t, c.UpdateCheckoutObservation(t.Context(), fresh))
	row = expectedSample(row, fresh)
	before, files = c.pointer, fileNames(t, c.root)
	for range 2 {
		if err := c.UpdateCheckoutObservation(t.Context(), old); !errors.Is(err, storage.ErrCatalogObservationFenced) {
			t.Fatal(err)
		}
	}
	// Falling farther back cannot use the two refusals at 90 as a quorum.
	old.LastSeen = 89
	if err := c.UpdateCheckoutObservation(t.Context(), old); !errors.Is(err, storage.ErrCatalogObservationFenced) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	old.LastSeen = 90
	checkContract(t, c.UpdateCheckoutObservation(t.Context(), old))
	row = expectedSample(row, old)
	if got := checkoutRow(t, c, row.CheckoutID); got != row {
		t.Fatal(got, row)
	}
	old.LastSeen = 91
	checkContract(t, c.UpdateCheckoutObservation(t.Context(), old))
	old.LastSeen = 0
	old.HeadTree = ""
	checkContract(t, c.UpdateCheckoutObservation(t.Context(), old))
	row = expectedSample(row, old)
	if got := checkoutRow(t, c, row.CheckoutID); got != row {
		t.Fatal("unclocked/unborn head", got, row)
	}
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	old.LastSeen = 95
	if err := reopened.UpdateCheckoutObservation(t.Context(), old); !errors.Is(err, storage.ErrCatalogObservationFenced) {
		t.Fatal("restart did not seed durable floor", err)
	}
}
func TestCheckoutObservationRetainsAdoptedHeadAcrossClockRebase(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	claim := nativeDedicatedClaim(t, c, d, "head", 0)
	nativePublishClaim(t, c, claim)
	nativeAdoptClaim(t, c, claim)
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	row := checkoutRow(t, reopened, d.Authority.Owner.CheckoutID)
	sample := checkoutSample(row, 19)
	for range 2 {
		if err := reopened.UpdateCheckoutObservation(t.Context(), sample); !errors.Is(err, storage.ErrCatalogObservationFenced) {
			t.Fatal(err)
		}
	}
	checkContract(t, reopened.UpdateCheckoutObservation(t.Context(), sample))
	got := checkoutRow(t, reopened, row.CheckoutID)
	expected := expectedSample(row, sample)
	expected.HeadRef, expected.HeadCommit, expected.HeadTree = row.HeadRef, row.HeadCommit, row.HeadTree
	expected.LastError = "sample diagnosis; head-write-refused: sample at clock 19 kept the head published at clock 20 (tree \"tree-a\")"
	if got != expected {
		t.Fatalf("adopted head %+v want %+v", got, expected)
	}
	sample.HeadRef, sample.HeadCommit, sample.HeadTree = row.HeadRef, row.HeadCommit, row.HeadTree
	checkContract(t, reopened.UpdateCheckoutObservation(t.Context(), sample))
	if strings.Contains(checkoutRow(t, reopened, row.CheckoutID).LastError, "head-write-refused") {
		t.Fatal("restated head traced")
	}
	sample.HeadTree = "later"
	sample.LastSeen = 20
	checkContract(t, reopened.UpdateCheckoutObservation(t.Context(), sample))
	// A later ordinary observation replaces the head floor, not an immortal adoption.
	sample.LastSeen = 18
	for range 2 {
		if err := reopened.UpdateCheckoutObservation(t.Context(), sample); !errors.Is(err, storage.ErrCatalogObservationFenced) {
			t.Fatal(err)
		}
	}
	sample.HeadTree = "rebased-later"
	checkContract(t, reopened.UpdateCheckoutObservation(t.Context(), sample))
	if got := checkoutRow(t, reopened, row.CheckoutID); got.HeadTree != sample.HeadTree || strings.Contains(got.LastError, "head-write-refused") {
		t.Fatal(got)
	}
}
func TestCheckoutRootLookupUsesLexicalFixedPolicyIndexes(t *testing.T) {
	c := newCatalog(t)
	f, row, _ := nativeCatalogFixture(t, c)
	second := row
	second.CheckoutID = "second"
	second.Incarnation = "inc-second"
	second.AdminName = "z"
	second.RootPath = "/café/nested"
	checkContract(t, c.AllocateCheckout(t.Context(), second))
	third := second
	third.CheckoutID = "third"
	third.Incarnation = "inc-third"
	third.AdminName = "a"
	third.RootPath = "/cafe\u0301/nested/./"
	checkContract(t, c.AllocateCheckout(t.Context(), third))
	foreign := f
	foreign.FamilyID = "a-family"
	foreign.CommonDirIdentity = "a-common"
	checkContract(t, c.UpsertRepositoryFamily(t.Context(), foreign))
	fourth := second
	fourth.CheckoutID = "fourth"
	fourth.FamilyID = foreign.FamilyID
	checkContract(t, c.AllocateCheckout(t.Context(), fourth))
	original := pathkey.CaseInsensitivePaths
	t.Cleanup(func() { pathkey.CaseInsensitivePaths = original })
	for _, folded := range []bool{false, true} {
		pathkey.CaseInsensitivePaths = folded
		roots, err := c.CheckoutsByRootPaths(t.Context(), []string{"/café/nested", "/cafe\u0301/nested/./", "/café", "/missing"})
		checkContract(t, err)
		if !reflect.DeepEqual(roots, []storage.Checkout{fourth, third, second}) {
			t.Fatal(roots)
		}
		roots, err = c.CheckoutsByRootPaths(t.Context(), []string{"/CAFÉ/NESTED"})
		checkContract(t, err)
		if folded && !reflect.DeepEqual(roots, []storage.Checkout{fourth, third, second}) || !folded && len(roots) != 0 {
			t.Fatal(roots)
		}
	}
	// Symlink spellings are lexical aliases, not a request to touch the filesystem.
	alias := filepath.Join(t.TempDir(), "symlink")
	if err := os.Symlink("/café/nested", alias); err != nil {
		t.Fatal(err)
	}
	roots, err := c.CheckoutsByRootPaths(t.Context(), []string{alias, "/private/R", "/café/nested/child"})
	checkContract(t, err)
	if len(roots) != 0 {
		t.Fatal(roots)
	}
	if got, err := c.CheckoutsByRootPaths(t.Context(), nil); err != nil || got != nil {
		t.Fatal(got, err)
	}
}
func TestCheckoutStateRefusalsPreserveCompleteCatalog(t *testing.T) {
	c := newCatalog(t)
	_, row, _ := nativeCatalogFixture(t, c)
	valid := checkoutSample(row, 30)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	cases := []struct {
		name string
		want error
		call func() error
	}{
		{"observation-incarnation", storage.ErrCatalogStaleGuard, func() error { r := valid; r.Incarnation = "old"; return c.UpdateCheckoutObservation(t.Context(), r) }},
		{"observation-missing", storage.ErrCatalogStaleGuard, func() error { r := valid; r.CheckoutID = "missing"; return c.UpdateCheckoutObservation(t.Context(), r) }},
		{"observation-invalid-state", storage.ErrCatalogInvalidValue, func() error { r := valid; r.State = "invalid"; return c.UpdateCheckoutObservation(t.Context(), r) }},
		{"observation-invalid-id", storage.ErrCatalogInvalidValue, func() error { r := valid; r.CheckoutID = ""; return c.UpdateCheckoutObservation(t.Context(), r) }},
		{"observation-invalid-text", storage.ErrCatalogInvalidValue, func() error {
			r := valid
			r.RootPath = string([]byte{255})
			return c.UpdateCheckoutObservation(t.Context(), r)
		}},
		{"mode-incarnation", storage.ErrCatalogStaleGuard, func() error {
			return c.UpdateCheckoutState(t.Context(), storage.UpdateCheckoutStateRequest{CheckoutID: row.CheckoutID, Incarnation: "old"})
		}},
		{"mode-invalid", storage.ErrCatalogInvalidValue, func() error {
			return c.UpdateCheckoutState(t.Context(), storage.UpdateCheckoutStateRequest{CheckoutID: row.CheckoutID, Incarnation: row.Incarnation, State: "invalid"})
		}},
		{"recovery-state", storage.ErrCatalogStaleGuard, func() error {
			return c.UpdateCheckoutRecoveryState(t.Context(), row.CheckoutID, row.Incarnation, storage.CheckoutStateUnavailable, storage.CheckoutStateReady, "", 40)
		}},
		{"recovery-incarnation", storage.ErrCatalogStaleGuard, func() error {
			return c.UpdateCheckoutRecoveryState(t.Context(), row.CheckoutID, "old", row.State, row.State, "", 40)
		}},
		{"recovery-invalid", storage.ErrCatalogInvalidValue, func() error {
			return c.UpdateCheckoutRecoveryState(t.Context(), row.CheckoutID, row.Incarnation, row.State, "invalid", "", 40)
		}},
		{"evidence-parent", storage.ErrCatalogInvalidValue, func() error {
			return c.UpsertCheckoutPathEvidence(t.Context(), storage.CheckoutPathEvidence{CheckoutID: "missing"})
		}},
		{"evidence-id", storage.ErrCatalogInvalidValue, func() error { return c.UpsertCheckoutPathEvidence(t.Context(), storage.CheckoutPathEvidence{}) }},
		{"evidence-text", storage.ErrCatalogInvalidValue, func() error {
			return c.UpsertCheckoutPathEvidence(t.Context(), storage.CheckoutPathEvidence{CheckoutID: row.CheckoutID, RootVolumeToken: string([]byte{255})})
		}},
		{"cancelled", context.Canceled, func() error { return c.UpdateCheckoutObservation(cancelled, valid) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before, files := c.pointer, fileNames(t, c.root)
			if err := tc.call(); !errors.Is(err, tc.want) {
				t.Fatal(err)
			}
			nativeUnchanged(t, c, before, files)
		})
	}
	checkContract(t, c.changeRecords(t.Context(), "fixture transition pointer", func(m *catalogManifest) error {
		row.ActiveIntentTransitionID = "transition"
		return nativeCatalogPut(m, nativeCatalogKey("checkout", row.CheckoutID), row)
	}))
	before, files := c.pointer, fileNames(t, c.root)
	if err := c.UpdateCheckoutRecoveryState(t.Context(), row.CheckoutID, row.Incarnation, row.State, row.State, "", 40); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	checkContract(t, c.Close())
	if err := c.UpdateCheckoutObservation(t.Context(), valid); err == nil {
		t.Fatal("closed owner wrote")
	}
}
func TestCheckoutObservationFaultsRecoverRowAndRootIndexTogether(t *testing.T) {
	for _, point := range []string{"manifest_write", "manifest_sync", "manifest_rename", "catalog_dir_sync", "pointer_write", "pointer_sync", "pointer_replace", "pointer_parent_sync"} {
		t.Run(point, func(t *testing.T) {
			c := newCatalog(t)
			_, row, _ := nativeCatalogFixture(t, c)
			sample := checkoutSample(row, 100)
			c.opts.faultHook = func(name string) error {
				if name == point {
					return errors.New("stop")
				}
				return nil
			}
			if err := c.UpdateCheckoutObservation(t.Context(), sample); err == nil {
				t.Fatal("fault ignored")
			}
			root := c.root
			checkContract(t, c.Close())
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			expected := row
			if point == "pointer_replace" || point == "pointer_parent_sync" {
				expected = expectedSample(row, sample)
			}
			if got := checkoutRow(t, reopened, row.CheckoutID); got != expected {
				t.Fatal(got, expected)
			}
			roots, err := reopened.CheckoutsByRootPaths(t.Context(), []string{expected.RootPath})
			checkContract(t, err)
			if !reflect.DeepEqual(roots, []storage.Checkout{expected}) {
				t.Fatal(roots, expected)
			}
		})
	}
}
func TestCheckoutStateManifestRejectsBrokenEvidenceAndRootIndexes(t *testing.T) {
	c := newCatalog(t)
	_, row, _ := nativeCatalogFixture(t, c)
	e := storage.CheckoutPathEvidence{CheckoutID: row.CheckoutID}
	checkContract(t, c.UpsertCheckoutPathEvidence(t.Context(), e))
	cases := []func(*catalogManifest){
		func(m *catalogManifest) { delete(m.Records, nativeCheckoutRootKey(row.RootPath, false)) },
		func(m *catalogManifest) {
			checkContract(t, nativeCatalogPut(m, nativeCheckoutRootKey(row.RootPath, true), []string{"missing"}))
		},
		func(m *catalogManifest) {
			checkContract(t, nativeCatalogPut(m, nativeCheckoutRootKey("/orphan", false), []string{row.CheckoutID}))
		},
		func(m *catalogManifest) {
			bad := e
			bad.CheckoutID = "missing"
			checkContract(t, nativeCatalogPut(m, nativeCatalogKey("path-evidence", bad.CheckoutID), bad))
		},
		func(m *catalogManifest) {
			checkContract(t, nativeCatalogPut(m, nativeCatalogKey("path-evidence", "wrong-key"), e))
		},
		func(m *catalogManifest) {
			bad := e
			bad.RootPathIdentity = string([]byte{255})
			raw := []byte(`{"CheckoutID":"checkout-R","Unknown":1}`)
			m.Records[nativeCatalogKey("path-evidence", bad.CheckoutID)] = catalogRecord{Revision: 1, Value: raw, Fingerprint: digest(raw)}
		},
	}
	for i, mutate := range cases {
		m := cloneManifest(c.manifest)
		mutate(&m)
		if err := validateManifest(m); err == nil {
			t.Fatal("accepted malformed state", i)
		}
	}
}

func TestObservationFenceEvictionDoesNotWrapBeforeMinimumPosition(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	claim := nativeDedicatedClaim(t, c, d, "head", 0)
	nativePublishClaim(t, c, claim)
	nativeAdoptClaim(t, c, claim)
	row := checkoutRow(t, c, d.Authority.Owner.CheckoutID)
	l := &c.observations
	l.fences = map[nativeObservationKey]*nativeObservationFence{}
	for i := range 4097 {
		l.fences[nativeObservationKey{fmt.Sprint("refused-", i), "inc"}] = &nativeObservationFence{floor: 20}
	}
	key := nativeObservationKey{row.CheckoutID, row.Incarnation}
	l.fences[key] = &nativeObservationFence{floor: 20, stored: row.LastSeen, headEpoch: 20, behind: 2, refused: 15}
	sample := checkoutSample(row, 15)
	checkContract(t, c.UpdateCheckoutObservation(t.Context(), sample))
	got := checkoutRow(t, c, row.CheckoutID)
	if l.next != 1 || len(l.fences) != 4098 || got.HeadTree != row.HeadTree || !strings.Contains(got.LastError, "published at clock 20") {
		t.Fatal(l.next, len(l.fences), got)
	}
	// Once enough accepted observations exist, old positions are reclaimed.
	l.next = 2050
	checkContract(t, c.UpdateCheckoutObservation(t.Context(), sample))
	if len(l.fences) != 1 {
		t.Fatal("old fences were not reclaimed", len(l.fences))
	}
}

func TestObservationReseedsAfterAdoptionWithoutRestart(t *testing.T) {
	c := newCatalog(t)
	d := nativeDesire(t, c)
	row := checkoutRow(t, c, d.Authority.Owner.CheckoutID)
	// The initial fixture's last-seen is 15; construct the pre-adoption sample
	// at 10 on the same valid row so the process ledger is already populated.
	checkContract(t, c.changeRecords(t.Context(), "fixture clock", func(m *catalogManifest) error {
		r := row
		r.LastSeen = 10
		return nativeCatalogPut(m, nativeCatalogKey("checkout", r.CheckoutID), r)
	}))
	row = checkoutRow(t, c, row.CheckoutID)
	initial := checkoutSample(row, 10)
	initial.State = storage.CheckoutStateReady
	checkContract(t, c.UpdateCheckoutObservation(t.Context(), initial))
	claim := nativeDedicatedClaim(t, c, d, "reseed", 0)
	nativePublishClaim(t, c, claim)
	nativeAdoptClaim(t, c, claim)
	adopted := checkoutRow(t, c, row.CheckoutID)
	sample := checkoutSample(adopted, 15)
	before, files := c.pointer, fileNames(t, c.root)
	for range 2 {
		if err := c.UpdateCheckoutObservation(t.Context(), sample); !errors.Is(err, storage.ErrCatalogObservationFenced) {
			t.Fatal(err)
		}
		nativeUnchanged(t, c, before, files)
	}
	checkContract(t, c.UpdateCheckoutObservation(t.Context(), sample))
	expected := expectedSample(adopted, sample)
	expected.HeadRef, expected.HeadCommit, expected.HeadTree = adopted.HeadRef, adopted.HeadCommit, adopted.HeadTree
	expected.LastError = "sample diagnosis; head-write-refused: sample at clock 15 kept the head published at clock 20 (tree \"tree-a\")"
	if got := checkoutRow(t, c, row.CheckoutID); got != expected {
		t.Fatalf("got %+v want %+v", got, expected)
	}
}
