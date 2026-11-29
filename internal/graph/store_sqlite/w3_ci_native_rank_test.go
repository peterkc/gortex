// CI-only entry points for the same native fixture and hash-bound rank queries.
package store_sqlite

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func w3CINativeRank(t *testing.T, profile string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "queries.json")
	require.NoError(t, os.WriteFile(path, []byte(w3CINativeRankQueryBytes), 0o600))
	t.Setenv("W3_OUT", t.TempDir())
	t.Setenv("W3_PROFILE_QUERIES", path)
	t.Setenv("W3_PROFILE", profile)
	TestW3NativeFourKindRank(t)
}

func TestW3CINativeRankFull(t *testing.T) {
	w3CINativeRank(t, "full")
}

func TestW3CINativeRankDefault(t *testing.T) {
	w3CINativeRank(t, "default")
}

const w3CINativeRankQueryBytes = "[\n  {\n    \"id\": \"Q01\",\n    \"text\": \"the main function in cmd/gortex/main.go and show its command dispatch neighborhood.\",\n    \"repos\": [\n      \"gortex\"\n    ],\n    \"paths\": [],\n    \"limit\": 160\n  },\n  {\n    \"id\": \"Q02\",\n    \"text\": \"the main function in cmd/gortex/main.go and show its command dispatch neighborhood.\",\n    \"repos\": [\n      \"gortex\"\n    ],\n    \"paths\": [],\n    \"limit\": 160\n  },\n  {\n    \"id\": \"Q03\",\n    \"text\": \"main\",\n    \"repos\": [\n      \"gortex\"\n    ],\n    \"paths\": [\n      \"cmd/gortex/main.go\"\n    ],\n    \"limit\": 400\n  },\n  {\n    \"id\": \"common-ctx\",\n    \"text\": \"ctx\",\n    \"repos\": [],\n    \"paths\": [],\n    \"limit\": 50\n  },\n  {\n    \"id\": \"common-path\",\n    \"text\": \"path\",\n    \"repos\": [],\n    \"paths\": [],\n    \"limit\": 50\n  },\n  {\n    \"id\": \"bm25-ctx\",\n    \"text\": \"ctx ctx\",\n    \"repos\": [],\n    \"paths\": [],\n    \"limit\": 50\n  },\n  {\n    \"id\": \"bm25-path\",\n    \"text\": \"path path\",\n    \"repos\": [],\n    \"paths\": [],\n    \"limit\": 50\n  }\n]\n"
