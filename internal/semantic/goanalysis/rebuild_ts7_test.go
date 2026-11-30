//go:build unix

package goanalysis

import (
	"bufio"
	"cmp"
	"context"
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
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	sitter "github.com/tree-sitter/go-tree-sitter"
	tree_sitter_typescript "github.com/tree-sitter/tree-sitter-typescript/bindings/go"
)

// The TypeScript 7 reference run (gtx-2u7c run 3) drives the native
// TypeScript 7.0.2 binary in API mode (`tsc --api -async -cwd <project>`:
// JSON-RPC 2.0 with LSP Content-Length framing). It writes, per use, the
// site, its context, the source function's span and the target
// declaration's span and symbol flags; the classifier maps those positions
// to Gortex nodes. The method names and shapes come from
// microsoft/TypeScript v7.0.2, tsc/internal/api/proto.go and session.go.
// The API is not declared stable there, so any server error fails the run
// with the server's text.

// Symbol flags from tsc/internal/ast/symbolflags.go at v7.0.2: the symbol at
// an imported use is the import's alias; a module symbol is a namespace.
const (
	rebuildTS7AliasFlag  = 1 << 21
	rebuildTS7ModuleFlag = 1<<9 | 1<<10 // ValueModule | NamespaceModule
	rebuildTS7ValueFlag  = 1<<4 | 1<<5  // Function | Class
)

// The node table of getSourceFile, from tsc/internal/api/encoder/encoder.go
// at v7.0.2: the 44-byte header's first little-endian word is the protocol
// version << 24 (the encoder's doc table says byte 0; its code writes byte
// 3), bytes 40-43 the nodes section's offset; each node is 28 bytes (kind,
// pos, end, next, parent, data, flags; pos and end in UTF-16 units, pos
// before the leading trivia), and a node handle's index is the node's index
// there.
const (
	rebuildTS7Protocol    = 5
	rebuildTS7NodeSize    = 28
	rebuildTS7NodesOffset = 40
)

// rebuildTS7Symbol is the part of the API's SymbolResponse the run reads.
type rebuildTS7Symbol struct {
	ID               uint64   `json:"id"`
	Name             string   `json:"name"`
	Flags            uint32   `json:"flags"`
	Declarations     []string `json:"declarations"`
	ValueDeclaration string   `json:"valueDeclaration,omitempty"`
}

// rebuildTS7Name is the name a declaration ID uses for sym: <module> for a
// quoted module name, which for a file module is its absolute path.
func rebuildTS7Name(sym *rebuildTS7Symbol) string {
	if strings.HasPrefix(sym.Name, "\"") {
		return "<module>"
	}
	return sym.Name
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
	rtt  time.Duration // summed time from request write to response read
}

// call fails on a server error with the server's code, message and data.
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
	t0 := time.Now()
	if err := rebuildTS7Write(c.w, body); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	data, err := rebuildTS7Read(c.r)
	c.rtt += time.Since(t0)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	var resp struct {
		ID     *int            `json:"id"`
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
	case resp.Error != nil:
		return fmt.Errorf("%s: server error %d: %s %s", method, resp.Error.Code, resp.Error.Message, resp.Error.Data)
	case resp.ID == nil:
		return fmt.Errorf("%s: response without id, want %d", method, c.next)
	case *resp.ID != c.next:
		return fmt.Errorf("%s: response id %d, want %d", method, *resp.ID, c.next)
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(resp.Result, result)
}

// rebuildTS7Span is a tree-sitter node's span: 1-based lines and byte
// columns, end exclusive. Module marks top-level code (the file, no span).
type rebuildTS7Span struct {
	File        string `json:"file"`
	Module      bool   `json:"module,omitempty"`
	StartLine   int    `json:"start_line,omitempty"`
	StartColumn int    `json:"start_column,omitempty"`
	EndLine     int    `json:"end_line,omitempty"`
	EndColumn   int    `json:"end_column,omitempty"`
}

func rebuildTS7SpanOf(rel string, n *sitter.Node) rebuildTS7Span {
	s, e := n.StartPosition(), n.EndPosition()
	return rebuildTS7Span{File: rel, StartLine: int(s.Row) + 1, StartColumn: int(s.Column) + 1, EndLine: int(e.Row) + 1, EndColumn: int(e.Column) + 1}
}

// rebuildTS7Site is one identifier: byte offset, 1-based line and byte
// column (as the Go oracle's), the API's UTF-16 offset and end, its context
// and its source.
type rebuildTS7Site struct {
	Byte, Line, Column int
	UTF16, UTF16End    uint32
	Name, Context      string
	Source             rebuildTS7Span
}

type rebuildTS7File struct {
	Rel   string
	Src   []byte
	Sites []rebuildTS7Site
	tree  *sitter.Tree
	u16   []uint32 // UTF-16 offset of each byte offset
}

func (f *rebuildTS7File) u16Of(n *sitter.Node) (uint32, uint32) {
	return f.u16[n.StartByte()], f.u16[n.EndByte()]
}

func rebuildTS7ID(rel string, line, column int, name string) string {
	return fmt.Sprintf("ts:%s:%d:%d:%s", rel, line, column, name)
}

var rebuildTS7Identifiers = map[string]bool{"identifier": true, "property_identifier": true, "type_identifier": true, "shorthand_property_identifier": true, "shorthand_property_identifier_pattern": true, "private_property_identifier": true}

var rebuildTS7Functions = map[string]bool{"function_declaration": true, "generator_function_declaration": true, "function_expression": true, "generator_function": true, "arrow_function": true, "method_definition": true}

