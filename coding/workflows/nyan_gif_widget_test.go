// SPDX-License-Identifier: MIT

package workflows

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/gif"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/tui"
	"github.com/MichaelKinsy/PiG/tui/widthx"
)

func nyanTestCtxWithUI(ui extension.UIContext) context.Context {
	extCtx := extension.NewContext("/tmp", ui, func() error { return nil }, extension.ContextActions{})
	return extension.WithContext(context.Background(), extCtx)
}

func writeTempNyanGIF(t *testing.T, frames int, w, h int) string {
	t.Helper()
	pal := color.Palette{
		color.RGBA{0, 0, 0, 0},
		color.RGBA{33, 150, 243, 255},
		color.RGBA{244, 67, 54, 255},
	}
	g := &gif.GIF{}
	for i := 0; i < frames; i++ {
		img := image.NewPaletted(image.Rect(0, 0, w, h), pal)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				if (x+i)%4 == 0 {
					img.SetColorIndex(x, y, 2)
				} else {
					img.SetColorIndex(x, y, 1)
				}
			}
		}
		g.Image = append(g.Image, img)
		g.Delay = append(g.Delay, 5)
		g.Disposal = append(g.Disposal, gif.DisposalBackground)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatalf("encode temp gif: %v", err)
	}
	p := filepath.Join(t.TempDir(), "nyan-test.gif")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write temp gif: %v", err)
	}
	return p
}

type nyanGIFStubUI struct {
	extension.UIContext
	mu             sync.Mutex
	factoryCalls   atomic.Int32
	widgetCalls    atomic.Int32
	lastKey        string
	lastPlacement  extension.WidgetPlacement
	lastComp       extension.DisposableComponent
	renderRequests atomic.Int32
}

type nyanRenderHost struct {
	tui.TUI
	requests *atomic.Int32
}

func (h *nyanRenderHost) RequestRender(...bool) { h.requests.Add(1) }

func (u *nyanGIFStubUI) SetWidget(key string, content []string, opts *extension.ExtensionWidgetOptions) {
	u.widgetCalls.Add(1)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.lastKey = key
	if content == nil && u.lastComp != nil {
		u.lastComp.Dispose()
		u.lastComp = nil
	}
}

func (u *nyanGIFStubUI) SetWidgetFactory(key string, factory extension.WidgetFactory, opts *extension.ExtensionWidgetOptions) {
	u.factoryCalls.Add(1)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.lastKey = key
	if opts != nil {
		u.lastPlacement = opts.Placement
	}
	if factory != nil {
		u.lastComp = factory(&nyanRenderHost{requests: &u.renderRequests}, nil)
	} else if u.lastComp != nil {
		u.lastComp.Dispose()
		u.lastComp = nil
	}
}

func TestNyanGIFPathResolutionAndCache(t *testing.T) {
	t.Setenv(nyanGIFEnvVar, "off")
	if got := resolveNyanGIFPath(); got != "" {
		t.Fatalf("expected empty path for MICROPI_NYAN_GIF=off, got %q", got)
	}

	gifPath := writeTempNyanGIF(t, 30, 312, 118)
	t.Setenv(nyanGIFEnvVar, gifPath)
	if got := resolveNyanGIFPath(); got != gifPath {
		t.Fatalf("resolveNyanGIFPath() = %q, want %q", got, gifPath)
	}

	frames, err := loadNyanGIFFrames(gifPath)
	if err != nil {
		t.Fatalf("loadNyanGIFFrames: %v", err)
	}
	if len(frames) != nyanGIFMaxFrames {
		t.Fatalf("expected frames capped at %d, got %d", nyanGIFMaxFrames, len(frames))
	}
	// Second load hits cache.
	frames2, err := loadNyanGIFFrames(gifPath)
	if err != nil || len(frames2) != len(frames) {
		t.Fatalf("cached load failed: err=%v len=%d", err, len(frames2))
	}
}

