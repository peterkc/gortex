//go:build unix

package goanalysis

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	sitter "github.com/tree-sitter/go-tree-sitter"
	tree_sitter_typescript "github.com/tree-sitter/tree-sitter-typescript/bindings/go"
	"github.com/zzet/gortex/internal/graph"
)

// The TypeScript 7 reference run (gtx-2u7c run 3) drives the native
// TypeScript 7.0.2 binary in API mode (`tsc --api -async -cwd <project>`:
// JSON-RPC 2.0 with LSP Content-Length framing) and writes the Go oracle's
// shapes: compiler-facts.jsonl and compiler-declarations.json. The method
// names and shapes come from microsoft/TypeScript v7.0.2,
// tsc/internal/api/proto.go and session.go. The API is not declared stable
// there, so any server error fails the run with the server's text.

// rebuildTS7AliasFlag is ast.SymbolFlagsAlias (tsc/internal/ast/symbolflags.go
// at v7.0.2): the symbol at an imported use is the import's alias.
const rebuildTS7AliasFlag = 1 << 21

// rebuildTS7NodeSize and the nodes-section offset in the 44-byte header are
// from tsc/internal/api/encoder/encoder.go at v7.0.2: each node is 28 bytes
// (kind, pos, end, next, parent, data, flags; pos and end in UTF-16 units),
// and a node handle's index is the node's index in that section.
const (
	rebuildTS7NodeSize    = 28
	rebuildTS7NodesOffset = 40
)

// rebuildTS7Symbol is the part of the API's SymbolResponse the run reads.
type rebuildTS7Symbol struct {
	ID           uint64   `json:"id"`
	Name         string   `json:"name"`
	Flags        uint32   `json:"flags"`
	Declarations []string `json:"declarations"`
}

func rebuildTS7Write(w io.Writer, body []byte) error {
	if _, err := fmt.Fprintf(w, "Content-Length: %d\r\n\r\n", len(body)); err != nil {
		return err
	}
	_, err := w.Write(body)
	return err
}

func rebuildTS7Read(r *bufio.Reader) ([]byte, error) {
	n := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if v, ok := strings.CutPrefix(line, "Content-Length: "); ok {
			if n, err = strconv.Atoi(v); err != nil {
				return nil, fmt.Errorf("header %q: %w", line, err)
			}
		}
	}
	if n < 0 {
		return nil, errors.New("message without Content-Length")
	}
	body := make([]byte, n)
	_, err := io.ReadFull(r, body)
	return body, err
}

type rebuildTS7Client struct {
	w    io.Writer
	r    *bufio.Reader
	next int
}

