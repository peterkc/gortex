package languages

import sitter "github.com/zzet/gortex/internal/parser/tsitter"

// jsModuleReceivers recognizes module-level namespace imports and const
// require bindings. Refuse the whole binding if another occurrence could
// shadow, reassign, write through, or escape it. A direct receiver call is
// the only use this deliberately narrow proof allows.
func jsModuleReceivers(root *sitter.Node, src []byte, calls []jsDeferredCall) map[string]string {
	type binding struct {
		path   string
		offset uint32
	}
	bindings := map[string]binding{}
	for i := 0; i < int(root.NamedChildCount()); i++ {
		stmt := root.NamedChild(i)
		switch stmt.Type() {
		case "import_statement":
			clause := findChildByType(stmt, "import_clause")
			if clause == nil {
				continue
			}
			ns := findChildByType(clause, "namespace_import")
			if ns == nil {
				continue
			}
			id := findChildByType(ns, "identifier")
			path := stmt.ChildByFieldName("source")
			if id != nil && path != nil {
				if fragment := findChildByType(path, "string_fragment"); fragment != nil {
					bindings[id.Content(src)] = binding{fragment.Content(src), id.StartByte()}
				}
			}
		case "lexical_declaration":
			if stmt.Child(0).Type() != "const" {
				continue
			}
			for _, decl := range jsCollectChildren(stmt, "variable_declarator") {
				id, value := decl.ChildByFieldName("name"), decl.ChildByFieldName("value")
				if id == nil || id.Type() != "identifier" || value == nil || value.Type() != "call_expression" {
					continue
				}
				fn, args := value.ChildByFieldName("function"), value.ChildByFieldName("arguments")
				if fn == nil || fn.Type() != "identifier" || fn.Content(src) != "require" || args == nil || args.NamedChildCount() != 1 {
					continue
				}
				arg := args.NamedChild(0)
				if arg.Type() != "string" {
					continue
				}
				if fragment := findChildByType(arg, "string_fragment"); fragment != nil {
					bindings[id.Content(src)] = binding{fragment.Content(src), id.StartByte()}
				}
			}
		}
	}
	if len(bindings) == 0 {
		return nil
	}
	allowed := map[uint32]bool{}
	for _, c := range calls {
		if _, ok := bindings[c.receiver]; !ok || !c.isMember {
			continue
		}
		member := c.expr.ChildByFieldName("function")
		if obj := member.ChildByFieldName("object"); obj != nil && obj.Type() == "identifier" {
			allowed[obj.StartByte()] = true
		}
	}
	var check func(*sitter.Node)
	check = func(n *sitter.Node) {
		switch n.Type() {
		case "identifier", "shorthand_property_identifier", "shorthand_property_identifier_pattern":
			name := n.Content(src)
			if b, ok := bindings[name]; ok && n.StartByte() != b.offset && !allowed[n.StartByte()] {
				delete(bindings, name)
			}
		}
		for i := 0; i < int(n.NamedChildCount()); i++ {
			check(n.NamedChild(i))
		}
	}
	check(root)
	result := map[string]string{}
	for name, b := range bindings {
		result[name] = b.path
	}
	return result
}
