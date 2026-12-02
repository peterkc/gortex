package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestW3R52D26SupportedHoldout(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		language string
		skip bool
		wantError string
	}{
		{name: "complete"},
		{name: "missing", path: ".gitignore", wantError: "effective language"},
		{name: "wrong-actual-language", path: ".gortex.yaml", language: "go", wantError: "effective language"},
		{name: "extra-held", path: "outside.json", language: "json", wantError: "unexpected held receipt"},
		{name: "same-basename", path: "foreign/package.json", language: "json", wantError: "unexpected held receipt"},
		{name: "alias", path: "bench/fixtures/di/angular/../angular/package.json", language: "json", wantError: "unexpected held receipt"},
		{name: "nonparse-was-parsed", path: "go.mod", language: "go", wantError: "nonparse support"},
		{name: "unapproved-held-skip", path: "outside.json", language: "json", skip: true, wantError: "unexpected held checked skip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := map[string]string{
				".gitignore": "gitignore",
				".gortex.yaml": "yaml",
				"bench/fixtures/di/angular/package.json": "json",
				"bench/fixtures/di/angular/tsconfig.json": "json",
				"bench/fixtures/di/nestjs/package.json": "json",
				"bench/fixtures/di/nestjs/tsconfig.json": "json",
				"main.go": "go",
			}
			var classifications map[string]rebuildClassificationFact
			switch {
			case tc.skip:
				classifications = map[string]rebuildClassificationFact{tc.path: {Language: tc.language, Size: 2, MaxFileSize: 1}}
			case tc.path == "":
			case tc.language == "":
				delete(paths, tc.path)
			default:
				paths[tc.path] = tc.language
			}
			err := w3CheckD26SupportedHoldout(classifications, &rebuildExtractorCensus{admitted: uint64(len(paths)), byPath: paths})
			if tc.wantError == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantError)
		})
	}
}
