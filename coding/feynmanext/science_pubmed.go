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
	"strconv"
	"strings"
)

const (
	ncbiEutilsDocs       = "https://www.ncbi.nlm.nih.gov/books/NBK25499/"
	pmcIDConvDocs        = "https://pmc.ncbi.nlm.nih.gov/tools/id-converter-api/"
	pubmedMaxIDBatch     = 20
	pubmedMaxFullTextIDs = 5
	pubmedMaxSections    = 10
)

var (
	pubmedOptionRe       = regexp.MustCompile(`(?:^|\s)([a-zA-Z_][\w-]*)=(?:"([^"]*)"|'([^']*)'|([^\s;]+))`)
	pubmedSplitIDsRe     = regexp.MustCompile(`[\s,;]+`)
	pubmedBareDigitsRe   = regexp.MustCompile(`^\d+(?:[\s,;]+\d+)*$`)
	pubmedBarePMCIDRe    = regexp.MustCompile(`(?i)^PMC\d+$`)
	pubmedConvertModeRe  = regexp.MustCompile(`(?i)^(?:convert|ids?)(?::|\s+)`)
	pubmedMetaModeRe     = regexp.MustCompile(`(?i)^(?:metadata|article|get|pmid)(?::|\s+)`)
	pubmedRelatedModeRe  = regexp.MustCompile(`(?i)^(?:related|links?)(?::|\s+)`)
	pubmedFullTextModeRe = regexp.MustCompile(`(?i)^(?:fulltext|full-text|pmc)(?::|\s+)`)
	pubmedCopyModeRe     = regexp.MustCompile(`(?i)^(?:copyright|license)(?::|\s+)`)
	pubmedCitationModeRe = regexp.MustCompile(`(?i)^(?:citation|citmatch)(?::|\s+)`)
	pubmedPMCIDPrefixRe  = regexp.MustCompile(`(?i)^pmcid\s*:`)
	pubmedSemicolonRe    = regexp.MustCompile(`\s*;\s*`)

	pubmedMonthMap = map[string]string{
		"Jan": "01", "Feb": "02", "Mar": "03", "Apr": "04",
		"May": "05", "Jun": "06", "Jul": "07", "Aug": "08",
		"Sep": "09", "Oct": "10", "Nov": "11", "Dec": "12",
	}
)

func pubmedArticleURL(pmid string) string {
	return fmt.Sprintf("https://pubmed.ncbi.nlm.nih.gov/%s/", pmid)
}

func pmcArticleURL(pmcid string) string {
	return fmt.Sprintf("https://pmc.ncbi.nlm.nih.gov/articles/%s/", pmcid)
}

func ncbiCommonParams(includeKey bool) url.Values {
	q := url.Values{}
	q.Set("tool", "feynman")
	if email := strings.TrimSpace(os.Getenv("NCBI_EMAIL")); email != "" {
		q.Set("email", email)
	}
	if includeKey {
		if apiKey := strings.TrimSpace(os.Getenv("NCBI_API_KEY")); apiKey != "" {
			q.Set("api_key", apiKey)
		}
	}
	return q
}

func (c *scienceClient) eutilsURL(endpoint string, params map[string]string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(c.ncbiEutilsBase, "/") + "/" + strings.TrimLeft(endpoint, "/"))
	if err != nil {
		return nil, err
	}
	q := ncbiCommonParams(true)
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u, nil
}

// pmcIDConvURL builds the PMC ID Converter URL and intentionally omits api_key.
func (c *scienceClient) pmcIDConvURLWithIDs(ids []string, idType string) (*url.URL, error) {
	u, err := url.Parse(c.pmcIDConvURL)
	if err != nil {
		return nil, err
	}
	capped := ids
	if len(capped) > pubmedMaxIDBatch {
		capped = capped[:pubmedMaxIDBatch]
	}
	q := ncbiCommonParams(false)
	q.Set("ids", strings.Join(capped, ","))
	q.Set("format", "json")
	q.Set("idtype", idType)
	u.RawQuery = q.Encode()
	return u, nil
}

func pubmedMeta(mode, query string, endpoints []string, payload map[string]any, docs any) map[string]any {
	if docs == nil {
		docs = ncbiEutilsDocs
	}
	if endpoints == nil {
		endpoints = []string{}
	}
	out := map[string]any{
		"schema": scienceDBSchema,
		"source": "pubmed",
		"mode":   mode,
		"query":  query,
		"provenance": map[string]any{
			"docs":      docs,
			"endpoints": endpoints,
		},
	}
	maps.Copy(out, payload)
	return out
}

func (c *scienceClient) pubmedSend(ctx context.Context, u *url.URL, accept string) (int, string, []byte, error) {
	for attempt := 0; ; attempt++ {
		if err := c.ncbiPacer.Wait(ctx, u); err != nil {
			return 0, "", nil, err
		}
		status, statusText, _, body, err := scienceDoHTTP(ctx, c.client(), c.timeout(), u.String(), map[string]string{
			"Accept":     accept,
			"User-Agent": sciencePubMedUA,
		})
		if err != nil {
			return 0, "", nil, err
		}
		if status == http.StatusTooManyRequests && attempt == 0 {
			if sleepErr := c.sleep(ctx, c.pubmedRetryWait); sleepErr != nil {
				return 0, "", nil, sleepErr
			}
			continue
		}
		return status, statusText, body, nil
	}
}

func (c *scienceClient) pubmedFetchJSON(ctx context.Context, u *url.URL) (map[string]any, error) {
	status, statusText, body, err := c.pubmedSend(ctx, u, "application/json")
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("PubMed request failed: %d %s", status, statusText)
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("PubMed returned invalid JSON: %w", err)
	}
	if payload == nil {
		payload = map[string]any{}
	}
	return payload, nil
}

