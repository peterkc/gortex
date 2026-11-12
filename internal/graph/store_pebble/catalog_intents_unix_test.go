//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/storage"
)

// The existing indexer.CheckoutCatalog/reconcile.Catalog intent signatures.
// Setup/read methods let the same expected-value scenarios run on SQLite first.
type intentTestCatalog interface {
	UpsertRepositoryFamily(context.Context, storage.RepositoryFamily) error
	AllocateCheckout(context.Context, storage.Checkout) error
	UpsertDedicatedGraph(context.Context, storage.DedicatedGraph) error
	GetCheckout(context.Context, string) (storage.Checkout, bool, error)
	UpdateCheckoutState(context.Context, storage.UpdateCheckoutStateRequest) error
	UpsertTrackingIntent(context.Context, storage.TrackingIntent) error
	ListTrackingIntents(context.Context, string) ([]storage.TrackingIntent, error)
	RevokeTrackingIntents(context.Context, string, int64, []storage.IntentSourceKind) ([]storage.TrackingIntent, []storage.TrackingIntent, error)
	BeginIntentTransition(context.Context, storage.IntentTransition) error
	BeginIntentTransitionWithTrackingIntent(context.Context, storage.BeginIntentTransitionRequest) (storage.IntentTransition, bool, error)
	GetIntentTransition(context.Context, string) (storage.IntentTransition, bool, error)
	ListIntentTransitions(context.Context) ([]storage.IntentTransition, error)
	UpdateIntentTransitionProgress(context.Context, string, string, storage.IntentTransitionState, string, int64) error
	CompleteIntentTransition(context.Context, string, string) error
	AuthorizeUntrack(context.Context, storage.AuthorizeUntrackRequest) (storage.AuthorizeUntrackResult, error)
	CommitAuthorizedDemotion(context.Context, storage.CommitAuthorizedDemotionRequest) error
}

var _ intentTestCatalog = (*catalog)(nil)
var _ intentTestCatalog = (*store_sqlite.Catalog)(nil)