// rebuildTS7Parse reads a file's identifiers with Gortex's tree-sitter
// TypeScript grammar (TSX for .tsx); a file starting with a byte-order mark
// is refused. Identifiers in import statements and export specifiers are
// left out and counted in skipped, as are closing JSX tags and constructor
// names (declaration sites the compiler gives the class symbol). Context:
// call for a call's callee (a member callee's property), new for a new
// expression's constructor, jsx for an opening or self-closing element's
// tag, shorthand for `{ x }`, export for `export default x`, `export = x`
// and `export * as x`, else other. Source: the
// innermost function-like node (function, arrow function, function
// expression, method), else the module.
func rebuildTS7Parse(rel string, src []byte) (*rebuildTS7File, map[string]int, error) {
	if strings.HasPrefix(string(src), "\uFEFF") {
		return nil, nil, fmt.Errorf("%s starts with a byte-order mark", rel)
	}
	parser := sitter.NewParser()
	defer parser.Close()
	lang := tree_sitter_typescript.LanguageTypescript()
	if strings.HasSuffix(rel, ".tsx") {
		lang = tree_sitter_typescript.LanguageTSX()
	}
	_ = parser.SetLanguage(sitter.NewLanguage(lang))
	f := &rebuildTS7File{Rel: rel, Src: src, tree: parser.Parse(src, nil), u16: make([]uint32, len(src)+1)}
	for at, u := 0, uint32(0); at < len(src); {
		r, size := utf8.DecodeRune(src[at:])
		for i := range size {
			f.u16[at+i] = u
		}
		u += uint32(utf16.RuneLen(r))
		at += size
		f.u16[at] = u
	}
	skipped := map[string]int{}
	contexts := map[uintptr]string{}
	var walk func(n *sitter.Node, source rebuildTS7Span, skip string)
	walk = func(n *sitter.Node, source rebuildTS7Span, skip string) {
		kind := n.Kind()
		switch {
		case kind == "import_statement":
			skip = "import_sites_skipped"
		case kind == "export_specifier":
			skip = "export_specifier_sites_skipped"
		case kind == "jsx_closing_element":
			skip = "jsx_closing_sites_skipped"
		case kind == "export_statement":
			for i := range n.NamedChildCount() {
				c := n.NamedChild(i)
				if c.Kind() == "namespace_export" {
					c = c.NamedChild(0)
				}
				contexts[c.Id()] = "export"
			}
		case kind == "call_expression" || kind == "new_expression":
			field, context := "function", "call"
			if kind == "new_expression" {
				field, context = "constructor", "new"
			}
			if callee := n.ChildByFieldName(field); callee != nil {
				if callee.Kind() == "member_expression" {
					callee = callee.ChildByFieldName("property")
				}
				if callee != nil {
					contexts[callee.Id()] = context
				}
			}
		case kind == "jsx_opening_element" || kind == "jsx_self_closing_element":
			if tag := n.ChildByFieldName("name"); tag != nil {
				contexts[tag.Id()] = "jsx"
			}
		case rebuildTS7Functions[kind]:
			source = rebuildTS7SpanOf(rel, n)
			if name := n.ChildByFieldName("name"); kind == "method_definition" && name != nil && name.Utf8Text(src) == "constructor" {
				contexts[name.Id()] = "constructor"
			}
		}
		if rebuildTS7Identifiers[kind] {
			if contexts[n.Id()] == "constructor" {
				skip = "constructor_sites_skipped"
			}
			if skip != "" {
				skipped[skip]++
			} else {
				context := contexts[n.Id()]
				if kind == "shorthand_property_identifier" {
					context = "shorthand"
				} else if context == "" {
					context = "other"
				}
				p := n.StartPosition()
				u, end := f.u16Of(n)
				f.Sites = append(f.Sites, rebuildTS7Site{Byte: int(n.StartByte()), Line: int(p.Row) + 1, Column: int(p.Column) + 1, UTF16: u, UTF16End: end, Name: n.Utf8Text(src), Context: context, Source: source})
			}
		}
		for i := range n.NamedChildCount() {
			walk(n.NamedChild(i), source, skip)
		}
	}
	walk(f.tree.RootNode(), rebuildTS7Span{File: rel, Module: true}, "")
	slices.SortFunc(f.Sites, func(a, b rebuildTS7Site) int { return a.Byte - b.Byte })
	return f, skipped, nil
}

// rebuildTS7DeclNode finds the tree-sitter node of a node-table span: the
// outermost node ending at end that starts at or after pos (pos includes
// leading trivia). Without one it returns the first named non-comment node
// starting in the span, flagged as not exact.
func rebuildTS7DeclNode(f *rebuildTS7File, pos, end uint32) (node *sitter.Node, exact bool) {
	var first *sitter.Node
	var visit func(n *sitter.Node) *sitter.Node
	visit = func(n *sitter.Node) *sitter.Node {
		s, e := f.u16Of(n)
		if e == end && s >= pos {
			return n
		}
		if first == nil && s >= pos && s < end && n.IsNamed() && n.Kind() != "comment" {
			first = n
		}
		for i := range n.NamedChildCount() {
			c := n.NamedChild(i)
			if cs, ce := f.u16Of(c); cs < end && ce >= pos {
				if found := visit(c); found != nil {
					return found
				}
			}
		}
		return nil
	}
	if found := visit(f.tree.RootNode()); found != nil {
		return found, true
	}
	return first, false
}

// rebuildTS7DeclName is a declaration node's name identifier: the name field
// (after an export statement's declaration or value), a parameter's pattern,
// an object pair's key, a specifier's alias or name, the node itself when it
// is an identifier, or that of its only named child (an import clause's
// namespace import); nil when it has none.
func rebuildTS7DeclName(n *sitter.Node) *sitter.Node {
	if n.Kind() == "export_statement" {
		inner := n.ChildByFieldName("declaration")
		if inner == nil {
			inner = n.ChildByFieldName("value")
		}
		if inner == nil {
			return nil
		}
		n = inner
	}
	if rebuildTS7Identifiers[n.Kind()] {
		return n
	}
	for _, field := range []string{"alias", "name", "pattern", "key"} {
		if c := n.ChildByFieldName(field); c != nil && rebuildTS7Identifiers[c.Kind()] {
			return c
		}
	}
	if n.NamedChildCount() == 1 {
		return rebuildTS7DeclName(n.NamedChild(0))
	}
	return nil
}

func rebuildTS7InScope(rel string) bool {
	ext := filepath.Ext(rel)
	if ext != ".ts" && ext != ".tsx" && ext != ".mts" && ext != ".cts" {
		return false
	}
	base := strings.TrimSuffix(filepath.Base(rel), ext)
	return !strings.HasSuffix(base, ".d") && !slices.Contains(strings.Split(rel, "/"), "node_modules")
}

// rebuildTS7Decl is a declaration in the project: its ID
// (ts:<file>:<line>:<col>:<name>), name position, node span and symbol flags.
// The span is the matched tree-sitter node (rebuildTS7DeclNode): with
// `export` for a function or class, but the declarator alone for a variable
// (`h = ...`, not `export const`), and the first node of an inexact match.
// Map a target by its name position, not its span.
type rebuildTS7Decl struct {
	ID     string         `json:"id"`
	File   string         `json:"file"`
	Name   string         `json:"name"`
	Line   int            `json:"line"`
	Column int            `json:"column"`
	Span   rebuildTS7Span `json:"span"`
	Flags  uint32         `json:"flags"`
}

// rebuildTS7Fact is one use: the site, its context, the source span and the
// target, an ID of rebuildTS7Decl or an ext:: ID, with its span when the
// target is in the project.
type rebuildTS7Fact struct {
	File        string          `json:"file"`
	Line        int             `json:"line"`
	Column      int             `json:"column"`
	Name        string          `json:"name"`
	Context     string          `json:"context"`
	Source      rebuildTS7Span  `json:"source"`
	Target      string          `json:"target"`
	TargetSpan  *rebuildTS7Span `json:"target_span,omitempty"`
	TargetFlags uint32          `json:"target_flags"`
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
	prefixes      map[string]string // handle → ext:: prefix of an ext:: target
	aliases       map[uint64]*rebuildTS7Symbol
	decls         map[string]rebuildTS7Decl
	stats         map[string]int
}

