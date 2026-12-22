//go:build pig_strip_feynman

package micropiext

import (
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/pigstrip"
)

// µPi: a build with -tags pig_strip_feynman records feynman as stripped so builtin:feynman
// is filtered out silently and coding/feynmanext is not linked.
func init() { pigstrip.Strip(pigstrip.ListExtensions, "feynman") }

func feynmanBuiltInNames() []string { return nil }

func feynmanBuiltInExtensions() []extension.InlineExtension { return nil }