func intentCatalogFor(t *testing.T, backend string) intentTestCatalog {
	t.Helper()
	if backend == "sqlite" {
		s, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
		checkContract(t, err)
		t.Cleanup(func() { checkContract(t, s.Close()) })
		return s.Catalog()
	}
	return newCatalog(t)
}
func intentFixture(t *testing.T, c intentTestCatalog) storage.Checkout {
	t.Helper()
	f := storage.RepositoryFamily{FamilyID: "family", CommonDirIdentity: "common", State: "present", PrimaryEpoch: 7}
	checkContract(t, c.UpsertRepositoryFamily(t.Context(), f))
	owner := storage.Checkout{CheckoutID: "owner", Incarnation: "owner-inc", FamilyID: f.FamilyID, RootPath: "/owner", AdminName: "owner", State: storage.CheckoutStateReady, DesiredMode: storage.CheckoutModeDedicated, EffectiveMode: storage.CheckoutModeDedicated, LastSeen: 10}
	checkContract(t, c.AllocateCheckout(t.Context(), owner))
	checkContract(t, c.UpsertDedicatedGraph(t.Context(), storage.DedicatedGraph{GraphID: "primary", OwnerCheckoutID: owner.CheckoutID, FamilyID: f.FamilyID, RepoPrefix: "owner", IsPrimaryBase: true, State: storage.DedicatedGraphReady}))
	row := owner
	row.CheckoutID = "target"
	row.Incarnation = "target-inc"
	row.AdminName = "target"
	row.RootPath = "/target"
	row.LastError = "before"
	checkContract(t, c.AllocateCheckout(t.Context(), row))
	return row
}
func intentRow(id, checkout string, kind storage.IntentSourceKind, locator string) storage.TrackingIntent {
	return storage.TrackingIntent{IntentID: id, CheckoutID: checkout, SourceKind: kind, SourceLocator: locator, Active: true, CreatedAt: 10, LastError: "detail"}
}
func transitionRow(row storage.Checkout, id string) storage.IntentTransition {
	return storage.IntentTransition{TransitionID: id, CheckoutID: row.CheckoutID, Cause: "mode-change", PriorDesiredMode: row.DesiredMode, PriorEffectiveMode: row.EffectiveMode, RequestedMode: storage.CheckoutModeAutomatic, PriorCheckoutState: row.State, SourceSnapshotHash: "snapshot", State: storage.IntentTransitionPending, CreatedAt: 20, LastProgress: 21, LastError: "retryable"}
}
func intentCheckout(t *testing.T, c intentTestCatalog, id string) storage.Checkout {
	t.Helper()
	row, found, err := c.GetCheckout(t.Context(), id)
	if err != nil || !found {
		t.Fatal(row, found, err)
	}
	return row
}
func TestTrackingIntentSourceIdentityAndAtomicRevocation(t *testing.T) {
	for _, backend := range []string{"sqlite", "pebble"} {
		t.Run(backend, func(t *testing.T) {
			c := intentCatalogFor(t, backend)
			row := intentFixture(t, c)
			cli := intentRow("cli", row.CheckoutID, storage.IntentSourceCLITrack, "a/字")
			manual := intentRow("manual", row.CheckoutID, storage.IntentSourceManualConfig, "a")
			inactive := intentRow("inactive", row.CheckoutID, storage.IntentSourceMCPTrack, "inactive")
			inactive.Active = false
			foreign := intentRow("foreign", "owner", storage.IntentSourceCLITrack, "a/字")
			for _, i := range []storage.TrackingIntent{manual, cli, inactive, foreign} {
				checkContract(t, c.UpsertTrackingIntent(t.Context(), i))
			}
			proposal := cli
			proposal.IntentID = "proposed-new-id"
			proposal.CreatedAt = 999
			proposal.LastError = "updated"
			proposal.RevokedAt = 25
			checkContract(t, c.UpsertTrackingIntent(t.Context(), proposal))
			cli.LastError, cli.RevokedAt = proposal.LastError, proposal.RevokedAt
			// The source's stored ID wins even when the proposed ID exists elsewhere.
			proposal.IntentID = manual.IntentID
			checkContract(t, c.UpsertTrackingIntent(t.Context(), proposal))
			rows, err := c.ListTrackingIntents(t.Context(), row.CheckoutID)
			checkContract(t, err)
			if !reflect.DeepEqual(rows, []storage.TrackingIntent{cli, manual, inactive}) {
				t.Fatal(rows)
			}
			rows[0].LastError = "caller edit"
			duplicate := cli
			duplicate.SourceLocator = "other"
			if err := c.UpsertTrackingIntent(t.Context(), duplicate); err == nil {
				t.Fatal("duplicate id accepted")
			}
			revoked, blocked, err := c.RevokeTrackingIntents(t.Context(), row.CheckoutID, 30, []storage.IntentSourceKind{storage.IntentSourceCLITrack})
			checkContract(t, err)
			if revoked != nil || !reflect.DeepEqual(blocked, []storage.TrackingIntent{manual}) {
				t.Fatal(revoked, blocked)
			}
			rows, err = c.ListTrackingIntents(t.Context(), row.CheckoutID)
			checkContract(t, err)
			if !reflect.DeepEqual(rows, []storage.TrackingIntent{cli, manual, inactive}) {
				t.Fatal("blocked revoke changed candidates", rows)
			}
			revoked, blocked, err = c.RevokeTrackingIntents(t.Context(), row.CheckoutID, 30, []storage.IntentSourceKind{storage.IntentSourceCLITrack, storage.IntentSourceManualConfig, storage.IntentSourceCLITrack})
			checkContract(t, err)
			cli.Active, cli.RevokedAt = false, 30
			manual.Active, manual.RevokedAt = false, 30
			if blocked != nil || !reflect.DeepEqual(revoked, []storage.TrackingIntent{cli, manual}) {
				t.Fatal(revoked, blocked)
			}
			revoked, blocked, err = c.RevokeTrackingIntents(t.Context(), row.CheckoutID, 99, nil)
			checkContract(t, err)
			if revoked != nil || blocked != nil {
				t.Fatal(revoked, blocked)
			}
			others, err := c.ListTrackingIntents(t.Context(), "owner")
			checkContract(t, err)
			if !reflect.DeepEqual(others, []storage.TrackingIntent{foreign}) {
				t.Fatal(others)
			}
		})
	}
}
func TestIntentTransitionAdmissionProgressCompletionAndAdoption(t *testing.T) {
	for _, backend := range []string{"sqlite", "pebble"} {
		t.Run(backend, func(t *testing.T) {
			c := intentCatalogFor(t, backend)
			row := intentFixture(t, c)
			tr := transitionRow(row, "first")
			checkContract(t, c.BeginIntentTransition(t.Context(), tr))
			if got := intentCheckout(t, c, row.CheckoutID); got.ActiveIntentTransitionID != tr.TransitionID {
				t.Fatal(got)
			}
			if err := c.BeginIntentTransition(t.Context(), tr); !errors.Is(err, storage.ErrCatalogIntentTransitionActive) {
				t.Fatal(err)
			}
			if err := c.UpdateIntentTransitionProgress(t.Context(), row.CheckoutID, "stale", storage.IntentTransitionRunning, "bad", 99); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal(err)
			}
			for _, state := range []storage.IntentTransitionState{storage.IntentTransitionRunning, storage.IntentTransitionFailed, storage.IntentTransitionPending} {
				checkContract(t, c.UpdateIntentTransitionProgress(t.Context(), row.CheckoutID, tr.TransitionID, state, "resume", 15))
				tr.State, tr.LastError, tr.LastProgress = state, "resume", 15
			}
			proposed := transitionRow(row, "new-id")
			proposed.CreatedAt = 999
			i := intentRow("intent", row.CheckoutID, storage.IntentSourceMCPTrack, "request")
			got, adopted, err := c.BeginIntentTransitionWithTrackingIntent(t.Context(), storage.BeginIntentTransitionRequest{Transition: proposed, Incarnation: row.Incarnation, TrackingIntent: &i})
			checkContract(t, err)
			if !adopted || got != tr {
				t.Fatal(got, adopted, tr)
			}
			proposed.Cause = "incompatible"
			if _, _, err := c.BeginIntentTransitionWithTrackingIntent(t.Context(), storage.BeginIntentTransitionRequest{Transition: proposed, Incarnation: row.Incarnation}); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal(err)
			}
			if err := c.CompleteIntentTransition(t.Context(), row.CheckoutID, "stale"); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal(err)
			}
			checkContract(t, c.CompleteIntentTransition(t.Context(), row.CheckoutID, tr.TransitionID))
			row = intentCheckout(t, c, row.CheckoutID)
			if row.ActiveIntentTransitionID != "" {
				t.Fatal(row)
			}
			if got, found, err := c.GetIntentTransition(t.Context(), row.CheckoutID); err != nil || found || got != (storage.IntentTransition{}) {
				t.Fatal(got, found, err)
			}
			req := storage.BeginIntentTransitionRequest{Transition: transitionRow(row, "second"), Incarnation: row.Incarnation}
			got, adopted, err = c.BeginIntentTransitionWithTrackingIntent(t.Context(), req)
			checkContract(t, err)
			if adopted || got != req.Transition {
				t.Fatal(got, adopted)
			}
			if err := c.CompleteIntentTransition(t.Context(), row.CheckoutID, tr.TransitionID); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal("old completion cleared successor", err)
			}
			other := intentCheckout(t, c, "owner")
			older := transitionRow(other, "aaa")
			older.CreatedAt = 5
			checkContract(t, c.BeginIntentTransition(t.Context(), older))
			rows, err := c.ListIntentTransitions(t.Context())
			checkContract(t, err)
			if !reflect.DeepEqual(rows, []storage.IntentTransition{older, req.Transition}) {
				t.Fatal(rows)
			}
		})
	}
}
func demotionRequest(row storage.Checkout) storage.AuthorizeUntrackRequest {
	tr := transitionRow(row, "demote")
	tr.Cause = "explicit_untrack_demote"
	return storage.AuthorizeUntrackRequest{Plan: storage.UntrackAuthorizationDemote, CheckoutID: row.CheckoutID, Incarnation: row.Incarnation, FamilyID: row.FamilyID, PrimaryGraphID: "primary", ExpectedPrimaryEpoch: 7, RequiredPrimaryState: storage.DedicatedGraphReady, RevokedAt: 30, RevocableKinds: []storage.IntentSourceKind{storage.IntentSourceCLITrack}, Transition: &tr}
}
func demotionCommit(row storage.Checkout) storage.CommitAuthorizedDemotionRequest {
	return storage.CommitAuthorizedDemotionRequest{CheckoutID: row.CheckoutID, Incarnation: row.Incarnation, FamilyID: row.FamilyID, TransitionID: "demote", PrimaryGraphID: "primary", ExpectedPrimaryEpoch: 7, RequiredPrimaryState: storage.DedicatedGraphReady, State: storage.CheckoutStateReady, LastSeen: 50}
}
func TestDemotionAuthorizationAndCommitRecheckIntentAndPrimary(t *testing.T) {
	for _, backend := range []string{"sqlite", "pebble"} {
		t.Run(backend, func(t *testing.T) {
			c := intentCatalogFor(t, backend)
			row := intentFixture(t, c)
			i := intentRow("cli", row.CheckoutID, storage.IntentSourceCLITrack, "track")
			checkContract(t, c.UpsertTrackingIntent(t.Context(), i))
			req := demotionRequest(row)
			out, err := c.AuthorizeUntrack(t.Context(), req)
			checkContract(t, err)
			i.Active, i.RevokedAt = false, 30
			if out.Existing || out.Cleanup != nil || out.Blocked != nil || !reflect.DeepEqual(out.Revoked, []storage.TrackingIntent{i}) || out.Transition == nil || *out.Transition != *req.Transition {
				t.Fatal(out)
			}
			retry := req
			tr := *req.Transition
			tr.TransitionID = "unused"
			tr.CreatedAt = 99
			retry.Transition = &tr
			out, err = c.AuthorizeUntrack(t.Context(), retry)
			checkContract(t, err)
			if !out.Existing || out.Transition == nil || *out.Transition != *req.Transition || out.Revoked != nil {
				t.Fatal(out)
			}
			i.Active = true
			checkContract(t, c.UpsertTrackingIntent(t.Context(), i))
			if _, err := c.AuthorizeUntrack(t.Context(), retry); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal("retry lost new intent", err)
			}
			commit := demotionCommit(row)
			if err := c.CommitAuthorizedDemotion(t.Context(), commit); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal("commit lost new intent", err)
			}
			i.Active = false
			checkContract(t, c.UpsertTrackingIntent(t.Context(), i))
			stale := commit
			stale.ExpectedPrimaryEpoch++
			if err := c.CommitAuthorizedDemotion(t.Context(), stale); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal(err)
			}
			if got := intentCheckout(t, c, row.CheckoutID); got.DesiredMode != storage.CheckoutModeDedicated || got.ActiveIntentTransitionID != "demote" {
				t.Fatal(got)
			}
			checkContract(t, c.CommitAuthorizedDemotion(t.Context(), commit))
			row.ActiveIntentTransitionID = "demote"
			row.DesiredMode, row.EffectiveMode = storage.CheckoutModeAutomatic, storage.CheckoutModeAutomatic
			row.LastSeen, row.LastError = 50, ""
			if got := intentCheckout(t, c, row.CheckoutID); got != row {
				t.Fatal(got, row)
			}
			if tr, found, err := c.GetIntentTransition(t.Context(), row.CheckoutID); err != nil || !found || tr != *req.Transition {
				t.Fatal(tr, found, err)
			}
			checkContract(t, c.CompleteIntentTransition(t.Context(), row.CheckoutID, "demote"))
		})
	}
}
func TestIntentAdmissionRollbackRefusalsAndRestart(t *testing.T) {
	c := newCatalog(t)
	row := intentFixture(t, c)
	tr := transitionRow(row, "new")
	i := intentRow("new-intent", row.CheckoutID, storage.IntentSourceCLITrack, "a/字")
	foreign := intentRow("taken", "owner", storage.IntentSourceCLITrack, "foreign")
	checkContract(t, c.UpsertTrackingIntent(t.Context(), foreign))
	base := storage.BeginIntentTransitionRequest{Transition: tr, Incarnation: row.Incarnation, TrackingIntent: &i}
	cases := []struct {
		name   string
		want   error
		change func(*storage.BeginIntentTransitionRequest)
	}{
		{"incarnation", storage.ErrCatalogStaleGuard, func(r *storage.BeginIntentTransitionRequest) { r.Incarnation = "stale" }},
		{"prior-state", storage.ErrCatalogStaleGuard, func(r *storage.BeginIntentTransitionRequest) {
			r.Transition.PriorCheckoutState = storage.CheckoutStateUnavailable
		}},
		{"prior-desired", storage.ErrCatalogStaleGuard, func(r *storage.BeginIntentTransitionRequest) {
			r.Transition.PriorDesiredMode = storage.CheckoutModeAutomatic
		}},
		{"prior-effective", storage.ErrCatalogStaleGuard, func(r *storage.BeginIntentTransitionRequest) {
			r.Transition.PriorEffectiveMode = storage.CheckoutModeAutomatic
		}},
		{"foreign-intent", storage.ErrCatalogInvalidValue, func(r *storage.BeginIntentTransitionRequest) { v := i; v.CheckoutID = "owner"; r.TrackingIntent = &v }},
		{"duplicate-intent-id", storage.ErrCatalogInvalidValue, func(r *storage.BeginIntentTransitionRequest) { v := i; v.IntentID = "taken"; r.TrackingIntent = &v }},
		{"transition-state", storage.ErrCatalogInvalidValue, func(r *storage.BeginIntentTransitionRequest) { r.Transition.State = "invalid" }},
		{"transition-mode", storage.ErrCatalogInvalidValue, func(r *storage.BeginIntentTransitionRequest) { r.Transition.RequestedMode = "invalid" }},
		{"transition-id", storage.ErrCatalogInvalidValue, func(r *storage.BeginIntentTransitionRequest) { r.Transition.TransitionID = "" }},
		{"transition-text", storage.ErrCatalogInvalidValue, func(r *storage.BeginIntentTransitionRequest) { r.Transition.SourceSnapshotHash = string([]byte{255}) }},
		{"intent-kind", storage.ErrCatalogInvalidValue, func(r *storage.BeginIntentTransitionRequest) { v := i; v.SourceKind = "invalid"; r.TrackingIntent = &v }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := base
			tc.change(&req)
			before, files := c.pointer, fileNames(t, c.root)
			if _, _, err := c.BeginIntentTransitionWithTrackingIntent(t.Context(), req); !errors.Is(err, tc.want) {
				t.Fatal(err)
			}
			nativeUnchanged(t, c, before, files)
			if got := checkoutRow(t, c, row.CheckoutID); got != row {
				t.Fatal(got)
			}
		})
	}
	checkContract(t, c.BeginIntentTransition(t.Context(), transitionRow(intentCheckout(t, c, "owner"), "shared-id")))
	collision := base
	collision.Transition.TransitionID = "shared-id"
	before, files := c.pointer, fileNames(t, c.root)
	if _, _, err := c.BeginIntentTransitionWithTrackingIntent(t.Context(), collision); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	got, adopted, err := c.BeginIntentTransitionWithTrackingIntent(t.Context(), base)
	checkContract(t, err)
	if got != tr || adopted {
		t.Fatal(got, adopted)
	}
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	got, found, err := reopened.GetIntentTransition(t.Context(), row.CheckoutID)
	if err != nil || !found || got != tr {
		t.Fatal(got, found, err)
	}
	intents, err := reopened.ListTrackingIntents(t.Context(), row.CheckoutID)
	checkContract(t, err)
	if !reflect.DeepEqual(intents, []storage.TrackingIntent{i}) {
		t.Fatal(intents)
	}
}
func TestIntentConcurrentAdmissionHasOneDurableWinner(t *testing.T) {
	c := newCatalog(t)
	row := intentFixture(t, c)
	const count = 4
	errs := make([]error, count)
	trs := make([]storage.IntentTransition, count)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range count {
		trs[i] = transitionRow(row, string(rune('a'+i)))
		wg.Go(func() { <-start; errs[i] = c.BeginIntentTransition(t.Context(), trs[i]) })
	}
	close(start)
	wg.Wait()
	winner := -1
	for i, err := range errs {
		if err == nil {
			if winner != -1 {
				t.Fatal("multiple winners")
			}
			winner = i
		} else if !errors.Is(err, storage.ErrCatalogIntentTransitionActive) {
			t.Fatal(err)
		}
	}
	if winner < 0 {
		t.Fatal("no winner")
	}
	got, found, err := c.GetIntentTransition(t.Context(), row.CheckoutID)
	if err != nil || !found || got != trs[winner] || checkoutRow(t, c, row.CheckoutID).ActiveIntentTransitionID != got.TransitionID {
		t.Fatal(got, found, err)
	}
}
func TestUntrackCleanupBranchesRefuseBeforeAnyEffect(t *testing.T) {
	c := newCatalog(t)
	row := intentFixture(t, c)
	i := intentRow("i", row.CheckoutID, storage.IntentSourceCLITrack, "track")
	checkContract(t, c.UpsertTrackingIntent(t.Context(), i))
	cleanup := storage.CleanupEntry{CleanupID: "cleanup", OpaqueTargetIDs: "targets", Reason: "forget_checkout", Phase: storage.CleanupPhasePending}
	for _, plan := range []storage.UntrackAuthorizationPlan{storage.UntrackAuthorizationForget, storage.UntrackAuthorizationPrimaryClosure} {
		before, files := c.pointer, fileNames(t, c.root)
		req := demotionRequest(row)
		req.Plan = plan
		req.Cleanup = &cleanup
		req.Transition = nil
		out, err := c.AuthorizeUntrack(t.Context(), req)
		var missing *notBuiltError
		if !errors.As(err, &missing) || missing.Capability != "cleanup" || !errors.Is(err, errNotBuilt) || !reflect.DeepEqual(out, storage.AuthorizeUntrackResult{}) {
			t.Fatal(out, err)
		}
		nativeUnchanged(t, c, before, files)
	}
	_, err := c.AuthorizeUntrack(t.Context(), demotionRequest(row))
	checkContract(t, err)
	before, files := c.pointer, fileNames(t, c.root)
	req := demotionCommit(row)
	req.Cleanup = &cleanup
	var missing *notBuiltError
	if err := c.CommitAuthorizedDemotion(t.Context(), req); !errors.As(err, &missing) || missing.Capability != "cleanup" || !errors.Is(err, errNotBuilt) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
}
func TestIntentAdmissionFaultsRecoverIntentTransitionAndPointerTogether(t *testing.T) {
	for _, point := range []string{"manifest_write", "manifest_sync", "manifest_rename", "catalog_dir_sync", "pointer_write", "pointer_sync", "pointer_replace", "pointer_parent_sync"} {
		t.Run(point, func(t *testing.T) {
			c := newCatalog(t)
			row := intentFixture(t, c)
			tr := transitionRow(row, "transition")
			i := intentRow("intent", row.CheckoutID, storage.IntentSourceCLITrack, "track")
			c.opts.faultHook = func(name string) error {
				if name == point {
					return errors.New("stop")
				}
				return nil
			}
			if _, _, err := c.BeginIntentTransitionWithTrackingIntent(t.Context(), storage.BeginIntentTransitionRequest{Transition: tr, Incarnation: row.Incarnation, TrackingIntent: &i}); err == nil {
				t.Fatal("fault ignored")
			}
			root := c.root
			checkContract(t, c.Close())
			reopened, err := openCatalog(root, catalogOptions{})
			checkContract(t, err)
			defer func() { checkContract(t, reopened.Close()) }()
			committed := point == "pointer_replace" || point == "pointer_parent_sync"
			got, found, err := reopened.GetIntentTransition(t.Context(), row.CheckoutID)
			checkContract(t, err)
			intents, err := reopened.ListTrackingIntents(t.Context(), row.CheckoutID)
			checkContract(t, err)
			if committed {
				row.ActiveIntentTransitionID = tr.TransitionID
				if !found || got != tr || !reflect.DeepEqual(intents, []storage.TrackingIntent{i}) {
					t.Fatal(got, found, intents)
				}
			} else if found || len(intents) != 0 {
				t.Fatal(got, found, intents)
			}
			if got := checkoutRow(t, reopened, row.CheckoutID); got != row {
				t.Fatal(got, row)
			}
		})
	}
}

