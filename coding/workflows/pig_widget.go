package workflows

import (
	"context"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

// µPi: 4-line animated ANSI Nyan Cat widget shown in the TUI while the agent is thinking/working.
// Animation speed and rainbow trail length scale logarithmically with live streaming tokens/sec.
// Runs only between OnAgentStart and OnAgentEnd (zero idle timer overhead) and clears cleanly on finish.
// Set MICROPI_PIG=off to disable.

const (
	pigWidgetKey = "micropi-pig"

	nyanMaxTrail     = 14
	nyanMinTrail     = 5
	nyanMaxInterval  = 260 * time.Millisecond
	nyanMinInterval  = 42 * time.Millisecond
	nyanSampleWindow = 100 * time.Millisecond
	nyanEMAAlpha     = 0.35
	nyanMaxInstant   = 400.0

	ansiReset  = "\x1b[0m"
	ansiRed    = "\x1b[38;5;203m"
	ansiOrange = "\x1b[38;5;208m"
	ansiYellow = "\x1b[38;5;220m"
	ansiGreen  = "\x1b[38;5;77m"
	ansiBlue   = "\x1b[38;5;75m"
	ansiViolet = "\x1b[38;5;141m"
	ansiCrust  = "\x1b[38;5;215m"
	ansiIcing  = "\x1b[38;5;212m"
	ansiCat    = "\x1b[38;5;247m"
	ansiStar   = "\x1b[38;5;255m"
	ansiMuted  = "\x1b[38;5;245m"
)

var (
	nyanCatFrames = [][4]string{
		{"╔════╗  ", "║: : ║/\\", "╚════╝oo", "  /  \\  "},
		{"╔════╗  ", "║ : :║^\\", "╚════╝oo", "  \\  /  "},
		{"╔════╗  ", "║: : ║/\\", "╚════╝oo", "  |  |  "},
		{"╔════╗  ", "║ : :║^\\", "╚════╝oo", "  /  \\  "},
	}
	nyanRowColors = [3][2]string{
		{ansiRed, ansiOrange},
		{ansiYellow, ansiGreen},
		{ansiBlue, ansiViolet},
	}
	nyanSparkles = [4]string{"·", "*", "+", " "}
)

type tokMeter struct {
	mu          sync.Mutex
	windowBytes int
	lastSample  time.Time
	emaTPS      float64
}

func newTokMeter(now time.Time) *tokMeter {
	return &tokMeter{lastSample: now}
}

func (m *tokMeter) addBytes(n int) {
	if n <= 0 {
		return
	}
	m.mu.Lock()
	m.windowBytes += n
	m.mu.Unlock()
}

func (m *tokMeter) sample(now time.Time) float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lastSample.IsZero() {
		m.lastSample = now
		return m.emaTPS
	}
	dt := now.Sub(m.lastSample)
	if dt < nyanSampleWindow {
		return m.emaTPS
	}
	inst := (float64(m.windowBytes) / 4.0) / dt.Seconds()
	if inst > nyanMaxInstant {
		inst = nyanMaxInstant
	}
	m.windowBytes = 0
	m.lastSample = now
	m.emaTPS += (inst - m.emaTPS) * nyanEMAAlpha
	if inst == 0 && m.emaTPS < 0.4 {
		m.emaTPS = 0
	}
	return m.emaTPS
}

func assistantDeltaBytes(evt extension.AssistantMessageEvent) int {
	switch e := evt.(type) {
	case ai.TextDeltaEvent:
		return len(e.Delta)
	case *ai.TextDeltaEvent:
		if e != nil {
			return len(e.Delta)
		}
	case ai.ThinkingDeltaEvent:
		return len(e.Delta)
	case *ai.ThinkingDeltaEvent:
		if e != nil {
			return len(e.Delta)
		}
	case ai.ToolCallDeltaEvent:
		return len(e.Delta)
	case *ai.ToolCallDeltaEvent:
		if e != nil {
			return len(e.Delta)
		}
	}
	return 0
}

func pigWidgetDisabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("MICROPI_PIG")))
	return v == "off" || v == "0" || v == "false"
}