// call fails on a server error with the server's code, message and data,
// and on a server request or notification: this client registers no
// callbacks.
func (c *rebuildTS7Client) call(method string, params, result any) error {
	c.next++
	req := map[string]any{"jsonrpc": "2.0", "id": c.next, "method": method}
	if params != nil {
		req["params"] = params
	}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if err := rebuildTS7Write(c.w, body); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	data, err := rebuildTS7Read(c.r)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	var resp struct {
		ID     *int            `json:"id"`
		Method string          `json:"method"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int             `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	switch {
	case resp.Method != "":
		return fmt.Errorf("%s: server sent %q; this client registers no callbacks", method, resp.Method)
	case resp.Error != nil:
		return fmt.Errorf("%s: server error %d: %s %s", method, resp.Error.Code, resp.Error.Message, resp.Error.Data)
	case resp.ID == nil || *resp.ID != c.next:
		return fmt.Errorf("%s: response id %v, want %d", method, resp.ID, c.next)
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(resp.Result, result)
}

// rebuildTS7Site is one identifier: byte offset, 1-based line and byte
// column (as the Go oracle's), the API's UTF-16 offset, and its role and
// source.
type rebuildTS7Site struct {
	Byte, Line, Column int
	UTF16              uint32
	Name, Role, Source string
}

type rebuildTS7File struct {
	Rel   string
	Src   []byte
	Sites []rebuildTS7Site
}

func rebuildTS7ID(rel string, line, column int, name string) string {
	return fmt.Sprintf("ts:%s:%d:%d:%s", rel, line, column, name)
}

var rebuildTS7Identifiers = map[string]bool{"identifier": true, "property_identifier": true, "type_identifier": true, "shorthand_property_identifier": true, "shorthand_property_identifier_pattern": true, "private_property_identifier": true}

// rebuildTS7Parse reads a file's identifiers with Gortex's tree-sitter
// TypeScript grammar (TSX for .tsx), leaving out those in import statements
// (counted in skippedImports). Role: call for a call's callee, new for a new
// expression's constructor, else other (a member callee counts its
// property). Source: the enclosing named function or method; a function
// bound to a variable takes the variable's name; top-level code is the
// module, "ts:<rel>".
func rebuildTS7Parse(rel string, src []byte) (file *rebuildTS7File, skippedImports int) {
	parser := sitter.NewParser()
	defer parser.Close()
	lang := tree_sitter_typescript.LanguageTypescript()
	if strings.HasSuffix(rel, ".tsx") {
		lang = tree_sitter_typescript.LanguageTSX()
	}
	_ = parser.SetLanguage(sitter.NewLanguage(lang))
	tree := parser.Parse(src, nil)
	defer tree.Close()
	file = &rebuildTS7File{Rel: rel, Src: src}
	roles := map[uintptr]string{}
	id := func(n *sitter.Node) string {
		p := n.StartPosition()
		return rebuildTS7ID(rel, int(p.Row)+1, int(p.Column)+1, n.Utf8Text(src))
	}
	var walk func(n *sitter.Node, source string, inImport bool)
	walk = func(n *sitter.Node, source string, inImport bool) {
		switch kind := n.Kind(); kind {
		case "import_statement":
			inImport = true
		case "call_expression", "new_expression":
			field, role := "function", "call"
			if kind == "new_expression" {
				field, role = "constructor", "new"
			}
			if callee := n.ChildByFieldName(field); callee != nil {
				if callee.Kind() == "member_expression" {
					callee = callee.ChildByFieldName("property")
				}
				if callee != nil {
					roles[callee.Id()] = role
				}
			}
		case "function_declaration", "generator_function_declaration", "method_definition", "function_expression", "arrow_function", "generator_function":
			if name := n.ChildByFieldName("name"); name != nil {
				source = id(name)
			} else if p := n.Parent(); p != nil && p.Kind() == "variable_declarator" {
				if name := p.ChildByFieldName("name"); name != nil && name.Kind() == "identifier" {
					source = id(name)
				}
			}
		}
		if rebuildTS7Identifiers[n.Kind()] {
			if inImport {
				skippedImports++
			} else {
				p := n.StartPosition()
				role := roles[n.Id()]
				if role == "" {
					role = "other"
				}
				file.Sites = append(file.Sites, rebuildTS7Site{Byte: int(n.StartByte()), Line: int(p.Row) + 1, Column: int(p.Column) + 1, Name: n.Utf8Text(src), Role: role, Source: source})
			}
		}
		for i := range n.NamedChildCount() {
			walk(n.NamedChild(i), source, inImport)
		}
	}
	walk(tree.RootNode(), "ts:"+rel, false)
	slices.SortFunc(file.Sites, func(a, b rebuildTS7Site) int { return a.Byte - b.Byte })
	u16, at := 0, 0
	for i := range file.Sites {
		for at < file.Sites[i].Byte {
			r, size := utf8.DecodeRune(src[at:])
			u16 += utf16.RuneLen(r)
			at += size
		}
		file.Sites[i].UTF16 = uint32(u16)
	}
	return file, skippedImports
}

// rebuildTS7Line is the 1-based line of a UTF-16 offset in src.
func rebuildTS7Line(src []byte, offset uint32) int {
	line, u16 := 1, 0
	for at := 0; at < len(src) && u16 < int(offset); {
		r, size := utf8.DecodeRune(src[at:])
		if r == '\n' {
			line++
		}
		u16 += utf16.RuneLen(r)
		at += size
	}
	return line
}

func rebuildTS7InScope(rel string) bool {
	ext := filepath.Ext(rel)
	if ext != ".ts" && ext != ".tsx" && ext != ".mts" && ext != ".cts" {
		return false
	}
	base := strings.TrimSuffix(filepath.Base(rel), ext)
	return !strings.HasSuffix(base, ".d") && !slices.Contains(strings.Split(rel, "/"), "node_modules")
}

type rebuildTS7Run struct {
	c             *rebuildTS7Client
	root          string
	snapshot      uint64
	project       string
	caseSensitive bool
	names         map[string]string // handle path → file name
	files         map[string]*rebuildTS7File
	tables        map[string][]byte
	resolved      map[string]string
	aliases       map[uint64]*rebuildTS7Symbol
	decls         map[string]rebuildDeclaration
	stats         map[string]int
}

func (r *rebuildTS7Run) rel(fileName string) (string, bool) {
	rel, err := filepath.Rel(r.root, fileName)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func (r *rebuildTS7Run) file(fileName, rel string) (*rebuildTS7File, error) {
	if f := r.files[fileName]; f != nil {
		return f, nil
	}
	src, err := os.ReadFile(fileName)
	if err != nil {
		return nil, err
	}
	f, skipped := rebuildTS7Parse(rel, src)
	r.stats["import_sites_skipped"] += skipped
	r.files[fileName] = f
	return f, nil
}

// declaration maps a declaration node handle ("index.kind.path") to a
// declaration ID: outside the root, "ts-external:<file>:<name>"; inside, the
// first identifier named name within the node's span (counted as unmatched,
// with column 0, when there is none).
func (r *rebuildTS7Run) declaration(handle, name string) (string, error) {
	if id, ok := r.resolved[handle+"\x00"+name]; ok {
		return id, nil
	}
	index, rest, ok := strings.Cut(handle, ".")
	_, path, ok2 := strings.Cut(rest, ".")
	idx, err := strconv.Atoi(index)
	if !ok || !ok2 || err != nil {
		return "", fmt.Errorf("node handle %q", handle)
	}
	fileName := r.names[path]
	if fileName == "" {
		fileName = path
	}
	rel, inside := r.rel(fileName)
	if !inside {
		r.stats["external_targets"]++
		id := "ts-external:" + fileName + ":" + name
		r.resolved[handle+"\x00"+name] = id
		return id, nil
	}
	table := r.tables[fileName]
	if table == nil {
		var resp struct {
			Data string `json:"data"`
		}
		if err := r.c.call("getSourceFile", map[string]any{"snapshot": r.snapshot, "project": r.project, "file": fileName}, &resp); err != nil {
			return "", err
		}
		data, err := base64.StdEncoding.DecodeString(resp.Data)
		if err != nil || len(data) < rebuildTS7NodesOffset+4 {
			return "", fmt.Errorf("getSourceFile %s: %d bytes, %v", fileName, len(data), err)
		}
		table = data[binary.LittleEndian.Uint32(data[rebuildTS7NodesOffset:]):]
		r.tables[fileName] = table
	}
	if idx <= 0 || (idx+1)*rebuildTS7NodeSize > len(table) {
		return "", fmt.Errorf("node handle %q: index outside the %d-byte node table", handle, len(table))
	}
	node := table[idx*rebuildTS7NodeSize:]
	pos, end := binary.LittleEndian.Uint32(node[4:]), binary.LittleEndian.Uint32(node[8:])
	f, err := r.file(fileName, rel)
	if err != nil {
		return "", err
	}
	d := rebuildDeclaration{File: rel, Name: name, Line: rebuildTS7Line(f.Src, pos), EndLine: rebuildTS7Line(f.Src, end)}
	if i := slices.IndexFunc(f.Sites, func(s rebuildTS7Site) bool { return s.UTF16 >= pos && s.UTF16 < end && s.Name == name }); i >= 0 {
		d.Line, d.Column = f.Sites[i].Line, f.Sites[i].Column
	} else {
		r.stats["declaration_names_unmatched"]++
	}
	d.StartLine = d.Line
	d.ID = rebuildTS7ID(rel, d.Line, d.Column, name)
	r.decls[d.ID] = d
	r.resolved[handle+"\x00"+name] = d.ID
	return d.ID, nil
}

// rebuildTS7Open starts a session on a fresh connection: initialize,
// updateSnapshot opening <root>/tsconfig.json, getSourceFileNames. It
// returns the run and the project's in-scope files.
func rebuildTS7Open(c *rebuildTS7Client, root string) (*rebuildTS7Run, []string, error) {
	r := &rebuildTS7Run{c: c, root: root, names: map[string]string{}, files: map[string]*rebuildTS7File{}, tables: map[string][]byte{}, resolved: map[string]string{}, aliases: map[uint64]*rebuildTS7Symbol{}, decls: map[string]rebuildDeclaration{}, stats: map[string]int{}}
	var init struct {
		UseCaseSensitiveFileNames bool `json:"useCaseSensitiveFileNames"`
	}
	if err := c.call("initialize", nil, &init); err != nil {
		return nil, nil, err
	}
	r.caseSensitive = init.UseCaseSensitiveFileNames
	config := filepath.Join(root, "tsconfig.json")
	var snap struct {
		Snapshot uint64 `json:"snapshot"`
		Projects []struct {
			ID             string `json:"id"`
			ConfigFileName string `json:"configFileName"`
		} `json:"projects"`
	}
	if err := c.call("updateSnapshot", map[string]any{"openProjects": []string{config}}, &snap); err != nil {
		return nil, nil, err
	}
	r.snapshot = snap.Snapshot
	for _, p := range snap.Projects {
		if p.ConfigFileName == config {
			r.project = p.ID
		}
	}
	if r.project == "" {
		return nil, nil, fmt.Errorf("updateSnapshot: no project for %s among %d", config, len(snap.Projects))
	}
	var names []string
	if err := c.call("getSourceFileNames", map[string]any{"snapshot": r.snapshot, "project": r.project}, &names); err != nil {
		return nil, nil, err
	}
	var measured []string
	for _, name := range names {
		key := name
		if !r.caseSensitive {
			key = strings.ToLower(name)
		}
		r.names[key] = name
		if rel, ok := r.rel(name); ok && rebuildTS7InScope(rel) {
			measured = append(measured, name)
		}
	}
	r.stats["project_files"], r.stats["measured_files"] = len(names), len(measured)
	return r, measured, nil
}

// symbolsAt is one getSymbolsAtPositions call: one symbol or nil per position.
func (r *rebuildTS7Run) symbolsAt(name string, positions []uint32) ([]*rebuildTS7Symbol, error) {
	var symbols []*rebuildTS7Symbol
	if err := r.c.call("getSymbolsAtPositions", map[string]any{"snapshot": r.snapshot, "project": r.project, "file": name, "positions": positions}, &symbols); err != nil {
		return nil, err
	}
	if len(symbols) != len(positions) {
		return nil, fmt.Errorf("getSymbolsAtPositions %s: %d symbols for %d positions", name, len(symbols), len(positions))
	}
	return symbols, nil
}

// resolve maps a position's symbol to its declaration ID through the alias
// target and the first declaration; ok is false without a symbol or a
// declaration.
func (r *rebuildTS7Run) resolve(sym *rebuildTS7Symbol) (target string, ok bool, err error) {
	if sym != nil && sym.Flags&rebuildTS7AliasFlag != 0 {
		r.stats["alias_sites"]++
		if _, ok := r.aliases[sym.ID]; !ok {
			var target *rebuildTS7Symbol
			if err := r.c.call("getAliasedSymbol", map[string]any{"snapshot": r.snapshot, "project": r.project, "symbol": sym.ID}, &target); err != nil {
				return "", false, err
			}
			r.aliases[sym.ID] = target
		}
		sym = r.aliases[sym.ID]
	}
	if sym == nil || len(sym.Declarations) == 0 {
		r.stats["unresolved_positions"]++
		return "", false, nil
	}
	target, err = r.declaration(sym.Declarations[0], sym.Name)
	return target, err == nil, err
}

// rebuildTS7Collect runs the reference set over a fresh connection. A use is
// a site whose symbol's (alias-resolved) first declaration is not the site
// itself.
func rebuildTS7Collect(c *rebuildTS7Client, root string) ([]rebuildRelation, []rebuildDeclaration, map[string]int, error) {
	r, measured, err := rebuildTS7Open(c, root)
	if err != nil {
		return nil, nil, nil, err
	}
	inProject := map[string]bool{}
	for _, name := range measured {
		rel, _ := r.rel(name)
		inProject[rel] = true
	}
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git") {
			return filepath.SkipDir
		}
		if rel, ok := r.rel(path); ok && !d.IsDir() && rebuildTS7InScope(rel) && !inProject[rel] {
			r.stats["walked_files_not_in_project"]++
		}
		return nil
	}); err != nil {
		return nil, nil, nil, err
	}
	var facts []rebuildRelation
	kinds := map[string]graph.EdgeKind{"call": graph.EdgeCalls, "new": graph.EdgeInstantiates, "other": graph.EdgeReferences}
	for _, name := range measured {
		rel, _ := r.rel(name)
		f, err := r.file(name, rel)
		if err != nil {
			return nil, nil, nil, err
		}
		for chunk := range slices.Chunk(f.Sites, 2000) {
			positions := make([]uint32, len(chunk))
			for i, s := range chunk {
				positions[i] = s.UTF16
			}
			symbols, err := r.symbolsAt(name, positions)
			if err != nil {
				return nil, nil, nil, err
			}
			r.stats["positions"] += len(chunk)
			for i, sym := range symbols {
				target, ok, err := r.resolve(sym)
				if err != nil {
					return nil, nil, nil, err
				}
				if !ok {
					continue
				}
				s := chunk[i]
				if target == rebuildTS7ID(rel, s.Line, s.Column, s.Name) {
					r.stats["declaration_sites"]++
					continue
				}
				facts = append(facts, rebuildRelation{Kind: kinds[s.Role], Source: s.Source, File: rel, Line: s.Line, Target: target})
			}
		}
	}
	rebuildSort(facts)
	decls := make([]rebuildDeclaration, 0, len(r.decls))
	for _, d := range r.decls {
		decls = append(decls, d)
	}
	slices.SortFunc(decls, func(a, b rebuildDeclaration) int { return strings.Compare(a.ID, b.ID) })
	return facts, decls, r.stats, nil
}

