// Disposable D26 r2 pilot evidence. Not a W1 measurement receipt.
package indexer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const (
	w3D26PilotJSONLimit    = 64 << 10
	w3D26PilotLineageLimit = 64 << 20
)

// w3D26PilotPack runs only after the real Product process exits successfully.
// It records stream sizes, not stream contents or exact-publication count credit.
func w3D26PilotPack(evidenceDir, outputDir, toggleSHA string) error {
	if !w3D26PilotSHA(toggleSHA) {
		return errors.New("invalid D26 pilot toggle SHA-256")
	}
	streamsDir := filepath.Join(outputDir, "streams")
	fallbackDir := filepath.Join(outputDir, "fallback")
	for _, dir := range []string{evidenceDir, outputDir, streamsDir, fallbackDir} {
		if err := w3D26PilotDir(dir); err != nil {
			return err
		}
	}
	info, err := os.Lstat(fallbackDir)
	if err != nil {
		return err
	}
	if info.Mode().Perm() != 0o700 {
		return errors.New("D26 pilot fallback directory is not private")
	}
	entries, err := os.ReadDir(streamsDir)
	if err != nil {
		return err
	}
	sizes := make(map[string]int64, len(entries))
	for _, entry := range entries {
		info, err := w3D26PilotRegular(filepath.Join(streamsDir, entry.Name()))
		if err != nil {
			return err
		}
		sizes[entry.Name()] = info.Size()
	}
	summary, err := json.Marshal(sizes)
	if err != nil {
		return err
	}
	files := map[string][]byte{"streams-summary.json": append(summary, '\n')}
	entries, err = os.ReadDir(fallbackDir)
	if err != nil {
		return err
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	switch {
	case slices.Equal(names, []string{"refusal.json"}):
		raw, err := w3D26PilotRead(filepath.Join(fallbackDir, "refusal.json"), w3D26PilotJSONLimit)
		if err != nil {
			return err
		}
		if err := w3D26PilotRefusal(raw, toggleSHA); err != nil {
			return err
		}
		files["fallback/refusal.json"] = raw
	case slices.Equal(names, []string{"lineage.ndjson", "owner.json", "worker.json"}):
		for _, name := range names {
			limit := int64(w3D26PilotJSONLimit)
			if name == "lineage.ndjson" {
				limit = w3D26PilotLineageLimit
			}
			raw, err := w3D26PilotRead(filepath.Join(fallbackDir, name), limit)
			if err != nil {
				return err
			}
			files["fallback/"+name] = raw
		}
		if err := w3D26PilotWorker(files["fallback/worker.json"], files["fallback/owner.json"], files["fallback/lineage.ndjson"], toggleSHA); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unexpected D26 pilot fallback receipt inventory: %q", names)
	}
	return w3D26PilotTar(evidenceDir, files)
}

func w3D26PilotDir(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("D26 pilot directory is not clean and absolute: %q", path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if resolved != path || !info.IsDir() {
		return fmt.Errorf("D26 pilot path is not a nonsymlink directory: %q", path)
	}
	return nil
}

func w3D26PilotRegular(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 || info.Size() < 0 {
		return nil, fmt.Errorf("D26 pilot path is not a private regular file: %q", path)
	}
	return info, nil
}

// Compare stable metadata, excluding atime (the bounded read can change it).
func w3D26PilotSameFile(a, b os.FileInfo) bool {
	x, y := a.Sys().(*syscall.Stat_t), b.Sys().(*syscall.Stat_t)
	return os.SameFile(a, b) && x.Mode == y.Mode && x.Nlink == y.Nlink &&
		x.Size == y.Size && x.Mtim == y.Mtim && x.Ctim == y.Ctim
}

func w3D26PilotRead(path string, limit int64) (raw []byte, err error) {
	before, err := w3D26PilotRegular(path)
	if err != nil {
		return nil, err
	}
	if before.Size() > limit {
		return nil, fmt.Errorf("D26 pilot receipt exceeds byte limit: %q", path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !w3D26PilotSameFile(before, opened) {
		return nil, fmt.Errorf("D26 pilot receipt changed before open: %q", path)
	}
	raw, err = io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil {
		return nil, err
	}
	current, err := w3D26PilotRegular(path)
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit || int64(len(raw)) != before.Size() ||
		!w3D26PilotSameFile(before, after) || !w3D26PilotSameFile(before, current) {
		return nil, fmt.Errorf("D26 pilot receipt changed during read: %q", path)
	}
	return raw, nil
}

// Require exactly the named, unique, non-null JSON fields. Return their raw
// values for nested receipt checks. JSON decoding alone permits duplicates.
func w3D26PilotFields(raw []byte, names ...string) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, errors.New("D26 pilot receipt is not a JSON object")
	}
	fields := make(map[string]json.RawMessage, len(names))
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		name, ok := token.(string)
		if !ok || !slices.Contains(names, name) || fields[name] != nil {
			return nil, fmt.Errorf("unknown or duplicate D26 pilot receipt field: %v", token)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		if bytes.Equal(value, []byte("null")) {
			return nil, fmt.Errorf("null D26 pilot receipt field: %s", name)
		}
		fields[name] = value
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') || len(fields) != len(names) {
		return nil, errors.New("incomplete D26 pilot receipt object")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("trailing D26 pilot receipt data")
	}
	return fields, nil
}

var w3D26PilotTiers = []string{"V1", "V2", "V3", "V4", "V5", "V6", "V7", "V8", "V10"}

func w3D26PilotSHA(digest string) bool {
	if len(digest) != 64 || strings.ToLower(digest) != digest {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func w3D26PilotDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func w3D26PilotRefusal(raw []byte, toggleSHA string) error {
	if _, err := w3D26PilotFields(raw, "schema", "toggle_sha256", "pid", "reason", "tier", "high_water_bytes", "budget_bytes", "tier_high_water_bytes", "shared_high_water_bytes"); err != nil {
		return err
	}
	var refusal struct {
		Schema    string `json:"schema"`
		ToggleSHA string `json:"toggle_sha256"`
		PID       int64  `json:"pid"`
		Reason    string `json:"reason"`
		Tier      string `json:"tier"`
		HighWater int64  `json:"high_water_bytes"`
		Budget    int64  `json:"budget_bytes"`
	}
	if err := json.Unmarshal(raw, &refusal); err != nil {
		return err
	}
	if refusal.Schema != "b2-fallback-exact-refusal/1" || refusal.ToggleSHA != toggleSHA || refusal.PID <= 0 {
		return errors.New("foreign D26 pilot fallback refusal schema, toggle or PID")
	}
	switch refusal.Reason {
	case "budget", "invalid_tier", "incomplete_tier", "open_proposals", "unselected_key", "duplicate_key", "digest_conflict", "not_finished":
	default:
		return errors.New("unknown D26 pilot fallback refusal reason")
	}
	if (refusal.Tier != "" && !slices.Contains(w3D26PilotTiers, refusal.Tier)) ||
		(refusal.Reason == "not_finished" && refusal.Tier != "") {
		return errors.New("invalid D26 pilot fallback refusal tier")
	}
	return w3D26PilotCapacity(raw)
}

// This pilot is explicitly measuring at 1 GiB, not measuring W1 at 32 MiB.
func w3D26PilotCapacity(raw []byte) error {
	var capacity struct {
		HighWater int64           `json:"high_water_bytes"`
		Budget    int64           `json:"budget_bytes"`
		Tiers     json.RawMessage `json:"tier_high_water_bytes"`
		Shared    int64           `json:"shared_high_water_bytes"`
	}
	if err := json.Unmarshal(raw, &capacity); err != nil {
		return err
	}
	if capacity.Budget != 1<<30 || capacity.HighWater < 0 || capacity.HighWater > capacity.Budget || capacity.Shared < 0 || capacity.Shared > capacity.HighWater {
		return errors.New("invalid D26 pilot capacity")
	}
	fields, err := w3D26PilotFields(capacity.Tiers, w3D26PilotTiers...)
	if err != nil {
		return err
	}
	for _, raw := range fields {
		var value int64
		if err := json.Unmarshal(raw, &value); err != nil || value < 0 || value > capacity.HighWater {
			return errors.New("invalid D26 pilot tier capacity")
		}
	}
	return nil
}

func w3D26PilotWorker(workerRaw, ownerRaw, lineage []byte, toggleSHA string) error {
	fields, err := w3D26PilotFields(workerRaw, "schema", "toggle_sha256", "pid", "lease", "report", "lineage_sha256", "chooser_event_diagnostics", "high_water_bytes", "budget_bytes", "tier_high_water_bytes", "shared_high_water_bytes")
	if err != nil {
		return err
	}
	if _, err := w3D26PilotFields(ownerRaw, "schema", "toggle_sha256", "pid", "lease", "child_exit", "stage_sha256", "terminal_sha256", "worker_sha256"); err != nil {
		return err
	}
	var worker struct {
		Schema     string `json:"schema"`
		ToggleSHA  string `json:"toggle_sha256"`
		PID        int64  `json:"pid"`
		Lease      string `json:"lease"`
		LineageSHA string `json:"lineage_sha256"`
	}
	var owner struct {
		Schema    string `json:"schema"`
		ToggleSHA string `json:"toggle_sha256"`
		PID       int64  `json:"pid"`
		Lease     string `json:"lease"`
		ChildExit int    `json:"child_exit"`
		WorkerSHA string `json:"worker_sha256"`
	}
	if err := json.Unmarshal(workerRaw, &worker); err != nil {
		return err
	}
	if err := json.Unmarshal(ownerRaw, &owner); err != nil {
		return err
	}
	if worker.Schema != "b2-fallback-exact-worker/2" || owner.Schema != "b2-fallback-exact-owner/1" ||
		worker.ToggleSHA != toggleSHA || owner.ToggleSHA != toggleSHA || owner.WorkerSHA != w3D26PilotDigest(workerRaw) {
		return errors.New("foreign D26 pilot owner or worker schema, toggle or worker digest")
	}
	if worker.PID <= 0 || owner.PID != worker.PID || owner.ChildExit != 0 ||
		!filepath.IsAbs(worker.Lease) || strings.ContainsRune(worker.Lease, 0) || owner.Lease != worker.Lease {
		return errors.New("invalid D26 pilot worker PID, lease or exit")
	}
	if worker.LineageSHA != w3D26PilotDigest(lineage) {
		return errors.New("D26 pilot lineage SHA-256 mismatch")
	}
	if len(lineage) != 0 && lineage[len(lineage)-1] != '\n' {
		return errors.New("truncated D26 pilot lineage")
	}
	// Check the worker's own qualification. The pilot cannot reconcile its
	// claims against physical publication because it never reads large streams.
	if err := w3D26PilotCapacity(workerRaw); err != nil {
		return err
	}
	report, err := w3D26PilotFields(fields["report"], "Counts", "Completed", "Invalid", "Finished")
	if err != nil {
		return err
	}
	for _, raw := range []json.RawMessage{report["Counts"], fields["chooser_event_diagnostics"]} {
		if _, err := w3D26PilotFields(raw, w3D26PilotTiers...); err != nil {
			return err
		}
		var counts map[string]uint64
		if err := json.Unmarshal(raw, &counts); err != nil {
			return err
		}
	}
	completed, err := w3D26PilotFields(report["Completed"], w3D26PilotTiers...)
	if err != nil {
		return err
	}
	for _, value := range completed {
		if !bytes.Equal(value, []byte("true")) {
			return errors.New("incomplete D26 pilot worker tier")
		}
	}
	if _, err := w3D26PilotFields(report["Invalid"]); err != nil {
		return err
	}
	if !bytes.Equal(report["Finished"], []byte("true")) {
		return errors.New("unfinished D26 pilot fallback worker report")
	}
	return nil
}

func w3D26PilotTar(evidenceDir string, files map[string][]byte) (err error) {
	// The sibling scratch file is ours alone. A hard link publishes the closed
	// archive atomically and fails if the final name already exists.
	f, err := os.CreateTemp(evidenceDir, ".d26-pilot-receipts-*.tmp")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.Remove(f.Name())) }()
	zip := gzip.NewWriter(f)
	tw := tar.NewWriter(zip)
	var names []string
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		raw := files[name]
		if err = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(raw))}); err != nil {
			break
		}
		if _, err = tw.Write(raw); err != nil {
			break
		}
	}
	err = errors.Join(err, tw.Close(), zip.Close(), f.Close())
	if err != nil {
		return err
	}
	return os.Link(f.Name(), filepath.Join(evidenceDir, "d26-pilot-receipts.tar.gz"))
}
