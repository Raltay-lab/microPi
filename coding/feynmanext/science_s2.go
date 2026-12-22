package feynmanext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

const (
	semanticScholarFields = "title,year,authors,venue,citationCount,externalIds,openAccessPdf,abstract"
	semanticScholarKeyURL = "https://www.semanticscholar.org/product/api#api-key-form"
)

var (
	s2LeadingSemanticRe = regexp.MustCompile(`(?i)^\s*semantic:\s*`)
	s2YearFlagRe        = regexp.MustCompile(`(?i)\byear_(from|to)=(\d{4})\b`)
)

func semanticScholarAPIKey() string {
	if key := strings.TrimSpace(os.Getenv("SEMANTIC_SCHOLAR_API_KEY")); key != "" {
		return key
	}
	return strings.TrimSpace(os.Getenv("S2_API_KEY"))
}

// parseSemanticScholarQuery strips leading `semantic:` and extracts year_from/year_to
// into Semantic Scholar's `YYYY-YYYY` year filter syntax.
func parseSemanticScholarQuery(raw string) (string, string) {
	var from, to string
	cleaned := s2LeadingSemanticRe.ReplaceAllString(raw, "")
	cleaned = s2YearFlagRe.ReplaceAllStringFunc(cleaned, func(match string) string {
		parts := s2YearFlagRe.FindStringSubmatch(match)
		if len(parts) == 3 {
			if strings.EqualFold(parts[1], "from") {
				from = parts[2]
			} else {
				to = parts[2]
			}
		}
		return " "
	})
	query := scienceCollapseWS(cleaned)
	if from != "" || to != "" {
		return query, from + "-" + to
	}
	return query, ""
}

func (c *scienceClient) fetchSemanticScholarJSON(ctx context.Context, rawURL string) (map[string]any, error) {
	apiKey := semanticScholarAPIKey()
	maxAttempts := 2
	if apiKey != "" {
		maxAttempts = 6
	}
	parsedURL, _ := url.Parse(rawURL)
	host := "api.semanticscholar.org"
	if parsedURL != nil && parsedURL.Host != "" {
		host = parsedURL.Hostname()
	}

	headers := map[string]string{
		"Accept":     "application/json",
		"User-Agent": scienceDBUserAgent,
	}
	if apiKey != "" {
		headers["x-api-key"] = apiKey
	}

	for attempt := 1; ; attempt++ {
		status, statusText, respHdr, body, err := scienceDoHTTP(ctx, c.client(), c.timeout(), rawURL, headers)
		if err != nil {
			return nil, err
		}
		if status >= 200 && status < 300 {
			var payload map[string]any
			if err := json.Unmarshal(body, &payload); err != nil {
				return nil, fmt.Errorf("Semantic Scholar returned invalid JSON: %w", err)
			}
			if payload == nil {
				payload = map[string]any{}
			}
			return payload, nil
		}

		reqErr := scienceHTTPStatusErr(host, status, statusText, respHdr)
		if apiKey != "" && status == http.StatusForbidden {
			return nil, &scienceRequestError{
				Message: "Semantic Scholar rejected SEMANTIC_SCHOLAR_API_KEY (HTTP 403). Check the key, or unset it to use the shared pool; search with source openalex meanwhile.",
				Status:  http.StatusForbidden,
			}
		}
		if status != http.StatusTooManyRequests {
			return nil, reqErr
		}
		if attempt >= maxAttempts {
			msg := fmt.Sprintf("Semantic Scholar's shared anonymous pool is rate-limited (HTTP 429) after one retry. Set SEMANTIC_SCHOLAR_API_KEY (free key: %s) or search with source openalex.", semanticScholarKeyURL)
			if apiKey != "" {
				msg = fmt.Sprintf("Semantic Scholar rate-limited this API key (HTTP 429) after %d attempts. Wait and retry, or search with source openalex.", maxAttempts)
			}
			return nil, &scienceRequestError{
				Message: msg,
				Status:  http.StatusTooManyRequests,
			}
		}

		backoff := c.s2RetryBase << (attempt - 1)
		if reqErr.RetryAfter != nil {
			backoff = *reqErr.RetryAfter
		}
		if c.s2RetryMax > 0 && backoff > c.s2RetryMax {
			backoff = c.s2RetryMax
		}
		if err := c.sleep(ctx, backoff); err != nil {
			return nil, err
		}
	}
}

