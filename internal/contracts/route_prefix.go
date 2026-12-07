package contracts

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Cross-file route-prefix joining for HTTP contract IDs.
//
// A sub-router is frequently declared in one file and *mounted* under a
// path prefix in another. The route the sub-router declares should be
// recorded with the joined path so a provider and a consumer agree on
// the same canonical contract ID:
//
//	# users.py
//	router = APIRouter(prefix="/users")
//	@router.get("/{id}")            # declared path: /{id}
//	def get_user(id): ...
//
//	# main.py
//	app.include_router(router, prefix="/api")
//
// Without this pass the provider emits http::GET::/{p1}; the consumer
// calling /api/users/42 emits http::GET::/api/users/{p1}; the two never
// pair. JoinRouterPrefixes rewrites the provider to
// http::GET::/api/users/{p1} so the matcher sees the same ID on both
// sides.
//
// Coverage:
//   - FastAPI (full): APIRouter(prefix=...) self-prefix + cross-file
//     include_router(var, prefix=...) mounts, including nested includes
//     (a router included into an already-included router → prefixes
//     chain) and a missing prefix (no-op join).
//   - Express (partial): app.use('/api', router) mounts joined onto
//     routes declared on a receiver named app/router. Limited by the
//     existing express regex, which only recognises those two receiver
//     names.
//   - NestJS (partial): @Controller('cats') class prefix joined onto
//     the class's @Get('x') routes (single-file). Cross-module
//     RouterModule.register prefixes are out of scope.
//
// The pass is idempotent: a contract already stamped joined is skipped,
// so a re-run (incremental reindex) never double-joins.

// routePrefixJoinedMeta marks a contract whose path/ID this pass has
// already rewritten, so a second run is a no-op.
const routePrefixJoinedMeta = "route_prefix_joined"

// Frameworks whose routes participate in prefix joining. The HTTP
// extractor stamps Meta["framework"] with these values.
var routePrefixFrameworks = map[string]bool{
	"fastapi/flask": true, // FastAPI APIRouter / include_router
	"flask":         true, // Flask Blueprint url_prefix
	"express":       true, // Express app.use mounts
	"nestjs":        true, // NestJS @Controller class prefix
	"gin/echo/chi":  true, // gin RouterGroup .Group chains
	"spring":        true, // Spring class-level @RequestMapping
	"rails":         true, // Rails namespace blocks
	"laravel":       true, // Laravel Route::prefix(...)->group
	"axum":          true, // axum Router .nest mounts
	"fiber":         true, // gin/echo uppercase verbs label as fiber; same .Group model
	"vapor":         true, // Vapor .grouped(...) route groups
	"actix":         true, // Actix web::scope(...) cross-file config mounts
}

// vaporGroupedRE matches a Vapor route-group binding
// `let api = app.grouped("api")` (and chained `let v1 = api.grouped("v1")`).
// Group 1 is the new group var, group 2 the parent receiver, group 3 the
// (one or more) path-segment string literals.
var vaporGroupedRE = regexp.MustCompile(`\b(?:let|var)\s+(\w+)\s*=\s*([\w.]+)\.grouped\(\s*("[^"]*"(?:\s*,\s*"[^"]*")*)`)

// vaporClosureGroupRE matches the closure-block route-group form
// `app.group("api") {` / `routes.group("v1") { g in`. Routes registered
// inside the brace block inherit the group prefix. Group 1 is the (one or
// more) path-segment string literals.
var vaporClosureGroupRE = regexp.MustCompile(`\.group\(\s*("[^"]*"(?:\s*,\s*"[^"]*")*)\s*\)\s*\{`)

// vaporRouteReceiverRE recovers the receiver variable a Vapor route is declared
// on — `api` in `api.get("users", use: list)`.
var vaporRouteReceiverRE = regexp.MustCompile(`\b(\w+)\.(?:get|post|put|delete|patch)\(`)

// vaporStringSegRE matches a single quoted path segment inside a grouped(...)
// argument list.
var vaporStringSegRE = regexp.MustCompile(`"([^"]*)"`)

// vaporGroupSegments joins the string-literal path segments of a
// `.grouped("a", "b")` call into a single prefix.
func vaporGroupSegments(args string) string {
	var segs []string
	for _, m := range vaporStringSegRE.FindAllStringSubmatch(args, -1) {
		if m[1] != "" {
			segs = append(segs, m[1])
		}
	}
	return cleanPrefix(strings.Join(segs, "/"))
}

// --- FastAPI / Python -------------------------------------------------------

// pyRouterDefRE matches a router variable bound to an APIRouter that
// carries its own prefix, e.g. `router = APIRouter(prefix="/users")` or
// `users_router = APIRouter(prefix='/users', tags=[...])`. Group 1 is
// the variable name, group 2 the prefix.
var pyRouterDefRE = regexp.MustCompile(`(\w+)\s*=\s*APIRouter\(([^)]*)\)`)

