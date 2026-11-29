package languages

import (
	"strconv"

	"github.com/zzet/gortex/internal/graph"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// goLocalDecl describes the local declaration a read names, as found by
// goLocalDeclOf. kind is "param", "receiver", "result", "short_var", "var",
// "const", "range", "type_switch" or "select". line is the declaring
// identifier's 1-based line. ownerLine is the 1-based start line of the
// function declaration that owns it; it is 0 when a function literal owns
// it (a closure parameter or a closure-body local), which has no graph
// owner of its own. captured marks a read inside a function literal of a
// declaration made outside it.
type goLocalDecl struct {
	kind      string
	line      int
	ownerLine int
	captured  bool
}

// goLocalDeclOf finds the declaration local to an enclosing function that
// the identifier read ident names, if any: a receiver, parameter or named
// result of the function or of an enclosing function literal (closures see
// outer locals), or a variable or constant declared in an enclosing block,
// including the implicit blocks of if, for, switch and select statements.
// It follows Go's scope rules: a block-local name is in scope from the end
// of its declaring statement to the end of its block, so a read before the
// declaration, or in its own initializer, still names the outer
// declaration.
func goLocalDeclOf(ident *sitter.Node, src []byte) (goLocalDecl, bool) {
	var d goLocalDecl
	found := false
	if ident == nil || ident.Type() != "identifier" {
		return d, false
	}
	ident.WithScratch(func() { d, found = goLocalInScope(ident, ident.Content(src), src) })
	return d, found
}

func goLocalInScope(ident *sitter.Node, name string, src []byte) (goLocalDecl, bool) {
	at := ident.StartByte()
	var found *sitter.Node // the declaring identifier
	kind := ""
	inLiteral := false // the walk has left a function literal
	for scope := ident.Parent(); scope != nil; scope = scope.Parent() {
		switch scope.Type() {
		case "source_file":
			return goLocalDecl{}, false
		case "function_declaration", "method_declaration", "func_literal":
			if found == nil {
				if body := scope.ChildByFieldName("body"); body != nil && at >= body.StartByte() {
					found, kind = goSignatureDecl(scope, name, src)
				}
			}
			if found == nil {
				if scope.Type() == "func_literal" {
					inLiteral = true
					continue
				}
				return goLocalDecl{}, false
			}
			if scope.Type() == "func_literal" {
				return goLocalDecl{kind: kind, line: goLine(found), captured: inLiteral}, true
			}
			return goLocalDecl{kind: kind, line: goLine(found), ownerLine: goLine(scope), captured: inLiteral}, true
		}
		if found != nil {
			continue // walking up to the owning function
		}
		switch scope.Type() {
		case "for_statement":
			// Range variables are in scope in the loop body.
			for clause := range scope.NamedChildren() {
				if clause.Type() == "range_clause" && clause.EndByte() <= at && goDefines(clause) {
					if id := goListDecl(clause.ChildByFieldName("left"), name, src); id != nil {
						found, kind = id, "range"
					}
				}
			}
		case "type_switch_statement":
			// The alias of `switch v := x.(type)` is in scope in every clause.
			alias, value := scope.ChildByFieldName("alias"), scope.ChildByFieldName("value")
			if alias != nil && value != nil && at >= value.EndByte() {
				if id := goListDecl(alias, name, src); id != nil {
					found, kind = id, "type_switch"
				}
			}
		}
		if found != nil {
			continue
		}
		// Declarations among the scope's own statements that end before the
		// read: block statements, and the initializers of if, for and switch
		// statements and the receive of a select case. One block declares a
		// name once; a later `a, x := ...` in the same block only assigns x,
		// so the first declaration wins.
		for decl := range scope.NamedChildren() {
			if decl.StartByte() >= at {
				break
			}
			if decl.EndByte() > at {
				continue
			}
			if id, k := goStatementDecl(decl, name, src); id != nil {
				found, kind = id, k
				break
			}
		}
	}
	return goLocalDecl{}, false
}

func goLine(n *sitter.Node) int { return int(n.StartPoint().Row) + 1 }

// goStatementDecl returns the identifier in stmt that declares name as a
// local value, and the declaration kind.
func goStatementDecl(stmt *sitter.Node, name string, src []byte) (*sitter.Node, string) {
	switch stmt.Type() {
	case "short_var_declaration":
		return goListDecl(stmt.ChildByFieldName("left"), name, src), "short_var"
	case "receive_statement":
		if goDefines(stmt) {
			return goListDecl(stmt.ChildByFieldName("left"), name, src), "select"
		}
	case "var_declaration", "const_declaration":
		kind := "var"
		if stmt.Type() == "const_declaration" {
			kind = "const"
		}
		for spec := range stmt.NamedChildren() {
			switch spec.Type() {
			case "var_spec", "const_spec":
				if id := goFieldDecl(spec, "name", name, src); id != nil {
					return id, kind
				}
			case "var_spec_list":
				for inner := range spec.NamedChildren() {
					if inner.Type() == "var_spec" {
						if id := goFieldDecl(inner, "name", name, src); id != nil {
							return id, kind
						}
					}
				}
			}
		}
	case "labeled_statement":
		for inner := range stmt.NamedChildren() {
			if inner.Type() != "label_name" {
				return goStatementDecl(inner, name, src)
			}
		}
	}
	return nil, ""
}

// goSignatureDecl returns the identifier in fn's receiver, parameters or
// named results that declares name, and its kind.
func goSignatureDecl(fn *sitter.Node, name string, src []byte) (*sitter.Node, string) {
	for _, field := range []string{"receiver", "parameters", "result"} {
		list := fn.ChildByFieldName(field)
		if list == nil || list.Type() != "parameter_list" {
			continue
		}
		for param := range list.NamedChildren() {
			switch param.Type() {
			case "parameter_declaration", "variadic_parameter_declaration":
				if id := goFieldDecl(param, "name", name, src); id != nil {
					return id, map[string]string{"receiver": "receiver", "parameters": "param", "result": "result"}[field]
				}
			}
		}
	}
	return nil, ""
}

// goFieldDecl returns n's child in field that is an identifier spelled name.
func goFieldDecl(n *sitter.Node, field, name string, src []byte) *sitter.Node {
	for i := 0; i < int(n.ChildCount()); i++ {
		if n.FieldNameForChild(i) != field {
			continue
		}
		if c := n.Child(i); c != nil && c.Type() == "identifier" && c.Content(src) == name {
			return c
		}
	}
	return nil
}

// goListDecl returns the identifier name in the expression list.
func goListDecl(list *sitter.Node, name string, src []byte) *sitter.Node {
	if list == nil {
		return nil
	}
	for c := range list.NamedChildren() {
		if c.Type() == "identifier" && c.Content(src) == name {
			return c
		}
	}
	return nil
}

// goDefines reports whether a range clause or receive statement declares its
// left side with := rather than assigning it with =.
func goDefines(n *sitter.Node) bool {
	for i := 0; i < int(n.ChildCount()); i++ {
		if c := n.Child(i); c != nil && c.Type() == ":=" {
			return true
		}
	}
	return false
}

// goCallCallee returns the identifier a non-selector call invokes: f in f(x)
// and in f[T](x). It returns nil for other callees.
func goCallCallee(call *sitter.Node) *sitter.Node {
	if call == nil || call.Type() != "call_expression" {
		return nil
	}
	fn := call.ChildByFieldName("function")
	if fn != nil && fn.Type() == "index_expression" {
		fn = fn.ChildByFieldName("operand")
	}
	if fn == nil || fn.Type() != "identifier" {
		return nil
	}
	return fn
}

// goLocalBinder binds a read of a local to the node this extraction emits
// for its declaration: the parameter node `<owner>#param:<name>` or the
// dataflow local `<owner>#local:<name>@+<offset>`. It never invents an ID:
// when no node with the computed ID exists, the caller keeps the read's
// unresolved:: target.
type goLocalBinder struct {
	owners map[int]string      // function and method node IDs by start line
	nodes  map[string]struct{} // every node ID the extraction emitted
	// assigns holds, per owning function (by start byte), the plain
	// assignments to local names in its body, built on first use.
	assigns map[uint32]map[string][]goAssignment
}

// goAssignment is a plain assignment (`x = v`, `x += v`) to a local name:
// the byte where the statement ends, its 1-based line, and the declaration
// it assigns.
type goAssignment struct {
	end  uint32
	line int
	decl goLocalDecl
}

func newGoLocalBinder(filePath string, nodes []*graph.Node) *goLocalBinder {
	b := &goLocalBinder{
		owners:  map[int]string{},
		nodes:   make(map[string]struct{}, len(nodes)),
		assigns: map[uint32]map[string][]goAssignment{},
	}
	ambiguous := map[int]bool{}
	for _, n := range nodes {
		if n == nil {
			continue
		}
		b.nodes[n.ID] = struct{}{}
		if n.FilePath != filePath || (n.Kind != graph.KindFunction && n.Kind != graph.KindMethod) {
			continue
		}
		if _, dup := b.owners[n.StartLine]; dup {
			ambiguous[n.StartLine] = true
		}
		b.owners[n.StartLine] = n.ID
	}
	for line := range ambiguous {
		delete(b.owners, line)
	}
	return b
}

// bind returns the node ID for the binding of name that the read reaches:
// the dataflow node of the latest plain assignment to the declaration d
// that ends before the read, else the node of d itself. Without a node it
// returns "" and the reason ("closure_<kind>", "no_owner" or
// "no_node:<kind>").
func (b *goLocalBinder) bind(name string, d goLocalDecl, read *sitter.Node, src []byte) (id, missing string) {
	if d.ownerLine == 0 {
		return "", "closure_" + d.kind
	}
	owner := b.owners[d.ownerLine]
	if owner == "" {
		return "", "no_owner"
	}
	if line := b.reachingAssignment(owner, name, d, read, src); line > 0 {
		return owner + "#local:" + name + "@+" + strconv.Itoa(line-d.ownerLine+1), ""
	}
	switch d.kind {
	case "param", "receiver", "result":
		id = goParamNodeID(owner, name, 0)
	default:
		id = owner + "#local:" + name + "@+" + strconv.Itoa(d.line-d.ownerLine+1)
	}
	if _, ok := b.nodes[id]; !ok {
		return "", "no_node:" + d.kind
	}
	return id, ""
}

// reachingAssignment returns the line of the latest plain assignment to the
// declaration d of name that ends before read and has a dataflow node, or 0.
// Like the dataflow pass, "latest" is source order.
func (b *goLocalBinder) reachingAssignment(owner, name string, d goLocalDecl, read *sitter.Node, src []byte) int {
	if read == nil {
		return 0
	}
	at := read.StartByte()
	best := 0
	read.WithScratch(func() {
		fn := read.Parent()
		for fn != nil && !((fn.Type() == "function_declaration" || fn.Type() == "method_declaration") && goLine(fn) == d.ownerLine) {
			fn = fn.Parent()
		}
		if fn == nil {
			return
		}
		key := fn.StartByte()
		byName, ok := b.assigns[key]
		if !ok {
			byName = goAssignments(fn.ChildByFieldName("body"), src)
			b.assigns[key] = byName
		}
		var bestEnd uint32
		for _, a := range byName[name] {
			if a.end > at || a.end < bestEnd || a.decl.kind != d.kind || a.decl.line != d.line || a.decl.ownerLine != d.ownerLine {
				continue
			}
			if _, ok := b.nodes[owner+"#local:"+name+"@+"+strconv.Itoa(a.line-d.ownerLine+1)]; ok {
				best, bestEnd = a.line, a.end
			}
		}
	})
	return best
}

// goAssignments collects the plain assignments to identifiers in body,
// outside function literals (the dataflow pass emits no node inside them).
func goAssignments(body *sitter.Node, src []byte) map[string][]goAssignment {
	out := map[string][]goAssignment{}
	var walk func(n *sitter.Node)
	walk = func(n *sitter.Node) {
		if n == nil || n.Type() == "func_literal" {
			return
		}
		if n.Type() == "assignment_statement" {
			if left := n.ChildByFieldName("left"); left != nil {
				for id := range left.NamedChildren() {
					if id.Type() != "identifier" {
						continue
					}
					if d, ok := goLocalDeclOf(id, src); ok {
						name := id.Content(src)
						out[name] = append(out[name], goAssignment{end: n.EndByte(), line: goLine(n), decl: d})
					}
				}
			}
		}
		for c := range n.NamedChildren() {
			walk(c)
		}
	}
	walk(body)
	return out
}
