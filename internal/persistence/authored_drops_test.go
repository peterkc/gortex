package persistence

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestAuthoredDropPublicationIdentityAndExactFields(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 123, time.FixedZone("producer", -8*3600))
	batch := AccountingBatch{Savings: []SavingsEvent{{TS: at, SessionID: "s", Tool: "read", Repo: "repo", Language: "go", Model: "model", Client: "client", Returned: 13, Saved: 29}}, CLI: []CLIEvent{{TS: at, SessionID: "s", Verb: "edit.verify"}}}
	drop, err := NewAccountingDrop(batch)
	require.NoError(t, err)
	id, err := uuid.Parse(drop.WriteID())
	require.NoError(t, err)
	require.Equal(t, uuid.Version(7), id.Version())
	batch.Savings[0].Saved = 999
	base := t.TempDir()
	require.NoError(t, drop.Publish(base))
	paths, err := ResolveAuthoredPaths(base)
	require.NoError(t, err)
	file := filepath.Join(paths.DropNew, drop.WriteID()+".json")
	original, err := os.ReadFile(file)
	require.NoError(t, err)
	decoded, err := parseAccountingDrop(original)
	require.NoError(t, err)
	require.Equal(t, drop.WriteID(), decoded.WriteID())
	require.Equal(t, int64(29), decoded.content.Savings[0].Saved)
	require.Equal(t, drop.content, decoded.content)
	require.True(t, at.Equal(decoded.content.CLI[0].TS))
	require.NoError(t, drop.Publish(base))
	repeated, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, original, repeated)
	pending, err := os.ReadDir(paths.DropNew)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	temporary, err := os.ReadDir(paths.DropTmp)
	require.NoError(t, err)
	require.Empty(t, temporary)
	_, err = os.Stat(paths.DB)
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(DefaultSidecarPath(base))
	require.True(t, os.IsNotExist(err))
	distinct, err := NewAccountingDrop(AccountingBatch{CLI: drop.content.CLI})
	require.NoError(t, err)
	require.NotEqual(t, drop.WriteID(), distinct.WriteID())
}

func TestAuthoredDropRetryKeepsIdentityAndDoesNotPublishFailure(t *testing.T) {
	drop, err := NewAccountingDrop(AccountingBatch{CLI: []CLIEvent{{Verb: "search"}}})
	require.NoError(t, err)
	original := bytes.Clone(drop.encoded)
	base := t.TempDir()
	paths, err := ResolveAuthoredPaths(base)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(paths.DropNew), 0o700))
	require.NoError(t, os.WriteFile(paths.DropNew, []byte("blocked"), 0o600))
	require.Error(t, drop.Publish(base))
	require.Equal(t, original, drop.encoded)
	require.NoError(t, os.Remove(paths.DropNew))
	require.NoError(t, drop.Publish(base))
	data, err := os.ReadFile(filepath.Join(paths.DropNew, drop.WriteID()+".json"))
	require.NoError(t, err)
	require.Equal(t, original, data)
	require.False(t, drop.content.CLI[0].TS.IsZero())
	// A conflicting retry cannot overwrite the already published evidence.
	conflict := drop.content
	conflict.CLI = []CLIEvent{{TS: drop.content.CLI[0].TS, Verb: "other"}}
	changed, err := encodeAccountingDrop(conflict)
	require.NoError(t, err)
	require.ErrorIs(t, changed.Publish(base), ErrAccountingDropConflict)
	still, err := os.ReadFile(filepath.Join(paths.DropNew, drop.WriteID()+".json"))
	require.NoError(t, err)
	require.Equal(t, original, still)
}

