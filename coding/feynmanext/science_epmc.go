package feynmanext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const europePMCDocs = "https://europepmc.org/RestfulWebService"

var (
	epmcFullTextQueryRe   = regexp.MustCompile(`(?i)^(?:(?:fulltext|full-text|jats|sections)(?::|\s+)|PMC\d+$|pmcid\s*:\s*(?:PMC)?\d+$|pmid\s*:\s*\d+$)`)
	epmcFullTextPrefixRe  = regexp.MustCompile(`(?i)^(?:fulltext|full-text|jats|sections)(?::|\s+)\s*`)
	epmcOptRe             = regexp.MustCompile(`(?:^|\s)([a-zA-Z_][\w-]*)=([^\s]+)`)
	epmcSplitRe           = regexp.MustCompile(`[\s,;]+`)
	epmcPMCIDPrefixRe     = regexp.MustCompile(`(?i)^(?:pmcid|pmid)\s*:\s*`)
	epmcURLPrefixRe       = regexp.MustCompile(`(?i)^https?://(?:(?:www\.)?ncbi\.nlm\.nih\.gov/pmc|pmc\.ncbi\.nlm\.nih\.gov|europepmc\.org)/articles/`)
	epmcPMCIDRe           = regexp.MustCompile(`(?i)^PMC\d+$`)
	epmcPMIDRe            = regexp.MustCompile(`^\d+$`)
	epmcNCBIHostRe        = regexp.MustCompile(`(?i)^(?:www\.)?ncbi\.nlm\.nih\.gov$`)
	epmcPMCHostRe         = regexp.MustCompile(`(?i)^pmc\.ncbi\.nlm\.nih\.gov$`)
	epmcEPMCHostRe        = regexp.MustCompile(`(?i)^(?:www\.)?europepmc\.org$`)
	epmcNumberingPrefixRe = regexp.MustCompile(`^[0-9ivx]+[.):\s]+`)

	epmcRetryStatuses = map[int]struct{}{
		http.StatusTooManyRequests:     {},
		http.StatusInternalServerError: {},
		http.StatusBadGateway:          {},
		http.StatusServiceUnavailable:  {},
		http.StatusGatewayTimeout:      {},
	}

	jatsBlockTags = map[string]struct{}{
		"abstract":   {},
		"sec":        {},
		"title":      {},
		"p":          {},
		"caption":    {},
		"label":      {},
		"list":       {},
		"list-item":  {},
		"def-list":   {},
		"def-item":   {},
		"term":       {},
		"def":        {},
		"disp-quote": {},
		"verse-line": {},
		"break":      {},
		"tr":         {},
		"td":         {},
		"th":         {},
	}

	imradByType = map[string]string{
		"conclusion":   "conclusion",
		"conclusions":  "conclusion",
		"discussion":   "discussion",
		"intro":        "introduction",
		"introduction": "introduction",
		"methods":      "methods",
		"results":      "results",
	}

	imradByTitle = []struct {
		re    *regexp.Regexp
		label string
	}{
		{regexp.MustCompile(`^(?:introduction|background)\b`), "introduction"},
		{regexp.MustCompile(`^(?:materials?\s+and\s+methods?|methods?|methodology|experimental procedures?|online methods)\b`), "methods"},
		{regexp.MustCompile(`^results?\s+and\s+discussion\b`), "results_and_discussion"},
		{regexp.MustCompile(`^(?:results?|findings)\b`), "results"},
		{regexp.MustCompile(`^discussion\b`), "discussion"},
		{regexp.MustCompile(`^(?:conclusions?|summary)\b`), "conclusion"},
	}
)

// jatsExtractText renders a JATS XML subtree in strict document order,
// spacing around block elements while keeping inline elements (sub/sup/italic)
// contiguous with surrounding text.
func jatsExtractText(node *xmlNode, excludedTags map[string]struct{}) string {
	if node == nil {
		return ""
	}
	var b strings.Builder
	var walk func(cur *xmlNode)
	walk = func(cur *xmlNode) {
		if cur.Tag == "" {
			b.WriteString(cur.Text)
			return
		}
		if excludedTags != nil {
			if _, skip := excludedTags[cur.Tag]; skip {
				b.WriteByte(' ')
				return
			}
		}
		_, isBlock := jatsBlockTags[cur.Tag]
		if isBlock {
			b.WriteByte(' ')
		}
		for _, child := range cur.Children {
			walk(child)
		}
		if isBlock {
			b.WriteByte(' ')
		}
	}
	for _, child := range node.Children {
		walk(child)
	}
	return scienceCollapseWS(b.String())
}

