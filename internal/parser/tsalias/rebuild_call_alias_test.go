package tsalias

import "testing"

func TestParseFrozenCallAliasesRefusesUnprovedConfig(t *testing.T) {
	const paths = `"paths":{"@lib/exact":["./lib/f.ts"]}`
	options := func(raw string) string { return `{"compilerOptions":{` + raw + `}}` }
	for _, tc := range []struct{ name, raw string }{
		{"malformedRoot", `[]`},
		{"malformedOptions", `{"compilerOptions":[]}`},
		{"malformedPaths", options(`"paths":[]`)},
		{"missingPaths", options(`"baseUrl":"."`)},
		{"emptyPaths", options(`"paths":{}`)},
		{"extends", `{"extends":"./base.json","compilerOptions":{` + paths + `}}`},
		{"baseURLType", options(paths + `,"baseUrl":true`)},
		{"baseURLAbsolute", options(paths + `,"baseUrl":"/lib"`)},
		{"resolutionType", options(paths + `,"moduleResolution":true`)},
		{"moduleSuffixes", options(paths + `,"moduleSuffixes":[".native", ""]`)},
		{"noResolve", options(paths + `,"noResolve":true`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseFrozenCallAliases([]byte(tc.raw)); got != nil {
				t.Fatalf("unproved config returned %+v", got)
			}
		})
	}
}

func TestFrozenCallAliasSubstitution(t *testing.T) {
	for _, tc := range []struct{ name, paths, options, spec, want string }{
		{"exactFirst", `"@lib/exact":["./lib/exact.ts"],"@lib/*":["./lib/*.ts"]`, "", "@lib/exact", "lib/exact.ts"},
		{"longestPrefix", `"@lib/*":["./short/*.ts"],"@lib/long/*":["./long/*.ts"]`, "", "@lib/long/f", "long/f.ts"},
		{"blockedExact", `"@lib/exact":true,"@lib/*":["./lib/*.ts"]`, "", "@lib/exact", ""},
		{"prefixMismatch", `"@old/*":["./wrong/*.ts"],"@*":["./lib/*.ts"]`, "", "@new/f", "lib/new/f.ts"},
		{"suffixMismatch", `"@lib/*/tail":["./wrong/*.ts"],"@*":["./lib/*.ts"]`, "", "@lib/f", "lib/lib/f.ts"},
		{"overlappingPrefixAndSuffix", `"aba*ba":["./wrong/*.ts"],"*":["./lib/*.ts"]`, "", "aba", "lib/aba.ts"},
		{"equalRank", `"@lib/*":["./lib/*.ts"],"@lib/*/tail":["./other/*.ts"]`, "", "@lib/f/tail", ""},
		{"emptyCaptureFixedTarget", `"pkg*":["./lib/f.ts"]`, "", "pkg", "lib/f.ts"},
		{"unrootedWithoutBase", `"x":["lib/f.ts"]`, "", "x", ""},
		{"baseURL", `"x":["f.ts"]`, `,"baseUrl":"lib"`, "x", "lib/f.ts"},
		{"unsafeTemplate", `"x":["./lib/f\\.ts"]`, "", "x", ""},
		{"unsafeExpansion", `"x/*":["./lib/*.ts"]`, "", "x/f\\g", ""},
		{"exactStar", `"x":["./lib/*.ts"]`, "", "x", ""},
		{"multipleTargetStars", `"x/*":["./lib/*/*.ts"]`, "", "x/f", ""},
		{"leftoverStar", `"x/*":["./lib/*.ts"]`, "", "x/f*", ""},
		{"trailingSlash", `"x":["./lib/"]`, `,"moduleResolution":"Bundler"`, "x", ""},
		{"checkoutRoot", `"x":["./lib/.."]`, `,"moduleResolution":"Bundler"`, "x", ""},
		{"escape", `"x":["../f.ts"]`, "", "x", ""},
		{"nodeExtensionless", `"x":["./lib/f"]`, `,"moduleResolution":"Node16"`, "x", ""},
		{"bundlerExtensionless", `"x":["./lib/f"]`, `,"moduleResolution":"Bundler"`, "x", "lib/f"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proof := ParseFrozenCallAliases([]byte(`{"compilerOptions":{"paths":{` + tc.paths + `}` + tc.options + `}}`))
			if proof == nil {
				t.Fatal("expected a proof payload even when the winning substitution must be withheld")
			}
			attempts := 1
			if tc.name == "equalRank" {
				attempts = 64 // exercise both map iteration orders
			}
			for range attempts {
				if got := proof.Substitution(tc.spec); got != tc.want {
					t.Fatalf("Substitution(%q) = %q, want %q", tc.spec, got, tc.want)
				}
			}
		})
	}
}