func (r *rebuildTS7Run) rel(fileName string) (string, bool) {
	rel, err := filepath.Rel(r.root, fileName)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func (r *rebuildTS7Run) key(fileName string) string {
	if r.caseSensitive {
		return fileName
	}
	return strings.ToLower(fileName)
}

func (r *rebuildTS7Run) file(fileName, rel string) (*rebuildTS7File, error) {
	if f := r.files[fileName]; f != nil {
		return f, nil
	}
	src, err := os.ReadFile(fileName)
	if err != nil {
		return nil, err
	}
	f, skipped, err := rebuildTS7Parse(rel, src)
	if err != nil {
		return nil, err
	}
	for k, v := range skipped {
		r.stats[k] += v
	}
	r.files[fileName] = f
	return f, nil
}

func (r *rebuildTS7Run) close() {
	for _, f := range r.files {
		f.tree.Close()
	}
}

// table is a file's getSourceFile node table, refused unless its protocol
// version is the one this reader knows.
func (r *rebuildTS7Run) table(fileName string) ([]byte, error) {
	if table := r.tables[fileName]; table != nil {
		return table, nil
	}
	var resp struct {
		Data string `json:"data"`
	}
	if err := r.c.call("getSourceFile", map[string]any{"snapshot": r.snapshot, "project": r.project, "file": fileName}, &resp); err != nil {
		return nil, err
	}
	data, err := base64.StdEncoding.DecodeString(resp.Data)
	if err != nil || len(data) < rebuildTS7NodesOffset+4 {
		return nil, fmt.Errorf("getSourceFile %s: %d bytes, %v", fileName, len(data), err)
	}
	if version := binary.LittleEndian.Uint32(data) >> 24; version != rebuildTS7Protocol {
		return nil, fmt.Errorf("getSourceFile %s: encoder protocol %d, this reader knows %d", fileName, version, rebuildTS7Protocol)
	}
	offset := binary.LittleEndian.Uint32(data[rebuildTS7NodesOffset:])
	if int(offset) > len(data) {
		return nil, fmt.Errorf("getSourceFile %s: nodes offset %d past %d bytes", fileName, offset, len(data))
	}
	r.tables[fileName] = data[offset:]
	return r.tables[fileName], nil
}

// rebuildTS7External is the ext:: ID prefix of a file outside the project's
// own sources, with the count it goes under; "" for a project file. A file
// under Root that is not TypeScript (.js, .json) is one no Gortex
// TypeScript node can name.
func rebuildTS7External(rel string, inside bool, base string) (string, string) {
	switch {
	case !inside && strings.HasPrefix(base, "lib.") && strings.HasSuffix(base, ".d.ts"):
		return "ext::lib:" + base, "lib_targets"
	case !inside:
		return "ext::outside:" + base, "outside_targets"
	case slices.Contains(strings.Split(rel, "/"), "node_modules"):
		return "ext::" + rel, "node_modules_targets"
	case !slices.Contains([]string{".ts", ".tsx", ".mts", ".cts"}, filepath.Ext(rel)):
		return "ext::non-ts:" + rel, "non_ts_targets"
	}
	return "", ""
}

// declaration maps a declaration node handle ("index.kind.path") to an ID.
// A target outside Root is ext::lib:<lib file>:<name> for the compiler's
// lib.*.d.ts and ext::outside:<base name>:<name> otherwise; one under
// node_modules is ext::<file>:<name>, and one in a non-TypeScript file
// ext::non-ts:<file>:<name>. In the project the ID names the tree-sitter
// node's name identifier; without one the node's own start, counted as
// declaration_name_missing:<kind>. <name> is rebuildTS7Name's.
func (r *rebuildTS7Run) declaration(handle string, sym *rebuildTS7Symbol) (string, error) {
	if id, ok := r.resolved[handle]; ok {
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
	if ext, stat := rebuildTS7External(rel, inside, filepath.Base(fileName)); ext != "" {
		r.stats[stat]++
		id := ext + ":" + rebuildTS7Name(sym)
		r.resolved[handle], r.prefixes[handle] = id, ext
		return id, nil
	}
	table, err := r.table(fileName)
	if err != nil {
		return "", err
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
	n, exact := rebuildTS7DeclNode(f, pos, end)
	if n == nil {
		return "", fmt.Errorf("node handle %q: no tree-sitter node in UTF-16 span %d-%d of %s", handle, pos, end, rel)
	}
	if !exact {
		r.stats["declaration_node_inexact"]++
	}
	d := rebuildTS7Decl{File: rel, Name: rebuildTS7Name(sym), Span: rebuildTS7SpanOf(rel, n), Flags: sym.Flags}
	at := n
	if name := rebuildTS7DeclName(n); name != nil {
		at, d.Name = name, name.Utf8Text(f.Src)
	} else {
		r.stats["declaration_name_missing:"+n.Kind()]++
	}
	p := at.StartPosition()
	d.Line, d.Column = int(p.Row)+1, int(p.Column)+1
	d.ID = rebuildTS7ID(rel, d.Line, d.Column, d.Name)
	r.decls[d.ID] = d
	r.resolved[handle] = d.ID
	return d.ID, nil
}

// shorthandValue is the value symbol read by a shorthand property `{ x }`:
// getShorthandAssignmentValueSymbol at the ShorthandPropertyAssignment,
// whose handle is the parent of the innermost node-table node ending at the
// identifier.
func (r *rebuildTS7Run) shorthandValue(fileName string, s rebuildTS7Site) (*rebuildTS7Symbol, error) {
	table, err := r.table(fileName)
	if err != nil {
		return nil, err
	}
	inner := 0
	for i := 1; (i+1)*rebuildTS7NodeSize <= len(table); i++ {
		node := table[i*rebuildTS7NodeSize:]
		if binary.LittleEndian.Uint32(node[4:]) <= s.UTF16 && binary.LittleEndian.Uint32(node[8:]) == s.UTF16End {
			inner = i
		}
	}
	if inner == 0 {
		return nil, fmt.Errorf("shorthand %s:%d:%d: no node ends at UTF-16 %d", s.Source.File, s.Line, s.Column, s.UTF16End)
	}
	parent := binary.LittleEndian.Uint32(table[inner*rebuildTS7NodeSize+16:])
	var value *rebuildTS7Symbol
	err = r.c.call("getShorthandAssignmentValueSymbol", map[string]any{"snapshot": r.snapshot, "project": r.project, "location": fmt.Sprintf("%d.0.%s", parent, r.key(fileName))}, &value)
	return value, err
}

// rebuildTS7Open starts a session on a fresh connection: initialize,
// updateSnapshot opening <root>/tsconfig.json, getSourceFileNames. It
// returns the run and the project's in-scope files, sorted.
func rebuildTS7Open(c *rebuildTS7Client, root string) (*rebuildTS7Run, []string, error) {
	r := &rebuildTS7Run{c: c, root: root, names: map[string]string{}, files: map[string]*rebuildTS7File{}, tables: map[string][]byte{}, resolved: map[string]string{}, prefixes: map[string]string{}, aliases: map[uint64]*rebuildTS7Symbol{}, decls: map[string]rebuildTS7Decl{}, stats: map[string]int{}}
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
		if r.key(p.ConfigFileName) == r.key(config) {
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
		r.names[r.key(name)] = name
		if rel, ok := r.rel(name); ok && rebuildTS7InScope(rel) {
			measured = append(measured, name)
		}
	}
	slices.Sort(measured)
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

// resolve follows an alias to its target and maps each declaration to an
// ID; a nil symbol means no symbol or no declaration.
func (r *rebuildTS7Run) resolve(sym *rebuildTS7Symbol) (*rebuildTS7Symbol, []string, error) {
	if sym != nil && sym.Flags&rebuildTS7AliasFlag != 0 {
		r.stats["alias_sites"]++
		if _, ok := r.aliases[sym.ID]; !ok {
			var target *rebuildTS7Symbol
			if err := r.c.call("getAliasedSymbol", map[string]any{"snapshot": r.snapshot, "project": r.project, "symbol": sym.ID}, &target); err != nil {
				return nil, nil, err
			}
			r.aliases[sym.ID] = target
		}
		sym = r.aliases[sym.ID]
	}
	if sym == nil || len(sym.Declarations) == 0 {
		r.stats["unresolved_positions"]++
		return nil, nil, nil
	}
	ids := make([]string, len(sym.Declarations))
	for i, handle := range sym.Declarations {
		id, err := r.declaration(handle, sym)
		if err != nil {
			return nil, nil, err
		}
		ids[i] = id
	}
	return sym, ids, nil
}

// rebuildTS7Result is the reference set and its file listings.
type rebuildTS7Result struct {
	Facts              []rebuildTS7Fact
	Decls              []rebuildTS7Decl
	Measured, Unlisted []string // project-relative, sorted
	Stats              map[string]int
}

// rebuildTS7Collect runs the reference set over a fresh connection. A site
// is a declaration site when it names any of its symbol's declarations;
// every other resolved site is a use of the first declaration, or of the
// value declaration for a call, new or jsx site. An other site of a module
// symbol that is not also a function or class is namespace-root.
func rebuildTS7Collect(c *rebuildTS7Client, root string) (*rebuildTS7Result, error) {
	r, measured, err := rebuildTS7Open(c, root)
	if err != nil {
		return nil, err
	}
	defer r.close()
	res := &rebuildTS7Result{Facts: []rebuildTS7Fact{}, Decls: []rebuildTS7Decl{}, Measured: []string{}, Unlisted: []string{}, Stats: r.stats}
	inProject := map[string]bool{}
	for _, name := range measured {
		rel, _ := r.rel(name)
		inProject[rel] = true
		res.Measured = append(res.Measured, rel)
	}
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git") {
			return filepath.SkipDir
		}
		if rel, ok := r.rel(path); ok && !d.IsDir() && rebuildTS7InScope(rel) && !inProject[rel] {
			res.Unlisted = append(res.Unlisted, rel)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	r.stats["walked_files_not_in_project"] = len(res.Unlisted)
	for _, name := range measured {
		rel, _ := r.rel(name)
		f, err := r.file(name, rel)
		if err != nil {
			return nil, err
		}
		for chunk := range slices.Chunk(f.Sites, 2000) {
			positions := make([]uint32, len(chunk))
			for i, s := range chunk {
				positions[i] = s.UTF16
			}
			symbols, err := r.symbolsAt(name, positions)
			if err != nil {
				return nil, err
			}
			r.stats["positions"] += len(chunk)
			for i, sym := range symbols {
				s := chunk[i]
				if s.Context == "shorthand" {
					if sym, err = r.shorthandValue(name, s); err != nil {
						return nil, err
					}
					if sym == nil {
						r.stats["shorthand_value_unresolved"]++
						continue
					}
				}
				sym, ids, err := r.resolve(sym)
				if err != nil {
					return nil, err
				}
				if sym == nil {
					continue
				}
				if slices.Contains(ids, rebuildTS7ID(rel, s.Line, s.Column, s.Name)) {
					r.stats["declaration_sites"]++
					continue
				}
				context, target := s.Context, ids[0]
				if context == "other" && sym.Flags&rebuildTS7ModuleFlag != 0 && sym.Flags&rebuildTS7ValueFlag == 0 {
					context = "namespace-root"
				}
				if sym.ValueDeclaration != "" && (context == "call" || context == "new" || context == "jsx") {
					if target, err = r.declaration(sym.ValueDeclaration, sym); err != nil {
						return nil, err
					}
				}
				fact := rebuildTS7Fact{File: rel, Line: s.Line, Column: s.Column, Name: s.Name, Context: context, Source: s.Source, Target: target, TargetFlags: sym.Flags}
				if d, ok := r.decls[target]; ok {
					fact.TargetSpan = &d.Span
				}
				res.Facts = append(res.Facts, fact)
			}
		}
	}
	for _, d := range r.decls {
		res.Decls = append(res.Decls, d)
	}
	slices.SortFunc(res.Decls, func(a, b rebuildTS7Decl) int { return strings.Compare(a.ID, b.ID) })
	return res, nil
}

// rebuildTS7Stderr is a locked writer for the child's stderr.
type rebuildTS7Stderr struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *rebuildTS7Stderr) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *rebuildTS7Stderr) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// rebuildTS7Deadline is the end of a tsc run: TS7TimeoutSeconds (default
// 3600) from now, but 30 s before the go test -timeout deadline, so the run
// fails with its own text before the test binary panics.
func rebuildTS7Deadline(t *testing.T, seconds int) time.Time {
	deadline := time.Now().Add(time.Duration(cmp.Or(seconds, 3600)) * time.Second)
	if testEnd, ok := t.Deadline(); ok && testEnd.Add(-30*time.Second).Before(deadline) {
		deadline = testEnd.Add(-30 * time.Second)
	}
	return deadline
}

// rebuildTS7Reference runs the TypeScript 7 binary on the recipe's project
// and writes the reference set to opts.Out; without TS7Binary it skips.
// rebuildTS7Deadline bounds the whole run: tsc is killed when it passes, and
// on any failure; a failure names the deadline when it has passed.
func rebuildTS7Reference(t *testing.T, opts rebuildOptions) {
	t.Helper()
	if opts.TS7Binary == "" {
		t.Skip("TypeScript 7 reference run needs recipe TS7Binary")
	}
	require.NotEmpty(t, opts.InputCommit, "recipe needs InputCommit")
	require.Equal(t, filepath.Clean(opts.Root), filepath.Clean(opts.TS7Project), "recipe TS7Project must be Root")
	root, err := filepath.EvalSymlinks(opts.TS7Project)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(opts.Out, 0o700))
	deadline := rebuildTS7Deadline(t, opts.TS7TimeoutSeconds)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	t.Cleanup(cancel)
	stderr := &rebuildTS7Stderr{}
	why := func() string {
		return fmt.Sprintf("run deadline %s (%v); tsc stderr: %s", deadline.Format(time.RFC3339), ctx.Err(), stderr.String())
	}
	version, err := exec.CommandContext(ctx, opts.TS7Binary, "--version").CombinedOutput()
	require.NoError(t, err, "tsc --version: %s; %s", version, why())
	cmd := exec.CommandContext(ctx, opts.TS7Binary, "--api", "-async", "-timing", "-cwd", root)
	cmd.WaitDelay = 10 * time.Second
	cmd.Stderr = stderr
	in, err := cmd.StdinPipe()
	require.NoError(t, err)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	start := time.Now()
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	client := &rebuildTS7Client{w: in, r: bufio.NewReader(out)}
	res, err := rebuildTS7Collect(client, root)
	require.NoError(t, err, why())
	var serverTiming json.RawMessage
	require.NoError(t, client.call("getServerTiming", nil, &serverTiming), why())
	require.NoError(t, in.Close())
	require.NoError(t, cmd.Wait(), why())
	collectNS := time.Since(start).Nanoseconds()
	var peakRSS int64
	if u, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok {
		peakRSS = u.Maxrss // bytes on darwin, KiB elsewhere
		if runtime.GOOS != "darwin" {
			peakRSS *= 1024
		}
	}
	rebuildJSONL(t, filepath.Join(opts.Out, "compiler-facts.jsonl"), res.Facts)
	rebuildJSON(t, filepath.Join(opts.Out, "compiler-declarations.json"), res.Decls)
	rebuildJSON(t, filepath.Join(opts.Out, "ts7-files.json"), map[string]any{"measured": res.Measured, "walked_not_in_project": res.Unlisted})
	rebuildJSON(t, filepath.Join(opts.Out, "ts7-execution.json"), map[string]any{"recipe": opts, "tsc_version": strings.TrimSpace(string(version)), "collect_wall_ns": collectNS, "collect_wall": "tsc start to exit: project load, listing, every query and the server timing call, with the client's tree-sitter parsing and the root walk", "collect_rtt_ns": client.rtt.Nanoseconds(), "collect_rtt": "the client's summed server round trips (request write to response read)", "server_timing": serverTiming, "tsc_peak_rss_bytes": peakRSS, "facts": len(res.Facts), "declarations": len(res.Decls), "counts": res.Stats})
	fmt.Printf("P0_TS7 collect_wall_ns=%d peak_rss=%d facts=%d declarations=%d %v\n", collectNS, peakRSS, len(res.Facts), len(res.Decls), res.Stats)
}

// TestRebuildTS7Reference is the opt-in TypeScript 7 run: a recipe
// (-rebuild-accuracy-config) with TS7Binary, TS7Project (= Root), Out and
// InputCommit.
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

// rebuildTS7FakeNode is a node of a fake file's node table: the UTF-16 span
// of Text's first occurrence after After's first occurrence, and its parent.
type rebuildTS7FakeNode struct {
	Text, After string
	Parent      int
}

// rebuildTS7FakeAPI answers the API for a fake project under Root: the
// symbol of the identifier at each position by file and name (name@line
// first), alias
// targets, shorthand value symbols by node handle, and node tables. Answer,
// when set, may replace a method's answer.
type rebuildTS7FakeAPI struct {
	t             *testing.T
	Root          string
	Files         map[string]string
	CaseSensitive bool
	Names         []string
	Symbols       map[string]map[string]*rebuildTS7Symbol
	Aliased       map[uint64]*rebuildTS7Symbol
	Shorthand     map[string]*rebuildTS7Symbol
	Nodes         map[string][]rebuildTS7FakeNode
	Answer        func(method string) (result any, errText string, ok bool)
	Calls         []string
}

func newRebuildTS7FakeAPI(t *testing.T, files map[string]string) *rebuildTS7FakeAPI {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	api := &rebuildTS7FakeAPI{t: t, Root: root, Files: files, CaseSensitive: true, Symbols: map[string]map[string]*rebuildTS7Symbol{}, Aliased: map[uint64]*rebuildTS7Symbol{}, Shorthand: map[string]*rebuildTS7Symbol{}, Nodes: map[string][]rebuildTS7FakeNode{}}
	for name, text := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(text), 0o644))
	}
	return api
}