func isEuropePMCFullTextQuery(query string) bool {
	return epmcFullTextQueryRe.MatchString(strings.TrimSpace(query))
}

func (c *scienceClient) searchEuropePMC(ctx context.Context, req scienceSearchRequest) (map[string]any, error) {
	query, err := scienceCleanQuery(req.Query, "")
	if err != nil {
		return nil, err
	}
	if isEuropePMCFullTextQuery(query) {
		return c.searchEuropePMCFullText(ctx, req)
	}

	limit := scienceSafeLimit(req.Limit, scienceDefaultLimit, scienceMaxLimit)
	q := url.Values{}
	q.Set("query", query)
	q.Set("resultType", "lite")
	q.Set("cursorMark", "*")
	q.Set("pageSize", strconv.Itoa(limit))
	q.Set("format", "json")
	endpoint := strings.TrimRight(c.europePMCBase, "/") + "/search?" + q.Encode()

	status, statusText, hdr, body, err := scienceDoHTTP(ctx, c.client(), c.timeout(), endpoint, map[string]string{
		"Accept":     "application/json",
		"User-Agent": scienceDBUserAgent,
	})
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		u, _ := url.Parse(endpoint)
		host := "www.ebi.ac.uk"
		if u != nil && u.Hostname() != "" {
			host = u.Hostname()
		}
		return nil, scienceHTTPStatusErr(host, status, statusText, hdr)
	}

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("Europe PMC returned invalid JSON: %w", err)
	}

	rawResults, _ := mapObj(payload, "resultList")["result"].([]any)
	results := make([]map[string]any, 0, len(rawResults))
	for _, item := range rawResults {
		r, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id := mapString(r, "id")
		src := mapString(r, "source")
		if id == "" || src == "" {
			continue
		}
		doi := mapString(r, "doi")
		rec := map[string]any{
			"id":                id,
			"source":            src,
			"isOpenAccess":      mapString(r, "isOpenAccess") == "Y",
			"inPmc":             mapString(r, "inPMC") == "Y",
			"hasReferences":     mapString(r, "hasReferences") == "Y",
			"hasTextMinedTerms": mapString(r, "hasTextMinedTerms") == "Y",
			"url":               fmt.Sprintf("https://europepmc.org/article/%s/%s", url.PathEscape(src), url.PathEscape(id)),
		}
		if pmid := mapString(r, "pmid"); pmid != "" {
			rec["pmid"] = pmid
		}
		if pmcid := mapString(r, "pmcid"); pmcid != "" {
			rec["pmcid"] = pmcid
		}
		if doi != "" {
			rec["doi"] = doi
			rec["doiUrl"] = scienceDOIURL(doi)
		}
		if title := mapString(r, "title"); title != "" {
			rec["title"] = title
		}
		if authors := mapString(r, "authorString"); authors != "" {
			rec["authors"] = authors
		}
		if journal := mapString(r, "journalTitle"); journal != "" {
			rec["journal"] = journal
		}
		if yr, ok := mapInt(r, "pubYear"); ok {
			rec["publicationYear"] = yr
		}
		if pt := mapString(r, "pubType"); pt != "" {
			rec["publicationType"] = pt
		}
		if cites, ok := mapInt(r, "citedByCount"); ok {
			rec["citedByCount"] = cites
		}
		results = append(results, rec)
	}

	totalCount := len(results)
	if hits, ok := mapInt(payload, "hitCount"); ok {
		totalCount = hits
	}
	return map[string]any{
		"schema":     scienceDBSchema,
		"source":     "europepmc",
		"query":      query,
		"totalCount": totalCount,
		"returned":   len(results),
		"hasMore":    mapString(payload, "nextCursorMark") != "",
		"results":    results,
		"provenance": map[string]any{
			"docs":      europePMCDocs,
			"endpoints": []string{endpoint},
		},
	}, nil
}

type epmcInputID struct {
	inputID string
	kind    string // "pmcid", "pmid", "unknown"
}

