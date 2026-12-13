"use strict";

const assert = require("node:assert/strict");
const { createHash } = require("node:crypto");
const fs = require("node:fs");
const path = require("node:path");
const { isDeepStrictEqual } = require("node:util");

const root = "/corpus";
const lib = "/compiler/lib";
const packages = new Map([
  [root + "/node_modules/@types/node", "22.20.1"],
  [root + "/node_modules/undici-types", "6.21.0"],
]);
const cutNames = ["native", "rebuild-selected", "rebuild-reopened"];
const inferred = "method-set-inference";
const countSource = { arm: "before", head: "H_before", producer: "Native settled replay", boundary: "inferring interfaces" };
const tsPair = (from, to) => from?.language === "typescript" && from.kind === "type" && from.flavor === "class" &&
  to?.language === "typescript" && to.kind === "interface";
const sha = (bytes) => createHash("sha256").update(bytes).digest("hex");
const read = (file) => JSON.parse(fs.readFileSync(file, "utf8"));
const key = (from, to) => JSON.stringify([from, to]);
const cmp = (a, b) => a < b ? -1 : a > b ? 1 : 0;
const under = (file, parent) => file.startsWith(parent + "/");
const tsFile = (file) => /\.(ts|tsx|mts|cts)$/.test(file);

function write(file, value) {
  fs.writeFileSync(file, JSON.stringify(value, null, 2) + "\n", { flag: "wx", mode: 0o600 });
}

function checkedFiles(directory, expected) {
  assert(path.isAbsolute(directory), "input directory must be absolute");
  const files = new Map();
  function visit(dir, prefix) {
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
      const file = prefix + entry.name;
      const disk = path.join(dir, entry.name);
      if (entry.isDirectory()) {
        visit(disk, file + "/");
      } else {
        assert(entry.isFile() && Object.hasOwn(expected, file), `unexpected file: ${file}`);
        const bytes = fs.readFileSync(disk);
        assert.equal(sha(bytes), expected[file], `digest mismatch: ${file}`);
        files.set(file, bytes);
      }
    }
  }
  visit(directory, "");
  assert.equal(files.size, Object.keys(expected).length, "incomplete file set");
  return files;
}