// rebuildTS7Reference runs the TypeScript 7 binary on the recipe's project
// and writes the reference set to opts.Out; without TS7Binary it skips.
func rebuildTS7Reference(t *testing.T, opts rebuildOptions) {
	t.Helper()
	if opts.TS7Binary == "" {
		t.Skip("TypeScript 7 reference run needs recipe TS7Binary")
	}
	require.NotEmpty(t, opts.InputCommit, "recipe needs InputCommit")
	root, err := filepath.EvalSymlinks(opts.TS7Project)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(opts.Out, 0o700))
	cmd := exec.CommandContext(t.Context(), opts.TS7Binary, "--api", "-async", "-cwd", root)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	in, err := cmd.StdinPipe()
	require.NoError(t, err)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	start := time.Now()
	require.NoError(t, cmd.Start())
	facts, decls, stats, err := rebuildTS7Collect(&rebuildTS7Client{w: in, r: bufio.NewReader(out)}, root)
	require.NoError(t, err, "tsc stderr: %s", stderr.String())
	require.NoError(t, in.Close())
	require.NoError(t, cmd.Wait(), "tsc stderr: %s", stderr.String())
	wallNS := time.Since(start).Nanoseconds()
	var peakRSS int64
	if u, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok {
		peakRSS = u.Maxrss // bytes on darwin, KiB elsewhere
		if runtime.GOOS != "darwin" {
			peakRSS *= 1024
		}
	}
	rebuildJSONL(t, filepath.Join(opts.Out, "compiler-facts.jsonl"), facts)
	rebuildJSON(t, filepath.Join(opts.Out, "compiler-declarations.json"), decls)
	rebuildJSON(t, filepath.Join(opts.Out, "ts7-execution.json"), map[string]any{"recipe": opts, "tsc_wall_ns": wallNS, "tsc_peak_rss_bytes": peakRSS, "facts": len(facts), "declarations": len(decls), "counts": stats, "declaration_kind_and_owner": "empty: TypeScript symbol flags are not mapped to graph kinds"})
	fmt.Printf("P0_TS7 wall_ns=%d peak_rss=%d facts=%d declarations=%d %v\n", wallNS, peakRSS, len(facts), len(decls), stats)
}

