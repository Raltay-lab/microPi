package feynmanext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	openAlexMaxExactRecords = 50
	openAlexAPIKeyHint      = "Get a free OpenAlex API key at https://openalex.org/settings/api and set OPENALEX_API_KEY; anonymous requests share a small daily budget."
)

var (
	openAlexDocs = []string{
		"https://developers.openalex.org/api-reference/introduction",
		"https://developers.openalex.org/api-reference/authentication",
		"https://developers.openalex.org/api-reference/works",
		"https://developers.openalex.org/api-entities/works/work-object",
	}

	openAbstractLicenses = map[string]struct{}{
		"cc-by":         {},
		"cc-by-sa":      {},
		"cc0":           {},
		"public-domain": {},
	}

	openAlexEntitySearch = map[string][2]string{
		"works":   {"work", "openalex_search_works:<title or topic>"},
		"authors": {"author", "openalex_search_authors:<name>"},
		"sources": {"source", "sources:<name>"},
	}

	openAlexLookup404Re      = regexp.MustCompile(`^/(works|authors|sources)/([^/]+)$`)
	openAlexExactModeRe      = regexp.MustCompile(`(?i)^(openalex_(?:search_works|get_work|citations|references|search_authors|get_author|venue_info))(?::|\s+)?(.*)$`)
	openAlexDOIPrefixRe      = regexp.MustCompile(`(?i)^https?://(?:dx\.)?doi\.org/`)
	openAlexWorkURLRe        = regexp.MustCompile(`(?i)^https?://openalex\.org/(W\d+)$`)
	openAlexWorkIDRe         = regexp.MustCompile(`(?i)^W\d+$`)
	openAlexDOIURLCaptureRe  = regexp.MustCompile(`(?i)^https?://(?:dx\.)?doi\.org/(10\..+)$`)
	openAlexDOISchemeRe      = regexp.MustCompile(`(?i)^doi:\s*10\.`)
	openAlexDOISchemeStripRe = regexp.MustCompile(`(?i)^doi:\s*`)
	openAlexBareDOIRe        = regexp.MustCompile(`^10\..+/.+`)
	openAlexISSNRe           = regexp.MustCompile(`(?i)^(?:issn:)?\d{4}-\d{3}[\dXx]$`)
	openAlexISSNPrefixRe     = regexp.MustCompile(`(?i)^issn:`)
	openAlexSourceIDRe       = regexp.MustCompile(`(?i)^S\d+$`)
	openAlexSourceURLRe      = regexp.MustCompile(`(?i)^https?://openalex\.org/S\d+$`)

	oaRateLimitRe    = regexp.MustCompile(`(?i)^rate-limit$`)
	oaAuthorsRe      = regexp.MustCompile(`(?i)^(?:authors|author-search)(?::|\s+)`)
	oaAuthorRe       = regexp.MustCompile(`(?i)^author(?::|\s+)`)
	oaSourcesRe      = regexp.MustCompile(`(?i)^(?:sources|venues?)(?::|\s+)`)
	oaSourceRe       = regexp.MustCompile(`(?i)^source(?::|\s+)`)
	oaCitationsRe    = regexp.MustCompile(`(?i)^citations?(?::|\s+)`)
	oaReferencesRe   = regexp.MustCompile(`(?i)^references?(?::|\s+)`)
	oaWorkDetailRe   = regexp.MustCompile(`(?i)^(?:work|detail)(?::|\s+)(.+)$`)
	oaDetailIDRe     = regexp.MustCompile(`(?i)^(?:W\d+|doi:10\..+|10\..+/.+)$`)
	oaSemanticRe     = regexp.MustCompile(`(?i)^semantic(?::|\s+)`)
	oaSearchPrefixRe = regexp.MustCompile(`(?i)^search(?::|\s+)`)
)

type openAlexFetchResult struct {
	credentialStatus string
	endpoint         string
	payload          any
	usingAPIKey      bool
}

type openAlexResolvedWork struct {
	claimants        []map[string]any
	credentialStatus string
	endpoints        []string
	payload          map[string]any
	resolutionNote   string
	workID           string
}

func openAlexAPIKey() string {
	return strings.TrimSpace(os.Getenv("OPENALEX_API_KEY"))
}