func (c *scienceClient) pubmedFetchText(ctx context.Context, u *url.URL, accept string) (string, error) {
	if accept == "" {
		accept = "application/xml,text/xml,text/plain,*/*"
	}
	status, statusText, body, err := c.pubmedSend(ctx, u, accept)
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("PubMed request failed: %d %s", status, statusText)
	}
	return string(body), nil
}

func (c *scienceClient) pubmedFetchOptionalText(ctx context.Context, u *url.URL) (int, string, error) {
	status, statusText, body, err := c.pubmedSend(ctx, u, "application/xml,text/xml,*/*")
	if err != nil {
		return 0, "", err
	}
	if status == http.StatusNotFound {
		return status, "", nil
	}
	if status < 200 || status >= 300 {
		return status, "", fmt.Errorf("PubMed request failed: %d %s", status, statusText)
	}
	return status, string(body), nil
}

func pubmedQueryOptions(query string) map[string]string {
	opts := make(map[string]string)
	for _, m := range pubmedOptionRe.FindAllStringSubmatch(query, -1) {
		if len(m) < 5 {
			continue
		}
		val := m[2]
		if val == "" {
			val = m[3]
		}
		if val == "" {
			val = m[4]
		}
		opts[strings.ToLower(m[1])] = val
	}
	return opts
}

func pubmedRemoveOptions(query string) string {
	return scienceCollapseWS(pubmedOptionRe.ReplaceAllString(query, " "))
}

func pubmedStripMode(query string, modes []string) string {
	re := regexp.MustCompile(`(?i)^(?:` + strings.Join(modes, "|") + `)(?::|\s+)\s*`)
	return strings.TrimSpace(re.ReplaceAllString(strings.TrimSpace(query), ""))
}

func pubmedSplitIDs(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, tok := range pubmedSplitIDsRe.Split(raw, -1) {
		if t := strings.TrimSpace(tok); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func pubmedParseIDList(query string, modes, optionKeys []string) []string {
	body := pubmedStripMode(query, modes)
	opts := pubmedQueryOptions(body)
	seen := make(map[string]struct{})
	var ids []string
	add := func(list []string) {
		for _, id := range list {
			key := strings.ToLower(id)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			ids = append(ids, id)
		}
	}
	for _, k := range optionKeys {
		add(pubmedSplitIDs(opts[k]))
	}
	add(pubmedSplitIDs(pubmedRemoveOptions(body)))
	return ids
}

func (c *scienceClient) searchPubMed(ctx context.Context, req scienceSearchRequest) (map[string]any, error) {
	clean := strings.TrimSpace(req.Query)
	switch {
	case pubmedConvertModeRe.MatchString(clean):
		return c.pubmedConvertArticleIDs(ctx, req)
	case pubmedMetaModeRe.MatchString(clean) || pubmedBareDigitsRe.MatchString(clean):
		return c.pubmedFetchArticleMetadata(ctx, req)
	case pubmedRelatedModeRe.MatchString(clean):
		return c.pubmedRelatedArticles(ctx, req)
	case pubmedFullTextModeRe.MatchString(clean) || pubmedBarePMCIDRe.MatchString(clean):
		return c.pubmedFullTextArticles(ctx, req)
	case pubmedCopyModeRe.MatchString(clean):
		return c.pubmedCopyrightStatus(ctx, req)
	case pubmedCitationModeRe.MatchString(clean):
		return c.pubmedCitationLookup(ctx, req)
	default:
		return c.pubmedSearchArticles(ctx, req)
	}
}

func (c *scienceClient) pubmedSearchArticles(ctx context.Context, req scienceSearchRequest) (map[string]any, error) {
	query, err := scienceCleanQuery(req.Query, "PubMed search requires a non-empty query.")
	if err != nil {
		return nil, err
	}
	opts := pubmedQueryOptions(query)
	term := pubmedRemoveOptions(pubmedStripMode(query, []string{"search"}))
	if term == "" {
		term = query
	}

	limitPtr := req.Limit
	if limitPtr == nil {
		for _, k := range []string{"max_results", "max"} {
			if raw := opts[k]; raw != "" {
				if n, err := strconv.Atoi(raw); err == nil {
					limitPtr = &n
					break
				}
			}
		}
	}
	limit := scienceSafeLimit(limitPtr, scienceDefaultLimit, scienceMaxLimit)

	retstart := 0
	if raw := opts["retstart"]; raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			retstart = n
		}
	}
	sortOrder := opts["sort"]
	if sortOrder == "" {
		sortOrder = req.Sort
	}
	if sortOrder == "" {
		sortOrder = "relevance"
	}

	searchParams := map[string]string{
		"db":       "pubmed",
		"retmode":  "json",
		"retmax":   strconv.Itoa(limit),
		"retstart": strconv.Itoa(retstart),
		"sort":     sortOrder,
		"term":     term,
	}
	if opts["date_from"] != "" || opts["date_to"] != "" {
		dt := opts["datetype"]
		if dt == "" {
			dt = "pdat"
		}
		searchParams["datetype"] = dt
	}
	if opts["date_from"] != "" {
		searchParams["mindate"] = opts["date_from"]
	}
	if opts["date_to"] != "" {
		searchParams["maxdate"] = opts["date_to"]
	}

	searchURL, err := c.eutilsURL("esearch.fcgi", searchParams)
	if err != nil {
		return nil, err
	}
	searchPayload, err := c.pubmedFetchJSON(ctx, searchURL)
	if err != nil {
		return nil, err
	}
	esearch := mapObj(searchPayload, "esearchresult")
	rawIDList, _ := esearch["idlist"].([]any)
	ids := make([]string, 0, len(rawIDList))
	for _, rawID := range rawIDList {
		if s := strings.TrimSpace(fmt.Sprint(rawID)); s != "" && s != "<nil>" {
			ids = append(ids, s)
		}
	}
	endpoints := []string{redactEndpointAPIKey(searchURL.String())}
	total, hasTotal := mapInt(esearch, "count")
	qt := mapString(esearch, "querytranslation")

	if len(ids) == 0 {
		out := map[string]any{
			"totalCount": total,
			"returned":   0,
			"hasMore":    false,
			"results":    []map[string]any{},
		}
		if qt != "" {
			out["queryTranslation"] = qt
		}
		return pubmedMeta("search", term, endpoints, out, ncbiEutilsDocs), nil
	}

	summaryURL, err := c.eutilsURL("esummary.fcgi", map[string]string{
		"db":      "pubmed",
		"id":      strings.Join(ids, ","),
		"retmode": "json",
	})
	if err != nil {
		return nil, err
	}
	endpoints = append(endpoints, redactEndpointAPIKey(summaryURL.String()))
	summaryPayload, err := c.pubmedFetchJSON(ctx, summaryURL)
	if err != nil {
		return nil, err
	}
	resMap := mapObj(summaryPayload, "result")

	results := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		doc := mapObj(resMap, id)
		if len(doc) == 0 {
			continue
		}
		var doi string
		if aids, ok := doc["articleids"].([]any); ok {
			for _, item := range aids {
				if aObj, ok := item.(map[string]any); ok && strings.EqualFold(mapString(aObj, "idtype"), "doi") {
					doi = mapString(aObj, "value")
					break
				}
			}
		}
		authors := make([]string, 0, 8)
		if rawAuths, ok := doc["authors"].([]any); ok {
			for _, item := range rawAuths {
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
		pubTypes := make([]string, 0)
		if rawTypes, ok := doc["pubtype"].([]any); ok {
			for _, item := range rawTypes {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					pubTypes = append(pubTypes, strings.TrimSpace(s))
				}
			}
		}
		journal := mapString(doc, "fulljournalname")
		if journal == "" {
			journal = mapString(doc, "source")
		}
		pubDate := mapString(doc, "pubdate")
		if pubDate == "" {
			pubDate = mapString(doc, "epubdate")
		}

		rec := map[string]any{
			"pmid":             id,
			"authors":          authors,
			"publicationTypes": pubTypes,
			"url":              pubmedArticleURL(id),
		}
		if title := mapString(doc, "title"); title != "" {
			rec["title"] = title
		}
		if journal != "" {
			rec["journal"] = journal
		}
		if pubDate != "" {
			rec["publicationDate"] = pubDate
		}
		if doi != "" {
			rec["doi"] = doi
			rec["doiUrl"] = scienceDOIURL(doi)
		}
		results = append(results, rec)
	}

	totalCount := len(results)
	if hasTotal {
		totalCount = total
	}
	out := map[string]any{
		"totalCount": totalCount,
		"returned":   len(results),
		"retstart":   retstart,
		"hasMore":    retstart+len(results) < totalCount,
		"results":    results,
	}
	if qt != "" {
		out["queryTranslation"] = qt
	}
	return pubmedMeta("search", term, endpoints, out, ncbiEutilsDocs), nil
}

