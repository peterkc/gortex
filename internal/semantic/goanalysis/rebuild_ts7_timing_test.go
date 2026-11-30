//go:build unix

package goanalysis

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
// position, and extrapolates to all identifiers. Ready is the project
// loaded and one untimed warm-up answered; per-call bounds start there.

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

// rebuildTS7OddLines reports a lone CR, U+2028 or U+2029 in src. The LSP
// may end a line there where tree-sitter does not, so a position or an
// answer in such a file could be on the wrong line.
func rebuildTS7OddLines(src []byte) bool {
	s := string(src)
	return strings.Count(s, "\r") != strings.Count(s, "\r\n") || strings.ContainsAny(s, "\u2028\u2029")
}

// rebuildTS7Sample takes every Nth identifier of files in file and offset
// order, N = ceil(total/size), leaving out files with odd line ends. It
// returns the sample, the total and the identifiers left out.
func rebuildTS7Sample(files []*rebuildTS7File, size int) ([]rebuildTS7SamplePos, int, int) {
	slices.SortFunc(files, func(a, b *rebuildTS7File) int { return strings.Compare(a.Rel, b.Rel) })
	total := 0
	for _, f := range files {
		total += len(f.Sites)
	}
	step := max(1, (total+size-1)/size)
	var sample []rebuildTS7SamplePos
	n, odd := 0, 0
	for _, f := range files {
		if rebuildTS7OddLines(f.Src) {
			n, odd = n+len(f.Sites), odd+len(f.Sites)
			continue
		}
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
	return sample, total, odd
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

// rebuildTS7Route is one route's measurement. Ready is the server started,
// the project loaded and one untimed warm-up answered. FirstAnswerNS is
// the first call that answered, which answered FirstPositions positions (1
// on the LSP route, the first file's on the API route). AnsweredNS and
// FailedNS sum the answer times of answered and failed positions; a timeout
// is also a failure.
type rebuildTS7Route struct {
	StartToReadyNS, FirstAnswerNS, AnsweredNS, FailedNS, WallNS, PeakRSSBytes int64
	Positions, FirstPositions, Answered, Failures, Timeouts                   int
	PositionsPerSecondAfterFirst                                              float64
	FailureExamples                                                           []string
	answers                                                                   [][]string // per position: every location, "ts:<rel>:<line>:<col>" or an ext:: prefix
	failed                                                                    []bool
}

func (r *rebuildTS7Route) answer(i int, ns int64, locs []string, err error, timeout bool) {
	if err != nil {
		r.FailedNS += ns
		r.Failures++
		r.failed[i] = true
		if timeout {
			r.Timeouts++
		}
		if len(r.FailureExamples) < 20 {
			r.FailureExamples = append(r.FailureExamples, err.Error())
		}
		return
	}
	r.AnsweredNS += ns
	r.Answered++
	r.answers[i] = locs
}

func (r *rebuildTS7Route) finish() {
	if rest := r.AnsweredNS - r.FirstAnswerNS; rest > 0 && r.Answered > r.FirstPositions {
		r.PositionsPerSecondAfterFirst = float64(r.Answered-r.FirstPositions) / (float64(rest) / 1e9)
	}
}

func newRebuildTS7Route(n int) *rebuildTS7Route {
	return &rebuildTS7Route{Positions: n, answers: make([][]string, n), failed: make([]bool, n)}
}

// rebuildTS7Location maps an LSP definition result (null, Location,
// Location[] or LocationLink[]) to the same form as the API's answers, one
// per entry: a file outside the project's sources gets its ext:: prefix,
// and a project file a byte column computed from the file. An answer into a
// file with odd line ends fails.
func rebuildTS7Location(root string, raw json.RawMessage, texts map[string][]byte) ([]string, error) {
	type position struct{ Line, Character uint32 }
	type entry struct {
		URI                  string `json:"uri"`
		Range                struct{ Start position }
		TargetURI            string `json:"targetUri"`
		TargetSelectionRange struct{ Start position }
	}
	var entries []entry
	if trimmed := strings.TrimSpace(string(raw)); trimmed == "" || trimmed == "null" {
		return nil, nil
	} else if strings.HasPrefix(trimmed, "{") {
		entries = make([]entry, 1)
		if err := json.Unmarshal(raw, &entries[0]); err != nil {
			return nil, err
		}
	} else if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}
	var locs []string
	for _, e := range entries {
		uri, start := e.URI, e.Range.Start
		if uri == "" {
			uri, start = e.TargetURI, e.TargetSelectionRange.Start
		}
		u, err := url.Parse(uri)
		if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(root, u.Path)
		inside := err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
		rel = filepath.ToSlash(rel)
		if ext, _ := rebuildTS7External(rel, inside, filepath.Base(u.Path)); ext != "" {
			locs = append(locs, ext)
			continue
		}
		src := texts[rel]
		if src == nil {
			if src, err = os.ReadFile(u.Path); err != nil {
				return nil, err
			}
			texts[rel] = src
		}
		if rebuildTS7OddLines(src) {
			return nil, fmt.Errorf("definition in %s, which has a lone CR, U+2028 or U+2029", rel)
		}
		lines := strings.SplitAfter(string(src), "\n")
		if int(start.Line) >= len(lines) {
			return nil, fmt.Errorf("definition %s line %d outside the file", uri, start.Line)
		}
		column, u16 := 1, uint32(0)
		for _, r := range lines[start.Line] {
			if u16 >= start.Character {
				break
			}
			u16 += uint32(utf16.RuneLen(r))
			column += utf8.RuneLen(r)
		}
		locs = append(locs, fmt.Sprintf("ts:%s:%d:%d", rel, start.Line+1, column))
	}
	return locs, nil
}

// rebuildTS7Null answers a server request with null, as Gortex's provider
// answers client/registerCapability. It is generic because lsp.RequestHandler
// returns the lsp package's unexported error type.
func rebuildTS7Null[E any](string, json.RawMessage) (any, E) {
	var none E
	return nil, none
}

// rebuildTS7SameFile reports whether two paths name one file.
func rebuildTS7SameFile(a, b string) bool {
	if a == b {
		return true
	}
	sa, errA := os.Stat(a)
	sb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(sa, sb)
}

// rebuildTS7LSPRoute initializes the server, opens each sampled file and
// asks custom/projectInfo for each: the first answer is the untimed warm-up
// that loads the project and marks ready, and a file whose project is not
// <root>/tsconfig.json fails the route. After ready each call is bounded by
// timeout, and textDocument/definition is asked and timed at each
// position. The route fails when the server exits; start is when the server
// was started.
func rebuildTS7LSPRoute(c *lsp.Client, root string, sample []rebuildTS7SamplePos, start time.Time, timeout time.Duration) (*rebuildTS7Route, error) {
	route := newRebuildTS7Route(len(sample))
	c.OnRequest("client/registerCapability", rebuildTS7Null)
	if err := c.Call("initialize", rebuildTS7LSPInit(root), nil); err != nil {
		return nil, fmt.Errorf("initialize: %w", err)
	}
	if err := c.Notify("initialized", map[string]any{}); err != nil {
		return nil, err
	}
	texts := map[string][]byte{}
	var opened []string
	for _, p := range sample {
		if texts[p.File] != nil {
			continue
		}
		src, err := os.ReadFile(filepath.Join(root, p.File))
		if err != nil {
			return nil, err
		}
		texts[p.File] = src
		opened = append(opened, p.File)
		language := "typescript"
		if strings.HasSuffix(p.File, ".tsx") {
			language = "typescriptreact"
		}
		if err := c.Notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": rebuildTS7URI(filepath.Join(root, p.File)), "languageId": language, "version": 1, "text": string(src)}}); err != nil {
			return nil, err
		}
	}
	config := filepath.Join(root, "tsconfig.json")
	for i, file := range opened {
		var info struct {
			ConfigFilePath string `json:"configFilePath"`
		}
		if err := c.Call("custom/projectInfo", map[string]any{"textDocument": map[string]any{"uri": rebuildTS7URI(filepath.Join(root, file))}}, &info); err != nil {
			return nil, fmt.Errorf("custom/projectInfo %s: %w", file, err)
		}
		if i == 0 {
			route.StartToReadyNS = time.Since(start).Nanoseconds()
		}
		if !rebuildTS7SameFile(info.ConfigFilePath, config) {
			return nil, fmt.Errorf("%s is in project %q, not %s", file, info.ConfigFilePath, config)
		}
	}
	c.SetCallTimeout(timeout)
	for i, p := range sample {
		var raw json.RawMessage
		t0 := time.Now()
		err := c.Call("textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": rebuildTS7URI(filepath.Join(root, p.File))}, "position": map[string]any{"line": p.Line - 1, "character": p.Character}}, &raw)
		ns := time.Since(t0).Nanoseconds()
		timedOut := err != nil && strings.HasPrefix(err.Error(), "LSP call textDocument/definition: timeout after")
		var locs []string
		if err == nil {
			locs, err = rebuildTS7Location(root, raw, texts)
		}
		if err != nil {
			select {
			case <-c.Done():
				return nil, fmt.Errorf("LSP server exited at position %d of %d (%s:%d:%d): %w", i+1, len(sample), p.File, p.Line, p.Column, err)
			default:
			}
			err = fmt.Errorf("%s:%d:%d %s: %w", p.File, p.Line, p.Column, p.Name, err)
		} else if route.FirstPositions == 0 {
			route.FirstAnswerNS, route.FirstPositions = ns, 1
		}
		route.answer(i, ns, locs, err, timedOut)
	}
	route.finish()
	return route, nil
}

