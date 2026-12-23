package main

import (
	"context"
	"os"

	_ "github.com/MichaelKinsy/PiG/ai/all"
	"github.com/MichaelKinsy/PiG/coding/cli"
	_ "github.com/MichaelKinsy/PiG/coding/extension/host/lispcell" // builds Lisp extensions, which an embedding program of the extension host does not
	"github.com/MichaelKinsy/PiG/coding/memoryext"
	"github.com/MichaelKinsy/PiG/coding/micropiext"
	"github.com/MichaelKinsy/PiG/internal/codingagent"
)

func main() {
	// µPi: standalone `upi memory <cmd>` CLI (human-only review/governance outside interactive sessions).
	if len(os.Args) >= 2 && os.Args[1] == "memory" {
		os.Exit(memoryext.RunCLI(context.Background(), "", os.Args[2:], os.Stdout, os.Stderr))
	}
	// µPi: standalone `upi clip-serve` local clipboard bridge for pasting images over SSH (`ssh -R 4178:127.0.0.1:4178`).
	if len(os.Args) >= 2 && os.Args[1] == "clip-serve" {
		os.Exit(codingagent.RunClipServeCLI(context.Background(), os.Args[2:], os.Stdout, os.Stderr))
	}
	// µPi: register native built-in subagents, workflows & opt-in memory extensions (disableable via -builtin:* / --no-extensions)
	// and enable the µPi Obsidian & Gold TUIOS Deck UI by default.
	cli.Main(os.Args[1:], &cli.MainOptions{
		ExtensionFactories: micropiext.BuiltInExtensions(),
		MicroPiUI:          true,
	})
}