// TestRebuildTS7Reference is the opt-in TypeScript 7 run: a recipe
// (-rebuild-accuracy-config) with TS7Binary, TS7Project, Out and InputCommit.
func TestRebuildTS7Reference(t *testing.T) {
	if *rebuildAccuracyConfig == "" {
		t.Skip("TypeScript 7 reference run requires -rebuild-accuracy-config")
	}
	var opts rebuildOptions
	data, err := os.ReadFile(*rebuildAccuracyConfig)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &opts))
	rebuildTS7Reference(t, opts)
}

// rebuildTS7Fake serves the API over pipes for the controls: handle answers
// each request with a result, or with an error message when errText is set.
// It checks the JSON-RPC version and the Content-Length framing itself.
func rebuildTS7Fake(t *testing.T, handle func(method string, params json.RawMessage) (result any, errText string)) *rebuildTS7Client {
	clientIn, serverOut := io.Pipe()
	serverIn, clientOut := io.Pipe()
	go func() {
		defer serverOut.Close()
		in := bufio.NewReader(serverIn)
		for {
			header, err := in.ReadString('\n')
			if err != nil {
				return
			}
			size, ok := strings.CutPrefix(header, "Content-Length: ")
			n, err := strconv.Atoi(strings.TrimSuffix(size, "\r\n"))
			if blank, _ := in.ReadString('\n'); !ok || err != nil || !strings.HasSuffix(size, "\r\n") || blank != "\r\n" {
				t.Errorf("frame header %q", header)
				return
			}
			body := make([]byte, n)
			_, _ = io.ReadFull(in, body)
			var req struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      int             `json:"id"`
				Method  string          `json:"method"`
				Params  json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(body, &req); err != nil || req.JSONRPC != "2.0" {
				t.Errorf("request %s", body)
				return
			}
			resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
			if result, errText := handle(req.Method, req.Params); errText != "" {
				resp["error"] = map[string]any{"code": -32603, "message": errText}
			} else {
				resp["result"] = result
			}
			data, _ := json.Marshal(resp)
			_ = rebuildTS7Write(serverOut, data)
		}
	}()
	t.Cleanup(func() { _ = clientOut.Close() })
	return &rebuildTS7Client{w: clientOut, r: bufio.NewReader(clientIn)}
}