// pyIncludeRouterRE matches a mount site, e.g.
// `app.include_router(router, prefix="/api")` or
// `parent.include_router(users.router, prefix='/api')`. Group 1 is the
// mounted router reference (possibly attribute-qualified), group 2 the
// argument list (scanned for prefix=).
var pyIncludeRouterRE = regexp.MustCompile(`\binclude_router\(\s*([\w.]+)\s*((?:,[^)]*)?)\)`)

// prefixKwargRE pulls prefix="..." out of a keyword-argument list.
var prefixKwargRE = regexp.MustCompile(`prefix\s*=\s*["']([^"']*)["']`)

// urlPrefixKwargRE pulls Flask's url_prefix="..." out of a Blueprint
// definition or register_blueprint call.
var urlPrefixKwargRE = regexp.MustCompile(`url_prefix\s*=\s*["']([^"']*)["']`)

// pyBlueprintDefRE matches a Flask Blueprint bound to a variable, e.g.
// `bp = Blueprint('api', __name__, url_prefix='/api')`. Group 1 is the
// variable, group 2 the argument list (scanned for url_prefix=).
var pyBlueprintDefRE = regexp.MustCompile(`(\w+)\s*=\s*Blueprint\(([^)]*)\)`)

// pyRegisterBlueprintRE matches a mount site, e.g.
// `app.register_blueprint(bp, url_prefix='/admin')`. Group 1 is the
// mounted blueprint reference, group 2 the argument list.
var pyRegisterBlueprintRE = regexp.MustCompile(`register_blueprint\(\s*([\w.]+)\s*((?:,[^)]*)?)\)`)

// flaskRouteReceiverRE recovers the blueprint/app variable from a Flask
// route line, e.g. `@bp.route("/users")` → "bp".
var flaskRouteReceiverRE = regexp.MustCompile(`@(\w+)\.route\(`)

// pyRouteReceiverRE recovers the decorator receiver variable from a
// FastAPI route line, e.g. `@router.get("/{id}")` → "router". Anchored
// to the start-of-line decorator form the Python provider pattern uses.
var pyRouteReceiverRE = regexp.MustCompile(`@(\w+)\.(?:get|post|put|delete|patch|head|options)\(`)

// --- Express / TS-JS --------------------------------------------------------

// jsUseMountRE matches `app.use('/api', router)` /
// `router.use("/v1", sub)`. Group 1 is the mount prefix, group 2 the
// mounted router variable. A `.use('/api', fn1, fn2, router)` form
// (middleware chain) is not handled — only the two-argument shape.
var jsUseMountRE = regexp.MustCompile(`\b(\w+)\.use\(\s*["'` + "`" + `]([^"'` + "`" + `]+)["'` + "`" + `]\s*,\s*(\w+)\s*\)`)

// jsRouteReceiverRE recovers the receiver from an express route line,
// e.g. `router.get('/users', h)` → "router". Mirrors the express
// provider pattern's (?:app|router) anchor.
var jsRouteReceiverRE = regexp.MustCompile(`\b(app|router)\.(?:get|post|put|delete|patch|head|options|all)\(`)

// --- NestJS -----------------------------------------------------------------

// nestControllerRE matches a class-level `@Controller('cats')` /
// `@Controller("/cats")` decorator. Group 1 is the class prefix. An
// argument-less `@Controller()` carries no prefix (no-op).
var nestControllerRE = regexp.MustCompile(`@Controller\(\s*["'` + "`" + `]([^"'` + "`" + `]*)["'` + "`" + `]\s*\)`)

// --- gin / Go --------------------------------------------------------------

// ginGroupRE matches a gin RouterGroup binding, e.g.
// `v1 := r.Group("/api/v1")`. Group 1 is the child var, group 2 the parent
// router, group 3 the group prefix.
var ginGroupRE = regexp.MustCompile(`(\w+)\s*:?=\s*(\w+)\.Group\(\s*"([^"]+)"`)

// ginRouteReceiverRE recovers the router-group variable a gin/echo/chi/fiber
// route is registered on, e.g. `v1.GET("/users", h)` → "v1". The verb is
// matched case-insensitively to cover gin/echo's uppercase `.GET` and
// chi's title-case `.Get`.
var ginRouteReceiverRE = regexp.MustCompile(`(\w+)\.(?i:get|post|put|delete|patch|head|options|any|handle)\(`)

// --- axum / Rust -----------------------------------------------------------

// axumNestRE matches `.nest("/api", api_router)`. Group 1 is the mount
// prefix, group 2 the nested router variable.
var axumNestRE = regexp.MustCompile(`\.nest\(\s*"([^"]+)"\s*,\s*(\w+)\s*\)`)

// axumLetBindingRE recovers the router variable a route chain is bound to,
// e.g. `let api = Router::new().route("/users", get(list));` → "api".
var axumLetBindingRE = regexp.MustCompile(`let\s+(\w+)\s*=`)

// --- Actix / Rust ----------------------------------------------------------

