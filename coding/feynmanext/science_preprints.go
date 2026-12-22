package feynmanext

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	preprintDocs = []string{
		"https://api.biorxiv.org/",
		"https://api.biorxiv.org/pubs/help",
		"https://api.biorxiv.org/funder/help",
	}

	biorxivCategories = []string{
		"animal behavior and cognition",
		"biochemistry",
		"bioengineering",
		"bioinformatics",
		"biophysics",
		"cancer biology",
		"cell biology",
		"clinical trials",
		"developmental biology",
		"ecology",
		"epidemiology",
		"evolutionary biology",
		"genetics",
		"genomics",
		"immunology",
		"microbiology",
		"molecular biology",
		"neuroscience",
		"paleontology",
		"pathology",
		"pharmacology and toxicology",
		"physiology",
		"plant biology",
		"scientific communication and education",
		"synthetic biology",
		"systems biology",
		"zoology",
	}

	preprintDateRe          = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	preprintDateRangeRe     = regexp.MustCompile(`(\d{4}-\d{2}-\d{2})\s*(?:\.\.|/|:)\s*(\d{4}-\d{2}-\d{2})`)
	preprintStripFlagsRe    = regexp.MustCompile(`(?i)\b(?:date_from|date_to|from|to|category|cursor|recent_days|recent_count|interval|through|publisher|funder|ror)=("[^"]+"|'[^']+'|[^\s;]+)`)
	preprintStripModeRe     = regexp.MustCompile(`(?i)^(?:published|pubs|funder|ror|content-stats|content statistics|stats:content|usage-stats|usage statistics|stats:usage|categories)\s*:?\s*`)
	preprintCategoriesRe    = regexp.MustCompile(`(?i)^categories$`)
	preprintStatsRe         = regexp.MustCompile(`(?i)^(content-stats|content statistics|stats:content|usage-stats|usage statistics|stats:usage)\b`)
	preprintContentStatsRe  = regexp.MustCompile(`(?i)^(content-stats|content statistics|stats:content)\b`)
	preprintPublishedModeRe = regexp.MustCompile(`(?i)^(published|pubs)\b`)
	preprintFunderModeRe    = regexp.MustCompile(`(?i)^(funder|ror)\b`)
	preprintPublisherRe     = regexp.MustCompile(`^10\.\d{4,9}$`)
	preprintFunderPrefixRe  = regexp.MustCompile(`(?i)^(?:funder|ror):\s*`)
	preprintRORIDRe         = regexp.MustCompile(`^[0-9a-z]{9}$`)
	preprintDOIPrefixRe     = regexp.MustCompile(`(?i)^https?://(?:dx\.)?doi\.org/`)
	preprintDOISchemeRe     = regexp.MustCompile(`(?i)^doi:\s*`)
	preprintDOIRe           = regexp.MustCompile(`(?i)^10\.\d{4,9}/\S+$`)
)

type preprintQueryOptions struct {
	category    string
	cursor      int
	dateFrom    string
	dateTo      string
	funderRorID string
	interval    string // "m" or "y"
	publisher   string
	recentCount *int
	recentDays  *int
	searchText  string
	through     string
}

func preprintOptionValue(query, key string) string {
	re := regexp.MustCompile(`(?i)(?:^|[\s;])` + regexp.QuoteMeta(key) + `=("[^"]+"|'[^']+'|[^\s;]+)`)
	m := re.FindStringSubmatch(query)
	if len(m) < 2 {
		return ""
	}
	raw := strings.TrimSpace(m[1])
	if len(raw) >= 2 && ((raw[0] == '"' && raw[len(raw)-1] == '"') || (raw[0] == '\'' && raw[len(raw)-1] == '\'')) {
		raw = raw[1 : len(raw)-1]
	}
	return strings.TrimSpace(raw)
}

func preprintNumberOption(query, key string) *int {
	raw := preprintOptionValue(query, key)
	if raw == "" {
		return nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return nil
	}
	if n < 0 {
		n = 0
	}
	return &n
}