func TestAuthoredDropClosedSchemaAndChecksum(t *testing.T) {
	drop, err := NewAccountingDrop(AccountingBatch{Savings: []SavingsEvent{{TS: time.Unix(9, 4).UTC(), Tool: "read", Saved: 17}}})
	require.NoError(t, err)
	invalid := map[string][]byte{
		"truncated": drop.encoded[:len(drop.encoded)-1],
		"checksum":  bytes.Replace(drop.encoded, []byte(`"Saved":17`), []byte(`"Saved":18`), 1),
		"unknown":   bytes.Replace(drop.encoded, []byte(`"version":1`), []byte(`"version":1,"future":true`), 1),
		"duplicate": bytes.Replace(drop.encoded, []byte(`"version":1`), []byte(`"version":1,"version":1`), 1),
		"trailing":  append(bytes.Clone(drop.encoded), []byte(`{}`)...),
	}
	for _, version := range []int{0, 2} {
		content := drop.content
		content.Version = version
		next, err := encodeAccountingDrop(content)
		require.NoError(t, err)
		invalid[string(rune('0'+version))] = next.encoded
	}
	content := drop.content
	content.WriteID = uuid.NewString()
	wrongID, err := encodeAccountingDrop(content)
	require.NoError(t, err)
	invalid["wrong-id-version"] = wrongID.encoded
	content = drop.content
	content.Savings = []SavingsEvent{{Tool: "missing-timestamp"}}
	missing, err := encodeAccountingDrop(content)
	require.NoError(t, err)
	invalid["missing-timestamp"] = missing.encoded
	for name, data := range invalid {
		t.Run(name, func(t *testing.T) { _, err := parseAccountingDrop(data); require.Error(t, err) })
	}
	_, err = NewAccountingDrop(AccountingBatch{})
	require.Error(t, err)
	var value any
	require.NoError(t, json.Unmarshal(drop.encoded, &value))
}

func TestAuthoredDropPublicationDoesNotSync(t *testing.T) {
	source, err := parser.ParseFile(token.NewFileSet(), "authored_drops.go", nil, 0)
	require.NoError(t, err)
	found := false
	for _, declaration := range source.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || (function.Name.Name != "Publish" && function.Name.Name != "publish") {
			continue
		}
		found = true
		ast.Inspect(function.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if ok {
				require.NotEqual(t, "Sync", selector.Sel.Name, "drop publication must not sync a file or directory")
			}
			return true
		})
	}
	require.True(t, found)
	base := t.TempDir()
	drop, err := NewAccountingDrop(AccountingBatch{CLI: []CLIEvent{{Verb: "query"}}})
	require.NoError(t, err)
	syncs := 0
	create := func(root *os.Root, name string) (io.WriteCloser, error) {
		file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		return observedAccountingSync{WriteCloser: file, calls: &syncs}, nil
	}
	require.NoError(t, drop.publish(base, create, (*os.Root).Rename))
	require.Zero(t, syncs, "drop publication synced its file")
}

type observedAccountingSync struct {
	io.WriteCloser
	calls *int
}

func (f observedAccountingSync) Sync() error { (*f.calls)++; return nil }

type failingAccountingFile struct {
	io.WriteCloser
	writeErr error
	closeErr error
}

func (f failingAccountingFile) Write(data []byte) (int, error) {
	if f.writeErr != nil {
		_, _ = f.WriteCloser.Write(data[:len(data)/2])
		return len(data) / 2, f.writeErr
	}
	return f.WriteCloser.Write(data)
}
func (f failingAccountingFile) Close() error { return errors.Join(f.WriteCloser.Close(), f.closeErr) }

func TestAuthoredDropWriteCloseAndRenameFailuresNeverPublish(t *testing.T) {
	for _, phase := range []string{"write", "close", "rename"} {
		t.Run(phase, func(t *testing.T) {
			base := t.TempDir()
			drop, err := NewAccountingDrop(AccountingBatch{CLI: []CLIEvent{{Verb: "query"}}})
			require.NoError(t, err)
			cause := errors.New("injected " + phase + " failure")
			create := func(root *os.Root, name string) (io.WriteCloser, error) {
				file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
				if err != nil {
					return nil, err
				}
				wrapped := failingAccountingFile{WriteCloser: file}
				if phase == "write" {
					wrapped.writeErr = cause
				}
				if phase == "close" {
					wrapped.closeErr = cause
				}
				return wrapped, nil
			}
			rename := func(root *os.Root, old, next string) error {
				if phase == "rename" {
					return cause
				}
				return root.Rename(old, next)
			}
			require.ErrorIs(t, drop.publish(base, create, rename), cause)
			status, err := ReadAccountingQueueStatus(base)
			require.NoError(t, err)
			require.Zero(t, status.Pending)
			paths, err := ResolveAuthoredPaths(base)
			require.NoError(t, err)
			temporary, err := os.ReadDir(paths.DropTmp)
			require.NoError(t, err)
			require.Empty(t, temporary)
			require.NoError(t, drop.Publish(base), "retry must keep the original prepared identity")
			names, err := os.ReadDir(paths.DropNew)
			require.NoError(t, err)
			require.Len(t, names, 1)
			require.Equal(t, drop.WriteID()+".json", names[0].Name())
		})
	}
}
