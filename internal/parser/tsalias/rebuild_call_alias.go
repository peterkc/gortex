package tsalias

import (
	"encoding/json"
	"path"
	"strings"
)

// FrozenCallAliases certifies that a root config has no extends. Keys with
// unsupported substitutions are retained with an empty value so an exact
// key never gives way to a less specific wildcard. Native never uses it.
type FrozenCallAliases struct {
	Paths         map[string]string
	BaseURL       string `json:",omitempty"`
	Extensionless bool   `json:",omitempty"`
}

// ParseFrozenCallAliases inspects the same verified JSONC bytes as the Native
// projection, before splitAlias can discard a substitution. Unsupported shapes
// give no proof rather than changing the Native payload or its errors.
func ParseFrozenCallAliases(data []byte) *FrozenCallAliases {
	var root, options, paths map[string]json.RawMessage
	if json.Unmarshal(stripJSONC(data), &root) != nil || root["extends"] != nil ||
		json.Unmarshal(root["compilerOptions"], &options) != nil || options["moduleSuffixes"] != nil || options["noResolve"] != nil ||
		json.Unmarshal(options["paths"], &paths) != nil || len(paths) == 0 {
		return nil
	}
	var baseURL, resolution string
	if raw := options["baseUrl"]; raw != nil && (json.Unmarshal(raw, &baseURL) != nil || !frozenAliasRelativeFragment(baseURL)) {
		return nil
	}
	if raw := options["moduleResolution"]; raw != nil && json.Unmarshal(raw, &resolution) != nil {
		return nil
	}
	// Extensionless substitutions are not a file probe in Node's ESM mode.
	proof := &FrozenCallAliases{Paths: make(map[string]string, len(paths)), BaseURL: baseURL, Extensionless: strings.EqualFold(resolution, "bundler")}
	for key, raw := range paths {
		proof.Paths[key] = ""
		var targets []string
		if json.Unmarshal(raw, &targets) != nil || len(targets) != 1 {
			continue
		}
		if baseURL == "" && !strings.HasPrefix(targets[0], "./") && !strings.HasPrefix(targets[0], "../") {
			continue
		}
		proof.Paths[key] = targets[0]
	}
	return proof
}

// Substitution returns a single expanded root-relative spelling, not an
// extension-stripped Native stem or a selected file. TypeScript ranks exact
// keys first, then wildcard keys by longest prefix.
func (a *FrozenCallAliases) Substitution(module string) string {
	if a == nil {
		return ""
	}
	target, exact := a.Paths[module]
	var capture string
	if !exact {
		best := -1
		for key, value := range a.Paths {
			prefix, suffix, star := strings.Cut(key, "*")
			if !star || len(module) < len(prefix)+len(suffix) ||
				!strings.HasPrefix(module, prefix) || !strings.HasSuffix(module, suffix) {
				continue
			}
			if len(prefix) > best {
				best, target = len(prefix), value
				capture = module[len(prefix) : len(module)-len(suffix)]
				if suffix != "" {
					target = "" // not the supported trailing-wildcard shape
				}
			} else if len(prefix) == best {
				target = "" // Equal-rank patterns do not prove a winner.
			}
		}
	}
	// TypeScript leaves the star literal when the capture is empty.
	if target == "" || !frozenAliasRelativeFragment(target) ||
		strings.Count(target, "*") > 1 || capture == "" && strings.Contains(target, "*") {
		return ""
	}
	expanded := strings.Replace(target, "*", capture, 1)
	if !frozenAliasRelativeFragment(a.BaseURL) || !frozenAliasRelativeFragment(expanded) || strings.ContainsRune(expanded, '*') || strings.HasSuffix(expanded, "/") {
		return ""
	}
	point := path.Join(a.BaseURL, expanded)
	if !frozenAliasPath(point) || point == "." || !a.Extensionless && path.Ext(point) == "" {
		return ""
	}
	return point
}
