// W3 disposable observer handoff. Never copy to the Product branch.
package indexer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

const w3FallbackLimit = 64 << 10

type w3FallbackBudget int

func (b *w3FallbackBudget) UnmarshalJSON(raw []byte) error {
	if *b != 0 {
		return errors.New("duplicate chooser budget_bytes")
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil ||
		(n != rebuildfallbackaudit.DefaultExactBudgetBytes && n != rebuildfallbackaudit.PilotExactBudgetBytes) {
		return errors.New("chooser budget_bytes must be 33554432 or 1073741824")
	}
	*b = w3FallbackBudget(n)
	return nil
}

type w3FallbackToggle struct {
	Schema         string `json:"schema"`
	Arm            string `json:"arm"`
	Corpus         string `json:"corpus"`
	Scope          string `json:"scope"`
	Profile        string `json:"profile"`
	Commit         string `json:"commit"`
	ManifestSHA256 string `json:"manifest_sha256"`
	RecipeSHA256   string `json:"recipe_sha256"`

	BudgetBytes w3FallbackBudget `json:"budget_bytes,omitempty"`
}

type w3FallbackRun struct {
	dir, digest string
	toggle      w3FallbackToggle
	owner       w3FallbackOwnerReceipt
	waited      bool
}

type w3FallbackOwnerReceipt struct {
	Schema         string            `json:"schema"`
	ToggleSHA256   string            `json:"toggle_sha256"`
	PID            int               `json:"pid"`
	Lease          string            `json:"lease"`
	ChildExit      int               `json:"child_exit"`
	StageSHA256    map[string]string `json:"stage_sha256"`
	TerminalSHA256 string            `json:"terminal_sha256"`
	WorkerSHA256   string            `json:"worker_sha256"`
}

type w3FallbackWorkerReceipt struct {
	Schema                  string                               `json:"schema"`
	ToggleSHA256            string                               `json:"toggle_sha256"`
	PID                     int                                  `json:"pid"`
	Lease                   string                               `json:"lease"`
	Report                  rebuildfallbackaudit.Report          `json:"report"`
	ChooserEventDiagnostics map[rebuildfallbackaudit.Tier]uint64 `json:"chooser_event_diagnostics"`
	LineageSHA256           string                               `json:"lineage_sha256"`
	rebuildfallbackaudit.ExactCapacity
}

// The test driver owns one synchronous transport call. This pointer is nil
// during every other call, including the entire child process.
var w3FallbackOwner *w3FallbackRun

func w3FallbackSHA(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func w3FallbackRead(path string) (raw []byte, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > w3FallbackLimit {
		return nil, errors.New("invalid chooser evidence file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) {
		return nil, errors.New("chooser evidence file changed before open")
	}
	raw, err = io.ReadAll(io.LimitReader(f, w3FallbackLimit+1))
	if err == nil && len(raw) > w3FallbackLimit {
		return nil, errors.New("chooser evidence file exceeded its limit")
	}
	return raw, err
}

// The capture admits the exact toggle schema and pins its bytes separately
// from the file. The worker rechecks that digest rather than trusting a flag.
func w3ReadFallbackToggle() (*w3FallbackRun, error) {
	path, digest, dir := os.Getenv("W3_FALLBACK_TOGGLE"), os.Getenv("W3_FALLBACK_SHA256"), os.Getenv("W3_FALLBACK_DIR")
	if path == "" && digest == "" && dir == "" {
		return nil, nil
	}
	out := os.Getenv("W3_OUT")
	if !filepath.IsAbs(path) || filepath.Clean(path) != path ||
		!filepath.IsAbs(dir) || dir != filepath.Join(filepath.Dir(out), "fallback") || filepath.Base(out) != "streams" {
		return nil, errors.New("unexpected chooser toggle or receipt path")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return nil, errors.New("chooser receipt directory must be private")
	}
	raw, err := w3FallbackRead(path)
	if err != nil {
		return nil, err
	}
	if w3FallbackSHA(raw) != digest {
		return nil, errors.New("chooser toggle SHA-256 mismatch")
	}
	var toggle w3FallbackToggle
	if err := json.Unmarshal(raw, &toggle); err != nil {
		return nil, err
	}
	if toggle.Schema != "b2-fallback-exact-toggle/1" || toggle.Arm != "PRODUCT" ||
		toggle.Corpus != "gortex" || toggle.Scope != "mixed" || toggle.Profile != "full" ||
		toggle.Corpus != os.Getenv("W3_CORPUS") || toggle.Scope != os.Getenv("W3_SCOPE") ||
		toggle.Profile != os.Getenv("W3_PROFILE") || os.Getenv("W3_SPILL_BYTES") != "1048576" {
		return nil, errors.New("chooser toggle is not for this Product arm")
	}
	if toggle.BudgetBytes == 0 {
		toggle.BudgetBytes = rebuildfallbackaudit.DefaultExactBudgetBytes
	} else {
		// encoding/json accepts case-folded struct keys; the cap selector
		// is only supported under its exact spelling.
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		if _, present := fields["budget_bytes"]; !present {
			return nil, errors.New("expected exact chooser budget_bytes key")
		}
	}
	return &w3FallbackRun{dir: dir, digest: digest, toggle: toggle}, nil
}

func w3StartFallbackOwner(lease, commit string, manifest []byte, witness store_pebble.Witness) (*w3FallbackRun, error) {
	run, err := w3ReadFallbackToggle()
	if err != nil || run == nil {
		return nil, err
	}
	recipe, err := json.Marshal(witness.Recipe)
	if err != nil {
		return nil, err
	}
	if run.toggle.Commit != commit || run.toggle.ManifestSHA256 != w3FallbackSHA(manifest) ||
		run.toggle.RecipeSHA256 != w3FallbackSHA(recipe) || run.toggle.Profile != string(witness.Profile) {
		return nil, errors.New("chooser toggle does not match admitted Product input")
	}
	run.owner = w3FallbackOwnerReceipt{
		Schema: "b2-fallback-exact-owner/1", ToggleSHA256: run.digest, Lease: lease,
		StageSHA256: make(map[string]string),
	}
	return run, nil
}

func w3FallbackWrite(dir, name string, receipt any) (err error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	return json.NewEncoder(f).Encode(receipt)
}

func (run *w3FallbackRun) saveOwner(out string) error {
	if !run.waited || run.owner.PID <= 0 || len(run.owner.StageSHA256) != len(store_pebble.CoreStages()) {
		return errors.New("chooser owner did not observe a successful worker and all stages")
	}
	worker, err := w3FallbackRead(filepath.Join(run.dir, "worker.json"))
	if err != nil {
		return err
	}
	terminal, err := w3FallbackRead(filepath.Join(out, "product-complete.ndjson"))
	if err != nil {
		return err
	}
	run.owner.WorkerSHA256 = w3FallbackSHA(worker)
	run.owner.TerminalSHA256 = w3FallbackSHA(terminal)
	return w3FallbackWrite(run.dir, "owner.json", run.owner)
}

// A diagnostic failure must not alter a Product return or its reply stream.
func w3FallbackWarning(err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "W3 chooser evidence unavailable: %v\n", err)
	}
}