// rebuildTS7APIRoute opens the project (its updateSnapshot load marks
// ready) and asks getSymbolsAtPositions once per sampled file, resolving
// each symbol as the reference run does (a shorthand property reads its
// value symbol). Only server round trips are timed: a file's round trips,
// its follow-up lookups included, are shared evenly by its positions, and
// the first file's whole time is the first answer.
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
		rtt := c.rtt
		symbols, err := r.symbolsAt(name, positions)
		answers, errs := make([][]string, len(positions)), make([]error, len(positions))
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
				answers[i] = rebuildTS7Answers(r, sym, ids)
			}
		}
		fileNS := (c.rtt - rtt).Nanoseconds()
		answered := route.Answered
		for i := range positions {
			route.answer(lo+i, fileNS/int64(len(positions)), answers[i], errs[i], false)
		}
		if route.FirstPositions == 0 && route.Answered > answered {
			route.FirstAnswerNS, route.FirstPositions = fileNS, route.Answered-answered
		}
		lo = hi
	}
	route.finish()
	return route, nil
}

// rebuildTS7Answers maps a symbol's declaration IDs to LSP locations: a
// project declaration's name position, or the ext:: ID less ":"+name (the
// name may hold a colon, as an ambient module's "node:fs" does).
func rebuildTS7Answers(r *rebuildTS7Run, sym *rebuildTS7Symbol, ids []string) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		if d, ok := r.decls[id]; ok {
			out[i] = fmt.Sprintf("ts:%s:%d:%d", d.File, d.Line, d.Column)
		} else {
			out[i] = strings.TrimSuffix(id, ":"+sym.Name)
		}
	}
	return out
}

