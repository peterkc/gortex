//go:build linux || darwin

package main

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/testutil/rebuildprojection"
)

func TestRebuildB4WholeGraphProjectionParity(t *testing.T) {
	t.Run("base_contracts", func(t *testing.T) { testWholeGraphProjection(t, false) })
	t.Run("async_contracts", func(t *testing.T) { testWholeGraphProjection(t, true) })
}

func testWholeGraphProjection(t *testing.T, async bool) {
	t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "1")
	t.Setenv("GORTEX_ASYNC_CONTRACTS", "0")
	if async {
		t.Setenv("GORTEX_ASYNC_CONTRACTS", "")
	}
	f := newSwitchFixture(t)
	for name, source := range map[string]string{
		"go.mod": "module example.invalid/parity\n\ngo 1.23\n\nrequire example.invalid/b4fixturelib v1.0.0\n",
		"producers.go": `package a
import (
    "fmt"
    "os"
    "os/exec"
    lib "example.invalid/b4fixturelib"
    "github.com/spf13/viper"
)
func Producers() {
    fmt.Println("fixture")
    _ = exec.Command("fixture")
    lib.Send()
    _ = os.Getenv("PROJECTION_FIXTURE")
    _ = viper.GetString("projection.key")
}
`,
		"probe.ts": "export function ParityTarget() { return 1 }\nexport function ParityCaller() { return ParityTarget() }\n",
		"route.go": `package a
type ParityRequest struct {
    g.Meta ` + "`path:\"/projection-parity\" method:\"GET\"`" + `
}
`,
		"Dockerfile": "FROM scratch\nENV PROJECTION_DOCKER_KEY=fixture\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(f.a, name), []byte(source), 0o600))
	}
	firstSearchGit(t, f.a, "add", ".")
	firstSearchGit(t, f.a, "commit", "-q", "-m", "projection producers")
	require.Contains(t, firstSearchGit(t, f.a, "show", "HEAD:go.mod"), "require example.invalid/b4fixturelib v1.0.0")
	f.configure(t, true, false)
	d := startFirstSearchDaemon(t, f.root, f.a, "projection-parity")
	worker, lease := f.awaitWorker(t)
	request := readSwitchBuildRequest(t, lease)
	releaseSwitchWorker(t, worker)
	d.awaitLog(t, "daemon: checked rebuild route ready")
	d.awaitLog(t, `"msg":"daemon: warmup step complete","step":"workspace_backfill_after_derived"`)
	checkedID := f.checkedHead(t)
	var generation int64
	if async {
		_, body := markerRawCall(t, d.session(t), "analyze", map[string]any{
			"kind": "contracts", "action": "list", "type": "env", "format": "json",
			"wait_deadline": time.Now().Add(10 * time.Second).Format(time.RFC3339Nano),
		})
		require.Contains(t, body, `"state":"complete"`, "%s", body)
		require.Contains(t, body, "env::PROJECTION_FIXTURE", "%s", body)
		generation = projectionAttachmentGeneration(t, f.root)
	}
	d.stop(t)

	sidecars := f.servingRecords(t)
	require.Len(t, sidecars, 1)
	_, restoredID := readSwitchPublication(t, sidecars[0], request)
	require.Equal(t, checkedID, restoredID)
	if async {
		t.Run("served_view", func(t *testing.T) {
			projectionAsyncCensus(t, f.root, filepath.Dir(sidecars[0]), request.Incarnation, checkedID, generation)
		})
		return
	}
	store := projectionNativeStore(t, f.root)
	head, err := store_pebble.OpenHead(filepath.Dir(sidecars[0]), request.Incarnation, store_pebble.FullProfile)
	require.NoError(t, err)
	defer func() { require.NoError(t, head.Close()) }()
	snap := head.OpenSnapshotWithPublicationID()
	defer func() { require.NoError(t, snap.Close()) }()
	witness, publication, err := snap.PublicationWithID()
	require.NoError(t, err)
	require.Equal(t, store_pebble.FullProfile, witness.Profile)
	require.Equal(t, store_pebble.StageSearch, witness.Stage)
	require.Equal(t, checkedID, fmt.Sprintf("%x", publication))
	rebuildprojection.Assert(t, store, snap, func(n *graph.Node) {
		gortexmcp.ProjectRebuildRowIdentity(n, "", "a", "a", "a")
	}, nil)
}