func TestNyanStarfieldScrollsBlinksAndScalesWithTPS(t *testing.T) {
	if !(nyanStarStepForTPS(0) < nyanStarStepForTPS(80) && nyanStarStepForTPS(80) < nyanStarStepForTPS(160)) {
		t.Fatalf("expected star scroll step to rise with tok/s: 0=%d 80=%d 160=%d",
			nyanStarStepForTPS(0), nyanStarStepForTPS(80), nyanStarStepForTPS(160))
	}

	const width = 90
	r0 := widthx.StripTerminalSequences(renderNyanStarRow(0, width, 0, 0, 2, 10))
	r1 := widthx.StripTerminalSequences(renderNyanStarRow(0, width, 0, 1, 2, 10))
	if len(r0) != width || len(r1) != width {
		t.Fatalf("expected exact width=%d star row, got %d and %d", width, len(r0), len(r1))
	}
	// Moving starOffset from 0 -> 1 must shift stars left by 1 column (right-to-left motion).
	starIdx0 := strings.IndexAny(r0, ".+*")
	if starIdx0 < 1 {
		t.Fatalf("expected star in row at x>=1, got %q", r0)
	}
	if r1[starIdx0-1] != r0[starIdx0] {
		t.Fatalf("expected star at col %d (%q) to move left to col %d (got %q)", starIdx0, r0[starIdx0], starIdx0-1, r1[starIdx0-1])
	}

	// Verify blinking changes star glyph across ticks at a fixed position.
	seenGlyphs := map[byte]bool{}
	for tick := 0; tick < len(nyanStarCycle); tick++ {
		plain := widthx.StripTerminalSequences(renderNyanStarRow(0, width, 0, 0, tick, 10))
		// First foreground star sits at fgWorld = x + 0 + shift(3) = 17 => x = 14.
		seenGlyphs[plain[14]] = true
	}
	for _, want := range []byte{'.', '+', '*', ' '} {
		if !seenGlyphs[want] {
			t.Fatalf("expected blinking cycle to emit %q, saw %v", want, seenGlyphs)
		}
	}

	// Verify high tok/s adds subtle speed streak '-' behind bright '*' stars.
	fastPlain := widthx.StripTerminalSequences(renderNyanStarRow(0, width, 0, 0, 0, 140))
	if !strings.Contains(fastPlain, "-") {
		t.Fatalf("expected speed streak '-' at 140 tok/s, got %q", fastPlain)
	}
}

func TestNyanGIFWidgetRenders8LinesWithStarsToksAndKittyCache(t *testing.T) {
	t.Cleanup(tui.ResetCapabilitiesCache)
	tui.SetCapabilities(tui.TerminalCapabilities{Images: tui.ImageProtocolKitty})

	gifPath := writeTempNyanGIF(t, 6, 312, 118)
	frames, err := loadNyanGIFFrames(gifPath)
	if err != nil {
		t.Fatalf("loadNyanGIFFrames: %v", err)
	}

	comp := newNyanGIFWidgetComponent(frames, "nyan.gif", nil)

	const width = 90
	idleLines := comp.Render(width)
	if len(idleLines) != nyanGIFTotalLines {
		t.Fatalf("expected exactly %d reserved lines, got %d", nyanGIFTotalLines, len(idleLines))
	}
	if widthx.VisibleWidth(idleLines[0]) != width {
		t.Fatalf("expected full-width top star row (%d cols), got %d", width, widthx.VisibleWidth(idleLines[0]))
	}
	if !tui.IsImageLine(idleLines[1]) || !strings.Contains(idleLines[1], "\x1b_G") {
		t.Fatalf("expected Kitty image line at row 1, got %q", idleLines[1])
	}
	if !strings.Contains(idleLines[1], ansiCol1) {
		t.Fatalf("expected row 1 to draw stars then return to col 1 before image, got %q", idleLines[1])
	}
	// Verify GetKittyImagePlacement preserves the starfield prefix on row 1 for cached a=p reuse.
	placement, ok := tui.GetKittyImagePlacement(idleLines[1])
	if !ok {
		t.Fatalf("expected GetKittyImagePlacement to parse row 1")
	}
	if !strings.Contains(placement.ReplacementLine, ansiCol1+"\x1b_Ga=p,") {
		t.Fatalf("expected cached placement line to keep starfield prefix before a=p, got %q", placement.ReplacementLine)
	}
	for r := 2; r < nyanGIFTotalLines-1; r++ {
		if w := widthx.VisibleWidth(idleLines[r]); w != width {
			t.Fatalf("row %d starfield width = %d, want %d", r, w, width)
		}
	}
	if !strings.Contains(idleLines[nyanGIFTotalLines-1], "thinking...") {
		t.Fatalf("expected thinking... status on bottom line, got %q", idleLines[nyanGIFTotalLines-1])
	}
	if w := widthx.VisibleWidth(idleLines[nyanGIFTotalLines-1]); w != width {
		t.Fatalf("bottom status+stars row width = %d, want %d", w, width)
	}

	comp.setState(2, 5, 12, 145)
	fastLines := comp.Render(width)
	if len(fastLines) != nyanGIFTotalLines {
		t.Fatalf("expected %d lines when streaming, got %d", nyanGIFTotalLines, len(fastLines))
	}
	if !strings.Contains(fastLines[nyanGIFTotalLines-1], "145 tok/s") || !strings.Contains(fastLines[nyanGIFTotalLines-1], "*") {
		t.Fatalf("expected 145 tok/s + spark on bottom line, got %q", fastLines[nyanGIFTotalLines-1])
	}
}

