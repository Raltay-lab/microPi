package feynmanext

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/coding/fastxivext"
)

const (
	scienceSearchToolName = "science_search"
	scienceDBSchema       = "feynman.scienceDatabaseSearch.v1"
	scienceDBUserAgent    = "feynman-science-database-search/1.0 (https://github.com/Companion-Inc/feynman)"
	sciencePubMedUA       = "feynman-pubmed-tools/1.0 (https://github.com/Companion-Inc/feynman)"

	scienceDefaultLimit     = 10
	scienceMaxLimit         = 25
	scienceRequestTimeout   = 25 * time.Second
	scienceMaxResponseBytes = 16 << 20 // 16 MiB cap for XML/JSON scholarly responses

	defaultOpenAlexBase        = "https://api.openalex.org"
	defaultSemanticScholarBase = "https://api.semanticscholar.org/graph/v1"
	defaultArxivQueryURL       = "https://export.arxiv.org/api/query"
	defaultNCBIEutilsBase      = "https://eutils.ncbi.nlm.nih.gov/entrez/eutils"
	defaultPMCIDConvURL        = "https://pmc.ncbi.nlm.nih.gov/tools/idconv/api/v1/articles/"
	defaultEuropePMCBase       = "https://www.ebi.ac.uk/europepmc/webservices/rest"
	defaultPreprintAPIBase     = "https://api.biorxiv.org"
	defaultCrossrefBase        = "https://api.crossref.org"

	defaultOpenAlexSemanticGap = 1100 * time.Millisecond
	defaultArxivMinGap         = 3000 * time.Millisecond
	defaultArxivRetryMaxWait   = 10 * time.Second
	defaultArxivRetryJitterMax = 750 * time.Millisecond
	defaultCrossrefPoliteGap   = 400 * time.Millisecond
	defaultCrossrefAnonGap     = 1200 * time.Millisecond
	defaultCrossrefRetryWait   = 1500 * time.Millisecond
	defaultS2RetryBase         = 1000 * time.Millisecond
	defaultS2RetryMax          = 15 * time.Second
	defaultPubMedRetryWait     = 1500 * time.Millisecond
	defaultNCBIAnonGap         = 500 * time.Millisecond
	defaultNCBIKeyGap          = 125 * time.Millisecond
	defaultEPMCRequestTimeout  = 30 * time.Second
	defaultEPMCDeadline        = 40 * time.Second
	defaultEPMCRetryBase       = 2000 * time.Millisecond
	defaultEPMCRetryMax        = 10 * time.Second
)

var (
	kvTokenRe              = regexp.MustCompile(`(?:[^\s"]+|"[^"]*")+`)
	kvAssignRe             = regexp.MustCompile(`^([a-zA-Z_]+)=(.+)$`)
	oaFailRe               = regexp.MustCompile(`^OpenAlex request failed: (?:429|5\d\d)\b`)
	scienceHTTPPrefixRe    = regexp.MustCompile(`(?i)^https?:`)
	scienceDOIPercentHexRe = regexp.MustCompile(`(?i)%[0-9a-f]{2}`)
	scienceDOIQueryRe      = regexp.MustCompile(`(?i)^(?:doi:\s*|https?://(?:dx\.)?doi\.org/)?(10\.\d{4,9}/\S+)$`)
	scienceDOIBareRe       = regexp.MustCompile(`^10\.\d{4,9}/\S+$`)
)

// requestPacer serializes requests (concurrency 1), ensuring each request starts
// at least minGap after the previous request started. Both lock acquisition and
// pacing waits honor context cancellation.
type requestPacer struct {
	sem         chan struct{}
	lastStarted time.Time
	hasStarted  bool
	nowFn       func() time.Time
	sleepFn     func(ctx context.Context, d time.Duration) error
}

