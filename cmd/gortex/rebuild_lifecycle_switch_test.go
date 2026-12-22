//go:build linux || darwin

package main

import (
	"bufio"
	"database/sql"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/testenv"
)

const switchPairingDiagnostic = "rebuild Full pairing"

type switchFixture struct {
	root, a, b string
	worker     *net.UnixListener
}

func newSwitchFixture(t *testing.T) switchFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(testenv.ShortTempDir(t))
	require.NoError(t, err)
	for key, value := range migrationProxyOwnedEnv(root) {
		t.Setenv(key, value)
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "test-owner"), []byte(strconv.Itoa(os.Getpid())), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "repo.yaml"), []byte("semantic:\n  enabled: false\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Dir(config.DefaultGlobalConfigPath()), 0o700))
	f := switchFixture{root: root, a: filepath.Join(root, "a"), b: filepath.Join(root, "b")}
	for repo, source := range map[string]string{
		f.a: "package a\n\nfunc B4FirstSearchNeedle() int { return 42 }\nfunc FixtureCursorAlpha() {}\nfunc FixtureCursorBeta() {}\n",
		f.b: "package b\n\nfunc SwitchNeighbor() int { return 7 }\n",
	} {
		require.NoError(t, os.Mkdir(repo, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(repo, "probe.go"), []byte(source), 0o600))
		firstSearchGit(t, repo, "init", "-q", "-b", "main")
		firstSearchGit(t, repo, "add", ".")
		firstSearchGit(t, repo, "commit", "-q", "-m", "fixture")
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(root, "w"), Net: "unix"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	f.worker = listener
	return f
}

func (f switchFixture) configure(t *testing.T, enabled, paired bool) {
	t.Helper()
	cfg := fmt.Sprintf("repos:\n  - path: %q\n    name: a\n    rebuild_full: %t\n  - path: %q\n    name: b\n", f.a, enabled, f.b)
	if paired {
		cfg += "    workspace: a\n"
	}
	require.NoError(t, os.WriteFile(config.DefaultGlobalConfigPath(), []byte(cfg), 0o600))
}

func (f switchFixture) reload(t *testing.T) daemon.ControlResponse {
	t.Helper()
	c, err := daemon.DialToWithDeadline(filepath.Join(f.root, "s"), daemon.Handshake{Mode: daemon.ModeControl}, time.Now().Add(time.Second))
	require.NoError(t, err)
	defer c.Close()
	res, err := c.Control(daemon.ControlReload, nil)
	require.NoError(t, err)
	return res
}

func (f switchFixture) awaitWorker(t *testing.T) (*net.UnixConn, string) {
	t.Helper()
	require.NoError(t, f.worker.SetDeadline(time.Now().Add(10*time.Second)))
	worker, err := f.worker.AcceptUnix()
	require.NoError(t, err)
	t.Cleanup(func() { _ = worker.Close() })
	require.NoError(t, worker.SetDeadline(time.Now().Add(5*time.Second)))
	lease, err := bufio.NewReader(worker).ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, lease, "/leases/")
	return worker, strings.TrimSpace(lease)
}

func (f switchFixture) servingRecords(t *testing.T) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(platform.DataDir(), "rebuild", "*", "*", "publication-id"))
	require.NoError(t, err)
	return paths
}

func (f switchFixture) checkedHead(t *testing.T) string {
	t.Helper()
	paths := f.servingRecords(t)
	require.Len(t, paths, 1)
	data, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	head, _, _ := strings.Cut(string(data), "\n")
	require.Regexp(t, `^[a-f0-9]{32}$`, head)
	return head
}

func releaseSwitchWorker(t *testing.T, worker *net.UnixConn) {
	t.Helper()
	_, err := worker.Write([]byte{1})
	require.NoError(t, err)
	require.NoError(t, worker.Close())
}

type switchBuildRequest struct {
	BaseRecipe  store_pebble.HeadDigest
	Incarnation string
	Witness     store_pebble.Witness
}

func readSwitchBuildRequest(t *testing.T, lease string) switchBuildRequest {
	t.Helper()
	file, err := os.Open(filepath.Join(lease, "request"))
	require.NoError(t, err)
	defer file.Close()
	var request switchBuildRequest
	require.NoError(t, gob.NewDecoder(file).Decode(&request))
	require.NotZero(t, request.BaseRecipe)
	require.NotZero(t, request.Witness.Input)
	require.NotZero(t, request.Witness.Recipe)
	return request
}

func readSwitchPublication(t *testing.T, sidecar string, request switchBuildRequest) (store_pebble.Witness, string) {
	t.Helper()
	dir := filepath.Dir(sidecar)
	h, err := store_pebble.OpenHead(dir, request.Incarnation, store_pebble.FullProfile)
	require.NoError(t, err)
	defer func() { require.NoError(t, h.Close()) }()
	snap := h.OpenSnapshotWithPublicationID()
	defer func() { require.NoError(t, snap.Close()) }()
	witness, id, err := snap.PublicationWithID()
	require.NoError(t, err)
	require.Equal(t, store_pebble.StageSearch, witness.Stage)
	require.Equal(t, request.Witness.Version(), witness.Version())
	require.Equal(t, request.Witness.FrozenInputs, witness.FrozenInputs)
	require.NoError(t, indexer.VerifyRebuildFrozenInputs(t.Context(), dir, witness))
	return witness, fmt.Sprintf("%x", id)
}

