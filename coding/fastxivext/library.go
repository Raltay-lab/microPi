package fastxivext

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/internal/docsearch"
)

const (
	fastxivMaxFiles = 5_000_000
	abstractChars   = 700
	authorsShown    = 4
)

// MonthFilter represents a year or year-month bound (`YYYY` -> Month=0, `YYYY-MM` -> Month=1..12).
type MonthFilter struct {
	Year  int
	Month int
}

// ParseMonthFilter parses "YYYY" or "YYYY-MM".
func ParseMonthFilter(raw string) (MonthFilter, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return MonthFilter{}, nil
	}
	if yStr, mStr, ok := strings.Cut(s, "-"); ok {
		y, err1 := strconv.Atoi(yStr)
		m, err2 := strconv.Atoi(mStr)
		if err1 != nil || err2 != nil || y < 1991 || m < 1 || m > 12 {
			return MonthFilter{}, fmt.Errorf("invalid date filter %q (expected YYYY or YYYY-MM)", raw)
		}
		return MonthFilter{Year: y, Month: m}, nil
	}
	y, err := strconv.Atoi(s)
	if err != nil || y < 1991 {
		return MonthFilter{}, fmt.Errorf("invalid date filter %q (expected YYYY or YYYY-MM)", raw)
	}
	return MonthFilter{Year: y, Month: 0}, nil
}

func (f MonthFilter) isZero() bool { return f.Year == 0 }

func beforeSince(year, month int, since MonthFilter) bool {
	if since.isZero() {
		return false
	}
	if year < since.Year {
		return true
	}
	if year == since.Year && since.Month > 0 && month < since.Month {
		return true
	}
	return false
}

func afterUntil(year, month int, until MonthFilter) bool {
	if until.isZero() {
		return false
	}
	if year > until.Year {
		return true
	}
	if year == until.Year && until.Month > 0 && month > until.Month {
		return true
	}
	return false
}

// Query configures a local FastXiV search.
type Query struct {
	Text       string
	K          int
	Since      MonthFilter
	Until      MonthFilter
	Categories []string
	ExcludeID  string
	Prior      *float64
	Pool       int
}

// Found pairs a matched Paper with its optional citation count and final ranking score.
type Found struct {
	Paper     Paper
	Citations uint32
	HasCites  bool
	Score     float64
}

// Answer holds ranked results, query timing, and linked graph entities from docsearch.
type Answer struct {
	Found    []Found
	Elapsed  time.Duration
	Entities []string
}

// Library wraps a lazily started docsearch.Engine over `<dataDir>/corpus` plus hot-reloaded citations.
type Library struct {
	dataDir      string
	corpusDir    string
	indexPath    string
	citesPath    string
	defaultPrior float64
	defaultPool  int

	mu         sync.Mutex
	closed     bool
	engine     *docsearch.Engine
	citesMtime time.Time
	cites      *Citations
}

// NewLibrary creates a lazy Library pointing at dataDir (no index is loaded until first use).
func NewLibrary(dataDir string, defaultPrior float64, defaultPool int) *Library {
	if defaultPool <= 0 {
		defaultPool = DefaultPool
	}
	return &Library{
		dataDir:      dataDir,
		corpusDir:    filepath.Join(dataDir, "corpus"),
		indexPath:    filepath.Join(dataDir, "index.ds"),
		citesPath:    filepath.Join(dataDir, "citations.tsv"),
		defaultPrior: defaultPrior,
		defaultPool:  defaultPool,
		cites:        &Citations{counts: map[string]*uint32{}},
	}
}

// DataDir returns the root FastXiV data directory.
func (l *Library) DataDir() string { return l.dataDir }

// CorpusDir returns `<dataDir>/corpus`.
func (l *Library) CorpusDir() string { return l.corpusDir }

// StatePath returns `<dataDir>/state.json`.
func (l *Library) StatePath() string { return filepath.Join(l.dataDir, "state.json") }

// Close releases the underlying docsearch.Engine if it was started.
func (l *Library) Close() error {
	l.mu.Lock()
	l.closed = true
	eng := l.engine
	l.engine = nil
	l.mu.Unlock()
	if eng != nil {
		return eng.Close()
	}
	return nil
}

func (l *Library) ensureEngine() *docsearch.Engine {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	if l.engine == nil {
		_ = os.MkdirAll(l.corpusDir, 0o755)
		l.engine = docsearch.NewEngineWithOptions(docsearch.EngineOptions{
			Roots:      []string{l.corpusDir},
			Extensions: []string{"md"},
			IdxPath:    l.indexPath,
			MaxFiles:   fastxivMaxFiles,
		})
	}
	return l.engine
}