func projectionNativeStore(t *testing.T, root string) *store_sqlite.Store {
	t.Helper()
	uri := url.URL{Scheme: "file", Path: filepath.Join(root, "store.sqlite"), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	require.NoError(t, err)
	defer db.Close()
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM nodes WHERE view_gen = 0`).Scan(&count))
	require.Positive(t, count)
	store, err := store_sqlite.Open(filepath.Join(root, "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	nodes := store.AllNodes()
	require.Len(t, nodes, count, "incomplete Native census")
	return store
}

func projectionAttachmentGeneration(t *testing.T, root string) int64 {
	t.Helper()
	uri := url.URL{Scheme: "file", Path: filepath.Join(root, "store.sqlite"), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	require.NoError(t, err)
	defer db.Close()
	state := graph.ContractInputState{RepoPrefix: "a"}
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT input_version,input_fingerprint,accepted FROM generation_contract_input_state WHERE view_gen=0 AND repo_prefix='a' AND checkout_id=''`).Scan(&state.InputVersion, &state.InputFingerprint, &state.Accepted))
	require.True(t, state.Accepted)
	captured, err := graph.ComposeContractInputState("a", "", []graph.ContractInputWitness{{GenerationID: 0, State: state, Found: true}})
	require.NoError(t, err)
	var generation int64
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT a.payload_generation FROM contract_attachments a JOIN view_generations v ON v.generation_id=a.payload_generation WHERE a.repo_prefix='a' AND a.checkout_id='' AND a.input_version=? AND a.input_fingerprint=? AND v.state='ready'`, captured.InputVersion, captured.InputFingerprint).Scan(&generation))
	require.Positive(t, generation)
	return generation
}

// The daemon and in-package tests use the same fixture and publications. The
// second binary is needed only for the census, not to exercise analyze.
func projectionAsyncCensus(t *testing.T, root, head, incarnation, checkedID string, generation int64) {
	t.Helper()
	binary := os.Getenv("GORTEX_TEST_ASYNC_PROJECTION_MCP")
	if binary == "" {
		t.Fatal("composed census needs GORTEX_TEST_ASYNC_PROJECTION_MCP")
	}
	require.True(t, filepath.IsAbs(binary), "GORTEX_TEST_ASYNC_PROJECTION_MCP must be an absolute test binary path")
	cwd, err := os.Getwd()
	require.NoError(t, err)
	fmt.Printf("Native composed census binary: %s; checkout HEAD: %s\n", binary, firstSearchGit(t, cwd, "rev-parse", "HEAD"))
	cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestRebuildB4ComposedProjectionCensus$", "-test.v")
	cmd.Env = append(os.Environ(), "GORTEX_TEST_PROJECTION_ROOT="+root, "GORTEX_TEST_PROJECTION_HEAD="+head,
		"GORTEX_TEST_PROJECTION_INCARNATION="+incarnation, "GORTEX_TEST_PROJECTION_PUBLICATION="+checkedID,
		fmt.Sprintf("GORTEX_TEST_PROJECTION_ATTACHMENT=%d", generation))
	output, err := cmd.CombinedOutput()
	_, writeErr := os.Stdout.Write(output)
	require.NoError(t, writeErr)
	require.NoError(t, err)
	for _, test := range []string{"TestRebuildB4ComposedProjectionCensus", "TestRebuildB4ComposedProjectionCensus/duplicate_tuple"} {
		require.NotContains(t, string(output), "--- SKIP: "+test+" (")
		require.True(t, strings.Contains(string(output), "--- PASS: "+test+" ("), "missing PASS line for %s", test)
	}
}
