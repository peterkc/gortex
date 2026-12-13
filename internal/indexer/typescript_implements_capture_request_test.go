package indexer

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

//go:embed rebuild_project_name.go
var tsCaptureProjectRecipeSource string

type tsCaptureRecipeInputs struct {
	Extractors map[string]int `json:"extractor_versions"`
	Project    int            `json:"project_recipe_version"`
}

type tsCaptureRequestEvidence struct {
	Full         string                `json:"full_sha256"`
	NonRecipe    string                `json:"non_recipe_sha256"`
	RecipeInputs tsCaptureRecipeInputs `json:"recipe_inputs"`
}

func tsCaptureBuildRequestEvidence(req rebuildBuildRequest, cfg config.IndexConfig, inputs []rebuildInput) (tsCaptureRequestEvidence, error) {
	// Read the domain version from the same source compiled into the test binary.
	// Refuse a changed or ambiguous version spelling rather than guessing.
	version := regexp.MustCompile(`"gortex/rebuild/project-name/v([0-9]+)\\x00`).FindAllStringSubmatch(tsCaptureProjectRecipeSource, 2)
	if len(version) != 1 {
		return tsCaptureRequestEvidence{}, fmt.Errorf("expected one project recipe version")
	}
	project, err := strconv.Atoi(version[0][1])
	if err != nil || project < 1 {
		return tsCaptureRequestEvidence{}, fmt.Errorf("invalid project recipe version")
	}
	full, nonRecipe, err := tsCaptureRequestDigests(req, cfg, inputs)
	return tsCaptureRequestEvidence{Full: full, NonRecipe: nonRecipe,
		RecipeInputs: tsCaptureRecipeInputs{Extractors: maps.Clone(extractorVersions), Project: project}}, err
}

func tsCaptureRequestDigests(req rebuildBuildRequest, cfg config.IndexConfig, inputs []rebuildInput) (string, string, error) {
	// Per-run fields: Root, ParseDir, Incarnation, Bounds.Dir. The lease and
	// head paths are separate transport arguments, not request fields.
	req.Root, req.ParseDir, req.Incarnation, req.Bounds.Dir = "", "", "", ""
	// Mirror the two fields filled by writeRebuildBuildRequest before encoding.
	var err error
	req.Config, err = json.Marshal(cfg)
	if err != nil {
		return "", "", err
	}
	req.Files = len(inputs)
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
	// Recipe fields: BaseRecipe, Recipes, Witness.Recipe. The request carries
	// no per-file parse keys; Witness.Input and FrozenInputs bind the intake.
	req.BaseRecipe, req.Recipes, req.Witness.Recipe = store_pebble.HeadDigest{}, nil, store_pebble.HeadDigest{}
	nonRecipe, err := hash(req)
	return full, nonRecipe, err
}

func TestTypeScriptImplementsCaptureRequest(t *testing.T) {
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
			Recipes: map[string]rebuildDigest{"typescript": {1}}, Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{1}, Input: store_pebble.HeadDigest{2}}}
		cfg := config.Default().Index
		inputs := []rebuildInput{{Path: "sample.ts", Language: "typescript", Size: 1, Content: rebuildDigest{1}}}
		full, plain, err := tsCaptureRequestDigests(req, cfg, inputs)
		require.NoError(t, err)
		next := req
		next.Root, next.ParseDir, next.Incarnation, next.Bounds.Dir = "/other", "/other/parse", "two", "/other/tmp"
		f, p, err := tsCaptureRequestDigests(next, cfg, inputs)
		require.NoError(t, err)
		require.Equal(t, full, f)
		require.Equal(t, plain, p)
		for _, change := range []func(*rebuildBuildRequest){
			func(r *rebuildBuildRequest) { r.BaseRecipe[0]++ },
			func(r *rebuildBuildRequest) { r.Recipes = map[string]rebuildDigest{"typescript": {2}} },
			func(r *rebuildBuildRequest) { r.Witness.Recipe[0]++ },
		} {
			next := req
			change(&next)
			f, p, err = tsCaptureRequestDigests(next, cfg, inputs)
			require.NoError(t, err)
			require.NotEqual(t, full, f)
			require.Equal(t, plain, p)
		}
		next = req
		next.ParseLimit++
		f, p, err = tsCaptureRequestDigests(next, cfg, inputs)
		require.NoError(t, err)
		require.NotEqual(t, full, f)
		require.NotEqual(t, plain, p)
		cfg.Workers++
		_, p, err = tsCaptureRequestDigests(req, cfg, inputs)
		require.NoError(t, err)
		require.NotEqual(t, plain, p)
		inputs[0].Path = string([]byte{0xff})
		_, p, err = tsCaptureRequestDigests(req, cfg, inputs)
		require.NoError(t, err)
		inputs[0].Path = string([]byte{0xfe})
		_, p2, err := tsCaptureRequestDigests(req, cfg, inputs)
		require.NoError(t, err)
		require.NotEqual(t, p, p2)
	})
	t.Run("receipt", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("rebuild build worker is not supported on Windows")
		}
		fixture, err := filepath.Abs(tsCaptureMixedFixtureRoot)
		require.NoError(t, err)
		capture := func(t *testing.T) tsCaptureRequestEvidence {
			out := t.TempDir()
			root := tsCaptureInitFixtureCheckout(t, fixture, tsCaptureMixedFixtureManifest)
			run := &tsCaptureRun{start: time.Now(), step: captureSetup, fatal: t.Fatal}
			tsCapture(t, run, &tsCaptureArgs{root: root, output: out, fixture: true}, tsCaptureMixedFixtureManifest)
			raw, err := os.ReadFile(filepath.Join(out, "capture.json"))
			require.NoError(t, err)
			var receipt struct {
				Request tsCaptureRequestEvidence `json:"rebuild_request"`
			}
			require.NoError(t, json.Unmarshal(raw, &receipt))
			return receipt.Request
		}
		var first, second tsCaptureRequestEvidence
		t.Run("first", func(t *testing.T) { first = capture(t) })
		t.Run("second", func(t *testing.T) { second = capture(t) })
		require.Regexp(t, `^[a-f0-9]{64}$`, first.Full)
		require.Regexp(t, `^[a-f0-9]{64}$`, first.NonRecipe)
		require.NotEmpty(t, first.RecipeInputs.Extractors)
		require.Positive(t, first.RecipeInputs.Project)
		require.Equal(t, first, second)
	})
}