// ReloadCitations reloads `citations.tsv` if its mtime changed on disk.
func (l *Library) ReloadCitations() *Citations {
	info, err := os.Stat(l.citesPath)
	l.mu.Lock()
	defer l.mu.Unlock()
	if err == nil && !info.ModTime().Equal(l.citesMtime) {
		l.cites = LoadCitations(l.citesPath)
		l.citesMtime = info.ModTime()
	}
	return l.cites
}

// Rebuild triggers an asynchronous full index rebuild (folding in harvested papers).
func (l *Library) Rebuild() {
	if eng := l.ensureEngine(); eng != nil {
		eng.Rebuild()
	}
}

// Stats returns docsearch engine stats if the engine is loaded.
func (l *Library) Stats() (docsearch.Stats, bool) {
	l.mu.Lock()
	eng := l.engine
	l.mu.Unlock()
	if eng == nil {
		return docsearch.Stats{}, false
	}
	return eng.Stats(), true
}

// Paper reads a single paper from the local corpus by ID or URL.
func (l *Library) Paper(rawID string) (*Paper, bool) {
	id, ok := NormalizeID(rawID)
	if !ok {
		return nil, false
	}
	raw, err := os.ReadFile(filepath.Join(l.corpusDir, RelPath(id)))
	if err != nil {
		return nil, false
	}
	p := ParseMarkdown(id, string(raw))
	return &p, true
}

// SavePaper writes a fetched Paper into the local corpus so future lookups and searches find it.
func (l *Library) SavePaper(p Paper) error {
	p.CapAuthors()
	path := filepath.Join(l.corpusDir, RelPath(p.ID))
	if err := writeFileAtomic(path, []byte(p.ToMarkdown())); err != nil {
		return err
	}
	l.mu.Lock()
	eng := l.engine
	l.mu.Unlock()
	if eng != nil {
		eng.MaybeRefreshAsync()
	}
	return nil
}

// Search executes a local BM25 + entity-graph search with optional date/category filters and citation prior.
func (l *Library) Search(ctx context.Context, q Query) (Answer, error) {
	t0 := time.Now()
	if q.K <= 0 {
		q.K = 10
	}
	eng := l.ensureEngine()
	if eng == nil {
		return Answer{}, fmt.Errorf("arXiv library is closed")
	}
	cites := l.ReloadCitations()
	prior := l.defaultPrior
	if q.Prior != nil {
		prior = *q.Prior
	}
	if cites.Empty() {
		prior = 0
	}
	filtered := !q.Since.isZero() || !q.Until.isZero() || len(q.Categories) > 0 || q.ExcludeID != ""
	want := q.K
	if prior > 0 {
		pool := q.Pool
		if pool <= 0 {
			pool = l.defaultPool
		}
		if pool > want {
			want = pool
		}
	}
	fetch := want
	if filtered {
		fetch = min(max(want*20, 50), 2000)
	}
	graphOn := true
	res, ok := eng.Search(ctx, q.Text, docsearch.SearchOpts{
		K:          fetch,
		MaxPerFile: 1,
		Graph:      &graphOn,
	}, 15*time.Second)
	if !ok {
		return Answer{}, fmt.Errorf("arXiv index is still building; retry in a moment")
	}

	topScore := 1.0
	if len(res.Hits) > 0 && res.Hits[0].Score > 0 {
		topScore = res.Hits[0].Score
	}
	now := time.Now()
	found := make([]Found, 0, want)
	for _, hit := range res.Hits {
		if len(found) >= want {
			break
		}
		absPath := hit.AbsPath
		if absPath == "" {
			absPath = filepath.Join(l.corpusDir, hit.Path)
		}
		id, ok := IDOfPath(absPath)
		if !ok {
			continue
		}
		if q.ExcludeID != "" && id == q.ExcludeID {
			continue
		}
		if !q.Since.isZero() || !q.Until.isZero() {
			y, m, ok := IDMonth(id)
			if !ok || beforeSince(y, m, q.Since) || afterUntil(y, m, q.Until) {
				continue
			}
		}
		raw, err := os.ReadFile(absPath)
		if err != nil {
			continue
		}
		p := ParseMarkdown(id, string(raw))
		if len(q.Categories) > 0 && !MatchesCategories(p.Categories, q.Categories) {
			continue
		}
		n, hasCites := cites.Get(id)
		score := hit.Score/math.Max(topScore, 1e-12) + CitationPrior(prior, n, hasCites, id, now)
		found = append(found, Found{Paper: p, Citations: n, HasCites: hasCites, Score: score})
	}
	if prior > 0 {
		sort.SliceStable(found, func(i, j int) bool {
			return found[i].Score > found[j].Score
		})
	}
	if len(found) > q.K {
		found = found[:q.K]
	}
	return Answer{
		Found:    found,
		Elapsed:  time.Since(t0),
		Entities: res.Entities,
	}, nil
}

