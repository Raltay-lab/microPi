package feynmanext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
)

const crossrefSelectFields = "DOI,title,published-print,published-online,issued,container-title,author,is-referenced-by-count,URL,type,update-to,updated-by"

type crossrefNotice struct {
	Type    string   `json:"type"`
	DOI     string   `json:"doi,omitempty"`
	Date    string   `json:"date,omitempty"`
	Sources []string `json:"sources"`
}

func crossrefMailto() string {
	if v := strings.TrimSpace(os.Getenv("CROSSREF_MAILTO")); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("NCBI_EMAIL"))
}

func crossrefFirstString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case []any:
		for _, item := range x {
			if s := crossrefFirstString(item); s != "" {
				return s
			}
		}
	}
	return ""
}

func crossrefDateParts(v any) string {
	obj, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	dp, ok := obj["date-parts"].([]any)
	if !ok || len(dp) == 0 {
		return ""
	}
	first, ok := dp[0].([]any)
	if !ok || len(first) == 0 {
		return ""
	}
	parts := make([]string, 0, len(first))
	for _, p := range first {
		var s string
		switch n := p.(type) {
		case float64:
			s = strconv.Itoa(int(n))
		case string:
			s = strings.TrimSpace(n)
		default:
			s = fmt.Sprint(p)
		}
		if len(s) == 1 {
			s = "0" + s
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "-")
}

// Crossref lists one notice once per reporting source (publisher, Retraction Watch).
func crossrefNotices(v any) []crossrefNotice {
	raw, ok := v.([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	order := make([]string, 0, len(raw))
	byKey := make(map[string]*crossrefNotice, len(raw))
	for _, item := range raw {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		typ := mapString(entry, "type")
		if typ == "" {
			continue
		}
		doi := mapString(entry, "DOI")
		key := strings.ToLower(typ) + "|" + strings.ToLower(doi)
		n, exists := byKey[key]
		if !exists {
			n = &crossrefNotice{
				Type:    typ,
				DOI:     doi,
				Sources: []string{},
			}
			byKey[key] = n
			order = append(order, key)
		}
		if n.Date == "" {
			n.Date = crossrefDateParts(entry["updated"])
		}
		if src := mapString(entry, "source"); src != "" && !slices.Contains(n.Sources, src) {
			n.Sources = append(n.Sources, src)
		}
	}
	out := make([]crossrefNotice, 0, len(order))
	for _, key := range order {
		out = append(out, *byKey[key])
	}
	return out
}

func crossrefRecord(r map[string]any) map[string]any {
	doi := mapString(r, "DOI")
	pubDate := crossrefDateParts(r["published-print"])
	if pubDate == "" {
		pubDate = crossrefDateParts(r["published-online"])
	}
	if pubDate == "" {
		pubDate = crossrefDateParts(r["issued"])
	}
	authors := make([]string, 0, 8)
	if rawAuthors, ok := r["author"].([]any); ok {
		for _, a := range rawAuthors {
			if len(authors) >= 8 {
				break
			}
			aObj, ok := a.(map[string]any)
			if !ok {
				continue
			}
			given := mapString(aObj, "given")
			family := mapString(aObj, "family")
			full := strings.TrimSpace(strings.Join([]string{given, family}, " "))
			if full == "" {
				full = mapString(aObj, "name")
			}
			if full != "" {
				authors = append(authors, full)
			}
		}
	}

	rec := map[string]any{
		"authors": authors,
	}
	if doi != "" {
		rec["doi"] = doi
		rec["doiUrl"] = scienceDOIURL(doi)
	}
	if title := crossrefFirstString(r["title"]); title != "" {
		rec["title"] = title
	}
	if container := crossrefFirstString(r["container-title"]); container != "" {
		rec["container"] = container
	}
	if typ := mapString(r, "type"); typ != "" {
		rec["type"] = typ
	}
	if pubDate != "" {
		rec["publicationDate"] = pubDate
	}
	if cites, ok := mapInt(r, "is-referenced-by-count"); ok {
		rec["citationCount"] = cites
	}
	if itemURL := mapString(r, "URL"); itemURL != "" {
		rec["url"] = itemURL
	} else if doi != "" {
		rec["url"] = scienceDOIURL(doi)
	}

	updatedBy := crossrefNotices(r["updated-by"])
	updateTo := crossrefNotices(r["update-to"])
	for _, n := range updatedBy {
		if strings.EqualFold(n.Type, "retraction") {
			rec["isRetracted"] = true
			break
		}
	}
	if len(updatedBy) > 0 {
		rec["updatedBy"] = updatedBy
	}
	if len(updateTo) > 0 {
		rec["updateTo"] = updateTo
	}
	return rec
}

func (c *scienceClient) fetchCrossrefOnce(ctx context.Context, rawURL string, polite bool) (map[string]any, error) {
	gap := c.crossrefAnonGap
	if polite {
		gap = c.crossrefPoliteGap
	}
	var payload map[string]any
	err := c.crossrefPacer.Do(ctx, gap, func(ctx context.Context) error {
		status, statusText, respHdr, body, err := scienceDoHTTP(ctx, c.client(), c.timeout(), rawURL, map[string]string{
			"Accept":     "application/json",
			"User-Agent": scienceDBUserAgent,
		})
		if err != nil {
			return err
		}
		if status < 200 || status >= 300 {
			u, _ := url.Parse(rawURL)
			host := "api.crossref.org"
			if u != nil && u.Hostname() != "" {
				host = u.Hostname()
			}
			return scienceHTTPStatusErr(host, status, statusText, respHdr)
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			return fmt.Errorf("Crossref returned invalid JSON: %w", err)
		}
		return nil
	})
	return payload, err
}

func (c *scienceClient) searchCrossref(ctx context.Context, req scienceSearchRequest) (map[string]any, error) {
	query, err := scienceCleanQuery(req.Query, "")
	if err != nil {
		return nil, err
	}
	limit := scienceSafeLimit(req.Limit, scienceDefaultLimit, scienceMaxLimit)
	mailto := crossrefMailto()
	polite := mailto != ""

	// Crossref's text search does not match DOIs, so a DOI goes to the record route.
	lookupDOI := parseScienceDOIQuery(query)
	var endpoint string
	if lookupDOI != "" {
		endpoint = strings.TrimRight(c.crossrefBase, "/") + "/works/" + url.PathEscape(lookupDOI)
		if polite {
			q := url.Values{}
			q.Set("mailto", mailto)
			endpoint += "?" + q.Encode()
		}
	} else {
		q := url.Values{}
		q.Set("query", query)
		q.Set("rows", strconv.Itoa(limit))
		q.Set("select", crossrefSelectFields)
		if polite {
			q.Set("mailto", mailto)
		}
		endpoint = strings.TrimRight(c.crossrefBase, "/") + "/works?" + q.Encode()
	}
	provenance := map[string]any{
		"docs":      "https://www.crossref.org/documentation/retrieve-metadata/rest-api/",
		"endpoints": []string{endpoint},
	}

	payload, err := c.fetchCrossrefOnce(ctx, endpoint, polite)
	if err != nil {
		var reqErr *scienceRequestError
		if errors.As(err, &reqErr) && reqErr.Status == http.StatusTooManyRequests {
			wait := c.crossrefRetryWait
			if reqErr.RetryAfter != nil {
				wait = *reqErr.RetryAfter
			}
			if c.crossrefRetryMax > 0 && wait > c.crossrefRetryMax {
				wait = c.crossrefRetryMax
			}
			if sleepErr := c.sleep(ctx, wait); sleepErr != nil {
				return nil, sleepErr
			}
			payload, err = c.fetchCrossrefOnce(ctx, endpoint, polite)
		}
	}
	if err != nil {
		var reqErr *scienceRequestError
		if errors.As(err, &reqErr) {
			if lookupDOI != "" && reqErr.Status == http.StatusNotFound {
				return map[string]any{
					"schema":     scienceDBSchema,
					"source":     "crossref",
					"query":      query,
					"totalCount": 0,
					"returned":   0,
					"results":    []map[string]any{},
					"note":       fmt.Sprintf("Crossref has no record for DOI %s. Some DOIs, including arXiv's, are registered elsewhere; try source arxiv or openalex.", lookupDOI),
					"provenance": provenance,
				}, nil
			}
			if reqErr.Status == http.StatusTooManyRequests {
				if polite {
					return nil, errors.New("Crossref rate-limited this request (HTTP 429). Wait a few seconds and retry, or look the DOI up with source openalex.")
				}
				return nil, errors.New("Crossref's public pool rate-limited this request (HTTP 429). Set CROSSREF_MAILTO to your email for Crossref's faster polite pool, wait and retry, or look the DOI up with source openalex.")
			}
		}
		return nil, err
	}

	msg := mapObj(payload, "message")
	var items []any
	if lookupDOI != "" {
		if msg == nil {
			msg = map[string]any{}
		}
		items = []any{msg}
	} else if msg != nil {
		items, _ = msg["items"].([]any)
	}
	results := make([]map[string]any, 0, len(items))
	for _, rawItem := range items {
		r, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		results = append(results, crossrefRecord(r))
	}

	totalCount := len(results)
	if lookupDOI == "" {
		if t, ok := mapInt(msg, "total-results"); ok {
			totalCount = t
		}
	}
	return map[string]any{
		"schema":     scienceDBSchema,
		"source":     "crossref",
		"query":      query,
		"totalCount": totalCount,
		"returned":   len(results),
		"results":    results,
		"provenance": provenance,
	}, nil
}
