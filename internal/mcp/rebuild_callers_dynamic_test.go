package mcp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildMVPCallersVerifiedDynamicBoundaryParity(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	native, root := newNativeCallersDynamicFixture(t)
	pinned, _ := newNativeCallersDynamicFixture(t)
	file := nativeCallersDynamicFile
	f := publishMVPCallersDynamicFixture(t, file, "", dynamicFixtureManifest(file))
	pinMVPCallersDynamicFixture(pinned, f, root, "", nil)
	for _, tc := range []struct {
		name, id string
		dynamic  []any
	}{
		{name: "direct", id: nativeCallersDirectID},
		{name: "route", id: nativeCallersRouteID, dynamic: []any{map[string]any{
			"site": "dispatch.ts:11", "form": "computed_member", "key": "key",
			"candidates": []any{nativeCallersCandidateID},
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"id": tc.id, "format": "json", "max_bytes": 0}
			want := rebuildWireJSON(t, native, "get_callers", args, false)
			got := rebuildWireJSON(t, pinned, "get_callers", args, false)
			require.Len(t, want["boundaries"], 1)
			require.Equal(t, want["boundaries"], got["boundaries"])
			require.Equal(t, true, got["lower_bound"])
			if tc.dynamic == nil {
				require.NotContains(t, want, "dynamic_boundaries")
				require.NotContains(t, got, "dynamic_boundaries")
				return
			}
			require.Equal(t, tc.dynamic, want["dynamic_boundaries"])
			require.Equal(t, tc.dynamic, got["dynamic_boundaries"])
		})
	}
}

func TestRebuildMVPCallersVerifiedDynamicBoundaryRefusals(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	srv, _ := newNativeCallersDynamicFixture(t)
	const repo = "repo"
	const rel = "src/" + nativeCallersDynamicFile
	const graphPath = repo + "/" + rel
	manifest := dynamicFixtureManifest(rel)
	checked := publishMVPCallersDynamicFixture(t, graphPath, repo, manifest)
	for _, tc := range []struct {
		name   string
		reason string
	}{
		{"edited_after_pin", "source changed since pin"},
		{"missing_manifest", "source unreadable"},
		{"missing_file", "source unreadable"},
		{"nonregular", "source unreadable"},
		{"manifest_symlink", "path escapes root"},
		{"final_symlink", "path escapes root"},
		{"intermediate_symlink", "path escapes root"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, filepath.FromSlash(rel))
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(nativeCallersDynamicSource), 0o600))
			f := checked
			var afterPin func() error
			switch tc.name {
			case "edited_after_pin":
				// A same-length edit outside the scanned method must still fail
				// the full-file hash check, after the request acquired its pin.
				edited := strings.Replace(nativeCallersDynamicSource, "function key(", "function Key(", 1)
				require.NotEqual(t, nativeCallersDynamicSource, edited)
				require.Len(t, edited, len(nativeCallersDynamicSource))
				afterPin = func() error { return os.WriteFile(path, []byte(edited), 0o600) }
			case "missing_manifest":
				unrelated := dynamicFixtureManifest("other/" + nativeCallersDynamicFile)
				f = publishMVPCallersDynamicFixture(t, graphPath, repo, unrelated)
			case "missing_file":
				require.NoError(t, os.Remove(path))
			case "nonregular":
				require.NoError(t, os.Remove(path))
				require.NoError(t, os.Mkdir(path, 0o700))
			case "manifest_symlink":
				// Disk is regular. The pinned manifest's link kind alone refuses.
				link := manifest
				const target = "other/dispatch.ts"
				link.Kind, link.Size, link.Content = 'l', int64(len(target)), blake3.Sum256([]byte(target))
				f = publishMVPCallersDynamicFixture(t, graphPath, repo, link)
			case "final_symlink":
				outside := filepath.Join(t.TempDir(), "same.ts")
				require.NoError(t, os.WriteFile(outside, []byte(nativeCallersDynamicSource), 0o600))
				require.NoError(t, os.Remove(path))
				requireDynamicFixtureSymlink(t, outside, path)
			case "intermediate_symlink":
				outside := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(outside, filepath.Base(path)), []byte(nativeCallersDynamicSource), 0o600))
				require.NoError(t, os.Remove(path))
				require.NoError(t, os.Remove(filepath.Dir(path)))
				requireDynamicFixtureSymlink(t, outside, filepath.Dir(path))
			}
			pinMVPCallersDynamicFixture(srv, f, root, repo, afterPin)
			args := map[string]any{"id": graphPath + "::LocalRouter.route", "format": "json", "max_bytes": 0}
			got := rebuildWireJSON(t, srv, "get_callers", args, true)
			require.Equal(t, "unsupported", got["error_code"])
			require.Equal(t, "dynamic_boundaries: "+tc.reason+": unsupported operation", got["message"])
			require.NotContains(t, got, "dynamic_boundaries")
			if tc.name == "missing_manifest" {
				args["id"] = graphPath + "::key"
				plain := rebuildWireJSON(t, srv, "get_callers", args, false)
				require.NotContains(t, plain, "boundaries")
				require.NotContains(t, plain, "dynamic_boundaries")
				require.Equal(t, args["id"], plain["nodes"].([]any)[0].(map[string]any)["id"])
			}
		})
	}
}

func requireDynamicFixtureSymlink(t *testing.T, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	if errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.ENOTSUP) ||
		(runtime.GOOS == "windows" && (errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.Errno(1314)))) {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	require.NoError(t, err)
}

func dynamicFixtureManifest(path string) store_pebble.ManifestFile {
	raw := []byte(nativeCallersDynamicSource)
	return store_pebble.ManifestFile{
		Path: path, Language: "typescript", Kind: 'f', Size: int64(len(raw)), Content: blake3.Sum256(raw),
	}
}

func publishMVPCallersDynamicFixture(t *testing.T, file, repo string, manifest store_pebble.ManifestFile) *rebuildProfileFixture {
	t.Helper()
	node := func(symbol, name string, kind graph.NodeKind, start, end int) *graph.Node {
		return &graph.Node{ID: file + "::" + symbol, Name: name, Kind: kind, FilePath: file, RepoPrefix: repo, Language: "typescript", StartLine: start, EndLine: end}
	}
	nodes := []*graph.Node{node("key", "key", graph.KindFunction, 7, 7)}
	var edges []*graph.Edge
	for _, method := range []struct {
		name             string
		decl, start, end int
	}{
		{"route", 2, 10, 12},
		{"direct", 3, 13, 15},
	} {
		iface := node("Router."+method.name, method.name, graph.KindMethod, method.decl, method.decl)
		impl := node("LocalRouter."+method.name, method.name, graph.KindMethod, method.start, method.end)
		nodes = append(nodes, iface, impl)
		edges = append(edges, &graph.Edge{From: impl.ID, To: iface.ID, Kind: graph.EdgeImplements, FilePath: file, Line: method.start})
	}
	return publishMVPCallerFixtureWithManifest(t, nodes, edges, 32, store_pebble.StageContracts, nil, []store_pebble.ManifestFile{manifest})
}

func pinMVPCallersDynamicFixture(srv *Server, f *rebuildProfileFixture, root, repo string, afterPin func() error) {
	srv.pinRebuildAllowsPilot = true
	srv.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
		snap := f.head.OpenSnapshotWithPublicationID()
		if afterPin != nil {
			if err := afterPin(); err != nil {
				return RebuildSnapshotPin{}, errors.Join(err, snap.Close())
			}
		}
		return (RebuildSnapshotPin{Snapshot: snap, CheckoutRoot: root, RepoPrefix: repo}).WithPilotAdmission(), nil
	}
}
