// SPDX-License-Identifier: MIT

package workflows

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"image"
	"image/draw"
	"image/gif"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/tui"
	"github.com/MichaelKinsy/PiG/tui/widthx"
)

// µPi: 8-line tok/s-reactive animated GIF widget placed above the editor (left side),
// backed by a full-width scrolling white blinking ASCII starfield whose speed scales with tok/s.
// Uses Kitty/iTerm2 inline graphics when available and a GIF path is configured via
// MICROPI_NYAN_GIF or ~/.micropi/sprites/nyan.gif, falling back cleanly to the 4-line
// ANSI Nyan Cat when no GIF is configured or the terminal lacks image support.

const (
	nyanGIFEnvVar      = "MICROPI_NYAN_GIF"
	nyanGIFDefaultName = "nyan.gif"

	nyanGIFTotalLines   = 8
	nyanGIFImageRows    = 6
	nyanGIFMaxCols      = 36
	nyanGIFMaxFrames    = 16 // matches altMaxCachedOffscreenImages = 16 so Kitty doesn't thrash
	nyanGIFMaxPixels    = 1024 * 1024
	nyanGIFMaxFileBytes = 10 << 20 // 10 MiB safety cap before decoding frames into RAM

	ansiStarBright = "\x1b[38;5;255m"
	ansiStarMid    = "\x1b[38;5;252m"
	ansiStarDim    = "\x1b[38;5;246m"
	ansiCol1       = "\x1b[1G"
)

type nyanGIFFrame struct {
	pngBase64 string
	widthPx   int
	heightPx  int
}

type nyanStarGlyph struct {
	ch    byte
	color string
}

// 6-phase white blinking ASCII cycle inspired by Nyan Cat's background stars.
var nyanStarCycle = [6]nyanStarGlyph{
	{ch: '.', color: ansiStarDim},
	{ch: '+', color: ansiStarMid},
	{ch: '*', color: ansiStarBright},
	{ch: '+', color: ansiStarMid},
	{ch: '.', color: ansiStarDim},
	{ch: ' ', color: ""},
}

// Per-row deterministic star spacing and phase offsets so stars twinkle organically across all 8 rows.
var nyanStarRowPeriod = [nyanGIFTotalLines]int{17, 21, 19, 23, 18, 22, 20, 24}
var nyanStarRowShift = [nyanGIFTotalLines]int{3, 11, 6, 15, 2, 13, 8, 17}

type cachedNyanGIF struct {
	path    string
	modTime time.Time
	size    int64
	frames  []nyanGIFFrame
}

var (
	nyanGIFCacheMu sync.Mutex
	nyanGIFCache   *cachedNyanGIF
)

// resolveNyanGIFPath resolves the configured Nyan GIF path.
// Returns "" when explicitly disabled via MICROPI_NYAN_GIF=off|0|false|none.
func resolveNyanGIFPath() string {
	raw, set := os.LookupEnv(nyanGIFEnvVar)
	if set {
		trimmed := strings.TrimSpace(raw)
		switch strings.ToLower(trimmed) {
		case "", "off", "0", "false", "none":
			if trimmed != "" {
				return ""
			}
		default:
			if strings.HasPrefix(trimmed, "~/") {
				if home, err := os.UserHomeDir(); err == nil && home != "" {
					return filepath.Join(home, trimmed[2:])
				}
			}
			return trimmed
		}
	}

	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".micropi", "sprites", nyanGIFDefaultName)
}

// capNyanGIFFrames bounds decoded GIF frames to maxFrames when maxFrames > 0.
func capNyanGIFFrames(frameCount, maxFrames uint32) uint32 {
	if maxFrames > 0 && frameCount > maxFrames {
		return maxFrames
	}
	return frameCount
}

// nyanGIFDimensionsAllowed checks w > 0, h > 0, and w*h <= 1048576 (nyanGIFMaxPixels)
// without uint64 overflow: guarding w <= 1048576 && h <= 1048576 bounds w*h <= 2^40 < 2^64.
func nyanGIFDimensionsAllowed(w, h uint64) bool {
	if w == 0 || h == 0 {
		return false
	}
	if w > 1048576 || h > 1048576 {
		return false
	}
	return w*h <= 1048576
}

