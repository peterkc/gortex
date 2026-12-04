package indexer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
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
}

func TestW3FallbackReceiptCannotReplaceAnEarlierReceipt(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, w3FallbackWrite(dir, "worker.json", 1))
	require.ErrorIs(t, w3FallbackWrite(dir, "worker.json", 2), os.ErrExist)
	body, err := w3FallbackRead(filepath.Join(dir, "worker.json"))
	require.NoError(t, err)
	require.Equal(t, "1\n", string(body))
}