// actixScopeConfigRE matches a cross-file Actix scope mount,
// `web::scope("/api").configure(api_routes)` /
// `web::scope("/api").service(users::routes)`. Group 1 is the scope prefix,
// group 2 the config-function reference the scope mounts (possibly
// path-qualified). The config function — defined in another file — registers
// the routes that inherit the scope prefix.
var actixScopeConfigRE = regexp.MustCompile(`web::scope\(\s*"([^"]+)"\s*\)\s*\.(?:configure|service)\(\s*([\w:]+)\s*\)`)

// actixFnDefRE matches a Rust function definition `fn api_routes(` / `pub fn
// api_routes(`. Group 1 is the function name. Used to recover the enclosing
// config function a route is declared in.
var actixFnDefRE = regexp.MustCompile(`\bfn\s+(\w+)\s*\(`)

// --- Spring / Rails / Laravel block-scoped prefixes ------------------------

// springClassMappingRE matches a class-level @RequestMapping("/api").
var springClassMappingRE = regexp.MustCompile(`@RequestMapping\(\s*(?:value\s*=\s*)?["']([^"']*)["']`)

// railsNamespaceRE matches a Rails `namespace :admin do` block opener.
var railsNamespaceRE = regexp.MustCompile(`\bnamespace\s+:(\w+)\s+do\b`)

// laravelPrefixRE matches a Laravel `Route::prefix('admin')` clause.
var laravelPrefixRE = regexp.MustCompile(`Route::prefix\(\s*["']([^"']+)["']\s*\)`)

// JoinRouterPrefixes rewrites HTTP provider/consumer contract paths and
// IDs to include the prefix at their router's mount site.
//
// scanFiles is the universe of source files to scan for router
// definitions and mount sites (APIRouter(prefix=...), include_router,
// app.use). This must include the *mount* files, which frequently carry
// no route contracts of their own (a FastAPI main.py with only
// include_router calls) — so the file set cannot be derived from the
// contract registry alone. The route contracts being rewritten still
// come from reg.
//
// srcFor returns the raw source bytes for a file path (as stored on the
// contract / in scanFiles — i.e. repo-prefixed when the indexer uses a
// repo prefix); returning nil for a path skips files that can't be read.
// The pass mutates the registry in place via ReplaceByID.
func JoinRouterPrefixes(reg *Registry, scanFiles []string, srcFor func(filePath string) []byte) {
	if reg == nil || srcFor == nil {
		return
	}

	paths := make(map[string]bool, len(scanFiles))
	for _, path := range scanFiles {
		paths[path] = true
	}
	for _, c := range reg.All() {
		if RouterContractSource(c) {
			paths[c.FilePath] = true
		}
	}
	facts := make(map[string]RouterFacts, len(paths))
	for path := range paths {
		facts[path] = RouterFileFacts(path, srcFor(path))
	}
	JoinRouterPrefixFacts(reg, facts)
}

// RouterFacts contains detached, serializable router inputs for one source file.
// Callers may retain these values between jobs. Treat their maps and slices as
// immutable; JoinRouterPrefixFacts only reads them. No source bytes are retained.
type RouterFacts struct {
	SelfPrefix       map[string]string
	MountPrefix      map[string]string
	MountParent      map[string]string
	ModulePrefix     map[string]string
	ControllerModule map[string]string
	ControllerClass  string
	LineCount        int
	Lines            []RouterLineFacts
}

// RouterLineFacts records source-derived route context at a one-based line.
// Entries are sparse change points, sorted by their one-based starting Line.
type RouterLineFacts struct {
	Line          int
	Receivers     map[string]string
	NestPrefix    string
	SpringPrefix  string
	RailsPrefix   string
	LaravelPrefix string
	VaporPrefix   string
}