func (c *scienceClient) pubmedFetchArticleMetadata(ctx context.Context, req scienceSearchRequest) (map[string]any, error) {
	pmids := pubmedParseIDList(req.Query, []string{"metadata", "article", "get", "pmid"}, []string{"pmids", "ids"})
	if len(pmids) == 0 {
		return nil, errors.New("PubMed metadata lookup requires at least one PMID.")
	}
	batch := pmids
	if len(batch) > pubmedMaxIDBatch {
		batch = batch[:pubmedMaxIDBatch]
	}
	u, err := c.eutilsURL("efetch.fcgi", map[string]string{
		"db":      "pubmed",
		"id":      strings.Join(batch, ","),
		"retmode": "xml",
	})
	if err != nil {
		return nil, err
	}
	xmlText, err := c.pubmedFetchText(ctx, u, "")
	if err != nil {
		return nil, err
	}
	results := parsePubMedArticlesXML(xmlText)
	return pubmedMeta("metadata", req.Query, []string{redactEndpointAPIKey(u.String())}, map[string]any{
		"requestedPmids":       pmids,
		"returned":             len(results),
		"results":              results,
		"importantLegalNotice": "Cite PubMed and returned DOI links when using article metadata in answers.",
	}, ncbiEutilsDocs), nil
}

func (c *scienceClient) pubmedConvertArticleIDs(ctx context.Context, req scienceSearchRequest) (map[string]any, error) {
	opts := pubmedQueryOptions(req.Query)
	ids := pubmedParseIDList(req.Query, []string{"convert", "id", "ids"}, []string{"ids"})
	if len(ids) == 0 {
		return nil, errors.New("PubMed ID conversion requires ids, for example convert:35486828 id_type=pmid.")
	}
	idType := opts["id_type"]
	if idType == "" {
		idType = opts["idtype"]
	}
	if idType == "" {
		idType = "pmid"
	}
	idType = strings.ToLower(idType)

	u, err := c.pmcIDConvURLWithIDs(ids, idType)
	if err != nil {
		return nil, err
	}
	payload, err := c.pubmedFetchJSON(ctx, u)
	if err != nil {
		return nil, err
	}
	rawRecords, _ := payload["records"].([]any)
	results := make([]map[string]any, 0, len(rawRecords))
	for _, item := range rawRecords {
		r, ok := item.(map[string]any)
		if !ok {
			continue
		}
		reqID := mapString(r, "requested-id")
		if reqID == "" {
			reqID = mapString(r, "requested_id")
		}
		pmid := mapString(r, "pmid")
		pmcid := mapString(r, "pmcid")
		doi := mapString(r, "doi")
		rec := map[string]any{}
		if reqID != "" {
			rec["requestedId"] = reqID
		}
		if pmid != "" {
			rec["pmid"] = pmid
			rec["pubmedUrl"] = pubmedArticleURL(pmid)
		}
		if pmcid != "" {
			rec["pmcid"] = pmcid
			rec["pmcUrl"] = pmcArticleURL(pmcid)
		}
		if doi != "" {
			rec["doi"] = doi
			rec["doiUrl"] = scienceDOIURL(doi)
		}
		if st := mapString(r, "status"); st != "" {
			rec["status"] = st
		}
		if errMsg := mapString(r, "errmsg"); errMsg != "" {
			rec["error"] = errMsg
		}
		results = append(results, rec)
	}

	return pubmedMeta("id-conversion", req.Query, []string{redactEndpointAPIKey(u.String())}, map[string]any{
		"idType":   idType,
		"returned": len(results),
		"results":  results,
	}, pmcIDConvDocs), nil
}