func newRequestPacer(nowFn func() time.Time, sleepFn func(context.Context, time.Duration) error) *requestPacer {
	if nowFn == nil {
		nowFn = time.Now
	}
	if sleepFn == nil {
		sleepFn = sleepWithContext
	}
	sem := make(chan struct{}, 1)
	sem <- struct{}{}
	return &requestPacer{
		sem:     sem,
		nowFn:   nowFn,
		sleepFn: sleepFn,
	}
}

func (p *requestPacer) Do(ctx context.Context, minGap time.Duration, fn func(context.Context) error) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.sem:
	}
	defer func() {
		p.sem <- struct{}{}
	}()

	if p.hasStarted && minGap > 0 {
		wait := p.lastStarted.Add(minGap).Sub(p.nowFn())
		if wait > 0 {
			if err := p.sleepFn(ctx, wait); err != nil {
				return err
			}
		}
	}
	p.lastStarted = p.nowFn()
	p.hasStarted = true
	return fn(ctx)
}

// ncbiStartPacer spaces NCBI request starts without serializing in-flight HTTP
// execution, so concurrent calls can overlap on the wire while obeying NCBI's
// per-second rate ceilings. Non-NCBI hosts bypass the gate immediately.
type ncbiStartPacer struct {
	sem         chan struct{}
	lastStarted time.Time
	hasStarted  bool
	anonGap     time.Duration
	keyGap      time.Duration
	hosts       map[string]struct{}
	nowFn       func() time.Time
	sleepFn     func(ctx context.Context, d time.Duration) error
}

func newNCBIStartPacer(anonGap, keyGap time.Duration, hosts map[string]struct{}, nowFn func() time.Time, sleepFn func(context.Context, time.Duration) error) *ncbiStartPacer {
	if nowFn == nil {
		nowFn = time.Now
	}
	if sleepFn == nil {
		sleepFn = sleepWithContext
	}
	if hosts == nil {
		hosts = map[string]struct{}{
			"eutils.ncbi.nlm.nih.gov": {},
			"pmc.ncbi.nlm.nih.gov":    {},
		}
	}
	sem := make(chan struct{}, 1)
	sem <- struct{}{}
	return &ncbiStartPacer{
		sem:     sem,
		anonGap: anonGap,
		keyGap:  keyGap,
		hosts:   hosts,
		nowFn:   nowFn,
		sleepFn: sleepFn,
	}
}

func (p *ncbiStartPacer) minGapForURL(u *url.URL) time.Duration {
	if raw := strings.TrimSpace(os.Getenv("NCBI_MIN_REQUEST_GAP_MS")); raw != "" {
		if ms, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(ms) && !math.IsInf(ms, 0) && ms >= 0 {
			return time.Duration(ms * float64(time.Millisecond))
		}
	}
	if u != nil && u.Query().Has("api_key") {
		return p.keyGap
	}
	return p.anonGap
}

func (p *ncbiStartPacer) Wait(ctx context.Context, u *url.URL) error {
	if u == nil {
		return nil
	}
	if _, ok := p.hosts[strings.ToLower(u.Hostname())]; !ok {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.sem:
	}
	defer func() {
		p.sem <- struct{}{}
	}()

	gap := p.minGapForURL(u)
	if p.hasStarted && gap > 0 {
		wait := p.lastStarted.Add(gap).Sub(p.nowFn())
		if wait > 0 {
			if err := p.sleepFn(ctx, wait); err != nil {
				return err
			}
		}
	}
	p.lastStarted = p.nowFn()
	p.hasStarted = true
	return nil
}