// Related finds papers similar to p using its title and abstract as the graph-assisted query.
func (l *Library) Related(ctx context.Context, p Paper, k int) (Answer, error) {
	text := p.Title + ". " + p.Abstract
	if len(text) > 1200 {
		text = truncateUTF8(text, 1200)
	}
	return l.Search(ctx, Query{
		Text:      text,
		K:         k,
		ExcludeID: p.ID,
	})
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func cutRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	out := string(runes[:maxRunes])
	if idx := strings.LastIndexByte(out, ' '); idx > 0 {
		out = out[:idx]
	}
	return out + " ..."
}

func formatMonth(p Paper) string {
	if y, m, ok := p.Month(); ok {
		return fmt.Sprintf("%04d-%02d", y, m)
	}
	return "?"
}

func formatAuthors(p Paper, maxShown int) string {
	total := len(p.Authors) + p.MoreAuthors
	shown := p.Authors
	if maxShown > 0 && len(shown) > maxShown {
		shown = shown[:maxShown]
	}
	s := strings.Join(shown, ", ")
	if maxShown > 0 && total > maxShown {
		s += fmt.Sprintf(" et al. (%d authors)", total)
	} else if p.MoreAuthors > 0 {
		s += fmt.Sprintf(" and %d more", p.MoreAuthors)
	}
	return s
}

// FormatAnswer formats search results compactly for the LLM with arXiv IDs, citations, and abstracts.
func FormatAnswer(a Answer, query string, detail int) string {
	var b strings.Builder
	ms := float64(a.Elapsed.Microseconds()) / 1000.0
	if len(a.Found) == 0 {
		fmt.Fprintf(&b, "No papers found for %q (%.1f ms). Try other words, fewer filters, or run `/fastxiv harvest`.\n", query, ms)
		return b.String()
	}
	plural := "s"
	if len(a.Found) == 1 {
		plural = ""
	}
	fmt.Fprintf(&b, "%d paper%s for %q (%.1f ms)", len(a.Found), plural, query, ms)
	if len(a.Entities) > 0 {
		shown := a.Entities
		more := ""
		if len(shown) > 8 {
			shown = shown[:8]
			more = ", ..."
		}
		fmt.Fprintf(&b, "; names linked in the graph: %s%s", strings.Join(shown, ", "), more)
	}
	b.WriteString(":\n")
	for i, f := range a.Found {
		p := f.Paper
		fmt.Fprintf(&b, "\n%d. [%s] %s\n", i+1, p.ID, p.Title)
		cited := ""
		if f.HasCites {
			cp := "s"
			if f.Citations == 1 {
				cp = ""
			}
			cited = fmt.Sprintf(" · %d citation%s", f.Citations, cp)
		}
		fmt.Fprintf(&b, "   %s · %s%s · %s\n", formatMonth(p), strings.Join(p.Categories, " "), cited, formatAuthors(p, authorsShown))
		if i < detail {
			if p.Comments != "" {
				fmt.Fprintf(&b, "   Comments: %s\n", cutRunes(p.Comments, 160))
			}
			fmt.Fprintf(&b, "   %s\n", cutRunes(p.Abstract, abstractChars))
		}
	}
	return b.String()
}

// FormatPaper formats a single Paper's full metadata and abstract.
func FormatPaper(p Paper) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", p.Title)
	fmt.Fprintf(&b, "arXiv: %s · submitted %s", p.ID, formatMonth(p))
	if p.Updated != "" {
		fmt.Fprintf(&b, " · updated %s", p.Updated)
	}
	b.WriteByte('\n')
	fmt.Fprintf(&b, "Authors: %s\n", formatAuthors(p, 0))
	fmt.Fprintf(&b, "Categories: %s\n", strings.Join(p.Categories, " "))
	if p.Comments != "" {
		fmt.Fprintf(&b, "Comments: %s\n", p.Comments)
	}
	if p.Journal != "" {
		fmt.Fprintf(&b, "Journal: %s\n", p.Journal)
	}
	if p.DOI != "" {
		fmt.Fprintf(&b, "DOI: %s\n", p.DOI)
	}
	fmt.Fprintf(&b, "Links: https://arxiv.org/abs/%s · https://arxiv.org/pdf/%s · https://www.alphaxiv.org/abs/%s\n\n%s\n",
		p.ID, p.ID, p.ID, p.Abstract)
	return b.String()
}
