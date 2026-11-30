//go:build unix

package goanalysis

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/semantic/lsp"
	"go.uber.org/zap"
)

// The TypeScript 7 timing (gtx-2u7c) answers one fixed identifier sample
// through two routes of the same native tsc 7.0.2: textDocument/definition
// over `tsc --lsp --stdio`, driven by Gortex's lsp.Client, and
// getSymbolsAtPositions over `tsc --api -async` (rebuild_ts7_test.go). It
// records per route the start to ready, the first answer, the answer rate
// after it, wall time, peak RSS and failures, compares the answers per
// position, and extrapolates to all identifiers.

const (
	rebuildTS7SampleSize  = 3000
	rebuildTS7CallTimeout = 30 * time.Second
)

// rebuildTS7LSPInit is the LSP initialize request. Without the
// workspace.configuration capability the 7.0.2 server reads
// initializationOptions.userPreferences as its "js/ts" settings
// (tsc/internal/lsp/server.go RequestConfiguration); automatic type
// acquisition off keeps it from running npm (project/session.go
// triggerATAForUpdatedProjects). Pushed diagnostics are off too.
func rebuildTS7LSPInit(root string) map[string]any {
	return map[string]any{
		"processId": os.Getpid(), "rootUri": rebuildTS7URI(root), "capabilities": map[string]any{},
		"workspaceFolders": []map[string]any{{"uri": rebuildTS7URI(root), "name": filepath.Base(root)}},
		"initializationOptions": map[string]any{
			"disablePushDiagnostics": true,
			"userPreferences":        map[string]any{"tsserver": map[string]any{"automaticTypeAcquisition": map[string]any{"enabled": false}}},
		},
	}
}

func rebuildTS7URI(path string) string { return (&url.URL{Scheme: "file", Path: path}).String() }

// rebuildTS7SamplePos is one sampled identifier: its file under the root,
// 1-based line and byte column, file UTF-16 offset (the API's position),
// UTF-16 character within the line (the LSP position) and context.
type rebuildTS7SamplePos struct {
	File      string `json:"file"`
	Line      int    `json:"line"`
	Column    int    `json:"column"`
	UTF16     uint32 `json:"utf16"`
	Character uint32 `json:"character"`
	Name      string `json:"name"`
	Context   string `json:"context"`
}

// rebuildTS7Sample takes every Nth identifier of files in file and offset
// order, N = max(1, total/size), and returns it with the total.
func rebuildTS7Sample(files []*rebuildTS7File, size int) ([]rebuildTS7SamplePos, int) {
	slices.SortFunc(files, func(a, b *rebuildTS7File) int { return strings.Compare(a.Rel, b.Rel) })
	total := 0
	for _, f := range files {
		total += len(f.Sites)
	}
	step := max(1, total/size)
	var sample []rebuildTS7SamplePos
	n := 0
	for _, f := range files {
		lineStarts := []uint32{0}
		u16 := uint32(0)
		for _, r := range string(f.Src) {
			u16 += uint32(utf16.RuneLen(r))
			if r == '\n' {
				lineStarts = append(lineStarts, u16)
			}
		}
		for _, s := range f.Sites {
			if n%step == 0 {
				sample = append(sample, rebuildTS7SamplePos{File: f.Rel, Line: s.Line, Column: s.Column, UTF16: s.UTF16, Character: s.UTF16 - lineStarts[s.Line-1], Name: s.Name, Context: s.Context})
			}
			n++
		}
	}
	return sample, total
}

// rebuildTS7ReadSample reads the sample JSONL back and refuses it when its
// sha256 is not the one recorded when it was written.
func rebuildTS7ReadSample(path, sha string) ([]rebuildTS7SamplePos, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != sha {
		return nil, fmt.Errorf("sample %s changed: sha256 %x, recorded %s", path, sum, sha)
	}
	var sample []rebuildTS7SamplePos
	for line := range strings.Lines(string(data)) {
		var p rebuildTS7SamplePos
		if err := json.Unmarshal([]byte(line), &p); err != nil {
			return nil, err
		}
		sample = append(sample, p)
	}
	return sample, nil
}

