package feynmanext

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding/fastxivext"
)

const (
	maxArxivExactResults = 100
	arxivMax429Retries   = 2
)

var (
	arxivSearchCmdRe    = regexp.MustCompile(`(?i)^arxiv_search\b`)
	arxivGetPapersCmdRe = regexp.MustCompile(`(?i)^arxiv_get_papers(?::|\s+)?`)
	arxivURLPrefixRe    = regexp.MustCompile(`(?i)^https?://(?:(?:export\.|www\.)?arxiv\.org|ar5iv\.labs\.arxiv\.org|(?:www\.)?alphaxiv\.org)/(?:abs|pdf|html|overview)/`)
	arxivSchemePrefixRe = regexp.MustCompile(`(?i)^arxiv:`)
	arxivPDFSuffixRe    = regexp.MustCompile(`(?i)\.pdf$`)
	arxivIDPatternRe    = regexp.MustCompile(`^(\d{4}\.\d{4,5}|[a-z][a-z-]*(?:\.[A-Za-z-]+)?/\d{7})(v\d+)?$`)
	arxivSplitTokenRe   = regexp.MustCompile(`[,\s]+`)
	arxivExplicitVerRe  = regexp.MustCompile(`^(.*?)v(\d+)$`)

	arxivTopicParamRe   = regexp.MustCompile(`(?i)&?\b(?:max_results|start|sortBy|sortOrder)=[^&\s]*`)
	arxivTopicDateRe    = regexp.MustCompile(`(?i)\b(?:AND|OR|ANDNOT)\s+submittedDate:\[[^\]]*\]`)
	arxivTopicSearchQRe = regexp.MustCompile(`(?i)\bsearch_query[=_:]+`)
	arxivTopicFieldRe   = regexp.MustCompile(`(?i)\b(?:all|ti|abs|au|cat|co|jr):`)
	arxivTopicPunctRe   = regexp.MustCompile(`[&"()]`)
)