func normalizeSemanticScholarRecord(r map[string]any) (map[string]any, bool) {
	if r == nil {
		return nil, false
	}
	paperID := mapString(r, "paperId")
	if paperID == "" {
		return nil, false
	}
	ext := mapObj(r, "externalIds")
	doi := mapString(ext, "DOI")

	var authors []string
	if rawAuthors, ok := r["authors"].([]any); ok {
		for _, item := range rawAuthors {
			if len(authors) >= 8 {
				break
			}
			if aObj, ok := item.(map[string]any); ok {
				if name := mapString(aObj, "name"); name != "" {
					authors = append(authors, name)
				}
			}
		}
	}
	if authors == nil {
		authors = []string{}
	}

	rec := map[string]any{
		"paperId": paperID,
		"authors": authors,
		"url":     "https://www.semanticscholar.org/paper/" + paperID,
	}
	if title := mapString(r, "title"); title != "" {
		rec["title"] = title
	}
	if year, ok := mapInt(r, "year"); ok {
		rec["year"] = year
	}
	if venue := mapString(r, "venue"); venue != "" {
		rec["venue"] = venue
	}
	if cites, ok := mapInt(r, "citationCount"); ok {
		rec["citationCount"] = cites
	}
	if doi != "" {
		rec["doi"] = doi
		rec["doiUrl"] = scienceDOIURL(doi)
	}
	if arxivID := mapString(ext, "ArXiv"); arxivID != "" {
		rec["arxivId"] = arxivID
	}
	if pmid := mapString(ext, "PubMed"); pmid != "" {
		rec["pmid"] = pmid
	}
	if pdfURL := mapString(mapObj(r, "openAccessPdf"), "url"); pdfURL != "" {
		rec["openAccessPdf"] = pdfURL
	}
	if rawAbstract := mapString(r, "abstract"); rawAbstract != "" {
		rec["abstract"] = scienceTruncateText(rawAbstract, 600, "\u2026")
	}
	return rec, true
}

func (c *scienceClient) searchSemanticScholar(ctx context.Context, req scienceSearchRequest) (map[string]any, error) {
	clean, err := scienceCleanQuery(req.Query, "")
	if err != nil {
		return nil, err
	}
	query, year := parseSemanticScholarQuery(clean)
	if query == "" {
		return nil, errors.New("Science database search requires a non-empty query.")
	}
	limit := scienceSafeLimit(req.Limit, scienceDefaultLimit, scienceMaxLimit)
	base := strings.TrimRight(c.semanticScholarBase, "/")

	makeURL := func(sortMode string) string {
		rel := sortMode == "relevance"
		path := "/paper/search/bulk"
		if rel {
			path = "/paper/search"
		}
		q := url.Values{}
		q.Set("query", query)
		q.Set("fields", semanticScholarFields)
		if year != "" {
			q.Set("year", year)
		}
		if rel {
			q.Set("limit", strconv.Itoa(limit))
		} else {
			q.Set("sort", sortMode)
		}
		return base + path + "?" + q.Encode()
	}

	sortMode := "citationCount:desc"
	switch req.Sort {
	case "relevance":
		sortMode = "relevance"
	case "pub_date":
		sortMode = "publicationDate:desc"
	}

	endpoints := []string{makeURL(sortMode)}
	var note string

	payload, err := c.fetchSemanticScholarJSON(ctx, endpoints[0])
	if err != nil {
		var reqErr *scienceRequestError
		if sortMode != "relevance" || semanticScholarAPIKey() != "" || !errors.As(err, &reqErr) || reqErr.Status != http.StatusTooManyRequests {
			return nil, err
		}
		sortMode = "citationCount:desc"
		bulkURL := makeURL(sortMode)
		endpoints = append(endpoints, bulkURL)
		note = fmt.Sprintf("Relevance search was rate-limited (HTTP 429) on Semantic Scholar's shared anonymous pool, so these are citation-sorted bulk results. A free SEMANTIC_SCHOLAR_API_KEY avoids this: %s", semanticScholarKeyURL)
		payload, err = c.fetchSemanticScholarJSON(ctx, bulkURL)
		if err != nil {
			return nil, err
		}
	}

	results := make([]map[string]any, 0, limit)
	if data, ok := payload["data"].([]any); ok {
		for _, item := range data {
			if len(results) >= limit {
				break
			}
			if row, ok := item.(map[string]any); ok {
				if rec, ok := normalizeSemanticScholarRecord(row); ok {
					results = append(results, rec)
				}
			}
		}
	}

	totalCount := len(results)
	if t, ok := mapInt(payload, "total"); ok {
		totalCount = t
	}

	out := map[string]any{
		"schema":     scienceDBSchema,
		"source":     "semanticscholar",
		"query":      query,
		"sort":       sortMode,
		"totalCount": totalCount,
		"returned":   len(results),
		"results":    results,
		"provenance": map[string]any{
			"docs":      "https://api.semanticscholar.org/api-docs/graph",
			"license":   "https://www.semanticscholar.org/product/api/license",
			"endpoints": endpoints,
		},
	}
	if year != "" {
		out["year"] = year
	}
	if note != "" {
		out["note"] = note
	}
	return out, nil
}

func mapObj(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	if sub, ok := m[key].(map[string]any); ok {
		return sub
	}
	return nil
}

func mapString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	switch v := m[key].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		if v == float64(int64(v)) {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case json.Number:
		return strings.TrimSpace(v.String())
	default:
		return ""
	}
}

func mapInt(m map[string]any, key string) (int, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case int64:
		return int(v), true
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return 0, false
		}
		if n, err := strconv.Atoi(trimmed); err == nil {
			return n, true
		}
		if f, err := strconv.ParseFloat(trimmed, 64); err == nil {
			return int(f), true
		}
	}
	return 0, false
}

func mapFloat(m map[string]any, key string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

func mapBool(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	b, _ := m[key].(bool)
	return b
}