func TestDemotionBlockedIntentSetChangesNothing(t *testing.T) {
	for _, backend := range []string{"sqlite", "pebble"} {
		t.Run(backend, func(t *testing.T) {
			c := intentCatalogFor(t, backend)
			row := intentFixture(t, c)
			cli := intentRow("cli", row.CheckoutID, storage.IntentSourceCLITrack, "a")
			manual := intentRow("manual", row.CheckoutID, storage.IntentSourceManualConfig, "b")
			checkContract(t, c.UpsertTrackingIntent(t.Context(), cli))
			checkContract(t, c.UpsertTrackingIntent(t.Context(), manual))
			out, err := c.AuthorizeUntrack(t.Context(), demotionRequest(row))
			checkContract(t, err)
			if out.Existing || out.Transition != nil || out.Revoked != nil || !reflect.DeepEqual(out.Blocked, []storage.TrackingIntent{manual}) {
				t.Fatal(out)
			}
			rows, err := c.ListTrackingIntents(t.Context(), row.CheckoutID)
			checkContract(t, err)
			if !reflect.DeepEqual(rows, []storage.TrackingIntent{cli, manual}) || intentCheckout(t, c, row.CheckoutID) != row {
				t.Fatal(rows)
			}
			if _, found, err := c.GetIntentTransition(t.Context(), row.CheckoutID); err != nil || found {
				t.Fatal(found, err)
			}
		})
	}
}
func TestIntentAndDemotionInvalidGuardsChangeNoCatalogFiles(t *testing.T) {
	c := newCatalog(t)
	row := intentFixture(t, c)
	req := demotionRequest(row)
	tr := *req.Transition
	cases := []struct {
		name string
		want error
		call func() error
	}{
		{"missing-intent-parent", storage.ErrCatalogInvalidValue, func() error {
			return c.UpsertTrackingIntent(t.Context(), intentRow("x", "missing", storage.IntentSourceCLITrack, "a"))
		}},
		{"intent-id", storage.ErrCatalogInvalidValue, func() error {
			return c.UpsertTrackingIntent(t.Context(), intentRow("", row.CheckoutID, storage.IntentSourceCLITrack, "a"))
		}},
		{"revoke-kind", storage.ErrCatalogInvalidValue, func() error {
			_, _, err := c.RevokeTrackingIntents(t.Context(), row.CheckoutID, 30, []storage.IntentSourceKind{"invalid"})
			return err
		}},
		{"revoke-id", storage.ErrCatalogInvalidValue, func() error { _, _, err := c.RevokeTrackingIntents(t.Context(), "", 30, nil); return err }},
		{"direct-transition-parent", storage.ErrCatalogNotFound, func() error {
			t := tr
			t.CheckoutID = "missing"
			return c.BeginIntentTransition(context.Background(), t)
		}},
		{"authorization-plan", storage.ErrCatalogInvalidValue, func() error { r := req; r.Plan = "invalid"; _, err := c.AuthorizeUntrack(t.Context(), r); return err }},
		{"authorization-family", storage.ErrCatalogStaleGuard, func() error { r := req; r.FamilyID = "wrong"; _, err := c.AuthorizeUntrack(t.Context(), r); return err }},
		{"authorization-incarnation", storage.ErrCatalogStaleGuard, func() error {
			r := req
			r.Incarnation = "wrong"
			_, err := c.AuthorizeUntrack(t.Context(), r)
			return err
		}},
		{"authorization-owned-graph", errNotBuilt, func() error {
			r := req
			r.OwnedGraphID = "missing"
			_, err := c.AuthorizeUntrack(t.Context(), r)
			return err
		}},
		{"authorization-primary", storage.ErrCatalogStaleGuard, func() error {
			r := req
			r.PrimaryGraphID = "missing"
			_, err := c.AuthorizeUntrack(t.Context(), r)
			return err
		}},
		{"authorization-primary-epoch", storage.ErrCatalogStaleGuard, func() error {
			r := req
			r.ExpectedPrimaryEpoch++
			_, err := c.AuthorizeUntrack(t.Context(), r)
			return err
		}},
		{"authorization-primary-state", storage.ErrCatalogStaleGuard, func() error {
			r := req
			r.RequiredPrimaryState = "closing"
			_, err := c.AuthorizeUntrack(t.Context(), r)
			return err
		}},
		{"authorization-missing-transition", storage.ErrCatalogInvalidValue, func() error { r := req; r.Transition = nil; _, err := c.AuthorizeUntrack(t.Context(), r); return err }},
		{"authorization-transition-identity", storage.ErrCatalogInvalidValue, func() error {
			r := req
			t := tr
			t.CheckoutID = "owner"
			r.Transition = &t
			_, err := c.AuthorizeUntrack(context.Background(), r)
			return err
		}},
		{"authorization-transition-mode", storage.ErrCatalogInvalidValue, func() error {
			r := req
			t := tr
			t.RequestedMode = storage.CheckoutModeDedicated
			r.Transition = &t
			_, err := c.AuthorizeUntrack(context.Background(), r)
			return err
		}},
		{"authorization-invalid-text", errNotBuilt, func() error {
			r := req
			r.OwnedGraphID = string([]byte{255})
			_, err := c.AuthorizeUntrack(t.Context(), r)
			return err
		}},
		{"commit-missing-transition", storage.ErrCatalogStaleGuard, func() error { return c.CommitAuthorizedDemotion(t.Context(), demotionCommit(row)) }},
		{"progress-missing", storage.ErrCatalogStaleGuard, func() error {
			return c.UpdateIntentTransitionProgress(t.Context(), row.CheckoutID, "missing", storage.IntentTransitionRunning, "", 30)
		}},
		{"progress-invalid-state", storage.ErrCatalogInvalidValue, func() error {
			return c.UpdateIntentTransitionProgress(t.Context(), row.CheckoutID, "missing", "invalid", "", 30)
		}},
		{"progress-invalid-text", storage.ErrCatalogInvalidValue, func() error {
			return c.UpdateIntentTransitionProgress(t.Context(), row.CheckoutID, "missing", storage.IntentTransitionRunning, string([]byte{255}), 30)
		}},
		{"complete-missing", storage.ErrCatalogStaleGuard, func() error { return c.CompleteIntentTransition(t.Context(), row.CheckoutID, "missing") }},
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
	// A duplicate transition ID must roll back revocation as well as admission.
	other := intentCheckout(t, c, "owner")
	checkContract(t, c.BeginIntentTransition(t.Context(), transitionRow(other, tr.TransitionID)))
	i := intentRow("i", row.CheckoutID, storage.IntentSourceCLITrack, "a")
	checkContract(t, c.UpsertTrackingIntent(t.Context(), i))
	before, files := c.pointer, fileNames(t, c.root)
	if _, err := c.AuthorizeUntrack(t.Context(), req); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	rows, err := c.ListTrackingIntents(t.Context(), row.CheckoutID)
	checkContract(t, err)
	if !reflect.DeepEqual(rows, []storage.TrackingIntent{i}) {
		t.Fatal(rows)
	}
	checkContract(t, c.CompleteIntentTransition(t.Context(), other.CheckoutID, tr.TransitionID))
	_, err = c.AuthorizeUntrack(t.Context(), req)
	checkContract(t, err)
	// Incompatible standing authorization is not silently adopted.
	wrong := req
	t2 := *req.Transition
	t2.Cause = "other"
	wrong.Transition = &t2
	before, files = c.pointer, fileNames(t, c.root)
	if _, err := c.AuthorizeUntrack(t.Context(), wrong); !errors.Is(err, storage.ErrCatalogIntentTransitionActive) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	commit := demotionCommit(row)
	for _, change := range []func(*storage.CommitAuthorizedDemotionRequest){
		func(r *storage.CommitAuthorizedDemotionRequest) { r.Incarnation = "old" },
		func(r *storage.CommitAuthorizedDemotionRequest) { r.FamilyID = "other" },
		func(r *storage.CommitAuthorizedDemotionRequest) { r.TransitionID = "other" },
		func(r *storage.CommitAuthorizedDemotionRequest) { r.OwnedGraphID = "missing" },
		func(r *storage.CommitAuthorizedDemotionRequest) { r.PrimaryGraphID = "missing" },
		func(r *storage.CommitAuthorizedDemotionRequest) { r.ExpectedPrimaryEpoch++ },
		func(r *storage.CommitAuthorizedDemotionRequest) { r.RequiredPrimaryState = "closing" },
	} {
		r := commit
		change(&r)
		before, files := c.pointer, fileNames(t, c.root)
		if err := c.CommitAuthorizedDemotion(t.Context(), r); !errors.Is(err, storage.ErrCatalogStaleGuard) {
			t.Fatal(err)
		}
		nativeUnchanged(t, c, before, files)
	}
	bad := commit
	bad.State = "invalid"
	before, files = c.pointer, fileNames(t, c.root)
	if err := c.CommitAuthorizedDemotion(t.Context(), bad); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.CommitAuthorizedDemotion(cancelled, commit); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
}
func TestIntentSlotsAndCompletionPreserveForeignPointer(t *testing.T) {
	c := newCatalog(t)
	row := intentFixture(t, c)
	tr := transitionRow(row, "transition")
	checkContract(t, c.changeRecords(t.Context(), "fixture slot", func(m *catalogManifest) error {
		row.ActiveIntentTransitionID = "foreign"
		return nativeCatalogPut(m, nativeCatalogKey("checkout", row.CheckoutID), row)
	}))
	req := storage.BeginIntentTransitionRequest{Transition: tr, Incarnation: row.Incarnation}
	before, files := c.pointer, fileNames(t, c.root)
	if _, _, err := c.BeginIntentTransitionWithTrackingIntent(t.Context(), req); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	if _, err := c.AuthorizeUntrack(t.Context(), demotionRequest(row)); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	// The unguarded legacy Begin has SQLite's unconditional pointer assignment.
	checkContract(t, c.BeginIntentTransition(t.Context(), tr))
	row.ActiveIntentTransitionID = "foreign"
	checkContract(t, c.changeRecords(t.Context(), "fixture moved pointer", func(m *catalogManifest) error {
		return nativeCatalogPut(m, nativeCatalogKey("checkout", row.CheckoutID), row)
	}))
	checkContract(t, c.CompleteIntentTransition(t.Context(), row.CheckoutID, tr.TransitionID))
	if got := checkoutRow(t, c, row.CheckoutID); got != row {
		t.Fatal("completion cleared another pointer", got, row)
	}
}
func TestIntentManifestRejectsBrokenIdentityParentsAndIndexes(t *testing.T) {
	c := newCatalog(t)
	row := intentFixture(t, c)
	i := intentRow("intent", row.CheckoutID, storage.IntentSourceCLITrack, "a")
	checkContract(t, c.UpsertTrackingIntent(t.Context(), i))
	tr := transitionRow(row, "transition")
	checkContract(t, c.BeginIntentTransition(t.Context(), tr))
	cases := []func(*catalogManifest){
		func(m *catalogManifest) { delete(m.Records, nativeIntentSource(i)) },
		func(m *catalogManifest) {
			checkContract(t, nativeCatalogPut(m, nativeCatalogKey("transition-id", tr.TransitionID), "wrong"))
		},
		func(m *catalogManifest) {
			checkContract(t, nativeCatalogPut(m, nativeCatalogKey("intent-source", "dangling"), "intent"))
		},
		func(m *catalogManifest) {
			bad := i
			bad.IntentID = "other"
			checkContract(t, nativeCatalogPut(m, nativeCatalogKey("intent", bad.IntentID), bad))
		},
		func(m *catalogManifest) {
			bad := i
			bad.CheckoutID = "missing"
			delete(m.Records, nativeIntentSource(i))
			checkContract(t, nativeCatalogPut(m, nativeIntentSource(bad), bad.IntentID))
			checkContract(t, nativeCatalogPut(m, nativeCatalogKey("intent", i.IntentID), bad))
		},
		func(m *catalogManifest) {
			checkContract(t, nativeCatalogPut(m, nativeCatalogKey("intent", "wrong"), i))
		},
		func(m *catalogManifest) {
			bad := tr
			bad.CheckoutID = "owner"
			checkContract(t, nativeCatalogPut(m, nativeCatalogKey("transition", bad.CheckoutID), bad))
		},
		func(m *catalogManifest) {
			bad := tr
			bad.CheckoutID = "missing"
			delete(m.Records, nativeCatalogKey("transition", tr.CheckoutID))
			checkContract(t, nativeCatalogPut(m, nativeCatalogKey("transition-id", bad.TransitionID), bad.CheckoutID))
			checkContract(t, nativeCatalogPut(m, nativeCatalogKey("transition", bad.CheckoutID), bad))
		},
		func(m *catalogManifest) {
			checkContract(t, nativeCatalogPut(m, nativeCatalogKey("transition", "wrong-key"), tr))
		},
		func(m *catalogManifest) {
			bad := tr
			bad.PriorCheckoutState = "invalid"
			checkContract(t, nativeCatalogPut(m, nativeCatalogKey("transition", bad.CheckoutID), bad))
		},
	}
	for n, mutate := range cases {
		m := cloneManifest(c.manifest)
		mutate(&m)
		if err := validateManifest(m); err == nil {
			t.Fatal("invalid catalog accepted", n)
		}
	}
}

func TestDemotionFamilyGuardAndCommitPointerAreIndependent(t *testing.T) {
	c := newCatalog(t)
	row := intentFixture(t, c)
	otherFamily := storage.RepositoryFamily{FamilyID: "other-family", CommonDirIdentity: "other-common", State: "present", PrimaryEpoch: 7}
	checkContract(t, c.UpsertRepositoryFamily(t.Context(), otherFamily))
	otherOwner := row
	otherOwner.CheckoutID = "other-owner"
	otherOwner.Incarnation = "other-inc"
	otherOwner.FamilyID = otherFamily.FamilyID
	checkContract(t, c.AllocateCheckout(t.Context(), otherOwner))
	checkContract(t, c.UpsertDedicatedGraph(t.Context(), storage.DedicatedGraph{GraphID: "other-primary", OwnerCheckoutID: otherOwner.CheckoutID, FamilyID: otherFamily.FamilyID, RepoPrefix: "other", IsPrimaryBase: true, State: storage.DedicatedGraphReady}))
	req := demotionRequest(row)
	req.FamilyID = otherFamily.FamilyID
	req.PrimaryGraphID = "other-primary"
	before, files := c.pointer, fileNames(t, c.root)
	if _, err := c.AuthorizeUntrack(t.Context(), req); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
	_, err := c.AuthorizeUntrack(t.Context(), demotionRequest(row))
	checkContract(t, err)
	row = checkoutRow(t, c, row.CheckoutID)
	row.ActiveIntentTransitionID = "foreign"
	checkContract(t, c.changeRecords(t.Context(), "fixture moved authorization", func(m *catalogManifest) error {
		return nativeCatalogPut(m, nativeCatalogKey("checkout", row.CheckoutID), row)
	}))
	before, files = c.pointer, fileNames(t, c.root)
	if err := c.CommitAuthorizedDemotion(t.Context(), demotionCommit(row)); !errors.Is(err, storage.ErrCatalogStaleGuard) {
		t.Fatal(err)
	}
	nativeUnchanged(t, c, before, files)
}

func TestDemotionOwnedGraphAndReadyModeAdmission(t *testing.T) {
	for _, backend := range []string{"sqlite", "pebble"} {
		t.Run(backend, func(t *testing.T) {
			c := intentCatalogFor(t, backend)
			row := intentFixture(t, c)
			owned := storage.DedicatedGraph{GraphID: "owned", OwnerCheckoutID: row.CheckoutID, RepoPrefix: "target", FamilyID: row.FamilyID, State: storage.DedicatedGraphReady}
			checkContract(t, c.UpsertDedicatedGraph(t.Context(), owned))
			for _, moved := range []storage.UpdateCheckoutStateRequest{
				{State: storage.CheckoutStateUnavailable, DesiredMode: storage.CheckoutModeDedicated, EffectiveMode: storage.CheckoutModeDedicated},
				{State: storage.CheckoutStateReady, DesiredMode: storage.CheckoutModeAutomatic, EffectiveMode: storage.CheckoutModeDedicated},
				{State: storage.CheckoutStateReady, DesiredMode: storage.CheckoutModeDedicated, EffectiveMode: storage.CheckoutModeAutomatic},
			} {
				moved.CheckoutID, moved.Incarnation = row.CheckoutID, row.Incarnation
				checkContract(t, c.UpdateCheckoutState(t.Context(), moved))
				before := intentCheckout(t, c, row.CheckoutID)
				req := demotionRequest(before)
				if backend == "sqlite" {
					req.OwnedGraphID = owned.GraphID
				}
				if _, err := c.AuthorizeUntrack(t.Context(), req); !errors.Is(err, storage.ErrCatalogStaleGuard) {
					t.Fatal(err)
				}
				if got := intentCheckout(t, c, row.CheckoutID); got != before {
					t.Fatal("refusal changed modes", got, before)
				}
			}
			checkContract(t, c.UpdateCheckoutState(t.Context(), storage.UpdateCheckoutStateRequest{CheckoutID: row.CheckoutID, Incarnation: row.Incarnation, State: row.State, DesiredMode: row.DesiredMode, EffectiveMode: row.EffectiveMode, LastSeen: row.LastSeen, LastError: row.LastError}))
			req := demotionRequest(row)
			req.OwnedGraphID = "wrong"
			if backend == "pebble" {
				before, files := c.(*catalog).pointer, fileNames(t, c.(*catalog).root)
				if _, err := c.AuthorizeUntrack(t.Context(), req); !errors.Is(err, errNotBuilt) {
					t.Fatal(err)
				}
				nativeUnchanged(t, c.(*catalog), before, files)
				return
			}
			if _, err := c.AuthorizeUntrack(t.Context(), req); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal("accepted wrong owned graph", err)
			}
			req.OwnedGraphID = owned.GraphID
			out, err := c.AuthorizeUntrack(t.Context(), req)
			checkContract(t, err)
			if out.Transition == nil || *out.Transition != *req.Transition {
				t.Fatal(out)
			}
			commit := demotionCommit(row)
			commit.OwnedGraphID = "wrong"
			if err := c.CommitAuthorizedDemotion(t.Context(), commit); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal(err)
			}
			commit.OwnedGraphID = owned.GraphID
			// Direct no-cleanup metadata commits follow SQLite. The actual reconciler
			// supplies Cleanup for an owned graph and therefore gets the typed refusal.
			checkContract(t, c.CommitAuthorizedDemotion(t.Context(), commit))
			owner := intentCheckout(t, c, "owner")
			primaryReq := demotionRequest(owner)
			primaryReq.OwnedGraphID = "primary"
			if _, err := c.AuthorizeUntrack(t.Context(), primaryReq); !errors.Is(err, storage.ErrCatalogStaleGuard) {
				t.Fatal("demoted own primary", err)
			}
		})
	}
}

