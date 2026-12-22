//go:build linux || darwin

package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/testenv"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestFirstSearchOwnedDaemon(t *testing.T) {
	root := os.Getenv(firstSearchFixtureEnv)
	if root == "" {
		t.Skip("owned child only")
	}
	require.True(t, filepath.IsAbs(root) && strings.HasPrefix(filepath.Base(root), "gx"))
	parent, err := os.ReadFile(filepath.Join(root, "test-owner"))
	require.NoError(t, err)
	require.Equal(t, strconv.Itoa(os.Getppid()), string(parent))
	for key, value := range migrationProxyOwnedEnv(root) {
		t.Setenv(key, value)
	}
	for _, key := range []string{"GORTEX_DAEMON_HTTP_ADDR", "GORTEX_DAEMON_HTTP_TOKEN", "GORTEX_DAEMON_PPROF_ADDR", "GORTEX_TOOLS", "GORTEX_TOOLS_MODE"} {
		t.Setenv(key, "")
	}
	t.Setenv("GORTEX_AUTOINDEX", "0")
	t.Setenv("GORTEX_LSP_RESOLVER", "0")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	cfgFile, daemonBackendPath, daemonBackend = filepath.Join(root, "repo.yaml"), filepath.Join(root, "store.sqlite"), "sqlite"
	daemonDetach = false
	require.NoError(t, os.WriteFile(filepath.Join(root, "daemon-owner"), []byte(strconv.Itoa(os.Getpid())), 0o600))
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	require.NoError(t, runDaemonStart(cmd, nil))
}

const firstSearchNeedle = "B4FirstSearchNeedle"

type firstSearchDaemon struct {
	root, cwd, log string
	pid            int
	finished       chan error
}

func startFirstSearchDaemon(t *testing.T, root, cwd, run string) *firstSearchDaemon {
	t.Helper()
	log := filepath.Join(root, run+".log")
	out, err := os.Create(log)
	require.NoError(t, err)
	defer out.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestFirstSearchOwnedDaemon$", "-test.count=1")
	// The owned test installs the mutable fixture config after TestMain snapshots
	// its inherited user state. Do not fingerprint the live config as ambient.
	cmd.Env = append(os.Environ(), firstSearchFixtureEnv+"="+root, "GORTEX_TELEMETRY=0", "XDG_CONFIG_HOME="+filepath.Join(root, "ambient-config"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr, cmd.Stdout = out, out
	require.NoError(t, cmd.Start())
	d := &firstSearchDaemon{root: root, cwd: cwd, log: log, pid: cmd.Process.Pid, finished: make(chan error, 1)}
	go func() { d.finished <- cmd.Wait() }()
	t.Cleanup(func() {
		if d.finished != nil {
			_ = syscall.Kill(-d.pid, syscall.SIGKILL)
			select {
			case <-d.finished:
			case <-time.After(5 * time.Second):
				t.Error("owned first-search daemon did not join")
			}
		}
		if t.Failed() {
			t.Log(d.logs())
		}
	})
	return d
}

func (d *firstSearchDaemon) logs() string {
	b, _ := os.ReadFile(d.log)
	return string(b)
}

func (d *firstSearchDaemon) awaitLog(t *testing.T, message string) {
	t.Helper()
	require.Eventually(t, func() bool { return strings.Contains(d.logs(), message) }, 15*time.Second, 10*time.Millisecond, "missing daemon event: %s", message)
}

func (d *firstSearchDaemon) stop(t *testing.T) {
	t.Helper()
	ctl, err := daemon.DialToWithDeadline(filepath.Join(d.root, "s"), daemon.Handshake{Mode: daemon.ModeControl}, time.Now().Add(time.Second))
	require.NoError(t, err)
	defer ctl.Close()
	_, err = ctl.ControlWithTimeout(daemon.ControlShutdown, nil, 5*time.Second)
	require.NoError(t, err)
	select {
	case err := <-d.finished:
		d.finished = nil
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("owned first-search daemon did not stop")
	}
	require.NoFileExists(t, filepath.Join(d.root, "s"))
}

func (d *firstSearchDaemon) session(t *testing.T) *daemon.Client {
	t.Helper()
	c, err := daemon.DialToWithDeadline(filepath.Join(d.root, "s"), daemon.Handshake{Mode: daemon.ModeMCP, CWD: d.cwd, Tools: "facade-v1", ToolsMode: "hide"}, time.Now().Add(time.Second))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	init := migrationSocketFrame(t, c, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","clientInfo":{"name":"first-search","version":"1"}}}`, 1)
	require.NotContains(t, init, "error")
	require.NoError(t, c.WriteMCPFrame([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)))
	list := migrationSocketFrame(t, c, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, 2)
	require.NotContains(t, list, "error")
	var names []any
	for _, tool := range list["result"].(map[string]any)["tools"].([]any) {
		names = append(names, tool.(map[string]any)["name"])
	}
	require.Contains(t, names, "search")
	require.NotContains(t, names, "search_symbols")
	return c
}

func callFirstSearch(t *testing.T, c *daemon.Client, args map[string]any) (map[string]any, map[string]any) {
	t.Helper()
	result, text := firstSearchReply(t, c, args)
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &body), "%s", text)
	return result, body
}

func firstSearchReply(t *testing.T, c *daemon.Client, args map[string]any) (map[string]any, string) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "search", "arguments": args}})
	require.NoError(t, err)
	reply := migrationSocketFrame(t, c, string(b), 3)
	result, ok := reply["result"].(map[string]any)
	require.True(t, ok, "not an MCP tool result: %#v", reply)
	content := result["content"].([]any)
	require.NotEmpty(t, content)
	return result, content[0].(map[string]any)["text"].(string)
}

