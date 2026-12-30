package codingagent

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/tui"
	"github.com/MichaelKinsy/PiG/tui/widthx"
)

// UpiModelsMenu is an OMP-style interactive /models overlay for assigning
// system model roles (default, vision, compaction, fast/balanced/strong tiers),
// automatic fallback chains (modelFallbacks), and per-role workflow models
// (subagents.roles.<role>.model) using a searchable inline model picker.
type UpiModelsMenu struct {
	mode          *InteractiveMode
	sm            *SettingsManager
	rowsFn        func() int
	onClose       func()
	requestRender func()

	activeTab int
	selected  int
	scroll    int
	items     []upiModelRoleItem

	// Inline searchable 2-stage model picker state (Stage 0: provider -> Stage 1: model).
	picking        bool
	pickStage      int // 0 = select provider (or inherit/none), 1 = select model within pickProvider
	pickItemID     string
	pickProvider   string
	pickQuery      string
	pickProviders  []upiProviderChoice
	pickAllChoices []upiModelChoice
	pickCursor     int
	pickScroll     int

	// Role-list search mode (triggered by '/').
	searchMode  bool
	searchQuery string

	statusMsg            string
	statusIsError        bool
	dirty                bool
	pendingDefaultSwitch string
}

type upiProviderChoice struct {
	ID         string // "" for "(inherit)"/"(none)", otherwise provider ID
	Label      string // display label, e.g. "anthropic  (6 models)"
	Search     string // lowercase searchable text
	IsSpecial  bool   // true for "(inherit)" / "(none)"
	SpecialVal string
}

type upiModelChoice struct {
	Provider string
	Value    string // "(inherit)", "(none)", or "provider/model"
	Label    string // display label (model ID + optional [vision] badge)
	Search   string // lowercase searchable text
	HasImage bool
}

type upiModelRoleItem struct {
	ID           string
	Tab          int // 0=Core Roles, 1=Fallbacks, 2=Workflow Roles
	Role         string
	JSONKey      string
	Description  string
	DefaultValue string // "(inherit)", "(none)", or "" for default
	Get          func() string
	Set          func(string) error
	Reset        func() error
}

var upiModelsTabs = []string{
	"Core Roles",
	"Fallbacks",
	"Workflow Roles",
}

// NewUpiModelsMenu constructs the OMP-style /models overlay bound to sm and mode.
func NewUpiModelsMenu(m *InteractiveMode, sm *SettingsManager, rowsFn func() int, onClose func()) *UpiModelsMenu {
	u := &UpiModelsMenu{
		mode:    m,
		sm:      sm,
		rowsFn:  rowsFn,
		onClose: onClose,
		dirty:   true,
	}
	if m != nil && m.tuiInst != nil {
		u.requestRender = func() { m.tuiInst.RequestRender() }
	}
	u.items = buildUpiModelRoleItems(m, sm, u)
	return u
}

func (u *UpiModelsMenu) Invalidate() { u.dirty = true }

func (u *UpiModelsMenu) filteredRoleIndices() []int {
	q := strings.ToLower(strings.TrimSpace(u.searchQuery))
	var out []int
	for i, it := range u.items {
		if q != "" {
			if strings.Contains(strings.ToLower(it.Role), q) ||
				strings.Contains(strings.ToLower(it.JSONKey), q) ||
				strings.Contains(strings.ToLower(it.Description), q) {
				out = append(out, i)
			}
		} else if it.Tab == u.activeTab {
			out = append(out, i)
		}
	}
	return out
}

func (u *UpiModelsMenu) findByID(id string) *upiModelRoleItem {
	for i := range u.items {
		if u.items[i].ID == id {
			return &u.items[i]
		}
	}
	return nil
}

func (u *UpiModelsMenu) filteredProviderChoices() []upiProviderChoice {
	q := strings.ToLower(strings.TrimSpace(u.pickQuery))
	if q == "" {
		return u.pickProviders
	}
	terms := strings.Fields(q)
	var out []upiProviderChoice
	for _, p := range u.pickProviders {
		matched := true
		for _, term := range terms {
			if !strings.Contains(p.Search, term) {
				matched = false
				break
			}
		}
		if matched {
			out = append(out, p)
		}
	}
	return out
}