// RouterFileFacts derives pure router facts even when the file has no contracts.
// Invoke it during extraction for every supported source file, including mount
// and module files, rather than waiting for an eligible HTTP contract to appear.
func RouterFileFacts(filePath string, src []byte) RouterFacts {
	f := RouterFacts{
		SelfPrefix: map[string]string{}, MountPrefix: map[string]string{}, MountParent: map[string]string{},
		ModulePrefix: map[string]string{}, ControllerModule: map[string]string{},
	}
	if src == nil {
		return f
	}
	text := string(src)
	// FastAPI: router = APIRouter(prefix="/users")
	for _, m := range pyRouterDefRE.FindAllStringSubmatch(text, -1) {
		varName := m[1]
		if pm := prefixKwargRE.FindStringSubmatch(m[2]); pm != nil {
			f.SelfPrefix[varName] = cleanPrefix(pm[1])
		} else {
			// APIRouter() with no prefix still registers the var so
			// a later mount join knows it exists (no-op self-prefix).
			if _, ok := f.SelfPrefix[varName]; !ok {
				f.SelfPrefix[varName] = ""
			}
		}
	}

	// FastAPI: app.include_router(router, prefix="/api")
	for _, m := range pyIncludeRouterRE.FindAllStringSubmatch(text, -1) {
		child := lastAttr(m[1])
		prefix := ""
		if pm := prefixKwargRE.FindStringSubmatch(m[2]); pm != nil {
			prefix = cleanPrefix(pm[1])
		}
		// A router can be mounted once; if seen twice keep the
		// first (deterministic).
		if _, ok := f.MountPrefix[child]; !ok {
			f.MountPrefix[child] = prefix
		}
		// Record the mount receiver as the parent so nested
		// includes chain (parent.include_router(child, ...)).
		parent := receiverOfInclude(text, m[0])
		if parent != "" && parent != child {
			f.MountParent[child] = parent
		}
	}

	// Flask: bp = Blueprint('api', __name__, url_prefix='/api')
	for _, m := range pyBlueprintDefRE.FindAllStringSubmatch(text, -1) {
		varName := m[1]
		if pm := urlPrefixKwargRE.FindStringSubmatch(m[2]); pm != nil {
			f.SelfPrefix[varName] = cleanPrefix(pm[1])
		} else if _, ok := f.SelfPrefix[varName]; !ok {
			f.SelfPrefix[varName] = ""
		}
	}

	// Flask: app.register_blueprint(bp, url_prefix='/admin')
	for _, m := range pyRegisterBlueprintRE.FindAllStringSubmatch(text, -1) {
		child := lastAttr(m[1])
		prefix := ""
		if pm := urlPrefixKwargRE.FindStringSubmatch(m[2]); pm != nil {
			prefix = cleanPrefix(pm[1])
		}
		if _, ok := f.MountPrefix[child]; !ok {
			f.MountPrefix[child] = prefix
		}
	}

	// gin: v1 := r.Group("/api/v1"); admin := v1.Group("/admin")
	for _, m := range ginGroupRE.FindAllStringSubmatch(text, -1) {
		child, parent, prefix := m[1], m[2], cleanPrefix(m[3])
		f.SelfPrefix[child] = prefix
		if parent != "" && parent != child {
			f.MountParent[child] = parent
		}
	}

	// axum: app.nest("/api", api_router)
	for _, m := range axumNestRE.FindAllStringSubmatch(text, -1) {
		prefix, child := cleanPrefix(m[1]), m[2]
		if _, ok := f.MountPrefix[child]; !ok {
			f.MountPrefix[child] = prefix
		}
	}

	// Actix: web::scope("/api").configure(api_routes) — the mounted
	// config function (in this or another file) registers the routes
	// that inherit the scope prefix.
	for _, m := range actixScopeConfigRE.FindAllStringSubmatch(text, -1) {
		prefix, child := cleanPrefix(m[1]), lastPathSeg(m[2])
		if _, ok := f.MountPrefix[child]; !ok {
			f.MountPrefix[child] = prefix
		}
	}

	// Express: app.use('/api', router)
	for _, m := range jsUseMountRE.FindAllStringSubmatch(text, -1) {
		parent, prefix, child := m[1], cleanPrefix(m[2]), m[3]
		if _, ok := f.MountPrefix[child]; !ok {
			f.MountPrefix[child] = prefix
		}
		if parent != "" && parent != child {
			f.MountParent[child] = parent
		}
	}

	// Vapor: let api = app.grouped("api"); let v1 = api.grouped("v1")
	for _, m := range vaporGroupedRE.FindAllStringSubmatch(text, -1) {
		child, parent, prefix := m[1], lastAttr(m[2]), vaporGroupSegments(m[3])
		f.SelfPrefix[child] = prefix
		if parent != "" && parent != child {
			f.MountParent[child] = parent
		}
	}

	f.ModulePrefix, f.ControllerModule = nestFileModuleFacts(text)
	if idx := strings.Index(text, "@Controller"); idx >= 0 {
		f.ControllerClass = strings.Clone(firstSubmatch(nestControllerClassRE, text[idx:]))
	}
	f.SelfPrefix = detachRouterMap(f.SelfPrefix)
	f.MountPrefix = detachRouterMap(f.MountPrefix)
	f.MountParent = detachRouterMap(f.MountParent)
	f.LineCount = strings.Count(text, "\n") + 1
	f.Lines = routerLineFacts(text)
	return f
}

// JoinRouterPrefixFacts rewrites routes using a complete file-facts snapshot.
// Include contract-free mount/module files. Missing facts act like unreadable
// files in JoinRouterPrefixes; this function never reads or reparses sources.
func JoinRouterPrefixFacts(reg *Registry, facts map[string]RouterFacts) {
	if reg == nil {
		return
	}
	rewrites, _ := collectRouterRewrites(reg, reg.All(), facts, nil, nil, nil, nil)
	_ = applyRouterRewrites(reg, rewrites, nil)
}

type routerRewrite struct {
	oldID string
	list  []Contract
}