// nyanIntervalForTPS maps streaming tokens/sec (0..200) logarithmically to a frame delay (260ms..42ms).
func nyanIntervalForTPS(tps float64) time.Duration {
	if tps <= 0 {
		return nyanMaxInterval
	}
	if tps > 200 {
		tps = 200
	}
	ratio := math.Log10(1+tps/8.0) / math.Log10(1+200.0/8.0)
	if ratio > 1 {
		ratio = 1
	}
	ms := float64(nyanMaxInterval/time.Millisecond) - ratio*float64((nyanMaxInterval-nyanMinInterval)/time.Millisecond)
	return time.Duration(math.Round(ms)) * time.Millisecond
}

// nyanTrailLenForTPS gently expands the rainbow trail from 5 to 14 columns as speed rises.
func nyanTrailLenForTPS(tps float64) int {
	if tps <= 0 {
		return nyanMinTrail
	}
	if tps > 200 {
		tps = 200
	}
	n := int(math.Round(float64(nyanMinTrail) + (tps/200.0)*float64(nyanMaxTrail-nyanMinTrail)))
	if n < nyanMinTrail {
		return nyanMinTrail
	}
	if n > nyanMaxTrail {
		return nyanMaxTrail
	}
	return n
}

func renderNyanWidgetFrame(frame int, tps float64) []string {
	if frame < 0 {
		frame = 0
	}
	trailLen := nyanTrailLenForTPS(tps)
	cat := nyanCatFrames[frame%len(nyanCatFrames)]
	pad := (nyanMaxTrail - trailLen) / 2
	if pad > 4 {
		pad = 4
	}
	shown := int(math.Round(tps))
	lines := make([]string, 4)

	for r := 0; r < 4; r++ {
		var b strings.Builder
		b.WriteString(strings.Repeat(" ", pad))

		if r < 3 {
			for x := 0; x < trailLen; x++ {
				if (x+frame)%2 == 0 {
					b.WriteString(nyanRowColors[r][0])
					b.WriteString("▀")
				} else {
					b.WriteString(nyanRowColors[r][1])
					b.WriteString("▄")
				}
			}
			b.WriteString(ansiReset)
		} else {
			for x := 0; x < trailLen; x++ {
				idx := (x + frame*2) % len(nyanSparkles)
				show := tps > 4 && (idx == 0 || (tps > 80 && idx == 1) || (tps > 140 && idx == 2))
				if show {
					b.WriteString(ansiStar)
					b.WriteString(nyanSparkles[idx])
					b.WriteString(ansiReset)
				} else {
					b.WriteByte(' ')
				}
			}
		}

		// Slice by runes because the Pop-Tart box-drawing glyphs are multi-byte UTF-8.
		runes := []rune(cat[r])
		switch r {
		case 0, 2:
			b.WriteString(ansiCrust)
			b.WriteString(string(runes[:6]))
			b.WriteString(ansiCat)
			b.WriteString(string(runes[6:]))
			b.WriteString(ansiReset)
		case 1:
			b.WriteString(ansiCrust)
			b.WriteRune(runes[0])
			b.WriteString(ansiIcing)
			b.WriteString(string(runes[1:5]))
			b.WriteString(ansiCrust)
			b.WriteRune(runes[5])
			b.WriteString(ansiCat)
			b.WriteString(string(runes[6:]))
			b.WriteString(ansiReset)
		default:
			b.WriteString(ansiCat)
			b.WriteString(cat[r])
			b.WriteString(ansiReset)
		}

		if r == 1 {
			b.WriteString(ansiMuted)
			if shown > 0 {
				fmt.Fprintf(&b, "  %d tok/s", shown)
			} else {
				b.WriteString("  thinking...")
			}
			b.WriteString(ansiReset)
		} else if r == 2 && tps > 110 {
			b.WriteString(ansiYellow)
			b.WriteString("  *")
			b.WriteString(ansiReset)
		}

		lines[r] = b.String()
	}

	return lines
}

func (c *Controller) recordPigDelta(numBytes int) {
	if numBytes <= 0 {
		return
	}
	c.mu.Lock()
	meter := c.pigMeter
	c.mu.Unlock()
	if meter != nil {
		meter.addBytes(numBytes)
	}
}

func (c *Controller) showNyanCatEnabled() bool {
	if c.sess == nil || c.sess.Services() == nil || c.sess.Services().SettingsManager() == nil {
		return true
	}
	return c.sess.Services().SettingsManager().GetShowNyanCat()
}