// rebuildTS7FakeProject writes the controls' project: a.ts imports b and C
// from b.ts with non-ASCII text before its identifiers, plus a declaration
// file and a file the project does not list. It returns the root, the file
// texts and a constructor for fake API connections that answer for it.
func rebuildTS7FakeProject(t *testing.T) (string, map[string]string, func() *rebuildTS7Client) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	files := map[string]string{
		"b.ts":       "export function b() {\n  return \"😀😀😀😀\"\n}\nexport class C {}\n",
		"a.ts":       "// é 😀\nimport { b, C } from \"./b\"\nconst s = \"😀\"\nexport function a() { b(); return new C() }\nconsole.log(a, s)\n",
		"types.d.ts": "export {}\n",
		"extra.ts":   "export const x = 1\n",
	}
	for name, text := range files {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(text), 0o644))
	}
	abs := func(name string) string { return filepath.Join(root, name) }
	u16 := func(text string) int { return len(utf16.Encode([]rune(text))) }
	// Each declaration is node 1 or 2 of its file, spanning its statement.
	statements := map[string][]string{"b.ts": {"export function b() {\n  return \"😀😀😀😀\"\n}", "export class C {}"}, "a.ts": {"const s = \"😀\"", "export function a() { b(); return new C() }"}}
	handle := func(name string, node int) string { return fmt.Sprintf("%d.0.%s", node, abs(name)) }
	symbols := map[string]map[string]*rebuildTS7Symbol{
		"a.ts": {
			"b":       {ID: 1, Name: "b", Flags: rebuildTS7AliasFlag, Declarations: []string{handle("a.ts", 9)}},
			"C":       {ID: 2, Name: "C", Flags: rebuildTS7AliasFlag, Declarations: []string{handle("a.ts", 9)}},
			"s":       {ID: 3, Name: "s", Declarations: []string{handle("a.ts", 1)}},
			"a":       {ID: 4, Name: "a", Declarations: []string{handle("a.ts", 2)}},
			"console": {ID: 5, Name: "console", Declarations: []string{"4.0./lib/lib.d.ts"}},
		},
		"b.ts": {
			"b": {ID: 6, Name: "b", Declarations: []string{handle("b.ts", 1)}},
			"C": {ID: 7, Name: "C", Declarations: []string{handle("b.ts", 2)}},
		},
	}
	aliased := map[uint64]*rebuildTS7Symbol{1: symbols["b.ts"]["b"], 2: symbols["b.ts"]["C"]}
	config := abs("tsconfig.json")
	handler := func(method string, raw json.RawMessage) (any, string) {
		var p struct {
			Snapshot  uint64   `json:"snapshot"`
			Project   string   `json:"project"`
			File      string   `json:"file"`
			Positions []int    `json:"positions"`
			Symbol    uint64   `json:"symbol"`
			Open      []string `json:"openProjects"`
		}
		_ = json.Unmarshal(raw, &p)
		if method != "initialize" && method != "updateSnapshot" && (p.Snapshot != 7 || p.Project != "p1") {
			t.Errorf("%s params %s", method, raw)
		}
		switch method {
		case "initialize":
			return map[string]any{"useCaseSensitiveFileNames": true, "currentDirectory": root}, ""
		case "updateSnapshot":
			if !slices.Equal([]string{config}, p.Open) {
				t.Errorf("updateSnapshot openProjects %v", p.Open)
			}
			return map[string]any{"snapshot": 7, "projects": []map[string]any{{"id": "p1", "configFileName": config}}}, ""
		case "getSourceFileNames":
			return []string{abs("a.ts"), abs("b.ts"), abs("types.d.ts"), abs("node_modules/m/index.ts"), "/lib/lib.d.ts"}, ""
		case "getSymbolsAtPositions":
			// Read the identifier at each UTF-16 position on its own.
			text := utf16.Encode([]rune(files[filepath.Base(p.File)]))
			ident := func(c uint16) bool {
				return c == '_' || c < 128 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9')
			}
			out := make([]*rebuildTS7Symbol, len(p.Positions))
			for i, pos := range p.Positions {
				end := pos
				for end < len(text) && ident(text[end]) {
					end++
				}
				if end == pos || pos > 0 && ident(text[pos-1]) {
					return nil, fmt.Sprintf("position %d in %s is not an identifier start", pos, p.File)
				}
				out[i] = symbols[filepath.Base(p.File)][string(utf16.Decode(text[pos:end]))]
			}
			return out, ""
		case "getAliasedSymbol":
			return aliased[p.Symbol], ""
		case "getSourceFile":
			text := files[filepath.Base(p.File)]
			data := make([]byte, 44+3*rebuildTS7NodeSize)
			binary.LittleEndian.PutUint32(data[rebuildTS7NodesOffset:], 44)
			for i, stmt := range statements[filepath.Base(p.File)] {
				node := data[44+(i+1)*rebuildTS7NodeSize:]
				start := u16(text[:strings.Index(text, stmt)])
				binary.LittleEndian.PutUint32(node[4:], uint32(start))
				binary.LittleEndian.PutUint32(node[8:], uint32(start+u16(stmt)))
			}
			return map[string]string{"data": base64.StdEncoding.EncodeToString(data)}, ""
		}
		return nil, "unexpected method " + method
	}
	return root, files, func() *rebuildTS7Client { return rebuildTS7Fake(t, handler) }
}

