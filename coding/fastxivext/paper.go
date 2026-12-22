// Package fastxivext provides microPi's opt-in built-in local arXiv search extension (`builtin:fastxiv`).
//
// µPi: Go port of Code000-211/FastXiV built directly on internal/docsearch (BM25 + entity graph +
// personalized PageRank) with configurable arXiv category tags, OAI-PMH incremental harvesting,
// Semantic Scholar citation prior re-ranking, and live arXiv Atom fallback for unknown paper IDs.
package fastxivext

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// maxStoredAuthors caps the author list kept in each local corpus Markdown file (matching FastXiV).
	maxStoredAuthors = 25
	// DefaultAtomAPIURL is arXiv's Atom query endpoint for live single-paper lookups.
	DefaultAtomAPIURL = "https://export.arxiv.org/api/query"
)

// Paper holds the normalized metadata and abstract of one arXiv paper.
type Paper struct {
	ID          string
	Title       string
	Authors     []string
	MoreAuthors int
	Categories  []string
	Updated     string
	Comments    string
	Journal     string
	DOI         string
	Abstract    string
}

// Squash collapses runs of whitespace (arXiv's XML wraps and indents titles and abstracts).
func Squash(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// NormalizeID normalizes an arXiv identifier or URL (e.g. "arXiv:2405.12345v2",
// "https://arxiv.org/abs/2405.12345", "https://www.alphaxiv.org/abs/2405.1234",
// "cs/0601001") into a bare version-free ID.
func NormalizeID(raw string) (string, bool) {
	return normalizeIDKeepVersion(raw, false)
}

func normalizeIDKeepVersion(raw string, keepVersion bool) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, " \t\r\n\\") {
		return "", false
	}
	for _, marker := range []string{"/abs/", "/pdf/", "/html/", "/e-print/", "/overview/"} {
		if idx := strings.Index(s, marker); idx >= 0 {
			s = s[idx+len(marker):]
			break
		}
	}
	if len(s) >= 6 && strings.EqualFold(s[:6], "arxiv:") {
		s = strings.TrimSpace(s[6:])
	}
	if idx := strings.IndexAny(s, "?#"); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimSuffix(s, "/")
	s = strings.TrimSuffix(s, ".pdf")
	if strings.Contains(s, "..") {
		return "", false
	}
	version := ""
	if v := strings.LastIndexByte(s, 'v'); v > 0 && v+1 < len(s) && isASCIIDigits(s[v+1:]) {
		version = s[v:]
		s = s[:v]
	}
	if archive, number, ok := strings.Cut(s, "/"); ok {
		// Old style: archive/YYMMNNN.
		if archive == "" || len(number) != 7 || !isASCIIDigits(number) {
			return "", false
		}
		for i := 0; i < len(archive); i++ {
			c := archive[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '.') {
				return "", false
			}
		}
		if keepVersion {
			return s + version, true
		}
		return s, true
	}
	// New style: YYMM.NNNN or YYMM.NNNNN.
	a, b, ok := strings.Cut(s, ".")
	if !ok || len(a) != 4 || len(b) < 4 || len(b) > 5 || !isASCIIDigits(a) || !isASCIIDigits(b) {
		return "", false
	}
	if keepVersion {
		return s + version, true
	}
	return s, true
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// IDMonth returns the submission (year, month) encoded in an arXiv ID's YYMM prefix.
func IDMonth(id string) (int, int, bool) {
	digits := id
	if idx := strings.LastIndexByte(id, '/'); idx >= 0 {
		digits = id[idx+1:]
	}
	if len(digits) < 4 {
		return 0, 0, false
	}
	yy, err1 := strconv.Atoi(digits[0:2])
	mm, err2 := strconv.Atoi(digits[2:4])
	if err1 != nil || err2 != nil || mm < 1 || mm > 12 {
		return 0, 0, false
	}
	year := 2000 + yy
	if yy >= 91 {
		year = 1900 + yy
	}
	return year, mm, true
}

// RelPath returns the corpus-relative Markdown path for an arXiv ID (`YYMM/<id>.md`).
func RelPath(id string) string {
	number := id
	if idx := strings.LastIndexByte(id, '/'); idx >= 0 {
		number = id[idx+1:]
	}
	month := "0000"
	if len(number) >= 4 {
		month = number[0:4]
	}
	return filepath.Join(month, strings.ReplaceAll(id, "/", "_")+".md")
}

// IDOfPath recovers an arXiv ID from a corpus file path.
func IDOfPath(path string) (string, bool) {
	base := filepath.Base(path)
	if !strings.HasSuffix(base, ".md") {
		return "", false
	}
	stem := strings.TrimSuffix(base, ".md")
	if stem == "" {
		return "", false
	}
	return strings.ReplaceAll(stem, "_", "/"), true
}

// CapAuthors truncates Authors to maxStoredAuthors and records the overflow in MoreAuthors.
func (p *Paper) CapAuthors() {
	if len(p.Authors) > maxStoredAuthors {
		p.MoreAuthors += len(p.Authors) - maxStoredAuthors
		p.Authors = p.Authors[:maxStoredAuthors]
	}
}

// Month returns the submission (year, month) derived from p.ID.
func (p Paper) Month() (int, int, bool) {
	return IDMonth(p.ID)
}