func shortOpenAlexID(v any) string {
	raw, ok := v.(string)
	if !ok {
		return ""
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parts := strings.Split(raw, "/")
	if last := parts[len(parts)-1]; last != "" {
		return last
	}
	return raw
}

func openAlexDOIValue(v any) string {
	raw, ok := v.(string)
	if !ok {
		return ""
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	return openAlexDOIPrefixRe.ReplaceAllString(trimmed, "")
}

func openAlexDisplayNames(v any, maxItems int) []string {
	arr, ok := v.([]any)
	if !ok {
		return []string{}
	}
	out := make([]string, 0, min(len(arr), maxItems))
	for _, item := range arr {
		if len(out) >= maxItems {
			break
		}
		if obj, ok := item.(map[string]any); ok {
			if name := mapString(obj, "display_name"); name != "" {
				out = append(out, name)
			}
		}
	}
	return out
}

func openAlexRequestFailure(status int, statusText, snippet string, usingAPIKey bool, reqURL *url.URL) error {
	if status == http.StatusNotFound && reqURL != nil {
		if m := openAlexLookup404Re.FindStringSubmatch(reqURL.Path); len(m) == 3 {
			if info, ok := openAlexEntitySearch[m[1]]; ok {
				decoded, err := url.PathUnescape(m[2])
				if err != nil {
					decoded = m[2]
				}
				return fmt.Errorf("OpenAlex has no %s %q. Lookups take an OpenAlex ID or DOI; to find one by name or title, use %s.", info[0], decoded, info[1])
			}
		}
	}
	hint := ""
	if !usingAPIKey && (status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusTooManyRequests) {
		hint = " " + openAlexAPIKeyHint
	}
	return &scienceRequestError{
		Message: fmt.Sprintf("OpenAlex request failed: %d %s. %s%s", status, statusText, snippet, hint),
		Status:  status,
	}
}

func (c *scienceClient) openAlexEndpointURL(path string, params map[string]string) (*url.URL, error) {
	base := strings.TrimRight(c.openAlexBase, "/")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u, err := url.Parse(base + path)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u, nil
}

func (c *scienceClient) fetchOpenAlexJSON(ctx context.Context, reqURL *url.URL, allowRetry bool) (openAlexFetchResult, error) {
	key := openAlexAPIKey()
	u := *reqURL
	q := u.Query()
	if key != "" {
		q.Set("api_key", key)
		u.RawQuery = q.Encode()
	}

	usingKey := key != ""
	credStatus := "OPENALEX_API_KEY missing. " + openAlexAPIKeyHint
	if usingKey {
		credStatus = "OPENALEX_API_KEY present"
	}
	cleanEndpoint := redactEndpointAPIKey(u.String())
	isSemantic := q.Has("search.semantic")

	type attemptRes struct {
		ok         bool
		payload    any
		status     int
		statusText string
		retryAfter *time.Duration
		bodyText   string
	}

	runOnce := func(ctx context.Context) (attemptRes, error) {
		execFn := func(ctx context.Context) (attemptRes, error) {
			status, statusText, hdr, body, err := scienceDoHTTP(ctx, c.client(), c.timeout(), u.String(), map[string]string{
				"Accept":     "application/json",
				"User-Agent": scienceDBUserAgent,
			})
			if err != nil {
				return attemptRes{}, err
			}
			if status >= 200 && status < 300 {
				var payload any
				if err := json.Unmarshal(body, &payload); err != nil {
					return attemptRes{}, fmt.Errorf("OpenAlex returned invalid JSON: %w", err)
				}
				return attemptRes{ok: true, payload: payload}, nil
			}
			var retryPtr *time.Duration
			if d, ok := parseScienceRetryAfter(hdr.Get("Retry-After")); ok {
				retryPtr = &d
			}
			snippetRaw := string(body)
			if len(snippetRaw) > 4096 {
				snippetRaw = snippetRaw[:4096]
			}
			return attemptRes{
				ok:         false,
				status:     status,
				statusText: statusText,
				retryAfter: retryPtr,
				bodyText:   snippetRaw,
			}, nil
		}

		if !isSemantic {
			return execFn(ctx)
		}
		var out attemptRes
		var runErr error
		if err := c.openAlexSemanticPacer.Do(ctx, c.openAlexSemanticGap, func(ctx context.Context) error {
			out, runErr = execFn(ctx)
			return runErr
		}); err != nil {
			return attemptRes{}, err
		}
		return out, nil
	}

	res, err := runOnce(ctx)
	if err != nil {
		return openAlexFetchResult{}, err
	}
	if allowRetry && !res.ok && res.status == http.StatusTooManyRequests && res.retryAfter != nil && *res.retryAfter <= c.openAlexRetryMax {
		wait := *res.retryAfter + c.jitter(c.openAlexJitterMax)
		if sleepErr := c.sleep(ctx, wait); sleepErr != nil {
			return openAlexFetchResult{}, sleepErr
		}
		res, err = runOnce(ctx)
		if err != nil {
			return openAlexFetchResult{}, err
		}
	}
	if !res.ok {
		scrubbed := redactSecretText(res.bodyText, key)
		if len(scrubbed) > 240 {
			scrubbed = scrubbed[:240]
		}
		return openAlexFetchResult{}, openAlexRequestFailure(res.status, res.statusText, scrubbed, usingKey, &u)
	}

	return openAlexFetchResult{
		credentialStatus: credStatus,
		endpoint:         cleanEndpoint,
		payload:          res.payload,
		usingAPIKey:      usingKey,
	}, nil
}

// reconstructOpenAlexAbstract rebuilds an abstract from OpenAlex's word->positions inverted index.
func reconstructOpenAlexAbstract(index any) string {
	idxMap, ok := index.(map[string]any)
	if !ok || len(idxMap) == 0 {
		return ""
	}
	type posWord struct {
		pos  int
		word string
	}
	var items []posWord
	for word, rawPositions := range idxMap {
		posList, ok := rawPositions.([]any)
		if !ok {
			continue
		}
		for _, p := range posList {
			switch n := p.(type) {
			case float64:
				items = append(items, posWord{pos: int(n), word: word})
			case int:
				items = append(items, posWord{pos: n, word: word})
			}
		}
	}
	if len(items) == 0 {
		return ""
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].pos != items[j].pos {
			return items[i].pos < items[j].pos
		}
		return items[i].word < items[j].word
	})
	words := make([]string, len(items))
	for i, it := range items {
		words[i] = it.word
	}
	return strings.Join(words, " ")
}

func openAlexWorkLicense(work map[string]any) string {
	for _, key := range []string{"primary_location", "best_oa_location"} {
		raw := mapString(mapObj(work, key), "license")
		if raw == "" {
			continue
		}
		trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
		parts := strings.Split(trimmed, "/")
		for i := len(parts) - 1; i >= 0; i-- {
			seg := strings.ToLower(strings.TrimSpace(parts[i]))
			if seg == "" {
				continue
			}
			// Skip trailing numeric version segments like "4.0" in Creative Commons URLs.
			if i > 0 && (seg[0] >= '0' && seg[0] <= '9') && strings.Contains(seg, ".") {
				continue
			}
			return seg
		}
		return strings.ToLower(trimmed)
	}
	return ""
}