// rebuildTS7AgreementRow is one sampled position's answers on both routes.
type rebuildTS7AgreementRow struct {
	Index int `json:"index"`
	rebuildTS7SamplePos
	Kind      string   `json:"kind"`
	LSP       []string `json:"lsp"`
	API       []string `json:"api"`
	LSPFailed bool     `json:"lsp_failed"`
	APIFailed bool     `json:"api_failed"`
}

// rebuildTS7Agreement compares the two routes per position: equal (the
// LSP's first location is any of the symbol's declarations), different,
// lsp_empty, api_empty, both_empty, or failed (on either side). It counts
// each kind but equal by context too, keeps up to 20 examples of each, and
// returns every row.
func rebuildTS7Agreement(sample []rebuildTS7SamplePos, lspRoute, apiRoute *rebuildTS7Route) (map[string]any, []rebuildTS7AgreementRow) {
	counts, byContext, examples := map[string]int{}, map[string]map[string]int{}, map[string][]string{}
	rows := make([]rebuildTS7AgreementRow, len(sample))
	for i, p := range sample {
		l, a := lspRoute.answers[i], apiRoute.answers[i]
		row := rebuildTS7AgreementRow{Index: i, rebuildTS7SamplePos: p, LSP: l, API: a, LSPFailed: lspRoute.failed[i], APIFailed: apiRoute.failed[i]}
		switch {
		case row.LSPFailed || row.APIFailed:
			row.Kind = "failed"
		case len(l) == 0 && len(a) == 0:
			row.Kind = "both_empty"
		case len(l) == 0:
			row.Kind = "lsp_empty"
		case len(a) == 0:
			row.Kind = "api_empty"
		case slices.Contains(a, l[0]):
			row.Kind = "equal"
		default:
			row.Kind = "different"
		}
		counts[row.Kind]++
		if row.Kind != "equal" {
			if byContext[row.Kind] == nil {
				byContext[row.Kind] = map[string]int{}
			}
			byContext[row.Kind][p.Context]++
			if len(examples[row.Kind]) < 20 {
				examples[row.Kind] = append(examples[row.Kind], fmt.Sprintf("%s:%d:%d %s %s lsp=%q api=%q", p.File, p.Line, p.Column, p.Name, p.Context, l, a))
			}
		}
		rows[i] = row
	}
	return map[string]any{"counts": counts, "by_context": byContext, "examples": examples}, rows
}

