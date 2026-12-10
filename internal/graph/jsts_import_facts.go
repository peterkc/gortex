package graph

// RebuildJSTSModuleMeta is a flat, versioned list of ES module exports:
// state followed by (public name, source module, upstream/local name, declaration line) rows.
// An empty module denotes a local declaration. Public "*" denotes export *.
// Public "\x00import" records a direct module dependency for the existing
// conservative same-name value ambiguity check, not an exported binding.
const RebuildJSTSModuleMeta = "rebuild_jsts_module"

// RebuildJSTSCallMeta records a call-site binding verdict followed by the
// module, upstream binding and optional namespace member. A typed_member
// verdict uses the binding field for a proved local type name, if any.
// It is raw evidence, not a resolved link or an input to the native edit resolver.
const RebuildJSTSCallMeta = "rebuild_jsts_call"

// RebuildJSTSInstanceMethodMeta is true only for a proved non-static class method definition.
const RebuildJSTSInstanceMethodMeta = "rebuild_jsts_instance_method"