// scienceClient encapsulates HTTP endpoints, pacers, and test seams for science_search.
type scienceClient struct {
	httpClient *http.Client

	openAlexBase        string
	semanticScholarBase string
	arxivQueryURL       string
	ncbiEutilsBase      string
	pmcIDConvURL        string
	europePMCBase       string
	preprintAPIBase     string
	crossrefBase        string

	nowFn     func() time.Time
	sleepFn   func(ctx context.Context, d time.Duration) error
	randFloat func() float64

	requestTimeout     time.Duration
	epmcRequestTimeout time.Duration
	epmcDeadline       time.Duration

	openAlexSemanticGap time.Duration
	openAlexRetryMax    time.Duration
	openAlexJitterMax   time.Duration

	arxivMinGap         time.Duration
	arxivRetryBase      time.Duration
	arxivRetryMax       time.Duration
	arxivRetryJitterMax time.Duration

	crossrefPoliteGap time.Duration
	crossrefAnonGap   time.Duration
	crossrefRetryWait time.Duration
	crossrefRetryMax  time.Duration

	s2RetryBase time.Duration
	s2RetryMax  time.Duration

	pubmedRetryWait time.Duration

	epmcRetryBase time.Duration
	epmcRetryMax  time.Duration

	openAlexSemanticPacer *requestPacer
	arxivPacer            *requestPacer
	crossrefPacer         *requestPacer
	ncbiPacer             *ncbiStartPacer

	fastxivEnabledFn func() bool
	fastxivDataDirFn func() string
}

func defaultScienceClient() *scienceClient {
	nowFn := time.Now
	sleepFn := sleepWithContext
	c := &scienceClient{
		httpClient:          &http.Client{},
		openAlexBase:        defaultOpenAlexBase,
		semanticScholarBase: defaultSemanticScholarBase,
		arxivQueryURL:       defaultArxivQueryURL,
		ncbiEutilsBase:      defaultNCBIEutilsBase,
		pmcIDConvURL:        defaultPMCIDConvURL,
		europePMCBase:       defaultEuropePMCBase,
		preprintAPIBase:     defaultPreprintAPIBase,
		crossrefBase:        defaultCrossrefBase,
		nowFn:               nowFn,
		sleepFn:             sleepFn,
		randFloat:           rand.Float64,
		requestTimeout:      scienceRequestTimeout,
		epmcRequestTimeout:  defaultEPMCRequestTimeout,
		epmcDeadline:        defaultEPMCDeadline,
		openAlexSemanticGap: defaultOpenAlexSemanticGap,
		openAlexRetryMax:    5 * time.Second,
		openAlexJitterMax:   500 * time.Millisecond,
		arxivMinGap:         defaultArxivMinGap,
		arxivRetryBase:      defaultArxivMinGap,
		arxivRetryMax:       defaultArxivRetryMaxWait,
		arxivRetryJitterMax: defaultArxivRetryJitterMax,
		crossrefPoliteGap:   defaultCrossrefPoliteGap,
		crossrefAnonGap:     defaultCrossrefAnonGap,
		crossrefRetryWait:   defaultCrossrefRetryWait,
		crossrefRetryMax:    5 * time.Second,
		s2RetryBase:         defaultS2RetryBase,
		s2RetryMax:          defaultS2RetryMax,
		pubmedRetryWait:     defaultPubMedRetryWait,
		epmcRetryBase:       defaultEPMCRetryBase,
		epmcRetryMax:        defaultEPMCRetryMax,
		fastxivEnabledFn:    fastxivext.IsEnabled,
		fastxivDataDirFn: func() string {
			return fastxivext.LoadSettings().DataDir
		},
	}
	c.openAlexSemanticPacer = newRequestPacer(nowFn, sleepFn)
	c.arxivPacer = newRequestPacer(nowFn, sleepFn)
	c.crossrefPacer = newRequestPacer(nowFn, sleepFn)
	c.ncbiPacer = newNCBIStartPacer(defaultNCBIAnonGap, defaultNCBIKeyGap, nil, nowFn, sleepFn)
	return c
}

func (c *scienceClient) client() *http.Client {
	if c.httpClient != nil {
		return c.httpClient
	}
	return http.DefaultClient
}

func (c *scienceClient) now() time.Time {
	if c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

func (c *scienceClient) sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	if c.sleepFn != nil {
		return c.sleepFn(ctx, d)
	}
	return sleepWithContext(ctx, d)
}

func (c *scienceClient) jitter(maxD time.Duration) time.Duration {
	if maxD <= 0 {
		return 0
	}
	fn := c.randFloat
	if fn == nil {
		fn = rand.Float64
	}
	return time.Duration(fn() * float64(maxD))
}