func TestRebuildTS7Controls(t *testing.T) {
	t.Run("skips-without-binary", func(t *testing.T) {
		skipped := false
		t.Run("run", func(t *testing.T) {
			defer func() { skipped = t.Skipped() }()
			rebuildTS7Reference(t, rebuildOptions{InputCommit: "c"})
		})
		require.True(t, skipped)
	})
	t.Run("fake-server-maps-uses", func(t *testing.T) {
		// Given the fake project and its API server.
		root, _, connect := rebuildTS7FakeProject(t)
		client := connect()
		// When the reference set is collected.
		facts, decls, stats, err := rebuildTS7Collect(client, root)
		require.NoError(t, err)
		// Then the call, the new expression and the other uses map to the
		// declarations behind the imports, the external target and the
		// module source; log has no symbol; import sites are left out.
		want := []rebuildRelation{
			{Kind: graph.EdgeCalls, Source: "ts:a.ts:4:17:a", File: "a.ts", Line: 4, Target: "ts:b.ts:1:17:b"},
			{Kind: graph.EdgeInstantiates, Source: "ts:a.ts:4:17:a", File: "a.ts", Line: 4, Target: "ts:b.ts:4:14:C"},
			{Kind: graph.EdgeReferences, Source: "ts:a.ts", File: "a.ts", Line: 5, Target: "ts-external:/lib/lib.d.ts:console"},
			{Kind: graph.EdgeReferences, Source: "ts:a.ts", File: "a.ts", Line: 5, Target: "ts:a.ts:3:7:s"},
			{Kind: graph.EdgeReferences, Source: "ts:a.ts", File: "a.ts", Line: 5, Target: "ts:a.ts:4:17:a"},
		}
		rebuildSort(want)
		require.Equal(t, want, facts)
		require.Equal(t, []rebuildDeclaration{
			{ID: "ts:a.ts:3:7:s", File: "a.ts", Name: "s", Line: 3, Column: 7, StartLine: 3, EndLine: 3},
			{ID: "ts:a.ts:4:17:a", File: "a.ts", Name: "a", Line: 4, Column: 17, StartLine: 4, EndLine: 4},
			{ID: "ts:b.ts:1:17:b", File: "b.ts", Name: "b", Line: 1, Column: 17, StartLine: 1, EndLine: 3},
			{ID: "ts:b.ts:4:14:C", File: "b.ts", Name: "C", Line: 4, Column: 14, StartLine: 4, EndLine: 4},
		}, decls)
		require.Equal(t, map[string]int{"project_files": 5, "measured_files": 2, "walked_files_not_in_project": 1, "positions": 10, "alias_sites": 2, "unresolved_positions": 1, "external_targets": 1, "declaration_sites": 4, "import_sites_skipped": 2}, stats)
	})
	t.Run("server-error-text-fails-the-run", func(t *testing.T) {
		// Given a server that refuses updateSnapshot.
		client := rebuildTS7Fake(t, func(method string, _ json.RawMessage) (any, string) {
			if method == "updateSnapshot" {
				return nil, "API is not ready"
			}
			return map[string]any{"useCaseSensitiveFileNames": true}, ""
		})
		// Then the run fails with the server's text.
		_, _, _, err := rebuildTS7Collect(client, t.TempDir())
		require.ErrorContains(t, err, "updateSnapshot: server error -32603: API is not ready")
	})
}