// Handle is the node handle of a file's node, with the path folded as the
// server folds it.
func (f *rebuildTS7FakeAPI) Handle(file string, node int) string {
	path := filepath.Join(f.Root, file)
	if !f.CaseSensitive {
		path = strings.ToLower(path)
	}
	return fmt.Sprintf("%d.0.%s", node, path)
}

func (f *rebuildTS7FakeAPI) Connect() *rebuildTS7Client {
	return rebuildTS7Fake(f.t, f.handle)
}

func (f *rebuildTS7FakeAPI) handle(method string, raw json.RawMessage) (any, string) {
	t := f.t
	var p struct {
		Snapshot  uint64   `json:"snapshot"`
		Project   string   `json:"project"`
		File      string   `json:"file"`
		Positions []int    `json:"positions"`
		Symbol    uint64   `json:"symbol"`
		Location  string   `json:"location"`
		Open      []string `json:"openProjects"`
	}
	_ = json.Unmarshal(raw, &p)
	f.Calls = append(f.Calls, method)
	if method == "getSymbolsAtPositions" {
		f.Calls[len(f.Calls)-1] += fmt.Sprintf(" %d", len(p.Positions))
	}
	if f.Answer != nil {
		if result, errText, ok := f.Answer(method); ok {
			return result, errText
		}
	}
	if method != "initialize" && method != "updateSnapshot" && (p.Snapshot != 7 || p.Project != "p1") {
		t.Errorf("%s params %s", method, raw)
	}
	config := filepath.Join(f.Root, "tsconfig.json")
	rel, _ := filepath.Rel(f.Root, p.File)
	switch method {
	case "initialize":
		return map[string]any{"useCaseSensitiveFileNames": f.CaseSensitive, "currentDirectory": f.Root}, ""
	case "updateSnapshot":
		if !slices.Equal([]string{config}, p.Open) {
			t.Errorf("updateSnapshot openProjects %v", p.Open)
		}
		if !f.CaseSensitive {
			config = strings.ToLower(config)
		}
		return map[string]any{"snapshot": 7, "projects": []map[string]any{{"id": "p1", "configFileName": config}}}, ""
	case "getSourceFileNames":
		names := []string{}
		for _, name := range f.Names {
			if !filepath.IsAbs(name) {
				name = filepath.Join(f.Root, name)
			}
			names = append(names, name)
		}
		return names, ""
	case "getSymbolsAtPositions":
		// Read the identifier at each UTF-16 position on its own.
		text := utf16.Encode([]rune(f.Files[rel]))
		ident := func(c uint16) bool {
			return c == '_' || c == '#' || c < 128 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9')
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
			name := string(utf16.Decode(text[pos:end]))
			line := 1 + strings.Count(string(utf16.Decode(text[:pos])), "\n")
			if sym, ok := f.Symbols[rel][fmt.Sprintf("%s@%d", name, line)]; ok {
				out[i] = sym
			} else {
				out[i] = f.Symbols[rel][name]
			}
		}
		return out, ""
	case "getAliasedSymbol":
		return f.Aliased[p.Symbol], ""
	case "getShorthandAssignmentValueSymbol":
		value, ok := f.Shorthand[p.Location]
		if !ok {
			t.Errorf("shorthand location %s", p.Location)
		}
		return value, ""
	case "getSourceFile":
		text, nodes := f.Files[rel], f.Nodes[rel]
		u16 := func(s string) int { return len(utf16.Encode([]rune(s))) }
		data := make([]byte, 44+(len(nodes)+1)*rebuildTS7NodeSize)
		binary.LittleEndian.PutUint32(data, rebuildTS7Protocol<<24)
		binary.LittleEndian.PutUint32(data[rebuildTS7NodesOffset:], 44)
		for i, n := range nodes {
			node := data[44+(i+1)*rebuildTS7NodeSize:]
			from := strings.Index(text, n.After) + len(n.After)
			start := from + strings.Index(text[from:], n.Text)
			binary.LittleEndian.PutUint32(node[4:], uint32(u16(text[:start])))
			binary.LittleEndian.PutUint32(node[8:], uint32(u16(text[:start+len(n.Text)])))
			binary.LittleEndian.PutUint32(node[16:], uint32(n.Parent))
		}
		return map[string]string{"data": base64.StdEncoding.EncodeToString(data)}, ""
	}
	return nil, "unexpected method " + method
}

