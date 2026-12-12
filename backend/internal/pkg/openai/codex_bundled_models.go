package openai

import (
	"embed"
	"encoding/json"
	"io/fs"
	"maps"
	"sort"
	"strings"
	"sync"
)

//go:embed codex_*.json
var bundledCodexManifestFS embed.FS

var (
	bundledCodexMinimalClientVersionsOnce sync.Once
	bundledCodexMinimalClientVersions     map[string]string
)

func loadBundledCodexMinimalClientVersions() {
	entries, err := fs.Glob(bundledCodexManifestFS, "codex_*.json")
	if err != nil {
		panic(err)
	}
	sort.Strings(entries)
	versions := make(map[string]string, len(entries))
	for _, name := range entries {
		raw, readErr := bundledCodexManifestFS.ReadFile(name)
		if readErr != nil {
			panic(readErr)
		}
		var meta struct {
			Slug                 string `json:"slug"`
			MinimalClientVersion string `json:"minimal_client_version"`
		}
		if err := json.Unmarshal(raw, &meta); err != nil {
			panic(err)
		}
		slug := strings.TrimSpace(meta.Slug)
		minVer := strings.TrimSpace(meta.MinimalClientVersion)
		if slug != "" && minVer != "" {
			versions[slug] = minVer
		}
	}
	bundledCodexMinimalClientVersions = versions
}

// BundledCodexModelMinimalClientVersions returns a copy of every embedded Codex
// model descriptor's declared minimal_client_version keyed by official model slug.
func BundledCodexModelMinimalClientVersions() map[string]string {
	bundledCodexMinimalClientVersionsOnce.Do(loadBundledCodexMinimalClientVersions)
	return maps.Clone(bundledCodexMinimalClientVersions)
}

// BundledCodexMinimalClientVersion returns the bundled minimal_client_version
// for a Codex model ID or local effort/compact alias, or empty string when none
// is declared in the embedded descriptors.
func BundledCodexMinimalClientVersion(model string) string {
	bundledCodexMinimalClientVersionsOnce.Do(loadBundledCodexMinimalClientVersions)
	canonical := CanonicalizeOpenAIModelAliasSpelling(model)
	if canonical == "" {
		return ""
	}
	if version, ok := bundledCodexMinimalClientVersions[canonical]; ok {
		return version
	}
	for candidate := canonical; ; {
		next, ok := stripTrailingCodexAliasToken(candidate)
		if !ok {
			break
		}
		if version, exists := bundledCodexMinimalClientVersions[next]; exists {
			return version
		}
		candidate = next
	}
	if id := GPT62ModelID(canonical); id != "" {
		return bundledCodexMinimalClientVersions[id]
	}
	switch {
	case IsGPT61SolModelSpelling(canonical):
		return bundledCodexMinimalClientVersions["gpt-6.1-sol"]
	case IsGPT61TerraModelSpelling(canonical):
		return bundledCodexMinimalClientVersions["gpt-6.1-terra"]
	default:
		return ""
	}
}

func stripTrailingCodexAliasToken(model string) (string, bool) {
	if base, ok := strings.CutSuffix(model, "-openai-compact"); ok && base != "" {
		return base, true
	}
	if len(model) > 11 && model[len(model)-11] == '-' && isBundledCodexDateSuffix(model[len(model)-10:]) {
		return model[:len(model)-11], true
	}
	idx := strings.LastIndexByte(model, '-')
	if idx <= 0 || idx >= len(model)-1 {
		return "", false
	}
	switch model[idx+1:] {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max", "persistent":
		return model[:idx], true
	default:
		return "", false
	}
}

func isBundledCodexDateSuffix(suffix string) bool {
	if len(suffix) != 10 || suffix[4] != '-' || suffix[7] != '-' {
		return false
	}
	for i := 0; i < len(suffix); i++ {
		if i == 4 || i == 7 {
			continue
		}
		if suffix[i] < '0' || suffix[i] > '9' {
			return false
		}
	}
	return true
}
