// Independent, read-only TypeScript compiler witness. Loaded only by the pinned compiler job.
'use strict';
const fs = require('node:fs');
const path = require('node:path');
const { createHash } = require('node:crypto');

const [roster, toolRoot, destination] = process.argv.slice(2).map((p) => path.resolve(p));
const expectation = JSON.parse(fs.readFileSync(path.join(roster, 'expect.json'), 'utf8'));
function check(condition, message) {
  if (!condition) throw new Error(message);
}
function sha(file) {
  return createHash('sha256').update(fs.readFileSync(file)).digest('hex');
}
const pins = JSON.parse(fs.readFileSync(path.join(roster, 'ts-toolchain.json'), 'utf8'));
check(process.platform === 'linux' && process.version === `v${pins.node.version}`, 'wrong Node');
const toolFiles = new Map(Object.entries(pins.compiler_and_lib_sha256));
for (const [p, digest] of toolFiles) check(sha(path.join(toolRoot, p)) === digest, `wrong TS file ${p}`);
const ts = require(path.join(toolRoot, 'package/lib/typescript.js'));
check(ts.version === pins.version, 'wrong TypeScript');
const root = path.join(roster, 'fixtures/ts');
const spec = JSON.parse(fs.readFileSync(path.join(roster, 'manifest.json'), 'utf8')).variants.ts.files;
const fixturePaths = new Map(Object.entries(spec).map(([p, value]) => {
  const file = path.join(root, p);
  check(sha(file) === value.sha256 && fs.statSync(file).size === value.bytes, `wrong TS source ${p}`);
  return [file, p];
}));
const allowedLibs = new Map([...toolFiles.keys()].filter((p) => p.endsWith('.d.ts'))
  .map((p) => [path.join(toolRoot, p), p]));
const tsconfigPath = path.join(root, 'tsconfig.json');
const directories = new Map([[root, { files: [], directories: [] }]]);
for (const file of fixturePaths.keys()) {
  let dir = path.dirname(file);
  if (!directories.has(dir)) directories.set(dir, { files: [], directories: [] });
  directories.get(dir).files.push(path.basename(file));
  while (dir !== root) {
    const parent = path.dirname(dir);
    if (!directories.has(parent)) directories.set(parent, { files: [], directories: [] });
    const children = directories.get(parent).directories;
    if (children.includes(path.basename(dir))) break;
    children.push(path.basename(dir));
    dir = parent;
  }
}
const configHost = {
  useCaseSensitiveFileNames: true,
  fileExists: (file) => fixturePaths.has(path.resolve(file)),
  readFile: (file) => fixturePaths.has(path.resolve(file)) ? ts.sys.readFile(file) : undefined,
  readDirectory: (dir, extensions, excludes, includes, depth) =>
    ts.matchFiles(dir, extensions, excludes, includes, true, root, depth,
      (p) => directories.get(path.resolve(p)) ?? { files: [], directories: [] }, (p) => p),
};
check(configHost.fileExists(tsconfigPath), `unsealed config ${tsconfigPath}`);
const config = JSON.parse(configHost.readFile(tsconfigPath));
// Match tsc --project: the parser resolves paths relative to this tsconfig's directory.
const parsed = ts.parseJsonConfigFileContent(config, configHost, root, undefined, tsconfigPath);
check(parsed.errors.length === 0, JSON.stringify(parsed.errors));
// No automatic @types discovery from the ambient runner or its parent directories.
const options = { ...parsed.options, types: [] };
const host = ts.createCompilerHost(options);
const read = host.readFile;
host.fileExists = (file) => fixturePaths.has(path.resolve(file)) || allowedLibs.has(path.resolve(file));
host.readFile = (file) => host.fileExists(file) ? read(file) : undefined;
check(parsed.fileNames.every(configHost.fileExists), 'unsealed config root');
const program = ts.createProgram(parsed.fileNames, options, host);
const diagnostics = ts.getPreEmitDiagnostics(program);
const diagnosticCodes = diagnostics.map((d) => d.code);
const expectedDiagnosticCodes = new Set(expectation.diagnostic_codes);
const observedDiagnosticCodes = new Set(diagnosticCodes);
check(expectedDiagnosticCodes.size === observedDiagnosticCodes.size
  && [...expectedDiagnosticCodes].every((n) => observedDiagnosticCodes.has(n)),
  ts.formatDiagnosticsWithColorAndContext(diagnostics, {
    getCanonicalFileName: (file) => file, getCurrentDirectory: () => root, getNewLine: () => '\n',
  }));