func (c *scienceClient) pubmedRelatedArticles(ctx context.Context, req scienceSearchRequest) (map[string]any, error) {
	opts := pubmedQueryOptions(req.Query)
	pmids := pubmedParseIDList(req.Query, []string{"related", "link", "links"}, []string{"pmids", "ids"})
	if len(pmids) == 0 {
		return nil, errors.New("PubMed related-article lookup requires at least one PMID.")
	}
	linkType := opts["link_type"]
	if linkType == "" {
		linkType = opts["linkname"]
	}
	if linkType == "" {
		linkType = "pubmed_pubmed"
	}

	maxPtr := req.Limit
	for _, k := range []string{"max_results", "max"} {
		if raw := opts[k]; raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				maxPtr = &n
				break
			}
		}
	}
	maxResults := scienceSafeLimit(maxPtr, scienceDefaultLimit, scienceMaxLimit)

	db := "pubmed"
	if parts := strings.Split(linkType, "_"); len(parts) > 1 && parts[1] != "" {
		db = parts[1]
	}
	batch := pmids
	if len(batch) > pubmedMaxIDBatch {
		batch = batch[:pubmedMaxIDBatch]
	}

	u, err := c.eutilsURL("elink.fcgi", map[string]string{
		"dbfrom":   "pubmed",
		"db":       db,
		"id":       strings.Join(batch, ","),
		"retmode":  "json",
		"linkname": linkType,
	})
	if err != nil {
		return nil, err
	}
	payload, err := c.pubmedFetchJSON(ctx, u)
	if err != nil {
		return nil, err
	}
	rawLinksets, _ := payload["linksets"].([]any)
	linksets := make([]map[string]any, 0, len(rawLinksets))
	returned := 0

	for _, item := range rawLinksets {
		ls, ok := item.(map[string]any)
		if !ok {
			continue
		}
		var lsIDs []string
		if rawIDs, ok := ls["ids"].([]any); ok {
			for _, id := range rawIDs {
				if s := strings.TrimSpace(fmt.Sprint(id)); s != "" && s != "<nil>" {
					lsIDs = append(lsIDs, s)
				}
			}
		}
		if lsIDs == nil {
			lsIDs = []string{}
		}
		var dbs []map[string]any
		if rawDBs, ok := ls["linksetdbs"].([]any); ok {
			for _, dbItem := range rawDBs {
				dbObj, ok := dbItem.(map[string]any)
				if !ok {
					continue
				}
				var links []string
				if rawLinks, ok := dbObj["links"].([]any); ok {
					for _, l := range rawLinks {
						if len(links) >= maxResults {
							break
						}
						if s := strings.TrimSpace(fmt.Sprint(l)); s != "" && s != "<nil>" {
							links = append(links, s)
						}
					}
				}
				if links == nil {
					links = []string{}
				}
				returned += len(links)
				dbs = append(dbs, map[string]any{
					"dbto":     mapString(dbObj, "dbto"),
					"linkname": mapString(dbObj, "linkname"),
					"links":    links,
				})
			}
		}
		if dbs == nil {
			dbs = []map[string]any{}
		}
		linksets = append(linksets, map[string]any{
			"dbfrom":     mapString(ls, "dbfrom"),
			"ids":        lsIDs,
			"linksetdbs": dbs,
		})
	}

	return pubmedMeta("related", req.Query, []string{redactEndpointAPIKey(u.String())}, map[string]any{
		"linkType":       linkType,
		"requestedPmids": pmids,
		"linksets":       linksets,
		"returned":       returned,
	}, ncbiEutilsDocs), nil
}