type firstSearchAttribution struct{ workspace, project any }

func requireFirstSearchRow(t *testing.T, c *daemon.Client, args map[string]any, checkout, headID string, want firstSearchAttribution) firstSearchAttribution {
	t.Helper()
	result, body := callFirstSearch(t, c, args)
	require.NotEqual(t, true, result["isError"], "%#v", body)
	require.IsType(t, []any{}, body["results"], "%#v", body)
	rows := body["results"].([]any)
	require.Len(t, rows, 1)
	row := rows[0].(map[string]any)
	require.Equal(t, "a/probe.go::B4FirstSearchNeedle", row["id"])
	require.Equal(t, "a/probe.go", row["file_path"])
	require.Equal(t, filepath.Join(checkout, "probe.go"), row["absolute_file_path"])
	require.Equal(t, firstSearchNeedle, row["name"])
	require.Equal(t, "function", row["kind"])
	require.Equal(t, float64(3), row["start_line"])
	require.Equal(t, "repo:a", result["_meta"].(map[string]any)["scope_applied"])
	got := firstSearchAttribution{row["workspace_id"], row["project_id"]}
	if headID == "" {
		require.NotContains(t, body, "freshness")
		require.Equal(t, firstSearchAttribution{"a", "a"}, got)
		return got
	}
	require.Equal(t, want.workspace, got.workspace, "workspace_id")
	require.Equal(t, want.project, got.project, "project_id")
	requireFirstSearchRiders(t, body, headID)
	return got
}

func requireFirstSearchRiders(t *testing.T, body map[string]any, headID string) {
	t.Helper()
	require.Equal(t, map[string]any{"head_id": headID, "stage": "search", "pending": []any{}}, body["freshness"])
	require.Equal(t, map[string]any{"profile": "full"}, body["index"])
}

func firstSearchPayload(t *testing.T, c *daemon.Client, args map[string]any, headID string) string {
	t.Helper()
	result, body := callFirstSearch(t, c, args)
	require.NotEqual(t, true, result["isError"], "%#v", body)
	if headID != "" {
		requireFirstSearchRiders(t, body, headID)
		delete(body, "freshness")
		delete(body, "index")
	}
	payload, err := json.Marshal(body)
	require.NoError(t, err)
	return string(payload)
}

func requireFirstSearchRefusal(t *testing.T, c *daemon.Client, args map[string]any, code string) {
	t.Helper()
	result, body := callFirstSearch(t, c, args)
	require.Equal(t, true, result["isError"], "expected %s, got %#v", code, body)
	require.Equal(t, code, body["error_code"])
	for _, key := range []string{"results", "freshness", "head_id", "next_cursor", "not_modified"} {
		require.NotContains(t, body, key)
	}
}

// Snapshot the logical Native source nodes and edges without changing the
// daemon's SQLite journal or depending on its physical layout.
func firstSearchNativeRows(t *testing.T, root string) []string {
	t.Helper()
	uri := url.URL{Scheme: "file", Path: filepath.Join(root, "store.sqlite"), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.QueryContext(t.Context(), `
		SELECT json_array(id, kind, file_path, start_line, repo_prefix, workspace_id, project_id)
		FROM nodes WHERE view_gen = 0 AND repo_prefix = 'a'
		UNION ALL
		SELECT json_array(from_id, to_id, kind, file_path, line)
		FROM edges WHERE view_gen = 0 AND file_path = 'a/probe.go'
		ORDER BY 1`)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var row string
		require.NoError(t, rows.Scan(&row))
		out = append(out, row)
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, out)
	return out
}

func firstSearchGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	opts := []string{"-C", root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}
	b, err := exec.Command("git", append(opts, args...)...).CombinedOutput()
	require.NoError(t, err, "%s", b)
	return strings.TrimSpace(string(b))
}

func TestDaemonRebuildStateLocation(t *testing.T) {
	parentData, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	root := filepath.Join(parentData, "gortex", "checkout")
	require.NoError(t, os.MkdirAll(root, 0o700))
	firstSearchGit(t, root, "init", "-q", "-b", "main")
	firstSearchGit(t, root, "commit", "-q", "--allow-empty", "-m", "fixture")
	outside := t.TempDir()
	for _, tc := range []struct {
		name, data string
		refused    bool
	}{
		{"inside", filepath.Join(root, "private"), true},
		{"outside", outside, false},
		{"direct_parent", parentData, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", tc.data)
			route, _, leases, err := openDaemonRebuildRoute(t.Context(), root)
			if route != nil {
				t.Cleanup(func() { require.NoError(t, route.Stop()) })
			}
			if tc.refused {
				require.ErrorContains(t, err, "state must be outside")
				require.NoDirExists(t, tc.data)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, route)
			require.DirExists(t, leases)
			rel, err := filepath.Rel(pathkey.CanonicalPath(tc.data), leases)
			require.NoError(t, err)
			require.True(t, filepath.IsLocal(rel), "leases escaped the test-owned state directory: %s", leases)
		})
	}
}