const checker = program.getTypeChecker();
const sources = program.getSourceFiles();
const libs = {};
for (const sf of sources) {
  const absolute = path.resolve(sf.fileName);
  if (fixturePaths.has(absolute)) continue;
  const lib = allowedLibs.get(absolute);
  check(lib, `unsealed input ${sf.fileName}`);
  libs[lib] = toolFiles.get(lib);
}
function span(n) {
  const sf = n.getSourceFile();
  const absolute = path.resolve(sf.fileName);
  const p = fixturePaths.get(absolute) ?? allowedLibs.get(absolute);
  check(p, `unsealed declaration location ${sf.fileName}`);
  const byteOffset = (offset) => Buffer.byteLength(sf.text.slice(0, offset), 'utf8');
  return { path: p, start: byteOffset(n.getStart(sf)), end: byteOffset(n.end) };
}
function referenced(symbol) {
  if (!symbol) return [];
  if ((symbol.flags & ts.SymbolFlags.Alias) !== 0) symbol = checker.getAliasedSymbol(symbol);
  return (symbol.declarations ?? []).map((d) => ({ name: symbol.getName(), declaration: span(d.name ?? d),
    owner: d.parent?.name?.getText(), kind: ts.SyntaxKind[d.kind] }));
}
function properties(type, name) {
  return (type.isUnion() ? type.types : [type]).flatMap((t) => referenced(checker.getPropertyOfType(t, name)));
}
const facts = [];
const sourcePaths = new Map(sources.map((sf) => [path.resolve(sf.fileName), sf]));
for (const file of [...fixturePaths.keys()].filter((p) => sourcePaths.has(p)).sort()) {
  const sf = sourcePaths.get(file);
  function visit(node) {
    const emit = (n, role, objects, extra = {}) => facts.push({ site: span(n), role, objects, ...extra });
    if (ts.isIdentifier(node)) {
      emit(node, 'identifier', referenced(checker.getSymbolAtLocation(node)));
    }
    if (ts.isTypeReferenceNode(node) || ts.isExpressionWithTypeArguments(node)) {
      emit(node, 'type', referenced(checker.getSymbolAtLocation(node.typeName ?? node.expression)));
    }
    if (ts.isPropertyAccessExpression(node)) {
      emit(node, 'selection', properties(checker.getTypeAtLocation(node.expression), node.name.text));
    }
    if (ts.isCallExpression(node) || ts.isNewExpression(node)) {
      const sig = checker.getResolvedSignature(node);
      const expr = node.expression;
      const objects = ts.isPropertyAccessExpression(expr)
        ? properties(checker.getTypeAtLocation(expr.expression), expr.name.text)
        : referenced(checker.getSymbolAtLocation(expr));
      emit(node, ts.isNewExpression(node) ? 'new' : 'call', objects, {
        signature: sig?.declaration ? span(sig.declaration.name ?? sig.declaration) : null,
      });
    }
    if ((ts.isImportDeclaration(node) || ts.isExportDeclaration(node)) && node.moduleSpecifier) {
      const module = ts.resolveModuleName(node.moduleSpecifier.text, file, options, host).resolvedModule;
      const target = module && fixturePaths.get(path.resolve(module.resolvedFileName));
      check(target || !module && (expectation.allow_ambient_module || expectation.diagnostic_codes.includes(2307)
        || expectation.expected_module_targets?.[node.moduleSpecifier.text] === null), `unsealed module resolution at ${file}`);
      emit(node.moduleSpecifier, 'module', [], { target: target ?? null });
    }
    if (ts.isMethodDeclaration(node) && node.name && node.parent.heritageClauses) {
      for (const clause of node.parent.heritageClauses) {
        if (clause.token !== ts.SyntaxKind.ExtendsKeyword) continue;
        for (const parent of clause.types) {
          emit(node.name, 'override', properties(checker.getTypeAtLocation(parent), node.name.getText()));
        }
      }
    }
    ts.forEachChild(node, visit);
  }
  visit(sf);
}
const selected = facts.filter((f) => f.role === 'call' && f.site.path === expectation.caller);
check(selected.length === 1, `unexpected witness call count (${selected.length})`);
if (expectation.compiler_target !== null) {
  const marker = expectation.compiler_target.lastIndexOf('::');
  const targetPath = expectation.compiler_target.slice(0, marker);
  const targetName = expectation.compiler_target.slice(marker + 2);
  const objects = selected[0].objects;
  check(objects.some((o) => {
    if (o.declaration.path !== targetPath || (expectation.compiler_target_start_byte !== undefined
      && o.declaration.start !== expectation.compiler_target_start_byte)) return false;
    const bytes = fs.readFileSync(path.join(root, targetPath));
    return bytes.subarray(o.declaration.start, o.declaration.end).toString('utf8') === targetName;
  }), `wrong compiler declaration for ${expectation.name}: ${JSON.stringify(selected[0])}`);
}
fs.writeFileSync(destination, JSON.stringify({ schema: 'p2-ts-facts/v1', node: process.version,
  platform: process.platform, arch: process.arch, node_sha256: sha(process.execPath),
  compiler: ts.version, compiler_sha256: toolFiles.get('package/lib/typescript.js'),
  config: sha(path.join(root, 'tsconfig.json')), files: spec, libs, diagnostics: diagnostics.map((d) => ({ code: d.code, path: d.file && fixturePaths.get(path.resolve(d.file.fileName)), start: d.start, length: d.length, message: ts.flattenDiagnosticMessageText(d.messageText, "\n") })), options, facts, expectation }) + '\n',
{ flag: 'wx', mode: 0o600 });