func (c *scienceClient) pubmedFullTextArticles(ctx context.Context, req scienceSearchRequest) (map[string]any, error) {
	ids := pubmedParseIDList(req.Query, []string{"fulltext", "full-text", "pmc"}, []string{"pmcids", "ids"})
	if len(ids) == 0 {
		return nil, errors.New("PubMed full-text lookup requires a PMCID, for example fulltext:PMC5815332.")
	}
	capN := min(scienceSafeLimit(req.Limit, scienceDefaultLimit, scienceMaxLimit), pubmedMaxFullTextIDs)
	if len(ids) > capN {
		ids = ids[:capN]
	}

	epmcBase := strings.TrimRight(c.europePMCBase, "/")
	endpoints := make([]string, 0, len(ids)*2)
	results := make([]map[string]any, 0, len(ids))

	for _, raw := range ids {
		clean := strings.TrimSpace(pubmedPMCIDPrefixRe.ReplaceAllString(strings.TrimSpace(raw), ""))
		pmcid := strings.ToUpper(clean)
		if digitsOnlyRe.MatchString(clean) {
			pmcid = "PMC" + clean
		}
		availURL, err := url.Parse(epmcBase + "/search")
		if err != nil {
			return nil, err
		}
		q := url.Values{}
		q.Set("query", "PMCID:"+pmcid)
		q.Set("format", "json")
		q.Set("resultType", "core")
		q.Set("pageSize", "1")
		availURL.RawQuery = q.Encode()
		endpoints = append(endpoints, availURL.String())

		availPayload, err := c.pubmedFetchJSON(ctx, availURL)
		if err != nil {
			return nil, err
		}
		var hit map[string]any
		if list, ok := mapObj(availPayload, "resultList")["result"].([]any); ok && len(list) > 0 {
			hit, _ = list[0].(map[string]any)
		}
		if !strings.EqualFold(mapString(hit, "pmcid"), pmcid) {
			results = append(results, map[string]any{
				"inputId":           raw,
				"pmcid":             pmcid,
				"found":             false,
				"fullTextAvailable": false,
				"fullTextStatus":    "not_found",
				"detail":            "PMCID did not resolve via Europe PMC.",
			})
			continue
		}

		pmid := mapString(hit, "pmid")
		if pmid == "" {
			pmid = mapString(hit, "id")
		}
		base := map[string]any{
			"inputId":           raw,
			"pmcid":             pmcid,
			"found":             true,
			"fullTextAvailable": false,
			"url":               pmcArticleURL(pmcid),
		}
		if pmid != "" {
			base["pmid"] = pmid
		}
		if doi := mapString(hit, "doi"); doi != "" {
			base["doi"] = doi
		}
		if title := mapString(hit, "title"); title != "" {
			base["title"] = title
		}

		if !strings.EqualFold(mapString(hit, "isOpenAccess"), "Y") {
			base["fullTextStatus"] = "not_open_access"
			results = append(results, base)
			continue
		}

		xmlURL, err := url.Parse(fmt.Sprintf("%s/%s/fullTextXML", epmcBase, url.PathEscape(pmcid)))
		if err != nil {
			return nil, err
		}
		endpoints = append(endpoints, xmlURL.String())
		status, xmlText, err := c.pubmedFetchOptionalText(ctx, xmlURL)
		if err != nil {
			return nil, err
		}
		if xmlText != "" {
			results = append(results, parsePubMedFullTextXML(xmlText, pmcid, hit))
		} else {
			if status == http.StatusNotFound {
				base["fullTextStatus"] = "xml_not_available"
			} else {
				base["fullTextStatus"] = "not_retrieved"
			}
			results = append(results, base)
		}
	}

	return pubmedMeta("fulltext", req.Query, endpoints, map[string]any{
		"delegatedSource":      "Europe PMC open-access fullTextXML",
		"returned":             len(results),
		"results":              results,
		"importantLegalNotice": "Cite PubMed/PMC and DOI links when using returned full-text section snippets.",
	}, []string{ncbiEutilsDocs, europePMCDocs}), nil
}

func (c *scienceClient) pubmedCopyrightStatus(ctx context.Context, req scienceSearchRequest) (map[string]any, error) {
	pmids := pubmedParseIDList(req.Query, []string{"copyright", "license"}, []string{"pmids", "ids"})
	if len(pmids) == 0 {
		return nil, errors.New("PubMed copyright lookup requires at least one PMID.")
	}
	batch := pmids
	if len(batch) > pubmedMaxIDBatch {
		batch = batch[:pubmedMaxIDBatch]
	}

	convURL, err := c.pmcIDConvURLWithIDs(batch, "pmid")
	if err != nil {
		return nil, err
	}
	efetchURL, err := c.eutilsURL("efetch.fcgi", map[string]string{
		"db":      "pubmed",
		"id":      strings.Join(batch, ","),
		"retmode": "xml",
	})
	if err != nil {
		return nil, err
	}
	endpoints := []string{
		redactEndpointAPIKey(convURL.String()),
		redactEndpointAPIKey(efetchURL.String()),
	}

	convPayload, err := c.pubmedFetchJSON(ctx, convURL)
	if err != nil {
		return nil, err
	}
	idMap := make(map[string]map[string]any)
	if recs, ok := convPayload["records"].([]any); ok {
		for _, item := range recs {
			r, ok := item.(map[string]any)
			if !ok {
				continue
			}
			pmid := mapString(r, "pmid")
			if pmid == "" {
				pmid = mapString(r, "requested-id")
			}
			if pmid != "" {
				idMap[pmid] = r
			}
		}
	}

	efetchXML, err := c.pubmedFetchText(ctx, efetchURL, "")
	if err != nil {
		return nil, err
	}
	pubmedCopyMap := parsePubMedCopyrightXML(efetchXML)

	epmcBase := strings.TrimRight(c.europePMCBase, "/")
	results := make([]map[string]any, 0, len(batch))
	foundInPubmed, foundInPmc, notFoundCount, openAccessCount := 0, 0, 0, 0

	for _, pmid := range batch {
		mapped := idMap[pmid]
		pmcid := mapString(mapped, "pmcid")
		doi := mapString(mapped, "doi")
		pubmedCopy := pubmedCopyMap[pmid]

		var pmcLic map[string]any
		var pmcCopy map[string]any
		if pmcid != "" {
			upperPMC := strings.ToUpper(pmcid)
			xmlURL, err := url.Parse(fmt.Sprintf("%s/%s/fullTextXML", epmcBase, url.PathEscape(upperPMC)))
			if err != nil {
				return nil, err
			}
			endpoints = append(endpoints, xmlURL.String())
			_, xmlText, err := c.pubmedFetchOptionalText(ctx, xmlURL)
			if err != nil {
				return nil, err
			}
			if xmlText != "" {
				full := parsePubMedFullTextXML(xmlText, upperPMC, map[string]any{"pmid": pmid, "doi": doi})
				pmcLic = mapObj(full, "license")
				pmcCopy = mapObj(full, "copyright")
			}
		}

		source := "not_available"
		switch {
		case len(pmcLic) > 0 && (mapString(pmcLic, "type") != "" || mapString(pmcLic, "url") != ""):
			source = "pmc"
			foundInPmc++
		case pubmedCopy != "":
			source = "pubmed"
			foundInPubmed++
		default:
			notFoundCount++
		}

		isOA := mapBool(pmcLic, "isOpenAccess")
		if isOA {
			openAccessCount++
		}

		copyOut := map[string]any{}
		stmt := mapString(pmcCopy, "statement")
		if stmt == "" {
			stmt = pubmedCopy
		}
		if stmt != "" {
			copyOut["statement"] = stmt
		}
		if yr, ok := mapInt(pmcCopy, "year"); ok {
			copyOut["year"] = yr
		}

		licOut := map[string]any{
			"isOpenAccess": isOA,
		}
		if t := mapString(pmcLic, "type"); t != "" {
			licOut["type"] = t
		}
		if lu := mapString(pmcLic, "url"); lu != "" {
			licOut["url"] = lu
		}

		checked := []string{"pubmed"}
		avail := map[string]any{
			"pubmedUrl": pubmedArticleURL(pmid),
		}
		if pmcid != "" {
			checked = append(checked, "pmc")
			avail["pmcUrl"] = pmcArticleURL(pmcid)
		}
		if doi != "" {
			avail["doiUrl"] = scienceDOIURL(doi)
		}

		rec := map[string]any{
			"pmid":           pmid,
			"copyright":      copyOut,
			"license":        licOut,
			"source":         source,
			"checkedSources": checked,
			"availableAt":    avail,
		}
		if pmcid != "" {
			rec["pmcid"] = pmcid
		}
		if doi != "" {
			rec["doi"] = doi
		}
		results = append(results, rec)
	}

	return pubmedMeta("copyright", req.Query, endpoints, map[string]any{
		"returned": len(results),
		"results":  results,
		"summary": map[string]any{
			"totalChecked":    len(results),
			"foundInPubmed":   foundInPubmed,
			"foundInPmc":      foundInPmc,
			"notFound":        notFoundCount,
			"openAccessCount": openAccessCount,
		},
	}, []string{ncbiEutilsDocs, pmcIDConvDocs, europePMCDocs}), nil
}