// rebuildTS7Route is one route's measurement. AnswerNS sums the answer
// times; a timeout is also a failure.
type rebuildTS7Route struct {
	StartToReadyNS, FirstAnswerNS, AnswerNS, WallNS, PeakRSSBytes int64
	Positions, Answered, Failures, Timeouts                       int
	PositionsPerSecondAfterFirst                                  float64
	FailureExamples                                               []string
	answers                                                       []string // per position: "ts:<rel>:<line>:<col>", an ext:: prefix or ""
	failed                                                        []bool
}

func (r *rebuildTS7Route) answer(i int, ns int64, loc string, err error) {
	r.AnswerNS += ns
	if r.Answered+r.Failures == 0 {
		r.FirstAnswerNS = ns
	}
	if err != nil {
		r.Failures++
		r.failed[i] = true
		if strings.Contains(err.Error(), "timeout") {
			r.Timeouts++
		}
		if len(r.FailureExamples) < 20 {
			r.FailureExamples = append(r.FailureExamples, err.Error())
		}
		return
	}
	r.Answered++
	r.answers[i] = loc
}

func (r *rebuildTS7Route) finish() {
	if rest := r.AnswerNS - r.FirstAnswerNS; rest > 0 {
		r.PositionsPerSecondAfterFirst = float64(r.Answered+r.Failures-1) / (float64(rest) / 1e9)
	}
}

func newRebuildTS7Route(n int) *rebuildTS7Route {
	return &rebuildTS7Route{Positions: n, answers: make([]string, n), failed: make([]bool, n)}
}

// rebuildTS7Location maps an LSP definition result (null, Location,
// Location[] or LocationLink[]) to the same form as the API's answers, from
// its first entry: a file outside the project's sources gets its ext::
// prefix, and a project file a byte column computed from the file.
func rebuildTS7Location(root string, raw json.RawMessage, texts map[string][]byte) (string, error) {
	type position struct{ Line, Character uint32 }
	type entry struct {
		URI                  string `json:"uri"`
		Range                struct{ Start position }
		TargetURI            string `json:"targetUri"`
		TargetSelectionRange struct{ Start position }
	}
	var entries []entry
	if trimmed := strings.TrimSpace(string(raw)); trimmed == "" || trimmed == "null" {
		return "", nil
	} else if strings.HasPrefix(trimmed, "{") {
		entries = make([]entry, 1)
		if err := json.Unmarshal(raw, &entries[0]); err != nil {
			return "", err
		}
	} else if err := json.Unmarshal(raw, &entries); err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "", nil
	}
	e := entries[0]
	uri, start := e.URI, e.Range.Start
	if uri == "" {
		uri, start = e.TargetURI, e.TargetSelectionRange.Start
	}
	u, err := url.Parse(uri)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, u.Path)
	inside := err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
	rel = filepath.ToSlash(rel)
	if ext, _ := rebuildTS7External(rel, inside, filepath.Base(u.Path)); ext != "" {
		return ext, nil
	}
	src := texts[rel]
	if src == nil {
		if src, err = os.ReadFile(u.Path); err != nil {
			return "", err
		}
		texts[rel] = src
	}
	lines := strings.SplitAfter(string(src), "\n")
	if int(start.Line) >= len(lines) {
		return "", fmt.Errorf("definition %s line %d outside the file", uri, start.Line)
	}
	column, u16 := 1, uint32(0)
	for _, r := range lines[start.Line] {
		if u16 >= start.Character {
			break
		}
		u16 += uint32(utf16.RuneLen(r))
		column += utf8.RuneLen(r)
	}
	return fmt.Sprintf("ts:%s:%d:%d", rel, start.Line+1, column), nil
}