func normalizeEPMCInputID(raw string) (epmcInputID, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return epmcInputID{}, false
	}
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" && u.Host != "" {
		var parts []string
		for _, seg := range strings.Split(u.Path, "/") {
			if seg != "" {
				parts = append(parts, seg)
			}
		}
		var extracted string
		switch {
		case epmcNCBIHostRe.MatchString(u.Hostname()) && len(parts) >= 3 && parts[0] == "pmc" && parts[1] == "articles":
			extracted = parts[2]
		case epmcPMCHostRe.MatchString(u.Hostname()) && len(parts) >= 2 && parts[0] == "articles":
			extracted = parts[1]
		case epmcEPMCHostRe.MatchString(u.Hostname()):
			if len(parts) >= 2 && parts[0] == "articles" {
				extracted = parts[1]
			} else if len(parts) >= 3 && parts[0] == "article" {
				extracted = parts[2]
			}
		}
		if extracted != "" {
			return normalizeEPMCInputID(extracted)
		}
	}

	clean := epmcPMCIDPrefixRe.ReplaceAllString(trimmed, "")
	clean = epmcURLPrefixRe.ReplaceAllString(clean, "")
	if idx := strings.IndexAny(clean, "/?#"); idx >= 0 {
		clean = clean[:idx]
	}
	if epmcPMCIDRe.MatchString(clean) {
		return epmcInputID{inputID: strings.ToUpper(clean), kind: "pmcid"}, true
	}
	if epmcPMIDRe.MatchString(clean) {
		return epmcInputID{inputID: clean, kind: "pmid"}, true
	}
	return epmcInputID{inputID: trimmed, kind: "unknown"}, true
}