func TestRebuildB4LifecycleSwitch(t *testing.T) {
	search := map[string]any{"operation": "symbols", "query": firstSearchNeedle, "assist": "off", "format": "json"}
	attribution := firstSearchAttribution{"a", "a"}
	ready := "daemon: checked rebuild route ready"
	nativeReady := `"msg":"daemon: warmup step complete","step":"workspace_backfill_after_derived"`
	t.Run("checked_reads", testSelectedReads)
	t.Run("native_marker", testNativeMarkerSwitch)
	t.Run("native_marker_packing", testNativeMarkerPacking)
	t.Run("enable_disable_reenable", func(t *testing.T) {
		f := newSwitchFixture(t)
		f.configure(t, false, false)
		d := startFirstSearchDaemon(t, f.root, f.a, "switch")
		d.awaitLog(t, nativeReady)
		a := d.session(t)
		bDaemon := *d
		bDaemon.cwd = f.b
		b := bDaemon.session(t)
		neighbor := map[string]any{"operation": "symbols", "query": "SwitchNeighbor", "assist": "off", "format": "json"}
		_, bRows := callFirstSearch(t, b, neighbor)
		require.Len(t, bRows["results"], 1)
		row := bRows["results"].([]any)[0].(map[string]any)
		require.Equal(t, "b/probe.go::SwitchNeighbor", row["id"])
		require.Equal(t, filepath.Join(f.b, "probe.go"), row["absolute_file_path"])
		require.NotContains(t, bRows, "freshness")
		requireFirstSearchRow(t, a, search, f.a, "", firstSearchAttribution{})
		native := firstSearchPayload(t, a, search, "")
		sqlite := firstSearchNativeRows(t, f.root)
		f.configure(t, true, false)
		require.True(t, f.reload(t).OK)
		worker, _ := f.awaitWorker(t)
		releaseSwitchWorker(t, worker)
		d.awaitLog(t, ready)
		head := f.checkedHead(t)
		requireFirstSearchRow(t, a, search, f.a, head, attribution)
		require.Equal(t, native, firstSearchPayload(t, a, search, head))
		for cycle := range 2 {
			f.configure(t, false, false)
			require.True(t, f.reload(t).OK)
			require.Equal(t, native, firstSearchPayload(t, a, search, ""))
			f.configure(t, true, false)
			require.True(t, f.reload(t).OK)
			require.Eventually(t, func() bool { return strings.Count(d.logs(), ready) == cycle+2 }, 15*time.Second, 10*time.Millisecond)
			requireFirstSearchRow(t, a, search, f.a, head, attribution)
			_, got := callFirstSearch(t, b, neighbor)
			require.Equal(t, bRows, got)
			require.Equal(t, sqlite, firstSearchNativeRows(t, f.root))
		}
		d.stop(t)
	})
	t.Run("scope_and_store_isolation", func(t *testing.T) {
		f := newSwitchFixture(t)
		f.configure(t, false, false)
		for _, repo := range []struct{ root, name, peer, callee, foreign string }{
			{f.a, "a", "b", firstSearchNeedle, "SwitchNeighbor"},
			{f.b, "b", "a", "SwitchNeighbor", firstSearchNeedle},
		} {
			require.NoError(t, os.WriteFile(filepath.Join(repo.root, "go.mod"), []byte("module example.invalid/switch/"+repo.name+"\n\ngo 1.23\n"), 0o600))
			path := filepath.Join(repo.root, "refs.go")
			src := fmt.Sprintf("package %s\n\nimport peer %q\n\nfunc SwitchLocal() int { return %s() }\nfunc SwitchForeign() int { return peer.%s() }\n", repo.name, "example.invalid/switch/"+repo.peer, repo.callee, repo.foreign)
			require.NoError(t, os.WriteFile(path, []byte(src), 0o600))
			firstSearchGit(t, repo.root, "add", ".")
			firstSearchGit(t, repo.root, "commit", "-q", "-m", "both local and foreign references")
		}
		d := startFirstSearchDaemon(t, f.root, f.a, "scope")
		d.awaitLog(t, nativeReady)
		a := d.session(t)
		bDaemon := *d
		bDaemon.cwd = f.b
		b := bDaemon.session(t)
		alias := filepath.Join(f.root, "alias-b")
		require.NoError(t, os.Symlink(f.b, alias))
		bDaemon.cwd = alias
		bAlias := bDaemon.session(t)
		byRepo := func(query, repo string) map[string]any {
			return map[string]any{"operation": "symbols", "query": query, "repo": repo, "assist": "off", "format": "json"}
		}
		wrongRoot := []struct {
			name string
			args map[string]any
		}{
			{"explicit", byRepo("Switch", "a")},
			{"inline", byRepo("Switch repo:a", "")},
		}
		for _, arm := range wrongRoot {
			result, text := firstSearchReply(t, b, arm.args)
			require.Equal(t, true, result["isError"], "%s", text)
			require.Contains(t, text, "cross-workspace queries are not permitted", "default-off requests stay with the Native scope resolver")
			require.NotContains(t, text, "selector_conflict")
		}
		f.configure(t, true, false)
		require.True(t, f.reload(t).OK)
		worker, lease := f.awaitWorker(t)
		request := readSwitchBuildRequest(t, lease)
		releaseSwitchWorker(t, worker)
		d.awaitLog(t, ready)
		requireFirstSearchRow(t, a, byRepo(firstSearchNeedle, "a"), f.a, f.checkedHead(t), attribution)
		t.Run("wrong_root", func(t *testing.T) {
			for _, arm := range wrongRoot {
				t.Run(arm.name+"_cold", func(t *testing.T) {
					requireFirstSearchRefusal(t, b, arm.args, "selector_conflict")
				})
			}
			t.Run("canonical_alias", func(t *testing.T) {
				requireFirstSearchRefusal(t, bAlias, wrongRoot[0].args, "selector_conflict")
			})
			page := byRepo("Switch", "")
			page["limit"] = 1
			res, first := callFirstSearch(t, b, page)
			require.NotEqual(t, true, res["isError"], "%#v", first)
			require.NotContains(t, first, "freshness")
			require.NotEmpty(t, first["next_cursor"])
			page["cursor"] = first["next_cursor"]
			res, next := callFirstSearch(t, b, page)
			require.NotEqual(t, true, res["isError"], "%#v", next)
			require.Len(t, next["results"], 1)
			require.NotEqual(t, first["results"], next["results"])
			for _, arm := range wrongRoot {
				t.Run(arm.name+"_warm_cursor", func(t *testing.T) {
					arm.args["limit"], arm.args["cursor"] = page["limit"], page["cursor"]
					requireFirstSearchRefusal(t, b, arm.args, "selector_conflict")
				})
			}
		})
		t.Run("mixed_explicit_and_inline", func(t *testing.T) {
			requireFirstSearchRefusal(t, a, byRepo(firstSearchNeedle+" repo:b", "a"), "mixed_repositories")
		})
		t.Run("mixed_repeated_inline", func(t *testing.T) {
			requireFirstSearchRefusal(t, a, byRepo(firstSearchNeedle+" repo:a repo:b", ""), "mixed_repositories")
		})
		result, body := callFirstSearch(t, b, byRepo("SwitchNeighbor", "b"))
		require.NotEqual(t, true, result["isError"], "%#v", body)
		require.NotContains(t, body, "freshness")
		require.Len(t, body["results"], 1)
		bNode := body["results"].([]any)[0].(map[string]any)
		require.Equal(t, "b/probe.go::SwitchNeighbor", bNode["id"])
		require.Equal(t, filepath.Join(f.b, "probe.go"), bNode["absolute_file_path"])
		aID, bID := "a/probe.go::B4FirstSearchNeedle", bNode["id"].(string)
		for _, tc := range []struct {
			client               *daemon.Client
			repo, local, foreign string
		}{
			{a, "a", aID, bID}, {b, "b", bID, aID},
		} {
			// Only symbol search is selected in this commit; these are the
			// regular graph requests, not an A/Full traversal claim.
			callSwitchWalk(t, tc.client, tc.repo+"/refs.go::SwitchLocal", tc.local, tc.foreign)
			callSwitchWalk(t, tc.client, tc.repo+"/refs.go::SwitchForeign", "", tc.foreign)
		}
		assertSwitchNativeEdges(t, f.root)
		sidecar := f.servingRecords(t)[0]
		d.stop(t)
		assertSwitchCheckedEdges(t, sidecar, request, f.checkedHead(t))
	})
	t.Run("disable_reaps_worker_before_reenable", func(t *testing.T) {
		f := newSwitchFixture(t)
		f.configure(t, true, false)
		d := startFirstSearchDaemon(t, f.root, f.a, "disable-worker")
		d.awaitLog(t, nativeReady)
		c := d.session(t)
		old, lease := f.awaitWorker(t)
		requireFirstSearchRefusal(t, c, search, "not_published")
		f.configure(t, false, false)
		require.True(t, f.reload(t).OK)
		var byteBuf [1]byte
		_, err := old.Read(byteBuf[:])
		require.ErrorIs(t, err, io.EOF, "disable must cancel the old worker")
		d.awaitLog(t, "daemon: checked rebuild route failed")
		require.NoDirExists(t, lease, "the reaped worker's lease is gone before re-enable")
		requireFirstSearchRow(t, c, search, f.a, "", firstSearchAttribution{})
		require.Empty(t, f.servingRecords(t), "the cancelled worker did not publish")
		f.configure(t, true, false)
		require.True(t, f.reload(t).OK)
		worker, newLease := f.awaitWorker(t)
		require.NotEqual(t, lease, newLease)
		releaseSwitchWorker(t, worker)
		d.awaitLog(t, ready)
		requireFirstSearchRow(t, c, search, f.a, f.checkedHead(t), attribution)
		d.stop(t)
	})
	t.Run("runtime_enable_selection_precedes_native_page", func(t *testing.T) {
		f := newSwitchFixture(t)
		f.configure(t, false, false)
		d := startFirstSearchDaemon(t, f.root, f.a, "runtime")
		d.awaitLog(t, nativeReady)
		c := d.session(t)
		args := map[string]any{"operation": "symbols", "query": "FixtureCursor", "assist": "off", "format": "json", "limit": 1}
		first, body := callFirstSearch(t, c, args)
		require.NotEqual(t, true, first["isError"], "%#v", body)
		require.NotEmpty(t, body["next_cursor"], "%#v", body)
		pageArgs := map[string]any{"operation": "symbols", "query": "FixtureCursor", "assist": "off", "format": "json", "limit": 1, "cursor": body["next_cursor"]}
		second, page := callFirstSearch(t, c, pageArgs)
		require.NotEqual(t, true, second["isError"], "%#v", page)
		require.Len(t, page["results"], 1)
		require.NotEqual(t, body["results"], page["results"])
		// This old cursor has an offset but no sequence or publication identity.
		const legacyCursor = "eyJvZmZzZXQiOjF9" // {"offset":1}
		legacyArgs := func(format string, broad bool) map[string]any {
			args := map[string]any{"operation": "symbols", "query": "FixtureCursor", "assist": "off", "limit": 1, "cursor": legacyCursor, "format": format}
			if format == "compact" {
				args["format"], args["compact"] = "json", true
			}
			if broad {
				args["repo"] = "*"
			}
			return args
		}
		formats := []string{"json", "compact", "gcx", "toon"}
		nativeLegacy := make(map[string]string, len(formats))
		for _, format := range formats {
			args := legacyArgs(format, true)
			result, text := firstSearchReply(t, c, args)
			require.NotEqual(t, true, result["isError"], "%s: %s", format, text)
			paged := page["results"].([]any)[0].(map[string]any)["name"].(string)
			initial := body["results"].([]any)[0].(map[string]any)["name"].(string)
			require.Contains(t, text, paged, format)
			require.NotContains(t, text, initial, format)
			nativeLegacy[format] = text
		}
		before := firstSearchNativeRows(t, f.root)
		f.configure(t, true, false)
		require.True(t, f.reload(t).OK)
		worker, _ := f.awaitWorker(t)
		requireFirstSearchRefusal(t, c, args, "not_published")
		requireFirstSearchRefusal(t, c, pageArgs, "not_published")
		require.Empty(t, f.servingRecords(t))
		require.Equal(t, before, firstSearchNativeRows(t, f.root))
		releaseSwitchWorker(t, worker)
		d.awaitLog(t, ready)
		result, checked := callFirstSearch(t, c, args)
		require.NotEqual(t, true, result["isError"], "%#v", checked)
		require.Equal(t, body["results"], checked["results"])
		requireFirstSearchRiders(t, checked, f.checkedHead(t))
		t.Run("selected_legacy_cursor", func(t *testing.T) {
			for _, format := range formats {
				t.Run(format, func(t *testing.T) {
					result, text := firstSearchReply(t, c, legacyArgs(format, false))
					require.Equal(t, true, result["isError"], "selected legacy cursor returned a page: %s", text)
					var refusal map[string]any
					require.NoError(t, json.Unmarshal([]byte(text), &refusal))
					require.Equal(t, "invalid_argument", refusal["error_code"])
					require.Equal(t, "search cursor query, scope, or view changed; restart the query without cursor", refusal["message"])
					require.NotContains(t, refusal, "results")
					require.NotContains(t, refusal, "next_cursor")
				})
			}
		})
		t.Run("selected_cursor_decoding_to_zero", func(t *testing.T) {
			for _, format := range formats {
				t.Run(format, func(t *testing.T) {
					args := legacyArgs(format, false)
					delete(args, "cursor")
					result, first := firstSearchReply(t, c, args)
					require.NotEqual(t, true, result["isError"], "%s", first)
					// Native serves every cursor that decodes to offset 0 as the first page,
					// malformed ones included, so the selected reply must match it.
					for _, tc := range []struct{ name, cursor string }{
						{"literal", "0"}, {"encoded", "eyJvZmZzZXQiOjB9"}, // {"offset":0}
						{"bad_encoding", "not-a-cursor"}, {"empty_object", "e30"},
						{"null_offset", "eyJvZmZzZXQiOm51bGx9"}, {"negative", "eyJvZmZzZXQiOi0xfQ"},
					} {
						t.Run(tc.name, func(t *testing.T) {
							args["cursor"] = tc.cursor
							result, text := firstSearchReply(t, c, args)
							require.NotEqual(t, true, result["isError"], "%s", text)
							require.Equal(t, first, text)
						})
					}
				})
			}
		})
		t.Run("native_legacy_cursor", func(t *testing.T) {
			for _, format := range formats {
				result, text := firstSearchReply(t, c, legacyArgs(format, true))
				require.NotEqual(t, true, result["isError"], "%s: %s", format, text)
				// Broad Native still serves the same legacy page. Opt-in adds
				// only the marker because this continuation retains A's row.
				before := nativeLegacy[format]
				switch format {
				case "json":
					require.Equal(t, before[:len(before)-1]+`,"index_backend":"native"}`, text)
				case "gcx":
					header, rows, ok := strings.Cut(before, "\n")
					require.True(t, ok)
					require.Equal(t, header+" index_backend=native\n"+rows, text)
				default:
					require.Equal(t, "index_backend: native\n"+before, text)
				}
			}
		})
		t.Run("selected_v2_cursor", func(t *testing.T) {
			pageArgs["cursor"] = checked["next_cursor"]
			require.NotEmpty(t, pageArgs["cursor"])
			result, next := callFirstSearch(t, c, pageArgs)
			require.NotEqual(t, true, result["isError"], "%#v", next)
			require.Equal(t, page["results"], next["results"])
			requireFirstSearchRiders(t, next, f.checkedHead(t))
		})
		t.Run("selected_v2_cached_reply", func(t *testing.T) {
			fresh := markerSession(t, d, f.a)
			_, body := callFirstSearch(t, fresh, args)
			requireFirstSearchRiders(t, body, f.checkedHead(t))
			cursor, ok := body["next_cursor"].(string)
			require.True(t, ok)
			require.NotEmpty(t, cursor)
			nextArgs := make(map[string]any, len(args)+1)
			for key, value := range args {
				nextArgs[key] = value
			}
			nextArgs["cursor"] = cursor
			wire, text := markerRawCall(t, fresh, "search", nextArgs)
			var next map[string]any
			require.NoError(t, json.Unmarshal([]byte(text), &next))
			requireFirstSearchRiders(t, next, f.checkedHead(t))
			require.Equal(t, page["results"], next["results"])
			require.NotContains(t, string(wire), "index_backend")
			replayed, replayText := markerRawCall(t, fresh, "search", nextArgs)
			require.Equal(t, text, replayText)
			require.Equal(t, string(wire), string(replayed))
		})
		d.stop(t)
	})
	t.Run("startup_pairing_refused", func(t *testing.T) {
		for _, cause := range []string{"shared workspace", "cross_workspace_deps"} {
			t.Run(strings.ReplaceAll(cause, " ", "_"), func(t *testing.T) {
				f := newSwitchFixture(t)
				f.configure(t, true, cause == "shared workspace")
				if cause == "cross_workspace_deps" {
					f.crossDependency(t, true)
				}
				d := startFirstSearchDaemon(t, f.root, f.a, "startup-refused")
				d.awaitLog(t, nativeReady)
				c := d.session(t)
				requirePairingSearchRefusal(t, c, search, cause)
				require.Empty(t, f.servingRecords(t))
				require.Contains(t, strings.Join(firstSearchNativeRows(t, f.root), "\n"), "a/probe.go::B4FirstSearchNeedle")
				global := config.DefaultGlobalConfigPath()
				data, err := os.ReadFile(global)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(global, append(data, "exclude: [fixture-unused]\n"...), 0o600))
				require.True(t, f.reload(t).OK, "an unchanged pairing must not block unrelated reloads")
				requirePairingSearchRefusal(t, c, search, cause)
				third := filepath.Join(f.root, "third")
				require.NoError(t, os.Mkdir(third, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(third, "probe.go"), []byte("package third\nfunc Third() {}\n"), 0o600))
				firstSearchGit(t, third, "init", "-q", "-b", "main")
				firstSearchGit(t, third, "add", ".")
				firstSearchGit(t, third, "commit", "-q", "-m", "fixture")
				reply := switchAdmin(t, c, "track", third)
				require.NotEqual(t, true, reply["isError"], "an unchanged pairing must not block an unrelated Track: %#v", reply)
				persisted, err := config.NewConfigManager(global)
				require.NoError(t, err)
				require.NotNil(t, persisted.Global().FindRepoByPath(third), "Track must register the new repository")
				requirePairingSearchRefusal(t, c, search, cause)
				f.configure(t, true, false)
				if cause == "cross_workspace_deps" {
					f.crossDependency(t, false)
				}
				require.True(t, f.reload(t).OK)
				worker, _ := f.awaitWorker(t)
				releaseSwitchWorker(t, worker)
				d.awaitLog(t, ready)
				requireFirstSearchRow(t, c, search, f.a, f.checkedHead(t), attribution)
				d.stop(t)
			})
		}
	})
	t.Run("moved_ref_and_recovery_refusals", func(t *testing.T) {
		f := newSwitchFixture(t)
		f.configure(t, true, false)
		d := startFirstSearchDaemon(t, f.root, f.a, "identity")
		d.awaitLog(t, nativeReady)
		worker, _ := f.awaitWorker(t)
		releaseSwitchWorker(t, worker)
		d.awaitLog(t, ready)
		c := d.session(t)
		head := f.checkedHead(t)
		requireFirstSearchRow(t, c, search, f.a, head, attribution)
		sidecar := f.servingRecords(t)[0]
		before, err := os.ReadFile(sidecar)
		require.NoError(t, err)
		// The alternate name has the same commit. Only the saved ref moved.
		firstSearchGit(t, f.a, "branch", "alternate")
		firstSearchGit(t, f.a, "symbolic-ref", "HEAD", "refs/heads/alternate")
		requireFirstSearchRefusal(t, c, search, "stale_base")
		after, err := os.ReadFile(sidecar)
		require.NoError(t, err)
		require.Equal(t, before, after)
		f.configure(t, false, false)
		require.True(t, f.reload(t).OK)
		requireFirstSearchRow(t, c, search, f.a, "", firstSearchAttribution{})
		f.configure(t, true, false)
		require.True(t, f.reload(t).OK)
		d.awaitLog(t, "daemon: checked rebuild route failed")
		requireFirstSearchRefusal(t, c, search, "stale_base")
		d.stop(t)
		moved := startFirstSearchDaemon(t, f.root, f.a, "moved-restart")
		moved.awaitLog(t, "daemon: checked rebuild route failed")
		moved.awaitLog(t, "daemon: graph queryable")
		requireFirstSearchRefusal(t, moved.session(t), search, "stale_base")
		moved.stop(t)
		require.Equal(t, []string{sidecar}, f.servingRecords(t))
		after, err = os.ReadFile(sidecar)
		require.NoError(t, err)
		require.Equal(t, before, after)
		firstSearchGit(t, f.a, "symbolic-ref", "HEAD", "refs/heads/main")
		t.Run("checked_sidecar_missing", func(t *testing.T) {
			require.NoError(t, os.Rename(sidecar, sidecar+".held"))
			t.Cleanup(func() { require.NoError(t, os.Rename(sidecar+".held", sidecar)) })
			d := startFirstSearchDaemon(t, f.root, f.a, "sidecar-refused")
			d.awaitLog(t, "daemon: checked rebuild route failed")
			d.awaitLog(t, "daemon: graph queryable")
			requireFirstSearchRefusal(t, d.session(t), search, "read_error")
			require.Empty(t, f.servingRecords(t))
			saved, err := os.ReadFile(sidecar + ".held")
			require.NoError(t, err)
			require.Equal(t, before, saved)
			d.stop(t)
		})
		t.Run("lease_path_failure", func(t *testing.T) {
			leases := filepath.Join(filepath.Dir(filepath.Dir(sidecar)), "leases")
			require.NoError(t, os.Remove(leases))
			require.NoError(t, os.WriteFile(leases, nil, 0o600))
			t.Cleanup(func() { require.NoError(t, os.Remove(leases)) })
			d := startFirstSearchDaemon(t, f.root, f.a, "lease-refused")
			d.awaitLog(t, "daemon: checked rebuild route failed")
			d.awaitLog(t, "daemon: graph queryable")
			requireFirstSearchRefusal(t, d.session(t), search, "read_error")
			require.Equal(t, []string{sidecar}, f.servingRecords(t))
			saved, err := os.ReadFile(sidecar)
			require.NoError(t, err)
			require.Equal(t, before, saved)
			d.stop(t)
		})
		t.Run("candidate_requeue_failure", func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root bypasses directory write permissions")
			}
			f.changeRecipe(t)
			dir := filepath.Dir(filepath.Dir(sidecar))
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "leases"), 0o700))
			// Leave catalog, current head and input lease writable. The
			// replacement cannot create its new head in the route directory.
			require.NoError(t, os.Chmod(dir, 0o500))
			t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o700)) })
			d := startFirstSearchDaemon(t, f.root, f.a, "requeue-refused")
			d.awaitLog(t, "daemon: checked rebuild route failed")
			d.awaitLog(t, "daemon: graph queryable")
			res, body := callFirstSearch(t, d.session(t), search)
			require.Equal(t, true, res["isError"], "%#v", body)
			require.Equal(t, "stale_base", body["error_code"], "%#v", body)
			require.Contains(t, body["message"], "permission denied", "the real replacement must reach candidate creation")
			require.NotContains(t, body, "results")
			require.NotContains(t, body, "freshness")
			require.Equal(t, []string{sidecar}, f.servingRecords(t))
			saved, err := os.ReadFile(sidecar)
			require.NoError(t, err)
			require.Equal(t, before, saved)
			d.stop(t)
		})
	})
	for _, name := range []string{"recipe_seed", "retained_recipe_drift"} {
		t.Run(name, func(t *testing.T) {
			f := newSwitchFixture(t)
			f.configure(t, true, false)
			cfg := f.changeRecipe(t)
			d := startFirstSearchDaemon(t, f.root, f.a, "earlier")
			worker, lease := f.awaitWorker(t)
			earlier := readSwitchBuildRequest(t, lease)
			releaseSwitchWorker(t, worker)
			d.awaitLog(t, ready)
			oldHead := f.checkedHead(t)
			requireFirstSearchRow(t, d.session(t), search, f.a, oldHead, attribution)
			oldSidecar := f.servingRecords(t)[0]
			d.stop(t)
			oldWitness, verified := readSwitchPublication(t, oldSidecar, earlier)
			require.Equal(t, oldHead, verified)
			oldBytes, err := os.ReadFile(oldSidecar)
			require.NoError(t, err)
			if name == "recipe_seed" {
				unchanged := startFirstSearchDaemon(t, f.root, f.a, "unchanged-earlier")
				// A real worker would wait at the socket and cannot signal ready.
				unchanged.awaitLog(t, ready)
				requireFirstSearchRow(t, unchanged.session(t), search, f.a, oldHead, attribution)
				require.Equal(t, []string{oldSidecar}, f.servingRecords(t))
				unchanged.stop(t)
			}
			require.NoError(t, os.Remove(cfg))
			current := startFirstSearchDaemon(t, f.root, f.a, "current")
			worker, lease = f.awaitWorker(t)
			next := readSwitchBuildRequest(t, lease)
			require.NotEqual(t, earlier.BaseRecipe, next.BaseRecipe)
			require.NotEqual(t, oldWitness.Recipe, next.Witness.Recipe)
			require.Equal(t, oldWitness.Input, next.Witness.Input)
			c := current.session(t)
			requireFirstSearchRefusal(t, c, search, "stale_base")
			stillOld, err := os.ReadFile(oldSidecar)
			require.NoError(t, err)
			require.Equal(t, oldBytes, stillOld)
			require.Equal(t, []string{oldSidecar}, f.servingRecords(t))
			releaseSwitchWorker(t, worker)
			current.awaitLog(t, ready)
			_, body := callFirstSearch(t, c, search)
			fresh, ok := body["freshness"].(map[string]any)
			require.True(t, ok, "%#v", body)
			currentHead := fresh["head_id"].(string)
			require.NotEqual(t, oldHead, currentHead)
			requireFirstSearchRow(t, c, search, f.a, currentHead, attribution)
			current.stop(t)
			for _, path := range f.servingRecords(t) {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				if strings.HasPrefix(string(data), currentHead+"\n") {
					_, got := readSwitchPublication(t, path, next)
					require.Equal(t, currentHead, got)
					return
				}
			}
			t.Fatal("no record for the new checked head")
		})
	}
	t.Run("shutdown_drain_restart", func(t *testing.T) {
		f := newSwitchFixture(t)
		f.configure(t, true, false)
		d := startFirstSearchDaemon(t, f.root, f.a, "shutdown")
		worker, lease := f.awaitWorker(t)
		releaseSwitchWorker(t, worker)
		d.awaitLog(t, ready)
		head := f.checkedHead(t)
		requireFirstSearchRow(t, d.session(t), search, f.a, head, attribution)
		require.NoDirExists(t, lease, "joined worker releases its input lease")
		d.stop(t)
		restarted := startFirstSearchDaemon(t, f.root, f.a, "restart")
		// No worker connection is accepted on restart: a worker would
		// block before publishing and the route could not become ready.
		restarted.awaitLog(t, ready)
		require.Equal(t, head, f.checkedHead(t))
		requireFirstSearchRow(t, restarted.session(t), search, f.a, head, attribution)
		restarted.stop(t)

		cfg := f.changeRecipe(t)
		pending := startFirstSearchDaemon(t, f.root, f.a, "shutdown-pending")
		worker, lease = f.awaitWorker(t)
		requireFirstSearchRefusal(t, pending.session(t), search, "stale_base")
		pending.stop(t) // No ACK: shutdown must cancel the real worker.
		var data [1]byte
		_, err := worker.Read(data[:])
		require.ErrorIs(t, err, io.EOF, "the worker still owns its fixture socket after daemon exit")
		require.NoDirExists(t, lease, "shutdown must release the cancelled worker lease")
		require.Equal(t, head, f.checkedHead(t), "cancelled worker must not replace the retained head")
		require.NoError(t, os.Remove(cfg))
	})
	t.Run("reindex_pairing_refuses_selected_search", func(t *testing.T) {
		for _, fault := range []string{"shared workspace", "published workspace", "malformed", "unreadable"} {
			t.Run(fault, func(t *testing.T) {
				f := newSwitchFixture(t)
				f.configure(t, true, false)
				path := filepath.Join(f.b, ".gortex.yaml")
				if fault == "published workspace" {
					require.NoError(t, os.WriteFile(path, []byte("workspace: b\n"), 0o600))
				}
				d := startFirstSearchDaemon(t, f.root, f.a, "reindex")
				d.awaitLog(t, nativeReady)
				worker, _ := f.awaitWorker(t)
				releaseSwitchWorker(t, worker)
				d.awaitLog(t, ready)
				c := d.session(t)
				head := f.checkedHead(t)
				requireFirstSearchRow(t, c, search, f.a, head, attribution)
				message := fault
				switch fault {
				case "shared workspace", "published workspace":
					message = "shared workspace"
					require.NoError(t, os.WriteFile(path, []byte("workspace: a\n"), 0o600))
				case "malformed":
					require.NoError(t, os.WriteFile(path, []byte("workspace: ["), 0o600))
					message = path
				case "unreadable":
					require.NoError(t, os.Mkdir(path, 0o700))
					message = path
				}
				res := switchAdmin(t, c, "index", "b")
				require.NotEqual(t, true, res["isError"], "reindex still succeeds: %#v", res)
				requirePairingSearchRefusal(t, c, search, message)
				require.Contains(t, d.logs(), "daemon: checked rebuild route refused")
				if message == path {
					require.Contains(t, d.logs(), path)
				}
				require.NoError(t, os.Remove(path))
				require.True(t, f.reload(t).OK)
				requireFirstSearchRow(t, c, search, f.a, head, attribution)
				d.stop(t)
			})
		}
	})
	t.Run("reindex_removes_startup_pairing_and_starts_full", func(t *testing.T) {
		f := newSwitchFixture(t)
		f.configure(t, true, false)
		path := filepath.Join(f.b, ".gortex.yaml")
		require.NoError(t, os.WriteFile(path, []byte("workspace: a\n"), 0o600))
		d := startFirstSearchDaemon(t, f.root, f.a, "reindex-clears-startup-refusal")
		d.awaitLog(t, nativeReady)
		c := d.session(t)
		requirePairingSearchRefusal(t, c, search, "shared workspace")
		require.NoError(t, os.WriteFile(path, []byte("workspace: b\n"), 0o600))
		res := switchAdmin(t, c, "index", "b")
		require.NotEqual(t, true, res["isError"], "%#v", res)
		worker, _ := f.awaitWorker(t)
		requireFirstSearchRefusal(t, c, search, "not_published")
		releaseSwitchWorker(t, worker)
		d.awaitLog(t, ready)
		requireFirstSearchRow(t, c, search, f.a, f.checkedHead(t), attribution)
		d.stop(t)
	})
	t.Run("workspace_file_errors_refuse_pairing", func(t *testing.T) {
		for _, fault := range []string{"malformed", "unreadable"} {
			t.Run(fault, func(t *testing.T) {
				f := newSwitchFixture(t)
				f.configure(t, true, false)
				path := filepath.Join(f.b, ".gortex.yaml")
				if fault == "malformed" {
					require.NoError(t, os.WriteFile(path, []byte("workspace: ["), 0o600))
				} else {
					require.NoError(t, os.Mkdir(path, 0o700))
				}
				d := startFirstSearchDaemon(t, f.root, f.a, "bad-workspace")
				d.awaitLog(t, nativeReady)
				c := d.session(t)
				requirePairingSearchRefusal(t, c, search, path)
				require.NoError(t, os.Remove(path))
				require.True(t, f.reload(t).OK)
				worker, _ := f.awaitWorker(t)
				releaseSwitchWorker(t, worker)
				d.awaitLog(t, ready)
				head := f.checkedHead(t)
				if fault == "malformed" {
					require.NoError(t, os.WriteFile(path, []byte("workspace: ["), 0o600))
				} else {
					require.NoError(t, os.Mkdir(path, 0o700))
				}
				res := f.reload(t)
				require.False(t, res.OK)
				require.Equal(t, "unsupported", res.ErrorCode)
				require.Contains(t, res.ErrorMsg, path)
				requireFirstSearchRow(t, c, search, f.a, head, attribution)
				d.stop(t)
			})
		}
	})
	t.Run("track_pairing_refused", func(t *testing.T) {
		f := newSwitchFixture(t)
		f.configure(t, true, false)
		d := startFirstSearchDaemon(t, f.root, f.a, "track")
		d.awaitLog(t, nativeReady)
		worker, _ := f.awaitWorker(t)
		releaseSwitchWorker(t, worker)
		d.awaitLog(t, ready)
		head := f.checkedHead(t)
		c := d.session(t)
		control := func(t *testing.T, kind string, args any) (daemon.ControlResponse, error) {
			t.Helper()
			ctl, err := daemon.DialToWithDeadline(filepath.Join(f.root, "s"), daemon.Handshake{Mode: daemon.ModeControl}, time.Now().Add(time.Second))
			require.NoError(t, err)
			defer ctl.Close()
			return ctl.Control(kind, args)
		}
		uri := url.URL{Scheme: "file", Path: filepath.Join(f.root, "store.sqlite"), RawQuery: "mode=ro"}
		db, err := sql.Open("sqlite", uri.String())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		global := config.DefaultGlobalConfigPath()
		before, err := os.ReadFile(global)
		require.NoError(t, err)
		newRepo := func(t *testing.T, name, workspace string) string {
			t.Helper()
			root := filepath.Join(f.root, name)
			require.NoError(t, os.Mkdir(root, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(root, "probe.go"), []byte("package probe\nfunc TrackProbe() {}\n"), 0o600))
			if workspace != "" {
				require.NoError(t, os.WriteFile(filepath.Join(root, ".gortex.yaml"), []byte(workspace), 0o600))
			}
			firstSearchGit(t, root, "init", "-q", "-b", "main")
			firstSearchGit(t, root, "add", ".")
			firstSearchGit(t, root, "commit", "-q", "-m", "candidate")
			return root
		}
		var shared string
		for _, arm := range []struct{ name, cause, cfg string }{
			{"shared", "shared workspace", "workspace: a\n"},
			{"dependent", "cross_workspace_deps", "cross_workspace_deps:\n  - workspace: a\n    modules: [example.invalid/a]\n    mode: read-only\n"},
			{"malformed", "parsing", "workspace: ["},
			{"unreadable", "is a directory", ""},
		} {
			t.Run(arm.name, func(t *testing.T) {
				root := newRepo(t, arm.name, arm.cfg)
				if arm.name == "unreadable" {
					require.NoError(t, os.Mkdir(filepath.Join(root, ".gortex.yaml"), 0o700))
				}
				if arm.name == "shared" {
					shared = root
				}
				res, err := control(t, daemon.ControlTrack, daemon.TrackParams{Path: root, Name: arm.name})
				require.NoError(t, err)
				require.False(t, res.OK, "track must refuse before registration")
				require.Equal(t, "unsupported", res.ErrorCode)
				require.Contains(t, res.ErrorMsg, switchPairingDiagnostic)
				require.Contains(t, res.ErrorMsg, arm.cause)
				require.Contains(t, res.ErrorMsg, "disable rebuild_full for "+strconv.Quote(f.a))
				frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 5, "method": "tools/call", "params": map[string]any{"name": "workspace_admin", "arguments": map[string]any{"operation": "track", "path": root, "name": arm.name, "format": "json"}}})
				require.NoError(t, err)
				reply := migrationSocketFrame(t, c, string(frame), 5)
				require.NotContains(t, reply, "error")
				result := reply["result"].(map[string]any)
				text := result["content"].([]any)[0].(map[string]any)["text"].(string)
				require.Equal(t, true, result["isError"], "%s", text)
				var refusal struct {
					Code    string `json:"error_code"`
					Message string `json:"message"`
				}
				require.NoError(t, json.Unmarshal([]byte(text), &refusal), "%s", text)
				require.Equal(t, "unsupported", refusal.Code)
				require.Contains(t, refusal.Message, switchPairingDiagnostic)
				require.Contains(t, refusal.Message, arm.cause)
				require.Contains(t, refusal.Message, "disable rebuild_full for "+strconv.Quote(f.a))
				after, err := os.ReadFile(global)
				require.NoError(t, err)
				require.Equal(t, before, after)
				var count int
				require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM checkouts WHERE root_path = ?", root).Scan(&count))
				require.Zero(t, count, "refused checkout must not enter the catalog")
				require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM nodes WHERE repo_prefix = ?", arm.name).Scan(&count))
				require.Zero(t, count, "refused checkout must not enter the index")
				requireFirstSearchRow(t, c, search, f.a, head, attribution)
			})
		}
		allowed := newRepo(t, "allowed", "")
		res, err := control(t, daemon.ControlTrack, daemon.TrackParams{Path: allowed, Name: "allowed"})
		require.NoError(t, err)
		require.True(t, res.OK, "%s", res.ErrorMsg)
		requireFirstSearchRow(t, c, search, f.a, head, attribution)
		f.configure(t, false, false)
		require.True(t, f.reload(t).OK)
		res, err = control(t, daemon.ControlTrack, daemon.TrackParams{Path: shared, Name: "shared"})
		require.NoError(t, err)
		require.True(t, res.OK, "%s", res.ErrorMsg)
		res, err = control(t, daemon.ControlUntrack, daemon.UntrackParams{PathOrPrefix: shared, Confirm: true})
		require.NoError(t, err)
		require.True(t, res.OK, "%s", res.ErrorMsg)
		requireFirstSearchRow(t, c, search, f.a, "", firstSearchAttribution{})
		require.Equal(t, head, f.checkedHead(t), "untrack must not enable a disabled route")
		d.stop(t)
	})
	for _, step := range []string{"enable", "reload"} {
		t.Run(step+"_pairing_refused", func(t *testing.T) {
			for _, cause := range []string{"shared workspace", "cross_workspace_deps"} {
				t.Run(strings.ReplaceAll(cause, " ", "_"), func(t *testing.T) {
					f := newSwitchFixture(t)
					enabled := step == "reload"
					paired := cause == "shared workspace"
					f.configure(t, enabled, !enabled && paired)
					if !enabled && !paired {
						f.crossDependency(t, true)
					}
					d := startFirstSearchDaemon(t, f.root, f.a, step)
					d.awaitLog(t, nativeReady)
					var head string
					if enabled {
						worker, _ := f.awaitWorker(t)
						releaseSwitchWorker(t, worker)
						d.awaitLog(t, ready)
						head = f.checkedHead(t)
					}
					c := d.session(t)
					before := firstSearchPayload(t, c, search, head)
					sqlite := firstSearchNativeRows(t, f.root)
					f.configure(t, true, paired)
					if !paired {
						f.crossDependency(t, true)
					}
					res := f.reload(t)
					require.False(t, res.OK, "pairing must refuse before publication")
					require.Equal(t, "unsupported", res.ErrorCode)
					require.Contains(t, res.ErrorMsg, switchPairingDiagnostic)
					require.Contains(t, res.ErrorMsg, cause)
					require.Contains(t, d.logs(), "daemon: checked rebuild reload refused")
					require.Equal(t, before, firstSearchPayload(t, c, search, head))
					require.Equal(t, sqlite, firstSearchNativeRows(t, f.root))
					if enabled {
						require.Equal(t, head, f.checkedHead(t))
						// A is still selected until the disable has applied. Do not
						// introduce the new pair in the same reload.
						f.configure(t, false, false)
						if !paired {
							f.crossDependency(t, false)
						}
						require.True(t, f.reload(t).OK, "disable without a new pairing")
						f.configure(t, false, paired)
						if !paired {
							f.crossDependency(t, true)
						}
						require.True(t, f.reload(t).OK, "pairing is allowed after disable")
					} else {
						require.Empty(t, f.servingRecords(t))
						f.configure(t, true, false)
						if !paired {
							f.crossDependency(t, false)
						}
						require.True(t, f.reload(t).OK, "a non-paired enable is allowed")
						worker, _ := f.awaitWorker(t)
						releaseSwitchWorker(t, worker)
						d.awaitLog(t, ready)
						requireFirstSearchRow(t, c, search, f.a, f.checkedHead(t), attribution)
					}
					d.stop(t)
				})
			}
		})
	}
}