func collectRouterRewrites(reg *Registry, representatives []Contract, facts map[string]RouterFacts, visitOpen func(Contract),
	charge RebuildCharge, work *RebuildChargeScope, release func(uint64),
) ([]routerRewrite, error) {
	merged := charge.Scope(release)
	defer merged.Close()
	if charge != nil {
		var self, mount, parent, modules, controllers uint64
		for _, f := range facts {
			self = RebuildSum(self, uint64(len(f.SelfPrefix)))
			mount = RebuildSum(mount, uint64(len(f.MountPrefix)))
			parent = RebuildSum(parent, uint64(len(f.MountParent)))
			modules = RebuildSum(modules, uint64(len(f.ModulePrefix)))
			controllers = RebuildSum(controllers, uint64(len(f.ControllerModule)))
		}
		if err := merged.Reserve("router merged facts", RebuildSum(
			RebuildSize(uint64(len(facts)), 16),
			RebuildMapBytes[string, string](self), RebuildMapBytes[string, string](mount), RebuildMapBytes[string, string](parent),
			RebuildMapBytes[string, bool](self), RebuildMapBytes[string, bool](mount),
			RebuildMapBytes[string, string](modules), RebuildSize(2, RebuildMapBytes[string, string](controllers)),
			RebuildMapBytes[string, bool](uint64(len(representatives))),
		)); err != nil {
			return nil, err
		}
	}
	// Global maps merged across every contract file. Router var names
	// commonly collide ("router"), so cross-file resolution is
	// best-effort within a workspace: when exactly one file declares a
	// self-prefix or mount for a var, use it. This favours the common
	// monorepo / single-service layout the feature targets.
	globalSelf := map[string]string{}   // var -> self prefix (FastAPI)
	globalMount := map[string]string{}  // var -> mount prefix
	globalParent := map[string]string{} // var -> parent router var
	selfConflict := map[string]bool{}   // var seen with >1 distinct self prefix
	mountConflict := map[string]bool{}  // var seen with >1 distinct mount prefix

	// First pass: parse every scan file plus every route-contract file
	// (union) and merge router facts. Mount files (a FastAPI main.py
	// that only calls include_router) carry no route contracts, so they
	// must be reached via scanFiles; route-contract files supply the
	// APIRouter(prefix=...) self-prefixes.
	paths := make([]string, 0, len(facts))
	for path := range facts {
		paths = append(paths, path)
	}
	sort.Strings(paths) // deterministic precedence for ambiguous parent/module names
	for _, path := range paths {
		f := facts[path]
		mergeRouterFactMap(RouterSelfPrefix, globalSelf, selfConflict, f.SelfPrefix)
		mergeRouterFactMap(RouterMountPrefix, globalMount, mountConflict, f.MountPrefix)
		mergeRouterFactMap(RouterMountParent, globalParent, nil, f.MountParent)
	}

	nestModulePrefix := joinNestModuleFacts(paths, facts)
	var chargeErr error
	prefixWork := charge.Scope(release)
	defer prefixWork.Close()
	var prefixBytes uint64
	join := joinPaths
	if charge != nil {
		join = func(parts ...string) string {
			if chargeErr != nil {
				return ""
			}
			// The preceding fold result can overlap the new builder once.
			n := RebuildSize(8, rebuildPathJoinBytes(parts...))
			if chargeErr = prefixWork.Reserve("router prefix string", n); chargeErr != nil {
				return ""
			}
			joined := joinPaths(parts...)
			prefixWork.Release(prefixBytes)
			prefixBytes = n
			return joined
		}
	}
	clearPrefix := func() {
		prefixWork.Close()
		prefixBytes = 0
	}
	chainPrefix := func(name string) string {
		if chargeErr != nil {
			return ""
		}
		mountWork := charge.Scope(release)
		defer mountWork.Close()
		var mountCharge RebuildCharge
		if charge != nil {
			mountCharge = mountWork.Reserve
		}
		prefix, err := routerMountChain(name, func(key string) string {
			if mountConflict[key] {
				return ""
			}
			return globalMount[key]
		}, func(key string) string {
			if selfConflict[key] {
				return ""
			}
			return globalSelf[key]
		}, func(key string) (string, bool) {
			parent, ok := globalParent[key]
			return parent, ok
		}, nil, mountCharge, join)
		if err != nil {
			chargeErr = err
		}
		return prefix
	}

	// Second pass: rewrite each route contract.
	var rewrites []routerRewrite
	processed := map[string]bool{} // contract ID -> already collected

	for _, c := range representatives {
		if err := charge.reserve("router representative", 0); err != nil {
			return nil, err
		}
		if c.Type != ContractHTTP || c.Meta == nil {
			continue
		}
		fw, _ := c.Meta["framework"].(string)
		if !routePrefixFrameworks[fw] {
			continue
		}
		// Idempotency: skip contracts already joined.
		if joined, _ := c.Meta[routePrefixJoinedMeta].(bool); joined {
			continue
		}
		if processed[c.ID] {
			continue
		}

		hasPrefix := prefixForRoute(c, facts, globalSelf, selfConflict, chainPrefix, nestModulePrefix, join) != ""
		clearPrefix()
		if chargeErr != nil {
			return nil, chargeErr
		}
		if !hasPrefix {
			continue
		}

		// Rewrite every contract entry recorded for this ID (provider
		// and any same-ID consumer) consistently.
		var bucketBytes uint64
		var bucketCharge RebuildCharge
		if charge != nil {
			bucketCharge = func(what string, n uint64) error {
				bucketBytes = n
				return work.Reserve(what, n)
			}
		}
		items, err := reg.RebuildByID(bucketCharge, c.ID)
		if err != nil {
			return nil, err
		}
		changed := false
		for i := range items {
			if items[i].Type != ContractHTTP || items[i].Meta == nil {
				continue
			}
			ifw, _ := items[i].Meta["framework"].(string)
			if !routePrefixFrameworks[ifw] {
				continue
			}
			if joined, _ := items[i].Meta[routePrefixJoinedMeta].(bool); joined {
				continue
			}
			if visitOpen != nil {
				visitOpen(items[i])
			}
			rp := prefixForRoute(items[i], facts, globalSelf, selfConflict, chainPrefix, nestModulePrefix, join)
			if chargeErr != nil {
				return nil, chargeErr
			}
			if rp == "" {
				clearPrefix()
				continue
			}
			if charge != nil {
				item, err := rewriteRouterContractChecked(charge, release, items[i], rp)
				if err != nil {
					return nil, err
				}
				items[i] = item
			} else {
				items[i] = RewriteRouterContract(items[i], rp)
			}
			clearPrefix()
			changed = true
		}
		if changed {
			if charge != nil {
				if err := work.Reserve("router rewrite list", RebuildAppendBytes[routerRewrite](1)); err != nil {
					return nil, err
				}
			}
			processed[c.ID] = true
			rewrites = append(rewrites, routerRewrite{oldID: c.ID, list: items})
		} else if charge != nil {
			work.Release(bucketBytes)
		}
	}
	return rewrites, nil
}

