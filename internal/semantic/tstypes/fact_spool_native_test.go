package tstypes

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func nativeFactRecord(t *testing.T, file, prefix, method string) stagedFileFacts {
	t.Helper()
	record, err := stageFileFacts(&fileFacts{file: file, repoPrefix: prefix, imports: []Import{{Local: "T", Path: "./t"}}, calls: []callFact{{method: method, owner: "Owner", line: 7}}})
	require.NoError(t, err)
	return record
}
func TestNativeFactSpoolOwnerFailureCleanupAndReopen(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "missing", "tmp")
	redirectNativeFactTempRoot(t, bad)
	_, err := newFactSpool()
	require.Error(t, err)
	redirectNativeFactTempRoot(t, t.TempDir())
	spool, err := newFactSpool()
	require.NoError(t, err)
	path := spool.path
	require.NoError(t, spool.appendFiles([]stagedFileFacts{nativeFactRecord(t, "b.ts", "repo", "run")}))
	reopened, err := openFactSpool(path)
	require.NoError(t, err)
	page, _, _, err := reopened.pageClass(context.Background(), classCalls, "")
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, "Owner", page[0].calls[0].owner)
	require.Equal(t, "run", page[0].calls[0].method)
	require.Equal(t, []Import{{Local: "T", Path: "./t"}}, page[0].imports)
	spool.close()
	spool.close()
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, _, err = spool.pageFiles(context.Background(), "")
	require.ErrorIs(t, err, os.ErrClosed)
	require.ErrorIs(t, spool.appendFiles([]stagedFileFacts{nativeFactRecord(t, "c.ts", "repo", "no")}), os.ErrClosed)
	_, err = openFactSpool(path)
	require.Error(t, err)
}
func TestNativeFactSpoolSparseReplacementAndAliasOrder(t *testing.T) {
	spool, err := newFactSpool()
	require.NoError(t, err)
	defer spool.close()
	require.NoError(t, spool.appendFiles([]stagedFileFacts{nativeFactRecord(t, "same.ts", "old", "old")}))
	record, err := stageFileFacts(&fileFacts{file: "same.ts", repoPrefix: "new", calls: []callFact{{method: "new"}}})
	require.NoError(t, err)
	require.NoError(t, spool.appendFiles([]stagedFileFacts{record, nativeFactRecord(t, "z.ts", "z", "z")}))
	require.NoError(t, spool.appendFiles([]stagedFileFacts{nativeFactRecord(t, "a.ts", "a", "a")}))
	// Later upsert changes the calls prefix, but omitted imports keep their data.
	page, _, _, err := spool.pageClass(context.Background(), classCalls, "")
	require.NoError(t, err)
	require.Len(t, page, 3)
	require.Equal(t, []string{"a.ts", "same.ts", "z.ts"}, []string{page[0].file, page[1].file, page[2].file})
	require.Equal(t, "new", page[1].repoPrefix)
	require.Equal(t, "new", page[1].calls[0].method)
	require.Equal(t, "./t", page[1].imports[0].Path)
	require.NoError(t, spool.appendAliases([]stagedResolvedAlias{{"z", "first", "trait", "m1"}, {"a", "one", "ta", "a1"}, {"z", "second", "trait2", "m2"}, {"a\x00x", "nul", "t", "m"}}))
	require.NoError(t, spool.appendAliases([]stagedResolvedAlias{{"a", "two", "tb", "a2"}}))
	want := []stagedResolvedAlias{{"a", "one", "ta", "a1"}, {"a", "two", "tb", "a2"}, {"a\x00x", "nul", "t", "m"}, {"z", "first", "trait", "m1"}, {"z", "second", "trait2", "m2"}}
	got, err := spool.aliasesForTypeIDs(context.Background(), []string{"z", "a", "a\x00x", "a"})
	require.NoError(t, err)
	require.Equal(t, want, got)
	reopened, err := openFactSpool(spool.path)
	require.NoError(t, err)
	require.NoError(t, reopened.appendAliases([]stagedResolvedAlias{{"z", "third", "t3", "m3"}}))
	got, err = reopened.aliasesForTypeIDs(context.Background(), []string{"z"})
	require.NoError(t, err)
	require.Len(t, got, 3)
	require.Equal(t, "third", got[2].alias)
}
func TestNativeFactSpoolBoundedReadAndCancellation(t *testing.T) {
	spool, err := newFactSpool()
	require.NoError(t, err)
	defer spool.close()
	var batch []stagedFileFacts
	for i := 0; i < 40; i++ {
		batch = append(batch, nativeFactRecord(t, fmt.Sprintf("f%02d.ts", i), "repo", "run"))
	}
	require.NoError(t, spool.appendFiles(batch))
	// Corrupt only the last payload. A full-corpus payload read fails here;
	// the first 32-file page and coverage walk must not touch that payload.
	name := spool.levels[0]
	run, err := openFactRun(filepath.Join(spool.path, name))
	require.NoError(t, err)
	require.NoError(t, run.seek(string(byte(classCalls))+"f39.ts"))
	offset := run.payload
	require.NoError(t, run.file.Close())
	file, err := os.OpenFile(filepath.Join(spool.path, name), os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteAt([]byte("!"), offset)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	page, last, _, err := spool.pageClass(context.Background(), classCalls, "")
	require.NoError(t, err)
	require.Len(t, page, 32)
	require.Equal(t, "f31.ts", last)
	_, _, _, err = spool.pageClass(context.Background(), classCalls, last)
	require.Error(t, err)
	files, _, err := spool.pageFiles(context.Background(), "")
	require.NoError(t, err)
	require.Len(t, files, 32)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, _, err = spool.pageClass(ctx, classCalls, "")
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = spool.pageFiles(ctx, "")
	require.ErrorIs(t, err, context.Canceled)
	_, err = spool.aliasesForTypeIDs(ctx, []string{"a"})
	require.ErrorIs(t, err, context.Canceled)
}
func TestNativeFactSpoolFailedPublicationKeepsPreviousRun(t *testing.T) {
	spool, err := newFactSpool()
	require.NoError(t, err)
	defer spool.close()
	require.NoError(t, spool.appendFiles([]stagedFileFacts{nativeFactRecord(t, "old.ts", "old", "old")}))
	before := spool.levels
	entries, err := os.ReadDir(spool.path)
	require.NoError(t, err)
	current := filepath.Join(spool.path, "CURRENT")
	backup := current + ".saved"
	require.NoError(t, os.Rename(current, backup))
	require.NoError(t, os.Mkdir(current, 0o700))
	require.Error(t, spool.appendFiles([]stagedFileFacts{nativeFactRecord(t, "new.ts", "new", "new")}))
	require.Equal(t, before, spool.levels)
	after, err := os.ReadDir(spool.path)
	require.NoError(t, err)
	require.Len(t, after, len(entries)+1)
	require.NoError(t, os.Remove(current))
	require.NoError(t, os.Rename(backup, current))
	reopened, err := openFactSpool(spool.path)
	require.NoError(t, err)
	page, _, err := reopened.pageFiles(context.Background(), "")
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, "old.ts", page[0].file)
}
func TestNativeFactSpoolRejectsMalformedRunAndState(t *testing.T) {
	for _, mode := range []string{"magic", "count", "offset", "key", "repo", "truncated", "state", "trailing", "path", "missing", "missing-current"} {
		t.Run(mode, func(t *testing.T) {
			spool, err := newFactSpool()
			require.NoError(t, err)
			defer spool.close()
			require.NoError(t, spool.appendFiles([]stagedFileFacts{nativeFactRecord(t, "x.ts", "repo", "run")}))
			path := filepath.Join(spool.path, spool.levels[0])
			b, err := os.ReadFile(path)
			require.NoError(t, err)
			current := filepath.Join(spool.path, "CURRENT")
			switch mode {
			case "missing-current":
				require.NoError(t, os.Remove(current))
			case "magic":
				b[0] = '!'
			case "count":
				binary.BigEndian.PutUint64(b[8:16], math.MaxUint64)
			case "offset":
				binary.BigEndian.PutUint64(b[16:24], math.MaxUint64)
			case "key":
				offset := binary.BigEndian.Uint64(b[16:24])
				binary.BigEndian.PutUint32(b[offset:offset+4], math.MaxUint32)
			case "repo":
				offset := binary.BigEndian.Uint64(b[16:24])
				n := binary.BigEndian.Uint32(b[offset : offset+4])
				binary.BigEndian.PutUint32(b[offset+4+uint64(n):], math.MaxUint32)
			case "truncated":
				b = b[:8]
			case "state":
				require.NoError(t, os.WriteFile(current, []byte(`{"unknown":true}`), 0o600))
			case "trailing":
				f, openErr := os.OpenFile(current, os.O_APPEND|os.O_WRONLY, 0)
				require.NoError(t, openErr)
				_, err = f.WriteString(` {}`)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			case "path":
				require.NoError(t, os.WriteFile(current, []byte(`{"levels":["../outside"]}`), 0o600))
			case "missing":
				require.NoError(t, os.Remove(path))
			}
			if mode != "missing" {
				require.NoError(t, os.WriteFile(path, b, 0o600))
			}
			reopened, openErr := openFactSpool(spool.path)
			if mode == "offset" || mode == "key" || mode == "repo" {
				require.NoError(t, openErr)
				_, _, _, openErr = reopened.pageClass(context.Background(), classImports, "")
			}
			require.Error(t, openErr)
		})
	}
}
func TestNativeFactSpoolAliasSequenceOverflow(t *testing.T) {
	spool, err := newFactSpool()
	require.NoError(t, err)
	defer spool.close()
	before := spool.levels
	spool.sequence = math.MaxUint64
	require.Error(t, spool.appendAliases([]stagedResolvedAlias{{"type", "alias", "trait", "method"}}))
	require.Equal(t, before, spool.levels)
}
func TestNativeFactSpoolLongAliasIdentityIsLossless(t *testing.T) {
	spool, err := newFactSpool()
	require.NoError(t, err)
	defer spool.close()
	id := strings.Repeat("Type", (1<<20)/4+1)
	records := []stagedResolvedAlias{{id, "alias", "trait", "method"}, {id + "Other", "decoy", "other", "other"}}
	require.NoError(t, spool.appendAliases(records))
	reopened, err := openFactSpool(spool.path)
	require.NoError(t, err)
	aliases, err := reopened.aliasesForTypeIDs(t.Context(), []string{id})
	require.NoError(t, err)
	require.Equal(t, records[:1], aliases)
}

