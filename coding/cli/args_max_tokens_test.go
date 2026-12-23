// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
)

func TestParseArgsMaxTokens(t *testing.T) {
	cases := []struct {
		args    []string
		want    int
		wantSet bool
		wantErr bool
	}{
		{[]string{}, 0, false, false},
		{[]string{"--max-tokens", "4000000"}, 4_000_000, true, false},
		{[]string{"--max-tokens", "4M"}, 4_000_000, true, false},
		{[]string{"--max-tokens", "4m"}, 4_000_000, true, false},
		{[]string{"--max-tokens", "500k"}, 500_000, true, false},
		{[]string{"--max-tokens=4_000_000"}, 4_000_000, true, false},
		{[]string{"--max-tokens", "0"}, 0, true, false},
		{[]string{"--max-tokens", "bogus"}, 0, false, true},
		{[]string{"--max-tokens=-5k"}, 0, false, true},
		{[]string{"--max-tokens"}, 0, false, true},
	}
	for _, tc := range cases {
		flags := parseArgs(tc.args)
		if flags.MaxTokens != tc.want || flags.maxTokensSet != tc.wantSet {
			t.Errorf("%v: got (MaxTokens=%d, set=%v), want (%d, %v)", tc.args, flags.MaxTokens, flags.maxTokensSet, tc.want, tc.wantSet)
		}
		hasErr := false
		for _, d := range flags.Diagnostics {
			if d.Type == "error" && strings.Contains(d.Message, "--max-tokens") {
				hasErr = true
			}
		}
		if hasErr != tc.wantErr {
			t.Errorf("%v: hasErr=%v, want %v (diagnostics=%+v)", tc.args, hasErr, tc.wantErr, flags.Diagnostics)
		}
	}
}

func TestMaxTokensEnvFallback(t *testing.T) {
	t.Setenv("MICROPI_MAX_TOKENS", "2m")
	got, diag := resolveMaxTokens(parseArgs(nil))
	if got != 2_000_000 || diag != nil {
		t.Fatalf("env fallback: got (%d, %+v), want (2000000, nil)", got, diag)
	}

	// Explicit --max-tokens 0 overrides MICROPI_MAX_TOKENS.
	got, diag = resolveMaxTokens(parseArgs([]string{"--max-tokens", "0"}))
	if got != 0 || diag != nil {
		t.Fatalf("explicit 0 override: got (%d, %+v), want (0, nil)", got, diag)
	}

	t.Setenv("MICROPI_MAX_TOKENS", "invalid")
	got, diag = resolveMaxTokens(parseArgs(nil))
	if got != 0 || diag == nil || diag.Type != "error" {
		t.Fatalf("invalid env: got (%d, %+v), want (0, error)", got, diag)
	}
}

func TestMaxTokensHelpText(t *testing.T) {
	var buf bytes.Buffer
	printHelp(&buf, false)
	text := buf.String()
	for _, want := range []string{"--max-tokens <N>", "MICROPI_MAX_TOKENS", "default: 0/unlimited"} {
		if !strings.Contains(text, want) {
			t.Errorf("help text missing %q", want)
		}
	}
}

func TestPrintModeMaxTokensBudgetStop(t *testing.T) {
	for _, mode := range []string{"text", "json"} {
		t.Run(mode, func(t *testing.T) {
			provider := ai.NewFauxProvider(ai.FauxConfig{})
			provider.SetResponses([]ai.FauxResponseStep{
				ai.FauxFactoryStep(func(_ ai.TranscriptContext, _ ai.StreamOptions, _ *ai.FauxProviderState, _ *ai.Model) (ai.AssistantMessage, error) {
					return ai.AssistantMessage{
						Content:    []ai.AssistantContentBlock{ai.TextContent{Text: "partial budget answer"}},
						Provider:   provider.ID(),
						Model:      "faux-1",
						StopReason: ai.StopReasonStop,
						Usage:      ai.Usage{Input: 700, Output: 500, TotalTokens: 1200},
						Timestamp:  time.Now().UnixMilli(),
					}, nil
				}),
			})
			host := printModeTestHost(t, provider)
			// FauxProvider computes simulated usage (~326 totalTokens here), so cap below that to trigger hard stop.
			host.Session.MaxTokens = 100
			result := runPrintModeForTest(t, host, printModeOptions{
				Mode:           mode,
				InitialMessage: "do work",
			})
			if !errors.Is(result.err, errPrintModeHandled) {
				t.Fatalf("err = %v, want errPrintModeHandled (stdout=%q, stderr=%q)", result.err, result.stdout, result.stderr)
			}
			if mode == "text" {
				if result.stdout != "partial budget answer\n" {
					t.Fatalf("stdout = %q, want %q", result.stdout, "partial budget answer\n")
				}
				if !strings.Contains(result.stderr, "Token budget reached") {
					t.Fatalf("stderr = %q, want token-budget notice", result.stderr)
				}
			} else {
				if !strings.Contains(result.stdout, `"token-budget"`) {
					t.Fatalf("json stdout missing token-budget custom event: %s", result.stdout)
				}
			}
		})
	}
}