func TestOwnedGraphDemotionRefusesBeforeIntentOrTransitionEffects(t *testing.T) {
	c := newCatalog(t)
	row := intentFixture(t, c)
	graph := storage.DedicatedGraph{GraphID: "owned", OwnerCheckoutID: row.CheckoutID, FamilyID: row.FamilyID, RepoPrefix: "target", State: storage.DedicatedGraphReady}
	checkContract(t, c.UpsertDedicatedGraph(t.Context(), graph))
	intent := intentRow("keep", row.CheckoutID, storage.IntentSourceCLITrack, "track")
	checkContract(t, c.UpsertTrackingIntent(t.Context(), intent))
	before, files := c.pointer, fileNames(t, c.root)
	req := demotionRequest(row)
	req.OwnedGraphID = graph.GraphID
	for _, request := range []storage.AuthorizeUntrackRequest{req, {Plan: storage.UntrackAuthorizationDemote, OwnedGraphID: "unknown"}, {Plan: storage.UntrackAuthorizationDemote, OwnedGraphID: string([]byte{255})}} {
		out, err := c.AuthorizeUntrack(t.Context(), request)
		var missing *notBuiltError
		if !errors.As(err, &missing) || missing.Capability != "cleanup" || !errors.Is(err, errNotBuilt) || !reflect.DeepEqual(out, storage.AuthorizeUntrackResult{}) {
			t.Fatal(out, err)
		}
		nativeUnchanged(t, c, before, files)
		intents, err := c.ListTrackingIntents(t.Context(), row.CheckoutID)
		checkContract(t, err)
		if !reflect.DeepEqual(intents, []storage.TrackingIntent{intent}) {
			t.Fatal(intents)
		}
	}
}

func TestTrackingIntentIndexKeepsCompleteTupleOrder(t *testing.T) {
	c := newCatalog(t)
	row := intentFixture(t, c)
	other := row
	other.CheckoutID = "target/child"
	other.Incarnation = "other"
	other.AdminName = "other"
	checkContract(t, c.AllocateCheckout(t.Context(), other))
	rows := []storage.TrackingIntent{intentRow("z", row.CheckoutID, storage.IntentSourceManualConfig, "z"), intentRow("a", row.CheckoutID, storage.IntentSourceCLITrack, "/字"), intentRow("b", row.CheckoutID, storage.IntentSourceCLITrack, "/字/child")}
	for _, r := range rows {
		checkContract(t, c.UpsertTrackingIntent(t.Context(), r))
	}
	checkContract(t, c.UpsertTrackingIntent(t.Context(), intentRow("decoy", other.CheckoutID, storage.IntentSourceCLITrack, "/字")))
	got, err := c.ListTrackingIntents(t.Context(), row.CheckoutID)
	checkContract(t, err)
	if !reflect.DeepEqual(got, []storage.TrackingIntent{rows[1], rows[2], rows[0]}) {
		t.Fatal(got)
	}
}
