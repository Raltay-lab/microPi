package piglogin

import (
	"image/color"
	"strings"

	"github.com/MichaelKinsy/PiG/tui"
)

// microPiLogoGrid is a 16-by-14 pixel-art rendering of µPi's Gold µπ ligature
// monogram from docs/assets/upi-logo.svg on a transparent background so it sits
// cleanly on any terminal background without a dark box halo:
//
//	L = #FEF08A (top highlight gold)
//	G = #F5BE19 (primary gold)
//	D = #B47409 (deep bronze shadow)
//	. = transparent
var microPiLogoGrid = []string{
	"................",
	"................",
	".....LLLLLLLLL..",
	"..LL.GGGGGGGGD..",
	"..LG...GL..GLD..",
	"..LG...GL..GLD..",
	"..LG...GL..GLD..",
	"..LG...GL..GLD..",
	"..LG...GL..GLD..",
	"..LGLLLGD..GGD..",
	"..LGDDDDD...GD..",
	"..LG............",
	"..LD............",
	"................",
}

var microPiLogoPalette = map[byte]color.RGBA{
	'L': {0xFE, 0xF0, 0x8A, 0xFF},
	'G': {0xF5, 0xBE, 0x19, 0xFF},
	'D': {0xB4, 0x74, 0x09, 0xFF},
}

// MicroPiHeadLines renders the Gold & Obsidian µπ monogram in half blocks
// (HeadCells wide by HeadRows lines tall) for µPi's startup header.
func MicroPiHeadLines(mode tui.TerminalColorMode) []string {
	grid := make([][]*color.RGBA, len(microPiLogoGrid))
	for y, row := range microPiLogoGrid {
		grid[y] = make([]*color.RGBA, len(row))
		for x := range len(row) {
			if c, ok := microPiLogoPalette[row[x]]; ok {
				val := c
				grid[y][x] = &val
			}
		}
	}
	return halfBlockLines(grid, mode)
}

// MicroPiTextMarkWidth is the visible cell width of MicroPiTextMark ("µPi").
const MicroPiTextMarkWidth = 3

// MicroPiTextMark is the compact bold gold "µPi" wordmark for terminals that
// do not render truecolor half blocks (e.g., Apple Terminal or 256-color fallback).
func MicroPiTextMark(mode tui.TerminalColorMode) string {
	gold := tui.ForegroundAnsi(markColor(color.RGBA{0xF5, 0xBE, 0x19, 0xFF}), mode)
	light := tui.ForegroundAnsi(markColor(color.RGBA{0xFE, 0xF0, 0x8A, 0xFF}), mode)
	var b strings.Builder
	b.WriteString(markBold)
	b.WriteString(light)
	b.WriteString("µ")
	b.WriteString(gold)
	b.WriteString("Pi")
	b.WriteString(markReset)
	return b.String()
}
