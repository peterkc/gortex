package languages

import (
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/tsfacts"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

func dropDuplicateTSImplementationFacts(nodes []*graph.Node) {
	seen := make(map[string]*graph.Node)
	for _, n := range nodes {
		if n.Kind != graph.KindType && n.Kind != graph.KindInterface {
			continue
		}
		if prior := seen[n.ID]; prior != nil {
			delete(prior.Meta, tsfacts.ImplementsMethods)
			delete(n.Meta, tsfacts.ImplementsMethods)
		} else {
			seen[n.ID] = n
		}
	}
}

// Script declarations can merge with global types outside the index.
func tsImplementationModule(root *sitter.Node) bool {
	for i := 0; i < int(root.NamedChildCount()); i++ {
		switch root.NamedChild(i).Type() {
		case "import_statement", "export_statement":
			return true
		}
	}
	return false
}

func tsImplementationMethods(decl *sitter.Node, src []byte) map[string]any {
	if decl == nil || decl.HasError() || decl.ChildByFieldName("type_parameters") != nil {
		return nil
	}
	p := decl.Parent()
	if p == nil {
		return nil
	}
	if p.Type() == "export_statement" {
		p = p.Parent()
	}
	if p == nil || p.Type() != "program" {
		return nil
	}
	iface := decl.Type() == "interface_declaration"
	body := decl.ChildByFieldName("body")
	if body == nil || (!iface && decl.Type() != "class_declaration") {
		return nil
	}
	for i := 0; i < int(decl.NamedChildCount()); i++ {
		child := decl.NamedChild(i)
		switch child.Type() {
		case "comment", "type_identifier", "class_body", "interface_body", "object_type":
		case "class_heritage":
			// An explicit implements clause is not a base class.
			for j := 0; j < int(child.NamedChildCount()); j++ {
				switch child.NamedChild(j).Type() {
				case "comment", "implements_clause":
				default:
					return nil
				}
			}
		default:
			// Includes extends_type_clause and decorators.
			return nil
		}
	}
	methods := make(map[string]any)
	seen := make(map[string]bool)
	for i := 0; i < int(body.NamedChildCount()); i++ {
		member := body.NamedChild(i)
		if member.Type() == "comment" {
			continue
		}
		name := member.ChildByFieldName("name")
		if name == nil {
			return nil
		}
		if !iface && name.Type() == "private_property_identifier" {
			continue
		}
		// A computed or otherwise unproved name can conceal a collision.
		if name.Type() != "property_identifier" {
			return nil
		}
		key := name.Content(src)
		if seen[key] {
			return nil
		}
		seen[key] = true
		// Parameter properties are instance fields, including when they shadow
		// an ordinary method. Constructors themselves are not instance methods.
		if !iface && key == "constructor" {
			if params := member.ChildByFieldName("parameters"); params != nil {
				for j := 0; j < int(params.NamedChildCount()); j++ {
					arg := params.NamedChild(j)
					for k := 0; k < int(arg.ChildCount()); k++ {
						switch arg.Child(k).Type() {
						case "accessibility_modifier", "readonly", "override_modifier":
							return nil
						}
					}
				}
			}
			continue
		}
		if iface && member.Type() != "method_signature" {
			return nil
		}
		if !iface && member.Type() != "method_definition" {
			continue
		}
		sig := tsPrimitiveMethodSignature(member, src)
		if sig == "" {
			if iface {
				return nil
			}
			continue
		}
		methods[key] = sig
	}
	return methods
}

func tsPrimitiveMethodSignature(method *sitter.Node, src []byte) string {
	for i := 0; i < int(method.ChildCount()); i++ {
		child := method.Child(i)
		switch child.Type() {
		case "property_identifier", "formal_parameters", "type_annotation", "statement_block", "comment", "override_modifier":
		case "accessibility_modifier":
			if child.ChildCount() == 1 && child.Child(0).Type() == "public" {
				continue
			}
			return ""
		default:
			// Includes static, accessors, async, generators, optional members and
			// method type parameters. A matching name does not prove these shapes.
			return ""
		}
	}
	params := method.ChildByFieldName("parameters")
	ret := tsPrimitiveTypeTag(method.ChildByFieldName("return_type"), true)
	if params == nil || ret == 0 {
		return ""
	}
	tags := make([]byte, 0, params.NamedChildCount()+1)
	for i := 0; i < int(params.NamedChildCount()); i++ {
		param := params.NamedChild(i)
		if param.Type() == "comment" {
			continue
		}
		if param.Type() != "required_parameter" || param.ChildByFieldName("value") != nil {
			return ""
		}
		pattern := param.ChildByFieldName("pattern")
		if pattern == nil || pattern.Type() != "identifier" || pattern.Content(src) == "this" {
			return ""
		}
		tag := tsPrimitiveTypeTag(param.ChildByFieldName("type"), false)
		if tag == 0 {
			return ""
		}
		tags = append(tags, tag)
	}
	return string(append(tags, ret))
}

func tsPrimitiveTypeTag(annotation *sitter.Node, returnPosition bool) byte {
	if annotation == nil || annotation.Type() != "type_annotation" {
		return 0
	}
	for i := 0; i < int(annotation.NamedChildCount()); i++ {
		node := annotation.NamedChild(i)
		if node.Type() == "comment" {
			continue
		}
		if node.Type() != "predefined_type" || node.ChildCount() != 1 {
			return 0
		}
		switch node.Child(0).Type() {
		case "string":
			return 's'
		case "number":
			return 'n'
		case "boolean":
			return 'b'
		case "void":
			if returnPosition {
				return 'v'
			}
		}
		return 0
	}
	return 0
}