// RewriteRouterContract applies a nonempty elected router prefix to a route.
func RewriteRouterContract(c Contract, prefix string) Contract {
	rawPath, _ := c.Meta["path"].(string)
	joinedRaw := joinPaths(prefix, rawPath)
	newPath, names := NormalizeHTTPPathWithParams(joinedRaw)
	method, _ := c.Meta["method"].(string)
	if method == "" {
		method = "ANY"
	}
	newID := fmt.Sprintf("http::%s::%s", method, newPath)
	// Clone the Meta map before mutating: ByID returns value
	// copies whose Meta maps still alias the registry's other
	// secondary indexes (maps are reference types). Mutating in
	// place would leak the rewrite into stale index entries
	// before ReplaceByID purges them.
	c.Meta = cloneMeta(c.Meta)
	if newID == c.ID {
		// Already canonical (prefix was empty after norm).
		c.Meta[routePrefixJoinedMeta] = true
		return c
	}
	c.ID = newID
	c.Meta["path"] = newPath
	if len(names) > 0 {
		c.Meta["path_param_names"] = names
	}
	// Prepend the joined prefix to the route's developer-written path
	// (which keeps the original param names the re-normalized path
	// has already collapsed) and re-classify against the joined path.
	prevOrig, ok := c.Meta["original_path"].(string)
	if !ok || prevOrig == "" {
		prevOrig = rawPath
	}
	c.Meta["original_path"] = joinPaths(prefix, prevOrig)
	c.Meta["route_kind"] = RouteKindForPath(newPath)
	c.Meta[routePrefixJoinedMeta] = true
	return c
}

func applyRouterRewrites(reg *Registry, rewrites []routerRewrite, charge RebuildCharge) error {
	// Apply rewrites. ReplaceByID keys the byID bucket on the OLD id,
	// so it can't be used directly when the rewrite *changes* the ID
	// (it would file the new contract under the stale key and the
	// matcher, which buckets on the byID key, would never pair it).
	// Instead clear the old bucket (purging every secondary index) and
	// re-Add each contract under its own — possibly rewritten — ID.
	for _, rw := range rewrites {
		reg.ReplaceByID(rw.oldID, nil)
		for _, c := range rw.list {
			if charge != nil {
				if err := reg.ReserveRebuildInsert(charge, c); err != nil {
					return err
				}
			}
			reg.Add(c)
		}
	}
	return nil
}

// routerSharedKey selects the key that can read project-wide router facts.
// Local-only frameworks have no shared key.
func routerSharedKey(framework string, f RouterFacts, line RouterLineFacts) (key string, shared bool) {
	switch framework {
	case "fastapi/flask", "flask", "express", "gin/echo/chi", "fiber", "vapor", "axum", "actix":
		return line.Receivers[framework], true
	case "nestjs":
		return f.ControllerClass, true
	default:
		return "", false
	}
}

// prefixForRoute computes the full joined prefix (mount chain + the
// route's own router self-prefix, or NestJS controller prefix) to
// prepend to a single route contract's declared path. Returns "" when
// no prefix applies (plain join no-op).
func prefixForRoute(c Contract, facts map[string]RouterFacts, globalSelf map[string]string, selfConflict map[string]bool,
	chainPrefix func(string) string, nestModulePrefix map[string]string, join func(...string) string,
) string {
	return routerPrefixForRoute(c, facts[c.FilePath], func(key string) string {
		if selfConflict[key] {
			return ""
		}
		return globalSelf[key]
	}, chainPrefix, func(key string) string { return nestModulePrefix[key] }, join)
}

