// Disposable R53 minicorpus test. Add checked native receipts before CI.
package indexer

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const w3R53MiniNativeDir = "testdata/w3-r53-minicorpus-native"

func TestW3R53MinicorpusProduct(t *testing.T) {
	groups := w3R53MiniFixtureNames(t)
	var transfer struct {
		Schema string            `json:"schema"`
		Phase  string            `json:"phase"`
		Files  map[string]string `json:"files"`
	}
	stamp, err := os.ReadFile(w3R53MiniNativeDir + ".sha256")
	require.NoError(t, err, "bind verified native CI receipts before Product CI")
	raw := w3R53MiniReadJSON(t, filepath.Join(w3R53MiniNativeDir, "transfer.json"), &transfer)
	require.Equal(t, strings.TrimSpace(string(stamp)), fmt.Sprintf("%x", sha256.Sum256(raw)))
	require.Equal(t, "w3-bplus-ci-fixture-transfer/1", transfer.Schema)
	require.Equal(t, "native", transfer.Phase)
	require.Len(t, transfer.Files, len(groups)*17)

	for _, fixture := range groups {
		t.Run(fixture, func(t *testing.T) {
			root, manifest := w3R53MiniFixture(t, fixture)
			fixtureBytes, err := os.ReadFile(manifest)
			require.NoError(t, err)
			manifestSHA := fmt.Sprintf("%x", sha256.Sum256(fixtureBytes))
			dir := filepath.Join(w3R53MiniNativeDir, fixture)
			read := func(name string) []byte {
				t.Helper()
				b, err := os.ReadFile(filepath.Join(dir, name))
				require.NoError(t, err)
				require.Equal(t, transfer.Files[fixture+"/"+name], fmt.Sprintf("%x", sha256.Sum256(b)), name)
				return b
			}
			require.Equal(t, fixtureBytes, read("manifest.json"))
			sites, err := os.ReadFile(filepath.Join(w3R53MiniDir, fixture, "sites.json"))
			require.NoError(t, err)
			require.Equal(t, sites, read("sites.json"))
			observed := make(map[string][]w3R53MiniObservation, 3)
			var binary []byte
			var autoRoute string
			for _, route := range []string{"auto", "shadow", "direct"} {
				arm := "ORACLE"
				if route != "auto" {
					arm += "-" + strings.ToUpper(route)
				}
				require.NotEmpty(t, read(arm+".refs.ndjson"))
				var receipt struct {
					Corpus      string `json:"corpus"`
					Scope       string `json:"scope"`
					Commit      string `json:"commit"`
					ManifestSHA string `json:"manifest_sha256"`
					Requested   string `json:"requested_path"`
					Shadow      *bool  `json:"shadow"`
					Drained     *int   `json:"drained_edges"`
				}
				require.NoError(t, json.Unmarshal(read(arm+".native-receipt.json"), &receipt))
				require.Equal(t, w3R53MiniCorpus, receipt.Corpus)
				require.Equal(t, "supported", receipt.Scope)
				require.Equal(t, w3R53MiniCommit, receipt.Commit)
				require.Equal(t, manifestSHA, receipt.ManifestSHA)
				require.Equal(t, route, receipt.Requested)
				require.NotNil(t, receipt.Shadow)
				require.NotNil(t, receipt.Drained)
				actual := "direct"
				if *receipt.Shadow {
					actual = "shadow"
					require.Positive(t, *receipt.Drained)
				} else {
					require.Zero(t, *receipt.Drained)
				}
				if route == "auto" {
					autoRoute = actual
					binary = read(arm + ".binary.sha256")
					require.Regexp(t, `^[a-f0-9]{64}  [^\n]+\n$`, string(binary))
				} else {
					require.Equal(t, route, actual)
					require.Equal(t, binary, read(arm+".binary.sha256"))
				}
				w3R53MiniCheckAccepted(t, fixtureBytes, read(arm+".accepted-inputs.ndjson"))
				var rows []w3R53MiniObservation
				require.NoError(t, json.Unmarshal(read(arm+".json"), &rows))
				observed[route] = rows
			}

			out, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			t.Setenv("W3_ROOT", root)
			t.Setenv("W3_OUT", out)
			t.Setenv("W3_MANIFEST", manifest)
			t.Setenv("W3_CORPUS", w3R53MiniCorpus)
			t.Setenv("W3_SCOPE", "supported")
			t.Setenv("W3_PROFILE", "full")
			t.Setenv("W3_SPILL_BYTES", "1048576")
			t.Setenv("W3_PRODUCT_CHILD", "")
			w3ProductProjection(t, true)
			accepted, err := os.ReadFile(filepath.Join(out, "accepted-inputs.ndjson"))
			require.NoError(t, err)
			w3R53MiniCheckAccepted(t, fixtureBytes, accepted)
			product := w3R53MiniProject(t, fixture, map[string]string{
				"raw-admission": filepath.Join(out, "raw-admission.ndjson"),
				"after-main":    filepath.Join(out, "after-main.ndjson"),
				"publication":   filepath.Join(out, "publication.ndjson"),
			})
			w3R53ProductRawCustody(t, fixture, manifestSHA, out, product)
			auto, shadow, direct := observed["auto"], observed["shadow"], observed["direct"]
			require.Len(t, auto, len(product))
			require.Len(t, shadow, len(product))
			require.Len(t, direct, len(product))
			for i, row := range product {
				caseName := row.Site.Name + "/" + row.Cut
				t.Run(caseName, func(t *testing.T) {
					require.Equal(t, row.Site, auto[i].Site)
					require.Equal(t, row.Cut, auto[i].Cut)
					require.NotNil(t, auto[i].Rows)
					require.Equal(t, row.Site, shadow[i].Site)
					require.Equal(t, row.Site, direct[i].Site)
					require.Equal(t, row.Cut, shadow[i].Cut)
					require.Equal(t, row.Cut, direct[i].Cut)
					require.NotNil(t, shadow[i].Rows)
					require.NotNil(t, direct[i].Rows)
					status := "matches-native"
					switch {
					case !reflect.DeepEqual(shadow[i].Rows, direct[i].Rows):
						status = "native-route-disagreement"
					case !reflect.DeepEqual(shadow[i].Rows, row.Rows):
						status = "product-difference"
					case len(row.Rows) == 0:
						status = "no-rows"
					}
					evidence, err := json.Marshal(map[string]any{
						"fixture": fixture, "manifest_sha256": manifestSHA,
						"status": status, "observation": row,
						"native_shadow": shadow[i].Rows, "native_direct": direct[i].Rows,
						"native_auto": auto[i].Rows, "native_auto_route": autoRoute,
					})
					require.NoError(t, err)
					fmt.Printf("R53_MINICORPUS %s\n", evidence)
					if status == "product-difference" {
						t.Error("R53_ROW_MISMATCH: Product differs from the common Native Shadow/Direct value; see R53_MINICORPUS")
					}
				})
			}
		})
	}
}

func w3R53MiniCheckAccepted(t *testing.T, manifest, data []byte) {
	t.Helper()
	var spec w3ProductManifest
	require.NoError(t, json.Unmarshal(manifest, &spec))
	seen := make(map[string]bool)
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var row []string
		err := dec.Decode(&row)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		require.Len(t, row, 3)
		require.Equal(t, "file", row[0])
		require.Contains(t, spec.Files, row[1])
		require.Equal(t, spec.Files[row[1]], row[2], row[1])
		seen[row[1]] = true
	}
	for path := range spec.Files {
		if path != "go.mod" {
			require.True(t, seen[path], "live input not accepted: %s", path)
		}
	}
}