func switchAdmin(t *testing.T, c *daemon.Client, operation, path string) map[string]any {
	t.Helper()
	args := map[string]any{"operation": operation, "path": path, "format": "json"}
	frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 6, "method": "tools/call", "params": map[string]any{"name": "workspace_admin", "arguments": args}})
	require.NoError(t, err)
	reply := migrationSocketFrame(t, c, string(frame), 6)
	require.NotContains(t, reply, "error")
	return reply["result"].(map[string]any)
}

func callSwitchWalk(t *testing.T, c *daemon.Client, seed, local, foreign string) {
	t.Helper()
	args := map[string]any{"operation": "walk", "id": seed, "format": "json", "edge_kinds": "calls"}
	frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": map[string]any{"name": "trace", "arguments": args}})
	require.NoError(t, err)
	reply := migrationSocketFrame(t, c, string(frame), 4)
	require.NotContains(t, reply, "error")
	result := reply["result"].(map[string]any)
	require.NotEqual(t, true, result["isError"], "%#v", result)
	data := result["content"].([]any)[0].(map[string]any)["text"].(string)
	var resultGraph struct {
		Nodes []struct{ ID string }
		Edges []struct{ From, To string }
	}
	require.NoError(t, json.Unmarshal([]byte(data), &resultGraph), "%s", data)
	require.NotEmpty(t, resultGraph.Nodes, "%s", data)
	require.Equal(t, seed, resultGraph.Nodes[0].ID)
	if local != "" {
		require.Len(t, resultGraph.Edges, 1, "%s", data)
		require.Equal(t, seed, resultGraph.Edges[0].From)
		require.Equal(t, local, resultGraph.Edges[0].To)
	}
	for _, node := range resultGraph.Nodes {
		require.NotEqual(t, foreign, node.ID, "Native walk crossed repository owners")
	}
}