// validateGIFImageDescriptors scans every image descriptor (0x2c) in a GIF87a/89a stream
// up to the trailer (0x3b) without decoding pixel data, validating each frame's dimensions
// with nyanGIFDimensionsAllowed. Bounded safely against malformed or truncated input.
func validateGIFImageDescriptors(data []byte) error {
	if len(data) < 13 {
		return nil
	}
	pos := 13
	if packed := data[10]; (packed & 0x80) != 0 {
		gctSize := 3 << ((uint(packed) & 0x07) + 1)
		if len(data)-pos < gctSize {
			return nil
		}
		pos += gctSize
	}
	for pos < len(data) {
		switch data[pos] {
		case 0x21: // Extension introducer
			if len(data)-pos < 2 {
				return nil
			}
			pos += 2
			for {
				if pos >= len(data) {
					return nil
				}
				blockLen := int(data[pos])
				pos++
				if blockLen == 0 {
					break
				}
				if len(data)-pos < blockLen {
					return nil
				}
				pos += blockLen
			}
		case 0x2c: // Image descriptor
			if len(data)-pos < 9 {
				return nil
			}
			fw := int(binary.LittleEndian.Uint16(data[pos+5 : pos+7]))
			fh := int(binary.LittleEndian.Uint16(data[pos+7 : pos+9]))
			if !nyanGIFDimensionsAllowed(uint64(fw), uint64(fh)) {
				if fw <= 0 || fh <= 0 {
					return fmt.Errorf("gif has invalid dimensions %dx%d", fw, fh)
				}
				return fmt.Errorf("gif dimensions %dx%d exceed max pixels %d", fw, fh, nyanGIFMaxPixels)
			}
			if len(data)-pos < 10 {
				return nil
			}
			packed := data[pos+9]
			pos += 10
			if (packed & 0x80) != 0 {
				lctSize := 3 << ((uint(packed) & 0x07) + 1)
				if len(data)-pos < lctSize {
					return nil
				}
				pos += lctSize
			}
			if pos >= len(data) {
				return nil
			}
			pos++ // LZW minimum code size byte
			for {
				if pos >= len(data) {
					return nil
				}
				blockLen := int(data[pos])
				pos++
				if blockLen == 0 {
					break
				}
				if len(data)-pos < blockLen {
					return nil
				}
				pos += blockLen
			}
		case 0x3b: // Trailer
			return nil
		default:
			return nil
		}
	}
	return nil
}