func TestDaemonRebuildRouteOutsideCheckout(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	state := platform.DataDir()
	for _, tc := range []struct {
		name, root string
		refused    bool
	}{
		{"route_parent", filepath.Join(state, "rebuild"), true},
		{"beside_route_parent", filepath.Join(state, "checkout"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.MkdirAll(tc.root, 0o700))
			firstSearchGit(t, tc.root, "init", "-q", "-b", "main")
			firstSearchGit(t, tc.root, "commit", "-q", "--allow-empty", "-m", "fixture")
			route, _, leases, err := openDaemonRebuildRoute(t.Context(), pathkey.CanonicalExistingRoot(tc.root))
			if route != nil {
				t.Cleanup(func() { require.NoError(t, route.Stop()) })
			}
			if tc.refused {
				require.EqualError(t, err, "rebuild route state must be outside the selected checkout")
				require.Nil(t, route)
				entries, err := os.ReadDir(tc.root)
				require.NoError(t, err)
				require.Len(t, entries, 1, "refused route wrote into the checkout")
				require.Equal(t, ".git", entries[0].Name())
				return
			}
			require.NoError(t, err)
			require.NotNil(t, route)
			require.DirExists(t, leases)
		})
	}
}

func TestDaemonRebuildStartsOnlyRegisteredRoot(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "a", "b")
	for _, entry := range f.state.configManager.Global().Repos {
		_, err := f.mi.TrackRepo(entry)
		require.NoError(t, err)
	}
	a := f.mi.GetMetadata("a").RootPath
	keyA, keyB := pathkey.CanonicalExistingRoot(a), pathkey.CanonicalExistingRoot(f.mi.GetMetadata("b").RootPath)
	for _, tc := range []struct {
		name, prefix, refusal string
		loadErr               error
	}{
		{"matching_metadata", "a", "", nil},
		{"missing_metadata", "missing", "metadata missing", nil},
		{"different_root", "b", "does not match", nil},
		{"load_error", "a", "test load failure", errors.New("test load failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.WarnLevel)
			logger := zap.New(core)
			// An attempted open stops at ObserveRebuildCheckout: these indexed roots have no Git metadata.
			f.state.rebuild = newDaemonRebuildRoutes(&config.GlobalConfig{Repos: []config.RepoEntry{
				{Path: keyA, RebuildFull: true}, {Path: keyB, RebuildFull: true},
			}})
			f.state.startRegisteredRebuildRoute(t.Context(), a, tc.prefix, tc.loadErr, logger)
			// Observe the startup attempt before shutdown cancels an open.
			f.state.rebuild.workers.Wait()
			f.state.rebuild.stop(logger)
			_, pinErr := f.state.rebuild.pin(t.Context(), keyA)
			if tc.refusal == "" {
				require.Error(t, f.state.rebuild.selected[keyA].openErr, "matching checkout should have attempted to open")
				return
			}
			require.ErrorIs(t, pinErr, store_pebble.ErrStaleBase)
			require.NoError(t, f.state.rebuild.selected[keyA].openErr, "rejected checkout must not start")
			require.NoError(t, f.state.rebuild.selected[keyB].openErr, "mismatched metadata must not start the other root")
			entries := logs.FilterMessage("daemon: skipped checked rebuild route start").All()
			require.Len(t, entries, 1, "expected the skip diagnostic; no route should start")
			require.Equal(t, a, entries[0].ContextMap()["root"])
			require.Contains(t, entries[0].ContextMap()["error"], tc.refusal)
		})
	}
}

func TestDaemonRebuildStartAfterWALRetry(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "a")
	f.state.configManager.Global().Repos[0].RebuildFull = true
	f.state.rebuild = newDaemonRebuildRoutes(f.state.configManager.Global())
	stubLoads(t, func(ctx context.Context, entry config.RepoEntry, call int, real func(context.Context) (string, error)) (string, error) {
		if call == 1 {
			return "reconcile", walRefusal(entry)
		}
		return real(ctx)
	})
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	watcher, _ := warmupDaemonStateContext(t.Context(), f.state, logger, func() {}, nil)
	if watcher != nil {
		t.Cleanup(func() { _ = watcher.Stop() })
	}
	f.state.rebuild.stop(logger)
	require.Empty(t, logs.FilterMessage("daemon: skipped checked rebuild route start").All())
	a := pathkey.CanonicalExistingRoot(f.repos["a"])
	require.Error(t, f.state.rebuild.selected[a].openErr, "retry should attempt to open the non-Git fixture")
}