func (u *UpiModelsMenu) filteredPickChoices() []upiModelChoice {
	q := strings.ToLower(strings.TrimSpace(u.pickQuery))
	terms := strings.Fields(q)
	var out []upiModelChoice
	for _, c := range u.pickAllChoices {
		if u.pickProvider != "" && !strings.EqualFold(c.Provider, u.pickProvider) {
			continue
		}
		if len(terms) > 0 {
			matched := true
			for _, term := range terms {
				if !strings.Contains(c.Search, term) {
					matched = false
					break
				}
			}
			if !matched {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

func (u *UpiModelsMenu) openPickerFor(it *upiModelRoleItem) {
	u.picking = true
	u.pickStage = 0
	u.pickItemID = it.ID
	u.pickProvider = ""
	u.pickQuery = ""
	u.pickCursor = 0
	u.pickScroll = 0

	var allChoices []upiModelChoice
	type provAgg struct {
		count     int
		hasVision bool
	}
	byProv := map[string]*provAgg{}
	provCanon := map[string]string{}
	var provOrder []string

	if u.mode != nil && u.mode.opts.ModelRegistry != nil {
		for _, entry := range u.mode.opts.ModelRegistry.GetAvailable() {
			if entry.ProviderID == "" || entry.ModelID == "" {
				continue
			}
			fq := entry.ProviderID + "/" + entry.ModelID
			hasImg := slices.Contains(entry.Input, "image")
			label := entry.ModelID
			if hasImg {
				label += " [vision]"
			}
			search := strings.ToLower(fq + " " + entry.DisplayName)
			if hasImg {
				search += " vision image"
			}
			allChoices = append(allChoices, upiModelChoice{
				Provider: entry.ProviderID,
				Value:    fq,
				Label:    label,
				Search:   search,
				HasImage: hasImg,
			})
			pk := strings.ToLower(entry.ProviderID)
			agg, exists := byProv[pk]
			if !exists {
				agg = &provAgg{}
				byProv[pk] = agg
				provCanon[pk] = entry.ProviderID
				provOrder = append(provOrder, pk)
			}
			agg.count++
			if hasImg {
				agg.hasVision = true
			}
		}
	}

	// Ensure current saved value is present even if its provider is offline.
	cur := strings.TrimSpace(it.Get())
	curProv, curID, hasCurProv := strings.Cut(cur, "/")
	if hasCurProv && curProv != "" && curID != "" {
		found := false
		for _, c := range allChoices {
			if strings.EqualFold(c.Value, cur) {
				found = true
				break
			}
		}
		if !found {
			allChoices = append(allChoices, upiModelChoice{
				Provider: curProv,
				Value:    cur,
				Label:    curID,
				Search:   strings.ToLower(cur),
			})
			pk := strings.ToLower(curProv)
			agg, exists := byProv[pk]
			if !exists {
				agg = &provAgg{}
				byProv[pk] = agg
				provCanon[pk] = curProv
				provOrder = append(provOrder, pk)
			}
			agg.count++
		}
	}

	slices.Sort(provOrder)
	var providers []upiProviderChoice
	if it.DefaultValue != "" {
		providers = append(providers, upiProviderChoice{
			Label:      it.DefaultValue,
			Search:     strings.ToLower(it.DefaultValue),
			IsSpecial:  true,
			SpecialVal: it.DefaultValue,
		})
	}
	for _, pk := range provOrder {
		pid := provCanon[pk]
		agg := byProv[pk]
		unit := "models"
		if agg.count == 1 {
			unit = "model"
		}
		meta := fmt.Sprintf("(%d %s", agg.count, unit)
		if agg.hasVision {
			meta += ", vision"
		}
		meta += ")"
		search := strings.ToLower(pid)
		if agg.hasVision {
			search += " vision"
		}
		providers = append(providers, upiProviderChoice{
			ID:     pid,
			Label:  fmt.Sprintf("%-22s %s", pid, meta),
			Search: search,
		})
	}

	// Preselect the provider of the currently assigned model (or special default).
	if hasCurProv && curProv != "" {
		for i, p := range providers {
			if strings.EqualFold(p.ID, curProv) {
				u.pickCursor = i
				break
			}
		}
	}

	u.pickProviders = providers
	u.pickAllChoices = allChoices
	u.statusMsg = fmt.Sprintf("Step 1/2: Select provider for %s (type to filter, Enter to open models)", it.Role)
	u.statusIsError = false
}

func (u *UpiModelsMenu) enterModelStage(it *upiModelRoleItem, providerID string) {
	u.pickStage = 1
	u.pickProvider = providerID
	u.pickQuery = ""
	u.pickCursor = 0
	u.pickScroll = 0

	// Preselect the currently assigned model if it belongs to this provider.
	if it != nil {
		cur := strings.TrimSpace(it.Get())
		for i, c := range u.filteredPickChoices() {
			if c.Value == cur {
				u.pickCursor = i
				break
			}
		}
	}
	roleName := u.pickItemID
	if it != nil {
		roleName = it.Role
	}
	u.statusMsg = fmt.Sprintf("Step 2/2: Select %s model for %s (Esc to go back to providers)", providerID, roleName)
	u.statusIsError = false
}

// HandleInput processes keyboard navigation, tab switching, inline model picker filtering, and resets.
func (u *UpiModelsMenu) HandleInput(data string) {
	if data == "" {
		return
	}
	u.dirty = true

	// 1. Inline searchable 2-stage model picker (Stage 0: provider -> Stage 1: model).
	if u.picking {
		it := u.findByID(u.pickItemID)
		if u.pickStage == 0 {
			filtered := u.filteredProviderChoices()
			switch {
			case tui.MatchesKeyID(data, "escape"), tui.MatchesKeyID(data, "ctrl+c"):
				u.picking = false
				u.pickQuery = ""
				u.statusMsg = "Selection cancelled"
				u.statusIsError = false
			case tui.MatchesKeyID(data, "up"):
				if u.pickCursor > 0 {
					u.pickCursor--
				} else if len(filtered) > 0 {
					u.pickCursor = len(filtered) - 1
				}
			case tui.MatchesKeyID(data, "down"):
				if len(filtered) > 0 {
					u.pickCursor = (u.pickCursor + 1) % len(filtered)
				}
			case tui.MatchesKeyID(data, "enter"), data == "\r", data == "\n":
				if u.pickCursor >= 0 && u.pickCursor < len(filtered) {
					chosenProv := filtered[u.pickCursor]
					if chosenProv.IsSpecial {
						u.picking = false
						u.pickQuery = ""
						if it != nil && it.Set != nil {
							if err := it.Set(chosenProv.SpecialVal); err != nil {
								u.statusMsg = "Save failed: " + err.Error()
								u.statusIsError = true
							} else {
								u.statusMsg = fmt.Sprintf("Saved %s = %s", it.Role, chosenProv.SpecialVal)
								u.statusIsError = false
							}
						}
					} else {
						u.enterModelStage(it, chosenProv.ID)
					}
				}
			case tui.MatchesKeyID(data, "backspace"), data == "\x7f", data == "\b":
				runes := []rune(u.pickQuery)
				if len(runes) > 0 {
					u.pickQuery = string(runes[:len(runes)-1])
					u.pickCursor = 0
					u.pickScroll = 0
				}
			default:
				if isPrintableInput(data) {
					u.pickQuery += data
					u.pickCursor = 0
					u.pickScroll = 0
				}
			}
		} else {
			filtered := u.filteredPickChoices()
			switch {
			case tui.MatchesKeyID(data, "escape"), tui.MatchesKeyID(data, "ctrl+c"), tui.MatchesKeyID(data, "left"):
				// Go back to Stage 0 (provider list), preselecting the provider we came from.
				prevProv := u.pickProvider
				u.pickStage = 0
				u.pickProvider = ""
				u.pickQuery = ""
				u.pickCursor = 0
				u.pickScroll = 0
				for i, p := range u.pickProviders {
					if strings.EqualFold(p.ID, prevProv) {
						u.pickCursor = i
						break
					}
				}
				if it != nil {
					u.statusMsg = fmt.Sprintf("Step 1/2: Select provider for %s", it.Role)
				}
				u.statusIsError = false
			case tui.MatchesKeyID(data, "up"):
				if u.pickCursor > 0 {
					u.pickCursor--
				} else if len(filtered) > 0 {
					u.pickCursor = len(filtered) - 1
				}
			case tui.MatchesKeyID(data, "down"):
				if len(filtered) > 0 {
					u.pickCursor = (u.pickCursor + 1) % len(filtered)
				}
			case tui.MatchesKeyID(data, "enter"), data == "\r", data == "\n":
				if len(filtered) > 0 && u.pickCursor >= 0 && u.pickCursor < len(filtered) {
					u.picking = false
					chosen := filtered[u.pickCursor].Value
					if it != nil && it.Set != nil {
						if err := it.Set(chosen); err != nil {
							u.statusMsg = "Save failed: " + err.Error()
							u.statusIsError = true
						} else {
							u.statusMsg = fmt.Sprintf("Saved %s = %s", it.Role, chosen)
							u.statusIsError = false
						}
					}
					u.pickQuery = ""
				}
			case tui.MatchesKeyID(data, "backspace"), data == "\x7f", data == "\b":
				runes := []rune(u.pickQuery)
				if len(runes) > 0 {
					u.pickQuery = string(runes[:len(runes)-1])
					u.pickCursor = 0
					u.pickScroll = 0
				}
			default:
				if isPrintableInput(data) {
					u.pickQuery += data
					u.pickCursor = 0
					u.pickScroll = 0
				}
			}
		}
		if u.requestRender != nil {
			u.requestRender()
		}
		return
	}

	// 2. Role-list search mode ('/').
	if u.searchMode {
		switch {
		case tui.MatchesKeyID(data, "escape"), tui.MatchesKeyID(data, "ctrl+c"):
			u.searchMode = false
			u.searchQuery = ""
			u.selected = 0
			u.scroll = 0
		case tui.MatchesKeyID(data, "enter"), data == "\r", data == "\n":
			u.searchMode = false
			u.selected = 0
			u.scroll = 0
		case tui.MatchesKeyID(data, "backspace"), data == "\x7f", data == "\b":
			runes := []rune(u.searchQuery)
			if len(runes) > 0 {
				u.searchQuery = string(runes[:len(runes)-1])
				u.selected = 0
				u.scroll = 0
			}
		default:
			if isPrintableInput(data) {
				u.searchQuery += data
				u.selected = 0
				u.scroll = 0
			}
		}
		if u.requestRender != nil {
			u.requestRender()
		}
		return
	}

	// 3. Normal role-list navigation.
	indices := u.filteredRoleIndices()
	if len(indices) == 0 {
		u.selected = 0
	} else if u.selected >= len(indices) {
		u.selected = len(indices) - 1
	}

	switch {
	case tui.MatchesKeyID(data, "escape"), tui.MatchesKeyID(data, "ctrl+c"), data == "q":
		if u.searchQuery != "" {
			u.searchQuery = ""
			u.selected = 0
			u.scroll = 0
		} else if u.onClose != nil {
			u.onClose()
		}
	case data == "/":
		u.searchMode = true
		u.searchQuery = ""
		u.selected = 0
		u.scroll = 0
	case tui.MatchesKeyID(data, "left"), data == "h":
		u.searchQuery = ""
		u.activeTab = (u.activeTab + len(upiModelsTabs) - 1) % len(upiModelsTabs)
		u.selected = 0
		u.scroll = 0
		u.statusMsg = ""
	case tui.MatchesKeyID(data, "right"), data == "l", tui.MatchesKeyID(data, "tab"):
		u.searchQuery = ""
		u.activeTab = (u.activeTab + 1) % len(upiModelsTabs)
		u.selected = 0
		u.scroll = 0
		u.statusMsg = ""
	case data == "1", data == "2", data == "3":
		u.searchQuery = ""
		u.activeTab = int(data[0] - '1')
		u.selected = 0
		u.scroll = 0
		u.statusMsg = ""
	case tui.MatchesKeyID(data, "up"), data == "k":
		if len(indices) > 0 {
			if u.selected > 0 {
				u.selected--
			} else {
				u.selected = len(indices) - 1
			}
		}
	case tui.MatchesKeyID(data, "down"), data == "j":
		if len(indices) > 0 {
			u.selected = (u.selected + 1) % len(indices)
		}
	case data == "t", tui.MatchesKeyID(data, "shift+tab"):
		if len(indices) > 0 {
			it := &u.items[indices[u.selected]]
			u.cycleThinkingForItem(it)
		}
	case data == "r":
		if len(indices) > 0 {
			it := &u.items[indices[u.selected]]
			if it.Reset != nil {
				if err := it.Reset(); err != nil {
					u.statusMsg = "Reset failed: " + err.Error()
					u.statusIsError = true
				} else {
					u.statusMsg = fmt.Sprintf("Reset %s to %s", it.Role, it.DefaultValue)
					u.statusIsError = false
				}
			}
		}
	case tui.MatchesKeyID(data, "enter"), data == "\r", data == "\n", data == " ":
		if len(indices) > 0 {
			it := &u.items[indices[u.selected]]
			u.openPickerFor(it)
		}
	}
	if u.requestRender != nil {
		u.requestRender()
	}
}

func (u *UpiModelsMenu) thinkingBadgeForSpec(spec string) string {
	if u.sm == nil {
		return ""
	}
	prov, id, ok := strings.Cut(strings.TrimSpace(spec), "/")
	if !ok || prov == "" || id == "" {
		return ""
	}
	lv := u.sm.GetModelThinkingLevel(prov, id)
	if lv == "" {
		return "[think:default]"
	}
	return "[think:" + string(lv) + "]"
}

func (u *UpiModelsMenu) cycleThinkingForItem(it *upiModelRoleItem) {
	if it == nil || u.sm == nil {
		return
	}
	spec := strings.TrimSpace(it.Get())
	prov, id, ok := strings.Cut(spec, "/")
	if !ok || prov == "" || id == "" {
		u.statusMsg = fmt.Sprintf("Assign a model to %s first (Enter) before setting its thinking level", it.Role)
		u.statusIsError = true
		return
	}
	levels := []ai.ThinkingLevel{"", "off", "minimal", "low", "medium", "high", "xhigh", "max"}
	cur := u.sm.GetModelThinkingLevel(prov, id)
	nextIdx := 0
	for i, lv := range levels {
		if lv == cur {
			nextIdx = (i + 1) % len(levels)
			break
		}
	}
	next := levels[nextIdx]
	if err := u.sm.SetModelThinkingLevel(prov, id, next); err != nil {
		u.statusMsg = "Thinking save failed: " + err.Error()
		u.statusIsError = true
		return
	}
	// If this is the active session model, apply live thinking level via the standard
	// InteractiveMode path (which clamps to the model, updates transcript, and handles default reset).
	if u.mode != nil {
		u.mode.applyModelThinkingLevel(prov, id, string(next))
	}
	label := string(next)
	if label == "" {
		label = "default"
	}
	u.statusMsg = fmt.Sprintf("Set thinking level for %s = %s", spec, label)
	u.statusIsError = false
}

func (u *UpiModelsMenu) fallbackChainSummary() string {
	def := "(active model)"
	if u.pendingDefaultSwitch != "" {
		def = u.pendingDefaultSwitch
	} else if u.mode != nil && u.mode.opts.Model != nil {
		if spec := modelSpec(u.mode.opts.Model); spec != "" {
			def = spec
		}
	} else if u.sm != nil && u.sm.GetDefaultProvider() != "" && u.sm.GetDefaultModel() != "" {
		def = u.sm.GetDefaultProvider() + "/" + u.sm.GetDefaultModel()
	}
	parts := []string{def}
	if u.sm != nil {
		for _, fb := range u.sm.GetModelFallbacks() {
			if s := strings.TrimSpace(fb); s != "" {
				parts = append(parts, s)
			}
		}
	}
	if len(parts) == 1 {
		return "Chain: " + def + "  (no fallbacks configured)"
	}
	return "Chain: " + strings.Join(parts, " -> ")
}

// Render renders the OMP-style /models overlay.
func (u *UpiModelsMenu) Render(width int) []string {
	if width < 32 {
		width = 32
	}
	innerW := width - 2
	totalRows := 24
	if u.rowsFn != nil {
		if r := u.rowsFn(); r >= 14 {
			totalRows = r
		}
	}

	const (
		rst    = "\x1b[0m"
		bold   = "\x1b[1m"
		dim    = "\x1b[2m"
		accent = "\x1b[38;2;92;176;255m"
		selBg  = "\x1b[48;2;32;48;72m"
		selFg  = "\x1b[38;2;240;246;255m"
		tabBg  = "\x1b[48;2;45;68;104m"
		tabFg  = "\x1b[1;38;2;255;255;255m"
		valFg  = "\x1b[38;2;130;224;170m"
		modFg  = "\x1b[38;2;255;209;102m"
		errFg  = "\x1b[38;2;255;107;107m"
		border = "\x1b[38;2;75;95;125m"
	)

	frameLine := func(content string) string {
		vis := widthx.VisibleWidth(content)
		if vis > innerW {
			content = widthx.TruncateToWidth(content, innerW, "…", false) + rst
			vis = widthx.VisibleWidth(content)
		}
		pad := innerW - vis
		if pad < 0 {
			pad = 0
		}
		return border + "│" + rst + content + strings.Repeat(" ", pad) + border + "│" + rst
	}

	sepLine := border + "├" + strings.Repeat("─", innerW) + "┤" + rst

	// Top border
	title := " µPi /model · Roles, Thinking & Fallbacks "
	hint := " [/ search · Esc close] "
	dashCount := innerW - widthx.VisibleWidth(title) - widthx.VisibleWidth(hint) - 1
	if dashCount < 1 {
		dashCount = 1
	}
	topLine := border + "╭─" + rst + bold + accent + title + rst + border + strings.Repeat("─", dashCount) + rst + dim + hint + rst + border + "╮" + rst
	if widthx.VisibleWidth(topLine) > width {
		topLine = widthx.TruncateToWidth(topLine, width, "", false) + rst
	}

	var lines []string
	lines = append(lines, topLine)

	// Tab bar
	var tabBuf strings.Builder
	tabBuf.WriteString(" ")
	for i, name := range upiModelsTabs {
		label := fmt.Sprintf(" %d:%s ", i+1, name)
		if i == u.activeTab && u.searchQuery == "" && !u.picking {
			tabBuf.WriteString(tabBg + tabFg + label + rst)
		} else {
			tabBuf.WriteString(dim + label + rst)
		}
		tabBuf.WriteString(" ")
	}
	lines = append(lines, frameLine(tabBuf.String()))
	lines = append(lines, sepLine)

	// Reserve rows for header(3) + footer(5)
	listRows := totalRows - 8
	if listRows < 5 {
		listRows = 5
	}

	if u.picking {
		it := u.findByID(u.pickItemID)
		roleName := u.pickItemID
		if it != nil {
			roleName = it.Role
		}
		pickRows := listRows - 2
		if pickRows < 3 {
			pickRows = 3
		}

		if u.pickStage == 0 {
			filtered := u.filteredProviderChoices()
			if len(filtered) == 0 {
				u.pickCursor = 0
			} else if u.pickCursor >= len(filtered) {
				u.pickCursor = len(filtered) - 1
			}
			filterLine := fmt.Sprintf(" %sAssign %s%s · Step 1/2 Provider · Filter: %s%s█%s  %s(%d/%d)%s",
				bold, accent+roleName, rst, valFg, u.pickQuery, rst, dim, len(filtered), len(u.pickProviders), rst)
			lines = append(lines, frameLine(filterLine))
			lines = append(lines, sepLine)

			if u.pickCursor < u.pickScroll {
				u.pickScroll = u.pickCursor
			}
			if u.pickCursor >= u.pickScroll+pickRows {
				u.pickScroll = u.pickCursor - pickRows + 1
			}
			if u.pickScroll < 0 {
				u.pickScroll = 0
			}
			for row := 0; row < pickRows; row++ {
				idx := u.pickScroll + row
				if idx >= len(filtered) {
					if row == 0 && len(filtered) == 0 {
						lines = append(lines, frameLine("  "+dim+"No providers matching "+fmt.Sprintf("%q", u.pickQuery)+rst))
					} else {
						lines = append(lines, frameLine(""))
					}
					continue
				}
				p := filtered[idx]
				isSel := idx == u.pickCursor
				prefix := "   "
				if isSel {
					prefix = " ❯ "
				}
				suffix := ""
				if !p.IsSpecial {
					suffix = "  →"
				}
				if isSel {
					rowStr := prefix + p.Label + suffix
					if widthx.VisibleWidth(rowStr) > innerW {
						rowStr = widthx.TruncateToWidth(rowStr, innerW, "…", false)
					}
					pad := innerW - widthx.VisibleWidth(rowStr)
					if pad < 0 {
						pad = 0
					}
					lines = append(lines, border+"│"+rst+selBg+bold+selFg+rowStr+strings.Repeat(" ", pad)+rst+border+"│"+rst)
				} else {
					color := valFg
					if p.IsSpecial {
						color = dim
					}
					lines = append(lines, frameLine(prefix+color+p.Label+rst+dim+suffix+rst))
				}
			}
		} else {
			filtered := u.filteredPickChoices()
			if len(filtered) == 0 {
				u.pickCursor = 0
			} else if u.pickCursor >= len(filtered) {
				u.pickCursor = len(filtered) - 1
			}
			totalForProv := 0
			for _, c := range u.pickAllChoices {
				if strings.EqualFold(c.Provider, u.pickProvider) {
					totalForProv++
				}
			}
			filterLine := fmt.Sprintf(" %sAssign %s%s · Step 2/2 %s%s%s · Filter: %s%s█%s  %s(%d/%d)%s",
				bold, accent+roleName, rst, modFg, u.pickProvider, rst, valFg, u.pickQuery, rst, dim, len(filtered), totalForProv, rst)
			lines = append(lines, frameLine(filterLine))
			lines = append(lines, sepLine)

			if u.pickCursor < u.pickScroll {
				u.pickScroll = u.pickCursor
			}
			if u.pickCursor >= u.pickScroll+pickRows {
				u.pickScroll = u.pickCursor - pickRows + 1
			}
			if u.pickScroll < 0 {
				u.pickScroll = 0
			}
			for row := 0; row < pickRows; row++ {
				idx := u.pickScroll + row
				if idx >= len(filtered) {
					if row == 0 && len(filtered) == 0 {
						lines = append(lines, frameLine("  "+dim+"No models matching "+fmt.Sprintf("%q", u.pickQuery)+rst))
					} else {
						lines = append(lines, frameLine(""))
					}
					continue
				}
				c := filtered[idx]
				isSel := idx == u.pickCursor
				prefix := "   "
				if isSel {
					prefix = " ❯ "
				}
				if isSel {
					rowStr := prefix + c.Label
					if widthx.VisibleWidth(rowStr) > innerW {
						rowStr = widthx.TruncateToWidth(rowStr, innerW, "…", false)
					}
					pad := innerW - widthx.VisibleWidth(rowStr)
					if pad < 0 {
						pad = 0
					}
					lines = append(lines, border+"│"+rst+selBg+bold+selFg+rowStr+strings.Repeat(" ", pad)+rst+border+"│"+rst)
				} else {
					lines = append(lines, frameLine(prefix+valFg+c.Label+rst))
				}
			}
		}
	} else {
		// Optional chain summary on Fallbacks tab or search bar
		bodyRows := listRows
		if u.searchMode || u.searchQuery != "" {
			cursor := ""
			if u.searchMode {
				cursor = "█"
			}
			lines = append(lines, frameLine(" "+accent+"Search: "+rst+u.searchQuery+accent+cursor+rst))
			bodyRows--
		} else if u.activeTab == 1 {
			lines = append(lines, frameLine(" "+accent+u.fallbackChainSummary()+rst))
			bodyRows--
		}
		if bodyRows < 3 {
			bodyRows = 3
		}

		indices := u.filteredRoleIndices()
		if len(indices) == 0 {
			u.selected = 0
		} else if u.selected >= len(indices) {
			u.selected = len(indices) - 1
		}
		if u.selected < u.scroll {
			u.scroll = u.selected
		}
		if u.selected >= u.scroll+bodyRows {
			u.scroll = u.selected - bodyRows + 1
		}
		if u.scroll < 0 {
			u.scroll = 0
		}

		for row := 0; row < bodyRows; row++ {
			pos := u.scroll + row
			if pos >= len(indices) {
				if row == 0 && len(indices) == 0 {
					lines = append(lines, frameLine("  "+dim+"No roles matching "+fmt.Sprintf("%q", u.searchQuery)+rst))
				} else {
					lines = append(lines, frameLine(""))
				}
				continue
			}
			it := u.items[indices[pos]]
			val := it.Get()
			modified := it.DefaultValue != "" && val != it.DefaultValue
			isSel := pos == u.selected

			prefix := "   "
			if isSel {
				prefix = " ❯ "
			}
			modMark := ""
			if modified {
				modMark = "*"
			}
			left := prefix + it.Role + modMark
			thinkBadge := u.thinkingBadgeForSpec(val)
			right := val
			if thinkBadge != "" {
				right = val + "  " + thinkBadge
			}
			if isSel {
				right = "[Enter] " + right
			}
			maxLeft := innerW - widthx.VisibleWidth(right) - 3
			if maxLeft < 10 {
				maxLeft = 10
			}
			if widthx.VisibleWidth(left) > maxLeft {
				left = widthx.TruncateToWidth(left, maxLeft, "…", false)
			}
			gap := innerW - widthx.VisibleWidth(left) - widthx.VisibleWidth(right) - 1
			if gap < 1 {
				gap = 1
			}
			if isSel {
				rowStr := left + strings.Repeat(" ", gap) + right + " "
				if widthx.VisibleWidth(rowStr) > innerW {
					rowStr = widthx.TruncateToWidth(rowStr, innerW, "…", false)
				}
				pad := innerW - widthx.VisibleWidth(rowStr)
				if pad < 0 {
					pad = 0
				}
				lines = append(lines, border+"│"+rst+selBg+bold+selFg+rowStr+strings.Repeat(" ", pad)+rst+border+"│"+rst)
			} else {
				valColor := valFg
				if val == "(inherit)" || val == "(none)" {
					valColor = dim
				} else if modified {
					valColor = modFg
				}
				lines = append(lines, frameLine(left+strings.Repeat(" ", gap)+valColor+right+rst+" "))
			}
		}
	}

	// Description + status footer
	lines = append(lines, sepLine)
	indices := u.filteredRoleIndices()
	var descItem *upiModelRoleItem
	if u.picking {
		descItem = u.findByID(u.pickItemID)
	} else if len(indices) > 0 && u.selected >= 0 && u.selected < len(indices) {
		descItem = &u.items[indices[u.selected]]
	}
	if descItem != nil {
		keyHint := fmt.Sprintf("key: %s", descItem.JSONKey)
		if descItem.DefaultValue != "" {
			keyHint += fmt.Sprintf("  (default: %s)", descItem.DefaultValue)
		}
		gap := innerW - widthx.VisibleWidth(descItem.Role) - widthx.VisibleWidth(keyHint) - 2
		if gap < 1 {
			gap = 1
		}
		lines = append(lines, frameLine(" "+bold+descItem.Role+rst+strings.Repeat(" ", gap)+dim+keyHint+rst+" "))
		lines = append(lines, frameLine(" "+dim+descItem.Description+rst))
	} else {
		lines = append(lines, frameLine(""))
		lines = append(lines, frameLine(""))
	}

	if u.statusMsg != "" {
		col := accent
		if u.statusIsError {
			col = errFg
		}
		lines = append(lines, frameLine(" "+col+u.statusMsg+rst))
	} else {
		lines = append(lines, frameLine(" "+dim+fmt.Sprintf("Tab %d/%d (%s) · changes save immediately to settings.json",
			u.activeTab+1, len(upiModelsTabs), upiModelsTabs[u.activeTab])+rst))
	}

	footer := " ←→/1-3 tab · ↑↓ select · Enter model · t thinking · r reset · / search · Esc close "
	if u.picking {
		if u.pickStage == 0 {
			footer = " type to filter · ↑↓ provider · Enter open models · Esc cancel "
		} else {
			footer = " type to filter · ↑↓ model · Enter assign · ←/Esc back to providers "
		}
	}
	fDash := innerW - widthx.VisibleWidth(footer) - 1
	if fDash < 1 {
		fDash = 1
	}
	bottomLine := border + "╰─" + rst + dim + footer + rst + border + strings.Repeat("─", fDash) + "╯" + rst
	if widthx.VisibleWidth(bottomLine) > width {
		bottomLine = widthx.TruncateToWidth(bottomLine, width, "", false) + rst
	}
	lines = append(lines, bottomLine)

	u.dirty = false
	return lines
}

func buildUpiModelRoleItems(m *InteractiveMode, sm *SettingsManager, menu *UpiModelsMenu) []upiModelRoleItem {
	systemRoleItem := func(role, desc string) upiModelRoleItem {
		return upiModelRoleItem{
			ID:           "role-" + role,
			Tab:          0,
			Role:         role,
			JSONKey:      "modelRoles." + role,
			Description:  desc,
			DefaultValue: "(inherit)",
			Get: func() string {
				if v := sm.GetModelRole(role); v != "" {
					return v
				}
				return "(inherit)"
			},
			Set: func(v string) error {
				return sm.SetModelRole(role, v)
			},
			Reset: func() error {
				return sm.SetModelRole(role, "")
			},
		}
	}

	tierItem := func(tier, desc string) upiModelRoleItem {
		return upiModelRoleItem{
			ID:           "tier-" + tier,
			Tab:          0,
			Role:         tier + " (tier)",
			JSONKey:      "subagents.tiers." + tier,
			Description:  desc,
			DefaultValue: "(inherit)",
			Get:          func() string { return sm.GetExtraString("(inherit)", "subagents", "tiers", tier) },
			Set: func(v string) error {
				if v == "(inherit)" {
					return sm.SetExtraPath(nil, "subagents", "tiers", tier)
				}
				return sm.SetExtraPath(v, "subagents", "tiers", tier)
			},
			Reset: func() error { return sm.SetExtraPath(nil, "subagents", "tiers", tier) },
		}
	}

	fallbackSlotItem := func(slot int) upiModelRoleItem {
		return upiModelRoleItem{
			ID:           fmt.Sprintf("fallback-%d", slot+1),
			Tab:          1,
			Role:         fmt.Sprintf("Fallback #%d", slot+1),
			JSONKey:      fmt.Sprintf("modelFallbacks[%d]", slot),
			Description:  fmt.Sprintf("Automatic fallback model #%d tried if the active model exhausts retries on 429/5xx/overload/timeout/empty.", slot+1),
			DefaultValue: "(none)",
			Get: func() string {
				list := sm.GetModelFallbacks()
				if slot < len(list) && strings.TrimSpace(list[slot]) != "" {
					return strings.TrimSpace(list[slot])
				}
				return "(none)"
			},
			Set: func(v string) error {
				list := sm.GetModelFallbacks()
				if len(list) <= slot {
					grown := make([]string, slot+1)
					copy(grown, list)
					list = grown
				}
				if v == "(none)" {
					list[slot] = ""
				} else {
					list[slot] = strings.TrimSpace(v)
				}
				return sm.SetModelFallbacks(list)
			},
			Reset: func() error {
				list := sm.GetModelFallbacks()
				if slot < len(list) {
					list[slot] = ""
					return sm.SetModelFallbacks(list)
				}
				return nil
			},
		}
	}

	workflowRoleItem := func(role, desc string) upiModelRoleItem {
		return upiModelRoleItem{
			ID:           "wf-role-" + role,
			Tab:          2,
			Role:         role,
			JSONKey:      "subagents.roles." + role + ".model",
			Description:  desc,
			DefaultValue: "(inherit)",
			Get:          func() string { return sm.GetExtraString("(inherit)", "subagents", "roles", role, "model") },
			Set: func(v string) error {
				if v == "(inherit)" {
					return sm.SetExtraPath(nil, "subagents", "roles", role, "model")
				}
				return sm.SetExtraPath(v, "subagents", "roles", role, "model")
			},
			Reset: func() error { return sm.SetExtraPath(nil, "subagents", "roles", role, "model") },
		}
	}

	defaultItem := upiModelRoleItem{
		ID:          "role-default",
		Tab:         0,
		Role:        "default",
		JSONKey:     "defaultProvider / defaultModel",
		Description: "Primary model for standard chat and coding turns (switches active session model and saves global default).",
		Get: func() string {
			if menu != nil && menu.pendingDefaultSwitch != "" {
				return menu.pendingDefaultSwitch
			}
			if m != nil && m.opts.Model != nil {
				if spec := modelSpec(m.opts.Model); spec != "" {
					return spec
				}
			}
			if sm.GetDefaultProvider() != "" && sm.GetDefaultModel() != "" {
				return sm.GetDefaultProvider() + "/" + sm.GetDefaultModel()
			}
			return "(unset)"
		},
		Set: func(v string) error {
			// In interactive mode with a ModelBuilder, defer both persistence and live switch
			// until the overlay closes so failed auth/build never leaves settings.json diverged
			// and we never deadlock runOnMainAndWait while the overlay holds the main loop.
			if m != nil && m.opts.ModelBuilder != nil {
				if menu != nil {
					menu.pendingDefaultSwitch = v
				}
				return nil
			}
			if prov, id, ok := strings.Cut(v, "/"); ok && prov != "" && id != "" {
				return sm.SetDefaultModelAndProvider(prov, id)
			}
			return nil
		},
	}

	return []upiModelRoleItem{
		// Tab 0: Core Roles
		defaultItem,
		systemRoleItem("vision", "Dedicated vision model for image-bearing turns and inspect_image sidecalls (even if default is text-only)."),
		systemRoleItem("compaction", "Dedicated model for /compact, auto-compaction, /tree branch summaries, and /bug summaries."),
		systemRoleItem("btw", "Fast model for /btw side-questions & BranchDiscuss overlays (falls back to fast tier, then default)."),
		tierItem("fast", "Lightweight/fast model tier for utility subagents and quick scans (OMP smol equivalent)."),
		tierItem("balanced", "Balanced model tier for general-purpose subagents."),
		tierItem("strong", "Heavyweight reasoning model tier for complex planning and deep reviews (OMP slow equivalent)."),

		// Tab 1: Fallbacks
		fallbackSlotItem(0),
		fallbackSlotItem(1),
		fallbackSlotItem(2),
		fallbackSlotItem(3),

		// Tab 2: Workflow Roles
		workflowRoleItem("research", "Read-only research role (/hydra, /formal-design, /teamwork, /swarm)."),
		workflowRoleItem("architect", "Planning & architecture design role (/formal-design, /teamwork, /swarm)."),
		workflowRoleItem("implementer", "Coding & implementation role (/teamwork, /swarm, /goal, tournament_solve)."),
		workflowRoleItem("challenger", "Adversarial critique & red-team role (/formal-design, /verify)."),
		workflowRoleItem("verifier", "Independent verification & RETRACE role (/verify, /teamwork, /goal)."),
		workflowRoleItem("auditor", "Security & correctness audit role (/verify, /formal-design)."),
		workflowRoleItem("orchestrator", "Coordinator role (/swarm, /teamwork, /goal)."),
		workflowRoleItem("sentinel", "Lightweight watchdog/monitoring role (/swarm, /goal)."),
	}
}

// openUpiModelsOverlay opens the OMP-style /models overlay in InteractiveMode.
func (m *InteractiveMode) openUpiModelsOverlay() {
	if m == nil || m.tuiInst == nil || m.opts.SettingsManager == nil {
		return
	}
	endModal := m.beginUpiModalScope()
	defer endModal()

	finished := false
	rowsFn := func() int {
		h := m.tuiInst.Height()
		if h <= 0 {
			return 24
		}
		return h
	}
	var handle *tui.OverlayHandle
	menu := NewUpiModelsMenu(m, m.opts.SettingsManager, rowsFn, func() {
		finished = true
	})
	spec := tui.OverlaySpec{
		Anchor:    "bottom-left",
		Width:     &tui.OverlayValue{Value: 100, Percent: true},
		MaxHeight: &tui.OverlayValue{Value: 100, Percent: true},
	}
	handle = m.tuiInst.ShowOverlay(menu, spec.Options())
	hideOverlay := func() {
		if handle != nil {
			handle.Hide()
			handle = nil
		}
		m.tuiInst.RequestRender()
	}
	defer hideOverlay()
	m.tuiInst.Render()

	inputCh, releaseInput := m.acquireModalInputChannel()
	defer releaseInput()
	aborted := false
	for !finished {
		buf, ok := m.readModalInputFor(menu, inputCh)
		if !ok {
			aborted = true
			break
		}
		for _, chunk := range dropKeyReleases(menu, []string{string(buf)}) {
			menu.HandleInput(chunk)
			if finished {
				break
			}
		}
		m.tuiInst.Render()
	}

	// Hide the overlay before dispatching the live model switch so any synchronous render
	// draws the main UI cleanly, and pass m.runCtx when available.
	hideOverlay()
	if !aborted {
		if spec := strings.TrimSpace(menu.pendingDefaultSwitch); spec != "" && m.opts.ModelBuilder != nil {
			ctx := m.runCtx
			if ctx == nil {
				ctx = context.Background()
			}
			m.switchModel(ctx, spec, true, func(err error) {
				if err != nil {
					m.showError("Failed to switch model: " + err.Error())
					return
				}
				m.showStatus("Switched model to " + spec)
			})
		}
	}
}

// applyBtwRoleModel configures a BtwRunner with modelRoles.btw (falling back to
// subagents.tiers.fast) and its per-model thinking level when set in settings.json.
func (m *InteractiveMode) applyBtwRoleModel(runner *BtwRunner) {
	if m == nil || runner == nil || m.opts.SettingsManager == nil || m.opts.ModelBuilder == nil {
		return
	}
	sm := m.opts.SettingsManager
	btwSpec := strings.TrimSpace(sm.GetModelRole("btw"))
	if btwSpec == "" || strings.EqualFold(btwSpec, "(inherit)") || strings.EqualFold(btwSpec, "(none)") {
		btwSpec = strings.TrimSpace(sm.GetExtraString("", "subagents", "tiers", "fast"))
	}
	if btwSpec == "" || strings.EqualFold(btwSpec, "(inherit)") || strings.EqualFold(btwSpec, "(none)") {
		return
	}
	btwModel, err := m.opts.ModelBuilder(btwSpec)
	if err != nil || btwModel == nil {
		return
	}
	prov, id, ok := strings.Cut(btwSpec, "/")
	if !ok {
		prov = btwModel.ProviderMeta.ProviderID
		if prov == "" && btwModel.Provider != nil {
			prov = btwModel.Provider.ID()
		}
		id = btwModel.ID
	}
	var btwThinking ai.ThinkingLevel
	if prov != "" && id != "" {
		btwThinking = sm.GetModelThinkingLevel(prov, id)
	}
	runner.SetModel(btwModel, btwThinking)
}