// RouterPrefixForRoute combines the route's local facts with the elected
// shared self, mount-chain and Nest module prefixes.
func RouterPrefixForRoute(c Contract, f RouterFacts, selfPrefix, chainPrefix, modulePrefix func(string) string) string {
	return routerPrefixForRoute(c, f, selfPrefix, chainPrefix, modulePrefix, joinPaths)
}

func routerPrefixForRoute(c Contract, f RouterFacts, selfPrefix, chainPrefix, modulePrefix func(string) string, join func(...string) string) string {
	framework, _ := c.Meta["framework"].(string)
	line := f.lineFacts(c.Line)
	sharedKey, _ := routerSharedKey(framework, f, line)
	switch framework {
	case "fastapi/flask", "flask", "express":
		varName := sharedKey
		if varName == "" {
			return ""
		}
		mount := chainPrefix(varName)
		self := ""
		if framework == "fastapi/flask" || framework == "flask" {
			self = selfPrefix(varName)
		}
		return join(mount, self)
	case "gin/echo/chi", "fiber", "vapor":
		// gin RouterGroup / Vapor route-group chain: the route's group var
		// carries its own .Group / .grouped prefix, parents contribute theirs
		// via the mount chain.
		varName := sharedKey
		mount, self := "", ""
		if varName != "" {
			mount = chainPrefix(varName)
			self = selfPrefix(varName)
		}
		if framework == "vapor" {
			// Vapor's closure-block group form `app.group("api") { ... }`
			// binds no group var, so its prefix is recovered by balancing
			// braces upward from the route line over the enclosing blocks.
			closure := line.VaporPrefix
			joined := join(closure, mount, self)
			if joined != "" {
				return joined
			}
			if varName == "" {
				return ""
			}
		}
		return join(mount, self)
	case "axum":
		// axum: the route's router var is mounted under a .nest prefix.
		varName := sharedKey
		if varName == "" {
			return ""
		}
		return chainPrefix(varName)
	case "actix":
		// actix: a route's enclosing config function is mounted under a
		// web::scope(...) prefix (possibly in another file). Single-file
		// inline scopes are already joined by the extractor, so this only
		// adds the cross-file scope-config mount prefix.
		fnName := sharedKey
		if fnName == "" {
			return ""
		}
		return chainPrefix(fnName)
	case "nestjs":
		// Class-level @Controller('cats') prefix, found by scanning
		// upward from the route line for the nearest preceding
		// decorator in the same file, prefixed by the cross-module
		// RouterModule mount path of the controller's module (if any).
		ctrlPrefix := line.NestPrefix
		if mp := modulePrefix(sharedKey); mp != "" {
			return join(mp, ctrlPrefix)
		}
		return ctrlPrefix
	case "spring":
		return line.SpringPrefix
	case "rails":
		return line.RailsPrefix
	case "laravel":
		return line.LaravelPrefix
	}
	return ""
}

// lastPathSeg returns the final `::`-separated segment of a Rust path, e.g.
// "users::routes" -> "routes", "routes" -> "routes".
func lastPathSeg(ref string) string {
	if i := strings.LastIndex(ref, "::"); i >= 0 {
		return ref[i+2:]
	}
	return ref
}

// railsLineOpensBlock reports whether a Ruby routes line opens a do-block
// (namespace / resources / scope / draw).
func railsLineOpensBlock(trimmed string) bool {
	return strings.HasSuffix(trimmed, " do") ||
		strings.HasSuffix(trimmed, "do") && strings.Contains(trimmed, " do") ||
		strings.Contains(trimmed, " do |") ||
		strings.Contains(trimmed, " do;")
}

// receiverOfInclude returns the receiver variable in front of an
// `.include_router(` call given the matched fragment, e.g. for
// `parent.include_router(child, ...)` returns "parent". Returns "" for
// a bare `include_router(...)` (an imported function call with no
// receiver) — those default to the implicit app and don't chain.
func receiverOfInclude(text, fragment string) string {
	i := strings.Index(text, fragment)
	if i <= 0 {
		return ""
	}
	// Walk backwards over the receiver expression: <recv>.include_router
	j := i
	// Skip a leading '.' if the fragment started at include_router.
	if j > 0 && text[j-1] == '.' {
		j--
	}
	end := j
	for j > 0 {
		ch := text[j-1]
		if isIdentByte(ch) || ch == '.' {
			j--
			continue
		}
		break
	}
	recv := text[j:end]
	return lastAttr(recv)
}