func camelToSnake(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i, r := range s {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func toSnakeKeys(v any, overrides map[string]string) any {
	switch x := v.(type) {
	case []map[string]any:
		out := make([]map[string]any, len(x))
		for i, item := range x {
			if m, ok := toSnakeKeys(item, overrides).(map[string]any); ok {
				out[i] = m
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = toSnakeKeys(item, overrides)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			mapped := camelToSnake(k)
			if ov, ok := overrides[k]; ok {
				mapped = ov
			}
			out[mapped] = toSnakeKeys(val, overrides)
		}
		return out
	default:
		return v
	}
}

var snakeWorkOverrides = map[string]string{
	"isOpenAccess": "is_oa",
	"status":       "oa_status",
	"url":          "url",
}

func normalizeOpenAlexWork(work map[string]any, includeAbstract, snake bool) map[string]any {
	id := shortOpenAlexID(work["id"])
	ids := mapObj(work, "ids")
	src := mapObj(mapObj(work, "primary_location"), "source")
	oa := mapObj(work, "open_access")
	license := openAlexWorkLicense(work)

	var abstract string
	if includeAbstract && license != "" {
		if _, open := openAbstractLicenses[license]; open {
			abstract = reconstructOpenAlexAbstract(work["abstract_inverted_index"])
		}
	}

	var authors []map[string]any
	if rawAuths, ok := work["authorships"].([]any); ok {
		for _, item := range rawAuths {
			if len(authors) >= 12 {
				break
			}
			a, ok := item.(map[string]any)
			if !ok {
				continue
			}
			author := mapObj(a, "author")
			entry := map[string]any{
				"isCorresponding": mapBool(a, "is_corresponding"),
				"institutions":    openAlexDisplayNames(a["institutions"], 6),
			}
			if aid := shortOpenAlexID(author["id"]); aid != "" {
				entry["authorId"] = aid
			}
			if name := mapString(author, "display_name"); name != "" {
				entry["name"] = name
			}
			if orcid := mapString(author, "orcid"); orcid != "" {
				entry["orcid"] = orcid
			}
			if pos := mapString(a, "author_position"); pos != "" {
				entry["position"] = pos
			}
			authors = append(authors, entry)
		}
	}
	if authors == nil {
		authors = []map[string]any{}
	}

	workURL := mapString(work, "id")
	if id != "" {
		workURL = "https://openalex.org/" + id
	}
	doi := openAlexDOIValue(work["doi"])
	if doi == "" && ids != nil {
		doi = openAlexDOIValue(ids["doi"])
	}
	title := mapString(work, "title")
	if title == "" {
		title = mapString(work, "display_name")
	}

	biblio := mapObj(work, "biblio")
	if biblio == nil {
		biblio = map[string]any{}
	}

	oaOut := map[string]any{
		"isOpenAccess": mapBool(oa, "is_oa"),
	}
	if st := mapString(oa, "oa_status"); st != "" {
		oaOut["status"] = st
	}
	if oaURL := mapString(oa, "oa_url"); oaURL != "" {
		oaOut["url"] = oaURL
	}

	normalized := map[string]any{
		"isRetracted": mapBool(work, "is_retracted"),
		"authors":     authors,
		"biblio":      biblio,
		"openAccess":  oaOut,
		"keywords":    openAlexDisplayNames(work["keywords"], 8),
	}
	if id != "" {
		normalized["openalexId"] = id
	}
	if workURL != "" {
		normalized["url"] = workURL
	}
	if doi != "" {
		normalized["doi"] = doi
	}
	if ids != nil {
		if pmid := shortOpenAlexID(ids["pmid"]); pmid != "" {
			normalized["pmid"] = pmid
		}
		if pmcid := shortOpenAlexID(ids["pmcid"]); pmcid != "" {
			normalized["pmcid"] = pmcid
		}
	}
	if title != "" {
		normalized["title"] = title
	}
	if yr, ok := mapInt(work, "publication_year"); ok {
		normalized["publicationYear"] = yr
	}
	if pd := mapString(work, "publication_date"); pd != "" {
		normalized["publicationDate"] = pd
	}
	if typ := mapString(work, "type"); typ != "" {
		normalized["type"] = typ
	}
	if lang := mapString(work, "language"); lang != "" {
		normalized["language"] = lang
	}
	if src != nil && (mapString(src, "id") != "" || mapString(src, "display_name") != "") {
		srcOut := map[string]any{}
		if sid := shortOpenAlexID(src["id"]); sid != "" {
			srcOut["sourceId"] = sid
		}
		if dn := mapString(src, "display_name"); dn != "" {
			srcOut["displayName"] = dn
		}
		if issnL := mapString(src, "issn_l"); issnL != "" {
			srcOut["issnL"] = issnL
		}
		if st := mapString(src, "type"); st != "" {
			srcOut["type"] = st
		}
		normalized["source"] = srcOut
	}
	if cites, ok := mapInt(work, "cited_by_count"); ok {
		normalized["citedByCount"] = cites
	}
	if fwci, ok := mapFloat(work, "fwci"); ok {
		normalized["fwci"] = fwci
	}
	if refCount, ok := mapInt(work, "referenced_works_count"); ok {
		normalized["referencedWorksCount"] = refCount
	}
	if pdfURL := mapString(mapObj(work, "best_oa_location"), "pdf_url"); pdfURL != "" {
		normalized["bestOaPdfUrl"] = pdfURL
	}
	if topic := mapString(mapObj(work, "primary_topic"), "display_name"); topic != "" {
		normalized["primaryTopic"] = topic
	}
	if abstract != "" {
		normalized["abstract"] = abstract
	}
	if license != "" {
		normalized["abstractLicense"] = license
	}
	if includeAbstract && abstract == "" {
		normalized["abstractPolicy"] = "Abstract omitted unless OpenAlex exposes a declared open license and an inverted index."
	}

	if !snake {
		return normalized
	}
	snaked, _ := toSnakeKeys(normalized, snakeWorkOverrides).(map[string]any)
	snakeOA := map[string]any{
		"is_oa": mapBool(oa, "is_oa"),
	}
	if st := mapString(oa, "oa_status"); st != "" {
		snakeOA["oa_status"] = st
	}
	if oaURL := mapString(oa, "oa_url"); oaURL != "" {
		snakeOA["oa_url"] = oaURL
	}
	snaked["open_access"] = snakeOA
	return snaked
}

func normalizeOpenAlexAuthor(author map[string]any, snake bool) map[string]any {
	id := shortOpenAlexID(author["id"])
	stats := mapObj(author, "summary_stats")
	authorURL := mapString(author, "id")
	if id != "" {
		authorURL = "https://openalex.org/" + id
	}
	out := map[string]any{
		"lastKnownInstitutions": openAlexDisplayNames(author["last_known_institutions"], 6),
		"topics":                openAlexDisplayNames(author["topics"], 8),
	}
	if id != "" {
		out["authorId"] = id
	}
	if authorURL != "" {
		out["url"] = authorURL
	}
	if name := mapString(author, "display_name"); name != "" {
		out["name"] = name
	}
	if orcid := mapString(author, "orcid"); orcid != "" {
		out["orcid"] = orcid
	}
	if wc, ok := mapInt(author, "works_count"); ok {
		out["worksCount"] = wc
	}
	if cc, ok := mapInt(author, "cited_by_count"); ok {
		out["citedByCount"] = cc
	}
	if h, ok := mapInt(stats, "h_index"); ok {
		out["hIndex"] = h
	}
	if i10, ok := mapInt(stats, "i10_index"); ok {
		out["i10Index"] = i10
	}
	if !snake {
		return out
	}
	snaked, _ := toSnakeKeys(out, map[string]string{"topics": "top_topics"}).(map[string]any)
	return snaked
}

func normalizeOpenAlexSource(src map[string]any, snake bool) map[string]any {
	id := shortOpenAlexID(src["id"])
	stats := mapObj(src, "summary_stats")
	srcURL := mapString(src, "id")
	if id != "" {
		srcURL = "https://openalex.org/" + id
	}
	var issns []string
	if rawIssn, ok := src["issn"].([]any); ok {
		for _, item := range rawIssn {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				issns = append(issns, strings.TrimSpace(s))
			}
		}
	}
	if issns == nil {
		issns = []string{}
	}
	out := map[string]any{
		"issn": issns,
		"isOa": mapBool(src, "is_oa"),
	}
	if id != "" {
		out["sourceId"] = id
	}
	if srcURL != "" {
		out["url"] = srcURL
	}
	if dn := mapString(src, "display_name"); dn != "" {
		out["displayName"] = dn
	}
	if issnL := mapString(src, "issn_l"); issnL != "" {
		out["issnL"] = issnL
	}
	if typ := mapString(src, "type"); typ != "" {
		out["type"] = typ
	}
	if wc, ok := mapInt(src, "works_count"); ok {
		out["worksCount"] = wc
	}
	if cc, ok := mapInt(src, "cited_by_count"); ok {
		out["citedByCount"] = cc
	}
	if h, ok := mapInt(stats, "h_index"); ok {
		out["hIndex"] = h
	}
	if i10, ok := mapInt(stats, "i10_index"); ok {
		out["i10Index"] = i10
	}
	if hp := mapString(src, "homepage_url"); hp != "" {
		out["homepageUrl"] = hp
	}
	if !snake {
		return out
	}
	snaked, _ := toSnakeKeys(out, nil).(map[string]any)
	snaked["counts_by_year"] = sliceAnyCap(src["counts_by_year"], 12)
	return snaked
}

func sliceAnyCap(v any, capN int) []any {
	arr, ok := v.([]any)
	if !ok {
		return []any{}
	}
	if len(arr) > capN {
		return slices.Clone(arr[:capN])
	}
	return slices.Clone(arr)
}

func openAlexSortParam(val string, hasSearch bool) string {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "cited_by_count":
		return "cited_by_count:desc"
	case "publication_date", "pub_date":
		return "publication_date:desc"
	case "relevance":
		if hasSearch {
			return "relevance_score:desc"
		}
	}
	return ""
}

func normalizeOpenAlexWorkID(val string) string {
	clean := strings.TrimSpace(val)
	if m := openAlexWorkURLRe.FindStringSubmatch(clean); len(m) == 2 {
		return strings.ToUpper(m[1])
	}
	if m := openAlexDOIURLCaptureRe.FindStringSubmatch(clean); len(m) == 2 {
		return "doi:" + m[1]
	}
	if openAlexDOISchemeRe.MatchString(clean) {
		return "doi:" + openAlexDOISchemeStripRe.ReplaceAllString(clean, "")
	}
	if openAlexBareDOIRe.MatchString(clean) {
		return "doi:" + clean
	}
	if openAlexWorkIDRe.MatchString(clean) {
		return strings.ToUpper(clean)
	}
	return clean
}

func normalizeOpenAlexEntityID(val, prefix string) string {
	clean := strings.TrimSpace(val)
	urlRe := regexp.MustCompile(`(?i)^https?://openalex\.org/(` + prefix + `\d+)$`)
	if m := urlRe.FindStringSubmatch(clean); len(m) == 2 {
		return strings.ToUpper(m[1])
	}
	idRe := regexp.MustCompile(`(?i)^` + prefix + `\d+$`)
	if idRe.MatchString(clean) {
		return strings.ToUpper(clean)
	}
	if prefix == "S" && openAlexISSNRe.MatchString(clean) {
		return strings.ToUpper(openAlexISSNPrefixRe.ReplaceAllString(clean, ""))
	}
	return clean
}

func openAlexWithMeta(payload map[string]any, mode, query string, endpoints []string, credStatus string) map[string]any {
	if endpoints == nil {
		endpoints = []string{}
	}
	out := map[string]any{
		"schema":           scienceDBSchema,
		"source":           "openalex",
		"query":            query,
		"mode":             mode,
		"credentialStatus": credStatus,
		"provenance": map[string]any{
			"docs":      openAlexDocs,
			"endpoints": endpoints,
		},
	}
	maps.Copy(out, payload)
	return out
}

func buildOpenAlexWorkFilters(flags map[string]string, exact bool) []string {
	var filters []string
	yf := flags["year_from"]
	yt := flags["year_to"]
	switch {
	case yf != "" && yt != "":
		filters = append(filters, fmt.Sprintf("publication_year:%s-%s", yf, yt))
	case yf != "":
		if n, err := strconv.Atoi(yf); err == nil {
			filters = append(filters, fmt.Sprintf("publication_year:>%d", n-1))
		}
	case yt != "":
		if n, err := strconv.Atoi(yt); err == nil {
			filters = append(filters, fmt.Sprintf("publication_year:<%d", n+1))
		}
	}
	workType := flags["type"]
	if exact {
		workType = flags["work_type"]
	}
	if workType != "" {
		filters = append(filters, "type:"+workType)
	}
	oaRaw := flags["oa"]
	if oaRaw == "" {
		oaRaw = flags["open_access"]
	}
	if exact {
		oaRaw = flags["open_access_only"]
	}
	if b, ok := scienceBoolValue(oaRaw); ok && b {
		filters = append(filters, "open_access.is_oa:true")
	}
	venue := flags["source"]
	if exact {
		venue = flags["venue"]
	}
	if venue != "" {
		filters = append(filters, "primary_location.source.id:"+normalizeOpenAlexEntityID(venue, "S"))
	}
	return filters
}

func (c *scienceClient) resolveOpenAlexDOIWork(ctx context.Context, doiWorkID string) (openAlexResolvedWork, error) {
	doi := openAlexDOISchemeStripRe.ReplaceAllString(doiWorkID, "")
	u, err := c.openAlexEndpointURL("/works", map[string]string{
		"filter":   "doi:" + doi,
		"sort":     "cited_by_count:desc",
		"per-page": "20",
	})
	if err != nil {
		return openAlexResolvedWork{}, err
	}
	res, err := c.fetchOpenAlexJSON(ctx, u, true)
	if err != nil {
		return openAlexResolvedWork{}, err
	}
	payloadMap, _ := res.payload.(map[string]any)
	rawResults, _ := payloadMap["results"].([]any)
	rows := make([]map[string]any, 0, len(rawResults))
	for _, item := range rawResults {
		if m, ok := item.(map[string]any); ok {
			rows = append(rows, m)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		ci, _ := mapInt(rows[i], "cited_by_count")
		cj, _ := mapInt(rows[j], "cited_by_count")
		return ci > cj
	})
	if len(rows) == 0 {
		return openAlexResolvedWork{}, fmt.Errorf("OpenAlex has no work for doi:%s", doi)
	}

	claimants := make([]map[string]any, 0, len(rows))
	for _, w := range rows {
		title := mapString(w, "title")
		if title == "" {
			title = mapString(w, "display_name")
		}
		cl := map[string]any{
			"openalexId": shortOpenAlexID(w["id"]),
		}
		if title != "" {
			cl["title"] = title
		}
		if yr, ok := mapInt(w, "publication_year"); ok {
			cl["publicationYear"] = yr
		}
		if cc, ok := mapInt(w, "cited_by_count"); ok {
			cl["citedByCount"] = cc
		}
		claimants = append(claimants, cl)
	}
	workID := shortOpenAlexID(rows[0]["id"])
	if workID == "" {
		workID = doiWorkID
	}
	var note string
	if len(claimants) > 1 {
		note = fmt.Sprintf("%d OpenAlex works claim doi:%s; selected the most-cited claimant %s.", len(claimants), doi, workID)
	}
	return openAlexResolvedWork{
		claimants:        claimants,
		credentialStatus: res.credentialStatus,
		endpoints:        []string{res.endpoint},
		payload:          rows[0],
		resolutionNote:   note,
		workID:           workID,
	}, nil
}

func (c *scienceClient) fetchOpenAlexWorkByID(ctx context.Context, workID, selectFields string) (openAlexResolvedWork, error) {
	id := normalizeOpenAlexWorkID(workID)
	if openAlexDOISchemeRe.MatchString(id) {
		return c.resolveOpenAlexDOIWork(ctx, id)
	}
	u, err := c.openAlexEndpointURL("/works/"+url.PathEscape(id), map[string]string{
		"select": selectFields,
	})
	if err != nil {
		return openAlexResolvedWork{}, err
	}
	res, err := c.fetchOpenAlexJSON(ctx, u, true)
	if err != nil {
		return openAlexResolvedWork{}, err
	}
	payloadMap, _ := res.payload.(map[string]any)
	if payloadMap == nil {
		payloadMap = map[string]any{}
	}
	resolvedID := shortOpenAlexID(payloadMap["id"])
	if resolvedID == "" {
		resolvedID = id
	}
	return openAlexResolvedWork{
		credentialStatus: res.credentialStatus,
		endpoints:        []string{res.endpoint},
		payload:          payloadMap,
		workID:           resolvedID,
	}, nil
}

type openAlexListResult struct {
	credentialStatus string
	endpoint         string
	rows             []map[string]any
	total            int
}

func (c *scienceClient) fetchOpenAlexEntityList(
	ctx context.Context,
	path string,
	params map[string]string,
	mapRow func(map[string]any) map[string]any,
	maxRows int,
	allowRetry bool,
) (openAlexListResult, error) {
	u, err := c.openAlexEndpointURL(path, params)
	if err != nil {
		return openAlexListResult{}, err
	}
	res, err := c.fetchOpenAlexJSON(ctx, u, allowRetry)
	if err != nil {
		return openAlexListResult{}, err
	}
	payloadMap, _ := res.payload.(map[string]any)
	rawResults, _ := payloadMap["results"].([]any)
	rows := make([]map[string]any, 0, min(len(rawResults), maxRows))
	for _, item := range rawResults {
		if len(rows) >= maxRows {
			break
		}
		if m, ok := item.(map[string]any); ok {
			rows = append(rows, mapRow(m))
		}
	}
	total := len(rows)
	if cnt, ok := mapInt(mapObj(payloadMap, "meta"), "count"); ok {
		total = cnt
	}
	return openAlexListResult{
		credentialStatus: res.credentialStatus,
		endpoint:         res.endpoint,
		rows:             rows,
		total:            total,
	}, nil
}

type openAlexHydratedRefs struct {
	credentialStatus string
	endpoints        []string
	notHydrated      []string
	referenceIDs     []string
	rows             []map[string]any
	selectedCount    int
}

func (c *scienceClient) hydrateOpenAlexReferences(ctx context.Context, resolved openAlexResolvedWork, limit int, snake bool) (openAlexHydratedRefs, error) {
	var refIDs []string
	if rawRefs, ok := resolved.payload["referenced_works"].([]any); ok {
		for _, item := range rawRefs {
			if id := shortOpenAlexID(item); id != "" {
				refIDs = append(refIDs, id)
			}
		}
	}
	if refIDs == nil {
		refIDs = []string{}
	}
	selected := refIDs
	if len(selected) > limit {
		selected = refIDs[:limit]
	}
	endpoints := slices.Clone(resolved.endpoints)
	credStatus := resolved.credentialStatus
	rows := make([]map[string]any, 0, len(selected))
	idKey := "openalexId"
	if snake {
		idKey = "openalex_id"
	}

	if len(selected) > 0 {
		u, err := c.openAlexEndpointURL("/works", map[string]string{
			"filter":   "openalex:" + strings.Join(selected, "|"),
			"per-page": strconv.Itoa(min(len(selected), 200)),
		})
		if err != nil {
			return openAlexHydratedRefs{}, err
		}
		hydrated, err := c.fetchOpenAlexJSON(ctx, u, true)
		if err != nil {
			return openAlexHydratedRefs{}, err
		}
		endpoints = append(endpoints, hydrated.endpoint)
		credStatus = hydrated.credentialStatus

		order := make(map[string]int, len(selected))
		for i, id := range selected {
			order[id] = i
		}
		hMap, _ := hydrated.payload.(map[string]any)
		rawResults, _ := hMap["results"].([]any)
		for _, item := range rawResults {
			if m, ok := item.(map[string]any); ok {
				rows = append(rows, normalizeOpenAlexWork(m, false, snake))
			}
		}
		sort.SliceStable(rows, func(i, j int) bool {
			oi, okI := order[mapString(rows[i], idKey)]
			if !okI {
				oi = 999999
			}
			oj, okJ := order[mapString(rows[j], idKey)]
			if !okJ {
				oj = 999999
			}
			return oi < oj
		})
	}

	got := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		got[mapString(r, idKey)] = struct{}{}
	}
	notHydrated := make([]string, 0)
	for _, id := range selected {
		if _, ok := got[id]; !ok {
			notHydrated = append(notHydrated, id)
		}
	}
	return openAlexHydratedRefs{
		credentialStatus: credStatus,
		endpoints:        endpoints,
		notHydrated:      notHydrated,
		referenceIDs:     refIDs,
		rows:             rows,
		selectedCount:    len(selected),
	}, nil
}