// rebuildTS7LSPRoute opens each sampled file and asks textDocument/definition
// at each position, timing each call; start is when the server was started.
func rebuildTS7LSPRoute(c *lsp.Client, root string, sample []rebuildTS7SamplePos, start time.Time, timeout time.Duration) (*rebuildTS7Route, error) {
	route := newRebuildTS7Route(len(sample))
	if err := c.Call("initialize", rebuildTS7LSPInit(root), nil); err != nil {
		return nil, fmt.Errorf("initialize: %w", err)
	}
	route.StartToReadyNS = time.Since(start).Nanoseconds()
	if err := c.Notify("initialized", map[string]any{}); err != nil {
		return nil, err
	}
	c.SetCallTimeout(timeout)
	texts := map[string][]byte{}
	for _, p := range sample {
		if texts[p.File] != nil {
			continue
		}
		src, err := os.ReadFile(filepath.Join(root, p.File))
		if err != nil {
			return nil, err
		}
		texts[p.File] = src
		language := "typescript"
		if strings.HasSuffix(p.File, ".tsx") {
			language = "typescriptreact"
		}
		if err := c.Notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": rebuildTS7URI(filepath.Join(root, p.File)), "languageId": language, "version": 1, "text": string(src)}}); err != nil {
			return nil, err
		}
	}
	for i, p := range sample {
		var raw json.RawMessage
		t0 := time.Now()
		err := c.Call("textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": rebuildTS7URI(filepath.Join(root, p.File))}, "position": map[string]any{"line": p.Line - 1, "character": p.Character}}, &raw)
		ns := time.Since(t0).Nanoseconds()
		loc := ""
		if err == nil {
			loc, err = rebuildTS7Location(root, raw, texts)
		}
		if err != nil {
			err = fmt.Errorf("%s:%d:%d %s: %w", p.File, p.Line, p.Column, p.Name, err)
		}
		route.answer(i, ns, loc, err)
	}
	route.finish()
	return route, nil
}

// rebuildTS7APIRoute opens the project and asks getSymbolsAtPositions once
// per sampled file, resolving each symbol as the reference run does (a
// shorthand property reads its value symbol); a call's time, with its
// follow-up lookups, is shared evenly by its positions.
func rebuildTS7APIRoute(c *rebuildTS7Client, root string, sample []rebuildTS7SamplePos, start time.Time) (*rebuildTS7Route, error) {
	route := newRebuildTS7Route(len(sample))
	r, _, err := rebuildTS7Open(c, root)
	if err != nil {
		return nil, err
	}
	defer r.close()
	route.StartToReadyNS = time.Since(start).Nanoseconds()
	for lo := 0; lo < len(sample); {
		hi := lo
		for hi < len(sample) && sample[hi].File == sample[lo].File {
			hi++
		}
		positions := make([]uint32, hi-lo)
		for i := range positions {
			positions[i] = sample[lo+i].UTF16
		}
		name := filepath.Join(root, sample[lo].File)
		t0 := time.Now()
		symbols, err := r.symbolsAt(name, positions)
		locs, errs := make([]string, len(positions)), make([]error, len(positions))
		for i := range positions {
			if errs[i] = err; err != nil {
				continue
			}
			sym := symbols[i]
			if p := sample[lo+i]; p.Context == "shorthand" {
				site := rebuildTS7Site{Line: p.Line, Column: p.Column, UTF16: p.UTF16, UTF16End: p.UTF16 + uint32(len(utf16.Encode([]rune(p.Name)))), Name: p.Name, Source: rebuildTS7Span{File: p.File}}
				if sym, errs[i] = r.shorthandValue(name, site); errs[i] != nil {
					continue
				}
			}
			sym, ids, e := r.resolve(sym)
			if errs[i] = e; sym != nil {
				locs[i] = rebuildTS7Answer(ids[0])
			}
		}
		share := time.Since(t0).Nanoseconds() / int64(len(positions))
		for i := range positions {
			route.answer(lo+i, share, locs[i], errs[i])
		}
		lo = hi
	}
	route.finish()
	return route, nil
}

// rebuildTS7Answer drops the name from a declaration ID, so the API's answer
// compares with an LSP location: "ts:<rel>:<line>:<col>" or an ext::
// prefix.
func rebuildTS7Answer(id string) string {
	return id[:strings.LastIndex(id, ":")]
}

