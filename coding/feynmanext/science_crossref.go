package feynmanext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

const crossrefSelectFields = "DOI,title,published-print,published-online,issued,container-title,author,is-referenced-by-count,URL,type"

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

	q := url.Values{}
	q.Set("query", query)
	q.Set("rows", strconv.Itoa(limit))
	q.Set("select", crossrefSelectFields)
	if polite {
		q.Set("mailto", mailto)
	}
	endpoint := strings.TrimRight(c.crossrefBase, "/") + "/works?" + q.Encode()

	payload, err := c.fetchCrossrefOnce(ctx, endpoint, polite)
	if err != nil {
		var reqErr *scienceRequestError
		if !errors.As(err, &reqErr) || reqErr.Status != http.StatusTooManyRequests {
			return nil, err
		}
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
		if err != nil {
			var retryErr *scienceRequestError
			if errors.As(err, &retryErr) && retryErr.Status == http.StatusTooManyRequests {
				if polite {
					return nil, errors.New("Crossref rate-limited this request (HTTP 429). Wait a few seconds and retry, or look the DOI up with source openalex.")
				}
				return nil, errors.New("Crossref's public pool rate-limited this request (HTTP 429). Set CROSSREF_MAILTO to your email for Crossref's faster polite pool, wait and retry, or look the DOI up with source openalex.")
			}
			return nil, err
		}
	}

	msg := mapObj(payload, "message")
	var items []any
	if msg != nil {
		items, _ = msg["items"].([]any)
	}
	results := make([]map[string]any, 0, len(items))
	for _, rawItem := range items {
		r, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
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
		results = append(results, rec)
	}

	totalCount := len(results)
	if t, ok := mapInt(msg, "total-results"); ok {
		totalCount = t
	}
	return map[string]any{
		"schema":     scienceDBSchema,
		"source":     "crossref",
		"query":      query,
		"totalCount": totalCount,
		"returned":   len(results),
		"results":    results,
		"provenance": map[string]any{
			"docs":      "https://www.crossref.org/documentation/retrieve-metadata/rest-api/",
			"endpoints": []string{endpoint},
		},
	}, nil
}