func (c *scienceClient) pubmedCitationLookup(ctx context.Context, req scienceSearchRequest) (map[string]any, error) {
	type citationInput struct {
		journal   string
		year      string
		volume    string
		firstPage string
		author    string
		key       string
	}
	body := pubmedStripMode(req.Query, []string{"citation", "citmatch"})
	var citations []citationInput
	for i, chunk := range pubmedSemicolonRe.Split(body, -1) {
		chunk = strings.TrimSpace(chunk)
		if chunk == "" {
			continue
		}
		o := pubmedQueryOptions(chunk)
		fp := o["first_page"]
		if fp == "" {
			fp = o["page"]
		}
		key := o["key"]
		if key == "" {
			key = fmt.Sprintf("citation-%d", i+1)
		}
		ci := citationInput{
			journal:   o["journal"],
			year:      o["year"],
			volume:    o["volume"],
			firstPage: fp,
			author:    o["author"],
			key:       key,
		}
		if ci.journal != "" || ci.year != "" || ci.firstPage != "" || ci.author != "" {
			citations = append(citations, ci)
		}
	}
	if len(citations) == 0 {
		return nil, errors.New("PubMed citation lookup requires fields like citation journal=Nature year=2020 volume=580 first_page=123 author=Smith.")
	}
	if len(citations) > pubmedMaxIDBatch {
		citations = citations[:pubmedMaxIDBatch]
	}

	linesIn := make([]string, len(citations))
	for i, ci := range citations {
		linesIn[i] = strings.Join([]string{ci.journal, ci.year, ci.volume, ci.firstPage, ci.author, ci.key, ""}, "|")
	}
	u, err := c.eutilsURL("ecitmatch.cgi", map[string]string{
		"db":      "pubmed",
		"retmode": "text",
		"bdata":   strings.Join(linesIn, "\n"),
	})
	if err != nil {
		return nil, err
	}
	respText, err := c.pubmedFetchText(ctx, u, "text/plain,*/*")
	if err != nil {
		return nil, err
	}
	var respLines []string
	for _, line := range strings.Split(strings.ReplaceAll(strings.TrimSpace(respText), "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			respLines = append(respLines, line)
		}
	}

	results := make([]map[string]any, 0, len(citations))
	for i, ci := range citations {
		var pmid string
		if i < len(respLines) {
			parts := strings.Split(respLines[i], "|")
			if len(parts) > 6 {
				pmid = strings.TrimSpace(parts[6])
			}
		}
		status := "not_found"
		if pmid != "" {
			status = "found"
		}
		rec := map[string]any{
			"key":    ci.key,
			"status": status,
		}
		if ci.journal != "" {
			rec["journal"] = ci.journal
		}
		if ci.year != "" {
			rec["year"] = ci.year
		}
		if ci.volume != "" {
			rec["volume"] = ci.volume
		}
		if ci.firstPage != "" {
			rec["first_page"] = ci.firstPage
		}
		if ci.author != "" {
			rec["author"] = ci.author
		}
		if pmid != "" {
			rec["pmid"] = pmid
			rec["pubmedUrl"] = pubmedArticleURL(pmid)
		}
		results = append(results, rec)
	}

	return pubmedMeta("citation-lookup", req.Query, []string{redactEndpointAPIKey(u.String())}, map[string]any{
		"returned": len(results),
		"results":  results,
	}, ncbiEutilsDocs), nil
}