// rebuildTS7Agreement compares the two routes per position: equal,
// different, lsp_empty, api_empty, both_empty, or failed (on either side),
// with up to 20 examples of each.
func rebuildTS7Agreement(sample []rebuildTS7SamplePos, lspRoute, apiRoute *rebuildTS7Route) map[string]any {
	counts, examples := map[string]int{}, map[string][]string{}
	for i, p := range sample {
		l, a := lspRoute.answers[i], apiRoute.answers[i]
		var kind string
		switch {
		case lspRoute.failed[i] || apiRoute.failed[i]:
			kind = "failed"
		case l == "" && a == "":
			kind = "both_empty"
		case l == "":
			kind = "lsp_empty"
		case a == "":
			kind = "api_empty"
		case l == a:
			kind = "equal"
		default:
			kind = "different"
		}
		counts[kind]++
		if len(examples[kind]) < 20 && kind != "equal" {
			examples[kind] = append(examples[kind], fmt.Sprintf("%s:%d:%d %s lsp=%q api=%q", p.File, p.Line, p.Column, p.Name, l, a))
		}
	}
	return map[string]any{"counts": counts, "examples": examples}
}

// rebuildTS7Estimate is the labeled extrapolation of a route to all
// identifiers: start to ready plus the sampled answer time scaled by
// total/sample.
func rebuildTS7Estimate(route *rebuildTS7Route, total, sampled int) map[string]any {
	ns := route.StartToReadyNS + int64(float64(route.AnswerNS)*float64(total)/float64(max(sampled, 1)))
	return map[string]any{"kind": "estimate: start to ready + sampled answer time x identifiers/sample", "identifiers": total, "ns": ns}
}

// rebuildTS7PeakRSS is a finished process's peak RSS in bytes.
func rebuildTS7PeakRSS(state *os.ProcessState) int64 {
	u, ok := state.SysUsage().(*syscall.Rusage)
	if !ok {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return u.Maxrss
	}
	return u.Maxrss * 1024
}

// rebuildTS7LSPTransport spawns `tsc --lsp --stdio` for lsp.Client and keeps
// its process, so the timing can read the server's own peak RSS;
// lsp.SpawnTransport does not expose it.
type rebuildTS7LSPTransport struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr rebuildTS7Stderr
}

func (s *rebuildTS7LSPTransport) Start() (io.WriteCloser, io.Reader, error) {
	s.cmd.Stderr = &s.stderr
	stdin, err := s.cmd.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	stdout, err := s.cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	s.stdin = stdin
	return stdin, stdout, s.cmd.Start()
}

func (s *rebuildTS7LSPTransport) Stop() error {
	_ = s.stdin.Close()
	return s.cmd.Wait()
}

func (s *rebuildTS7LSPTransport) SendsShutdown() bool { return true }
func (s *rebuildTS7LSPTransport) Description() string { return "tsc --lsp --stdio" }