func parsePreprintQueryOptions(query string) preprintQueryOptions {
	from := preprintOptionValue(query, "date_from")
	if from == "" {
		from = preprintOptionValue(query, "from")
	}
	to := preprintOptionValue(query, "date_to")
	if to == "" {
		to = preprintOptionValue(query, "to")
	}

	var dateFrom, dateTo string
	if preprintDateRe.MatchString(from) && preprintDateRe.MatchString(to) {
		dateFrom, dateTo = from, to
	} else if m := preprintDateRangeRe.FindStringSubmatch(query); len(m) == 3 {
		dateFrom, dateTo = m[1], m[2]
	}

	interval := "m"
	intervalRaw := strings.ToLower(preprintOptionValue(query, "interval"))
	if intervalRaw == "yearly" || intervalRaw == "y" {
		interval = "y"
	}

	cursor := 0
	if c := preprintNumberOption(query, "cursor"); c != nil {
		cursor = *c
	}

	funder := preprintOptionValue(query, "funder")
	if funder == "" {
		funder = preprintOptionValue(query, "ror")
	}

	searchText := preprintStripFlagsRe.ReplaceAllString(query, "")
	searchText = preprintDateRangeRe.ReplaceAllString(searchText, "")
	searchText = preprintStripModeRe.ReplaceAllString(searchText, "")
	searchText = strings.TrimSpace(searchText)

	return preprintQueryOptions{
		category:    preprintOptionValue(query, "category"),
		cursor:      cursor,
		dateFrom:    dateFrom,
		dateTo:      dateTo,
		funderRorID: funder,
		interval:    interval,
		publisher:   preprintOptionValue(query, "publisher"),
		recentCount: preprintNumberOption(query, "recent_count"),
		recentDays:  preprintNumberOption(query, "recent_days"),
		searchText:  searchText,
		through:     preprintOptionValue(query, "through"),
	}
}

func (c *scienceClient) preprintResolveWindow(opts preprintQueryOptions) (string, string) {
	if opts.dateFrom != "" && opts.dateTo != "" {
		return opts.dateFrom, opts.dateTo
	}
	days := 60
	if opts.recentDays != nil {
		days = *opts.recentDays
	} else if opts.recentCount != nil {
		days = 90
	}
	end := c.now().UTC()
	start := end.AddDate(0, 0, -days)
	return start.Format("2006-01-02"), end.Format("2006-01-02")
}

func preprintCategorySuffix(cat string) string {
	trimmed := strings.ToLower(strings.TrimSpace(cat))
	if trimmed == "" {
		return ""
	}
	slug := strings.Join(strings.Fields(trimmed), "_")
	return "?category=" + url.QueryEscape(slug)
}

func preprintTotalFromPayload(payload map[string]any, fallback int) int {
	var msg map[string]any
	switch m := payload["messages"].(type) {
	case []any:
		if len(m) > 0 {
			msg, _ = m[0].(map[string]any)
		}
	case map[string]any:
		msg = m
	}
	if t, ok := mapInt(msg, "total"); ok {
		return t
	}
	if cnt, ok := mapInt(msg, "count"); ok {
		return cnt
	}
	return fallback
}

func preprintMeta(server, query, searchMode string, payload, prov map[string]any) map[string]any {
	provenance := map[string]any{"docs": preprintDocs}
	maps.Copy(provenance, prov)
	out := map[string]any{
		"schema":     scienceDBSchema,
		"source":     server,
		"query":      query,
		"searchMode": searchMode,
		"provenance": provenance,
	}
	maps.Copy(out, payload)
	return out
}