func TestStartPigWidgetUsesNyanGIFFactoryAboveEditorAndFallback(t *testing.T) {
	t.Cleanup(tui.ResetCapabilitiesCache)
	gifPath := writeTempNyanGIF(t, 4, 312, 118)

	t.Run("uses 8-line GIF widget above editor when Kitty and GIF exist", func(t *testing.T) {
		t.Setenv("MICROPI_PIG", "")
		t.Setenv(nyanGIFEnvVar, gifPath)
		tui.SetCapabilities(tui.TerminalCapabilities{Images: tui.ImageProtocolKitty})

		ui := &nyanGIFStubUI{UIContext: extension.NoopUIContext}
		ctrl := &Controller{}
		ctrl.startPigWidget(nyanTestCtxWithUI(ui))
		defer ctrl.stopPigWidget()

		if ui.factoryCalls.Load() != 1 {
			t.Fatalf("expected 1 SetWidgetFactory call, got %d", ui.factoryCalls.Load())
		}
		ui.mu.Lock()
		key := ui.lastKey
		placement := ui.lastPlacement
		comp := ui.lastComp
		ui.mu.Unlock()
		if key != pigWidgetKey || placement != extension.WidgetPlacementAboveEditor {
			t.Fatalf("got key=%q placement=%q", key, placement)
		}
		if comp == nil {
			t.Fatal("expected non-nil widget component")
		}
		if lines := comp.Render(80); len(lines) != nyanGIFTotalLines {
			t.Fatalf("expected %d lines from widget component, got %d", nyanGIFTotalLines, len(lines))
		}

		// Feed streaming bytes and verify animation tick triggers RequestRender.
		ctrl.recordPigDelta(400)
		deadline := time.Now().Add(700 * time.Millisecond)
		for time.Now().Before(deadline) {
			if ui.renderRequests.Load() > 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if ui.renderRequests.Load() == 0 {
			t.Fatal("expected GIF widget timer to request at least one render")
		}
	})

	t.Run("falls back to ANSI Nyan Cat when terminal has no image support", func(t *testing.T) {
		t.Setenv("MICROPI_PIG", "")
		t.Setenv(nyanGIFEnvVar, gifPath)
		tui.SetCapabilities(tui.TerminalCapabilities{Images: ""})

		ui := &nyanGIFStubUI{UIContext: extension.NoopUIContext}
		ctrl := &Controller{}
		ctrl.startPigWidget(nyanTestCtxWithUI(ui))
		defer ctrl.stopPigWidget()

		if ui.factoryCalls.Load() != 0 {
			t.Fatalf("expected 0 SetWidgetFactory calls without image support, got %d", ui.factoryCalls.Load())
		}
		if ui.widgetCalls.Load() == 0 {
			t.Fatal("expected ANSI SetWidget fallback call")
		}
	})
}