func decodeNyanGIFFrames(data []byte, maxFrames int) ([]nyanGIFFrame, error) {
	cfg, err := gif.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if cfg.Width > 0 && cfg.Height > 0 {
		if !nyanGIFDimensionsAllowed(uint64(cfg.Width), uint64(cfg.Height)) {
			return nil, fmt.Errorf("gif dimensions %dx%d exceed max pixels %d", cfg.Width, cfg.Height, nyanGIFMaxPixels)
		}
	}
	if err := validateGIFImageDescriptors(data); err != nil {
		return nil, err
	}

	g, err := gif.DecodeAll(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if len(g.Image) == 0 {
		return nil, fmt.Errorf("gif contains no frames")
	}

	w, h := g.Config.Width, g.Config.Height
	var origin image.Point
	if w <= 0 || h <= 0 {
		bounds := g.Image[0].Bounds()
		origin = bounds.Min
		w, h = bounds.Dx(), bounds.Dy()
	}
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("gif has invalid dimensions %dx%d", w, h)
	}
	if !nyanGIFDimensionsAllowed(uint64(w), uint64(h)) {
		return nil, fmt.Errorf("gif dimensions %dx%d exceed max pixels %d", w, h, nyanGIFMaxPixels)
	}

	var frameCount uint32
	if uint64(len(g.Image)) > math.MaxUint32 {
		frameCount = math.MaxUint32
	} else {
		frameCount = uint32(len(g.Image))
	}
	var maxF uint32
	if maxFrames > 0 {
		if uint64(maxFrames) > math.MaxUint32 {
			maxF = math.MaxUint32
		} else {
			maxF = uint32(maxFrames)
		}
	}
	limit := int(capNyanGIFFrames(frameCount, maxF))

	canvas := image.NewRGBA(image.Rect(0, 0, w, h))
	frames := make([]nyanGIFFrame, 0, limit)
	pngEnc := png.Encoder{CompressionLevel: png.BestSpeed}

	for i := 0; i < limit; i++ {
		src := g.Image[i]
		var disp byte
		if i < len(g.Disposal) {
			disp = g.Disposal[i]
		}
		var prevPix []byte
		if disp == gif.DisposalPrevious {
			prevPix = make([]byte, len(canvas.Pix))
			copy(prevPix, canvas.Pix)
		}

		dst := src.Bounds().Sub(origin)
		draw.Draw(canvas, dst, src, src.Bounds().Min, draw.Over)

		var pngBuf bytes.Buffer
		if err := pngEnc.Encode(&pngBuf, canvas); err != nil {
			return nil, fmt.Errorf("encode frame %d png: %w", i, err)
		}
		frames = append(frames, nyanGIFFrame{
			pngBase64: base64.StdEncoding.EncodeToString(pngBuf.Bytes()),
			widthPx:   w,
			heightPx:  h,
		})

		switch disp {
		case gif.DisposalBackground:
			draw.Draw(canvas, dst, image.Transparent, image.Point{}, draw.Src)
		case gif.DisposalPrevious:
			copy(canvas.Pix, prevPix)
		}
	}

	return frames, nil
}

func loadNyanGIFFrames(path string) ([]nyanGIFFrame, error) {
	if strings.TrimSpace(path) == "" {
		return nil, os.ErrNotExist
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("nyan gif path %q is a directory", path)
	}
	if info.Size() > nyanGIFMaxFileBytes {
		return nil, fmt.Errorf("nyan gif %q is too large (%d bytes > %d)", path, info.Size(), nyanGIFMaxFileBytes)
	}

	nyanGIFCacheMu.Lock()
	if nyanGIFCache != nil &&
		nyanGIFCache.path == path &&
		nyanGIFCache.size == info.Size() &&
		nyanGIFCache.modTime.Equal(info.ModTime()) &&
		len(nyanGIFCache.frames) > 0 {
		frames := nyanGIFCache.frames
		nyanGIFCacheMu.Unlock()
		return frames, nil
	}
	nyanGIFCacheMu.Unlock()

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	frames, err := decodeNyanGIFFrames(data, nyanGIFMaxFrames)
	if err != nil {
		return nil, err
	}

	nyanGIFCacheMu.Lock()
	nyanGIFCache = &cachedNyanGIF{
		path:    path,
		modTime: info.ModTime(),
		size:    info.Size(),
		frames:  frames,
	}
	nyanGIFCacheMu.Unlock()
	return frames, nil
}

func buildNyanGIFImages(frames []nyanGIFFrame, filename string) []*tui.Image {
	imgs := make([]*tui.Image, len(frames))
	for i, f := range frames {
		imgs[i] = tui.NewImage(
			f.pngBase64,
			"image/png",
			tui.ImageTheme{},
			tui.ImageOptions{
				MaxWidthCells:  nyanGIFMaxCols,
				MaxHeightCells: nyanGIFImageRows,
				Filename:       filename,
			},
			&tui.ImageDimensions{
				WidthPx:  f.widthPx,
				HeightPx: f.heightPx,
			},
		)
	}
	return imgs
}

// nyanStarStepForTPS returns how many horizontal columns the foreground starfield
// shifts right-to-left on each animation tick. Combined with nyanIntervalForTPS's
// shorter tick delay at higher tok/s, stars accelerate smoothly from gentle drift
// to warp speed.
func nyanStarStepForTPS(tps float64) int {
	switch {
	case tps >= 140:
		return 3
	case tps >= 60:
		return 2
	default:
		return 1
	}
}

