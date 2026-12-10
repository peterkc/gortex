package languages

import (
	"slices"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// The capture lives only for one extraction. The existing lexical binding
// walk supplies nearest-scope evidence; the module projection keeps the
// original export names rather than trying to reconstruct them from moved
// dependency edges. Neither changes ordinary native extraction.
type rebuildJSTSModuleCapture struct {
	src         []byte
	lexical     *jsBuiltinReceivers
	state       string
	imports     map[string]rebuildJSImport
	localLines  map[string]int
	topTypes    map[string]uintptr
	exports     []string
	calls       map[graph.EdgeIdentity][]*graph.Edge
	bytes       int
	importBytes int
}

type rebuildJSImport struct {
	module, name string
	typeOnly     bool
}

const rebuildJSTSModuleRows = 16384
const rebuildJSTSModuleBytes = 16 << 20

func collectRebuildJSTSModule(root *sitter.Node, src []byte, language string, lexical *jsBuiltinReceivers) *rebuildJSTSModuleCapture {
	if lexical == nil {
		lexical = collectJSBuiltinReceivers(root, src, language)
	}
	c := &rebuildJSTSModuleCapture{src: src, lexical: lexical, state: "script", imports: make(map[string]rebuildJSImport), calls: make(map[graph.EdgeIdentity][]*graph.Edge)}
	for n := range root.NamedChildren() {
		switch n.Type() {
		case "import_statement":
			if c.state != "oversize" {
				c.state = "module"
				c.collectImport(n)
			}
		case "export_statement":
			if c.state != "oversize" {
				c.state = "module"
			}
		}
	}
	if c.state == "module" {
		c.localLines = rebuildJSTSLocalLines(root, src)
	}
	for n := range root.NamedChildren() {
		if n.Type() == "export_statement" {
			c.collectExport(n)
		}
	}
	if root.HasError() {
		c.state = "unknown"
	}
	return c
}

// Only the enclosing program can own a value export. Graph node IDs can
// collide with nested declarations, even when the node has a file Defines edge.
// Preserve the declaration line and withhold same-line collisions, which the
// graph cannot distinguish. A zero line records an explicit but unproved export.
func rebuildJSTSLocalLines(root *sitter.Node, src []byte) map[string]int {
	lines := make(map[string]int)
	register := func(n *sitter.Node, visit func(string, int)) {
		line := int(n.StartPoint().Row) + 1
		switch n.Type() {
		// An overload signature has no graph node or implementation to bind.
		case "function_declaration", "generator_function_declaration", "function_expression", "generator_function",
			"class_declaration", "abstract_class_declaration", "enum_declaration":
			if name := n.ChildByFieldName("name"); name != nil {
				visit(name.Content(src), line)
			}
		case "lexical_declaration", "variable_declaration":
			for d := range n.NamedChildren() {
				if d.Type() == "variable_declarator" {
					jsReceiverTargets(d.ChildByFieldName("name"), func(id *sitter.Node) { visit(id.Content(src), line) })
				}
			}
		}
	}
	for statement := range root.NamedChildren() {
		n := statement
		if statement.Type() == "export_statement" {
			n = statement.ChildByFieldName("declaration")
		}
		if n != nil {
			register(n, func(name string, line int) {
				if _, duplicate := lines[name]; duplicate {
					line = 0
				}
				lines[name] = line
			})
		}
	}
	walkNodes(root, func(n *sitter.Node) {
		parent := n.Parent()
		if parent != nil && parent.Type() == "export_statement" && n.Equal(parent.ChildByFieldName("declaration")) {
			parent = parent.Parent()
		}
		if parent == nil || parent.Type() == "program" {
			return
		}
		register(n, func(name string, line int) {
			if lines[name] == line {
				lines[name] = 0
			}
		})
	})
	return lines
}

func (c *rebuildJSTSModuleCapture) collectImport(n *sitter.Node) {
	module := jsRebuildModuleSource(n, c.src)
	if module == "" {
		return
	}
	c.addExport("\x00import", module, "*")
	clause := findChildByType(n, "import_clause")
	if clause == nil {
		return // side effect only
	}
	typeOnly := tsImportStatementTypeOnly(n, c.src)
	add := func(local, name string, only bool) {
		if c.state == "oversize" || local == "" || name == "" {
			return
		}
		charge := len(local) + len(name) + len(module) + 48
		if len(c.imports) >= rebuildJSTSModuleRows || charge > rebuildJSTSModuleBytes-c.importBytes {
			c.state = "oversize"
			return
		}
		c.importBytes += charge
		if _, duplicate := c.imports[local]; duplicate {
			c.imports[local] = rebuildJSImport{typeOnly: true}
			return
		}
		c.imports[local] = rebuildJSImport{module, name, only}
	}
	for b := range clause.NamedChildren() {
		switch b.Type() {
		case "identifier":
			add(b.Content(c.src), "default", typeOnly)
		case "namespace_import":
			if id := findChildByType(b, "identifier"); id != nil {
				add(id.Content(c.src), "*", typeOnly)
			}
		case "named_imports":
			for sp := range b.NamedChildren() {
				if sp.Type() != "import_specifier" {
					continue
				}
				name, alias := jsRebuildSpecifier(sp, c.src)
				add(alias, name, typeOnly || tsSpecifierTypeOnly(sp, c.src))
			}
		}
	}
}

func jsRebuildModuleSource(n *sitter.Node, src []byte) string {
	p := n.ChildByFieldName("source")
	if p == nil || p.Type() != "string" {
		return ""
	}
	text := p.Content(src)
	if len(text) < 2 || strings.ContainsRune(text, '\\') {
		return ""
	}
	return text[1 : len(text)-1]
}

func jsRebuildSpecifier(n *sitter.Node, src []byte) (name, alias string) {
	if id := n.ChildByFieldName("name"); id != nil {
		name = id.Content(src)
	}
	if id := n.ChildByFieldName("alias"); id != nil {
		alias = id.Content(src)
	}
	if name == "" {
		name, alias = jsSpecifierNames(n, src)
	}
	if alias == "" {
		alias = name
	}
	return name, alias
}

func (c *rebuildJSTSModuleCapture) addExport(public, module, upstream string) {
	if c.state == "oversize" || public == "" || upstream == "" {
		return
	}
	line := "0"
	if module == "" {
		line = strconv.Itoa(c.localLines[upstream])
	}
	charge := len(public) + len(module) + len(upstream) + len(line) + 4*16
	if len(c.exports)/4 == rebuildJSTSModuleRows || charge > rebuildJSTSModuleBytes-c.bytes {
		c.state = "oversize"
		c.exports = nil
		return
	}
	c.bytes += charge
	c.exports = append(c.exports, public, module, upstream, line)
}

func (c *rebuildJSTSModuleCapture) localExport(public, local string) {
	if imported, ok := c.imports[local]; ok {
		if !imported.typeOnly {
			c.addExport(public, imported.module, imported.name)
		}
		return
	}
	c.addExport(public, "", local)
}

func (c *rebuildJSTSModuleCapture) collectExport(n *sitter.Node) {
	module := jsRebuildModuleSource(n, c.src)
	if module == "" && n.ChildByFieldName("source") != nil {
		c.state = "unknown"
		return
	}
	if clause := findChildByType(n, "export_clause"); clause != nil {
		if tsExportStatementTypeOnly(n, c.src) {
			return
		}
		for sp := range clause.NamedChildren() {
			if sp.Type() != "export_specifier" || tsSpecifierTypeOnly(sp, c.src) {
				continue
			}
			name, alias := jsRebuildSpecifier(sp, c.src)
			if module == "" {
				c.localExport(alias, name)
			} else {
				c.addExport(alias, module, name)
			}
		}
		return
	}
	if module != "" {
		if tsExportStatementTypeOnly(n, c.src) {
			return
		}
		if ns := findChildByType(n, "namespace_export"); ns != nil {
			if id := findChildByType(ns, "identifier"); id != nil {
				c.addExport(id.Content(c.src), module, "*")
			}
		} else {
			for i := range n.ChildCount() {
				if n.Child(int(i)).Type() == "*" {
					c.addExport("*", module, "*")
					break
				}
			}
		}
		return
	}
	def := false
	for i := range n.ChildCount() {
		if n.Child(int(i)).Type() == "default" {
			def = true
			break
		}
	}
	decl := n.ChildByFieldName("declaration")
	if decl == nil {
		if def {
			if v := n.ChildByFieldName("value"); v != nil && v.Type() == "identifier" {
				c.localExport("default", v.Content(c.src))
			}
		}
		return
	}
	if def {
		if id := decl.ChildByFieldName("name"); id != nil {
			c.localExport("default", id.Content(c.src))
		}
		return
	}
	switch decl.Type() {
	case "function_declaration", "generator_function_declaration", "function_signature", "class_declaration", "abstract_class_declaration", "enum_declaration":
		if id := decl.ChildByFieldName("name"); id != nil {
			c.localExport(id.Content(c.src), id.Content(c.src))
		}
	case "lexical_declaration", "variable_declaration":
		for d := range decl.NamedChildren() {
			if d.Type() != "variable_declarator" {
				continue
			}
			jsReceiverTargets(d.ChildByFieldName("name"), func(id *sitter.Node) {
				name := id.Content(c.src)
				c.localExport(name, name)
			})
		}
	}
}

// stamp marks each raw edge before winner election. A duplicate raw identity
// with contradictory binding evidence is unresolved no matter which copy wins.
func (c *rebuildJSTSModuleCapture) stamp(edge *graph.Edge, expr *sitter.Node) {
	if c == nil || !graph.IsUnresolvedTarget(edge.To) {
		return
	}
	hint, _ := edge.BuiltinReceiverHint()
	fact := c.callFact(expr, hint)
	if fact == nil {
		return
	}
	key := graph.EdgeIdentityFor(edge)
	prior := c.calls[key]
	if len(prior) != 0 && !slices.Equal(prior[0].Meta[graph.RebuildJSTSCallMeta].([]string), fact) {
		fact = []string{"unknown", "", "", ""}
		for _, e := range prior {
			e.Meta[graph.RebuildJSTSCallMeta] = fact
		}
	}
	if edge.Meta == nil {
		edge.Meta = make(map[string]any)
	}
	edge.Meta[graph.RebuildJSTSCallMeta] = fact
	c.calls[key] = append(prior, edge)
}

func (c *rebuildJSTSModuleCapture) callFact(expr *sitter.Node, hint graph.BuiltinReceiverHint) []string {
	if expr == nil {
		return nil
	}
	fn := expr.ChildByFieldName("function")
	if fn == nil {
		return nil
	}
	if c.state == "oversize" {
		return []string{"oversize", "", "", ""}
	}
	var local, member string
	switch fn.Type() {
	case "identifier":
		if c.state == "script" {
			return nil
		}
		local = fn.Content(c.src)
	case "member_expression":
		obj, prop := fn.ChildByFieldName("object"), fn.ChildByFieldName("property")
		if obj == nil || prop == nil || prop.Type() != "property_identifier" {
			return nil
		}
		if obj.Type() == "super" {
			return []string{"super", "", "", ""}
		}
		if obj.Type() != "identifier" {
			return nil
		}
		local, member = obj.Content(c.src), prop.Content(c.src)
	default:
		return nil
	}
	imported, exists := c.imports[local]
	if !exists && member != "" {
		if hint.Form == "user" && hint.Name != "" {
			if c.topTypes == nil {
				c.topTypes = rebuildJSTSTopTypes(expr, c.src)
			}
			if c.topTypes[hint.Name] != 0 {
				return []string{"typed_member", "", hint.Name, ""}
			}
		}
		// A qualified annotation is receiver evidence, but does not name a local owner.
		if binding, ok := c.lexical.bindingAt(local, expr); ok && binding.decl != nil {
			if t := binding.decl.ChildByFieldName("type"); t != nil {
				if typ := t.NamedChild(0); typ != nil && typ.Type() == "nested_type_identifier" {
					return []string{"typed_member", "", "", ""}
				}
			}
		}
		if c.state == "script" {
			return nil
		}
		return []string{"ordinary", "", "", ""} // unrelated member path
	}
	if c.state == "unknown" || c.lexical.unsafe {
		if exists {
			return []string{"unknown", "", "", ""}
		}
		return []string{"local", "", "", ""} // preserve same-file picks only
	}
	binding, bound := c.lexical.bindingAt(local, expr)
	if !exists {
		if bound {
			return []string{"local", "", "", ""}
		}
		return []string{"unbound", "", "", ""}
	}
	if !bound || binding.known.Form != "import" || binding.known.Module != imported.module || binding.known.Name != imported.name {
		return []string{"shadow", "", "", ""}
	}
	if imported.typeOnly || imported.name == "*" && member == "" || c.lexical.nameWritten(local, expr) {
		return []string{"unknown", "", "", ""}
	}
	return []string{"import", imported.module, imported.name, member}
}

// A receiver hint carries a spelling, not a declaration identity. Veto
// every same-spelled identifier except the owner's name and explicit type
// references. Do not try to enumerate all forms that can bind a name.
func rebuildJSTSTopTypes(site *sitter.Node, src []byte) map[string]uintptr {
	root := site
	for root.Parent() != nil {
		root = root.Parent()
	}
	out := make(map[string]uintptr)
	for decl := range root.NamedChildren() {
		if decl.Type() == "export_statement" {
			decl = decl.ChildByFieldName("declaration")
		}
		if decl == nil {
			continue
		}
		switch decl.Type() {
		case "class_declaration", "abstract_class_declaration", "interface_declaration":
			if name := decl.ChildByFieldName("name"); name != nil {
				out[name.Content(src)] = name.Id()
			}
		}
	}
	walkNodes(root, func(n *sitter.Node) {
		switch n.Type() {
		case "identifier", "type_identifier", "property_identifier", "shorthand_property_identifier_pattern":
		default:
			return
		}
		spelling := n.Content(src)
		if owner := out[spelling]; owner == 0 || owner == n.Id() {
			return
		}
		parent := n.Parent()
		switch {
		case n.Type() == "type_identifier" && parent.Type() == "type_annotation":
		case n.Type() == "type_identifier" && parent.Type() == "generic_type" && n.Equal(parent.ChildByFieldName("name")):
		case parent.Type() == "extends_clause" && n.Equal(parent.ChildByFieldName("value")):
		default:
			delete(out, spelling)
		}
	})
	return out
}

func (c *rebuildJSTSModuleCapture) finish(file *graph.Node) {
	if c == nil {
		return
	}
	if file.Meta == nil {
		file.Meta = make(map[string]any)
	}
	file.Meta[graph.RebuildJSTSModuleMeta] = append([]string{c.state}, c.exports...)
}
