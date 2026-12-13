//go:build linux || darwin

package main

import (
	"bufio"
	"database/sql"
	"encoding/json"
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
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/testenv"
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
	cmd.Env = append(os.Environ(), firstSearchFixtureEnv+"="+root, "GORTEX_TELEMETRY=0")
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
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "search", "arguments": args}})
	require.NoError(t, err)
	reply := migrationSocketFrame(t, c, string(b), 3)
	result, ok := reply["result"].(map[string]any)
	require.True(t, ok, "not an MCP tool result: %#v", reply)
	content := result["content"].([]any)
	require.NotEmpty(t, content)
	text := content[0].(map[string]any)["text"].(string)
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &body), "%s", text)
	return result, body
}

func requireFirstSearchRow(t *testing.T, c *daemon.Client, args map[string]any, checkout, headID string) {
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
	if headID == "" {
		require.NotContains(t, body, "freshness")
		return
	}
	freshness := body["freshness"].(map[string]any)
	require.Equal(t, headID, freshness["head_id"])
	require.Equal(t, "search", freshness["stage"])
	require.Equal(t, []any{}, freshness["pending"])
	require.Equal(t, "full", body["index"].(map[string]any)["profile"])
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
	require.NoError(t, os.WriteFile(filepath.Join(a, "go.mod"), []byte("module example.invalid/b4first\n\ngo 1.23\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(a, "probe.go"), []byte("package b4first\n\nfunc B4FirstSearchNeedle() int { return 42 }\nfunc FixtureCursorAlpha() {}\nfunc FixtureCursorBeta() {}\n"), 0o600))
	git := func(args ...string) string {
		t.Helper()
		opts := []string{"-C", a, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}
		b, err := exec.Command("git", append(opts, args...)...).CombinedOutput()
		require.NoError(t, err, "%s", b)
		return strings.TrimSpace(string(b))
	}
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
	if !t.Run("native_default_off", func(t *testing.T) {
		native := startFirstSearchDaemon(t, root, cwd, "native")
		native.awaitLog(t, "daemon: graph queryable")
		requireFirstSearchRow(t, native.session(t), search, a, "")
		native.stop(t)
	}) {
		return
	}
	nativeRows := firstSearchNativeRows(t, root)
	require.NoError(t, os.WriteFile(global, []byte(cfg+"    rebuild_full: true\n"), 0o600))
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(root, "w"), Net: "unix"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	d := startFirstSearchDaemon(t, root, cwd, "selected")
	d.awaitLog(t, "daemon: graph queryable")
	c := d.session(t)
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
	if !t.Run("checked_full", func(t *testing.T) { requireFirstSearchRow(t, c, search, a, lines[0]) }) {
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
		requireFirstSearchRow(t, c, search, a, lines[0])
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
		requireFirstSearchRow(t, restored.session(t), search, a, lines[0])
		restored.stop(t)
		require.Equal(t, []string{sidecar}, serving(t))
		again, err := os.ReadFile(sidecar)
		require.NoError(t, err)
		require.Equal(t, ref, again)
		require.Equal(t, nativeRows, firstSearchNativeRows(t, root))
		require.Equal(t, commit, git("rev-parse", "--verify", "HEAD^{commit}"))
		require.Empty(t, git("status", "--porcelain"))
	})
}