// renderNyanStarRow renders a full-width horizontal strip of white blinking ASCII stars
// scrolling right-to-left past Nyan Cat. Columns < startCol are left blank (used on the
// status row to keep the tok/s label clean).
func renderNyanStarRow(row, width, startCol, starOffset, tick int, tps float64) string {
	if width <= 0 || startCol >= width {
		return ""
	}
	if startCol < 0 {
		startCol = 0
	}
	rIdx := row % nyanGIFTotalLines
	if rIdx < 0 {
		rIdx += nyanGIFTotalLines
	}
	period := nyanStarRowPeriod[rIdx]
	shift := nyanStarRowShift[rIdx]
	bgPeriod := period + 11
	bgShift := (shift * 3) + 5
	bgOffset := starOffset / 2 // slower parallax layer for distant stars

	var b strings.Builder
	b.Grow(width + 32)
	lastColor := ""

	for x := startCol; x < width; x++ {
		// Adding offset to x shifts world coordinates left on screen (stars fly right -> left).
		fgWorld := x + starOffset + shift
		if fgWorld < 0 {
			fgWorld = -fgWorld
		}
		if fgWorld%period == 0 {
			starID := fgWorld / period
			phase := (tick + starID*2 + rIdx) % len(nyanStarCycle)
			glyph := nyanStarCycle[phase]
			if glyph.ch == ' ' {
				b.WriteByte(' ')
				continue
			}
			if glyph.color != lastColor {
				b.WriteString(glyph.color)
				lastColor = glyph.color
			}
			b.WriteByte(glyph.ch)
			continue
		}

		// Subtle speed streak directly to the right of bright stars at high tok/s.
		if tps >= 90 && x > startCol {
			prevWorld := (x - 1) + starOffset + shift
			if prevWorld >= 0 && prevWorld%period == 0 {
				starID := prevWorld / period
				phase := (tick + starID*2 + rIdx) % len(nyanStarCycle)
				if nyanStarCycle[phase].ch == '*' {
					if lastColor != ansiStarDim {
						b.WriteString(ansiStarDim)
						lastColor = ansiStarDim
					}
					b.WriteByte('-')
					continue
				}
			}
		}

		// Slower distant parallax dots.
		bgWorld := x + bgOffset + bgShift
		if bgWorld < 0 {
			bgWorld = -bgWorld
		}
		if bgWorld%bgPeriod == 0 {
			bgID := bgWorld / bgPeriod
			if (tick/2+bgID+rIdx)%3 != 0 {
				if lastColor != ansiStarDim {
					b.WriteString(ansiStarDim)
					lastColor = ansiStarDim
				}
				b.WriteByte('.')
				continue
			}
		}

		b.WriteByte(' ')
	}

	if lastColor != "" {
		b.WriteString(ansiReset)
	}
	return b.String()
}

func formatNyanGIFStatusLine(width, starOffset, tick int, tps float64) string {
	shown := int(math.Round(tps))
	var b strings.Builder
	b.WriteString("  ")
	b.WriteString(ansiMuted)
	if shown > 0 {
		fmt.Fprintf(&b, "%d tok/s", shown)
	} else {
		b.WriteString("thinking...")
	}
	b.WriteString(ansiReset)
	if tps > 110 {
		b.WriteString(ansiYellow)
		b.WriteString("  *")
		b.WriteString(ansiReset)
	}
	label := b.String()
	labelWidth := widthx.VisibleWidth(label)
	if width > labelWidth+2 {
		return label + "  " + renderNyanStarRow(nyanGIFTotalLines-1, width, labelWidth+2, starOffset, tick, tps)
	}
	return label
}

type nyanGIFWidgetComponent struct {
	mu         sync.RWMutex
	images     []*tui.Image
	frame      int
	tick       int
	starOffset int
	tps        float64
	host       tui.TUI
	disposed   bool
	onDispose  func()
}

func newNyanGIFWidgetComponent(frames []nyanGIFFrame, filename string, onDispose func()) *nyanGIFWidgetComponent {
	return &nyanGIFWidgetComponent{
		images:    buildNyanGIFImages(frames, filename),
		onDispose: onDispose,
	}
}