func normalizeArxivQueryID(raw string) string {
	s := strings.TrimSpace(raw)
	s = arxivURLPrefixRe.ReplaceAllString(s, "")
	s = arxivSchemePrefixRe.ReplaceAllString(s, "")
	if idx := strings.IndexAny(s, "?#"); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimSuffix(s, "/")
	s = arxivPDFSuffixRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

func arxivTopicText(query string) string {
	s := arxivTopicParamRe.ReplaceAllString(query, " ")
	s = arxivTopicDateRe.ReplaceAllString(s, " ")
	s = arxivTopicSearchQRe.ReplaceAllString(s, " ")
	s = arxivTopicFieldRe.ReplaceAllString(s, " ")
	s = arxivTopicPunctRe.ReplaceAllString(s, " ")
	return scienceCollapseWS(s)
}

func (c *scienceClient) fastxivEnabled() bool {
	if c.fastxivEnabledFn != nil {
		return c.fastxivEnabledFn()
	}
	return fastxivext.IsEnabled()
}

func (c *scienceClient) fastxivDataDir() string {
	if c.fastxivDataDirFn != nil {
		return c.fastxivDataDirFn()
	}
	return fastxivext.LoadSettings().DataDir
}

func lookupFastxivLocalRecord(corpusDir, bareID string) (map[string]any, bool) {
	if corpusDir == "" || bareID == "" {
		return nil, false
	}
	path := filepath.Join(corpusDir, fastxivext.RelPath(bareID))
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	p := fastxivext.ParseMarkdown(bareID, string(raw))
	if p.Title == "" && p.Abstract == "" {
		return nil, false
	}

	authors := p.Authors
	if len(authors) > 8 {
		authors = authors[:8]
	}
	if authors == nil {
		authors = []string{}
	}
	categories := p.Categories
	if categories == nil {
		categories = []string{}
	}

	rec := map[string]any{
		"arxiv_id":   bareID,
		"title":      scienceCollapseWS(p.Title),
		"abstract":   scienceCollapseWS(p.Abstract),
		"authors":    authors,
		"categories": categories,
		"abs_url":    "https://arxiv.org/abs/" + bareID,
		"pdf_url":    "https://arxiv.org/pdf/" + bareID,
		"cache":      "fastxiv",
	}
	if len(categories) > 0 {
		rec["primary_category"] = categories[0]
	}
	if p.Updated != "" {
		rec["updated"] = p.Updated
	}
	if p.DOI != "" {
		rec["doi"] = p.DOI
		rec["doi_url"] = scienceDOIURL(p.DOI)
	}
	if p.Journal != "" {
		rec["journal_ref"] = p.Journal
	}
	if p.Comments != "" {
		rec["comment"] = p.Comments
	}
	return rec, true
}

type arxivAtomFeed struct {
	Entries []arxivAtomEntry `xml:"entry"`
}

type arxivAtomEntry struct {
	ID              string          `xml:"id"`
	Title           string          `xml:"title"`
	Summary         string          `xml:"summary"`
	Published       string          `xml:"published"`
	Updated         string          `xml:"updated"`
	DOI             string          `xml:"doi"`
	JournalRef      string          `xml:"journal_ref"`
	Comment         string          `xml:"comment"`
	PrimaryCategory arxivAtomCat    `xml:"primary_category"`
	Categories      []arxivAtomCat  `xml:"category"`
	Authors         []arxivAtomAuth `xml:"author"`
	Links           []arxivAtomLink `xml:"link"`
}

type arxivAtomCat struct {
	Term string `xml:"term,attr"`
}

type arxivAtomAuth struct {
	Name string `xml:"name"`
}

type arxivAtomLink struct {
	Href  string `xml:"href,attr"`
	Title string `xml:"title,attr"`
	Type  string `xml:"type,attr"`
}

func parseArxivAtomEntry(e arxivAtomEntry) (map[string]any, string, string, int, bool) {
	idURL := strings.TrimSpace(e.ID)
	if idURL == "" {
		return nil, "", "", 0, false
	}
	idVersioned := idURL
	if idx := strings.LastIndex(idURL, "/abs/"); idx >= 0 {
		idVersioned = idURL[idx+len("/abs/"):]
	} else if idx := strings.LastIndex(idURL, "/"); idx >= 0 {
		idVersioned = idURL[idx+1:]
	}
	bare := idVersioned
	verNum := 0
	hasVer := false
	if m := arxivExplicitVerRe.FindStringSubmatch(idVersioned); len(m) == 3 {
		bare = m[1]
		if n, err := strconv.Atoi(m[2]); err == nil {
			verNum = n
			hasVer = true
		}
	}

	authors := make([]string, 0, min(len(e.Authors), 8))
	for _, a := range e.Authors {
		if len(authors) >= 8 {
			break
		}
		if name := strings.TrimSpace(a.Name); name != "" {
			authors = append(authors, name)
		}
	}
	categories := make([]string, 0, len(e.Categories))
	for _, cat := range e.Categories {
		if term := strings.TrimSpace(cat.Term); term != "" {
			categories = append(categories, term)
		}
	}

	var pdfURL string
	for _, l := range e.Links {
		if strings.EqualFold(strings.TrimSpace(l.Title), "pdf") || strings.EqualFold(strings.TrimSpace(l.Type), "application/pdf") {
			pdfURL = strings.TrimSpace(l.Href)
			break
		}
	}

	rec := map[string]any{
		"arxiv_id":     bare,
		"id_versioned": idVersioned,
		"authors":      authors,
		"categories":   categories,
		"abs_url":      idURL,
	}
	if hasVer {
		rec["version"] = verNum
	}
	if title := scienceCollapseWS(e.Title); title != "" {
		rec["title"] = title
	}
	if abs := scienceCollapseWS(e.Summary); abs != "" {
		rec["abstract"] = abs
	}
	if pub := strings.TrimSpace(e.Published); pub != "" {
		rec["published"] = pub
	}
	if upd := strings.TrimSpace(e.Updated); upd != "" {
		rec["updated"] = upd
	}
	if pc := strings.TrimSpace(e.PrimaryCategory.Term); pc != "" {
		rec["primary_category"] = pc
	}
	if doi := strings.TrimSpace(e.DOI); doi != "" {
		rec["doi"] = doi
		rec["doi_url"] = scienceDOIURL(doi)
	}
	if jr := strings.TrimSpace(e.JournalRef); jr != "" {
		rec["journal_ref"] = jr
	}
	if cmt := strings.TrimSpace(e.Comment); cmt != "" {
		rec["comment"] = cmt
	}
	if pdfURL != "" {
		rec["pdf_url"] = pdfURL
	}
	return rec, bare, idVersioned, verNum, true
}

func (c *scienceClient) fetchArxivAtomXML(ctx context.Context, rawURL string) (string, error) {
	parsedURL, _ := url.Parse(rawURL)
	host := "export.arxiv.org"
	if parsedURL != nil && parsedURL.Hostname() != "" {
		host = parsedURL.Hostname()
	}
	headers := map[string]string{
		"Accept":     "application/atom+xml, application/xml;q=0.9, text/xml;q=0.8",
		"User-Agent": scienceDBUserAgent,
	}

	for attempt := 0; ; attempt++ {
		var text string
		var retryWait *time.Duration
		var attemptErr error

		err := c.arxivPacer.Do(ctx, c.arxivMinGap, func(ctx context.Context) error {
			status, statusText, hdr, body, err := scienceDoHTTP(ctx, c.client(), c.timeout(), rawURL, headers)
			if err != nil {
				attemptErr = err
				return nil
			}
			if status == http.StatusTooManyRequests && attempt < arxivMax429Retries {
				backoff := (c.arxivRetryBase << attempt) + c.jitter(c.arxivRetryJitterMax)
				if c.arxivRetryMax > 0 && backoff > c.arxivRetryMax {
					backoff = c.arxivRetryMax
				}
				if ra, ok := parseScienceRetryAfter(hdr.Get("Retry-After")); ok {
					backoff = ra
				}
				if c.arxivRetryMax > 0 && backoff > c.arxivRetryMax {
					backoff = c.arxivRetryMax
				}
				retryWait = &backoff
				return nil
			}
			if status < 200 || status >= 300 {
				attemptErr = scienceHTTPStatusErr(host, status, statusText, hdr)
				return nil
			}
			text = string(body)
			return nil
		})
		if err != nil {
			return "", err
		}
		if attemptErr != nil {
			return "", attemptErr
		}
		if retryWait == nil {
			return text, nil
		}
		if err := c.sleep(ctx, *retryWait); err != nil {
			return "", err
		}
	}
}

func (c *scienceClient) searchArxiv(ctx context.Context, req scienceSearchRequest) (map[string]any, error) {
	query, err := scienceCleanQuery(req.Query, "")
	if err != nil {
		return nil, err
	}
	if arxivSearchCmdRe.MatchString(query) {
		return nil, errors.New("arXiv topic search was removed. Search with source semanticscholar or openalex, then look up arXiv IDs here.")
	}

	stripped := strings.TrimSpace(arxivGetPapersCmdRe.ReplaceAllString(query, ""))
	flags, text := scienceParseKeyValueQuery(stripped)
	rawList := flags["ids"]
	if rawList == "" {
		rawList = text
	}

	var requested []string
	for _, tok := range arxivSplitTokenRe.Split(rawList, -1) {
		tok = strings.TrimSpace(tok)
		if tok != "" {
			requested = append(requested, tok)
			if len(requested) >= maxArxivExactResults {
				break
			}
		}
	}

	ids := make([]string, 0, len(requested))
	notFound := make([]string, 0)
	for _, raw := range requested {
		norm := normalizeArxivQueryID(raw)
		if norm != "" && arxivIDPatternRe.MatchString(norm) {
			ids = append(ids, norm)
		} else {
			notFound = append(notFound, raw)
		}
	}
	if len(ids) == 0 {
		topicSource := text
		if topicSource == "" {
			topicSource = stripped
		}
		return nil, &arxivTopicQueryError{
			Message: fmt.Sprintf("No arXiv IDs found in %q. The arxiv source only looks up papers by ID; search topics with source semanticscholar or openalex.", query),
			Topic:   arxivTopicText(topicSource),
		}
	}

	type keyedRecord struct {
		rec       map[string]any
		version   int
		fromCache bool
	}
	byID := make(map[string]*keyedRecord, len(ids))
	liveIDs := make([]string, 0, len(ids))
	liveSeen := make(map[string]struct{}, len(ids))
	endpoints := make([]string, 0, 2)
	cacheHits := 0

	var corpusDir string
	if c.fastxivEnabled() {
		if dd := strings.TrimSpace(c.fastxivDataDir()); dd != "" {
			corpusDir = filepath.Join(dd, "corpus")
		}
	}

	for _, id := range ids {
		// Explicit vN version pins bypass the version-free fastxiv cache so callers get the exact requested version.
		if corpusDir != "" && !arxivExplicitVerRe.MatchString(id) {
			if rec, ok := lookupFastxivLocalRecord(corpusDir, id); ok {
				if _, exists := byID[id]; !exists {
					byID[id] = &keyedRecord{rec: rec, fromCache: true}
				}
				cacheHits++
				continue
			}
		}
		if _, dup := liveSeen[id]; !dup {
			liveSeen[id] = struct{}{}
			liveIDs = append(liveIDs, id)
		}
	}
	if cacheHits > 0 {
		endpoints = append(endpoints, "fastxiv://local-corpus")
	}

	if len(liveIDs) > 0 {
		q := url.Values{}
		q.Set("id_list", strings.Join(liveIDs, ","))
		q.Set("max_results", strconv.Itoa(len(liveIDs)))
		liveURL := c.arxivQueryURL + "?" + q.Encode()
		endpoints = append(endpoints, liveURL)

		xmlBody, err := c.fetchArxivAtomXML(ctx, liveURL)
		if err != nil {
			if isTimeoutErr(err) {
				return nil, &arxivUnavailableError{
					Message: fmt.Sprintf("no answer within %d s", max(1, int(c.timeout().Seconds()))),
					IDs:     ids,
				}
			}
			var reqErr *scienceRequestError
			if errors.As(err, &reqErr) && (reqErr.Status == http.StatusTooManyRequests || reqErr.Status >= 500) {
				return nil, &arxivUnavailableError{
					Message: reqErr.Message,
					IDs:     ids,
				}
			}
			return nil, err
		}

		// Go's encoding/xml does not expand external entities by default (XXE-safe).
		var feed arxivAtomFeed
		if err := xml.Unmarshal([]byte(xmlBody), &feed); err != nil {
			return nil, fmt.Errorf("arXiv returned invalid Atom XML: %w", err)
		}
		if len(feed.Entries) == 1 && strings.Contains(feed.Entries[0].ID, "/api/errors") {
			detail := scienceCollapseWS(feed.Entries[0].Summary)
			if detail == "" {
				detail = scienceCollapseWS(feed.Entries[0].Title)
			}
			if detail == "" {
				detail = "unknown error"
			}
			return nil, fmt.Errorf("arXiv API error: %s", detail)
		}

		for _, entry := range feed.Entries {
			rec, bare, idVer, verNum, ok := parseArxivAtomEntry(entry)
			if !ok {
				continue
			}
			kr := &keyedRecord{rec: rec, version: verNum}
			if bare != "" {
				existing, exists := byID[bare]
				if !exists || (!existing.fromCache && verNum >= existing.version) {
					byID[bare] = kr
				}
			}
			if idVer != "" {
				byID[idVer] = kr
			}
		}
	}

	rows := make([]map[string]any, 0, len(ids))
	duplicates := make([]map[string]any, 0)
	seenPtr := make(map[*keyedRecord]string, len(ids))
	for _, id := range ids {
		kr := byID[id]
		if kr == nil {
			notFound = append(notFound, id)
			continue
		}
		if firstID, dup := seenPtr[kr]; dup {
			duplicates = append(duplicates, map[string]any{
				"requested":   id,
				"resolved_as": firstID,
			})
			continue
		}
		seenPtr[kr] = id
		rows = append(rows, kr.rec)
	}

	return map[string]any{
		"schema":      scienceDBSchema,
		"source":      "arxiv",
		"query":       query,
		"mode":        "arxiv_get_papers",
		"n_requested": len(requested),
		"n_found":     len(rows),
		"cache_hits":  cacheHits,
		"duplicates":  duplicates,
		"not_found":   notFound,
		"records":     rows,
		"results":     rows,
		"provenance": map[string]any{
			"docs":      "https://info.arxiv.org/help/api/user-manual.html",
			"endpoints": endpoints,
		},
	}, nil
}