function declarationInventory(program, deps) {
  const inventory = [];
  for (const source of program.getSourceFiles()) {
    if (!/(^|\/)(@types\/node|undici-types)\//.test(source.fileName)) continue;
    const owner = [...packages].find(([dir]) => under(source.fileName, dir));
    assert(owner && deps.has(source.fileName), `unbound type package file: ${source.fileName}`);
    inventory.push({ file: source.fileName, version: owner[1], sha256: sha(deps.get(source.fileName)) });
  }
  return inventory.sort((a, b) => cmp(a.file, b.file));
}

function compilerProblems(identity, fixture) {
  const problems = [];
  if (identity.declaration_diagnostic_count || identity.program_diagnostics.length) {
    problems.push("compiler program or bound declaration diagnostics");
  }
  if (!fixture && [...packages.keys()].some((dir) => !identity.declaration_files.some((f) => under(f.file, dir)))) {
    problems.push("missing bound declaration package in the program");
  }
  return problems;
}

function compiler(typescriptRoot, corpus, deps) {
  assert(path.isAbsolute(typescriptRoot), "TypeScript root must be absolute");
  const pin = fs.readFileSync(path.join(__dirname, "ts-toolchain.json"));
  assert.equal(sha(pin), "4c2272fb9ff7ca19a791cb9126108ee070d7ba1a221a68f6d25006ca52f59813");
  const roster = JSON.parse(pin).compiler_and_lib_sha256;
  const compilerJS = path.join(typescriptRoot, "lib/typescript.js");
  assert.equal(sha(fs.readFileSync(compilerJS)), roster["package/lib/typescript.js"]);
  const ts = require(compilerJS);
  assert.equal(ts.version, "6.0.3");
  assert.equal(process.version, "v26.13.1");

  const files = new Map();
  const dirs = new Map();
  function add(file, bytes) {
    assert(!files.has(file) && path.posix.normalize(file) === file, `invalid virtual path: ${file}`);
    const text = bytes.toString("utf8");
    files.set(file, tsFile(file) ? text : text.replace(/^\uFEFF/, ""));
    let child = file;
    for (let dir = path.posix.dirname(child); dir !== child; dir = path.posix.dirname(child)) {
      const entries = dirs.get(dir) ?? { files: new Set(), directories: new Set() };
      (child === file ? entries.files : entries.directories).add(path.posix.basename(child));
      dirs.set(dir, entries);
      child = dir;
    }
  }
  for (const [file, bytes] of corpus) add(root + "/" + file, bytes);
  for (const [file, bytes] of deps) add(file, bytes);
  const toolFiles = { "typescript.js": roster["package/lib/typescript.js"] };
  for (const [file, digest] of Object.entries(roster)) {
    if (!/^package\/lib\/lib[^/]*\.d\.ts$/.test(file)) continue;
    const name = path.posix.basename(file);
    const bytes = fs.readFileSync(path.join(typescriptRoot, "lib", name));
    assert.equal(sha(bytes), digest, name);
    toolFiles[name] = digest;
    add(lib + "/" + name, bytes);
  }
  const normalize = (file) => path.posix.resolve(root, file);
  function entries(dir) {
    const item = dirs.get(normalize(dir));
    return { files: [...(item?.files ?? [])].sort(), directories: [...(item?.directories ?? [])].sort() };
  }
  const system = {
    useCaseSensitiveFileNames: true,
    fileExists: (file) => files.has(normalize(file)),
    readFile: (file) => files.get(normalize(file)),
    directoryExists: (dir) => dirs.has(normalize(dir)),
    getDirectories: (dir) => entries(dir).directories,
    getCurrentDirectory: () => root,
    realpath: normalize,
    readDirectory: (dir, exts, excludes, includes, depth) => ts.matchFiles(
      dir, exts, excludes, includes, true, root, depth, entries, normalize),
    onUnRecoverableConfigFileDiagnostic: (diag) => assert.fail(`configuration diagnostic TS${diag.code}`),
  };
  const config = ts.getParsedCommandLineOfConfigFile(root + "/tsconfig.json", {}, system);
  assert(config && config.errors.length === 0, `configuration diagnostics: ${config?.errors.map((d) => d.code)}`);
  assert(!config.projectReferences?.length && !config.options.plugins?.length, "unexpected references or plugins");
  const roots = [...new Set([...config.fileNames, ...[...corpus.keys()].filter(tsFile).map((f) => root + "/" + f)])].sort();
  function create(options) {
    return ts.createProgram({ rootNames: roots, options, host: {
      ...system,
      useCaseSensitiveFileNames: () => true,
      getCanonicalFileName: (file) => file,
      getNewLine: () => "\n",
      getDefaultLibLocation: () => lib,
      getDefaultLibFileName: (opts) => lib + "/" + ts.getDefaultLibFileName(opts),
      getSourceFile: (file, settings) => {
        const text = system.readFile(file);
        return text === undefined ? undefined : ts.createSourceFile(file, text, settings, true);
      },
      writeFile: () => assert.fail("compiler host is read-only"),
    } });
  }
  const program = create(config.options);
  const strict = create({ ...config.options, skipLibCheck: false });
  const inventory = declarationInventory(program, deps);
  const declarations = [];
  for (const file of strict.getSourceFiles()) {
    if (![...packages.keys()].some((dir) => under(file.fileName, dir))) continue;
    declarations.push(...strict.getSyntacticDiagnostics(file), ...strict.getSemanticDiagnostics(file));
  }
  assert.deepEqual(strict.getSourceFiles().map((f) => f.fileName), program.getSourceFiles().map((f) => f.fileName));
  const programErrors = [...program.getOptionsDiagnostics(), ...program.getGlobalDiagnostics()];
  return { ts, program, identity: {
    compiler: ts.version, node: process.version, oracle_sha256: sha(fs.readFileSync(__filename)),
    node_sha256: sha(fs.readFileSync(process.execPath)), compiler_files: toolFiles,
    config: config.options, roots, config_roots_sha256: sha(JSON.stringify([config.options, roots])),
    declaration_files: inventory, declaration_diagnostic_count: declarations.length,
    declaration_diagnostics: declarations.map(diagSite), program_diagnostics: programErrors.map(diagSite),
  } };
}

function site(node) {
  const file = node.getSourceFile();
  return { file: file.fileName, start: node.getStart(file), end: node.end };
}

function diagSite(diagnostic) {
  return { code: diagnostic.code, file: diagnostic.file?.fileName, start: diagnostic.start, length: diagnostic.length };
}

function indexDeclarations(ts, program, decls) {
  const checker = program.getTypeChecker();
  const byID = new Map();
  const lookup = new Map(decls.map((d) => [JSON.stringify([d.file, d.name_start]), d]));
  for (const sf of program.getSourceFiles()) {
    if (!under(sf.fileName, root)) continue;
    function visit(node) {
      if ((ts.isClassDeclaration(node) || ts.isInterfaceDeclaration(node)) && node.name) {
        const file = sf.fileName.slice(root.length + 1);
        const offset = Buffer.byteLength(sf.text.slice(0, node.name.getStart(sf)), "utf8");
        const d = lookup.get(JSON.stringify([file, offset]));
        if (d) {
          const name = node.name.getText(sf);
          const kind = ts.isInterfaceDeclaration(node) ? "interface" : "class";
          assert.equal(name, d.name);
          assert.equal(kind, d.kind === "interface_declaration" ? "interface" : "class");
          const id = file + "::" + name;
          const entries = byID.get(id) ?? [];
          entries.push({ node, kind, source: d, symbol: checker.getSymbolAtLocation(node.name) });
          byID.set(id, entries);
        }
      }
      ts.forEachChild(node, visit);
    }
    visit(sf);
  }
  function resolve(endpoint, kind) {
    if (!endpoint || endpoint.language !== "typescript" || endpoint.kind !== (kind === "class" ? "type" : kind)) return [];
    const id = endpoint.file + "::" + endpoint.name;
    if (endpoint.repo !== "" || endpoint.id !== id) return [];
    const rows = (byID.get(id) ?? []).filter((r) => r.kind === kind);
    const expected = decls.filter((d) => d.file === endpoint.file && d.name === endpoint.name &&
      (d.kind === "interface_declaration") === (kind === "interface"));
    if (rows.length !== expected.length || !rows.some((r) => r.source.line === endpoint.line && r.source.end_line === endpoint.end_line)) return [];
    return rows;
  }
  return { resolve, byID };
}

function makeScorer(ts, program, declarations, inventory = []) {
  const checker = program.getTypeChecker();
  const boundPackages = new Map(inventory.map((row) => [row.file, row]));
  const isBound = (file) => under(file, lib) || boundPackages.has(file);
  const diagnostics = new Map();
  function fileDiagnostics(file) {
    if (!diagnostics.has(file)) {
      diagnostics.set(file, [...program.getSyntacticDiagnostics(file),
        ...program.getSemanticDiagnostics(file)].filter((d) => d.category === ts.DiagnosticCategory.Error));
    }
    return diagnostics.get(file);
  }
  function support() {
    const locations = new Map();
    const blockers = new Set();
    const diagnosticSites = new Map();
    const activeDeclarations = new Set();
    const activeStaticDeclarations = new Set();
    const seenTypes = new Set();
    const seenArguments = new Set();
    const seenMappers = new Set();
    const seenSymbols = new Set();
    const boundFiles = new Map();
    function inspect(node, whole = false) {
      if (!node) return;
      const file = node.getSourceFile();
      const { start, end } = site(node);
      const own = node.body && !whole && !ts.isTypeLiteralNode(node) ? node.body.getStart(file) : end;
      const item = { file: file.fileName, start, end: own };
      locations.set(JSON.stringify(item), item);
      const bound = boundPackages.get(file.fileName);
      if (bound) boundFiles.set(bound.file, bound);
      if (isBound(file.fileName)) return;
      for (const d of fileDiagnostics(file)) {
        if (d.start < own && start < d.start + Math.max(1, d.length ?? 0)) {
          diagnosticSites.set(JSON.stringify(diagSite(d)), diagSite(d));
        }
      }
    }
    function header(declaration) {
      inspect(declaration.name ?? declaration);
      for (const h of declaration.heritageClauses ?? []) inspect(h);
      for (const p of declaration.typeParameters ?? []) inspect(p);
    }
    function symbol(s) {
      if (!s || seenSymbols.has(s)) return;
      seenSymbols.add(s);
      for (const d of s.declarations ?? []) {
        if (ts.isClassDeclaration(d) || ts.isInterfaceDeclaration(d)) header(d);
        else inspect(d, !d.type && !d.typeParameters);
      }
    }
    function signature(s) {
      inspect(s.declaration, !s.declaration?.type);
      for (const p of s.parameters) property(p);
      for (const p of s.typeParameters ?? []) type(p);
      type(checker.getReturnTypeOfSignature(s));
      const predicate = checker.getTypePredicateOfSignature(s);
      if (predicate?.type) type(predicate.type);
    }
    // TypeScript-internal fields. The compiler digest check pins the only
    // typescript.js layout this reader supports.
    function mapperTargets(mapper) {
      if (!mapper) { blockers.add("mapper-kind:missing"); return; }
      if (seenMappers.has(mapper)) return;
      seenMappers.add(mapper);
      switch (mapper.kind) {
        case 0: // Simple
          type(mapper.target);
          break;
        case 1: // Array
          if (mapper.targets) for (const target of mapper.targets) type(target);
          else blockers.add("any-or-recovery"); // The compiler uses any for erased targets.
          break;
        case 2: // Deferred
          for (const target of mapper.targets) type(target());
          break;
        case 3: // Function has no enumerable domain or targets.
          blockers.add("mapper-kind:3-unobservable");
          break;
        case 4: // Composite
        case 5: // Merged
          mapperTargets(mapper.mapper1);
          mapperTargets(mapper.mapper2);
          break;
        default:
          blockers.add(`mapper-kind:${String(mapper.kind)}`);
      }
    }
    function typeDeclaration(t) {
      const owner = t.target?.getSymbol() ?? t.getSymbol();
      const sites = owner?.declarations?.length ? owner.declarations : t.aliasSymbol?.declarations;
      const declaration = sites?.[0] ?? t.root?.node;
      const bound = declaration && (sites?.length ? sites : [declaration]).every((d) => isBound(d.getSourceFile().fileName));
      return { owner, declaration, bound };
    }
    function property(p) {
      symbol(p);
      type(checker.getTypeOfSymbol(p));
    }
    function typeArguments(t, info) {
      if (seenArguments.has(t)) return;
      seenArguments.add(t);
      for (const arg of t.aliasTypeArguments ?? []) type(arg);
      if (t.flags & ts.TypeFlags.Object && t.objectFlags & ts.ObjectFlags.Reference) {
        for (const arg of checker.getTypeArguments(t)) type(arg);
      } else if (!(t.flags & ts.TypeFlags.TypeParameter) &&
        (t.mapper || t.objectFlags & ts.ObjectFlags.Instantiated || t.flags & ts.TypeFlags.Conditional) &&
        (info ?? typeDeclaration(t)).bound) {
        mapperTargets(t.mapper);
      }
    }
    function type(t) {
      if (!t) { blockers.add("missing-type"); return; }
      if (seenTypes.has(t)) return;
      if (t.flags & ts.TypeFlags.Any) { blockers.add("any-or-recovery"); return; }
      const info = typeDeclaration(t);
      const { owner, declaration } = info;
      // The checker can clone recursive generics. A class declaration also
      // names two distinct shapes: the instance and its static side.
      const active = owner?.flags & ts.SymbolFlags.Class && t.objectFlags & ts.ObjectFlags.Anonymous
        ? activeStaticDeclarations : activeDeclarations;
      if (declaration && active.has(declaration)) {
        typeArguments(t, info);
        return;
      }
      seenTypes.add(t);
      if (declaration) active.add(declaration);
      try {
        walkType(t, info);
      } finally {
        if (declaration) active.delete(declaration);
      }
    }
    function walkType(t, info) {
      symbol(t.aliasSymbol);
      symbol(info.owner);
      typeArguments(t, info);
      if (t.isUnionOrIntersection()) { for (const sub of t.types) type(sub); }
      if (info.bound) return;
      if (t.flags & ts.TypeFlags.TypeParameter) {
        const constraint = checker.getBaseConstraintOfType(t);
        if (constraint) type(constraint);
      }
      if (t.flags & ts.TypeFlags.IndexedAccess) { type(t.objectType); type(t.indexType); }
      if (t.flags & ts.TypeFlags.Index) type(t.type);
      if (t.flags & ts.TypeFlags.Conditional) { type(t.checkType); type(t.extendsType); }
      if (t.flags & ts.TypeFlags.Substitution) { type(t.baseType); type(t.constraint); }
      if (t.flags & ts.TypeFlags.TemplateLiteral) { for (const part of t.types) type(part); }
      if (!(t.flags & ts.TypeFlags.Object)) return;
      for (const p of checker.getPropertiesOfType(t)) property(p);
      for (const s of t.getCallSignatures()) signature(s);
      for (const s of t.getConstructSignatures()) signature(s);
      for (const i of checker.getIndexInfosOfType(t)) { inspect(i.declaration); type(i.keyType); type(i.type); }
    }
    function bases(t, seen = new Set()) {
      if (seen.has(t)) return;
      seen.add(t);
      typeArguments(t);
      for (const s of t.getSymbol()?.declarations ?? []) header(s);
      for (const p of t.typeParameters ?? []) type(p);
      for (const b of t.getBaseTypes() ?? []) bases(b, seen);
    }
    function evidence() {
      return { locations: [...locations.values()].sort((a, b) => cmp(a.file, b.file) || a.start - b.start || a.end - b.end),
        diagnostics: [...diagnosticSites.values()].sort((a, b) => cmp(a.file, b.file) || a.start - b.start || a.code - b.code),
        blockers: [...blockers].sort(), boundFiles: [...boundFiles.values()].sort((a, b) => cmp(a.file, b.file)) };
    }
    return { bases, property, signature, type, evidence };
  }
  const determinate = (e) => e.blockers.length === 0 && e.diagnostics.length === 0;
  function comparison(from, to) {
    const left = checker.getDeclaredTypeOfSymbol(from);
    const right = checker.getDeclaredTypeOfSymbol(to);
    const owner = support(), iface = support();
    owner.bases(left);
    iface.bases(right);
    for (const p of checker.getPropertiesOfType(right)) {
      const actual = checker.getPropertyOfType(left, p.name);
      if (actual) { iface.property(p); owner.property(actual); }
      else if (!(p.flags & ts.SymbolFlags.Optional)) iface.property(p);
    }
    if (right.getCallSignatures().length || right.getConstructSignatures().length || checker.getIndexInfosOfType(right).length) {
      owner.type(left);
      iface.type(right);
    }
    const evidence = { owner: owner.evidence(), interface: iface.evidence() };
    if (Object.values(evidence).some((e) => e.blockers.some((b) => b.startsWith("mapper-kind:")))) {
      return { verdict: "undecidable", evidence };
    }
    const assignable = checker.isTypeAssignableTo(left, right);
    if (Object.values(evidence).every(determinate)) return { verdict: assignable ? "correct" : "wrong", evidence };
    if (!assignable) {
      // A mismatch of the effective zero-argument method returns can prove
      // rejection without trusting errors elsewhere on either endpoint.
      for (const prop of checker.getPropertiesOfType(right)) {
        const actual = checker.getPropertyOfType(left, prop.name);
        if (!actual || !(prop.flags & ts.SymbolFlags.Method) || !(actual.flags & ts.SymbolFlags.Method)) continue;
        const [a, b] = [actual, prop].map((p) => checker.getTypeOfSymbol(p).getCallSignatures());
        if ([a, b].some((ss) => ss.length !== 1 || ss[0].parameters.length !== 0 || ss[0].typeParameters?.length || !ss[0].declaration?.type)) continue;
        const [ar, br] = [a[0], b[0]].map((s) => checker.getReturnTypeOfSignature(s));
        if (br.flags & ts.TypeFlags.Void || checker.isTypeAssignableTo(ar, br)) continue;
        const witness = support();
        witness.signature(a[0]);
        witness.signature(b[0]);
        const inspected = witness.evidence();
        if (determinate(inspected)) return { verdict: "wrong", evidence, witness: { member: prop.name, ...inspected } };
      }
    }
    return { verdict: "undecidable", evidence };
  }
  function score(from, to) {
    const owners = declarations.resolve(from, "class");
    const interfaces = declarations.resolve(to, "interface");
    const combinations = [];
    for (const l of new Set(owners.map((a) => a.symbol))) {
      for (const r of new Set(interfaces.map((a) => a.symbol))) {
        if (!l || !r) continue;
        combinations.push({ from: l.declarations?.map(site), to: r.declarations?.map(site), ...comparison(l, r) });
      }
    }
    const labels = new Set(combinations.map((item) => item.verdict));
    const verdict = owners.some((a) => !a.symbol) || interfaces.some((a) => !a.symbol) || labels.size !== 1
      ? "undecidable" : combinations[0].verdict;
    return { verdict, from, to, combinations, ownerSites: owners.map((d) => d.source), interfaceSites: interfaces.map((d) => d.source) };
  }
  function heritage(from, to, row) {
    const matches = [];
    const targets = new Set(declarations.resolve(to, "interface").map((d) => d.symbol));
    for (const source of declarations.resolve(from, "class")) {
      for (const clause of source.node.heritageClauses ?? []) {
        const sf = clause.getSourceFile();
        if (clause.token !== ts.SyntaxKind.ImplementsKeyword || row.file_path !== from.file || sf.getLineAndCharacterOfPosition(clause.getStart(sf)).line + 1 !== row.line) continue;
        for (const type of clause.types) {
          let symbol = checker.getSymbolAtLocation(type.expression);
          if (symbol && symbol.flags & ts.SymbolFlags.Alias) symbol = checker.getAliasedSymbol(symbol);
          if ((to && targets.has(symbol) && symbol) || (!to && row.to.startsWith("unresolved::") &&
            (type.expression.getText(sf) === row.to.slice("unresolved::".length) ||
             ts.isPropertyAccessExpression(type.expression) && type.expression.name.text === row.to.slice("unresolved::".length)))) matches.push(site(type));
        }
      }
    }
    return matches;
  }
  function nodeSignal(id, member) {
    const row = declarations.byID.get(id)?.find((d) => d.symbol);
    if (!row) return [];
    const owner = checker.getDeclaredTypeOfSymbol(row.symbol);
    const p = checker.getPropertyOfType(owner, member);
    if (!p) return [];
    const proof = support();
    proof.property(p);
    const supported = proof.evidence();
    const signal = [];
    function visit(node) {
      if (ts.isInterfaceDeclaration(node) && node.name.text === "AbortSignal") signal.push(site(node));
      ts.forEachChild(node, visit);
    }
    for (const file of program.getSourceFiles()) {
      if (under(file.fileName, root + "/node_modules/@types/node")) visit(file);
    }
    const signalSites = signal.filter((s) => supported.locations.some((x) => x.file === s.file && s.start <= x.start && x.end <= s.end));
    return determinate(supported) ? signalSites : [];
  }
  return { score, heritage, nodeSignal };
}

function pairCandidates(inputs, usable) {
  const existing = new Set(inputs.existing_implements.rows.filter((r) => r.meta?.via !== inferred).map((r) => key(r.from, r.to)));
  const candidates = new Map();
  for (const [from, methods] of Object.entries(inputs.member_methods ?? {})) {
    const owner = inputs.owners[from];
    if (!owner) continue;
    const names = new Set(methods.map((m) => m.Name));
    for (const [to, required] of Object.entries(inputs.interface_methods)) {
      const target = inputs.owners[to];
      if (!target || from === to || owner.repo !== target.repo || !required.length || !required.every((n) => names.has(n))) continue;
      const id = key(from, to);
      if (usable(owner, target)) candidates.set(id, { from: owner, to: target, required, suppressed: existing.has(id) });
    }
  }
  return candidates;
}

function sourceCandidates(declarations, inputs) {
  const suppressed = new Set(inputs.existing_implements.rows.filter((r) => r.meta?.via !== inferred).map((r) => key(r.from, r.to)));
  const out = [];
  const interfaces = declarations.filter((d) => d.kind === "interface_declaration" && d.methods.length > 0);
  for (const cls of declarations.filter((d) => d.kind !== "interface_declaration")) {
    const from = cls.file + "::" + cls.name;
    const names = new Set(cls.methods);
    for (const iface of interfaces) {
      const to = iface.file + "::" + iface.name;
      if (from !== to && iface.methods.every((n) => names.has(n)) && !suppressed.has(key(from, to))) {
        out.push({ pair: key(from, to), owner_start: cls.start, interface_start: iface.start });
      }
    }
  }
  return out;
}

function parseProof(capture, candidates) {
  const nodes = new Map();
  const offers = new Map();
  const proof = (map, id) => [...(map.get(id) ?? [])].sort();
  function mark(map, id, state) {
    if (!map.has(id)) map.set(id, new Set());
    map.get(id).add(state);
  }
  const siteKey = (edge) => JSON.stringify([edge.kind, edge.from, edge.file_path, edge.line]);
  for (const receipt of capture.rebuild_parse_offers) {
    const state = (file) => file !== receipt.file ? "mismatched" :
      ["typescript", "javascript", "go"].includes(receipt.language) ? "supported" : "deferred";
    for (const n of receipt.nodes ?? []) mark(nodes, n.id, state(n.file));
    for (const e of receipt.edges ?? []) mark(offers, siteKey(e), state(e.file_path));
  }
  const supported = (p) => p.length === 1 && p[0] === "supported";
  const deferred = (p) => p.length === 1 && p[0] === "deferred";
  const inputs = capture.rebuild_selected_inputs;
  const fileGraphTargets = new Map();
  for (const row of capture.rebuild_file_graph_inputs.membership) mark(fileGraphTargets, siteKey(row), row.to);
  return [...candidates].sort(([a], [b]) => cmp(a, b)).map(([id, candidate]) => {
    const settled = inputs.membership.filter((e) => e.to === candidate.from.id);
    const required = candidate.required.map((name) => ({ name, members: (inputs.member_methods[candidate.from.id] ?? [])
      .filter((m) => m.Name === name).map((m) => ({ id: m.MethodID, node: proof(nodes, m.MethodID),
        memberships: settled.filter((e) => e.from === m.MethodID).map((e) => ({
          file: e.file_path, line: e.line, proof: proof(offers, siteKey(e)),
          file_graph_targets: proof(fileGraphTargets, siteKey(e)),
        })),
      })),
    }));
    const suppressors = inputs.existing_implements.rows.filter((r) => r.meta?.via !== inferred && key(r.from, r.to) === id)
      .map((r) => ({ file: r.file_path, line: r.line, proof: proof(offers, siteKey(r)) }));
    const owner = proof(nodes, candidate.from.id);
    const target = proof(nodes, candidate.to.id);
    const status = suppressors.some((r) => supported(r.proof)) ? "suppressed" :
      deferred(owner) || deferred(target) ? "deferred" :
      supported(owner) && supported(target) && !suppressors.length && required.every(({ members }) =>
        members.some((m) => supported(m.node) && m.memberships.some((e) => supported(e.proof)))) ? "admitted" : "refused";
    return { pair: id, owner, target, suppressors, required, status };
  });
}

function settledPairFacts(inputs, id) {
  const [from, to] = JSON.parse(id);
  const owner = inputs.owners[from] ?? null;
  const target = inputs.owners[to] ?? null;
  const method_names = [...new Set((inputs.member_methods?.[from] ?? []).map((m) => m.Name))].sort();
  return { owner, target, method_names, required: inputs.interface_methods[to] ?? [],
    suppressors: inputs.existing_implements.rows.filter((e) => e.meta?.via !== inferred && e.from === from && e.to === to) };
}

function nativeExclusion(facts, rebuild) {
  if (facts.suppressors.length) return "native-exact-pair-suppressor";
  if (!facts.owner || !facts.target) return "native-endpoint-not-in-settled-replay";
  if (!facts.required.length || !facts.required.every((name) => rebuild.required.includes(name))) {
    return "native-interface-requirements-differ";
  }
  if (facts.required.some((name) => !facts.method_names.includes(name))) return "native-missing-required-method";
  return "unexplained";
}

function rebuildCandidateDelta(capture, nativeSet, reconstruction) {
  const admitted = new Set(reconstruction.filter((row) => row.status === "admitted").map((row) => row.pair));
  const byID = new Map(reconstruction.map((row) => [row.pair, row]));
  return [...new Set([...nativeSet, ...admitted])].sort().filter((id) => nativeSet.has(id) !== admitted.has(id)).map((id) => {
    const native = settledPairFacts(capture.native_inputs, id);
    const rebuild = settledPairFacts(capture.rebuild_selected_inputs, id);
    const proof = byID.get(id) ?? null;
    const reason = admitted.has(id) ? nativeExclusion(native, rebuild) :
      proof ? `rebuild-reconstructed-${proof.status}` : "rebuild-name-match-not-reconstructed";
    return { pair: id, reason, native, rebuild, reconstruction: proof };
  });
}

function nativeReplayDelta(nativeIDs, emittedIDs) {
  const candidates = new Set(nativeIDs);
  const emitted = new Set(emittedIDs);
  return { candidate_only: [...candidates].filter((id) => !emitted.has(id)).sort(),
    emitted_only: [...emitted].filter((id) => !candidates.has(id)).sort() };
}

function uncountedTSCandidates(inputs) {
  const pairs = pairCandidates(inputs, (from, to) => (from.language === "typescript" || to.language === "typescript" ||
    tsFile(from.file) || tsFile(to.file)) && !tsPair(from, to));
  return [...pairs].sort(([a], [b]) => cmp(a, b)).map(([pair, row]) => ({ pair, ...row }));
}

function nativeCandidateIDs(native) {
  return [...native].filter(([, row]) => !row.suppressed).map(([id]) => id).sort();
}

function outsideNativePairs(arm, cut, ids, nativeSet, delta) {
  if (arm !== "before" || cut === "native") return [];
  const reasons = new Map(delta.filter((row) => row.reconstruction?.status === "admitted")
    .map((row) => [row.pair, row.reason]));
  return [...ids].sort().filter((id) => !nativeSet.has(id))
    .map((id) => ({ pair: id, reason: reasons.get(id) ?? "unexplained" }));
}

function controls(fixture) {
  const editor = fixture ? "owner.ts::Editor" : "packages/tui/src/components/editor.ts::Editor";
  const input = fixture ? "owner.ts::Input" : "packages/tui/src/components/input.ts::Input";
  const target = fixture ? "target.ts::Target" : "packages/coding-agent/src/modes/interactive/components/modal-back.ts::BackGuardInput";
  const component = fixture ? "target.ts::Component" : "packages/tui/src/tui.ts::Component";
  return [[editor, target, "absent"], [input, target, "inferred"], [editor, component, "explicit-resolved"]];
}

function scoreCapture(capture, declarations, scorer, arm, fixture) {
  const problems = [];
  const ledger = new Map();
  function score(from, to) {
    const id = key(from.id, to.id);
    if (!ledger.has(id)) ledger.set(id, scorer.score(from, to));
    return ledger.get(id).verdict;
  }
  const usable = (from, to) => declarations.resolve(from, "class").length > 0 && declarations.resolve(to, "interface").length > 0;
  assert.equal(capture.native_inputs.boundary, "native-pre-inference");
  const native = pairCandidates(capture.native_inputs, tsPair);
  const rebuild = pairCandidates(capture.rebuild_selected_inputs, tsPair);
  if (arm === "before") {
    for (const item of native.values()) if (!item.suppressed) score(item.from, item.to);
  }
  const historical = sourceCandidates(capture.declarations, capture.native_inputs);
  const uniqueHistorical = [...new Set(historical.map((x) => x.pair))].sort();
  const nativeIDs = nativeCandidateIDs(native);
  const sourceSet = new Set(uniqueHistorical);
  const nativeSet = new Set(nativeIDs);
  const rebuildProof = parseProof(capture, rebuild);
  const rebuildDelta = rebuildCandidateDelta(capture, nativeSet, rebuildProof);
  const cuts = capture.cuts.map((cut) => {
    const { rows, endpoints } = cut.implements;
    const admitted = new Map(cut.files.map((f) => [f.path, f]));
    const pairs = new Map();
    const origins = new Map();
    const anomalies = [];
    const explicit = [];
    for (const row of rows) {
      const from = endpoints[row.from], to = endpoints[row.to];
      const id = key(row.from, row.to);
      const tsInvolved = /\.(ts|tsx|mts|cts)$/.test(row.file_path) || from?.language === "typescript" || to?.language === "typescript";
      let origin = "unexplained";
      if (row.meta?.via === inferred) {
        origin = "inferred";
        if (from && to && tsPair(from, to)) pairs.set(id, usable(from, to) ? score(from, to) : "undecidable");
        if (tsInvolved && !(from && to && tsPair(from, to) && usable(from, to) && from.repo === to.repo &&
          admitted.has(from.file) && admitted.has(to.file) && admitted.has(row.file_path))) anomalies.push({ row, reason: "unexplained inferred TS endpoint or scope" });
      } else {
        const sites = tsInvolved ? scorer.heritage(from, to, row) : [];
        if (sites.length > 0) {
          origin = to ? "explicit-resolved" : "explicit-unresolved";
          explicit.push({ row, sites, origin });
        } else if (tsInvolved) anomalies.push({ row, reason: "no verified heritage or inference producer" });
        else anomalies.push({ row, reason: "not in TS scope" });
      }
      const set = origins.get(id) ?? [];
      set.push(origin);
      origins.set(id, set);
    }
    const counts = { total: pairs.size, correct: 0, wrong: 0, undecidable: 0 };
    for (const verdict of pairs.values()) counts[verdict]++;
    assert.equal(counts.total, counts.correct + counts.wrong + counts.undecidable);
    if (counts.undecidable || anomalies.some((a) => a.reason !== "not in TS scope")) problems.push(`${cut.name}: undecidable inferred pair or unexplained TS row`);
    if (arm === "after" && counts.wrong) problems.push(`${cut.name}: wrong inferred pair after fix`);
    const outsideNative = outsideNativePairs(arm, cut.name, pairs.keys(), nativeSet, rebuildDelta);
    for (const item of outsideNative) {
      if (item.reason === "unexplained") problems.push(`${cut.name}: unexplained inferred pair outside Native census: ${item.pair}`);
    }
    const controlRows = controls(fixture).map(([from, to, want]) => {
      const actual = (origins.get(key(from, to)) ?? []).sort();
      const pass = want === "absent" ? actual.length === 0 : actual.includes(want) && actual.every((o) => o === want);
      if (arm === "after" && !pass) problems.push(`${cut.name}: failed control ${key(from, to)}`);
      return { from, to, want, actual, pass };
    });
    return { name: cut.name, counts, pairs: Object.fromEntries([...pairs].sort(([a], [b]) => cmp(a, b))),
      origins: Object.fromEntries([...origins].sort(([a], [b]) => cmp(a, b))), rows: rows.length, anomalies, explicit,
      outside_native_candidates: outsideNative, controls: controlRows };
  });
  const replayDelta = arm === "before" ? nativeReplayDelta(nativeIDs, Object.keys(cuts[0].pairs)) : null;
  if (replayDelta && (replayDelta.candidate_only.length || replayDelta.emitted_only.length)) {
    problems.push("before Native replay disagrees with emitted pairs");
  }
  assert.deepEqual(cuts[1].pairs, cuts[2].pairs, "reopened pair set changed");
  assert.deepEqual(cuts[1].origins, cuts[2].origins, "reopened origins changed");
  return { cuts, problems, ledger: Object.fromEntries([...ledger].sort(([a], [b]) => cmp(a, b))),
    candidates: {
      count: arm === "before" ? nativeIDs.length : null,
      count_source: countSource,
      native_emission_delta: replayDelta,
      uncounted_ts_candidates: { native: uncountedTSCandidates(capture.native_inputs),
        rebuild_diagnostic: uncountedTSCandidates(capture.rebuild_selected_inputs) },
      source_declaration_pairs: historical, source_ids: uniqueHistorical, native_ids: nativeIDs,
      source_only: uniqueHistorical.filter((p) => !nativeSet.has(p)).map((id) => {
        const facts = settledPairFacts(capture.native_inputs, id);
        return { pair: id, reason: facts.suppressors.length ? "native-exact-pair-suppressor" : "native-settled-name-join-differs", native: facts };
      }),
      native_only: nativeIDs.filter((p) => !sourceSet.has(p)).map((id) => ({ pair: id,
        reason: "no-source-declaration-level-name-match", native: settledPairFacts(capture.native_inputs, id) })),
      rebuild_reconstruction: { diagnostic: true, observed_boundary: capture.rebuild_selected_inputs.boundary,
        pairs: rebuildProof, delta_from_native: rebuildDelta },
    },
  };
}

function depFiles(nodeRoot, undiciRoot, roster) {
  const out = new Map();
  for (const [dir, version] of packages) {
    const disk = dir.endsWith("/@types/node") ? nodeRoot : undiciRoot;
    const name = dir.slice(root.length + "/node_modules/".length);
    const expected = roster[name];
    assert(expected && typeof expected === "object", `missing bound inventory for ${name}`);
    const files = checkedFiles(disk, expected);
    assert.equal(JSON.parse(files.get("package.json")).version, version);
    for (const [file, bytes] of files) out.set(`${dir}/${file}`, bytes);
  }
  return out;
}

function validateCapture(capture, manifest, manifestSHA) {
  assert.equal(capture.schema, "typescript-implements-capture/v1");
  assert.equal(capture.manifest_sha256, manifestSHA);
  assert.deepEqual(capture.manifest.files, manifest.files);
  assert.equal(capture.manifest.commit, manifest.commit);
  assert.equal(capture.manifest.tree, manifest.tree);
  assert.deepEqual(capture.cuts.map((c) => c.name), cutNames);
  assert.deepEqual(capture.cuts[1].witness, capture.cuts[2].witness);
  assert.deepEqual(capture.cuts[1].publication, capture.cuts[2].publication);
  assert.deepEqual(capture.cuts[1].implements, capture.cuts[2].implements);
  assert.deepEqual(capture.cuts[1].files, capture.cuts[2].files);
  for (const cut of capture.cuts) {
    assert(cut.files.length > 0);
    const seen = new Set();
    for (const f of cut.files) {
      assert(!seen.has(f.path) && f.language && manifest.files[f.path] === f.sha256, `unbound admitted file: ${f.path}`);
      seen.add(f.path);
    }
    for (const row of cut.implements.rows) {
      assert(row.kind === "implements" && Object.hasOwn(cut.implements.endpoints, row.from) && Object.hasOwn(cut.implements.endpoints, row.to), "incomplete export row");
    }
  }
}

function checkNodeControls(declarations, scorer, result, arm, problems) {
  const cases = [
    ["packages/coding-agent/src/modes/agent-connection/in-process-agent-connection.ts::InProcessAgentConnection", "packages/coding-agent/src/modes/rpc/rpc-mode.ts::RpcModeConnectionOptions", "bindHeadlessExtensions"],
    ["packages/tui/src/components/cancellable-loader.ts::CancellableLoader", "packages/coding-agent/src/modes/interactive/components/centered-overlay.ts::InputHandler", "signal"],
  ];
  function endpoint(id) {
    const d = declarations.byID.get(id)?.[0]?.source;
    return d && { id, repo: "", file: d.file, name: d.name, kind: d.kind === "interface_declaration" ? "interface" : "type",
      language: "typescript", line: d.line, end_line: d.end_line };
  }
  return cases.map(([from, to, member], i) => {
    const verdict = scorer.score(endpoint(from), endpoint(to));
    const signals = scorer.nodeSignal(from, member);
    const label = verdict.verdict;
    if (!signals.length || (label !== "correct" && !(i === 1 && label === "wrong"))) {
      problems.push(`unsupported Node control: ${from}`);
    }
    const id = key(from, to);
    const observed = i === 1 && arm === "before" ? result.candidates.native_ids.includes(id) ||
      result.cuts.some((cut) => Object.hasOwn(cut.origins, id)) : null;
    if (observed === false) problems.push(`tui Node control not named in the before capture: ${id}`);
    return { from, to, member, verdict, signals, observed_before: observed };
  });
}

function endpointDeclarationFiles(verdicts) {
  const byFile = new Map();
  for (const row of verdicts) {
    for (const [endpoint, side] of [[row.from, "owner"], [row.to, "interface"]]) {
      if (!endpoint) continue;
      const inventory = byFile.get(endpoint.file) ?? new Map();
      for (const combination of row.combinations) {
        for (const file of combination.evidence[side].boundFiles) inventory.set(file.file, file);
      }
      byFile.set(endpoint.file, inventory);
    }
  }
  return Object.fromEntries([...byFile].sort(([a], [b]) => cmp(a, b)).map(([file, inventory]) =>
    [file, [...inventory.values()].sort((a, b) => cmp(a.file, b.file))]));
}

function checkNodeEnvironment() {
  assert(process.env.NODE_OPTIONS === undefined && process.env.NODE_PATH === undefined, "ambient Node options or paths are not allowed");
}

function runCapture(args) {
  const [mode, arm, corpusRoot, captureDir, tsRoot, nodeRoot, undiciRoot, rosterFile, rosterSHA] = args;
  const fixture = mode === "fixture";
  assert(fixture ? args.length === 5 : mode === "pilot" && args.length === 9, "expected fixture|pilot, before|after, corpus, output, TypeScript root, and pilot declaration inputs");
  assert(["before", "after"].includes(arm));
  checkNodeEnvironment();
  const manifestRaw = fs.readFileSync(path.join(__dirname, fixture ? "fixture-manifest.json" : "pilot-manifest.json"));
  const manifestSHA = sha(manifestRaw);
  if (!fixture) assert.equal(manifestSHA, "66a68a5eb8cadde3353e85791ae1dbf33b750fa1e55331ae3cb0fc443b87e3f0");
  const manifest = JSON.parse(manifestRaw);
  const captureRaw = fs.readFileSync(path.join(captureDir, "capture.json"));
  const capture = JSON.parse(captureRaw);
  validateCapture(capture, manifest, manifestSHA);
  const corpus = checkedFiles(corpusRoot, manifest.files);
  let deps = new Map();
  if (!fixture) {
    assert.equal(process.platform + "/" + process.arch, "linux/x64");
    const raw = fs.readFileSync(rosterFile);
    assert.match(rosterSHA, /^[0-9a-f]{64}$/);
    assert.equal(sha(raw), rosterSHA);
    deps = depFiles(nodeRoot, undiciRoot, JSON.parse(raw));
  }
  const { ts, program, identity } = compiler(tsRoot, corpus, deps);
  const declarations = indexDeclarations(ts, program, capture.declarations);
  const scorer = makeScorer(ts, program, declarations, identity.declaration_files);
  const result = scoreCapture(capture, declarations, scorer, arm, fixture);
  const problems = result.problems;
  problems.push(...compilerProblems(identity, fixture));
  const ambient = fixture ? [] : checkNodeControls(declarations, scorer, result, arm, problems);
  const endpoint_declaration_files = endpointDeclarationFiles([...Object.values(result.ledger), ...ambient.map((r) => r.verdict)]);
  write(path.join(captureDir, "verdicts.json"), { schema: "typescript-implements-verdicts/v1", mode, arm,
    manifest_sha256: manifestSHA, capture_sha256: sha(captureRaw), declaration_roster_sha256: rosterSHA,
    timing: capture.timing, identity, ambient, endpoint_declaration_files, ...result, pass: problems.length === 0 });
  if (problems.length) {
    for (const problem of problems) console.error(problem);
    process.exitCode = 1;
  }
}

class RequestMismatch extends Error {}

function compareRequests(before, after) {
  // Review checks this pin against the fix diff: extractor_version.go (TS 4 to 5)
  // and rebuild_project_name.go (v25 to v26). The SHAs record that provenance.
  const pin = read(path.join(__dirname, "request-recipe-delta.json"));
  const check = (ok) => {
    if (!ok) throw new RequestMismatch("request_digest_mismatch");
  };
  const map = (value) => value !== null && typeof value === "object" && !Array.isArray(value);
  const digest = (value) => typeof value === "string" && /^[a-f0-9]{64}$/.test(value);
  check(digest(before?.full_sha256) && digest(after?.full_sha256) && before.full_sha256 !== after.full_sha256);
  check(digest(before?.non_recipe_sha256) && before.non_recipe_sha256 === after?.non_recipe_sha256);
  for (const field of ["root", "parse_dir"]) {
    check(typeof before[field] === "string" && before[field] !== "" && before[field] === after[field]);
  }
  const zeroed = ["BaseRecipe", "Recipes", "Witness.Recipe"];
  check(isDeepStrictEqual(before.zeroed_fields, zeroed) && isDeepStrictEqual(after.zeroed_fields, zeroed));
  const withoutPinnedDelta = (inputs, expected) => {
    check(map(inputs));
    const { extractor_versions, admitted_versions, project, ...rest } = inputs;
    const versionMap = (v) => map(v) && Object.values(v).every((n) => Number.isSafeInteger(n) && n > 0);
    check(versionMap(extractor_versions) && versionMap(admitted_versions) && map(project));
    const { typescript: baseVersion, ...otherExtractors } = extractor_versions;
    const { typescript: admittedVersion, ...otherAdmitted } = admitted_versions;
    const { domain, ...projectInputs } = project;
    check(baseVersion === expected.extractor_versions.typescript &&
      admittedVersion === expected.extractor_versions.typescript && domain === expected.project_domain);
    return { ...rest, extractor_versions: otherExtractors, admitted_versions: otherAdmitted, project: projectInputs };
  };
  check(isDeepStrictEqual(withoutPinnedDelta(before.recipe_inputs, pin.before),
    withoutPinnedDelta(after.recipe_inputs, pin.after)));
}

function compare(beforeDir, afterDir, summaryFile) {
  const load = (dir, arm) => {
    const raw = fs.readFileSync(path.join(dir, "capture.json"));
    const report = read(path.join(dir, "verdicts.json"));
    assert.equal(report.schema, "typescript-implements-verdicts/v1");
    assert.equal(report.capture_sha256, sha(raw));
    assert.equal(report.arm, arm);
    assert(report.pass && report.problems.length === 0, `${arm} receipt did not pass`);
    const capture = JSON.parse(raw);
    assert.equal(capture.native_inputs.boundary, "native-pre-inference");
    const nativeIDs = nativeCandidateIDs(pairCandidates(capture.native_inputs, tsPair));
    const nativeSet = new Set(nativeIDs);
    const reconstructed = parseProof(capture, pairCandidates(capture.rebuild_selected_inputs, tsPair));
    const delta = rebuildCandidateDelta(capture, nativeSet, reconstructed);
    assert.deepEqual(report.candidates.count_source, countSource);
    assert.deepEqual(report.candidates.native_ids, nativeIDs);
    assert.equal(report.candidates.count, arm === "before" ? nativeIDs.length : null);
    assert.equal(report.candidates.rebuild_reconstruction.diagnostic, true);
    assert.deepEqual(report.candidates.rebuild_reconstruction.delta_from_native, delta);
    const cuts = report.cuts;
    assert.deepEqual(cuts.map((c) => c.name), cutNames);
    for (const c of cuts) {
      const counts = { total: 0, correct: 0, wrong: 0, undecidable: 0 };
      for (const [id, verdict] of Object.entries(c.pairs)) {
        assert.equal(report.ledger[id]?.verdict, verdict);
        assert(["correct", "wrong", "undecidable"].includes(verdict));
        counts[verdict]++;
        counts.total++;
      }
      assert.deepEqual(counts, c.counts);
      assert.equal(counts.undecidable, 0);
      assert(c.anomalies.every((a) => a.reason === "not in TS scope"));
      const rawCut = capture.cuts.find((r) => r.name === c.name);
      const rawPairs = new Map();
      for (const row of rawCut.implements.rows) {
        const id = key(row.from, row.to);
        rawPairs.set(id, (rawPairs.get(id) ?? 0) + 1);
      }
      assert.deepEqual([...rawPairs].sort(([a], [b]) => cmp(a, b)),
        Object.entries(c.origins).map(([id, origins]) => [id, origins.length]));
      const inferredIDs = [...new Set(rawCut.implements.rows.filter((r) => r.meta?.via === inferred &&
        tsPair(rawCut.implements.endpoints[r.from], rawCut.implements.endpoints[r.to])).map((r) => key(r.from, r.to)))].sort();
      assert.deepEqual(Object.keys(c.pairs).sort(), inferredIDs);
      if (c.name === "native") {
        const mismatch = arm === "before" ? nativeReplayDelta(nativeIDs, inferredIDs) : null;
        assert.deepEqual(report.candidates.native_emission_delta, mismatch);
        assert(!mismatch || (mismatch.candidate_only.length === 0 && mismatch.emitted_only.length === 0), "before Native replay disagrees with emitted pairs");
      }
      const outsideNative = outsideNativePairs(arm, c.name, inferredIDs, nativeSet, delta);
      assert.deepEqual(c.outside_native_candidates, outsideNative);
      assert(outsideNative.every((row) => row.reason !== "unexplained"));
      const expected = controls(report.mode === "fixture").map(([from, to, want]) => {
        const actual = c.origins[key(from, to)] ?? [];
        const pass = want === "absent" ? actual.length === 0 : actual.length > 0 && actual.every((o) => o === want);
        return { from, to, want, actual, pass };
      });
      assert.deepEqual(c.controls, expected);
      if (arm === "after") assert(counts.wrong === 0 && expected.every((k) => k.pass));
    }
    return { capture, report };
  };
  const before = load(beforeDir, "before");
  const after = load(afterDir, "after");
  assert.equal(before.report.mode, after.report.mode);
  assert.equal(before.report.manifest_sha256, after.report.manifest_sha256);
  assert.equal(before.report.declaration_roster_sha256, after.report.declaration_roster_sha256);
  assert.deepEqual(before.report.identity, after.report.identity, "bound program identity changed");
  assert.deepEqual(before.capture.index_config, after.capture.index_config, "producer settings changed");
  compareRequests(before.capture.rebuild_request, after.capture.rebuild_request);
  const merged = { ...before.report.ledger };
  for (const [id, value] of Object.entries(after.report.ledger)) {
    if (merged[id]) assert.equal(merged[id].verdict, value.verdict, `shared pair verdict changed: ${id}`);
    else merged[id] = value;
  }
  const cuts = before.report.cuts.map((b, i) => {
    const a = after.report.cuts[i];
    assert.deepEqual(before.capture.cuts[i].files, after.capture.cuts[i].files);
    const prior = Object.keys(b.pairs).filter((id) => b.pairs[id] === "correct");
    const next = Object.keys(a.pairs).filter((id) => a.pairs[id] === "correct");
    return { name: b.name, before: b.counts, after: a.counts,
      retained: prior.filter((id) => a.pairs[id] === "correct"), lost: prior.filter((id) => a.pairs[id] !== "correct"),
      new: next.filter((id) => b.pairs[id] !== "correct"), controls: a.controls };
  });
  write(summaryFile, { mode: before.report.mode, cuts, ledger: merged, candidates: before.report.candidates });
}

if (require.main === module) {
  const args = process.argv.slice(2);
  if (args[0] === "compare") {
    checkNodeEnvironment();
    assert.equal(args.length, 4, "expected compare BEFORE_DIR AFTER_DIR SUMMARY_FILE");
    const started = process.hrtime.bigint();
    try {
      compare(...args.slice(1));
    } catch (error) {
      if (!(error instanceof RequestMismatch)) throw error;
      const seconds = Math.min(Number(process.hrtime.bigint() - started) / 1e9, 99999.999999);
      console.error(`AC106-REFUSE request_digest_mismatch step=compare elapsed=${seconds.toFixed(6)}`);
      process.exitCode = 1;
    }
  } else runCapture(args);
}

module.exports = { compiler, compilerProblems, checkNodeControls, endpointDeclarationFiles, indexDeclarations, makeScorer, scoreCapture, compare, compareRequests };