func (c *scienceClient) timeout() time.Duration {
	if c.requestTimeout > 0 {
		return c.requestTimeout
	}
	return scienceRequestTimeout
}

type scienceRequestError struct {
	Message    string
	Status     int
	RetryAfter *time.Duration
}

func (e *scienceRequestError) Error() string {
	return e.Message
}

type arxivTopicQueryError struct {
	Message string
	Topic   string
}

func (e *arxivTopicQueryError) Error() string {
	return e.Message
}

type arxivUnavailableError struct {
	Message string
	IDs     []string
}

func (e *arxivUnavailableError) Error() string {
	return e.Message
}

func isTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func isIndexUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if isTimeoutErr(err) {
		return true
	}
	var reqErr *scienceRequestError
	if errors.As(err, &reqErr) {
		return reqErr.Status == http.StatusTooManyRequests || reqErr.Status >= 500
	}
	return oaFailRe.MatchString(err.Error())
}

// parseScienceRetryAfter parses numeric seconds (including 0) or an HTTP-date header.
func parseScienceRetryAfter(header string) (time.Duration, bool) {
	h := strings.TrimSpace(header)
	if h == "" {
		return 0, false
	}
	if secs, err := strconv.ParseFloat(h, 64); err == nil && !math.IsNaN(secs) && !math.IsInf(secs, 0) && secs >= 0 {
		return time.Duration(secs * float64(time.Second)), true
	}
	if ts, err := http.ParseTime(h); err == nil {
		d := time.Until(ts)
		if d < 0 {
			return 0, true
		}
		return d, true
	}
	return 0, false
}

// redactEndpointAPIKey replaces any case-insensitive api_key query parameter value with [redacted].
func redactEndpointAPIKey(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return apiKeyParamRe.ReplaceAllString(rawURL, "api_key=[redacted]")
	}
	q := u.Query()
	changed := false
	for k := range q {
		if strings.EqualFold(k, "api_key") {
			q.Set(k, "[redacted]")
			changed = true
		}
	}
	if changed {
		u.RawQuery = q.Encode()
		return u.String()
	}
	if apiKeyParamRe.MatchString(u.RawQuery) {
		u.RawQuery = apiKeyParamRe.ReplaceAllString(u.RawQuery, "api_key=[redacted]")
	}
	return u.String()
}

// redactSecretText scrubs raw, URL-encoded, and double-encoded forms of key from text.
func redactSecretText(text, key string) string {
	if len(key) < 6 || text == "" {
		return text
	}
	out := text
	qEsc := url.QueryEscape(key)
	pEsc := url.PathEscape(key)
	forms := []string{
		key,
		qEsc,
		url.QueryEscape(qEsc),
		pEsc,
		url.PathEscape(pEsc),
	}
	for _, f := range forms {
		if f != "" {
			out = strings.ReplaceAll(out, f, "[redacted]")
		}
	}
	return out
}

func scienceCleanQuery(query, emptyMsg string) (string, error) {
	clean := strings.TrimSpace(query)
	if clean == "" {
		if emptyMsg == "" {
			emptyMsg = "Science database search requires a non-empty query."
		}
		return "", errors.New(emptyMsg)
	}
	return clean, nil
}

func scienceSafeLimit(val *int, fallback, maxVal int) int {
	if fallback <= 0 {
		fallback = scienceDefaultLimit
	}
	if maxVal <= 0 {
		maxVal = scienceMaxLimit
	}
	n := fallback
	if val != nil {
		n = *val
	}
	if n < 1 {
		return 1
	}
	if n > maxVal {
		return maxVal
	}
	return n
}

func scienceDOIURL(doi string) string {
	if strings.TrimSpace(doi) == "" {
		return ""
	}
	return "https://doi.org/" + strings.TrimSpace(doi)
}

