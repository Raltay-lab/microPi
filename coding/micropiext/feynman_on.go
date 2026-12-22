//go:build !pig_strip_feynman

package micropiext

import (
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/coding/feynmanext"
	"github.com/MichaelKinsy/PiG/internal/pigstrip"
)

// µPi: feynman built-in extension registration, omitted when stripped at runtime or via -tags pig_strip_feynman.
func feynmanBuiltInNames() []string {
	if pigstrip.Has(pigstrip.ListExtensions, feynmanext.ExtensionName) {
		return nil
	}
	return []string{feynmanext.ExtensionName}
}

func feynmanBuiltInExtensions() []extension.InlineExtension {
	if pigstrip.Has(pigstrip.ListExtensions, feynmanext.ExtensionName) {
		return nil
	}
	return []extension.InlineExtension{feynmanext.InlineExtension()}
}
