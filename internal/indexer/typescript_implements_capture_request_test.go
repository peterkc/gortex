package indexer

import (
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/clones"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

//go:embed rebuild_project_name.go
var tsCaptureProjectRecipeSource string

type tsCaptureRecipeInputs struct {
	Policy         rebuildParsePolicy           `json:"policy"`
	Contract       tsCaptureContractRecipe      `json:"contract"`
	DefaultVersion int                          `json:"default_version"`
	Extractors     map[string]int               `json:"extractor_versions"`
	Admitted       map[string]int               `json:"admitted_versions"`
	Capture        []int                        `json:"capture_versions"`
	Project        tsCaptureProjectRecipeInputs `json:"project"`
}

type tsCaptureContractRecipe struct {
	Versions []string `json:"versions"`
	Settings []byte   `json:"settings_event_bus_blake3"`
}

type tsCaptureProjectRecipeInputs struct {
	Domain                 string                  `json:"domain"`
	SkipPlaceholderSources bool                    `json:"skip_placeholder_sources"`
	ExternalCallsEnabled   bool                    `json:"external_calls_enabled"`
	ProvidersOff           bool                    `json:"providers_off"`
	CloneThreshold         float64                 `json:"clone_threshold"`
	FrozenInputs           store_pebble.HeadDigest `json:"frozen_inputs"`
	Name                   string                  `json:"project_name"`
}

type tsCaptureRequestEvidence struct {
	Full         string                  `json:"full_sha256"`
	NonRecipe    string                  `json:"non_recipe_sha256"`
	Root         string                  `json:"root"`
	ParseDir     string                  `json:"parse_dir"`
	ZeroedFields []string                `json:"zeroed_fields"`
	BaseRecipe   store_pebble.HeadDigest `json:"base_recipe"`
	RecipeInputs tsCaptureRecipeInputs   `json:"recipe_inputs"`
}

var tsCaptureZeroedRecipeFields = []string{"BaseRecipe", "Recipes", "Witness.Recipe"}

func tsCaptureBuildRequestEvidence(ctx context.Context, run *tsCaptureRun, wireDir string, req rebuildBuildRequest, idx *Indexer, inputs []rebuildInput) (tsCaptureRequestEvidence, error) {
	if err := writeRebuildBuildRequest(ctx, wireDir, req, idx.config, inputs); err != nil {
		return tsCaptureRequestEvidence{}, err
	}
	req, inputs, err := readRebuildBuildRequest(ctx, wireDir)
	if err != nil {
		return tsCaptureRequestEvidence{}, err
	}
	full, nonRecipe, err := tsCaptureRequestDigests(req, inputs)
	if err != nil {
		return tsCaptureRequestEvidence{}, err
	}
	recipe, err := tsCaptureRecordRecipeInputs(req, idx, inputs)
	if err != nil {
		return tsCaptureRequestEvidence{}, err
	}
	tsCaptureCheckRecordedRecipes(run, req, recipe)
	return tsCaptureRequestEvidence{Full: full, NonRecipe: nonRecipe, Root: req.Root, ParseDir: req.ParseDir,
		ZeroedFields: tsCaptureZeroedRecipeFields, BaseRecipe: req.BaseRecipe, RecipeInputs: recipe}, nil
}

func tsCaptureProjectRecipeDomain(source string) (string, error) {
	// Read the complete domain literal from the source compiled into this binary.
	match := regexp.MustCompile(`("gortex/rebuild/project-name/v([0-9]+)\\x00[^"\n]*")`).FindAllStringSubmatch(source, 2)
	if len(match) != 1 {
		return "", fmt.Errorf("expected one project recipe domain")
	}
	n, err := strconv.Atoi(match[0][2])
	if err != nil || n < 1 {
		return "", fmt.Errorf("invalid project recipe version")
	}
	return strconv.Unquote(match[0][1])
}

func tsCaptureRecordRecipeInputs(req rebuildBuildRequest, idx *Indexer, inputs []rebuildInput) (tsCaptureRecipeInputs, error) {
	domain, err := tsCaptureProjectRecipeDomain(tsCaptureProjectRecipeSource)
	if err != nil {
		return tsCaptureRecipeInputs{}, err
	}
	threshold, err := req.recipeCloneThreshold()
	if err != nil {
		return tsCaptureRecipeInputs{}, err
	}
	if threshold <= 0 {
		threshold = clones.DefaultThreshold
	}
	base, err := idx.rebuildRouteRecipe(req.Policy)
	if err != nil {
		return tsCaptureRecipeInputs{}, err
	}
	if base != req.BaseRecipe || !maps.Equal(rebuildRouteLanguageRecipes(base, inputs), req.Recipes) || req.projectRecipe(threshold) != req.Witness.Recipe {
		return tsCaptureRecipeInputs{}, fmt.Errorf("product recipe does not match worker request")
	}
	versions := make(map[string]int, len(extractorVersions))
	for lang := range extractorVersions {
		versions[lang] = extractorVersionForLang(lang)
	}
	admitted := make(map[string]int, len(req.Recipes))
	for _, input := range inputs {
		admitted[input.Language] = extractorVersionForLang(input.Language)
	}
	// The product suffix ends with BLAKE3 of the contract extraction settings
	// and effective EventBus boundaries. Record that digest and the version strings.
	suffix := idx.rebuildContractPolicy().suffix
	if len(suffix) < len(rebuildDigest{}) {
		return tsCaptureRecipeInputs{}, fmt.Errorf("invalid contract recipe suffix")
	}
	return tsCaptureRecipeInputs{
		Policy: req.Policy, DefaultVersion: extractorVersionForLang(""), Extractors: versions, Admitted: admitted,
		Contract: tsCaptureContractRecipe{
			Versions: []string{contractExtractionPolicyVersion, contractDependencyInputVersion, contracts.RecordFingerprintVersion},
			Settings: suffix[len(suffix)-len(rebuildDigest{}):],
		},
		Capture: []int{postExtractionPolicyVersion, rebuildContractCaptureVersion, rebuildStreamingCaptureVersion,
			rebuildBuiltinReceiverCaptureVersion, rebuildJSTSModuleCaptureVersion, int(store_pebble.ContractParseFactsFormat)},
		Project: tsCaptureProjectRecipeInputs{
			Domain: domain, SkipPlaceholderSources: req.SkipPlaceholderSources, ExternalCallsEnabled: req.ExternalCallsEnabled,
			ProvidersOff: req.ProvidersOff, CloneThreshold: threshold, FrozenInputs: req.Witness.FrozenInputs, Name: req.ProjectName,
		},
	}, nil
}

func tsCaptureCheckRecordedRecipes(run *tsCaptureRun, req rebuildBuildRequest, recorded tsCaptureRecipeInputs) {
	encoded, err := json.Marshal(recorded)
	if err != nil {
		run.check(false, "rebuild_request_digest")
		return
	}
	var receipt tsCaptureRecipeInputs
	err = json.Unmarshal(encoded, &receipt)
	run.check(err == nil && tsCaptureRecordedRecipesMatch(req, receipt), "rebuild_request_digest")
}

// Replay only the recorded values. These encodings mirror rebuildRouteRecipe,
// rebuildContractRecipeSuffix, rebuildRouteLanguageRecipes and projectRecipe.
// A new product input must be added to the receipt or this replay will refuse.
func tsCaptureRecordedRecipesMatch(req rebuildBuildRequest, recorded tsCaptureRecipeInputs) bool {
	var contract []byte
	for _, version := range recorded.Contract.Versions {
		contract = binary.AppendUvarint(contract, uint64(len(version)))
		contract = append(contract, version...)
	}
	contract = append(contract, recorded.Contract.Settings...)
	encoded, err := json.Marshal(struct {
		Policy          rebuildParsePolicy
		Contract        []byte
		DefaultVersion  int
		Versions        map[string]int
		CaptureVersions []int
	}{recorded.Policy, contract, recorded.DefaultVersion, recorded.Extractors, recorded.Capture})
	if err != nil {
		return false
	}
	base := store_pebble.HeadDigest(blake3.Sum256(encoded))
	if base != req.BaseRecipe {
		return false
	}
	recipes := make(map[string]rebuildDigest, len(recorded.Admitted))
	for lang, version := range recorded.Admitted {
		recipes[lang] = blake3.Sum256(append(base[:], (lang + "\x00" + strconv.Itoa(version))...))
	}
	if !maps.Equal(recipes, req.Recipes) {
		return false
	}
	project := recorded.Project
	data := []byte(project.Domain)
	for _, on := range []bool{project.SkipPlaceholderSources, project.ExternalCallsEnabled} {
		if on {
			data = append(data, 1)
		} else {
			data = append(data, 0)
		}
	}
	if project.ProvidersOff {
		data = append(data, "semantic:off\x00resolver-lsp:off\x00"...)
	}
	data = binary.BigEndian.AppendUint64(data, math.Float64bits(project.CloneThreshold))
	data = append(data, project.FrozenInputs[:]...)
	data = append(data, base[:]...)
	data = append(data, project.Name...)
	return store_pebble.HeadDigest(blake3.Sum256(data)) == req.Witness.Recipe
}

func tsCaptureRequestDigests(req rebuildBuildRequest, inputs []rebuildInput) (string, string, error) {
	// Protect literal Git path bytes from JSON's invalid UTF-8 replacement.
	type literalInput struct {
		rebuildInput
		Path []byte
	}
	ordered := make([]literalInput, 0, len(inputs))
	for _, input := range inputs {
		ordered = append(ordered, literalInput{rebuildInput: input, Path: []byte(input.Path)})
	}
	hash := func(req rebuildBuildRequest) (string, error) {
		data, err := json.Marshal(struct {
			Request rebuildBuildRequest
			Inputs  []literalInput
		}{req, ordered})
		if err != nil {
			return "", err
		}
		return tsCaptureSHA(data), nil
	}
	full, err := hash(req)
	if err != nil {
		return "", "", err
	}
	// Keep this in sync with tsCaptureZeroedRecipeFields.
	req.BaseRecipe, req.Recipes, req.Witness.Recipe = store_pebble.HeadDigest{}, nil, store_pebble.HeadDigest{}
	nonRecipe, err := hash(req)
	return full, nonRecipe, err
}

// tsCaptureMutateLeaves changes one field at a time without sharing a modified
// pointer, slice, or map with the original. Digests and byte blobs are single
// values; for other collections, visit each entry (add one to an empty slice).
func tsCaptureMutateLeaves(t *testing.T, path string, v reflect.Value, visit func(string, reflect.Value)) {
	t.Helper()
	next := reflect.New(v.Type()).Elem()
	next.Set(v)
	switch v.Kind() {
	case reflect.Struct:
		for i := range v.NumField() {
			f := v.Type().Field(i)
			require.True(t, f.IsExported(), "unhandled field %s%s", path, f.Name)
			child := f.Name
			if path != "" {
				child = path + "." + child
			}
			tsCaptureMutateLeaves(t, child, v.Field(i), func(name string, changed reflect.Value) {
				next.Field(i).Set(changed)
				visit(name, next)
				next.Field(i).Set(v.Field(i))
			})
		}
	case reflect.Pointer:
		target := v.Elem()
		if v.IsNil() {
			target = reflect.Zero(v.Type().Elem())
		}
		tsCaptureMutateLeaves(t, path, target, func(name string, changed reflect.Value) {
			next.Set(reflect.New(target.Type()))
			next.Elem().Set(changed)
			visit(name, next)
		})
	case reflect.Map:
		require.Equal(t, reflect.String, v.Type().Key().Kind(), "unhandled map key at %s", path)
		keys := v.MapKeys()
		require.NotEmpty(t, keys, "seed the map at %s", path)
		slices.SortFunc(keys, func(a, b reflect.Value) int { return strings.Compare(a.String(), b.String()) })
		for _, key := range keys {
			tsCaptureMutateLeaves(t, path+"["+key.String()+"]", v.MapIndex(key), func(name string, changed reflect.Value) {
				next.Set(reflect.MakeMap(v.Type()))
				for _, original := range keys {
					next.SetMapIndex(original, v.MapIndex(original))
				}
				next.SetMapIndex(key, changed)
				visit(name, next)
			})
		}
	case reflect.Slice:
		next.Set(reflect.MakeSlice(v.Type(), max(1, v.Len()), max(1, v.Len())))
		reflect.Copy(next, v)
		if v.Type().Elem().Kind() == reflect.Uint8 {
			next.Index(0).SetUint(next.Index(0).Uint() ^ 1)
			visit(path, next)
			return
		}
		for i := range next.Len() {
			item := reflect.New(v.Type().Elem()).Elem()
			item.Set(next.Index(i))
			tsCaptureMutateLeaves(t, fmt.Sprintf("%s[%d]", path, i), item, func(name string, changed reflect.Value) {
				next.Index(i).Set(changed)
				visit(name, next)
				next.Index(i).Set(item)
			})
		}
	case reflect.Array:
		require.Equal(t, reflect.Uint8, v.Type().Elem().Kind(), "unhandled array at %s", path)
		next.Index(0).SetUint(v.Index(0).Uint() ^ 2)
		visit(path, next)
	default:
		switch v.Kind() {
		case reflect.Bool:
			next.SetBool(!v.Bool())
		case reflect.String:
			next.SetString(v.String() + "-changed")
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			next.SetInt(v.Int() ^ 1)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			next.SetUint(v.Uint() ^ 1)
		case reflect.Float64:
			next.SetFloat(v.Float() + 1)
		default:
			t.Fatalf("unhandled field %s of type %s", path, v.Type())
		}
		visit(path, next)
	}
}

func TestTypeScriptImplementsCaptureRequest(t *testing.T) {
	t.Run("project_domain", func(t *testing.T) {
		const literal = `"gortex/rebuild/project-name/v25\x00tracked-set:0\x00dependency-exports:ABSENT\x00"`
		domain, err := tsCaptureProjectRecipeDomain(literal)
		require.NoError(t, err)
		require.Equal(t, "gortex/rebuild/project-name/v25\x00tracked-set:0\x00dependency-exports:ABSENT\x00", domain)
		for _, tc := range []struct{ name, input string }{
			{"missing", "no domain"},
			{"ambiguous", literal + "\n" + literal},
			{"nonpositive", strings.Replace(literal, "/v25", "/v0", 1)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := tsCaptureProjectRecipeDomain(tc.input)
				require.Error(t, err)
			})
		}
	})
	t.Run("recorded_inputs", func(t *testing.T) {
		idx := &Indexer{config: config.Default().Index}
		req := rebuildBuildRequest{ProjectName: "example", ProvidersOff: true, SkipPlaceholderSources: true}
		req.Witness.FrozenInputs[0] = 1
		base, err := idx.rebuildRouteRecipe(req.Policy)
		require.NoError(t, err)
		req.BaseRecipe = base
		inputs := []rebuildInput{{Language: "typescript"}, {Language: "not-in-base-version-map"}}
		req.Recipes = rebuildRouteLanguageRecipes(base, inputs)
		req.Witness.Recipe = req.projectRecipe(0)
		recorded, err := tsCaptureRecordRecipeInputs(req, idx, inputs)
		require.NoError(t, err)
		require.Equal(t, clones.DefaultThreshold, recorded.Project.CloneThreshold)
		require.Equal(t, extractorVersionForLang(""), recorded.Admitted["not-in-base-version-map"])
		check := func(recorded tsCaptureRecipeInputs) []string {
			var lines []string
			run := &tsCaptureRun{start: time.Now(), step: captureSelected, fatal: func(args ...any) {
				lines = append(lines, fmt.Sprint(args...))
			}}
			tsCaptureCheckRecordedRecipes(run, req, recorded)
			return lines
		}
		require.Empty(t, check(recorded))
		mustRefuse := func(t *testing.T, changed tsCaptureRecipeInputs) {
			t.Helper()
			lines := check(changed)
			require.Len(t, lines, 1)
			require.Regexp(t, `^AC106-REFUSE rebuild_request_digest step=rebuild_selected elapsed=[0-9]{1,5}\.[0-9]{6}$`, lines[0])
		}
		tsCaptureMutateLeaves(t, "", reflect.ValueOf(recorded), func(name string, changed reflect.Value) {
			t.Run(name, func(t *testing.T) { mustRefuse(t, changed.Interface().(tsCaptureRecipeInputs)) })
		})
		t.Run("omitted_contract_digest", func(t *testing.T) {
			changed := recorded
			changed.Contract.Settings = nil
			mustRefuse(t, changed)
		})
	})
	t.Run("field_coverage", func(t *testing.T) {
		// Pin the types that feed the digest, including nested structs. Adding a
		// field requires an explicit digest review even if JSON includes it by default.
		var fields []string
		var visit func(string, reflect.Type, map[reflect.Type]bool)
		visit = func(path string, typ reflect.Type, ancestors map[reflect.Type]bool) {
			switch typ.Kind() {
			case reflect.Array, reflect.Slice, reflect.Pointer, reflect.Map:
				visit(path, typ.Elem(), ancestors)
			case reflect.Struct:
				if ancestors[typ] {
					return
				}
				ancestors[typ] = true
				defer delete(ancestors, typ)
				for i := range typ.NumField() {
					field := typ.Field(i)
					child := path + "." + field.Name
					fields = append(fields, fmt.Sprintf("%s %s %q %t", child, field.Type, field.Tag.Get("json"), field.IsExported()))
					visit(child, field.Type, ancestors)
				}
			}
		}
		visit("request", reflect.TypeFor[rebuildBuildRequest](), map[reflect.Type]bool{})
		visit("input", reflect.TypeFor[rebuildInput](), map[reflect.Type]bool{})
		visit("config", reflect.TypeFor[config.IndexConfig](), map[reflect.Type]bool{})
		require.Equal(t, "1a46f16de50066f7f4de00ba3213295d1741c12a1e847cdf64676d770dcd701e", tsCaptureSHA([]byte(strings.Join(fields, "\n"))), "review request digest coverage after a field change")
	})
	t.Run("digest", func(t *testing.T) {
		req := rebuildBuildRequest{Root: "/checkout", ParseDir: "/parse", Incarnation: "one", ParseLimit: 100, BaseRecipe: store_pebble.HeadDigest{1},
			Recipes: map[string]rebuildDigest{"typescript": {1}, "javascript": {1}}, Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{1}, Input: store_pebble.HeadDigest{2}}}
		req.Config = []byte(`{"workers":1}`)
		inputs := []rebuildInput{{Path: "sample.ts", Language: "typescript", Size: 1, Content: rebuildDigest{1}}}
		full, plain, err := tsCaptureRequestDigests(req, inputs)
		require.NoError(t, err)
		tsCaptureMutateLeaves(t, "", reflect.ValueOf(req), func(name string, changed reflect.Value) {
			t.Run(name, func(t *testing.T) {
				f, p, err := tsCaptureRequestDigests(changed.Interface().(rebuildBuildRequest), inputs)
				require.NoError(t, err)
				require.NotEqual(t, full, f)
				if name == "BaseRecipe" || name == "Witness.Recipe" || strings.HasPrefix(name, "Recipes[") {
					require.Equal(t, plain, p)
				} else {
					require.NotEqual(t, plain, p)
				}
			})
		})
		inputs[0].Path = string([]byte{0xff})
		_, p, err := tsCaptureRequestDigests(req, inputs)
		require.NoError(t, err)
		inputs[0].Path = string([]byte{0xfe})
		_, p2, err := tsCaptureRequestDigests(req, inputs)
		require.NoError(t, err)
		require.NotEqual(t, p, p2)
	})
	t.Run("receipt", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("rebuild build worker is not supported on Windows")
		}
		fixture, err := filepath.Abs(tsCaptureMixedFixtureRoot)
		require.NoError(t, err)
		root := tsCaptureInitFixtureCheckout(t, fixture, tsCaptureMixedFixtureManifest)
		realRoot, err := filepath.EvalSymlinks(root)
		require.NoError(t, err)
		parseDir := filepath.Join(filepath.Dir(realRoot), "capture-parse")
		capture := func(t *testing.T) tsCaptureRequestEvidence {
			out := t.TempDir()
			run := &tsCaptureRun{start: time.Now(), step: captureSetup, fatal: t.Fatal}
			tsCapture(t, run, &tsCaptureArgs{root: root, output: out, fixture: true}, tsCaptureMixedFixtureManifest)
			raw, err := os.ReadFile(filepath.Join(out, "capture.json"))
			require.NoError(t, err)
			var receipt struct {
				Request tsCaptureRequestEvidence `json:"rebuild_request"`
			}
			require.NoError(t, json.Unmarshal(raw, &receipt))
			_, err = os.Lstat(parseDir)
			require.ErrorIs(t, err, os.ErrNotExist)
			return receipt.Request
		}
		var first, second tsCaptureRequestEvidence
		t.Run("first", func(t *testing.T) { first = capture(t) })
		t.Run("second", func(t *testing.T) { second = capture(t) })
		require.Regexp(t, `^[a-f0-9]{64}$`, first.Full)
		require.Regexp(t, `^[a-f0-9]{64}$`, first.NonRecipe)
		require.NotEmpty(t, first.RecipeInputs.Extractors)
		require.NotEmpty(t, first.RecipeInputs.Project.Domain)
		require.Equal(t, tsCaptureZeroedRecipeFields, first.ZeroedFields)
		require.Equal(t, realRoot, first.Root)
		require.Equal(t, parseDir, first.ParseDir)
		require.Equal(t, first, second)
	})
}