func isIdentByte(b byte) bool {
	return b == '_' ||
		(b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9')
}

// lastAttr returns the final attribute of a dotted reference, e.g.
// "users.router" -> "router", "router" -> "router".
func lastAttr(ref string) string {
	if i := strings.LastIndex(ref, "."); i >= 0 {
		return ref[i+1:]
	}
	return ref
}

// cloneMeta returns a shallow copy of a contract Meta map so a rewrite
// doesn't mutate the map still aliased by the registry's other indexes.
func cloneMeta(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// cleanPrefix normalises a raw prefix string: trims surrounding
// whitespace, drops a trailing slash, and ensures it is either empty or
// starts with a slash. "/api/" -> "/api"; "api" -> "/api"; "" -> "".
func cleanPrefix(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "/" {
		return ""
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	p = strings.TrimRight(p, "/")
	return p
}

// joinPaths concatenates path segments, skipping empties and collapsing
// duplicate slashes. joinPaths("/api", "/users", "/{id}") ->
// "/api/users/{id}"; joinPaths("", "/users") -> "/users".
func joinPaths(parts ...string) string {
	var b strings.Builder
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		p = strings.TrimRight(p, "/")
		b.WriteString(p)
	}
	if b.Len() == 0 {
		return ""
	}
	return b.String()
}

// RouterFactKind identifies a shared fact's merge policy across files.
type RouterFactKind uint8

const (
	RouterSelfPrefix RouterFactKind = iota
	RouterMountPrefix
	RouterMountParent
	RouterModulePrefix
	RouterControllerModule
)

// RouterFactMerge decides whether to store value or mark a conflict. The caller
// visits files in path order and retains any conflict from earlier files.
func RouterFactMerge(kind RouterFactKind, prior string, found bool, value string) (write, conflict bool) {
	if !found || kind == RouterModulePrefix {
		return true, false
	}
	switch kind {
	case RouterSelfPrefix:
		return prior == "" && value != "", prior != "" && value != "" && prior != value
	case RouterMountPrefix:
		return false, prior != value
	default:
		return false, false // Mount parents and controller modules keep the first answer.
	}
}

func mergeRouterFactMap(kind RouterFactKind, dst map[string]string, conflicts map[string]bool, rows map[string]string) {
	for key, value := range rows {
		prior, found := dst[key]
		write, conflict := RouterFactMerge(kind, prior, found, value)
		if write {
			dst[key] = value
		}
		if conflict {
			conflicts[key] = true
		}
	}
}

// RouterMountChain follows parent includes and folds them in return order.
// A cycle contributes no further mount, but its parent self prefix still
// belongs to the frame that encountered it. check, when set, checks each
// step for a read error, cancellation or an oversized prefix.
func RouterMountChain(name string, mount, self func(string) string, parent func(string) (string, bool), check func(string) error) (string, error) {
	return routerMountChain(name, mount, self, parent, check, nil, joinPaths)
}

func routerMountChain(name string, mount, self func(string) string, parent func(string) (string, bool), check func(string) error,
	charge RebuildCharge, join func(...string) string,
) (string, error) {
	type frame struct{ parent, mount string }
	if err := charge.reserve("router mount chain", RebuildMapBytes[string, bool](0)); err != nil {
		return "", err
	}
	seen := make(map[string]bool)
	var frames []frame
	var prefix string
	for !seen[name] {
		if check != nil {
			if err := check(""); err != nil {
				return "", err
			}
		}
		if charge != nil {
			n := uint64(len(seen))
			if err := charge("router mount chain", RebuildMapBytes[string, bool](n+1)-RebuildMapBytes[string, bool](n)); err != nil {
				return "", err
			}
		}
		seen[name] = true
		direct := mount(name)
		next, ok := parent(name)
		if !ok {
			prefix = direct
			break
		}
		if err := charge.reserve("router mount frame", RebuildAppendBytes[frame](1)); err != nil {
			return "", err
		}
		frames = append(frames, frame{parent: next, mount: direct})
		name = next
	}
	if check != nil {
		if err := check(prefix); err != nil {
			return "", err
		}
	}
	for i := len(frames) - 1; i >= 0; i-- {
		step := frames[i]
		prefix = join(prefix, self(step.parent), step.mount)
		if check != nil {
			if err := check(prefix); err != nil {
				return "", err
			}
		}
	}
	return prefix, nil
}

// RouterFileCensus reports whether the native scanner reads the file without a route.
func RouterFileCensus(path, lang string) bool {
	switch lang {
	case "python", "typescript", "javascript":
		return true
	}
	switch filepath.Ext(path) {
	case ".py", ".ts", ".tsx", ".js", ".jsx":
		return true
	}
	return false
}

// RouterFactsRequired is the native router census plus unresolved Go-route
// candidates that a checked parse receipt must carry until link-time filtering.
func RouterFactsRequired(path, lang string, records []Contract, questions []EndpointContractQuestion) bool {
	if RouterFileCensus(path, lang) {
		return true
	}
	// Outside the unconditional scanner census, the legacy pass only reads
	// source belonging to an HTTP route. An unrelated Go/Java/etc. unit must
	// retain its normal content-only proof across comment and body saves.
	for _, record := range records {
		if record.Type == ContractHTTP {
			switch record.Meta["framework"] {
			case "fastapi/flask", "flask", "express", "nestjs", "gin/echo/chi", "spring", "rails", "laravel", "axum", "fiber", "vapor", "actix":
				return true
			}
		}
	}
	for _, q := range questions {
		if q.Kind == EndpointGoRoute {
			return true
		}
	}
	return false
}