func TestNativeFactSpoolProviderFailureAndWriterReopen(t *testing.T) {
	g, root := buildFixture(t, map[string]string{"src/app.ts": `export class A { target():void {} caller():void { this.target(); } }`})
	provider := NewProvider(TypeScriptSpec(), zap.NewNop())
	redirectNativeFactTempRoot(t, filepath.Join(t.TempDir(), "missing", "tmp"))
	result, err := provider.EnrichRepoContext(t.Context(), g, "", root, nil)
	require.Error(t, err)
	require.Nil(t, result)
	redirectNativeFactTempRoot(t, t.TempDir())
	spool, err := newFactSpool()
	require.NoError(t, err)
	defer spool.close()
	refs := languageFiles(g, provider.spec, "", root)
	require.NotEmpty(t, refs)
	require.NoError(t, provider.stageRepoFacts(t.Context(), refs, spool))
	reopened, err := openFactSpool(spool.path)
	require.NoError(t, err)
	page, _, _, err := reopened.pageClass(t.Context(), classCalls, "")
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Len(t, page[0].calls, 1)
	require.Equal(t, "target", page[0].calls[0].method)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, provider.stageRepoFacts(ctx, refs, spool), context.Canceled)
	spool.close()
	_, err = os.Stat(spool.path)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func redirectNativeFactTempRoot(t *testing.T, path string) {
	t.Helper()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, path)
	}
	if os.TempDir() != path {
		t.Skipf("temp root not redirectable on this platform: %q", os.TempDir())
	}
}

func TestNativeFactSpoolImportsFailureNamesFile(t *testing.T) {
	spool, err := newFactSpool()
	require.NoError(t, err)
	defer spool.close()
	record := nativeFactRecord(t, "broken-imports.ts", "repo", "run")
	record.payloads[classImports] = []byte("!")
	require.NoError(t, spool.appendFiles([]stagedFileFacts{record}))
	page, _, _, err := spool.pageClass(t.Context(), classCalls, "")
	require.ErrorContains(t, err, "broken-imports.ts")
	require.Nil(t, page)
}