func (c *Controller) startPigWidget(ctx context.Context) {
	if pigWidgetDisabled() || !c.showNyanCatEnabled() || !c.hasUI(ctx) {
		return
	}
	ui := c.uiContext(ctx)
	if !isRealUI(ui) {
		return
	}

	// Prefer the configurable 8-line tok/s-reactive Nyan GIF widget with scrolling
	// ASCII stars when a GIF is available and the terminal supports inline graphics.
	gifFrames, gifName, useGIF := loadActiveNyanGIF()

	c.pigMu.Lock()
	defer c.pigMu.Unlock()

	c.stopPigWidgetLocked()

	c.mu.Lock()
	if c.disposed {
		c.mu.Unlock()
		return
	}
	c.pigGen++
	gen := c.pigGen
	pCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	meter := newTokMeter(time.Now())
	c.pigStop = cancel
	c.pigDone = done
	c.pigMeter = meter
	c.mu.Unlock()

	opts := &extension.ExtensionWidgetOptions{Placement: extension.WidgetPlacementAboveEditor}
	if useGIF {
		comp := newNyanGIFWidgetComponent(gifFrames, gifName, cancel)
		c.pigWidgetMu.Lock()
		c.mu.Lock()
		active := !c.disposed && c.pigGen == gen && pCtx.Err() == nil
		c.mu.Unlock()
		if active {
			ui.SetWidgetFactory(pigWidgetKey, nyanGIFWidgetFactory(comp), opts)
		}
		c.pigWidgetMu.Unlock()
		if !active {
			cancel()
			close(done)
			return
		}
		frameCount := len(gifFrames)

		go func() {
			defer close(done)
			timer := time.NewTimer(nyanMaxInterval)
			defer timer.Stop()
			frame, tick, starOffset := 0, 0, 0
			for {
				select {
				case <-pCtx.Done():
					return
				case now := <-timer.C:
					c.mu.Lock()
					stillCurrent := !c.disposed && c.pigGen == gen && pCtx.Err() == nil
					c.mu.Unlock()
					if !stillCurrent {
						return
					}
					tps := meter.sample(now)
					frame = (frame + 1) % frameCount
					tick++
					starOffset += nyanStarStepForTPS(tps)
					comp.setState(frame, tick, starOffset, tps)
					timer.Reset(nyanIntervalForTPS(tps))
				}
			}
		}()
		return
	}

	c.pigWidgetMu.Lock()
	c.mu.Lock()
	active := !c.disposed && c.pigGen == gen && pCtx.Err() == nil
	c.mu.Unlock()
	if active {
		ui.SetWidget(pigWidgetKey, renderNyanWidgetFrame(0, 0), opts)
	}
	c.pigWidgetMu.Unlock()
	if !active {
		cancel()
		close(done)
		return
	}

	go func() {
		defer close(done)
		timer := time.NewTimer(nyanMaxInterval)
		defer timer.Stop()
		frame := 0
		for {
			select {
			case <-pCtx.Done():
				return
			case now := <-timer.C:
				tps := meter.sample(now)
				frame = (frame + 1) % 64
				c.pigWidgetMu.Lock()
				c.mu.Lock()
				stillCurrent := !c.disposed && c.pigGen == gen && pCtx.Err() == nil
				c.mu.Unlock()
				if stillCurrent {
					ui.SetWidget(pigWidgetKey, renderNyanWidgetFrame(frame, tps), opts)
				}
				c.pigWidgetMu.Unlock()
				if !stillCurrent {
					return
				}
				timer.Reset(nyanIntervalForTPS(tps))
			}
		}
	}()
}

func (c *Controller) stopPigWidget() {
	c.pigMu.Lock()
	defer c.pigMu.Unlock()
	c.stopPigWidgetLocked()
}

// stopPigWidgetLocked stops any active pig widget goroutine and clears the widget.
// Caller must hold c.pigMu.
func (c *Controller) stopPigWidgetLocked() {
	c.mu.Lock()
	stop := c.pigStop
	done := c.pigDone
	ui := c.lastUI
	c.pigGen++
	gen := c.pigGen
	c.pigStop = nil
	c.pigDone = nil
	c.pigMeter = nil
	c.mu.Unlock()

	if stop != nil {
		stop()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
		}
	}
	if isRealUI(ui) {
		c.pigWidgetMu.Lock()
		c.mu.Lock()
		stillLatest := c.pigGen == gen
		c.mu.Unlock()
		if stillLatest {
			ui.SetWidget(pigWidgetKey, nil, &extension.ExtensionWidgetOptions{Placement: extension.WidgetPlacementAboveEditor})
		}
		c.pigWidgetMu.Unlock()
	}
}