func openAlexDOIMeta(resolved *openAlexResolvedWork, snake bool) map[string]any {
	out := map[string]any{}
	if resolved == nil {
		return out
	}
	if snake {
		if resolved.workID != "" {
			out["work_id"] = resolved.workID
		}
		if len(resolved.claimants) > 1 {
			out["doi_claimants"] = resolved.claimants
		}
		if resolved.resolutionNote != "" {
			out["doi_resolution_note"] = resolved.resolutionNote
		}
		return out
	}
	if len(resolved.claimants) > 1 {
		out["doiClaimants"] = resolved.claimants
	}
	if resolved.resolutionNote != "" {
		out["doiResolutionNote"] = resolved.resolutionNote
	}
	return out
}

func (c *scienceClient) searchExactOpenAlex(ctx context.Context, query string, defaultLimit *int) (map[string]any, bool, error) {
	m := openAlexExactModeRe.FindStringSubmatch(strings.TrimSpace(query))
	if len(m) < 3 {
		return nil, false, nil
	}
	name := strings.ToLower(m[1])
	rest := strings.TrimSpace(m[2])
	flags, text := scienceParseKeyValueQuery(rest)

	exactLimit := func(fallback int) int {
		if raw := flags["max_records"]; raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				return scienceSafeLimit(&n, fallback, openAlexMaxExactRecords)
			}
		}
		if defaultLimit != nil {
			return scienceSafeLimit(defaultLimit, fallback, openAlexMaxExactRecords)
		}
		return scienceSafeLimit(nil, fallback, openAlexMaxExactRecords)
	}

	paged := func(total int, rows []map[string]any) map[string]any {
		return map[string]any{
			"api_total":          total,
			"n_records_returned": len(rows),
			"records_truncated":  total > len(rows),
			"records":            rows,
		}
	}

	switch name {
	case "openalex_search_works":
		maxRecs := exactLimit(50)
		filters := buildOpenAlexWorkFilters(flags, true)
		if text == "" && len(filters) == 0 {
			return nil, true, errors.New("openalex_search_works requires a query, venue, year, type, or open-access filter.")
		}
		sortFlag := flags["sort"]
		if sortFlag == "" {
			sortFlag = "relevance"
		}
		incAbs, _ := scienceBoolValue(flags["include_abstracts"])
		oaOnly, _ := scienceBoolValue(flags["open_access_only"])

		res, err := c.fetchOpenAlexEntityList(
			ctx,
			"/works",
			map[string]string{
				"search":   text,
				"filter":   strings.Join(filters, ","),
				"sort":     openAlexSortParam(sortFlag, text != ""),
				"per-page": strconv.Itoa(min(maxRecs, 200)),
			},
			func(row map[string]any) map[string]any {
				return normalizeOpenAlexWork(row, incAbs, true)
			},
			maxRecs,
			false,
		)
		if err != nil {
			return nil, true, err
		}
		filterMeta := map[string]any{
			"open_access_only": oaOnly,
		}
		if flags["year_from"] != "" {
			filterMeta["year_from"] = flags["year_from"]
		}
		if flags["year_to"] != "" {
			filterMeta["year_to"] = flags["year_to"]
		}
		if flags["work_type"] != "" {
			filterMeta["work_type"] = flags["work_type"]
		}
		if flags["venue"] != "" {
			filterMeta["venue"] = flags["venue"]
		}
		body := paged(res.total, res.rows)
		body["search"] = text
		body["filters"] = filterMeta
		body["sort"] = sortFlag
		return openAlexWithMeta(body, name, query, []string{res.endpoint}, res.credentialStatus), true, nil

	case "openalex_get_work":
		resolved, err := c.fetchOpenAlexWorkByID(ctx, rest, "")
		if err != nil {
			return nil, true, err
		}
		record := normalizeOpenAlexWork(resolved.payload, true, true)
		if abs := reconstructOpenAlexAbstract(resolved.payload["abstract_inverted_index"]); abs != "" {
			record["abstract"] = abs
			delete(record, "abstract_policy")
		}
		var refs []string
		if rawRefs, ok := resolved.payload["referenced_works"].([]any); ok {
			for _, item := range rawRefs {
				if id := shortOpenAlexID(item); id != "" {
					refs = append(refs, id)
				}
			}
		}
		if refs == nil {
			refs = []string{}
		}
		record["referenced_works"] = refs
		record["counts_by_year"] = sliceAnyCap(resolved.payload["counts_by_year"], 12)

		body := openAlexDOIMeta(&resolved, true)
		maps.Copy(body, record)
		body["results"] = []map[string]any{record}
		return openAlexWithMeta(body, name, query, resolved.endpoints, resolved.credentialStatus), true, nil

	case "openalex_citations":
		if text == "" {
			return nil, true, errors.New("openalex_citations requires an OpenAlex work id or DOI.")
		}
		resolved, err := c.fetchOpenAlexWorkByID(ctx, text, "")
		if err != nil {
			return nil, true, err
		}
		maxRecs := exactLimit(50)
		sortFlag := flags["sort"]
		if sortFlag == "" {
			sortFlag = "cited_by_count"
		}
		incAbs, _ := scienceBoolValue(flags["include_abstracts"])
		res, err := c.fetchOpenAlexEntityList(
			ctx,
			"/works",
			map[string]string{
				"filter":   "cites:" + resolved.workID,
				"sort":     openAlexSortParam(sortFlag, false),
				"per-page": strconv.Itoa(min(maxRecs, 200)),
			},
			func(row map[string]any) map[string]any {
				return normalizeOpenAlexWork(row, incAbs, true)
			},
			maxRecs,
			false,
		)
		if err != nil {
			return nil, true, err
		}
		body := openAlexDOIMeta(&resolved, true)
		maps.Copy(body, paged(res.total, res.rows))
		endpoints := append(slices.Clone(resolved.endpoints), res.endpoint)
		return openAlexWithMeta(body, name, query, endpoints, res.credentialStatus), true, nil

	case "openalex_references":
		if text == "" {
			return nil, true, errors.New("openalex_references requires an OpenAlex work id or DOI.")
		}
		resolved, err := c.fetchOpenAlexWorkByID(ctx, text, "")
		if err != nil {
			return nil, true, err
		}
		h, err := c.hydrateOpenAlexReferences(ctx, resolved, exactLimit(100), true)
		if err != nil {
			return nil, true, err
		}
		body := openAlexDOIMeta(&resolved, true)
		body["n_references"] = len(h.referenceIDs)
		body["n_records_returned"] = len(h.rows)
		body["records_truncated"] = len(h.referenceIDs) > h.selectedCount
		body["references_not_hydrated"] = h.notHydrated
		body["reference_ids"] = h.referenceIDs
		body["records"] = h.rows
		return openAlexWithMeta(body, name, query, h.endpoints, h.credentialStatus), true, nil

	case "openalex_search_authors":
		if text == "" {
			return nil, true, errors.New("openalex_search_authors requires a name query.")
		}
		maxRecs := exactLimit(25)
		res, err := c.fetchOpenAlexEntityList(
			ctx,
			"/authors",
			map[string]string{
				"search":   text,
				"per-page": strconv.Itoa(min(maxRecs, 200)),
			},
			func(row map[string]any) map[string]any {
				return normalizeOpenAlexAuthor(row, true)
			},
			maxRecs,
			false,
		)
		if err != nil {
			return nil, true, err
		}
		body := paged(res.total, res.rows)
		body["search"] = text
		return openAlexWithMeta(body, name, query, []string{res.endpoint}, res.credentialStatus), true, nil

	case "openalex_get_author":
		id := normalizeOpenAlexEntityID(text, "A")
		if id == "" {
			return nil, true, errors.New("openalex_get_author requires an author id or ORCID.")
		}
		worksSample := 10
		if raw := flags["works_sample"]; raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				worksSample = scienceSafeLimit(&n, 10, openAlexMaxExactRecords)
			}
		}
		u, err := c.openAlexEndpointURL("/authors/"+url.PathEscape(id), nil)
		if err != nil {
			return nil, true, err
		}
		authorRes, err := c.fetchOpenAlexJSON(ctx, u, false)
		if err != nil {
			return nil, true, err
		}
		rawAuthor, _ := authorRes.payload.(map[string]any)
		if rawAuthor == nil {
			rawAuthor = map[string]any{}
		}
		resolvedAuthorID := shortOpenAlexID(rawAuthor["id"])
		if resolvedAuthorID == "" {
			resolvedAuthorID = id
		}
		works, err := c.fetchOpenAlexEntityList(
			ctx,
			"/works",
			map[string]string{
				"filter":   "author.id:" + resolvedAuthorID,
				"sort":     "cited_by_count:desc",
				"per-page": strconv.Itoa(min(worksSample, 200)),
			},
			func(row map[string]any) map[string]any {
				return normalizeOpenAlexWork(row, false, true)
			},
			worksSample,
			false,
		)
		if err != nil {
			return nil, true, err
		}
		author := normalizeOpenAlexAuthor(rawAuthor, true)
		authorWithWorks := maps.Clone(author)
		authorWithWorks["top_works"] = works.rows

		body := maps.Clone(author)
		body["counts_by_year"] = sliceAnyCap(rawAuthor["counts_by_year"], 12)
		body["top_works_total"] = works.total
		body["top_works"] = works.rows
		body["results"] = []map[string]any{authorWithWorks}
		return openAlexWithMeta(body, name, query, []string{authorRes.endpoint, works.endpoint}, works.credentialStatus), true, nil

	case "openalex_venue_info":
		if text == "" {
			return nil, true, errors.New("openalex_venue_info requires a source id, ISSN, or venue name.")
		}
		if openAlexSourceIDRe.MatchString(text) || openAlexSourceURLRe.MatchString(text) || openAlexISSNRe.MatchString(text) {
			sid := normalizeOpenAlexEntityID(text, "S")
			u, err := c.openAlexEndpointURL("/sources/"+url.PathEscape(sid), nil)
			if err != nil {
				return nil, true, err
			}
			srcRes, err := c.fetchOpenAlexJSON(ctx, u, false)
			if err != nil {
				return nil, true, err
			}
			rawSrc, _ := srcRes.payload.(map[string]any)
			row := normalizeOpenAlexSource(rawSrc, true)
			body := maps.Clone(row)
			body["n_records_returned"] = 1
			body["records"] = []map[string]any{row}
			return openAlexWithMeta(body, name, query, []string{srcRes.endpoint}, srcRes.credentialStatus), true, nil
		}
		maxRecs := exactLimit(10)
		res, err := c.fetchOpenAlexEntityList(
			ctx,
			"/sources",
			map[string]string{
				"search":   text,
				"per-page": strconv.Itoa(min(maxRecs, 200)),
			},
			func(row map[string]any) map[string]any {
				return normalizeOpenAlexSource(row, true)
			},
			maxRecs,
			false,
		)
		if err != nil {
			return nil, true, err
		}
		body := paged(res.total, res.rows)
		body["search"] = text
		return openAlexWithMeta(body, name, query, []string{res.endpoint}, res.credentialStatus), true, nil
	}

	return nil, false, nil
}

