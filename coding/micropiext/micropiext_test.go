package micropiext

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/MichaelKinsy/PiG/internal/pigstrip"
)

// µPi: guards BuiltInExtensions (stock PiG + microPi) and `-builtin:<name>` opt-out resolution for DesktopResourceLoaderOptions.
func TestDesktopResourceLoaderOptionsHonorsDisablePatterns(t *testing.T) {
	cwd := t.TempDir()
	agentDir := t.TempDir()

	opts := DesktopResourceLoaderOptions(cwd, agentDir)
	wantBuiltins := []string{"builtin:mcp", "builtin:subagents", "builtin:workflows", "builtin:memory", "builtin:fastxiv", "builtin:ollama-cloud", "builtin:websearch"}
	// µPi: builtin:feynman is included unless stripped via -tags pig_strip_feynman.
	if !pigstrip.Has(pigstrip.ListExtensions, "feynman") {
		wantBuiltins = append(wantBuiltins, "builtin:feynman")
	}
	for _, want := range wantBuiltins {
		if !slices.Contains(opts.AdditionalExtensionPaths, want) {
			t.Fatalf("default paths %v missing %q", opts.AdditionalExtensionPaths, want)
		}
	}
	if pigstrip.Has(pigstrip.ListExtensions, "feynman") && slices.Contains(opts.AdditionalExtensionPaths, "builtin:feynman") {
		t.Fatalf("expected stripped builtin:feynman to be omitted, got %v", opts.AdditionalExtensionPaths)
	}
	if len(opts.ExtensionFactories) != len(opts.AdditionalExtensionPaths) {
		t.Fatalf("factories=%d != paths=%d", len(opts.ExtensionFactories), len(opts.AdditionalExtensionPaths))
	}

	// Disable builtin:workflows via settings.json exclusion pattern.
	settings := `{"extensions": ["-builtin:workflows"]}`
	if err := os.WriteFile(filepath.Join(agentDir, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
	opts2 := DesktopResourceLoaderOptions(cwd, agentDir)
	if slices.Contains(opts2.AdditionalExtensionPaths, "builtin:workflows") {
		t.Fatalf("expected builtin:workflows to be filtered out, got %v", opts2.AdditionalExtensionPaths)
	}
	if !slices.Contains(opts2.AdditionalExtensionPaths, "builtin:subagents") || !slices.Contains(opts2.AdditionalExtensionPaths, "builtin:mcp") {
		t.Fatalf("expected remaining builtins to stay enabled, got %v", opts2.AdditionalExtensionPaths)
	}
}