func parseEPMCInputIDs(query string, limit int) ([]epmcInputID, error) {
	raw := strings.TrimSpace(epmcFullTextPrefixRe.ReplaceAllString(query, ""))
	options := make(map[string]string)
	for _, m := range epmcOptRe.FindAllStringSubmatch(raw, -1) {
		if len(m) == 3 {
			options[strings.ToLower(m[1])] = m[2]
		}
	}
	rest := scienceCollapseWS(epmcOptRe.ReplaceAllString(raw, " "))

	tokens := make([]string, 0, limit+2)
	if v := options["pmcid"]; v != "" {
		tokens = append(tokens, v)
	}
	if v := options["pmid"]; v != "" {
		tokens = append(tokens, v)
	}
	for _, tok := range epmcSplitRe.Split(rest, -1) {
		if tok != "" {
			tokens = append(tokens, tok)
		}
	}

	seen := make(map[string]struct{}, len(tokens))
	ids := make([]epmcInputID, 0, limit)
	for _, tok := range tokens {
		n, ok := normalizeEPMCInputID(tok)
		if !ok {
			continue
		}
		key := n.kind + ":" + n.inputID
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		ids = append(ids, n)
		if len(ids) >= limit {
			break
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("Europe PMC full-text lookup requires PMCID or PMID input, for example fulltext:PMC5815332.")
	}
	return ids, nil
}

func (c *scienceClient) epmcFetchWithRetry(ctx context.Context, rawURL, accept string) (int, string, []byte, error) {
	timeout := c.epmcRequestTimeout
	if timeout <= 0 {
		timeout = defaultEPMCRequestTimeout
	}
	for attempt := 0; attempt <= 1; attempt++ {
		status, statusText, hdr, body, err := scienceDoHTTP(ctx, c.client(), timeout, rawURL, map[string]string{
			"Accept":     accept,
			"User-Agent": scienceDBUserAgent,
		})
		if err != nil {
			if attempt >= 1 || ctx.Err() != nil {
				return 0, "", nil, err
			}
			wait := min(c.epmcRetryBase<<attempt, c.epmcRetryMax)
			if sleepErr := c.sleep(ctx, wait); sleepErr != nil {
				return 0, "", nil, sleepErr
			}
			continue
		}
		if _, retryable := epmcRetryStatuses[status]; attempt < 1 && retryable {
			wait := min(c.epmcRetryBase<<attempt, c.epmcRetryMax)
			if ra, ok := parseScienceRetryAfter(hdr.Get("Retry-After")); ok {
				wait = min(ra, c.epmcRetryMax)
			}
			if sleepErr := c.sleep(ctx, wait); sleepErr != nil {
				return 0, "", nil, sleepErr
			}
			continue
		}
		return status, statusText, body, nil
	}
	return 0, "", nil, errors.New("Europe PMC request failed before a response was available.")
}

func classifyIMRAD(secType, title string) string {
	if t := strings.ToLower(strings.TrimSpace(secType)); t != "" {
		if mapped, ok := imradByType[t]; ok {
			return mapped
		}
	}
	norm := strings.ToLower(strings.TrimSpace(title))
	norm = epmcNumberingPrefixRe.ReplaceAllString(norm, "")
	for _, rule := range imradByTitle {
		if rule.re.MatchString(norm) {
			return rule.label
		}
	}
	return "other"
}

func parseEuropePMCJATS(rawXML string) map[string]any {
	doc, _ := parseXMLTree(rawXML)
	article := doc.firstChild("article")
	if article == nil {
		if articles := doc.descendantsByTag("article"); len(articles) > 0 {
			article = articles[0]
		}
	}

	var bodyNode *xmlNode
	if bodies := article.descendantsByTag("body"); len(bodies) > 0 {
		bodyNode = bodies[0]
	}

	secNodes := bodyNode.childrenByTag("sec")
	excludedSec := map[string]struct{}{
		"fig":        {},
		"table-wrap": {},
		"ref-list":   {},
	}

	sections := make([]map[string]any, 0, len(secNodes))
	inventory := make([]map[string]any, 0, len(secNodes))
	for i, sec := range secNodes {
		secType := sec.attr("sec-type")
		title := scienceTruncateText(jatsExtractText(sec.firstChild("title"), nil), 240, "...")
		text := jatsExtractText(sec, excludedSec)
		imrad := classifyIMRAD(secType, title)
		charCount := utf8.RuneCountInString(text)

		invEntry := map[string]any{
			"index":     i,
			"imrad":     imrad,
			"charCount": charCount,
		}
		if title != "" {
			invEntry["title"] = title
		}
		inventory = append(inventory, invEntry)

		secEntry := map[string]any{
			"index":     i,
			"imrad":     imrad,
			"charCount": charCount,
		}
		if title != "" {
			secEntry["title"] = title
		}
		if secType != "" {
			secEntry["secType"] = secType
		}
		if snippet := scienceTruncateText(text, 1200, "..."); snippet != "" {
			secEntry["textSnippet"] = snippet
		}
		sections = append(sections, secEntry)
	}

	extractCaptions := func(tag string) []map[string]any {
		nodes := article.descendantsByTag(tag)
		capCount := min(len(nodes), 8)
		out := make([]map[string]any, 0, capCount)
		for _, n := range nodes[:capCount] {
			entry := map[string]any{}
			if id := n.attr("id"); id != "" {
				entry["id"] = id
			}
			if lbl := scienceTruncateText(jatsExtractText(n.firstChild("label"), nil), 80, "..."); lbl != "" {
				entry["label"] = lbl
			}
			if capText := scienceTruncateText(jatsExtractText(n.firstChild("caption"), nil), 600, "..."); capText != "" {
				entry["caption"] = capText
			}
			out = append(out, entry)
		}
		return out
	}

	nRefs := 0
	for _, rl := range article.descendantsByTag("ref-list") {
		nRefs += len(rl.childrenByTag("ref"))
	}

	shownSections := sections
	if len(shownSections) > 10 {
		shownSections = sections[:10]
	}

	out := map[string]any{
		"sectionCount":     len(sections),
		"sectionInventory": inventory,
		"sections":         shownSections,
		"figureCaptions":   extractCaptions("fig"),
		"tableCaptions":    extractCaptions("table-wrap"),
		"nFigures":         len(article.descendantsByTag("fig")),
		"nTables":          len(article.descendantsByTag("table-wrap")),
		"nReferences":      nRefs,
	}
	if titleNodes := article.descendantsByTag("article-title"); len(titleNodes) > 0 {
		if t := scienceTruncateText(jatsExtractText(titleNodes[0], nil), 500, "..."); t != "" {
			out["title"] = t
		}
	}
	if absNodes := article.descendantsByTag("abstract"); len(absNodes) > 0 {
		if a := scienceTruncateText(jatsExtractText(absNodes[0], nil), 2000, "..."); a != "" {
			out["abstract"] = a
		}
	}
	return out
}

func epmcUnavailable(endpoints []string, base map[string]any, status, detail string) ([]string, map[string]any) {
	out := maps.Clone(base)
	out["fullTextAvailable"] = false
	out["fullTextStatus"] = status
	out["detail"] = detail
	return endpoints, out
}

func (c *scienceClient) fetchEPMCArticle(ctx context.Context, input epmcInputID, deadline time.Time) ([]string, map[string]any, error) {
	if input.kind == "unknown" {
		eps, res := epmcUnavailable([]string{}, map[string]any{
			"inputId":     input.inputID,
			"inputIdType": "unknown",
			"found":       false,
		}, "invalid_id", "Unrecognized ID format. Expected a PMID, PMCID, or supported PubMed Central/Europe PMC URL.")
		return eps, res, nil
	}

	baseURL := strings.TrimRight(c.europePMCBase, "/")
	q := url.Values{}
	if input.kind == "pmid" {
		q.Set("query", fmt.Sprintf("EXT_ID:%s AND SRC:MED", input.inputID))
	} else {
		q.Set("query", "PMCID:"+input.inputID)
	}
	q.Set("format", "json")
	q.Set("resultType", "core")
	q.Set("pageSize", "1")
	searchURL := baseURL + "/search?" + q.Encode()

	status, statusText, body, err := c.epmcFetchWithRetry(ctx, searchURL, "application/json")
	if err != nil {
		return nil, nil, err
	}
	if status < 200 || status >= 300 {
		return nil, nil, fmt.Errorf("Europe PMC request failed: %d %s", status, statusText)
	}

	var searchPayload map[string]any
	if err := json.Unmarshal(body, &searchPayload); err != nil {
		return nil, nil, fmt.Errorf("Europe PMC returned invalid JSON: %w", err)
	}

	var hit map[string]any
	if rawList, ok := mapObj(searchPayload, "resultList")["result"].([]any); ok && len(rawList) > 0 {
		hit, _ = rawList[0].(map[string]any)
	}
	pmid := mapString(hit, "pmid")
	if pmid == "" {
		pmid = mapString(hit, "id")
	}
	pmcid := strings.ToUpper(mapString(hit, "pmcid"))

	expectedMatch := pmcid
	if input.kind == "pmid" {
		expectedMatch = pmid
	}
	if expectedMatch != input.inputID {
		eps, res := epmcUnavailable([]string{searchURL}, map[string]any{
			"inputId":     input.inputID,
			"inputIdType": input.kind,
			"found":       false,
		}, "not_found", "ID did not resolve via the Europe PMC search endpoint.")
		return eps, res, nil
	}

	src := mapString(hit, "source")
	id := mapString(hit, "id")
	flagY := func(k string) bool {
		return strings.EqualFold(mapString(hit, k), "Y")
	}
	isOA := flagY("isOpenAccess")
	journal := mapString(hit, "journalTitle")
	if journal == "" {
		journal = mapString(mapObj(mapObj(hit, "journalInfo"), "journal"), "title")
	}
	var articleURL string
	switch {
	case pmcid != "":
		articleURL = "https://europepmc.org/articles/" + url.PathEscape(pmcid)
	case src != "" && id != "":
		articleURL = fmt.Sprintf("https://europepmc.org/article/%s/%s", url.PathEscape(src), url.PathEscape(id))
	}

	result := map[string]any{
		"inputId":      input.inputID,
		"inputIdType":  input.kind,
		"found":        true,
		"isOpenAccess": isOA,
		"inEuropePmc":  flagY("inEPMC"),
		"inPmc":        flagY("inPMC"),
	}
	if id != "" {
		result["id"] = id
	}
	if src != "" {
		result["source"] = src
	}
	if pmid != "" {
		result["pmid"] = pmid
	}
	if pmcid != "" {
		result["pmcid"] = pmcid
	}
	if doi := mapString(hit, "doi"); doi != "" {
		result["doi"] = doi
	}
	if title := mapString(hit, "title"); title != "" {
		result["title"] = title
	}
	if authors := mapString(hit, "authorString"); authors != "" {
		result["authors"] = authors
	}
	if journal != "" {
		result["journal"] = journal
	}
	if yr, ok := mapInt(hit, "pubYear"); ok {
		result["publicationYear"] = yr
	}
	if lic := mapString(hit, "license"); lic != "" {
		result["license"] = lic
	}
	if cites, ok := mapInt(hit, "citedByCount"); ok {
		result["citedByCount"] = cites
	}
	if abs := scienceTruncateText(mapString(hit, "abstractText"), 2000, "..."); abs != "" {
		result["abstract"] = abs
	}
	if articleURL != "" {
		result["url"] = articleURL
	}

	if !isOA {
		eps, res := epmcUnavailable([]string{searchURL}, result, "not_open_access", "isOpenAccess=N: not in the Europe PMC open-access full-text subset.")
		return eps, res, nil
	}
	if pmcid == "" {
		eps, res := epmcUnavailable([]string{searchURL}, result, "no_pmcid", "No PMCID assigned; fullTextXML requires a PMCID.")
		return eps, res, nil
	}
	if !deadline.IsZero() && !c.now().Before(deadline) {
		eps, res := epmcUnavailable([]string{searchURL}, result, "not_processed", "Deadline elapsed before fullTextXML fetch; retry with fewer IDs.")
		return eps, res, nil
	}

	xmlURL := fmt.Sprintf("%s/%s/fullTextXML", baseURL, url.PathEscape(pmcid))
	endpoints := []string{searchURL, xmlURL}
	xmlStatus, xmlStatusText, xmlBytes, err := c.epmcFetchWithRetry(ctx, xmlURL, "application/xml,text/xml,*/*")
	if err != nil {
		return nil, nil, err
	}
	if xmlStatus == http.StatusNotFound {
		eps, res := epmcUnavailable(endpoints, result, "xml_not_available", fmt.Sprintf("fullTextXML returned HTTP 404 for %s.", pmcid))
		return eps, res, nil
	}
	if xmlStatus < 200 || xmlStatus >= 300 {
		return nil, nil, fmt.Errorf("Europe PMC fullTextXML request failed: %d %s", xmlStatus, xmlStatusText)
	}
	xmlText := string(xmlBytes)
	if strings.TrimSpace(xmlText) == "" {
		eps, res := epmcUnavailable(endpoints, result, "xml_not_available", fmt.Sprintf("fullTextXML returned HTTP %d for %s.", xmlStatus, pmcid))
		return eps, res, nil
	}

	parsed := parseEuropePMCJATS(xmlText)
	merged := maps.Clone(result)
	maps.Copy(merged, parsed)
	merged["fullTextAvailable"] = true
	merged["fullTextStatus"] = "retrieved"
	merged["rawXmlBytes"] = len(xmlBytes)
	merged["contentPolicy"] = "Returned section snippets are bounded; raw fullTextXML is not included in tool output."
	if pt := mapString(parsed, "title"); pt != "" {
		merged["title"] = pt
	} else if rt := mapString(result, "title"); rt != "" {
		merged["title"] = rt
	}
	if pa := mapString(parsed, "abstract"); pa != "" {
		merged["abstract"] = pa
	} else if ra := mapString(result, "abstract"); ra != "" {
		merged["abstract"] = ra
	}
	return endpoints, merged, nil
}

func (c *scienceClient) searchEuropePMCFullText(ctx context.Context, req scienceSearchRequest) (map[string]any, error) {
	query, err := scienceCleanQuery(req.Query, "Europe PMC full-text lookup requires a non-empty query.")
	if err != nil {
		return nil, err
	}
	limit := scienceSafeLimit(req.Limit, 2, 5)
	inputs, err := parseEPMCInputIDs(query, limit)
	if err != nil {
		return nil, err
	}

	deadlineBudget := c.epmcDeadline
	if deadlineBudget <= 0 {
		deadlineBudget = defaultEPMCDeadline
	}
	deadline := c.now().Add(deadlineBudget)

	results := make([]map[string]any, 0, len(inputs))
	endpoints := make([]string, 0, len(inputs)*2)
	for _, inp := range inputs {
		eps, res, err := c.fetchEPMCArticle(ctx, inp, deadline)
		if err != nil {
			return nil, err
		}
		endpoints = append(endpoints, eps...)
		results = append(results, res)
	}

	return map[string]any{
		"schema":     scienceDBSchema,
		"source":     "europepmc",
		"query":      query,
		"mode":       "fulltext",
		"totalCount": len(results),
		"returned":   len(results),
		"results":    results,
		"provenance": map[string]any{
			"docs":      europePMCDocs,
			"endpoints": endpoints,
		},
	}, nil
}