func normalizePreprintRecord(item any, server string) (map[string]any, bool) {
	r, ok := item.(map[string]any)
	if !ok {
		return nil, false
	}
	doi := mapString(r, "doi")
	if doi == "" {
		return nil, false
	}
	version := mapString(r, "version")
	host := "www.biorxiv.org"
	if server == "medrxiv" {
		host = "www.medrxiv.org"
	}
	contentURL := fmt.Sprintf("https://%s/content/%s", host, doi)
	if version != "" {
		contentURL += "v" + version
	}
	srv := mapString(r, "server")
	if srv == "" {
		srv = server
	}
	funding, _ := r["funding"].([]any)
	if funding == nil {
		funding = []any{}
	}

	rec := map[string]any{
		"doi":     doi,
		"funding": funding,
		"server":  srv,
		"url":     contentURL,
		"doiUrl":  scienceDOIURL(doi),
	}
	for dst, src := range map[string]string{
		"title":                    "title",
		"authors":                  "authors",
		"correspondingAuthor":      "author_corresponding",
		"correspondingInstitution": "author_corresponding_institution",
		"date":                     "date",
		"type":                     "type",
		"license":                  "license",
		"category":                 "category",
		"abstract":                 "abstract",
		"jatsXmlPath":              "jats xml path",
		"published":                "published",
	} {
		if v := mapString(r, src); v != "" {
			rec[dst] = v
		}
	}
	if version != "" {
		rec["version"] = version
	}
	return rec, true
}

func normalizePublishedPreprintRecord(item any) map[string]any {
	r, _ := item.(map[string]any)
	biorxivDOI := mapString(r, "biorxiv_doi")
	publishedDOI := mapString(r, "published_doi")
	rec := map[string]any{}
	for dst, src := range map[string]string{
		"preprintDoi":              "biorxiv_doi",
		"publishedDoi":             "published_doi",
		"publishedJournal":         "published_journal",
		"preprintPlatform":         "preprint_platform",
		"preprintTitle":            "preprint_title",
		"preprintAuthors":          "preprint_authors",
		"preprintCategory":         "preprint_category",
		"preprintDate":             "preprint_date",
		"publishedDate":            "published_date",
		"preprintAbstract":         "preprint_abstract",
		"correspondingAuthor":      "preprint_author_corresponding",
		"correspondingInstitution": "preprint_author_corresponding_institution",
	} {
		if v := mapString(r, src); v != "" {
			rec[dst] = v
		}
	}
	if biorxivDOI != "" {
		rec["preprintDoiUrl"] = scienceDOIURL(biorxivDOI)
	}
	if publishedDOI != "" {
		rec["publishedDoiUrl"] = scienceDOIURL(publishedDOI)
	}
	return rec
}

func (c *scienceClient) fetchPreprintJSON(ctx context.Context, path string) (map[string]any, string, error) {
	endpoint := strings.TrimRight(c.preprintAPIBase, "/") + path
	status, statusText, _, body, err := scienceDoHTTP(ctx, c.client(), c.timeout(), endpoint, map[string]string{
		"Accept":     "application/json",
		"User-Agent": scienceDBUserAgent,
	})
	if err != nil {
		return nil, endpoint, err
	}
	if status < 200 || status >= 300 {
		return nil, endpoint, fmt.Errorf("Preprint database request failed: %d %s", status, statusText)
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, endpoint, fmt.Errorf("Preprint database returned invalid JSON: %w", err)
	}
	if payload == nil {
		payload = map[string]any{}
	}
	return payload, endpoint, nil
}