// rebuildTS7Command is a tsc process bound to ctx, killed at the end of the
// test when it has not exited.
func rebuildTS7Command(t *testing.T, ctx context.Context, binary string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.WaitDelay = 10 * time.Second
	t.Cleanup(func() {
		if cmd.Process != nil && cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return cmd
}

// rebuildTS7StartAPI starts `tsc --api -async` on root; stop closes its
// input, waits, and returns its peak RSS.
func rebuildTS7StartAPI(t *testing.T, ctx context.Context, binary, root string) (*rebuildTS7Client, func() int64, *rebuildTS7Stderr) {
	t.Helper()
	cmd := rebuildTS7Command(t, ctx, binary, "--api", "-async", "-cwd", root)
	stderr := &rebuildTS7Stderr{}
	cmd.Stderr = stderr
	in, err := cmd.StdinPipe()
	require.NoError(t, err)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	return &rebuildTS7Client{w: in, r: bufio.NewReader(out)}, func() int64 {
		require.NoError(t, in.Close())
		require.NoError(t, cmd.Wait(), "tsc --api stderr: %s", stderr.String())
		return rebuildTS7PeakRSS(cmd.ProcessState)
	}, stderr
}

// rebuildTS7Timing lists the project through the API, writes the sample, and
// times both routes on it; without TS7Binary it skips. TS7TimeoutSeconds
// (default 3600) bounds the whole timing, as it does the reference run.
func rebuildTS7Timing(t *testing.T, opts rebuildOptions) {
	t.Helper()
	if opts.TS7Binary == "" {
		t.Skip("TypeScript 7 timing needs recipe TS7Binary")
	}
	require.NotEmpty(t, opts.InputCommit, "recipe needs InputCommit")
	require.Equal(t, filepath.Clean(opts.Root), filepath.Clean(opts.TS7Project), "recipe TS7Project must be Root")
	root, err := filepath.EvalSymlinks(opts.TS7Project)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(opts.Out, 0o700))
	ctx, cancel := context.WithTimeout(t.Context(), time.Duration(cmp.Or(opts.TS7TimeoutSeconds, 3600))*time.Second)
	t.Cleanup(cancel)
	// Listing step: the project's own file list, then the sample.
	client, stop, stderr := rebuildTS7StartAPI(t, ctx, opts.TS7Binary, root)
	run, measured, err := rebuildTS7Open(client, root)
	require.NoError(t, err, "tsc --api stderr: %s", stderr.String())
	stop()
	var files []*rebuildTS7File
	for _, name := range measured {
		rel, _ := run.rel(name)
		f, err := run.file(name, rel)
		require.NoError(t, err)
		files = append(files, f)
	}
	sample, total := rebuildTS7Sample(files, rebuildTS7SampleSize)
	run.close()
	samplePath := filepath.Join(opts.Out, "ts7-sample.jsonl")
	rebuildJSONL(t, samplePath, sample)
	data, err := os.ReadFile(samplePath)
	require.NoError(t, err)
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	// LSP route.
	sample, err = rebuildTS7ReadSample(samplePath, sha)
	require.NoError(t, err)
	transport := &rebuildTS7LSPTransport{cmd: rebuildTS7Command(t, ctx, opts.TS7Binary, "--lsp", "--stdio")}
	transport.cmd.Dir = root
	start := time.Now()
	lspClient, err := lsp.NewClientWithTransport(transport, zap.NewNop())
	require.NoError(t, err)
	lspRoute, err := rebuildTS7LSPRoute(lspClient, root, sample, start, rebuildTS7CallTimeout)
	require.NoError(t, err, "tsc --lsp stderr: %s", transport.stderr.String())
	_ = lspClient.Shutdown()
	lspRoute.WallNS = time.Since(start).Nanoseconds()
	lspRoute.PeakRSSBytes = rebuildTS7PeakRSS(transport.cmd.ProcessState)
	// API route.
	sample, err = rebuildTS7ReadSample(samplePath, sha)
	require.NoError(t, err)
	start = time.Now()
	client, stop, stderr = rebuildTS7StartAPI(t, ctx, opts.TS7Binary, root)
	apiRoute, err := rebuildTS7APIRoute(client, root, sample, start)
	require.NoError(t, err, "tsc --api stderr: %s", stderr.String())
	apiRoute.PeakRSSBytes = stop()
	apiRoute.WallNS = time.Since(start).Nanoseconds()
	rebuildJSON(t, filepath.Join(opts.Out, "ts7-timing.json"), map[string]any{
		"recipe": opts, "sample": map[string]any{"path": samplePath, "sha256": sha, "positions": len(sample), "identifiers": total, "files": len(files)},
		"lsp": lspRoute, "api": apiRoute, "agreement": rebuildTS7Agreement(sample, lspRoute, apiRoute),
		"estimate": map[string]any{"lsp": rebuildTS7Estimate(lspRoute, total, len(sample)), "api": rebuildTS7Estimate(apiRoute, total, len(sample))},
		"fidelity": map[string]string{
			"order":    "listing (API) first, then the LSP route, then the API route: both timed routes start with a warm OS file cache",
			"ata":      "automatic type acquisition off through initializationOptions.userPreferences (no npm)",
			"lsp_peak": "the LSP server's own rusage, through a test transport around lsp.Client (lsp.SpawnTransport hides the process)",
			"api_time": "one getSymbolsAtPositions call per sampled file plus its alias and declaration lookups, shared evenly by its positions",
		},
	})
	fmt.Printf("P0_TS7_TIMING sample=%d identifiers=%d lsp_ready_ns=%d api_ready_ns=%d\n", len(sample), total, lspRoute.StartToReadyNS, apiRoute.StartToReadyNS)
}

// TestRebuildTS7Timing is the opt-in timing: a recipe
// (-rebuild-accuracy-config) with TS7Binary, TS7Project (= Root), Out and
// InputCommit.
func TestRebuildTS7Timing(t *testing.T) {
	if *rebuildAccuracyConfig == "" {
		t.Skip("TypeScript 7 timing requires -rebuild-accuracy-config")
	}
	var opts rebuildOptions
	data, err := os.ReadFile(*rebuildAccuracyConfig)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &opts))
	rebuildTS7Timing(t, opts)
}