// --- PubMed & JATS XML Parsers (document-order preserving) ---

func parsePubMedDate(node *xmlNode) map[string]string {
	if node == nil {
		return nil
	}
	out := make(map[string]string)
	if yr := node.firstChild("Year").inlineText(); yr != "" {
		out["year"] = yr
	}
	if mRaw := node.firstChild("Month").inlineText(); mRaw != "" {
		if mapped, ok := pubmedMonthMap[mRaw]; ok {
			out["month"] = mapped
		} else if digitsOnlyRe.MatchString(mRaw) && len(mRaw) == 1 {
			out["month"] = "0" + mRaw
		} else {
			out["month"] = mRaw
		}
	}
	if dRaw := node.firstChild("Day").inlineText(); dRaw != "" {
		if digitsOnlyRe.MatchString(dRaw) && len(dRaw) == 1 {
			out["day"] = "0" + dRaw
		} else {
			out["day"] = dRaw
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func parsePubMedArticleIDs(article *xmlNode) map[string]string {
	ids := make(map[string]string)
	if medline := article.firstChild("MedlineCitation"); medline != nil {
		if pmid := medline.firstChild("PMID").inlineText(); pmid != "" {
			ids["pmid"] = pmid
		}
	}
	if pubData := article.firstChild("PubmedData"); pubData != nil {
		if list := pubData.firstChild("ArticleIdList"); list != nil {
			for _, item := range list.childrenByTag("ArticleId") {
				idType := strings.ToLower(item.attr("IdType"))
				val := item.inlineText()
				if idType == "" || val == "" {
					continue
				}
				switch idType {
				case "pubmed":
					ids["pmid"] = val
				case "pmc", "doi", "pii":
					ids[idType] = val
				}
			}
		}
	}
	return ids
}

func parsePubMedAuthors(authorList *xmlNode) []map[string]any {
	if authorList == nil {
		return []map[string]any{}
	}
	nodes := authorList.childrenByTag("Author")
	out := make([]map[string]any, 0, len(nodes))
	for _, a := range nodes {
		affiliations := make([]string, 0)
		for _, info := range a.childrenByTag("AffiliationInfo") {
			// Only read <Affiliation> elements; ignore sibling <Identifier> tags.
			for _, aff := range info.childrenByTag("Affiliation") {
				if text := aff.inlineText(); text != "" {
					affiliations = append(affiliations, text)
				}
			}
		}
		if collective := a.firstChild("CollectiveName").inlineText(); collective != "" {
			out = append(out, map[string]any{
				"collectiveName": collective,
				"affiliations":   affiliations,
			})
			continue
		}
		entry := map[string]any{
			"affiliations": affiliations,
		}
		if ln := a.firstChild("LastName").inlineText(); ln != "" {
			entry["lastName"] = ln
		}
		if fn := a.firstChild("ForeName").inlineText(); fn != "" {
			entry["foreName"] = fn
		}
		if init := a.firstChild("Initials").inlineText(); init != "" {
			entry["initials"] = init
		}
		out = append(out, entry)
	}
	return out
}

func parsePubMedArticleNode(articleNode *xmlNode) map[string]any {
	medline := articleNode.firstChild("MedlineCitation")
	article := medline.firstChild("Article")
	journal := article.firstChild("Journal")
	issue := journal.firstChild("JournalIssue")

	var abstractParts []string
	if abs := article.firstChild("Abstract"); abs != nil {
		for _, part := range abs.childrenByTag("AbstractText") {
			if txt := part.inlineText(); txt != "" {
				abstractParts = append(abstractParts, txt)
			}
		}
	}

	identifiers := parsePubMedArticleIDs(articleNode)

	journalObj := map[string]any{}
	if jt := journal.firstChild("Title").inlineText(); jt != "" {
		journalObj["title"] = jt
	}
	if iso := journal.firstChild("ISOAbbreviation").inlineText(); iso != "" {
		journalObj["isoAbbreviation"] = iso
	}

	pubDate := parsePubMedDate(issue.firstChild("PubDate"))
	if pubDate == nil {
		pubDate = parsePubMedDate(article.firstChild("ArticleDate"))
	}

	meshTerms := make([]string, 0)
	if meshList := medline.firstChild("MeshHeadingList"); meshList != nil {
		for _, h := range meshList.childrenByTag("MeshHeading") {
			if d := h.firstChild("DescriptorName").inlineText(); d != "" {
				meshTerms = append(meshTerms, d)
			}
		}
	}

	articleTypes := make([]string, 0)
	if ptList := article.firstChild("PublicationTypeList"); ptList != nil {
		for _, pt := range ptList.childrenByTag("PublicationType") {
			if t := pt.inlineText(); t != "" {
				articleTypes = append(articleTypes, t)
			}
		}
	}

	citationObj := map[string]any{}
	if v := issue.firstChild("Volume").inlineText(); v != "" {
		citationObj["volume"] = v
	}
	if iss := issue.firstChild("Issue").inlineText(); iss != "" {
		citationObj["issue"] = iss
	}
	if pg := article.firstChild("Pagination").firstChild("MedlinePgn").inlineText(); pg != "" {
		citationObj["pages"] = pg
	}

	out := map[string]any{
		"identifiers":  identifiers,
		"journal":      journalObj,
		"authors":      parsePubMedAuthors(article.firstChild("AuthorList")),
		"meshTerms":    meshTerms,
		"articleTypes": articleTypes,
		"citation":     citationObj,
	}
	if pmid := identifiers["pmid"]; pmid != "" {
		out["pmid"] = pmid
		out["url"] = pubmedArticleURL(pmid)
	}
	if pmcid := identifiers["pmc"]; pmcid != "" {
		out["pmcid"] = pmcid
	}
	if doi := identifiers["doi"]; doi != "" {
		out["doi"] = doi
		out["doiUrl"] = scienceDOIURL(doi)
	}
	if title := article.firstChild("ArticleTitle").inlineText(); title != "" {
		out["title"] = title
	}
	if len(abstractParts) > 0 {
		out["abstract"] = strings.Join(abstractParts, "\n")
	}
	if pubDate != nil {
		out["publicationDate"] = pubDate
	}
	if lang := article.firstChild("Language").inlineText(); lang != "" {
		out["language"] = lang
	}
	return out
}

func parsePubMedArticlesXML(rawXML string) []map[string]any {
	doc, _ := parseXMLTree(rawXML)
	set := doc.firstChild("PubmedArticleSet")
	if set == nil {
		if sets := doc.descendantsByTag("PubmedArticleSet"); len(sets) > 0 {
			set = sets[0]
		}
	}
	nodes := set.childrenByTag("PubmedArticle")
	out := make([]map[string]any, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, parsePubMedArticleNode(n))
	}
	return out
}

func parsePubMedCopyrightXML(rawXML string) map[string]string {
	doc, _ := parseXMLTree(rawXML)
	set := doc.firstChild("PubmedArticleSet")
	if set == nil {
		if sets := doc.descendantsByTag("PubmedArticleSet"); len(sets) > 0 {
			set = sets[0]
		}
	}
	out := make(map[string]string)
	for _, n := range set.childrenByTag("PubmedArticle") {
		ids := parsePubMedArticleIDs(n)
		pmid := ids["pmid"]
		if pmid == "" {
			continue
		}
		copyText := n.firstChild("MedlineCitation").firstChild("Article").firstChild("Abstract").firstChild("CopyrightInformation").inlineText()
		if copyText != "" {
			out[pmid] = copyText
		}
	}
	return out
}

func parsePubMedFullTextXML(rawXML, pmcid string, fallback map[string]any) map[string]any {
	doc, _ := parseXMLTree(rawXML)
	article := doc.firstChild("article")
	if article == nil {
		if articles := doc.descendantsByTag("article"); len(articles) > 0 {
			article = articles[0]
		}
	}
	meta := article.firstChild("front").firstChild("article-meta")
	body := article.firstChild("body")

	excluded := map[string]struct{}{
		"fig":        {},
		"table-wrap": {},
		"sec":        {},
	}
	sections := make([]map[string]any, 0, pubmedMaxSections)
	for i, sec := range body.childrenByTag("sec") {
		if len(sections) >= pubmedMaxSections {
			break
		}
		snippet := scienceTruncateText(jatsExtractText(sec, excluded), 1200, "...")
		if snippet == "" {
			continue
		}
		title := jatsExtractText(sec.firstChild("title"), nil)
		if title == "" {
			title = fmt.Sprintf("Section %d", i+1)
		}
		sections = append(sections, map[string]any{
			"index":       i + 1,
			"title":       title,
			"textSnippet": snippet,
		})
	}

	findArticleID := func(idType string) string {
		for _, aid := range meta.childrenByTag("article-id") {
			if strings.EqualFold(aid.attr("pub-id-type"), idType) {
				if v := aid.inlineText(); v != "" {
					return v
				}
			}
		}
		return ""
	}

	pmid := findArticleID("pmid")
	if pmid == "" {
		pmid = mapString(fallback, "pmid")
	}
	doi := findArticleID("doi")
	if doi == "" {
		doi = mapString(fallback, "doi")
	}
	title := jatsExtractText(meta.firstChild("title-group").firstChild("article-title"), nil)
	if title == "" {
		title = mapString(fallback, "title")
	}

	var absParts []string
	for _, p := range meta.firstChild("abstract").childrenByTag("p") {
		if txt := jatsExtractText(p, nil); txt != "" {
			absParts = append(absParts, txt)
		}
	}
	abstract := scienceTruncateText(strings.Join(absParts, " "), 2000, "...")
	if abstract == "" {
		abstract = mapString(fallback, "abstractText")
	}

	perms := meta.firstChild("permissions")
	licNode := perms.firstChild("license")
	licType := licNode.attr("license-type")
	licURL := licNode.attr("href")
	licenseObj := map[string]any{
		"isOpenAccess": licType != "" || licURL != "",
	}
	if licType != "" {
		licenseObj["type"] = licType
	}
	if licURL != "" {
		licenseObj["url"] = licURL
	}

	copyObj := map[string]any{}
	if stmt := perms.firstChild("copyright-statement").inlineText(); stmt != "" {
		copyObj["statement"] = stmt
	}
	if yrStr := perms.firstChild("copyright-year").inlineText(); yrStr != "" {
		if yr, err := strconv.Atoi(yrStr); err == nil {
			copyObj["year"] = yr
		}
	}

	out := map[string]any{
		"inputId":           pmcid,
		"pmcid":             pmcid,
		"fullTextStatus":    "retrieved",
		"fullTextAvailable": true,
		"sectionCount":      len(sections),
		"sections":          sections,
		"license":           licenseObj,
		"copyright":         copyObj,
		"rawXmlBytes":       len(rawXML),
		"url":               pmcArticleURL(pmcid),
		"contentPolicy":     "Returned section snippets are bounded; raw fullTextXML is not included in tool output.",
	}
	if pmid != "" {
		out["pmid"] = pmid
	}
	if doi != "" {
		out["doi"] = doi
	}
	if title != "" {
		out["title"] = title
	}
	if abstract != "" {
		out["abstract"] = abstract
	}
	return out
}
