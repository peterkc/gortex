package indexer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestW3FallbackToggleRequiresBoundSelectedArm(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "fallback")
	path := filepath.Join(root, "toggle.json")
	require.NoError(t, os.Mkdir(dir, 0o700))
	t.Setenv("W3_OUT", filepath.Join(root, "streams"))
	t.Setenv("W3_CORPUS", "gortex")
	t.Setenv("W3_SCOPE", "mixed")
	t.Setenv("W3_PROFILE", "full")
	t.Setenv("W3_SPILL_BYTES", "1048576")
	t.Setenv("W3_FALLBACK_TOGGLE", "")
	t.Setenv("W3_FALLBACK_SHA256", "")
	t.Setenv("W3_FALLBACK_DIR", "")
	got, err := w3ReadFallbackToggle()
	require.NoError(t, err)
	require.Nil(t, got)

	witness := store_pebble.Witness{Profile: store_pebble.FullProfile, Recipe: store_pebble.HeadDigest{1}}
	manifest := []byte("manifest")
	recipe, err := json.Marshal(witness.Recipe)
	require.NoError(t, err)
	body, err := json.Marshal(w3FallbackToggle{
		Schema: "b2-fallback-exact-toggle/1", Arm: "PRODUCT", Corpus: "gortex", Scope: "mixed",
		Profile: "full", Commit: "input", ManifestSHA256: w3FallbackSHA(manifest), RecipeSHA256: w3FallbackSHA(recipe),
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, body, 0o600))
	t.Setenv("W3_FALLBACK_TOGGLE", path)
	t.Setenv("W3_FALLBACK_SHA256", w3FallbackSHA(body))
	t.Setenv("W3_FALLBACK_DIR", dir)
	lease := filepath.Join(root, "lease")
	got, err = w3StartFallbackOwner(lease, "input", manifest, witness)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, lease, got.owner.Lease)
	require.Equal(t, 33554432, int(got.toggle.BudgetBytes), "absent budget stays at W1 default")
	got, err = w3StartFallbackOwner(lease, "input", []byte("wrong manifest"), witness)
	require.Error(t, err)
	require.Nil(t, got)

	t.Setenv("W3_SPILL_BYTES", "1")
	got, err = w3ReadFallbackToggle()
	require.Error(t, err)
	require.Nil(t, got)
	t.Setenv("W3_SPILL_BYTES", "1048576")
	require.NoError(t, os.WriteFile(path, append(body, '\n'), 0o600))
	got, err = w3ReadFallbackToggle()
	require.Error(t, err)
	require.Nil(t, got)

	// Only the two exact integer literals are accepted, and budget changes
	// require the digest of the changed toggle bytes.
	for _, tc := range []struct {
		name, fields string
		budget       int
	}{
		{"explicit default", `,"budget_bytes":33554432`, 33554432},
		{"pilot", `,"budget_bytes":1073741824`, 1073741824},
		{"zero", `,"budget_bytes":0`, 0},
		{"negative", `,"budget_bytes":-1`, 0},
		{"between caps", `,"budget_bytes":536870912`, 0},
		{"above pilot cap", `,"budget_bytes":1073741825`, 0},
		{"null", `,"budget_bytes":null`, 0},
		{"string", `,"budget_bytes":"1073741824"`, 0},
		{"decimal", `,"budget_bytes":1073741824.0`, 0},
		{"duplicate", `,"budget_bytes":33554432,"budget_bytes":1073741824`, 0},
		{"case alias", `,"Budget_Bytes":1073741824`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(string(body[:len(body)-1]) + tc.fields + "}")
			require.NoError(t, os.WriteFile(path, raw, 0o600))
			run, err := w3ReadFallbackToggle()
			require.ErrorContains(t, err, "SHA-256 mismatch")
			require.Nil(t, run)
			t.Setenv("W3_FALLBACK_SHA256", w3FallbackSHA(raw))
			run, err = w3ReadFallbackToggle()
			if tc.budget == 0 {
				require.ErrorContains(t, err, "budget_bytes")
				require.Nil(t, run)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.budget, int(run.toggle.BudgetBytes))
		})
	}
}

func TestW3FallbackReceiptCannotReplaceAnEarlierReceipt(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, w3FallbackWrite(dir, "worker.json", 1))
	require.ErrorIs(t, w3FallbackWrite(dir, "worker.json", 2), os.ErrExist)
	body, err := w3FallbackRead(filepath.Join(dir, "worker.json"))
	require.NoError(t, err)
	require.Equal(t, "1\n", string(body))
}

func TestW3FallbackPublishedCounts(t *testing.T) {
	const v2 = rebuildfallbackaudit.V2
	const v7 = rebuildfallbackaudit.V7
	const v8 = rebuildfallbackaudit.V8
	field := rebuildfallbackaudit.FieldSite{Repo: "repo", FilePath: "a.go", SymbolID: "caller", ContractID: "contract", Field: "return", TypeID: "type"}
	second := field
	second.Field = "parameter"
	report := rebuildfallbackaudit.Report{Counts: map[rebuildfallbackaudit.Tier]uint64{v2: 5, v7: 0, v8: 3}, Completed: map[rebuildfallbackaudit.Tier]bool{v2: true, v7: true, v8: true}, Finished: true}
	rows := []rebuildfallbackaudit.PublishedRow{
		{Key: "01", Links: []rebuildfallbackaudit.Tier{v2}, Fields: []rebuildfallbackaudit.FieldSite{field}},
		{Key: "02", Fields: []rebuildfallbackaudit.FieldSite{field}},
	}
	chooserDiagnostics := report.Counts
	require.NoError(t, w3FallbackPublishedCounts(rows, &report))
	require.EqualValues(t, 5, chooserDiagnostics[v2])
	require.EqualValues(t, 0, chooserDiagnostics[v7])
	require.Equal(t, map[rebuildfallbackaudit.Tier]uint64{v2: 1, v7: 1, v8: 0}, report.Counts)
	rows[1].Fields = append(rows[1].Fields, second)
	require.NoError(t, w3FallbackPublishedCounts(rows, &report))
	require.EqualValues(t, 2, report.Counts[v7])
	require.True(t, report.Completed[v7])
	require.True(t, report.Finished)
	wrong := field
	wrong.TypeID = "other"
	rows[1].Fields = append(rows[1].Fields, wrong)
	require.Error(t, w3FallbackPublishedCounts(rows, &report))
	require.EqualValues(t, 2, report.Counts[v7])
}

func TestW3FallbackPublishedWorkerRefusesInvalidCounts(t *testing.T) {
	for _, tier := range []rebuildfallbackaudit.Tier{"unknown", rebuildfallbackaudit.V7} {
		t.Run(string(tier), func(t *testing.T) {
			dir := t.TempDir()
			report := rebuildfallbackaudit.Report{Counts: map[rebuildfallbackaudit.Tier]uint64{rebuildfallbackaudit.V7: 0}}
			rows := []rebuildfallbackaudit.PublishedRow{{Key: "01", Links: []rebuildfallbackaudit.Tier{tier}}}
			require.Error(t, w3FallbackPublishedCounts(rows, &report))
			require.Error(t, w3WritePublishedWorker(&w3FallbackRun{dir: dir}, dir, rows, report, rebuildfallbackaudit.ExactCapacity{}))
			require.NoFileExists(t, filepath.Join(dir, "worker.json"))
			require.NoFileExists(t, filepath.Join(dir, "lineage.ndjson"))
		})
	}
}