// parseScienceDOIQuery extracts a DOI as copied from links and prose:
// percent-encoded in a doi.org URL or ending a sentence.
// Ported from Feynman extensions/research-tools/science-database-utils.ts:parseDoiQuery.
func parseScienceDOIQuery(query string) string {
	trimmed := strings.TrimSpace(query)
	normalized := trimmed
	if scienceHTTPPrefixRe.MatchString(trimmed) {
		if decoded, err := url.PathUnescape(trimmed); err == nil {
			normalized = decoded
		} else {
			normalized = scienceDOIPercentHexRe.ReplaceAllStringFunc(trimmed, func(code string) string {
				b, parseErr := strconv.ParseUint(code[1:], 16, 8)
				if parseErr != nil {
					return code
				}
				return string([]byte{byte(b)})
			})
		}
	}
	m := scienceDOIQueryRe.FindStringSubmatch(normalized)
	if len(m) < 2 {
		return ""
	}
	doi := strings.TrimRight(m[1], ".,;")
	if !scienceDOIBareRe.MatchString(doi) {
		return ""
	}
	return doi
}

func scienceCollapseWS(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func scienceTruncateText(s string, maxRunes int, ellipsis string) string {
	clean := scienceCollapseWS(s)
	if clean == "" || maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(clean) <= maxRunes {
		return clean
	}
	head, _ := truncateRunes(clean, maxRunes)
	return strings.TrimRight(head, " \t\r\n") + ellipsis
}

func scienceParseKeyValueQuery(query string) (map[string]string, string) {
	flags := make(map[string]string)
	var textParts []string
	for _, part := range kvTokenRe.FindAllString(query, -1) {
		if m := kvAssignRe.FindStringSubmatch(part); len(m) == 3 {
			flags[strings.ToLower(m[1])] = strings.Trim(m[2], `"`)
		} else {
			textParts = append(textParts, part)
		}
	}
	text := strings.TrimSpace(strings.Trim(strings.Join(textParts, " "), `"`))
	return flags, text
}

func scienceBoolValue(v string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "yes":
		return true, true
	case "false", "0", "no":
		return false, true
	default:
		return false, false
	}
}

var apiKeyParamRe = regexp.MustCompile(`(?i)api_key=[^&\s"']+`)

type redactedScienceError struct {
	msg   string
	inner error
}

func (e *redactedScienceError) Error() string {
	return e.msg
}

func (e *redactedScienceError) Unwrap() error {
	return e.inner
}

func redactURLErrors(err error) {
	if err == nil {
		return
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range multi.Unwrap() {
			redactURLErrors(child)
		}
		return
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			uerr.URL = redactEndpointAPIKey(uerr.URL)
		}
		redactURLErrors(single.Unwrap())
		return
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		uerr.URL = redactEndpointAPIKey(uerr.URL)
	}
}

func scrubScienceErrorMessage(msg, rawURL string) string {
	out := apiKeyParamRe.ReplaceAllString(msg, "api_key=[redacted]")
	if u, err := url.Parse(rawURL); err == nil {
		for k, vals := range u.Query() {
			if !strings.EqualFold(k, "api_key") {
				continue
			}
			for _, v := range vals {
				out = redactSecretText(out, strings.TrimSpace(v))
			}
		}
	}
	for _, envKey := range []string{"OPENALEX_API_KEY", "NCBI_API_KEY"} {
		if val := strings.TrimSpace(os.Getenv(envKey)); val != "" {
			out = redactSecretText(out, val)
		}
	}
	return out
}

func redactScienceError(err error, rawURL string) error {
	if err == nil {
		return nil
	}
	redactURLErrors(err)
	return &redactedScienceError{
		msg:   scrubScienceErrorMessage(err.Error(), rawURL),
		inner: err,
	}
}