func (c *scienceClient) searchPreprints(ctx context.Context, req scienceSearchRequest, server string) (map[string]any, error) {
	query, err := scienceCleanQuery(req.Query, "")
	if err != nil {
		return nil, err
	}
	opts := parsePreprintQueryOptions(query)
	limit := scienceSafeLimit(req.Limit, scienceDefaultLimit, scienceMaxLimit)

	if preprintCategoriesRe.MatchString(query) {
		cats := slices.Clone(biorxivCategories)
		return preprintMeta(server, query, "categories", map[string]any{
			"returned": len(cats),
			"results":  cats,
		}, map[string]any{
			"note": "bioRxiv subject category list mirrored as Feynman-owned connector metadata.",
		}), nil
	}

	if preprintStatsRe.MatchString(query) {
		isContent := preprintContentStatsRe.MatchString(query)
		if isContent && server != "biorxiv" {
			return nil, fmt.Errorf("bioRxiv content summary statistics are available from source=biorxiv; use usage-stats for server-specific bioRxiv/medRxiv usage statistics.")
		}
		path := fmt.Sprintf("/usage/%s/%s/json", opts.interval, server)
		mode := "usage-statistics"
		if isContent {
			path = fmt.Sprintf("/sum/%s/json", opts.interval)
			mode = "content-statistics"
		}
		payload, endpoint, err := c.fetchPreprintJSON(ctx, path)
		if err != nil {
			return nil, err
		}

		// Deterministic key scan for first payload key != "messages".
		keys := make([]string, 0, len(payload))
		for k := range payload {
			if k != "messages" {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		var rawRows []any
		if len(keys) > 0 {
			rawRows, _ = payload[keys[0]].([]any)
		}

		results := make([]map[string]any, 0, len(rawRows))
		for _, item := range rawRows {
			row, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if opts.through != "" {
				if month := mapString(row, "month"); month != "" {
					mPrefix := month
					if len(mPrefix) > 7 {
						mPrefix = mPrefix[:7]
					}
					tPrefix := opts.through
					if len(tPrefix) > 7 {
						tPrefix = tPrefix[:7]
					}
					if mPrefix > tPrefix {
						continue
					}
				} else if year, ok := mapInt(row, "year"); ok {
					tYearStr := opts.through
					if len(tYearStr) > 4 {
						tYearStr = tYearStr[:4]
					}
					if tYear, err := strconv.Atoi(tYearStr); err == nil && year > tYear {
						continue
					}
				}
			}
			results = append(results, row)
		}

		intervalLabel := "monthly"
		if opts.interval == "y" {
			intervalLabel = "yearly"
		}
		meta := map[string]any{
			"interval": intervalLabel,
			"returned": len(results),
			"results":  results,
		}
		if opts.through != "" {
			meta["through"] = opts.through
		}
		return preprintMeta(server, query, mode, meta, map[string]any{
			"endpoints": []string{endpoint},
		}), nil
	}

	if preprintPublishedModeRe.MatchString(query) || opts.publisher != "" {
		dateFrom, dateTo := c.preprintResolveWindow(opts)
		var path string
		if opts.publisher != "" {
			if server != "biorxiv" {
				return nil, fmt.Errorf("Publisher-prefix published-preprint lookup is bioRxiv-only.")
			}
			if !preprintPublisherRe.MatchString(opts.publisher) {
				return nil, fmt.Errorf("Publisher prefix must look like 10.1038, got %s.", opts.publisher)
			}
			path = fmt.Sprintf("/publisher/%s/%s/%s/%d", opts.publisher, dateFrom, dateTo, opts.cursor)
		} else {
			path = fmt.Sprintf("/pubs/%s/%s/%s/%d/json", server, dateFrom, dateTo, opts.cursor)
		}
		payload, endpoint, err := c.fetchPreprintJSON(ctx, path)
		if err != nil {
			return nil, err
		}
		collection, _ := payload["collection"].([]any)
		results := make([]map[string]any, 0, min(len(collection), limit))
		for _, item := range collection {
			if len(results) >= limit {
				break
			}
			results = append(results, normalizePublishedPreprintRecord(item))
		}
		return preprintMeta(server, query, "published-preprints", map[string]any{
			"cursor":     opts.cursor,
			"totalCount": preprintTotalFromPayload(payload, len(collection)),
			"returned":   len(results),
			"results":    results,
		}, map[string]any{
			"endpoints": []string{endpoint},
		}), nil
	}

	if preprintFunderModeRe.MatchString(query) || opts.funderRorID != "" {
		dateFrom, dateTo := c.preprintResolveWindow(opts)
		rawCandidate := opts.funderRorID
		if rawCandidate == "" {
			rawCandidate = opts.searchText
		}
		if rawCandidate == "" {
			rawCandidate = query
		}
		parts := strings.Split(strings.TrimSpace(rawCandidate), "/")
		last := strings.ToLower(parts[len(parts)-1])
		rorID := preprintFunderPrefixRe.ReplaceAllString(last, "")
		if !preprintRORIDRe.MatchString(rorID) {
			return nil, fmt.Errorf("Funder lookup requires a 9-character ROR ID, got %s.", rawCandidate)
		}
		path := fmt.Sprintf("/funder/%s/%s/%s/%s/%d/json%s", server, dateFrom, dateTo, rorID, opts.cursor, preprintCategorySuffix(opts.category))
		payload, endpoint, err := c.fetchPreprintJSON(ctx, path)
		if err != nil {
			return nil, err
		}
		collection, _ := payload["collection"].([]any)
		results := make([]map[string]any, 0, min(len(collection), limit))
		for _, item := range collection {
			if len(results) >= limit {
				break
			}
			if rec, ok := normalizePreprintRecord(item, server); ok {
				results = append(results, rec)
			}
		}
		return preprintMeta(server, query, "funder-ror", map[string]any{
			"rorId":      rorID,
			"cursor":     opts.cursor,
			"totalCount": preprintTotalFromPayload(payload, len(collection)),
			"returned":   len(results),
			"results":    results,
		}, map[string]any{
			"endpoints": []string{endpoint},
		}), nil
	}

	cleanDOI := preprintDOIPrefixRe.ReplaceAllString(query, "")
	cleanDOI = preprintDOISchemeRe.ReplaceAllString(cleanDOI, "")
	var doi string
	if preprintDOIRe.MatchString(cleanDOI) {
		doi = cleanDOI
	}

	dateFrom, dateTo := c.preprintResolveWindow(opts)
	cat := preprintCategorySuffix(opts.category)
	var path string
	if doi != "" {
		path = fmt.Sprintf("/details/%s/%s/na/json", server, doi)
	} else {
		cursor := opts.cursor
		if opts.recentCount != nil {
			firstPath := fmt.Sprintf("/details/%s/%s/%s/0/json%s", server, dateFrom, dateTo, cat)
			firstPayload, _, err := c.fetchPreprintJSON(ctx, firstPath)
			if err != nil {
				return nil, err
			}
			firstColl, _ := firstPayload["collection"].([]any)
			total := preprintTotalFromPayload(firstPayload, len(firstColl))
			cursor = max(total-*opts.recentCount, 0) + opts.cursor
		}
		path = fmt.Sprintf("/details/%s/%s/%s/%d/json%s", server, dateFrom, dateTo, cursor, cat)
	}

	payload, endpoint, err := c.fetchPreprintJSON(ctx, path)
	if err != nil {
		return nil, err
	}
	collection, _ := payload["collection"].([]any)
	normalized := make([]map[string]any, 0, len(collection))
	for _, item := range collection {
		if rec, ok := normalizePreprintRecord(item, server); ok {
			normalized = append(normalized, rec)
		}
	}

	qLower := strings.ToLower(opts.searchText)
	results := make([]map[string]any, 0, min(len(normalized), limit))
	for _, rec := range normalized {
		if len(results) >= limit {
			break
		}
		if doi == "" && qLower != "" {
			matched := false
			for _, field := range []string{"title", "abstract", "authors", "category", "doi"} {
				if strings.Contains(strings.ToLower(mapString(rec, field)), qLower) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		results = append(results, rec)
	}

	mode := "recent-60-day-filter"
	if doi != "" {
		mode = "doi"
	}
	return preprintMeta(server, query, mode, map[string]any{
		"cursor":     opts.cursor,
		"totalCount": preprintTotalFromPayload(payload, len(collection)),
		"returned":   len(results),
		"results":    results,
	}, map[string]any{
		"endpoints": []string{endpoint},
	}), nil
}