// rebuildTS7Estimate is the labeled extrapolation of a route to all
// identifiers from its answered positions.
func rebuildTS7Estimate(route *rebuildTS7Route, total int) map[string]any {
	ns := route.StartToReadyNS + route.FirstAnswerNS
	if later := route.Answered - route.FirstPositions; later > 0 {
		ns += int64(float64(route.AnsweredNS-route.FirstAnswerNS) * float64(total-route.FirstPositions) / float64(later))
	}
	return map[string]any{"kind": "estimate from answered positions: ready + first answer + later answer time x (identifiers - first positions)/(answered - first positions)", "identifiers": total, "ns": ns}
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
	sample, total, odd := rebuildTS7Sample(files, rebuildTS7SampleSize)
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
	require.NoError(t, lspClient.Shutdown(), "tsc --lsp stderr: %s", transport.stderr.String())
	lspRoute.WallNS = time.Since(start).Nanoseconds()
	lspRoute.PeakRSSBytes = rebuildTS7PeakRSS(transport.cmd.ProcessState)
	rebuildJSON(t, filepath.Join(opts.Out, "ts7-timing-lsp.json"), lspRoute)
	// API route.
	sample, err = rebuildTS7ReadSample(samplePath, sha)
	require.NoError(t, err)
	start = time.Now()
	client, stop, stderr = rebuildTS7StartAPI(t, ctx, opts.TS7Binary, root)
	apiRoute, err := rebuildTS7APIRoute(client, root, sample, start)
	require.NoError(t, err, "tsc --api stderr: %s", stderr.String())
	apiRoute.PeakRSSBytes = stop()
	apiRoute.WallNS = time.Since(start).Nanoseconds()
	reference := map[string]any{"note": "no ts7-execution.json for this InputCommit in Out"}
	if data, err := os.ReadFile(filepath.Join(opts.Out, "ts7-execution.json")); err == nil {
		var ref struct {
			Recipe        rebuildOptions `json:"recipe"`
			CollectWallNS int64          `json:"collect_wall_ns"`
		}
		require.NoError(t, json.Unmarshal(data, &ref))
		if ref.Recipe.InputCommit == opts.InputCommit {
			reference = map[string]any{"collect_wall_ns": ref.CollectWallNS, "note": "measured, not estimated: the reference run's tsc start to exit over every identifier"}
		}
	}
	agreement, rows := rebuildTS7Agreement(sample, lspRoute, apiRoute)
	rebuildJSONL(t, filepath.Join(opts.Out, "ts7-agreement.jsonl"), rows)
	rebuildJSON(t, filepath.Join(opts.Out, "ts7-timing.json"), map[string]any{
		"recipe": opts, "sample": map[string]any{"path": samplePath, "sha256": sha, "positions": len(sample), "identifiers": total, "odd_line_identifiers_left_out": odd, "files": len(files)},
		"lsp": lspRoute, "api": apiRoute, "agreement": agreement,
		"estimate": map[string]any{"lsp": rebuildTS7Estimate(lspRoute, total), "api": rebuildTS7Estimate(apiRoute, total), "api_reference_run": reference},
		"fidelity": map[string]string{
			"order":    "listing (API) first, then the LSP route, then the API route: both timed routes start with a warm OS file cache",
			"ready":    "LSP: initialize, initialized, every didOpen and the first custom/projectInfo answered; API: initialize, updateSnapshot and getSourceFileNames. The per-call bound applies only after ready",
			"ata":      "automatic type acquisition off through initializationOptions.userPreferences (no npm); client/registerCapability answered with null, as Gortex does",
			"lsp_peak": "the LSP server's own rusage, through a test transport around lsp.Client (lsp.SpawnTransport hides the process)",
			"lsp_time": "each textDocument/definition round trip; client-side mapping of the answer is not timed",
			"api_time": "server round trips only (request write to response read) of one getSymbolsAtPositions call per sampled file and its alias, shorthand and getSourceFile lookups, shared evenly by its positions; client-side parsing is not timed",
			"project":  "every opened file's LSP project is <root>/tsconfig.json (custom/projectInfo), the project the API opens",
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

// rebuildTS7FakeLSP serves the LSP to the controls over pipes. It checks
// each didOpen against Files, asks client/registerCapability after
// initialized and keeps the client's reply, answers custom/projectInfo with
// <Root>/tsconfig.json unless Config names another file (the first after
// Slow), and answers textDocument/definition through Answer, keyed
// "<file>:<0-based line>:<name>". Answer's error text "hang" sends no
// reply, and "exit" closes the server.
type rebuildTS7FakeLSP struct {
	t        *testing.T
	Root     string
	Files    map[string]string
	Answer   func(key string) (result any, errText string)
	Config   map[string]string
	Slow     time.Duration
	Init     map[string]any
	Opened   []string
	Register json.RawMessage
	client   *lsp.Client
	done     chan struct{}
}

func (f *rebuildTS7FakeLSP) Connect() *lsp.Client {
	t := f.t
	clientIn, serverOut := io.Pipe()
	serverIn, clientOut := io.Pipe()
	f.done = make(chan struct{})
	rel := func(uri string) string {
		u, _ := url.Parse(uri)
		rel, _ := filepath.Rel(f.Root, u.Path)
		return rel
	}
	// Frames go out through a queue, as a pipe's buffer would carry them:
	// the client's reader may be writing its reply to a server request.
	frames := make(chan []byte, 1024)
	go func() {
		for data := range frames {
			_ = rebuildTS7Write(serverOut, data)
		}
		_ = serverOut.Close()
	}()
	write := func(msg map[string]any) {
		data, _ := json.Marshal(msg)
		frames <- data
	}
	go func() {
		defer close(f.done)
		defer close(frames)
		in := bufio.NewReader(serverIn)
		slow := f.Slow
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
			if err := json.Unmarshal(body, &msg); err != nil {
				t.Errorf("fake LSP read %s: %v", body, err)
				return
			}
			var result any
			errText := ""
			switch msg.Method {
			case "":
				f.Register = body
				continue
			case "initialize":
				f.Init = msg.Params
				result = map[string]any{"capabilities": map[string]any{}}
			case "initialized":
				write(map[string]any{"jsonrpc": "2.0", "id": 1000, "method": "client/registerCapability", "params": map[string]any{"registrations": []any{}}})
			case "textDocument/didOpen":
				doc := msg.Params["textDocument"].(map[string]any)
				if doc["text"] != f.Files[rel(doc["uri"].(string))] || doc["languageId"] != "typescript" {
					t.Errorf("didOpen %v", doc)
				}
				f.Opened = append(f.Opened, rel(doc["uri"].(string)))
			case "custom/projectInfo":
				time.Sleep(slow)
				slow = 0
				file := rel(msg.Params["textDocument"].(map[string]any)["uri"].(string))
				result = map[string]any{"configFilePath": cmp.Or(f.Config[file], filepath.Join(f.Root, "tsconfig.json"))}
			case "textDocument/definition":
				file := rel(msg.Params["textDocument"].(map[string]any)["uri"].(string))
				pos := msg.Params["position"].(map[string]any)
				line, character := int(pos["line"].(float64)), int(pos["character"].(float64))
				text := utf16.Encode([]rune(strings.Split(f.Files[file], "\n")[line]))
				if character > len(text) {
					t.Errorf("definition %s:%d:%d past the line", file, line, character)
					character = len(text)
				}
				end := character
				for end < len(text) && (text[end] == '_' || text[end] < 128 && (text[end] >= 'a' && text[end] <= 'z' || text[end] >= 'A' && text[end] <= 'Z')) {
					end++
				}
				result, errText = f.Answer(fmt.Sprintf("%s:%d:%s", file, line, string(utf16.Decode(text[character:end]))))
				switch errText {
				case "hang":
					continue
				case "exit":
					return
				}
			}
			if msg.ID == nil {
				continue
			}
			if errText != "" {
				write(map[string]any{"jsonrpc": "2.0", "id": *msg.ID, "error": map[string]any{"code": -32603, "message": errText}})
			} else {
				write(map[string]any{"jsonrpc": "2.0", "id": *msg.ID, "result": result})
			}
		}
	}()
	c, err := lsp.NewClientWithTransport(&rebuildTS7PipeTransport{w: clientOut, r: clientIn}, zap.NewNop())
	require.NoError(t, err)
	f.client = c
	return c
}

// Shutdown shuts the client down and waits for the server to finish.
func (f *rebuildTS7FakeLSP) Shutdown() error {
	err := f.client.Shutdown()
	<-f.done
	return err
}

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
		// When three are asked for, every second one is taken (5/3 rounded
		// up).
		sample, total, _ := rebuildTS7Sample([]*rebuildTS7File{y, x}, 3)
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
		// And files with a lone CR or U+2028 are left out and counted; CRLF
		// is kept.
		var files []*rebuildTS7File
		for name, text := range map[string]string{"v.ts": "e\r\nf()\r\n", "w.ts": "c\u2028d()\n", "z.ts": "a\rb()\n"} {
			f, _, err := rebuildTS7Parse(name, []byte(text))
			require.NoError(t, err)
			files = append(files, f)
		}
		sample, total, odd := rebuildTS7Sample(files, 10)
		require.Equal(t, []int{6, 4}, []int{total, odd})
		require.Equal(t, []rebuildTS7SamplePos{
			{File: "v.ts", Line: 1, Column: 1, UTF16: 0, Character: 0, Name: "e", Context: "other"},
			{File: "v.ts", Line: 2, Column: 1, UTF16: 3, Character: 0, Name: "f", Context: "call"},
		}, sample)
	})
	t.Run("fake-servers-time-and-compare-both-routes", func(t *testing.T) {
		// Given the fake project, its API server, and every identifier;
		// C has a second declaration, as a merged declaration would.
		api := rebuildTS7FakeProject(t)
		root, files := api.Root, api.Files
		api.Symbols["b.ts"]["C"].Declarations = append(api.Symbols["b.ts"]["C"].Declarations, api.Handle("b.ts", 1))
		var parsed []*rebuildTS7File
		for _, name := range []string{"a.ts", "b.ts"} {
			f, _, err := rebuildTS7Parse(name, []byte(files[name]))
			require.NoError(t, err)
			parsed = append(parsed, f)
		}
		sample, _, _ := rebuildTS7Sample(parsed, 100)
		require.Len(t, sample, 10)
		// And an LSP server with a slow project load that answers by the
		// name at each position: C at its second declaration, s after an
		// emoji on its line, console null where the API has lib, log in lib
		// where the API has nothing, an error that names a timeout and one
		// position never answered.
		loc := func(file string, line, character int) map[string]any {
			return map[string]any{"uri": rebuildTS7URI(file), "range": map[string]any{"start": map[string]any{"line": line, "character": character}, "end": map[string]any{"line": line, "character": character}}}
		}
		answers := map[string]any{
			"a.ts:2:s": loc(filepath.Join(root, "a.ts"), 2, 6), "a.ts:3:a": loc(filepath.Join(root, "a.ts"), 3, 16),
			"a.ts:3:b": loc(filepath.Join(root, "b.ts"), 0, 16), "a.ts:3:C": []any{map[string]any{"targetUri": rebuildTS7URI(filepath.Join(root, "b.ts")), "targetSelectionRange": map[string]any{"start": map[string]any{"line": 0, "character": 16}}}},
			"a.ts:4:console": nil, "a.ts:4:log": []any{loc("/lib/lib.d.ts", 0, 0)}, "a.ts:4:s": loc(filepath.Join(root, "a.ts"), 2, 13),
			"b.ts:3:C": loc(filepath.Join(root, "b.ts"), 3, 13),
		}
		fake := &rebuildTS7FakeLSP{t: t, Root: root, Files: files, Slow: 400 * time.Millisecond, Answer: func(key string) (any, string) {
			switch key {
			case "a.ts:4:a":
				return nil, "hang"
			case "b.ts:0:b":
				return nil, "checker timeout"
			}
			result, ok := answers[key]
			if !ok {
				t.Errorf("definition at %s", key)
			}
			return result, ""
		}}
		// When both routes answer the sample.
		lspRoute, err := rebuildTS7LSPRoute(fake.Connect(), root, sample, time.Now(), 300*time.Millisecond)
		require.NoError(t, err)
		require.NoError(t, fake.Shutdown())
		apiRoute, err := rebuildTS7APIRoute(api.Connect(), root, sample, time.Now())
		require.NoError(t, err)
		// Then initialize turned type acquisition and pushed diagnostics off
		// without the workspace.configuration capability, the
		// registration got a null result, and each file was opened once.
		options := fake.Init["initializationOptions"].(map[string]any)
		require.Equal(t, false, options["userPreferences"].(map[string]any)["tsserver"].(map[string]any)["automaticTypeAcquisition"].(map[string]any)["enabled"])
		require.Equal(t, true, options["disablePushDiagnostics"])
		require.NotContains(t, fake.Init["capabilities"], "workspace")
		require.JSONEq(t, `{"jsonrpc":"2.0","id":1000,"result":null}`, string(fake.Register))
		require.Equal(t, []string{"a.ts", "b.ts"}, fake.Opened)
		// And ready includes the slow load, which no call bound cut; the
		// first answer comes after it.
		require.GreaterOrEqual(t, lspRoute.StartToReadyNS, int64(400*time.Millisecond))
		require.Less(t, lspRoute.FirstAnswerNS, int64(300*time.Millisecond))
		// And the routes count their answers, failures and timeouts; the
		// API's first answer is its first file's call.
		require.Equal(t, []int{10, 1, 8, 2, 1}, []int{lspRoute.Positions, lspRoute.FirstPositions, lspRoute.Answered, lspRoute.Failures, lspRoute.Timeouts})
		require.Equal(t, []int{10, 8, 10, 0, 0}, []int{apiRoute.Positions, apiRoute.FirstPositions, apiRoute.Answered, apiRoute.Failures, apiRoute.Timeouts})
		require.GreaterOrEqual(t, lspRoute.FailedNS, int64(300*time.Millisecond))
		require.Less(t, lspRoute.AnsweredNS, int64(300*time.Millisecond))
		// And the comparison sees five equal answers, one different, each
		// empty side once and the two LSP failures.
		agreement, rows := rebuildTS7Agreement(sample, lspRoute, apiRoute)
		require.Equal(t, map[string]int{"equal": 5, "different": 1, "lsp_empty": 1, "api_empty": 1, "failed": 2}, agreement["counts"])
		require.Equal(t, map[string]map[string]int{"different": {"other": 1}, "lsp_empty": {"other": 1}, "api_empty": {"call": 1}, "failed": {"other": 2}}, agreement["by_context"])
		examples := agreement["examples"].(map[string][]string)
		require.Equal(t, []string{`a.ts:5:16 s other lsp=["ts:a.ts:3:16"] api=["ts:a.ts:3:7"]`}, examples["different"])
		require.Equal(t, []string{`a.ts:5:9 log call lsp=["ext::lib:lib.d.ts"] api=[]`}, examples["api_empty"])
		require.Len(t, rows, 10)
		require.Equal(t, rebuildTS7AgreementRow{Index: 3, rebuildTS7SamplePos: sample[3], Kind: "equal", LSP: []string{"ts:b.ts:1:17"}, API: []string{"ts:b.ts:4:14", "ts:b.ts:1:17"}}, rows[3])
	})
	t.Run("rate-and-estimate-from-answered-positions", func(t *testing.T) {
		// Given a first answer, two more in one second and a 30 s timeout.
		route := newRebuildTS7Route(4)
		route.answer(0, 100, []string{"x"}, nil, false)
		route.FirstAnswerNS, route.FirstPositions, route.StartToReadyNS = 100, 1, 1000
		route.answer(1, 5e8, []string{"x"}, nil, false)
		route.answer(2, 5e8, nil, nil, false)
		route.answer(3, 3e10, nil, errors.New("timeout"), true)
		route.finish()
		// Then the rate and the estimate leave the timeout out.
		require.InDelta(t, 2.0, route.PositionsPerSecondAfterFirst, 1e-6)
		require.Equal(t, int64(3e10), route.FailedNS)
		require.Equal(t, int64(1000+100+1e9*20/2), rebuildTS7Estimate(route, 21)["ns"])
	})
	t.Run("lsp-route-refusals", func(t *testing.T) {
		project := rebuildTS7FakeProject(t)
		parsed, _, err := rebuildTS7Parse("b.ts", []byte(project.Files["b.ts"]))
		require.NoError(t, err)
		sample, _, _ := rebuildTS7Sample([]*rebuildTS7File{parsed}, 100)
		answer := func(key string) (any, string) {
			if key == "b.ts:3:C" {
				return nil, "exit"
			}
			return nil, ""
		}
		// A server that exits mid-route.
		fake := &rebuildTS7FakeLSP{t: t, Root: project.Root, Files: project.Files, Answer: answer}
		_, err = rebuildTS7LSPRoute(fake.Connect(), project.Root, sample, time.Now(), time.Second)
		require.ErrorContains(t, err, "LSP server exited at position 2 of 2 (b.ts:4:14)")
		_ = fake.Shutdown()
		// A file in another project.
		fake = &rebuildTS7FakeLSP{t: t, Root: project.Root, Files: project.Files, Answer: answer, Config: map[string]string{"b.ts": "/elsewhere/tsconfig.json"}}
		_, err = rebuildTS7LSPRoute(fake.Connect(), project.Root, sample, time.Now(), time.Second)
		require.ErrorContains(t, err, `b.ts is in project "/elsewhere/tsconfig.json", not `+filepath.Join(project.Root, "tsconfig.json"))
		require.NoError(t, fake.Shutdown())
	})
	t.Run("api-route-shorthand-and-module-names", func(t *testing.T) {
		// Given a shorthand property whose position's symbol is the
		// property and whose value symbol is the constant y, and an
		// ambient module whose name holds a colon.
		f := newRebuildTS7FakeAPI(t, map[string]string{"s.ts": "const y = 1\nconst obj = { y }\nfs\n"})
		f.Names = []string{"s.ts"}
		f.Nodes["s.ts"] = []rebuildTS7FakeNode{{Text: "y = 1"}, {Text: " y", After: "obj = {"}, {Text: "y", After: "obj = { ", Parent: 2}}
		y := &rebuildTS7Symbol{ID: 1, Name: "y", Flags: 2, Declarations: []string{f.Handle("s.ts", 1)}}
		f.Symbols["s.ts"] = map[string]*rebuildTS7Symbol{
			"y": y, "y@2": {ID: 2, Name: "y", Flags: 4, Declarations: []string{f.Handle("s.ts", 2)}},
			"fs": {ID: 3, Name: "\"node:fs\"", Flags: 1 << 9, Declarations: []string{f.Handle("node_modules/@types/node/fs.d.ts", 1)}},
		}
		f.Shorthand[f.Handle("s.ts", 2)] = y
		parsed, _, err := rebuildTS7Parse("s.ts", []byte(f.Files["s.ts"]))
		require.NoError(t, err)
		sample, _, _ := rebuildTS7Sample([]*rebuildTS7File{parsed}, 100)
		// When the API route answers the sample.
		route, err := rebuildTS7APIRoute(f.Connect(), f.Root, sample, time.Now())
		require.NoError(t, err)
		// Then the shorthand answers with y's declaration, as the
		// declaration does; obj has no symbol; fs keeps its whole file.
		require.Equal(t, [][]string{{"ts:s.ts:1:7"}, nil, {"ts:s.ts:1:7"}, {"ext::node_modules/@types/node/fs.d.ts"}}, route.answers)
	})
}