// ToMarkdown serializes p into FastXiV's corpus Markdown format.
func (p Paper) ToMarkdown() string {
	var b strings.Builder
	b.Grow(len(p.Abstract) + 512)
	b.WriteString("# ")
	b.WriteString(strings.TrimSpace(strings.TrimLeft(p.Title, "#")))
	b.WriteString("\n\n")
	if len(p.Authors) > 0 {
		b.WriteString("Authors: ")
		b.WriteString(strings.Join(p.Authors, ", "))
		if p.MoreAuthors > 0 {
			fmt.Fprintf(&b, " and %d more", p.MoreAuthors)
		}
		b.WriteByte('\n')
	}
	b.WriteString("Categories: ")
	b.WriteString(strings.Join(p.Categories, " "))
	b.WriteByte('\n')
	if p.Updated != "" {
		fmt.Fprintf(&b, "Updated: %s\n", p.Updated)
	}
	if p.Comments != "" {
		fmt.Fprintf(&b, "Comments: %s\n", p.Comments)
	}
	if p.Journal != "" {
		fmt.Fprintf(&b, "Journal: %s\n", p.Journal)
	}
	if p.DOI != "" {
		fmt.Fprintf(&b, "DOI: %s\n", p.DOI)
	}
	b.WriteByte('\n')
	b.WriteString(strings.TrimSpace(strings.TrimLeft(p.Abstract, "#`~")))
	b.WriteByte('\n')
	return b.String()
}

// ParseMarkdown parses FastXiV's corpus Markdown format back into a Paper.
func ParseMarkdown(id, text string) Paper {
	p := Paper{ID: id}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if len(lines) > 0 {
		p.Title = strings.TrimSpace(strings.TrimLeft(lines[0], "#"))
	}
	inMeta := false
	var body []string
	for _, line := range lines[1:] {
		if len(body) == 0 && !inMeta && line == "" {
			inMeta = true
			continue
		}
		if inMeta {
			if line == "" {
				inMeta = false
				body = append(body, "")
				continue
			}
			key, val, ok := strings.Cut(line, ": ")
			if !ok {
				continue
			}
			switch key {
			case "Authors":
				names := val
				if idx := strings.LastIndex(val, " and "); idx >= 0 && strings.HasSuffix(val, " more") {
					tail := strings.TrimSuffix(val[idx+len(" and "):], " more")
					if n, err := strconv.Atoi(tail); err == nil {
						names = val[:idx]
						p.MoreAuthors = n
					}
				}
				if names != "" {
					p.Authors = strings.Split(names, ", ")
				}
			case "Categories":
				p.Categories = strings.Fields(val)
			case "Updated":
				p.Updated = val
			case "Comments":
				p.Comments = val
			case "Journal":
				p.Journal = val
			case "DOI":
				p.DOI = val
			}
		} else {
			body = append(body, line)
		}
	}
	p.Abstract = strings.TrimSpace(strings.Join(body, "\n"))
	return p
}

type atomFeed struct {
	Entries []atomEntry `xml:"entry"`
}

type atomEntry struct {
	ID         string         `xml:"id"`
	Title      string         `xml:"title"`
	Summary    string         `xml:"summary"`
	Updated    string         `xml:"updated"`
	Comment    string         `xml:"comment"`
	JournalRef string         `xml:"journal_ref"`
	DOI        string         `xml:"doi"`
	Authors    []atomAuthor   `xml:"author"`
	Categories []atomCategory `xml:"category"`
}

type atomAuthor struct {
	Name string `xml:"name"`
}

type atomCategory struct {
	Term string `xml:"term,attr"`
}

// FetchLivePaper fetches a single arXiv paper by normalized ID via arXiv's Atom API.
func FetchLivePaper(ctx context.Context, client *http.Client, baseURL, rawID string) (*Paper, error) {
	id, ok := NormalizeID(rawID)
	if !ok {
		return nil, fmt.Errorf("invalid arXiv ID %q", rawID)
	}
	if baseURL == "" {
		baseURL = DefaultAtomAPIURL
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	reqURL := baseURL + "?id_list=" + url.QueryEscape(id)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "microPi-fastxiv/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("arXiv API HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	return parseAtomPaper(id, raw)
}

func parseAtomPaper(wantID string, data []byte) (*Paper, error) {
	var feed atomFeed
	if err := xml.Unmarshal(data, &feed); err != nil {
		return nil, fmt.Errorf("parse arXiv Atom response: %w", err)
	}
	for _, e := range feed.Entries {
		title := Squash(e.Title)
		if title == "" || strings.EqualFold(title, "Error") {
			continue
		}
		id := wantID
		if norm, ok := NormalizeID(e.ID); ok {
			id = norm
		}
		authors := make([]string, 0, len(e.Authors))
		for _, a := range e.Authors {
			if name := Squash(a.Name); name != "" {
				authors = append(authors, name)
			}
		}
		cats := make([]string, 0, len(e.Categories))
		for _, c := range e.Categories {
			if term := strings.TrimSpace(c.Term); term != "" {
				cats = append(cats, term)
			}
		}
		updated := strings.TrimSpace(e.Updated)
		if len(updated) >= 10 {
			updated = updated[:10]
		}
		p := &Paper{
			ID:         id,
			Title:      title,
			Authors:    authors,
			Categories: cats,
			Updated:    updated,
			Comments:   Squash(e.Comment),
			Journal:    Squash(e.JournalRef),
			DOI:        Squash(e.DOI),
			Abstract:   Squash(e.Summary),
		}
		p.CapAuthors()
		return p, nil
	}
	return nil, fmt.Errorf("paper %s not found on arXiv", wantID)
}