func TestDaemonRebuildStartCancelled(t *testing.T) {
	f := newWarmupWALRetryFixture(t, "a")
	f.state.configManager.Global().Repos[0].RebuildFull = true
	f.state.rebuild = newDaemonRebuildRoutes(f.state.configManager.Global())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	f.state.startRegisteredRebuildRoute(ctx, f.repos["a"], "a", ctx.Err(), logger)
	entries := logs.FilterMessage("daemon: checked rebuild route start cancelled").All()
	require.Len(t, entries, 1)
	require.Equal(t, f.repos["a"], entries[0].ContextMap()["root"])
	require.Empty(t, logs.FilterLevelExact(zap.WarnLevel).All())
}

func TestRebuildB4FirstSearch(t *testing.T) {
	root, err := filepath.EvalSymlinks(testenv.ShortTempDir(t))
	require.NoError(t, err)
	for key, value := range migrationProxyOwnedEnv(root) {
		t.Setenv(key, value)
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "test-owner"), []byte(strconv.Itoa(os.Getpid())), 0o600))
	a := filepath.Join(root, "a")
	cwd := filepath.Join(a, "nested")
	require.NoError(t, os.MkdirAll(cwd, 0o700))
	t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "1")
	t.Setenv("GORTEX_ASYNC_CONTRACTS", "1")
	require.NoError(t, os.WriteFile(filepath.Join(a, "go.mod"), []byte("module example.invalid/b4first\n\ngo 1.23\n\nrequire example.invalid/b4fixturelib v1.0.0\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(a, "external.go"), []byte(`package b4first
import (
	"fmt"
	"os/exec"
	lib "example.invalid/b4fixturelib"
)
func CallExternal() { lib.Send(); fmt.Println("fixture"); _ = exec.Command("fixture") }
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(a, "probe.go"), []byte("package b4first\n\nfunc B4FirstSearchNeedle() int { return 42 }\nfunc FixtureCursorAlpha() {}\nfunc FixtureCursorBeta() {}\n"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(a, "internal"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(a, "internal", "path.go"), []byte("package internal\n\nfunc B4FirstPathNeedle() {}\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(a, "route.go"), []byte("package b4first\n\ntype B4Request struct {\n\tg.Meta `path:\"/b4-parity\" method:\"GET\"`\n}\n"), 0o600))
	git := func(args ...string) string { return firstSearchGit(t, a, args...) }
	git("init", "-q", "-b", "b4-fixture")
	git("add", ".")
	git("commit", "-q", "-m", "fixture")
	require.Equal(t, "refs/heads/b4-fixture", git("symbolic-ref", "HEAD"))
	commit := git("rev-parse", "--verify", "HEAD^{commit}")
	require.NoError(t, os.WriteFile(filepath.Join(root, "repo.yaml"), []byte("semantic:\n  enabled: false\n"), 0o600))
	global := config.DefaultGlobalConfigPath()
	require.NoError(t, os.MkdirAll(filepath.Dir(global), 0o700))
	cfg := fmt.Sprintf("repos:\n  - path: %q\n    name: a\n", a)
	require.NoError(t, os.WriteFile(global, []byte(cfg), 0o600))
	search := map[string]any{"operation": "symbols", "query": firstSearchNeedle, "assist": "off", "format": "json"}
	externalSearch := map[string]any{"operation": "symbols", "query": "b4fixturelib name:example.invalid/b4fixturelib", "kind": "module", "assist": "off", "format": "json"}
	externalRows := func(t *testing.T, c *daemon.Client) []any {
		t.Helper()
		result, body := callFirstSearch(t, c, externalSearch)
		require.NotEqual(t, true, result["isError"], "%#v", body)
		require.IsType(t, []any{}, body["results"], "%#v", body)
		rows := body["results"].([]any)
		require.Len(t, rows, 1)
		return rows
	}
	stubs := []struct {
		name, query, kind, id string
		visible               bool
	}{
		{"module", "b4fixturelib name:b4fixturelib", "module", "module::go:example.invalid/b4fixturelib", false},
		{"dep_symbol", "Send name:Send", "function", "dep::example.invalid/b4fixturelib::Send", false},
		{"stdlib_symbol", "Println name:Println", "function", "a::stdlib::fmt::Println", true},
		{"stdlib_module", "fmt name:fmt", "module", "a::module::go:fmt", true},
		{"stdlib_module_supplement", "mt name:fmt", "module", "a::module::go:fmt", true},
		{"stdlib_module_name_only", "name:fmt", "module", "a::module::go:fmt", true},
		{"process_capability", "name:exec.Command", "string", "string::process::exec.Command", false},
	}
	stubPayload := func(t *testing.T, c *daemon.Client, query, kind, headID string) string {
		t.Helper()
		return firstSearchPayload(t, c, map[string]any{"operation": "symbols", "query": query, "kind": kind, "repo": "a", "assist": "off", "format": "json"}, headID)
	}
	nativeStubs := make(map[string]string)
	pathsToSearch := []string{"a/internal", "internal"}
	pathPayload := func(t *testing.T, c *daemon.Client, path, headID string) []byte {
		t.Helper()
		args := map[string]any{"operation": "symbols", "query": "B4FirstPathNeedle path:" + path, "assist": "off", "format": "json"}
		result, body := callFirstSearch(t, c, args)
		require.NotEqual(t, true, result["isError"], "%#v", body)
		require.Equal(t, "repo:a", result["_meta"].(map[string]any)["scope_applied"])
		if headID != "" {
			requireFirstSearchRiders(t, body, headID)
			// The checked route alone adds publication metadata.
			delete(body, "freshness")
			delete(body, "index")
		}
		canonical, err := json.Marshal(body)
		require.NoError(t, err)
		return canonical
	}
	nativePath := make(map[string][]byte)
	contractSearch := map[string]any{"operation": "symbols", "query": "name:dep::example.invalid/b4fixturelib", "assist": "off", "format": "json"}
	var nativeContractResults any
	var nativeExternal []any
	var nativeAttribution firstSearchAttribution
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(root, "w"), Net: "unix"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	d := startFirstSearchDaemon(t, root, cwd, "switch")
	d.awaitLog(t, `"msg":"daemon: warmup step complete","step":"workspace_backfill_after_derived"`)
	c := d.session(t)
	if !t.Run("native_default_off", func(t *testing.T) {
		nativeAttribution = requireFirstSearchRow(t, c, search, a, "", firstSearchAttribution{})
		nativeExternal = externalRows(t, c)
		for _, stub := range stubs {
			payload := stubPayload(t, c, stub.query, stub.kind, "")
			id := `"id":"` + stub.id + `"`
			if stub.visible {
				require.Contains(t, payload, id)
			} else {
				require.NotContains(t, payload, id)
			}
			nativeStubs[stub.name] = payload
		}
		result, body := callFirstSearch(t, c, contractSearch)
		require.NotEqual(t, true, result["isError"], "%#v", body)
		nativeContractResults = body["results"]
		require.Empty(t, nativeContractResults, "ordinary Native search must not expose stored contract rows")
		row := nativeExternal[0].(map[string]any)
		require.Equal(t, "external-call::dep::example.invalid/b4fixturelib", row["id"])
		for _, key := range []string{"repo", "repo_prefix", "workspace_id", "project_id"} {
			require.NotContains(t, row, key)
		}
		for _, path := range pathsToSearch {
			payload := pathPayload(t, c, path, "")
			require.Contains(t, string(payload), `"id":"a/internal/path.go::B4FirstPathNeedle"`)
			if path == "a/internal" {
				require.Contains(t, string(payload), `"filters_relaxed":true`)
			} else {
				require.NotContains(t, string(payload), `"filters_relaxed"`)
			}
			nativePath[path] = payload
		}
	}) {
		return
	}
	nativeRows := firstSearchNativeRows(t, root)
	require.NoError(t, os.WriteFile(global, []byte(cfg+"    rebuild_full: true\n"), 0o600))
	fixture := switchFixture{root: root}
	require.True(t, fixture.reload(t).OK)
	serving := func(t *testing.T) []string {
		t.Helper()
		paths, err := filepath.Glob(filepath.Join(platform.DataDir(), "rebuild", "*", "*", "publication-id"))
		require.NoError(t, err)
		return paths
	}
	if !t.Run("selected_unpublished", func(t *testing.T) {
		require.NoError(t, listener.SetDeadline(time.Now().Add(10*time.Second)))
		worker, err := listener.AcceptUnix()
		require.NoError(t, err, "%s", d.logs())
		defer worker.Close()
		require.NoError(t, worker.SetDeadline(time.Now().Add(5*time.Second)))
		lease, err := bufio.NewReader(worker).ReadString('\n')
		require.NoError(t, err)
		require.Contains(t, lease, "/leases/")
		require.Empty(t, serving(t), "serving publication before worker release")
		requireFirstSearchRefusal(t, c, search, "not_published")
		require.Equal(t, nativeRows, firstSearchNativeRows(t, root))
		_, err = worker.Write([]byte{1})
		require.NoError(t, err)
	}) {
		return
	}
	d.awaitLog(t, "daemon: checked rebuild route ready")
	paths := serving(t)
	require.Len(t, paths, 1, "one checked serving head after worker join")
	sidecar := paths[0]
	ref, err := os.ReadFile(sidecar)
	require.NoError(t, err)
	lines := strings.Split(string(ref), "\n")
	require.Len(t, lines, 3)
	head := filepath.Dir(sidecar)
	require.Regexp(t, `^[a-f0-9]{32}$`, lines[0])
	require.NotEqual(t, strings.Repeat("0", 32), lines[0])
	require.Regexp(t, `^[a-f0-9]{64}$`, lines[1])
	require.NotEqual(t, lines[1], lines[0])
	require.NotEqual(t, strings.ReplaceAll(filepath.Base(head), "-", ""), lines[0])
	if !t.Run("checked_full", func(t *testing.T) { requireFirstSearchRow(t, c, search, a, lines[0], nativeAttribution) }) {
		return
	}
	t.Run("external_call", func(t *testing.T) {
		require.Equal(t, nativeExternal, externalRows(t, c))
	})
	for _, stub := range stubs {
		t.Run(stub.name, func(t *testing.T) {
			require.Equal(t, nativeStubs[stub.name], stubPayload(t, c, stub.query, stub.kind, lines[0]))
		})
	}
	t.Run("contract_scope", func(t *testing.T) {
		result, body := callFirstSearch(t, c, contractSearch)
		require.NotEqual(t, true, result["isError"], "%#v", body)
		require.Equal(t, lines[0], body["freshness"].(map[string]any)["head_id"])
		require.Equal(t, nativeContractResults, body["results"])
		required := map[string]any{"operation": "symbols", "query": "b4fixturelib", "kind": "contract", "assist": "off", "format": "json"}
		result, body = callFirstSearch(t, c, required)
		require.Equal(t, true, result["isError"])
		require.Equal(t, "unsupported", body["error_code"])
		require.NotContains(t, body, "results")
	})
	for _, path := range pathsToSearch {
		t.Run("inline_path/"+path, func(t *testing.T) {
			require.Equal(t, string(nativePath[path]), string(pathPayload(t, c, path, lines[0])))
		})
	}
	t.Run("debug_ids", func(t *testing.T) {
		for _, offset := range []int{0, 1} {
			t.Run(strconv.Itoa(offset), func(t *testing.T) {
				args := map[string]any{"operation": "symbols", "query": "FixtureCursor", "assist": "off", "format": "json", "debug": true, "limit": 1, "offset": offset}
				result, body := callFirstSearch(t, c, args)
				require.NotEqual(t, true, result["isError"], "%#v", body)
				rows, ranks := body["results"].([]any), body["rerank"].([]any)
				require.Len(t, rows, 1)
				require.Len(t, ranks, 1)
				want, got := rows[0].(map[string]any)["id"], ranks[0].(map[string]any)["id"]
				require.Equal(t, want, got, "debug row wire ID at offset %d", offset)
			})
		}
	})
	if !t.Run("after_disable_reload", func(t *testing.T) {
		require.NoError(t, os.WriteFile(global, []byte(cfg), 0o600))
		require.True(t, fixture.reload(t).OK)
		require.Equal(t, nativeRows, firstSearchNativeRows(t, root))
		for _, path := range pathsToSearch {
			require.Equal(t, nativePath[path], pathPayload(t, c, path, ""), "Native route for %q", path)
		}
		require.NoError(t, os.WriteFile(global, []byte(cfg+"    rebuild_full: true\n"), 0o600))
		require.True(t, fixture.reload(t).OK)
		require.Eventually(t, func() bool {
			return strings.Count(d.logs(), "daemon: checked rebuild route ready") == 2
		}, 15*time.Second, 10*time.Millisecond)
		requireFirstSearchRow(t, c, search, a, lines[0], nativeAttribution)
	}) {
		return
	}
	t.Run("failed_open", func(t *testing.T) {
		cursorSearch := map[string]any{"operation": "symbols", "query": "FixtureCursor", "assist": "off", "format": "json", "limit": 1}
		first, body := callFirstSearch(t, c, cursorSearch)
		require.NotEqual(t, true, first["isError"], "%#v", body)
		require.NotEmpty(t, body["next_cursor"], "%#v", body)
		cursorSearch["cursor"] = body["next_cursor"]
		response, page := callFirstSearch(t, c, cursorSearch)
		require.NotEqual(t, true, response["isError"], "%#v", page)
		require.Len(t, page["results"], 1)
		_, replay := callFirstSearch(t, c, cursorSearch)
		require.Equal(t, page, replay)
		if !t.Run("warm", func(t *testing.T) {
			require.NoError(t, os.Rename(sidecar, sidecar+".held"))
			t.Cleanup(func() { require.NoError(t, os.Rename(sidecar+".held", sidecar)) })
			requireFirstSearchRefusal(t, d.session(t), search, "read_error")
			requireFirstSearchRefusal(t, c, search, "read_error")
			t.Run("cursor", func(t *testing.T) { requireFirstSearchRefusal(t, c, cursorSearch, "read_error") })
		}) {
			return
		}
		requireFirstSearchRow(t, c, search, a, lines[0], nativeAttribution)
		d.stop(t)
		if !t.Run("cold", func(t *testing.T) {
			backup := filepath.Join(root, "saved-head")
			require.NoError(t, os.Rename(head, backup))
			t.Cleanup(func() {
				if _, err := os.Stat(head); err == nil {
					require.NoError(t, os.RemoveAll(head))
				}
				require.NoError(t, os.Rename(backup, head))
			})
			require.NoError(t, os.Mkdir(head, 0o700))
			cold := startFirstSearchDaemon(t, root, cwd, "cold")
			cold.awaitLog(t, "daemon: graph queryable")
			cold.awaitLog(t, "daemon: checked rebuild route failed")
			require.Contains(t, cold.logs(), "does not exist")
			requireFirstSearchRefusal(t, cold.session(t), search, "read_error")
			cold.stop(t)
		}) {
			return
		}
		restored := startFirstSearchDaemon(t, root, cwd, "restored")
		restored.awaitLog(t, "daemon: graph queryable")
		restored.awaitLog(t, "daemon: checked rebuild route ready")
		requireFirstSearchRow(t, restored.session(t), search, a, lines[0], nativeAttribution)
		restored.stop(t)
		require.Equal(t, []string{sidecar}, serving(t))
		again, err := os.ReadFile(sidecar)
		require.NoError(t, err)
		require.Equal(t, ref, again)
		require.Equal(t, nativeRows, firstSearchNativeRows(t, root))
		require.Equal(t, commit, git("rev-parse", "--verify", "HEAD^{commit}"))
		require.Empty(t, git("status", "--porcelain"))
	})
	t.Run("contract_opt_out", func(t *testing.T) {
		if d.finished != nil {
			d.stop(t)
		}
		t.Setenv("GORTEX_ASYNC_CONTRACTS", "0")
		require.NoError(t, os.WriteFile(global, []byte(cfg), 0o600))
		native := startFirstSearchDaemon(t, root, cwd, "native-opt-out")
		native.awaitLog(t, `"msg":"daemon: warmup step complete","step":"workspace_backfill_after_derived"`)
		nativeSession := native.session(t)
		want := firstSearchPayload(t, nativeSession, contractSearch, "")
		require.Contains(t, want, `"id":"dep::example.invalid/b4fixturelib","kind":"contract"`)
		routeSearch := map[string]any{"operation": "symbols", "query": "name:b4-parity", "assist": "off", "format": "json"}
		route := firstSearchPayload(t, nativeSession, routeSearch, "")
		native.stop(t)
		require.NoError(t, os.WriteFile(global, []byte(cfg+"    rebuild_full: true\n"), 0o600))
		full := startFirstSearchDaemon(t, root, cwd, "full-opt-out")
		full.awaitLog(t, "daemon: checked rebuild route ready")
		require.Equal(t, want, firstSearchPayload(t, full.session(t), contractSearch, lines[0]))
		t.Run("extractor_route", func(t *testing.T) {
			require.Contains(t, route, `"id":"a/route::goframe::GET::/b4-parity","kind":"contract"`)
			require.Equal(t, route, firstSearchPayload(t, full.session(t), routeSearch, lines[0]))
		})
		full.stop(t)
	})
}

func TestDaemonRebuildStopClosesOpenedRoutes(t *testing.T) {
	root := pathkey.CanonicalExistingRoot(t.TempDir())
	firstSearchGit(t, root, "init", "-q", "-b", "main")
	firstSearchGit(t, root, "commit", "-q", "--allow-empty", "-m", "fixture")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	route, _, _, err := openDaemonRebuildRoute(t.Context(), root)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, route.Stop()) })
	routes := &daemonRebuildRoutes{selected: map[string]*daemonRebuildRoute{root: {route: route}}}
	routes.stop(zap.NewNop())
	_, err = route.Start(t.Context(), func(context.Context) (store_pebble.RouteCheckoutIdentity, error) {
		return store_pebble.RouteCheckoutIdentity{}, errors.New("closed route unexpectedly admitted Start")
	}, func(context.Context, func(store_pebble.Witness, store_pebble.RouteWorker) error) error { return nil })
	require.ErrorIs(t, err, store_pebble.ErrStaleBase, "stopping the daemon closes its checked route")
}

func TestDaemonRebuildPinPreservesObservationError(t *testing.T) {
	root := pathkey.CanonicalExistingRoot(t.TempDir())
	firstSearchGit(t, root, "init", "-q", "-b", "main")
	firstSearchGit(t, root, "commit", "-q", "--allow-empty", "-m", "fixture")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	route, _, _, err := openDaemonRebuildRoute(t.Context(), root)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, route.Stop()) })
	routes := &daemonRebuildRoutes{selected: map[string]*daemonRebuildRoute{root: {route: route}}}
	require.NoError(t, os.RemoveAll(filepath.Join(root, ".git")))
	_, err = routes.pin(t.Context(), root)
	require.ErrorContains(t, err, "missing selected checkout marker")
}