func scienceDoHTTP(ctx context.Context, client *http.Client, timeout time.Duration, rawURL string, headers map[string]string) (int, string, http.Header, []byte, error) {
	reqCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, "", nil, nil, redactScienceError(err, rawURL)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", scienceDBUserAgent)
	}

	resp, err := client.Do(req)
	if err != nil {
		return 0, "", nil, nil, redactScienceError(err, rawURL)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, scienceMaxResponseBytes))
	if err != nil {
		return resp.StatusCode, resp.Status, resp.Header, nil, redactScienceError(err, rawURL)
	}
	statusText := strings.TrimSpace(strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode)))
	return resp.StatusCode, statusText, resp.Header, body, nil
}

// xmlNode is a lightweight document-order XML DOM node used by PubMed and
// Europe PMC JATS parsers to preserve inline markup order without external deps.
// Go's encoding/xml does not expand external entities when Decoder.Entity is nil.
type xmlNode struct {
	Tag      string // local element name (namespace prefix stripped)
	Text     string // non-empty for character-data nodes (Tag == "")
	Attrs    map[string]string
	Children []*xmlNode
}

func parseXMLTree(raw string) (*xmlNode, error) {
	dec := xml.NewDecoder(strings.NewReader(raw))
	dec.Strict = false
	dec.AutoClose = xml.HTMLAutoClose
	root := &xmlNode{Tag: "#document"}
	stack := []*xmlNode{root}

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return root, err
		}
		parent := stack[len(stack)-1]
		switch t := tok.(type) {
		case xml.StartElement:
			attrs := make(map[string]string, len(t.Attr))
			for _, a := range t.Attr {
				attrs[a.Name.Local] = a.Value
			}
			node := &xmlNode{
				Tag:   t.Name.Local,
				Attrs: attrs,
			}
			parent.Children = append(parent.Children, node)
			stack = append(stack, node)
		case xml.EndElement:
			for i := len(stack) - 1; i >= 1; i-- {
				if stack[i].Tag == t.Name.Local {
					stack = stack[:i]
					break
				}
			}
		case xml.CharData:
			if len(t) > 0 {
				parent.Children = append(parent.Children, &xmlNode{Text: string(t)})
			}
		}
	}
	return root, nil
}

func (n *xmlNode) firstChild(tag string) *xmlNode {
	if n == nil {
		return nil
	}
	for _, c := range n.Children {
		if c.Tag == tag {
			return c
		}
	}
	return nil
}

func (n *xmlNode) childrenByTag(tag string) []*xmlNode {
	if n == nil {
		return nil
	}
	var out []*xmlNode
	for _, c := range n.Children {
		if c.Tag == tag {
			out = append(out, c)
		}
	}
	return out
}

func (n *xmlNode) descendantsByTag(tag string) []*xmlNode {
	if n == nil {
		return nil
	}
	var out []*xmlNode
	var walk func(cur *xmlNode)
	walk = func(cur *xmlNode) {
		for _, c := range cur.Children {
			if c.Tag == tag {
				out = append(out, c)
			}
			if c.Tag != "" {
				walk(c)
			}
		}
	}
	walk(n)
	return out
}

func (n *xmlNode) attr(name string) string {
	if n == nil || n.Attrs == nil {
		return ""
	}
	return strings.TrimSpace(n.Attrs[name])
}

// inlineText concatenates all CharData descendants in exact document order
// without injecting extra spaces around inline tags, then collapses whitespace.
func (n *xmlNode) inlineText() string {
	if n == nil {
		return ""
	}
	var b strings.Builder
	var walk func(cur *xmlNode)
	walk = func(cur *xmlNode) {
		if cur.Tag == "" {
			b.WriteString(cur.Text)
			return
		}
		for _, c := range cur.Children {
			walk(c)
		}
	}
	walk(n)
	return scienceCollapseWS(b.String())
}

func scienceHTTPStatusErr(host string, status int, statusText string, hdr http.Header) *scienceRequestError {
	var retryPtr *time.Duration
	if d, ok := parseScienceRetryAfter(hdr.Get("Retry-After")); ok {
		retryPtr = &d
	}
	return &scienceRequestError{
		Message:    fmt.Sprintf("%s request failed: %d %s", host, status, statusText),
		Status:     status,
		RetryAfter: retryPtr,
	}
}