// rebuildTS7PipeTransport carries an lsp.Client over pipes to a fake server.
type rebuildTS7PipeTransport struct {
	w io.WriteCloser
	r io.Reader
}

func (p *rebuildTS7PipeTransport) Start() (io.WriteCloser, io.Reader, error) { return p.w, p.r, nil }
func (p *rebuildTS7PipeTransport) Stop() error                               { return p.w.Close() }
func (p *rebuildTS7PipeTransport) SendsShutdown() bool                       { return true }
func (p *rebuildTS7PipeTransport) Description() string                       { return "fake tsc --lsp" }

func TestRebuildTS7TimingControls(t *testing.T) {
	t.Run("skips-without-binary", func(t *testing.T) {
		skipped := false
		t.Run("run", func(t *testing.T) {
			defer func() { skipped = t.Skipped() }()
			rebuildTS7Timing(t, rebuildOptions{InputCommit: "c"})
		})
		require.True(t, skipped)
	})
	t.Run("sample-every-nth-in-utf16", func(t *testing.T) {
		// Given five identifiers, one after an emoji on its line.
		x, _, err := rebuildTS7Parse("x.ts", []byte("const e = \"😀\"; foo(e)\nbar()\n"))
		require.NoError(t, err)
		y, _, err := rebuildTS7Parse("y.ts", []byte("baz()\n"))
		require.NoError(t, err)
		// When two are asked for, every second one is taken.
		sample, total := rebuildTS7Sample([]*rebuildTS7File{y, x}, 2)
		require.Equal(t, 5, total)
		require.Equal(t, []rebuildTS7SamplePos{
			{File: "x.ts", Line: 1, Column: 7, UTF16: 6, Character: 6, Name: "e", Context: "other"},
			{File: "x.ts", Line: 1, Column: 23, UTF16: 20, Character: 20, Name: "e", Context: "other"},
			{File: "y.ts", Line: 1, Column: 1, UTF16: 0, Character: 0, Name: "baz", Context: "call"},
		}, sample)
		// And the file reads back only with its recorded sha256.
		path := filepath.Join(t.TempDir(), "sample.jsonl")
		rebuildJSONL(t, path, sample)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		sum := sha256.Sum256(data)
		back, err := rebuildTS7ReadSample(path, hex.EncodeToString(sum[:]))
		require.NoError(t, err)
		require.Equal(t, sample, back)
		require.NoError(t, os.WriteFile(path, append(data, '\n'), 0o644))
		_, err = rebuildTS7ReadSample(path, hex.EncodeToString(sum[:]))
		require.ErrorContains(t, err, "changed")
	})
	t.Run("fake-servers-time-and-compare-both-routes", func(t *testing.T) {
		// Given the fake project, its API server, and every identifier.
		api := rebuildTS7FakeProject(t)
		root, files := api.Root, api.Files
		var parsed []*rebuildTS7File
		for _, name := range []string{"a.ts", "b.ts"} {
			f, _, err := rebuildTS7Parse(name, []byte(files[name]))
			require.NoError(t, err)
			parsed = append(parsed, f)
		}
		sample, _ := rebuildTS7Sample(parsed, 100)
		require.Len(t, sample, 10)
		// And an LSP server that answers by the name at each position: one
		// different answer, one null, one error and one never answered.
		loc := func(file string, line, character int) map[string]any {
			return map[string]any{"uri": rebuildTS7URI(file), "range": map[string]any{"start": map[string]any{"line": line, "character": character}, "end": map[string]any{"line": line, "character": character}}}
		}
		answers := map[string]any{
			"a.ts:2:s": loc(filepath.Join(root, "a.ts"), 2, 6), "a.ts:3:a": loc(filepath.Join(root, "a.ts"), 3, 16),
			"a.ts:3:b": loc(filepath.Join(root, "b.ts"), 0, 16), "a.ts:3:C": []any{map[string]any{"targetUri": rebuildTS7URI(filepath.Join(root, "b.ts")), "targetSelectionRange": map[string]any{"start": map[string]any{"line": 3, "character": 13}}}},
			"a.ts:4:console": []any{loc("/lib/lib.d.ts", 0, 0)}, "a.ts:4:log": nil, "a.ts:4:s": loc(filepath.Join(root, "a.ts"), 2, 0),
			"b.ts:3:C": loc(filepath.Join(root, "b.ts"), 3, 13),
		}
		clientIn, serverOut := io.Pipe()
		serverIn, clientOut := io.Pipe()
		var opened []string
		var init map[string]any
		go func() {
			defer serverOut.Close()
			in := bufio.NewReader(serverIn)
			for {
				body, err := rebuildTS7Read(in)
				if err != nil {
					return
				}
				var msg struct {
					ID     *int           `json:"id"`
					Method string         `json:"method"`
					Params map[string]any `json:"params"`
				}
				require.NoError(t, json.Unmarshal(body, &msg))
				var result any
				errText := ""
				switch msg.Method {
				case "initialize":
					init = msg.Params
					result = map[string]any{"capabilities": map[string]any{}}
				case "textDocument/didOpen":
					doc := msg.Params["textDocument"].(map[string]any)
					u, _ := url.Parse(doc["uri"].(string))
					rel, _ := filepath.Rel(root, u.Path)
					if doc["text"] != files[rel] || doc["languageId"] != "typescript" {
						t.Errorf("didOpen %v", doc)
					}
					opened = append(opened, rel)
				case "textDocument/definition":
					u, _ := url.Parse(msg.Params["textDocument"].(map[string]any)["uri"].(string))
					rel, _ := filepath.Rel(root, u.Path)
					pos := msg.Params["position"].(map[string]any)
					line, character := int(pos["line"].(float64)), int(pos["character"].(float64))
					text := utf16.Encode([]rune(strings.Split(files[rel], "\n")[line]))
					if character > len(text) {
						t.Errorf("definition %s:%d:%d past the line", rel, line, character)
						character = len(text)
					}
					end := character
					for end < len(text) && (text[end] == '_' || text[end] < 128 && (text[end] >= 'a' && text[end] <= 'z' || text[end] >= 'A' && text[end] <= 'Z')) {
						end++
					}
					key := fmt.Sprintf("%s:%d:%s", rel, line, string(utf16.Decode(text[character:end])))
					switch key {
					case "a.ts:4:a":
						continue // never answered: the client times out
					case "b.ts:0:b":
						errText = "no definition provider"
					default:
						var ok bool
						if result, ok = answers[key]; !ok {
							t.Errorf("definition at %s", key)
						}
					}
				}
				if msg.ID == nil || msg.Method == "exit" {
					continue
				}
				resp := map[string]any{"jsonrpc": "2.0", "id": *msg.ID, "result": result}
				if errText != "" {
					resp = map[string]any{"jsonrpc": "2.0", "id": *msg.ID, "error": map[string]any{"code": -32603, "message": errText}}
				}
				data, _ := json.Marshal(resp)
				_ = rebuildTS7Write(serverOut, data)
			}
		}()
		lspClient, err := lsp.NewClientWithTransport(&rebuildTS7PipeTransport{w: clientOut, r: clientIn}, zap.NewNop())
		require.NoError(t, err)
		// When both routes answer the sample.
		lspRoute, err := rebuildTS7LSPRoute(lspClient, root, sample, time.Now(), 300*time.Millisecond)
		require.NoError(t, err)
		_ = lspClient.Shutdown()
		apiRoute, err := rebuildTS7APIRoute(api.Connect(), root, sample, time.Now())
		require.NoError(t, err)
		// Then initialize turned type acquisition off without the
		// workspace.configuration capability, and each file was opened once.
		require.Equal(t, false, init["initializationOptions"].(map[string]any)["userPreferences"].(map[string]any)["tsserver"].(map[string]any)["automaticTypeAcquisition"].(map[string]any)["enabled"])
		require.NotContains(t, init["capabilities"], "workspace")
		require.Equal(t, []string{"a.ts", "b.ts"}, opened)
		// And the routes count their answers, failures and timeouts.
		require.Equal(t, []int{10, 8, 2, 1}, []int{lspRoute.Positions, lspRoute.Answered, lspRoute.Failures, lspRoute.Timeouts})
		require.Equal(t, []int{10, 10, 0, 0}, []int{apiRoute.Positions, apiRoute.Answered, apiRoute.Failures, apiRoute.Timeouts})
		require.Positive(t, lspRoute.FirstAnswerNS)
		require.GreaterOrEqual(t, lspRoute.AnswerNS, int64(300*time.Millisecond))
		// And the comparison sees six equal answers, the one different, the
		// null on both sides and the two LSP failures.
		agreement := rebuildTS7Agreement(sample, lspRoute, apiRoute)
		require.Equal(t, map[string]int{"equal": 6, "different": 1, "both_empty": 1, "failed": 2}, agreement["counts"])
		require.Equal(t, []string{`a.ts:5:16 s lsp="ts:a.ts:3:1" api="ts:a.ts:3:7"`}, agreement["examples"].(map[string][]string)["different"])
		require.Equal(t, int64(1000)+int64(500)*3, rebuildTS7Estimate(&rebuildTS7Route{StartToReadyNS: 1000, AnswerNS: 500}, 30, 10)["ns"])
	})
	t.Run("api-route-reads-shorthand-values", func(t *testing.T) {
		// Given a shorthand property whose position's symbol is the
		// property, and whose value symbol is the constant y.
		f := newRebuildTS7FakeAPI(t, map[string]string{"s.ts": "const y = 1\nconst obj = { y }\n"})
		f.Names = []string{"s.ts"}
		f.Nodes["s.ts"] = []rebuildTS7FakeNode{{Text: "y = 1"}, {Text: " y", After: "obj = {"}, {Text: "y", After: "obj = { ", Parent: 2}}
		y := &rebuildTS7Symbol{ID: 1, Name: "y", Flags: 2, Declarations: []string{f.Handle("s.ts", 1)}}
		f.Symbols["s.ts"] = map[string]*rebuildTS7Symbol{"y": y, "y@2": {ID: 2, Name: "y", Flags: 4, Declarations: []string{f.Handle("s.ts", 2)}}}
		f.Shorthand[f.Handle("s.ts", 2)] = y
		parsed, _, err := rebuildTS7Parse("s.ts", []byte(f.Files["s.ts"]))
		require.NoError(t, err)
		sample, _ := rebuildTS7Sample([]*rebuildTS7File{parsed}, 100)
		// When the API route answers the sample.
		route, err := rebuildTS7APIRoute(f.Connect(), f.Root, sample, time.Now())
		require.NoError(t, err)
		// Then the shorthand answers with y's declaration, as the
		// declaration does; obj has no symbol.
		require.Equal(t, []string{"ts:s.ts:1:7", "", "ts:s.ts:1:7"}, route.answers)
	})
}