func TestDaemonRebuildLeasePathError(t *testing.T) {
	root := pathkey.CanonicalExistingRoot(t.TempDir())
	firstSearchGit(t, root, "init", "-q", "-b", "main")
	firstSearchGit(t, root, "commit", "-q", "--allow-empty", "-m", "fixture")
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	routeDir := filepath.Join(platform.DataDir(), "rebuild", fmt.Sprintf("%x", sha256.Sum256([]byte(root))))
	require.NoError(t, os.MkdirAll(routeDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(routeDir, "leases"), nil, 0o600))
	route, _, _, err := openDaemonRebuildRoute(t.Context(), root)
	if route != nil {
		t.Cleanup(func() { require.NoError(t, route.Stop()) })
	}
	require.ErrorAs(t, err, new(*os.PathError))
}

func TestDaemonRebuildPinRetainsOpenError(t *testing.T) {
	root := t.TempDir()
	fault := errors.New("rebuild open fault")
	routes := &daemonRebuildRoutes{selected: map[string]*daemonRebuildRoute{root: {openErr: fault}}}
	_, err := routes.pin(t.Context(), root)
	require.ErrorIs(t, err, fault)
}

func TestDaemonRebuildStartAndPinFaultBoundaries(t *testing.T) {
	log, logs := observer.New(zap.DebugLevel)
	logger := zap.New(log)
	root := pathkey.CanonicalExistingRoot(t.TempDir())
	entry := &daemonRebuildRoute{}
	routes := &daemonRebuildRoutes{selected: map[string]*daemonRebuildRoute{root: entry}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	routes.start(ctx, root, config.IndexConfig{}, logger)
	routes.workers.Wait()
	require.NoError(t, entry.openErr, "a canceled start must not attempt to open")
	_, err := routes.pin(t.Context(), filepath.Join(root, "not-selected"))
	require.NoError(t, err, "an unselected root has an empty successful pin")
	routes.start(t.Context(), root, config.IndexConfig{}, logger)
	routes.workers.Wait()
	require.ErrorContains(t, entry.openErr, "missing selected checkout marker")
	require.Len(t, logs.FilterMessage("daemon: checked rebuild route failed").All(), 1)
	require.Empty(t, logs.FilterMessage("daemon: checked rebuild route ready").All())
}

func TestDaemonRebuildRoutesKeepAllOptIns(t *testing.T) {
	require.Nil(t, newDaemonRebuildRoutes(nil))
	a := pathkey.CanonicalExistingRoot(t.TempDir())
	b := pathkey.CanonicalExistingRoot(t.TempDir())
	routes := newDaemonRebuildRoutes(&config.GlobalConfig{Repos: []config.RepoEntry{
		{Path: a, RebuildFull: true},
		{Path: b, RebuildFull: true},
	}})
	require.Contains(t, routes.selected, a)
	require.Contains(t, routes.selected, b)
}

func TestDaemonRebuildStartReportsWorkerFailureAfterOpening(t *testing.T) {
	root := pathkey.CanonicalExistingRoot(t.TempDir())
	firstSearchGit(t, root, "init", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(root, "probe.go"), []byte("package probe\n"), 0o600))
	firstSearchGit(t, root, "add", "probe.go")
	firstSearchGit(t, root, "commit", "-q", "-m", "fixture")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	// Select the test binary's worker entry point, but make it refuse the lease
	// immediately. That separates successful route open from worker failure.
	t.Setenv(firstSearchFixtureEnv, t.TempDir())
	entry := &daemonRebuildRoute{}
	routes := &daemonRebuildRoutes{selected: map[string]*daemonRebuildRoute{root: entry}}
	log, logs := observer.New(zap.DebugLevel)
	logger := zap.New(log)
	t.Cleanup(func() { routes.stop(logger) })
	routes.start(t.Context(), root, config.IndexConfig{}, logger)
	routes.workers.Wait()
	require.NoError(t, entry.openErr)
	require.NotNil(t, entry.route)
	require.Len(t, logs.FilterMessage("daemon: checked rebuild route failed").All(), 1)
	require.Empty(t, logs.FilterMessage("daemon: checked rebuild route ready").All())
}