func assertSwitchNativeEdges(t *testing.T, root string) {
	t.Helper()
	uri := url.URL{Scheme: "file", Path: filepath.Join(root, "store.sqlite"), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", uri.String())
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.QueryContext(t.Context(), `
		SELECT e.from_id, e.to_id, e.kind, src.repo_prefix, COALESCE(dst.repo_prefix, '')
		FROM edges e JOIN nodes src ON src.view_gen = 0 AND src.id = e.from_id
		LEFT JOIN nodes dst ON dst.view_gen = 0 AND dst.id = e.to_id
		WHERE e.view_gen = 0 AND src.id IN (
		  'a/refs.go::SwitchLocal', 'a/refs.go::SwitchForeign',
		  'b/refs.go::SwitchLocal', 'b/refs.go::SwitchForeign')`)
	require.NoError(t, err)
	defer rows.Close()
	local := make(map[string][]string)
	for rows.Next() {
		var from, to, kind, src, dst string
		require.NoError(t, rows.Scan(&from, &to, &kind, &src, &dst))
		if dst != "" {
			require.Equal(t, src, dst, "SQLite persisted a cross-owner edge %s -> %s", from, to)
			if kind == string(graph.EdgeCalls) && strings.HasSuffix(from, "::SwitchLocal") {
				local[from] = append(local[from], to)
			}
		}
	}
	require.NoError(t, rows.Err())
	require.Equal(t, map[string][]string{
		"a/refs.go::SwitchLocal": {"a/probe.go::B4FirstSearchNeedle"},
		"b/refs.go::SwitchLocal": {"b/probe.go::SwitchNeighbor"},
	}, local)
}

func assertSwitchCheckedEdges(t *testing.T, sidecar string, req switchBuildRequest, head string) {
	t.Helper()
	h, err := store_pebble.OpenHead(filepath.Dir(sidecar), req.Incarnation, store_pebble.FullProfile)
	require.NoError(t, err)
	defer func() { require.NoError(t, h.Close()) }()
	snap := h.OpenSnapshotWithPublicationID()
	defer func() { require.NoError(t, snap.Close()) }()
	witness, id, err := snap.PublicationWithID()
	require.NoError(t, err)
	require.Equal(t, head, fmt.Sprintf("%x", id))
	require.Equal(t, req.Witness.Version(), witness.Version())
	for _, test := range []struct{ source, want string }{
		{"refs.go::SwitchLocal", "probe.go::B4FirstSearchNeedle"},
		{"refs.go::SwitchForeign", ""},
	} {
		require.NotNil(t, snap.GetNode(test.source), "checked source endpoint disappeared")
		var local bool
		for _, edge := range snap.GetOutEdges(test.source) {
			require.NotEqual(t, "b/probe.go::SwitchNeighbor", edge.To, "Full persisted a foreign canonical endpoint")
			target := snap.GetNode(edge.To)
			if target != nil {
				require.NotEqual(t, "SwitchNeighbor", target.Name, "Full persisted a cross-owner edge: %#v", edge)
			}
			local = local || edge.Kind == graph.EdgeCalls && edge.To == test.want
		}
		walk, err := snap.Walk(t.Context(), []string{test.source}, graph.DirectionForward, []graph.EdgeKind{graph.EdgeCalls}, 8, 64, 64)
		require.NoError(t, err)
		require.Empty(t, walk.StoppedBy)
		if test.want != "" {
			require.True(t, local, "checked local call was not persisted")
			require.NotEmpty(t, walk.Levels, "checked local call was not traversable")
		}
		for _, level := range walk.Levels {
			for _, hop := range level {
				require.NotEqual(t, "SwitchNeighbor", hop.Neighbor.Name, "Full traversed a cross-owner call")
			}
		}
	}
	require.NoError(t, snap.ReadError())
}

// An unused extractor changes the real recipe without changing source inputs.
func (f switchFixture) changeRecipe(t *testing.T) string {
	t.Helper()
	cfg := filepath.Join(f.a, ".gortex.yaml")
	require.NoError(t, os.WriteFile(filepath.Join(f.a, ".git", "info", "exclude"), []byte(".gortex.yaml\n"), 0o600))
	require.NoError(t, os.WriteFile(cfg, []byte("index:\n  fallback_chunkers:\n    - language: earlier-recipe-fixture\n      extensions: [.fixture]\n"), 0o600))
	return cfg
}

func (f switchFixture) crossDependency(t *testing.T, paired bool) {
	t.Helper()
	path := filepath.Join(f.b, ".gortex.yaml")
	if paired {
		require.NoError(t, os.WriteFile(path, []byte("cross_workspace_deps:\n  - workspace: a\n    modules: [example.invalid/a]\n    mode: read-only\n"), 0o600))
	} else {
		require.NoError(t, os.Remove(path))
	}
}

func requirePairingSearchRefusal(t *testing.T, c *daemon.Client, search map[string]any, cause string) {
	t.Helper()
	result, body := callFirstSearch(t, c, search)
	require.Equal(t, true, result["isError"], "%#v", body)
	require.Equal(t, "unsupported", body["error_code"])
	require.Contains(t, fmt.Sprint(body["message"]), switchPairingDiagnostic)
	require.Contains(t, fmt.Sprint(body["message"]), cause)
	for _, key := range []string{"results", "freshness", "head_id", "next_cursor", "not_modified"} {
		require.NotContains(t, body, key)
	}
}