func (c *scienceClient) searchOpenAlex(ctx context.Context, req scienceSearchRequest) (map[string]any, error) {
	query, err := scienceCleanQuery(req.Query, "")
	if err != nil {
		return nil, err
	}
	limit := scienceSafeLimit(req.Limit, scienceDefaultLimit, scienceMaxLimit)
	if exact, handled, err := c.searchExactOpenAlex(ctx, query, req.Limit); handled {
		return exact, err
	}

	if oaRateLimitRe.MatchString(query) {
		if openAlexAPIKey() == "" {
			return openAlexWithMeta(map[string]any{
				"error":                  "openalex_key_required",
				"message":                "Set OPENALEX_API_KEY to check OpenAlex rate-limit and usage status. " + openAlexAPIKeyHint,
				"totalCount":             0,
				"returned":               0,
				"results":                []map[string]any{},
				"anonymousBudgetWarning": "OpenAlex rate-limit diagnostics require OPENALEX_API_KEY.",
			}, "rate-limit", query, []string{}, "OPENALEX_API_KEY missing. "+openAlexAPIKeyHint), nil
		}
		u, err := c.openAlexEndpointURL("/rate-limit", nil)
		if err != nil {
			return nil, err
		}
		res, err := c.fetchOpenAlexJSON(ctx, u, true)
		if err != nil {
			return nil, err
		}
		pMap, _ := res.payload.(map[string]any)
		if pMap == nil {
			pMap = map[string]any{}
		}
		return openAlexWithMeta(map[string]any{
			"totalCount": 1,
			"returned":   1,
			"results":    []map[string]any{pMap},
		}, "rate-limit", query, []string{res.endpoint}, res.credentialStatus), nil
	}

	if oaAuthorsRe.MatchString(query) {
		term := strings.TrimSpace(oaAuthorsRe.ReplaceAllString(query, ""))
		res, err := c.fetchOpenAlexEntityList(
			ctx,
			"/authors",
			map[string]string{"search": term, "per-page": strconv.Itoa(limit)},
			func(row map[string]any) map[string]any { return normalizeOpenAlexAuthor(row, false) },
			limit,
			true,
		)
		if err != nil {
			return nil, err
		}
		return openAlexWithMeta(map[string]any{
			"totalCount": res.total,
			"returned":   len(res.rows),
			"results":    res.rows,
		}, "author-search", query, []string{res.endpoint}, res.credentialStatus), nil
	}

	if oaAuthorRe.MatchString(query) {
		id := normalizeOpenAlexEntityID(strings.TrimSpace(oaAuthorRe.ReplaceAllString(query, "")), "A")
		u, err := c.openAlexEndpointURL("/authors/"+url.PathEscape(id), nil)
		if err != nil {
			return nil, err
		}
		res, err := c.fetchOpenAlexJSON(ctx, u, true)
		if err != nil {
			return nil, err
		}
		pMap, _ := res.payload.(map[string]any)
		return openAlexWithMeta(map[string]any{
			"authorId":   id,
			"totalCount": 1,
			"returned":   1,
			"results":    []map[string]any{normalizeOpenAlexAuthor(pMap, false)},
		}, "author-detail", query, []string{res.endpoint}, res.credentialStatus), nil
	}

	if oaSourcesRe.MatchString(query) {
		term := strings.TrimSpace(oaSourcesRe.ReplaceAllString(query, ""))
		res, err := c.fetchOpenAlexEntityList(
			ctx,
			"/sources",
			map[string]string{"search": term, "per-page": strconv.Itoa(limit)},
			func(row map[string]any) map[string]any { return normalizeOpenAlexSource(row, false) },
			limit,
			true,
		)
		if err != nil {
			return nil, err
		}
		return openAlexWithMeta(map[string]any{
			"totalCount": res.total,
			"returned":   len(res.rows),
			"results":    res.rows,
		}, "source-search", query, []string{res.endpoint}, res.credentialStatus), nil
	}

	if oaSourceRe.MatchString(query) {
		id := normalizeOpenAlexEntityID(strings.TrimSpace(oaSourceRe.ReplaceAllString(query, "")), "S")
		u, err := c.openAlexEndpointURL("/sources/"+url.PathEscape(id), nil)
		if err != nil {
			return nil, err
		}
		res, err := c.fetchOpenAlexJSON(ctx, u, true)
		if err != nil {
			return nil, err
		}
		pMap, _ := res.payload.(map[string]any)
		return openAlexWithMeta(map[string]any{
			"sourceId":   id,
			"totalCount": 1,
			"returned":   1,
			"results":    []map[string]any{normalizeOpenAlexSource(pMap, false)},
		}, "source-detail", query, []string{res.endpoint}, res.credentialStatus), nil
	}

	if oaCitationsRe.MatchString(query) {
		inputID := normalizeOpenAlexWorkID(strings.TrimSpace(oaCitationsRe.ReplaceAllString(query, "")))
		var resolved *openAlexResolvedWork
		workID := inputID
		var endpoints []string
		if openAlexDOISchemeRe.MatchString(inputID) {
			r, err := c.resolveOpenAlexDOIWork(ctx, inputID)
			if err != nil {
				return nil, err
			}
			resolved = &r
			workID = r.workID
			endpoints = append(endpoints, r.endpoints...)
		}
		res, err := c.fetchOpenAlexEntityList(
			ctx,
			"/works",
			map[string]string{
				"filter":   "cites:" + workID,
				"sort":     "cited_by_count:desc",
				"per-page": strconv.Itoa(limit),
			},
			func(row map[string]any) map[string]any { return normalizeOpenAlexWork(row, false, false) },
			limit,
			true,
		)
		if err != nil {
			return nil, err
		}
		endpoints = append(endpoints, res.endpoint)
		body := openAlexDOIMeta(resolved, false)
		body["workId"] = workID
		body["totalCount"] = res.total
		body["returned"] = len(res.rows)
		body["recordsTruncated"] = res.total > len(res.rows)
		body["results"] = res.rows
		return openAlexWithMeta(body, "citations", query, endpoints, res.credentialStatus), nil
	}

	if oaReferencesRe.MatchString(query) {
		resolved, err := c.fetchOpenAlexWorkByID(ctx, strings.TrimSpace(oaReferencesRe.ReplaceAllString(query, "")), "id,referenced_works")
		if err != nil {
			return nil, err
		}
		h, err := c.hydrateOpenAlexReferences(ctx, resolved, limit, false)
		if err != nil {
			return nil, err
		}
		body := openAlexDOIMeta(&resolved, false)
		body["workId"] = resolved.workID
		body["referenceIds"] = h.referenceIDs
		body["referencesNotHydrated"] = h.notHydrated
		body["totalCount"] = len(h.referenceIDs)
		body["returned"] = len(h.rows)
		body["recordsTruncated"] = len(h.referenceIDs) > h.selectedCount
		body["results"] = h.rows
		return openAlexWithMeta(body, "references", query, h.endpoints, h.credentialStatus), nil
	}

	detailTarget := query
	if m := oaWorkDetailRe.FindStringSubmatch(query); len(m) == 2 {
		detailTarget = m[1]
	}
	detailCandidate := normalizeOpenAlexWorkID(detailTarget)
	if oaDetailIDRe.MatchString(detailCandidate) {
		resolved, err := c.fetchOpenAlexWorkByID(ctx, detailCandidate, "")
		if err != nil {
			return nil, err
		}
		rec := normalizeOpenAlexWork(resolved.payload, true, false)
		var refs []string
		if rawRefs, ok := resolved.payload["referenced_works"].([]any); ok {
			for _, item := range rawRefs {
				if id := shortOpenAlexID(item); id != "" {
					refs = append(refs, id)
				}
			}
		}
		if refs == nil {
			refs = []string{}
		}
		rec["referencedWorks"] = refs
		rec["countsByYear"] = sliceAnyCap(resolved.payload["counts_by_year"], 12)
		body := openAlexDOIMeta(&resolved, false)
		body["workId"] = resolved.workID
		body["totalCount"] = 1
		body["returned"] = 1
		body["results"] = []map[string]any{rec}
		return openAlexWithMeta(body, "work-detail", query, resolved.endpoints, resolved.credentialStatus), nil
	}

	semantic := oaSemanticRe.MatchString(query)
	var stripped string
	if semantic {
		stripped = strings.TrimSpace(oaSemanticRe.ReplaceAllString(query, ""))
	} else {
		stripped = strings.TrimSpace(oaSearchPrefixRe.ReplaceAllString(query, ""))
	}
	flags, text := scienceParseKeyValueQuery(stripped)
	filters := buildOpenAlexWorkFilters(flags, false)
	if semantic && text == "" {
		return nil, errors.New("OpenAlex semantic search requires query text.")
	}
	if text == "" && len(filters) == 0 {
		return nil, errors.New("OpenAlex work search requires text or filters.")
	}

	params := map[string]string{
		"filter":   strings.Join(filters, ","),
		"per-page": strconv.Itoa(limit),
	}
	sortFlag := flags["sort"]
	if sortFlag == "" {
		sortFlag = "relevance"
	}
	if semantic {
		params["search.semantic"] = text
	} else {
		params["search"] = text
		params["sort"] = openAlexSortParam(sortFlag, text != "")
	}
	incAbs, _ := scienceBoolValue(flags["abstracts"])

	res, err := c.fetchOpenAlexEntityList(
		ctx,
		"/works",
		params,
		func(row map[string]any) map[string]any { return normalizeOpenAlexWork(row, incAbs, false) },
		limit,
		true,
	)
	if err != nil {
		return nil, err
	}

	mode := "work-search"
	outSort := sortFlag
	if semantic {
		mode = "work-semantic-search"
		outSort = "semantic"
	}
	if filters == nil {
		filters = []string{}
	}
	body := map[string]any{
		"search":           text,
		"filters":          filters,
		"sort":             outSort,
		"totalCount":       res.total,
		"returned":         len(res.rows),
		"recordsTruncated": res.total > len(res.rows),
		"results":          res.rows,
	}
	if openAlexAPIKey() == "" {
		body["anonymousBudgetWarning"] = openAlexAPIKeyHint
	}
	return openAlexWithMeta(body, mode, query, []string{res.endpoint}, res.credentialStatus), nil
}