func (w *nyanGIFWidgetComponent) bindHost(host tui.TUI) {
	w.mu.Lock()
	w.host = host
	w.mu.Unlock()
}

func (w *nyanGIFWidgetComponent) setState(frame, tick, starOffset int, tps float64) {
	w.mu.Lock()
	if w.disposed {
		w.mu.Unlock()
		return
	}
	w.frame = frame
	w.tick = tick
	w.starOffset = starOffset
	w.tps = tps
	host := w.host
	w.mu.Unlock()

	if host != nil {
		host.RequestRender()
	}
}

func (w *nyanGIFWidgetComponent) Render(width int) []string {
	w.mu.RLock()
	imgs := w.images
	frame := w.frame
	tick := w.tick
	starOffset := w.starOffset
	tps := w.tps
	w.mu.RUnlock()

	if len(imgs) == 0 {
		return padLinesToCount(renderNyanWidgetFrame(frame, tps), nyanGIFTotalLines)
	}
	if frame < 0 {
		frame = 0
	}
	img := imgs[frame%len(imgs)]
	renderWidth := width
	if renderWidth <= 0 {
		renderWidth = nyanGIFMaxCols + 2
	}
	imgLines := img.Render(renderWidth)
	hasImage := false
	for _, line := range imgLines {
		if tui.IsImageLine(line) {
			hasImage = true
			break
		}
	}
	if !hasImage {
		return padLinesToCount(renderNyanWidgetFrame(frame, tps), nyanGIFTotalLines)
	}

	// Reserve exactly 8 full-width lines:
	// Row 0: blinking ASCII starfield strip
	// Rows 1..6: full-width blinking ASCII starfield behind/around the transparent Nyan GIF
	// Row 7: tok/s status label on left + blinking ASCII stars continuing to right edge
	out := make([]string, nyanGIFTotalLines)
	out[0] = renderNyanStarRow(0, renderWidth, 0, starOffset, tick, tps)

	if len(imgLines) > nyanGIFImageRows {
		imgLines = imgLines[:nyanGIFImageRows]
	}
	for r := 0; r < nyanGIFImageRows; r++ {
		stars := renderNyanStarRow(r+1, renderWidth, 0, starOffset, tick, tps)
		if r < len(imgLines) && tui.IsImageLine(imgLines[r]) {
			// Draw stars across the full row first, return cursor to col 1, then emit image placement.
			// GetKittyImagePlacement preserves the prefix before the Kitty escape sequence.
			out[r+1] = stars + ansiCol1 + imgLines[r]
		} else {
			out[r+1] = stars
		}
	}
	out[nyanGIFTotalLines-1] = formatNyanGIFStatusLine(renderWidth, starOffset, tick, tps)
	return out
}

func (w *nyanGIFWidgetComponent) Invalidate() {
	w.mu.RLock()
	imgs := w.images
	w.mu.RUnlock()
	for _, img := range imgs {
		img.Invalidate()
	}
}

func (w *nyanGIFWidgetComponent) Dispose() {
	w.mu.Lock()
	if w.disposed {
		w.mu.Unlock()
		return
	}
	w.disposed = true
	w.host = nil
	cb := w.onDispose
	w.mu.Unlock()
	if cb != nil {
		cb()
	}
}

func padLinesToCount(lines []string, total int) []string {
	if len(lines) >= total {
		return lines[:total]
	}
	out := make([]string, total)
	copy(out, lines)
	return out
}

func loadActiveNyanGIF() ([]nyanGIFFrame, string, bool) {
	if tui.GetCapabilities().Images == "" {
		return nil, "", false
	}
	path := resolveNyanGIFPath()
	if path == "" {
		return nil, "", false
	}
	frames, err := loadNyanGIFFrames(path)
	if err != nil || len(frames) == 0 {
		return nil, "", false
	}
	return frames, filepath.Base(path), true
}

func nyanGIFWidgetFactory(comp *nyanGIFWidgetComponent) extension.WidgetFactory {
	return func(host tui.TUI, _ *tui.Theme) extension.DisposableComponent {
		comp.bindHost(host)
		return comp
	}
}