// rebuildTS7FakeProject is the controls' main project: a.ts imports b and C
// from b.ts with non-ASCII text before its identifiers, plus a declaration
// file and a file the project does not list.
func rebuildTS7FakeProject(t *testing.T) *rebuildTS7FakeAPI {
	t.Helper()
	f := newRebuildTS7FakeAPI(t, map[string]string{
		"b.ts":       "export function b() {\n  return \"😀😀😀😀\"\n}\nexport class C {}\n",
		"a.ts":       "// é 😀\nimport { b, C } from \"./b\"\nconst s = \"😀\"\nexport function a() { b(); return new C() }\nconsole.log(a, s)\n",
		"types.d.ts": "export {}\n",
		"extra.ts":   "export const x = 1\n",
	})
	f.Names = []string{"a.ts", "b.ts", "types.d.ts", "node_modules/m/index.ts", "/lib/lib.d.ts"}
	f.Nodes["b.ts"] = []rebuildTS7FakeNode{{Text: "export function b() {\n  return \"😀😀😀😀\"\n}"}, {Text: "export class C {}"}}
	f.Nodes["a.ts"] = []rebuildTS7FakeNode{{Text: "s = \"😀\""}, {Text: "export function a() { b(); return new C() }"}}
	f.Symbols["a.ts"] = map[string]*rebuildTS7Symbol{
		"b":       {ID: 1, Name: "b", Flags: rebuildTS7AliasFlag, Declarations: []string{f.Handle("a.ts", 9)}},
		"C":       {ID: 2, Name: "C", Flags: rebuildTS7AliasFlag, Declarations: []string{f.Handle("a.ts", 9)}},
		"s":       {ID: 3, Name: "s", Flags: 2, Declarations: []string{f.Handle("a.ts", 1)}},
		"a":       {ID: 4, Name: "a", Flags: 16, Declarations: []string{f.Handle("a.ts", 2)}},
		"console": {ID: 5, Name: "console", Flags: 2, Declarations: []string{"4.0./lib/lib.d.ts"}},
	}
	f.Symbols["b.ts"] = map[string]*rebuildTS7Symbol{
		"b": {ID: 6, Name: "b", Flags: 16, Declarations: []string{f.Handle("b.ts", 1)}},
		"C": {ID: 7, Name: "C", Flags: 32, Declarations: []string{f.Handle("b.ts", 2)}},
	}
	f.Aliased[1], f.Aliased[2] = f.Symbols["b.ts"]["b"], f.Symbols["b.ts"]["C"]
	return f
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
		f := rebuildTS7FakeProject(t)
		// When the reference set is collected.
		res, err := rebuildTS7Collect(f.Connect(), f.Root)
		require.NoError(t, err)
		// Then the call, the new expression and the other uses carry their
		// positions, the declarations behind the imports, the lib target
		// and the module source; log has no symbol; imports are left out.
		fn := rebuildTS7Span{File: "a.ts", StartLine: 4, StartColumn: 8, EndLine: 4, EndColumn: 44}
		module := rebuildTS7Span{File: "a.ts", Module: true}
		bSpan := rebuildTS7Span{File: "b.ts", StartLine: 1, StartColumn: 1, EndLine: 3, EndColumn: 2}
		cSpan := rebuildTS7Span{File: "b.ts", StartLine: 4, StartColumn: 1, EndLine: 4, EndColumn: 18}
		sSpan := rebuildTS7Span{File: "a.ts", StartLine: 3, StartColumn: 7, EndLine: 3, EndColumn: 17}
		aSpan := rebuildTS7Span{File: "a.ts", StartLine: 4, StartColumn: 1, EndLine: 4, EndColumn: 44}
		require.Equal(t, []rebuildTS7Fact{
			{File: "a.ts", Line: 4, Column: 23, Name: "b", Context: "call", Source: fn, Target: "ts:b.ts:1:17:b", TargetSpan: &bSpan, TargetFlags: 16},
			{File: "a.ts", Line: 4, Column: 39, Name: "C", Context: "new", Source: fn, Target: "ts:b.ts:4:14:C", TargetSpan: &cSpan, TargetFlags: 32},
			{File: "a.ts", Line: 5, Column: 1, Name: "console", Context: "other", Source: module, Target: "ext::lib:lib.d.ts:console", TargetFlags: 2},
			{File: "a.ts", Line: 5, Column: 13, Name: "a", Context: "other", Source: module, Target: "ts:a.ts:4:17:a", TargetSpan: &aSpan, TargetFlags: 16},
			{File: "a.ts", Line: 5, Column: 16, Name: "s", Context: "other", Source: module, Target: "ts:a.ts:3:7:s", TargetSpan: &sSpan, TargetFlags: 2},
		}, res.Facts)
		require.Equal(t, []rebuildTS7Decl{
			{ID: "ts:a.ts:3:7:s", File: "a.ts", Name: "s", Line: 3, Column: 7, Span: sSpan, Flags: 2},
			{ID: "ts:a.ts:4:17:a", File: "a.ts", Name: "a", Line: 4, Column: 17, Span: aSpan, Flags: 16},
			{ID: "ts:b.ts:1:17:b", File: "b.ts", Name: "b", Line: 1, Column: 17, Span: bSpan, Flags: 16},
			{ID: "ts:b.ts:4:14:C", File: "b.ts", Name: "C", Line: 4, Column: 14, Span: cSpan, Flags: 32},
		}, res.Decls)
		require.Equal(t, []string{"a.ts", "b.ts"}, res.Measured)
		require.Equal(t, []string{"extra.ts"}, res.Unlisted)
		require.Equal(t, map[string]int{"project_files": 5, "measured_files": 2, "walked_files_not_in_project": 1, "positions": 10, "alias_sites": 2, "unresolved_positions": 1, "lib_targets": 1, "declaration_sites": 4, "import_sites_skipped": 2}, res.Stats)
	})
	t.Run("declaration-names-from-the-node", func(t *testing.T) {
		// Given declarations as the compiler spans them, pos before any
		// leading trivia: a documented default export, a private field, a
		// constructor, a namespace import and a default expression.
		text := "/** doc */\nexport default function () { return 1 }\nexport class K {\n  #x = 1\n  constructor() { this.#x = 2 }\n}\nimport * as ns from \"./b\"\nexport default 1 + 2\n"
		f, _, err := rebuildTS7Parse("c.ts", []byte(text))
		require.NoError(t, err)
		defer f.tree.Close()
		u16 := func(s string) uint32 { return uint32(len(utf16.Encode([]rune(s)))) }
		span := func(s string, fromStart bool) (uint32, uint32) {
			i := strings.Index(text, s)
			if fromStart {
				return 0, u16(text[:i+len(s)])
			}
			return u16(text[:i]), u16(text[:i+len(s)])
		}
		for _, c := range []struct {
			text      string
			fromStart bool
			line, col int
			name      string // "" when the node has no name
		}{
			{"export default function () { return 1 }", true, 2, 1, ""},
			{"#x = 1", false, 4, 3, "#x"},
			{"constructor() { this.#x = 2 }", false, 5, 3, "constructor"},
			{"* as ns", false, 7, 13, "ns"},
			{"export default 1 + 2", false, 8, 1, ""},
		} {
			pos, end := span(c.text, c.fromStart)
			n, exact := rebuildTS7DeclNode(f, pos, end)
			require.True(t, exact, c.text)
			at, name := n, ""
			if nameNode := rebuildTS7DeclName(n); nameNode != nil {
				at, name = nameNode, nameNode.Utf8Text(f.Src)
			}
			p := at.StartPosition()
			require.Equal(t, []any{c.line, c.col, c.name}, []any{int(p.Row) + 1, int(p.Column) + 1, name}, c.text)
		}
	})
	t.Run("parse-contexts-sources-and-skips", func(t *testing.T) {
		// Given a TSX file with export specifiers, arrow functions, a class
		// field arrow, an object method, a function expression, a
		// self-closing tag and a paired element.
		text := "export { q as r }\nconst h = () => f()\nclass P { m = () => g(); n() { new Q() } }\nconst o2 = { k() { return z }, y }\nconst e2 = function () { w() }\nconst j = <Tag a={1} />\nconst pe = <Box>{j}</Box>\n"
		f, skipped, err := rebuildTS7Parse("x.tsx", []byte(text))
		require.NoError(t, err)
		defer f.tree.Close()
		got := map[string]string{}
		for _, s := range f.Sites {
			got[s.Name] = fmt.Sprintf("%s %d:%d", s.Context, s.Source.StartLine, s.Source.StartColumn)
		}
		// Then each site has its context and its innermost function.
		require.Equal(t, map[string]string{
			"h": "other 0:0", "f": "call 2:11", "P": "other 0:0", "m": "other 0:0", "g": "call 3:15", "n": "other 3:26",
			"Q": "new 3:26", "o2": "other 0:0", "k": "other 4:14", "z": "other 4:14", "y": "shorthand 0:0",
			"e2": "other 0:0", "w": "call 5:12", "j": "other 0:0", "Tag": "jsx 0:0", "a": "other 0:0",
			"pe": "other 0:0", "Box": "jsx 0:0",
		}, got)
		require.Equal(t, map[string]int{"export_specifier_sites_skipped": 2, "jsx_closing_sites_skipped": 1}, skipped)
		// And an exported name has the export context.
		for _, text := range []string{"export default d\n", "export = d\n", "export * as d from \"./x\"\n"} {
			f, _, err := rebuildTS7Parse("e.ts", []byte(text))
			require.NoError(t, err)
			require.Len(t, f.Sites, 1, text)
			require.Equal(t, "export", f.Sites[0].Context, text)
			f.tree.Close()
		}
	})
	t.Run("overloads-accessors-and-shorthand", func(t *testing.T) {
		// Given an overload pair with its body (the value declaration), a
		// class merged with a namespace with a get/set pair and a
		// constructor, a shorthand property reading y, and a member call on
		// a file module's namespace.
		f := newRebuildTS7FakeAPI(t, map[string]string{"d.ts": "export function o(a: string): void\nexport function o(a: number): void\nexport function o(a: any) {}\nexport class G { get v() { return 1 } set v(n: number) {} constructor() {} }\no(1)\nconst y = 1\nconst obj = { y }\nnew G().v\nns.o(2)\nG.prototype\n"})
		f.Names = []string{"d.ts"}
		f.Nodes["d.ts"] = []rebuildTS7FakeNode{
			{Text: "export function o(a: string): void"}, {Text: "export function o(a: number): void"}, {Text: "export function o(a: any) {}"},
			{Text: "export class G { get v() { return 1 } set v(n: number) {} constructor() {} }"}, {Text: "get v() { return 1 }"}, {Text: "set v(n: number) {}"},
			{Text: "y = 1"}, {Text: " y", After: "obj = {"}, {Text: "y", After: "obj = { ", Parent: 8},
			{Text: f.Files["d.ts"]},
		}
		y := &rebuildTS7Symbol{ID: 4, Name: "y", Flags: 2, Declarations: []string{f.Handle("d.ts", 7)}}
		g := &rebuildTS7Symbol{ID: 2, Name: "G", Flags: 32 | 1<<10, Declarations: []string{f.Handle("d.ts", 4)}}
		f.Symbols["d.ts"] = map[string]*rebuildTS7Symbol{
			"o": {ID: 1, Name: "o", Flags: 16, Declarations: []string{f.Handle("d.ts", 1), f.Handle("d.ts", 2), f.Handle("d.ts", 3)}, ValueDeclaration: f.Handle("d.ts", 3)},
			"G": g,
			// At a constructor's name the compiler gives the class.
			"constructor": g,
			"v":           {ID: 3, Name: "v", Flags: 1<<15 | 1<<16, Declarations: []string{f.Handle("d.ts", 5), f.Handle("d.ts", 6)}},
			"y":           y,
			// At the shorthand the position's symbol is the property.
			"y@7": {ID: 5, Name: "y", Flags: 4, Declarations: []string{f.Handle("d.ts", 8)}},
			// A file module, named by its quoted absolute path.
			"ns": {ID: 6, Name: "\"" + f.Root + "/d\"", Flags: 1 << 9, Declarations: []string{f.Handle("d.ts", 10)}},
		}
		f.Shorthand[f.Handle("d.ts", 8)] = y
		res, err := rebuildTS7Collect(f.Connect(), f.Root)
		require.NoError(t, err)
		// Then every overload and accessor name is a declaration site, the
		// constructor is skipped, and the uses target the first declaration
		// (calls the value declaration); the shorthand reads y; the module's
		// use is a namespace root without its path, the class's is not.
		var got []string
		for _, fact := range res.Facts {
			got = append(got, fmt.Sprintf("%d:%d %s %s %s", fact.Line, fact.Column, fact.Name, fact.Context, fact.Target))
		}
		require.Equal(t, []string{"5:1 o call ts:d.ts:3:17:o", "7:15 y shorthand ts:d.ts:6:7:y", "8:5 G new ts:d.ts:4:14:G", "8:9 v other ts:d.ts:4:22:v", "9:1 ns namespace-root ts:d.ts:1:1:<module>", "9:4 o call ts:d.ts:3:17:o", "10:1 G other ts:d.ts:4:14:G"}, got)
		require.Equal(t, []int{7, 1}, []int{res.Stats["declaration_sites"], res.Stats["constructor_sites_skipped"]})
		data, err := json.Marshal(res)
		require.NoError(t, err)
		require.NotContains(t, string(data), f.Root)
		require.Equal(t, 1, res.Stats["declaration_name_missing:program"])
	})
	t.Run("external-target-forms", func(t *testing.T) {
		// Given uses of declarations in node_modules, outside Root, in a
		// file module outside Root (named by its absolute path) and in a
		// .js file under Root.
		f := newRebuildTS7FakeAPI(t, map[string]string{"e.ts": "m1\nx1\nq1\nj1\n", "lib.js": "exports.j1 = 1\n"})
		f.Names = []string{"e.ts", "lib.js"}
		f.Symbols["e.ts"] = map[string]*rebuildTS7Symbol{
			"m1": {ID: 1, Name: "m1", Flags: 2, Declarations: []string{f.Handle("node_modules/m/index.ts", 1)}},
			"x1": {ID: 2, Name: "x1", Flags: 2, Declarations: []string{"1.0./elsewhere/x.d.ts"}},
			"q1": {ID: 3, Name: "\"/elsewhere/q\"", Flags: 1 << 9, Declarations: []string{"1.0./elsewhere/q.d.ts"}},
			"j1": {ID: 4, Name: "j1", Flags: 4, Declarations: []string{f.Handle("lib.js", 1)}},
		}
		res, err := rebuildTS7Collect(f.Connect(), f.Root)
		require.NoError(t, err)
		// Then each gets its ext:: form and count, and no path from
		// outside Root.
		var got []string
		for _, fact := range res.Facts {
			got = append(got, fact.Context+" "+fact.Target)
		}
		require.Equal(t, []string{"other ext::node_modules/m/index.ts:m1", "other ext::outside:x.d.ts:x1", "namespace-root ext::outside:q.d.ts:<module>", "other ext::non-ts:lib.js:j1"}, got)
		require.Equal(t, []int{1, 2, 1}, []int{res.Stats["node_modules_targets"], res.Stats["outside_targets"], res.Stats["non_ts_targets"]})
		require.Empty(t, res.Decls)
	})
	t.Run("deadline-names-itself", func(t *testing.T) {
		// Given a tsc stub that answers --version and then never answers
		// the API, run by a child test binary with a 32 s -timeout.
		dir := t.TempDir()
		stub, recipe := filepath.Join(dir, "tsc"), filepath.Join(dir, "recipe.json")
		require.NoError(t, os.WriteFile(stub, []byte("#!/bin/sh\n[ \"$1\" = --version ] && { echo 7.0.2-stub; exit 0; }\nexec sleep 60\n"), 0o755))
		data, err := json.Marshal(rebuildOptions{Root: dir, TS7Project: dir, TS7Binary: stub, Out: filepath.Join(dir, "out"), InputCommit: "c"})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(recipe, data, 0o644))
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		start := time.Now()
		out, err := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRebuildTS7Reference$", "-test.timeout=32s", "-rebuild-accuracy-config="+recipe).CombinedOutput()
		// Then the run fails with its own text well before the binary's
		// timeout, naming the deadline.
		require.Error(t, err)
		require.Less(t, time.Since(start), 20*time.Second, "%s", out)
		require.Contains(t, string(out), "run deadline", "%s", out)
		require.Contains(t, string(out), "context deadline exceeded", "%s", out)
	})
	t.Run("case-insensitive-file-system", func(t *testing.T) {
		// Given a server that folds paths in handles and the config name.
		f := newRebuildTS7FakeAPI(t, map[string]string{"Mixed.ts": "export function Fn() {}\nFn()\n"})
		f.CaseSensitive, f.Names = false, []string{"Mixed.ts"}
		f.Nodes["Mixed.ts"] = []rebuildTS7FakeNode{{Text: "export function Fn() {}"}}
		f.Symbols["Mixed.ts"] = map[string]*rebuildTS7Symbol{"Fn": {ID: 1, Name: "Fn", Flags: 16, Declarations: []string{f.Handle("Mixed.ts", 1)}}}
		res, err := rebuildTS7Collect(f.Connect(), f.Root)
		require.NoError(t, err)
		// Then the target keeps the file's own case.
		require.Len(t, res.Facts, 1)
		require.Equal(t, "ts:Mixed.ts:1:17:Fn", res.Facts[0].Target)
	})
	t.Run("refusals", func(t *testing.T) {
		project := func() *rebuildTS7FakeAPI {
			f := newRebuildTS7FakeAPI(t, map[string]string{"a.ts": "export function a() {}\na()\n"})
			f.Names = []string{"a.ts"}
			f.Nodes["a.ts"] = []rebuildTS7FakeNode{{Text: "export function a() {}"}}
			f.Symbols["a.ts"] = map[string]*rebuildTS7Symbol{"a": {ID: 1, Name: "a", Declarations: []string{f.Handle("a.ts", 1)}}}
			return f
		}
		// A handle past the node table.
		f := project()
		f.Symbols["a.ts"]["a"].Declarations = []string{f.Handle("a.ts", 9)}
		_, err := rebuildTS7Collect(f.Connect(), f.Root)
		require.ErrorContains(t, err, "index outside the")
		// Fewer symbols than positions.
		f = project()
		f.Answer = func(method string) (any, string, bool) { return []any{}, "", method == "getSymbolsAtPositions" }
		_, err = rebuildTS7Collect(f.Connect(), f.Root)
		require.ErrorContains(t, err, "0 symbols for 2 positions")
		// Another encoder protocol.
		f = project()
		f.Answer = func(method string) (any, string, bool) {
			data := make([]byte, 44)
			binary.LittleEndian.PutUint32(data, 6<<24)
			return map[string]string{"data": base64.StdEncoding.EncodeToString(data)}, "", method == "getSourceFile"
		}
		_, err = rebuildTS7Collect(f.Connect(), f.Root)
		require.ErrorContains(t, err, "encoder protocol 6")
		// A file starting with a byte-order mark.
		f = project()
		require.NoError(t, os.WriteFile(filepath.Join(f.Root, "a.ts"), []byte("\ufeffexport function a() {}\n"), 0o644))
		_, err = rebuildTS7Collect(f.Connect(), f.Root)
		require.ErrorContains(t, err, "a.ts starts with a byte-order mark")
		// A server error, with its text.
		f = project()
		f.Answer = func(method string) (any, string, bool) { return nil, "API is not ready", method == "updateSnapshot" }
		_, err = rebuildTS7Collect(f.Connect(), f.Root)
		require.ErrorContains(t, err, "updateSnapshot: server error -32603: API is not ready")
		// A response to another request.
		clientIn, serverOut := io.Pipe()
		serverIn, clientOut := io.Pipe()
		go func() {
			if _, err := rebuildTS7Read(bufio.NewReader(serverIn)); err == nil {
				_ = rebuildTS7Write(serverOut, []byte(`{"jsonrpc":"2.0","id":99,"result":{}}`))
			}
		}()
		t.Cleanup(func() { _ = clientOut.Close() })
		_, err = rebuildTS7Collect(&rebuildTS7Client{w: clientOut, r: bufio.NewReader(clientIn)}, t.TempDir())
		require.ErrorContains(t, err, "initialize: response id 99, want 1")
	})
	t.Run("empty-project-and-chunks", func(t *testing.T) {
		// Given a project without files, and one with 2001 identifiers.
		f := newRebuildTS7FakeAPI(t, map[string]string{})
		res, err := rebuildTS7Collect(f.Connect(), f.Root)
		require.NoError(t, err)
		require.Empty(t, res.Facts)
		require.Empty(t, res.Measured)
		f = newRebuildTS7FakeAPI(t, map[string]string{"big.ts": strings.Repeat("v\n", 2001)})
		f.Names = []string{"big.ts"}
		res, err = rebuildTS7Collect(f.Connect(), f.Root)
		require.NoError(t, err)
		// Then the positions go in calls of at most 2000.
		require.Equal(t, []string{"initialize", "updateSnapshot", "getSourceFileNames", "getSymbolsAtPositions 2000", "getSymbolsAtPositions 1"}, f.Calls)
		require.Equal(t, 2001, res.Stats["unresolved_positions"])
	})
}