func TestDaemonRebuildOpenRefusesExecutableLookupError(t *testing.T) {
	root := pathkey.CanonicalExistingRoot(t.TempDir())
	firstSearchGit(t, root, "init", "-q", "-b", "main")
	firstSearchGit(t, root, "commit", "-q", "--allow-empty", "-m", "fixture")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	fault := errors.New("executable lookup fault")
	restore := daemonRebuildExecutable
	daemonRebuildExecutable = func() (string, error) { return "", fault }
	t.Cleanup(func() { daemonRebuildExecutable = restore })
	route, _, _, err := openDaemonRebuildRoute(t.Context(), root)
	if route != nil {
		t.Cleanup(func() { require.NoError(t, route.Stop()) })
	}
	require.ErrorIs(t, err, fault)
	require.Nil(t, route, "a failed executable lookup opens no route")
}

func TestDaemonRebuildStopLogsRouteCloseError(t *testing.T) {
	root := pathkey.CanonicalExistingRoot(t.TempDir())
	firstSearchGit(t, root, "init", "-q", "-b", "main")
	firstSearchGit(t, root, "commit", "-q", "--allow-empty", "-m", "fixture")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	route, _, _, err := openDaemonRebuildRoute(t.Context(), root)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, route.Stop()) })
	fault := errors.New("route close fault")
	restore := stopDaemonRebuildRoute
	stopDaemonRebuildRoute = func(*store_pebble.LiveRoute) error { return fault }
	t.Cleanup(func() { stopDaemonRebuildRoute = restore })
	log, logs := observer.New(zap.DebugLevel)
	routes := &daemonRebuildRoutes{selected: map[string]*daemonRebuildRoute{root: {route: route}}}
	routes.stop(zap.New(log))
	closed := logs.FilterMessage("daemon: close rebuild route").All()
	require.Len(t, closed, 1)
	require.Equal(t, root, closed[0].ContextMap()["root"])
	require.Equal(t, fault.Error(), closed[0].ContextMap()["error"])
}
