package websearchext

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// µPi: guards SearXNG search execution, host dedup, URL filtering, HTML excerpting, and search/excerpt TTL caching.
func TestClientExecuteAndCaching(t *testing.T) {
	var searchCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		searchCalls.Add(1)
		if r.URL.Path != "/api/search" || r.URL.Query().Get("q") != "go & rust" || r.URL.Query().Get("format") != "json" {
			t.Errorf("unexpected request %s", r.URL)
		}
		_, _ = io.WriteString(w, `{"results":[
			{"title":"  Alpha  \n  Title ","url":"https://a.example:443/doc#frag","content":"snippet  one"},
			{"title":"Dup","url":"https://a.example/double","content":"dup"},
			{"title":"Beta","url":"https://b.example/page","content":"fallback"},
			{"title":"Local","url":"file:///etc/passwd"},
			{"title":"WeirdPort","url":"https://c.example:8443/secret"}
		]}`)
	}))
	defer srv.Close()

	var pageCalls atomic.Int32
	pages := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		pageCalls.Add(1)
		status := http.StatusOK
		if r.URL.Host == "b.example" {
			status = http.StatusForbidden
		}
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": {"text/html; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader("<SCRIPT>bad</SCRIPT><nav>menu<nav>sub</nav>still-menu</nav><p>useful &amp; readable</p>")),
		}, nil
	})}

	client := NewClient(srv.URL+"/api", srv.Client(), pages)

	// 1) fetch=false hits SearXNG once, no page fetches.
	rawFalse, _ := json.Marshal(map[string]any{"query": "go & rust", "fetch": false})
	out1, err := client.Execute(context.Background(), rawFalse)
	if err != nil {
		t.Fatalf("Execute(fetch=false): %v", err)
	}
	var hits1 []WebHit
	if err := json.Unmarshal([]byte(out1.Content[0].(ai.TextContent).Text), &hits1); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(hits1) != 2 || hits1[0].Title != "Alpha Title" || hits1[0].URL != "https://a.example:443/doc" || hits1[0].Excerpt != "" || hits1[1].Content != "fallback" {
		t.Fatalf("unexpected hits1: %+v", hits1)
	}
	if searchCalls.Load() != 1 || pageCalls.Load() != 0 {
		t.Fatalf("calls after fetch=false: search=%d page=%d", searchCalls.Load(), pageCalls.Load())
	}

	// 2) fetch=true reuses cached SearXNG hits (still 1 search call) and fetches pages.
	rawTrue, _ := json.Marshal(map[string]any{"query": "go & rust", "fetch": true})
	out2, err := client.Execute(context.Background(), rawTrue)
	if err != nil {
		t.Fatalf("Execute(fetch=true): %v", err)
	}
	var hits2 []WebHit
	if err := json.Unmarshal([]byte(out2.Content[0].(ai.TextContent).Text), &hits2); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(hits2) != 2 || hits2[0].Excerpt != "useful & readable" || hits2[1].Excerpt != "" {
		t.Fatalf("unexpected hits2: %+v", hits2)
	}
	if searchCalls.Load() != 1 {
		t.Fatalf("expected search cache hit, got searchCalls=%d", searchCalls.Load())
	}
	callsAfterFirstFetch := pageCalls.Load()

	// 3) Repeated fetch=true reuses cached excerpt for a.example (no extra request for a.example).
	out3, err := client.Execute(context.Background(), rawTrue)
	if err != nil {
		t.Fatalf("Execute(fetch=true repeat): %v", err)
	}
	var hits3 []WebHit
	if err := json.Unmarshal([]byte(out3.Content[0].(ai.TextContent).Text), &hits3); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if hits3[0].Excerpt != "useful & readable" {
		t.Fatalf("expected cached excerpt, got %+v", hits3)
	}
	// Both a.example (positive cache) and b.example (negative cache for 403) hit the cache on repeat.
	if pageCalls.Load() != callsAfterFirstFetch {
		t.Fatalf("expected positive and negative excerpt cache hits: before=%d after=%d", callsAfterFirstFetch, pageCalls.Load())
	}
}

// µPi: guards SSRF IP filtering (private, loopback, link-local, IMDS, CGNAT, NAT64, ULA, IPv4-mapped) and webURL validation.
func TestPublicIPAndWebURL(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "169.254.169.254", "10.0.0.1", "192.168.1.1",
		"::1", "::ffff:192.168.1.1", "fc00::1", "100.64.0.1",
		"64:ff9b::a00:1", "168.63.129.16", "198.18.0.1", "2002::1",
	}
	for _, ip := range blocked {
		if publicIP(netip.MustParseAddr(ip)) {
			t.Errorf("expected %s to be blocked", ip)
		}
	}
	for _, ip := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111"} {
		if !publicIP(netip.MustParseAddr(ip)) {
			t.Errorf("expected %s to be allowed", ip)
		}
	}

	mustValid := []string{"https://example.com/a", "https://example.com:443/a", "http://example.com:80/a"}
	for _, raw := range mustValid {
		u, _ := url.Parse(raw)
		if !webURL(u) {
			t.Errorf("expected %q to be valid", raw)
		}
	}
	mustInvalid := []string{"file:///etc/passwd", "https://user:pass@example.com/", "https://example.com:8443/", "http://example.com:443/"}
	for _, raw := range mustInvalid {
		u, _ := url.Parse(raw)
		if webURL(u) {
			t.Errorf("expected %q to be rejected", raw)
		}
	}
}

// µPi: guards nested skipped HTML tags, whitespace collapsing, and rune-limit early stop.
func TestExtractHTMLTextNestedSkipAndLimit(t *testing.T) {
	htmlDoc := `<head><title>Ignored</title></head><nav>outer<nav>inner</nav>still-outer</nav><svg><g><svg>x</svg></g>y</svg><main>  Hello   <b>world</b>  </main>`
	got := extractHTMLText(strings.NewReader(htmlDoc), 100)
	if got != "Hello world" {
		t.Fatalf("got %q, want %q", got, "Hello world")
	}
	clipped := extractHTMLText(strings.NewReader("<p>abcdefghij</p>"), 5)
	if clipped != "abcde" {
		t.Fatalf("clipped = %q, want %q", clipped, "abcde")
	}
}

// µPi: guards early cancellation and WaitGroup cleanup in enrich once 3 excerpts succeed.
func TestEnrichStopsEarlyAtThreeAndCleansUp(t *testing.T) {
	pages := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Host, "slow") {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/plain"}},
			Body:       io.NopCloser(strings.NewReader("fast excerpt from " + r.URL.Host)),
		}, nil
	})}
	client := NewClient("http://searx.local", nil, pages)
	hits := []WebHit{
		{URL: "https://fast1.example/"},
		{URL: "https://fast2.example/"},
		{URL: "https://fast3.example/"},
		{URL: "https://slow1.example/"},
		{URL: "https://slow2.example/"},
	}
	start := time.Now()
	client.enrich(context.Background(), hits)
	if elapsed := time.Since(start); elapsed > 800*time.Millisecond {
		t.Fatalf("enrich took %v; expected early cancel after 3 fast hits", elapsed)
	}
	enriched := 0
	for _, h := range hits {
		if h.Excerpt != "" {
			enriched++
		}
	}
	if enriched != 3 {
		t.Fatalf("enriched=%d, want 3", enriched)
	}
	if _, ok := client.getCachedExcerpt("https://slow1.example/"); ok {
		t.Fatal("cancelled excerpt fetch should not be negatively cached")
	}
}

// µPi: guards zero-config registration via builtin:websearch extension (active by default with web_search + web_fetch, disabled via MICROPI_WEB_SEARCH=0, SearXNG override when MICROPI_SEARXNG_URL is set).
func TestExtensionOptInRegistration(t *testing.T) {
	t.Run("zero-config active when unconfigured", func(t *testing.T) {
		t.Setenv(EndpointEnvVar, "")
		t.Setenv(DisableEnvVar, "")
		dir := t.TempDir()
		services, err := coding.CreateAgentSessionServices(coding.CreateAgentSessionServicesOptions{
			CWD:      dir,
			AgentDir: dir,
			ResourceLoaderOptions: &coding.DefaultResourceLoaderOptions{
				ExtensionFactories:       []extension.InlineExtension{InlineExtension()},
				AdditionalExtensionPaths: []string{"builtin:" + ExtensionName},
			},
		})
		if err != nil {
			t.Fatalf("CreateAgentSessionServices: %v", err)
		}
		defer services.Close()
		res, err := coding.CreateAgentSessionFromServices(coding.CreateAgentSessionFromServicesOptions{Services: services})
		if err != nil {
			t.Fatalf("CreateAgentSessionFromServices: %v", err)
		}
		defer res.Session.Dispose()
		tools := res.Session.ActiveToolNames()
		if !slices.Contains(tools, ToolName) || !slices.Contains(tools, FetchToolName) {
			t.Fatalf("expected %q and %q active by default (zero-config), got %v", ToolName, FetchToolName, tools)
		}
	})

	t.Run("disabled when MICROPI_WEB_SEARCH=0", func(t *testing.T) {
		t.Setenv(EndpointEnvVar, "")
		t.Setenv(DisableEnvVar, "0")
		dir := t.TempDir()
		services, err := coding.CreateAgentSessionServices(coding.CreateAgentSessionServicesOptions{
			CWD:      dir,
			AgentDir: dir,
			ResourceLoaderOptions: &coding.DefaultResourceLoaderOptions{
				ExtensionFactories:       []extension.InlineExtension{InlineExtension()},
				AdditionalExtensionPaths: []string{"builtin:" + ExtensionName},
			},
		})
		if err != nil {
			t.Fatalf("CreateAgentSessionServices: %v", err)
		}
		defer services.Close()
		res, err := coding.CreateAgentSessionFromServices(coding.CreateAgentSessionFromServicesOptions{Services: services})
		if err != nil {
			t.Fatalf("CreateAgentSessionFromServices: %v", err)
		}
		defer res.Session.Dispose()
		if slices.Contains(res.Session.ActiveToolNames(), ToolName) {
			t.Fatalf("expected %q absent when MICROPI_WEB_SEARCH=0, got %v", ToolName, res.Session.ActiveToolNames())
		}
	})

	t.Run("active when MICROPI_SEARXNG_URL is set", func(t *testing.T) {
		t.Setenv(EndpointEnvVar, "http://127.0.0.1:8080")
		t.Setenv(DisableEnvVar, "")
		dir := t.TempDir()
		services, err := coding.CreateAgentSessionServices(coding.CreateAgentSessionServicesOptions{
			CWD:      dir,
			AgentDir: dir,
			ResourceLoaderOptions: &coding.DefaultResourceLoaderOptions{
				ExtensionFactories:       []extension.InlineExtension{InlineExtension()},
				AdditionalExtensionPaths: []string{"builtin:" + ExtensionName},
			},
		})
		if err != nil {
			t.Fatalf("CreateAgentSessionServices: %v", err)
		}
		defer services.Close()
		res, err := coding.CreateAgentSessionFromServices(coding.CreateAgentSessionFromServicesOptions{Services: services})
		if err != nil {
			t.Fatalf("CreateAgentSessionFromServices: %v", err)
		}
		defer res.Session.Dispose()
		if !slices.Contains(res.Session.ActiveToolNames(), ToolName) {
			t.Fatalf("expected %q active when configured, got %v", ToolName, res.Session.ActiveToolNames())
		}
	})
}

// µPi: guards exported IsPublicWebURL against loopback, private, link-local, local-only hostnames, non-standard ports, and non-HTTP schemes.
func TestIsPublicWebURL(t *testing.T) {
	if IsPublicWebURL(nil) {
		t.Fatal("expected nil URL to be rejected")
	}
	allowed := []string{
		"https://example.com/paper",
		"http://example.com:80/index.html",
		"https://example.com:443/path?x=1",
		"https://1.1.1.1/dns",
		"https://[2606:4700:4700::1111]/",
	}
	for _, raw := range allowed {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if !IsPublicWebURL(u) {
			t.Errorf("expected %q to be allowed", raw)
		}
	}

	rejected := []string{
		"http://127.0.0.1/",
		"http://127.0.0.1:80/secret",
		"http://[::1]/",
		"http://localhost/",
		"https://LOCALHOST./",
		"https://sub.localhost/",
		"http://printer.local/",
		"http://service.internal/",
		"http://router.home.arpa/",
		"http://10.0.0.1/",
		"http://192.168.1.1/",
		"http://172.16.0.1/",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.64.0.1/",
		"http://168.63.129.16/",
		"https://[fc00::1]/",
		"https://[::ffff:192.168.1.1]/",
		"https://example.com:8443/",
		"http://example.com:8080/",
		"https://user:pass@example.com/",
		"file:///etc/passwd",
		"ftp://example.com/file",
	}
	for _, raw := range rejected {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if IsPublicWebURL(u) {
			t.Errorf("expected %q to be rejected", raw)
		}
	}
}

// µPi: guards exported NewPublicHTTPClient timeout scaling, SSRF loopback refusal, and redirect-to-private refusal.
func TestNewPublicHTTPClient(t *testing.T) {
	// Default timeout when <= 0.
	cDefault := NewPublicHTTPClient(0)
	if cDefault.Timeout != 15*time.Second {
		t.Fatalf("default timeout = %v, want 15s", cDefault.Timeout)
	}
	trDefault := cDefault.Transport.(*http.Transport)
	if trDefault.TLSHandshakeTimeout != 5*time.Second || trDefault.ResponseHeaderTimeout != 15*time.Second {
		t.Fatalf("default transport timeouts: tls=%v header=%v, want 5s/15s", trDefault.TLSHandshakeTimeout, trDefault.ResponseHeaderTimeout)
	}

	// Short timeout scales down both TLS and header timeouts.
	cShort := NewPublicHTTPClient(2 * time.Second)
	trShort := cShort.Transport.(*http.Transport)
	if cShort.Timeout != 2*time.Second || trShort.TLSHandshakeTimeout != 2*time.Second || trShort.ResponseHeaderTimeout != 2*time.Second {
		t.Fatalf("short timeouts: client=%v tls=%v header=%v, want 2s/2s/2s", cShort.Timeout, trShort.TLSHandshakeTimeout, trShort.ResponseHeaderTimeout)
	}

	// Long timeout scales ResponseHeaderTimeout to full budget while capping TLS handshake at 5s.
	cLong := NewPublicHTTPClient(25 * time.Second)
	trLong := cLong.Transport.(*http.Transport)
	if cLong.Timeout != 25*time.Second || trLong.TLSHandshakeTimeout != 5*time.Second || trLong.ResponseHeaderTimeout != 25*time.Second {
		t.Fatalf("long timeouts: client=%v tls=%v header=%v, want 25s/5s/25s", cLong.Timeout, trLong.TLSHandshakeTimeout, trLong.ResponseHeaderTimeout)
	}

	// DialContext refuses loopback/private addresses directly (no real external traffic).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "secret")
	}))
	defer srv.Close()

	if _, err := trDefault.DialContext(context.Background(), "tcp", srv.Listener.Addr().String()); err == nil {
		t.Fatalf("expected DialContext to refuse loopback address %s", srv.Listener.Addr().String())
	} else if !strings.Contains(err.Error(), "no reachable public IP") {
		t.Fatalf("unexpected DialContext error: %v", err)
	}

	// CheckRedirect refuses redirects to private/loopback/local/non-HTTP URLs and >5 hops.
	makeReq := func(raw string) *http.Request {
		r, err := http.NewRequestWithContext(context.Background(), http.MethodGet, raw, nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", raw, err)
		}
		return r
	}
	for _, target := range []string{
		"http://127.0.0.1/admin",
		"http://localhost/admin",
		"http://10.0.0.1/internal",
		"http://169.254.169.254/latest/meta-data/",
		"file:///etc/passwd",
	} {
		if err := cDefault.CheckRedirect(makeReq(target), []*http.Request{makeReq("https://example.com/")}); err == nil {
			t.Errorf("expected CheckRedirect to refuse %q", target)
		}
	}
	// CheckRedirect refuses direct HTTPS->HTTP and multi-hop http->https->http downgrades, while allowing HTTP->HTTPS and HTTPS->HTTPS.
	httpStart := makeReq("http://example.com/start")
	httpsMid := makeReq("https://example.com/mid")
	httpDown := makeReq("http://example.com/downgrade")
	if err := cDefault.CheckRedirect(httpDown, []*http.Request{httpsMid}); err == nil {
		t.Error("expected direct HTTPS->HTTP redirect downgrade to be refused")
	}
	if err := cDefault.CheckRedirect(httpDown, []*http.Request{httpStart, httpsMid}); err == nil {
		t.Error("expected multi-hop http->https->http redirect downgrade to be refused")
	}
	if err := cDefault.CheckRedirect(httpsMid, []*http.Request{httpStart}); err != nil {
		t.Errorf("expected HTTP->HTTPS redirect upgrade to succeed, got %v", err)
	}
	if err := cDefault.CheckRedirect(makeReq("https://example.com/hop5"), make([]*http.Request, 5)); err != nil {
		t.Errorf("expected 5th redirect to public URL to succeed, got %v", err)
	}
	if err := cDefault.CheckRedirect(makeReq("https://example.com/hop6"), make([]*http.Request, 6)); err == nil {
		t.Error("expected 6th redirect to be refused")
	}
}

// µPi: guards exported ExtractHTMLText stripping of non-content tags, rune limits, and non-positive limit safety.
func TestExtractHTMLTextExport(t *testing.T) {
	doc := `<html><head><title>Skip</title><style>.x{}</style></head><body><script>evil()</script><article>Research   <b>summary</b></article><footer>foot</footer></body></html>`
	if got := ExtractHTMLText(strings.NewReader(doc), 100); got != "Research summary" {
		t.Fatalf("ExtractHTMLText = %q, want %q", got, "Research summary")
	}
	if got := ExtractHTMLText(strings.NewReader(doc), 8); got != "Research" {
		t.Fatalf("ExtractHTMLText(limit=8) = %q, want %q", got, "Research")
	}
	if got := ExtractHTMLText(strings.NewReader(doc), 0); got != "" {
		t.Fatalf("ExtractHTMLText(limit=0) = %q, want empty", got)
	}
	if got := ExtractHTMLText(strings.NewReader(doc), -5); got != "" {
		t.Fatalf("ExtractHTMLText(limit=-5) = %q, want empty", got)
	}
}

func TestDuckDuckGoHTMLParsingAndWebFetchSnippets(t *testing.T) {
	sampleDDG := `<html><body>
		<div class="result">
			<a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fscience.nasa.gov%2Fmission%2Fvoyager%2F">Voyager Mission</a>
			<a class="result__snippet">Voyager 2 launched August 20, 1977.</a>
		</div>
	</body></html>`
	hits, err := parseDuckDuckGoHTML(strings.NewReader(sampleDDG))
	if err != nil {
		t.Fatalf("parseDuckDuckGoHTML: %v", err)
	}
	if len(hits) != 1 || hits[0].URL != "https://science.nasa.gov/mission/voyager/" || !strings.Contains(hits[0].Content, "August 20, 1977") {
		t.Fatalf("unexpected DDG hits: %+v", hits)
	}

	pages := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/html; charset=utf-8"}},
			Body: io.NopCloser(strings.NewReader(`<html><body>
				<nav>Home About Contact</nav>
				<p>Unrelated boilerplate about cookie policies and legal notices.</p>
				<p>Voyager 2 launched on August 20, 1977 from Cape Canaveral, 16 days before Voyager 1.</p>
				<p>Another unrelated paragraph about newsletter subscriptions.</p>
			</body></html>`)),
		}, nil
	})}
	client := NewClient("", nil, pages)
	rawArgs, _ := json.Marshal(map[string]any{
		"url":       "https://science.nasa.gov/mission/voyager/",
		"query":     "Voyager 2 launch date",
		"max_chars": 400,
	})
	res, err := client.ExecuteFetch(context.Background(), rawArgs)
	if err != nil {
		t.Fatalf("ExecuteFetch: %v", err)
	}
	var payload struct {
		URL     string `json:"url"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].(ai.TextContent).Text), &payload); err != nil {
		t.Fatalf("unmarshal ExecuteFetch: %v", err)
	}
	if !strings.Contains(payload.Content, "August 20, 1977") {
		t.Fatalf("expected relevant passage in web_fetch output, got: %q", payload.Content)
	}
	if strings.Contains(payload.Content, "Home About Contact") {
		t.Fatalf("expected nav boilerplate stripped, got: %q", payload.Content)
	}
}

func TestTrackCSecurityAndParsingRegressions(t *testing.T) {
	t.Run("SSRF newly blocked IP prefixes", func(t *testing.T) {
		for _, ip := range []string{
			"0.0.0.0",
			"0.1.2.3",
			"240.0.0.1",
			"255.255.255.254",
			"192.0.2.1",
			"198.51.100.42",
			"203.0.113.7",
			"2001:db8::1",
		} {
			if publicIP(netip.MustParseAddr(ip)) {
				t.Errorf("expected %s to be blocked by publicIP", ip)
			}
		}
	})

	t.Run("HTTPS to HTTP redirect downgrade blocked", func(t *testing.T) {
		origReq, _ := http.NewRequest(http.MethodGet, "https://example.com/start", nil)
		downReq, _ := http.NewRequest(http.MethodGet, "http://example.com/downgrade", nil)
		if err := defaultPublicPages.CheckRedirect(downReq, []*http.Request{origReq}); err == nil {
			t.Fatal("expected HTTPS->HTTP redirect to be rejected")
		}
		httpsReq, _ := http.NewRequest(http.MethodGet, "https://example.com/next", nil)
		if err := defaultPublicPages.CheckRedirect(httpsReq, []*http.Request{origReq}); err != nil {
			t.Fatalf("expected HTTPS->HTTPS redirect to be allowed, got: %v", err)
		}
		// Multi-hop http -> https -> http downgrade must also be rejected.
		httpStart, _ := http.NewRequest(http.MethodGet, "http://example.com/start", nil)
		if err := defaultPublicPages.CheckRedirect(downReq, []*http.Request{httpStart, origReq}); err == nil {
			t.Fatal("expected http->https->http redirect downgrade to be rejected on defaultPublicPages")
		}
		if err := defaultFetchPublicPages.CheckRedirect(downReq, []*http.Request{httpStart, origReq}); err == nil {
			t.Fatal("expected http->https->http redirect downgrade to be rejected on defaultFetchPublicPages")
		}
	})

	t.Run("separate fetch/search public HTTP transport defaults", func(t *testing.T) {
		c := NewClient("", nil, nil)
		if c.pagesHTTP != defaultPublicPages {
			t.Fatal("expected default pagesHTTP to be defaultPublicPages")
		}
		if c.fetchPublicHTTP() != defaultFetchPublicPages {
			t.Fatal("expected default fetchPublicHTTP to be defaultFetchPublicPages")
		}
		c2 := NewClient("", nil, defaultPublicPages)
		if c2.fetchPublicHTTP() != defaultFetchPublicPages {
			t.Fatal("expected NewClient with defaultPublicPages to still use defaultFetchPublicPages for fetch")
		}
		custom := &http.Client{}
		c3 := NewClient("", nil, custom)
		if c3.fetchPublicHTTP() != custom {
			t.Fatal("expected custom pagesHTTP to be preserved for fetchPublicHTTP")
		}
	})

	t.Run("search API HTTP client refuses redirects", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "https://evil.example/steal", nil)
		orig, _ := http.NewRequest(http.MethodGet, "https://api.search.brave.com/res/v1/web/search", nil)
		if err := defaultSearchAPIHTTP.CheckRedirect(req, []*http.Request{orig}); err != http.ErrUseLastResponse {
			t.Fatalf("expected http.ErrUseLastResponse, got: %v", err)
		}
	})

	t.Run("extractHTMLParagraphs mismatched skip tags, head, br, inline tags", func(t *testing.T) {
		doc := `<html><head><title>Hidden Title</title></head><body>
			<header><nav>Top Menu</header>
			<p><b>Go</b>lang is great<br/>Second line</p>
		</body></html>`
		got, err := extractHTMLParagraphs(strings.NewReader(doc))
		if err != nil {
			t.Fatalf("extractHTMLParagraphs unexpected error: %v", err)
		}
		want := "Golang is great\n\nSecond line"
		if got != want {
			t.Fatalf("extractHTMLParagraphs = %q, want %q", got, want)
		}
	})

	t.Run("HTML5 omitted </head> tag handled by both extractors", func(t *testing.T) {
		doc := `<!doctype html><html><head><title>Hidden</title><meta charset="utf-8"><body><p>Visible paragraph</p><p>Second paragraph</p></body></html>`
		gotParas, err := extractHTMLParagraphs(strings.NewReader(doc))
		if err != nil {
			t.Fatalf("extractHTMLParagraphs unexpected error: %v", err)
		}
		if gotParas != "Visible paragraph\n\nSecond paragraph" {
			t.Fatalf("extractHTMLParagraphs = %q, want %q", gotParas, "Visible paragraph\n\nSecond paragraph")
		}
		gotText := extractHTMLText(strings.NewReader(doc), 200)
		if gotText != "Visible paragraph Second paragraph" {
			t.Fatalf("extractHTMLText = %q, want %q", gotText, "Visible paragraph Second paragraph")
		}
	})

	t.Run("mid-stream HTML read error propagated by ExecuteFetch", func(t *testing.T) {
		readErr := errors.New("simulated connection reset")
		pages := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			pr, pw := io.Pipe()
			go func() {
				_, _ = pw.Write([]byte("<html><body><p>Partial content"))
				_ = pw.CloseWithError(readErr)
			}()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/html; charset=utf-8"}},
				Body:       pr,
			}, nil
		})}
		c := NewClient("", nil, pages)
		rawArgs, _ := json.Marshal(map[string]any{"url": "https://example.com/stream"})
		_, err := c.ExecuteFetch(context.Background(), rawArgs)
		if err == nil || !errors.Is(err, readErr) {
			t.Fatalf("expected ExecuteFetch to propagate mid-stream read error %v, got: %v", readErr, err)
		}
	})

	t.Run("extractHTMLText block spacing and appendCollapsed boundary", func(t *testing.T) {
		got := extractHTMLText(strings.NewReader("<p>Hello</p><p>World</p>"), 100)
		if got != "Hello World" {
			t.Fatalf("extractHTMLText block spacing = %q, want %q", got, "Hello World")
		}
		// "Hello" is 5 runes; limit=6 leaves room for only 1 more rune, so space+next-word cannot fit.
		// Must stop at "Hello" rather than gluing "W" from the next text node into "HelloW".
		clipped := extractHTMLText(strings.NewReader("<p>Hello</p><p>World</p>"), 6)
		if clipped != "Hello" {
			t.Fatalf("extractHTMLText boundary = %q, want %q", clipped, "Hello")
		}
	})

	t.Run("extractRelevantPassages clipped single paragraph and newlines", func(t *testing.T) {
		longPara := "Voyager " + strings.Repeat("a", 500)
		out, truncated := extractRelevantPassages(longPara, "Voyager", 50)
		if !truncated {
			t.Fatal("expected truncated=true when single paragraph is clipped")
		}
		if len([]rune(out)) != 50 {
			t.Fatalf("expected 50 runes, got %d (%q)", len([]rune(out)), out)
		}

		// CRLF normalization + single-\n fallback.
		crlfText := "Noise line one\r\nVoyager 2 launched in 1977\r\nNoise line three"
		out2, trunc2 := extractRelevantPassages(crlfText, "Voyager 2", 40)
		if !trunc2 || out2 != "Voyager 2 launched in 1977" {
			t.Fatalf("CRLF single-newline fallback = (%q, %v), want (%q, true)", out2, trunc2, "Voyager 2 launched in 1977")
		}

		// Exact separator budget: 10 + 2 + 10 == 22 should fit both without truncation.
		twoParas := "alpha12345\n\nalpha67890"
		out3, trunc3 := extractRelevantPassages(twoParas, "alpha", 22)
		if trunc3 || out3 != twoParas {
			t.Fatalf("exact separator budget = (%q, %v), want (%q, false)", out3, trunc3, twoParas)
		}
	})

	t.Run("clampFetchMaxCharsU32", func(t *testing.T) {
		if got := clampFetchMaxCharsU32(0, 6000, 400, 24000); got != 6000 {
			t.Fatalf("got %d, want 6000", got)
		}
		if got := clampFetchMaxCharsU32(100, 6000, 400, 24000); got != 400 {
			t.Fatalf("got %d, want 400", got)
		}
		if got := clampFetchMaxCharsU32(50000, 6000, 400, 24000); got != 24000 {
			t.Fatalf("got %d, want 24000", got)
		}
		if got := clampFetchMaxCharsU32(1200, 6000, 400, 24000); got != 1200 {
			t.Fatalf("got %d, want 1200", got)
		}
	})

	t.Run("Wikipedia fallback preserves multiple hits on same host", func(t *testing.T) {
		t.Setenv("BRAVE_API_KEY", "")
		t.Setenv("TAVILY_API_KEY", "")
		t.Setenv("PERPLEXITY_API_KEY", "")
		pages := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "html.duckduckgo.com" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/html"}},
					Body:       io.NopCloser(strings.NewReader("<html><body>no results</body></html>")),
				}, nil
			}
			if r.URL.Host == "en.wikipedia.org" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"query":{"search":[
						{"title":"Go (programming language)","snippet":"Go is a language"},
						{"title":"Go (game)","snippet":"Board game"},
						{"title":"Go (game)","snippet":"Duplicate should dedup"},
						{"title":"Goroutine","snippet":"Lightweight thread"},
						{"title":"Gopher","snippet":"Mascot"}
					]}}`)),
				}, nil
			}
			t.Fatalf("unexpected host: %s", r.URL.Host)
			return nil, nil
		})}
		c := NewClient("", nil, pages)
		hits, err := c.searchAuto(context.Background(), "go language")
		if err != nil {
			t.Fatalf("searchAuto: %v", err)
		}
		if len(hits) != 4 {
			t.Fatalf("expected 4 unique Wikipedia hits, got %d: %+v", len(hits), hits)
		}
	})

	t.Run("searchAuto propagates wiki error when DDG returns 0 hits and does not cache empty", func(t *testing.T) {
		t.Setenv("BRAVE_API_KEY", "")
		t.Setenv("TAVILY_API_KEY", "")
		t.Setenv("PERPLEXITY_API_KEY", "")
		var calls atomic.Int32
		pages := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			if r.URL.Host == "html.duckduckgo.com" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/html"}},
					Body:       io.NopCloser(strings.NewReader("<html><body></body></html>")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		})}
		c := NewClient("", nil, pages)
		if _, err := c.searchAuto(context.Background(), "nothing"); err == nil {
			t.Fatal("expected error when DDG returns 0 hits and Wikipedia fails")
		}
		// Empty results (both DDG and Wikipedia returning 0 hits) must not be cached.
		pagesEmpty := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			if r.URL.Host == "html.duckduckgo.com" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/html"}},
					Body:       io.NopCloser(strings.NewReader("<html><body></body></html>")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"query":{"search":[]}}`)),
			}, nil
		})}
		c2 := NewClient("", nil, pagesEmpty)
		calls.Store(0)
		hits, err := c2.searchAuto(context.Background(), "empty-query")
		if err != nil || len(hits) != 0 {
			t.Fatalf("first empty call: hits=%v err=%v", hits, err)
		}
		firstCalls := calls.Load()
		_, _ = c2.searchAuto(context.Background(), "empty-query")
		if calls.Load() == firstCalls {
			t.Fatal("expected empty search results not to be cached")
		}
	})

	t.Run("clipRunes guards non-positive maxRunes", func(t *testing.T) {
		if got := clipRunes("hello", -1); got != "" {
			t.Fatalf("clipRunes(-1) = %q, want empty", got)
		}
		if got := clipRunes("hello", 0); got != "" {
			t.Fatalf("clipRunes(0) = %q, want empty", got)
		}
		if got := clipRunes("", 5); got != "" {
			t.Fatalf("clipRunes('') = %q, want empty", got)
		}
	})
}

// µPi: guards ExecuteFetch structured blocked_antibot detection, 60s negative cache for
// non-cancelled failures, expiry retry, skipping cancelled requests, and non-caching of 200 OK.
func TestExecuteFetchAntiBotAndNegativeCache60s(t *testing.T) {
	var (
		antibotHits      atomic.Int32
		challenge200Hits atomic.Int32
		articleHits      atomic.Int32
		err403Hits       atomic.Int32
		okHits           atomic.Int32
		cancelHits       atomic.Int32
	)
	longArticleMentioningCaptcha := "<html><body><article>" +
		strings.Repeat("Academic overview of reCAPTCHA usability and web bot research findings. ", 35) +
		"</article></body></html>"

	pages := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/antibot":
			antibotHits.Add(1)
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header: http.Header{
					"Content-Type": {"text/html"},
					"Cf-Mitigated": {"challenge"},
				},
				Body: io.NopCloser(strings.NewReader("<html><title>Just a moment...</title></html>")),
			}, nil
		case "/challenge-200":
			challenge200Hits.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/html"}},
				Body:       io.NopCloser(strings.NewReader(`<html><body><div class="g-recaptcha"></div><p>Verify you are human</p></body></html>`)),
			}, nil
		case "/article-about-captcha":
			articleHits.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/html"}},
				Body:       io.NopCloser(strings.NewReader(longArticleMentioningCaptcha)),
			}, nil
		case "/forbidden":
			err403Hits.Add(1)
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"Content-Type": {"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("forbidden")),
			}, nil
		case "/ok":
			okHits.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("hello research")),
			}, nil
		case "/cancel":
			cancelHits.Add(1)
			<-r.Context().Done()
			return nil, r.Context().Err()
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": {"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("not found")),
			}, nil
		}
	})}

	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	client := NewClient("", nil, pages)
	client.now = func() time.Time { return now }

	callFetch := func(ctx context.Context, target string) (extension.AgentToolResult, error) {
		raw, _ := json.Marshal(map[string]any{"url": target})
		return client.ExecuteFetch(ctx, raw)
	}
	decodePayload := func(res extension.AgentToolResult) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal([]byte(res.Content[0].(ai.TextContent).Text), &out); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		return out
	}

	// 1) Cloudflare 403 challenge returns structured blocked_antibot JSON and caches for 60s.
	res1, err := callFetch(context.Background(), "https://example.com/antibot")
	if err != nil {
		t.Fatalf("first antibot call: %v", err)
	}
	obj1 := decodePayload(res1)
	if obj1["status"] != "blocked_antibot" || int(obj1["http_status"].(float64)) != http.StatusForbidden {
		t.Fatalf("first antibot payload = %+v, want blocked_antibot 403", obj1)
	}
	if msg, _ := obj1["message"].(string); !strings.Contains(msg, "Do NOT attempt to bypass") {
		t.Fatalf("antibot message missing honest stop guidance: %q", msg)
	}
	res2, err := callFetch(context.Background(), "https://example.com/antibot")
	if err != nil {
		t.Fatalf("second antibot call: %v", err)
	}
	if obj2 := decodePayload(res2); obj2["status"] != "blocked_antibot" {
		t.Fatalf("cached antibot payload = %+v, want blocked_antibot", obj2)
	}
	if got := antibotHits.Load(); got != 1 {
		t.Fatalf("antibot remote hits = %d, want 1 (cached on repeat)", got)
	}

	// 2) Short 200 HTML challenge is classified as blocked_antibot and cached; long article mentioning reCAPTCHA is NOT misclassified.
	chRes, err := callFetch(context.Background(), "https://example.com/challenge-200")
	if err != nil {
		t.Fatalf("challenge-200: %v", err)
	}
	if obj := decodePayload(chRes); obj["status"] != "blocked_antibot" {
		t.Fatalf("challenge-200 payload = %+v, want blocked_antibot", obj)
	}
	if _, err := callFetch(context.Background(), "https://example.com/challenge-200"); err != nil {
		t.Fatalf("challenge-200 cached repeat: %v", err)
	}
	if got := challenge200Hits.Load(); got != 1 {
		t.Fatalf("challenge-200 remote hits = %d, want 1", got)
	}

	artRes, err := callFetch(context.Background(), "https://example.com/article-about-captcha")
	if err != nil {
		t.Fatalf("article-about-captcha: %v", err)
	}
	artObj := decodePayload(artRes)
	if artObj["status"] == "blocked_antibot" || !strings.Contains(artObj["content"].(string), "reCAPTCHA") {
		t.Fatalf("long article mentioning CAPTCHA misclassified: %+v", artObj)
	}

	// 3) Plain HTTP 403 error caches for 60s and retries after TTL expiry.
	if _, err := callFetch(context.Background(), "https://example.com/forbidden"); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("first 403 err = %v, want HTTP 403", err)
	}
	if _, err := callFetch(context.Background(), "https://example.com/forbidden"); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("second 403 err = %v, want cached HTTP 403", err)
	}
	if got := err403Hits.Load(); got != 1 {
		t.Fatalf("403 remote hits within TTL = %d, want 1", got)
	}
	now = now.Add(61 * time.Second)
	if _, err := callFetch(context.Background(), "https://example.com/forbidden"); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("post-expiry 403 err = %v, want HTTP 403", err)
	}
	if got := err403Hits.Load(); got != 2 {
		t.Fatalf("403 remote hits after TTL = %d, want 2", got)
	}

	// 4) Cancelled request (ctx.Err() != nil) must NOT be negatively cached.
	cctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()
	if _, err := callFetch(cctx, "https://example.com/cancel"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, cached := client.getCachedFetchNeg("https://example.com/cancel"); cached {
		t.Fatal("cancelled web_fetch request must not be negatively cached")
	}

	// 5) Plain 200 OK is never stored in the negative cache.
	if _, err := callFetch(context.Background(), "https://example.com/ok"); err != nil {
		t.Fatalf("first ok call: %v", err)
	}
	if _, err := callFetch(context.Background(), "https://example.com/ok"); err != nil {
		t.Fatalf("second ok call: %v", err)
	}
	if got := okHits.Load(); got != 2 {
		t.Fatalf("200 OK remote hits = %d, want 2", got)
	}
}

// µPi: guards DisableReason and IsDisabled across default, MICROPI_WEB_SEARCH env values,
// settings.json webSearch.enabled=false, and env override precedence.
func TestDisableReasonEnvAndSettings(t *testing.T) {
	agentDir := t.TempDir()
	t.Setenv("MICROPI_CODING_AGENT_DIR", agentDir)
	t.Setenv(DisableEnvVar, "")

	if got := DisableReason(); got != "" || IsDisabled() {
		t.Fatalf("default: DisableReason()=%q IsDisabled()=%v, want \"\" / false", got, IsDisabled())
	}

	t.Setenv(DisableEnvVar, "0")
	if got := DisableReason(); got != "MICROPI_WEB_SEARCH=0" || !IsDisabled() {
		t.Fatalf("env=0: DisableReason()=%q IsDisabled()=%v, want \"MICROPI_WEB_SEARCH=0\" / true", got, IsDisabled())
	}

	t.Setenv(DisableEnvVar, "")
	settingsPath := filepath.Join(agentDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"webSearch":{"enabled":false}}`), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
	if got := DisableReason(); got != "settings.json: webSearch.enabled=false" || !IsDisabled() {
		t.Fatalf("settings.json disabled: DisableReason()=%q IsDisabled()=%v, want \"settings.json: webSearch.enabled=false\" / true", got, IsDisabled())
	}

	t.Setenv(DisableEnvVar, "1")
	if got := DisableReason(); got != "" || IsDisabled() {
		t.Fatalf("env=1 override: DisableReason()=%q IsDisabled()=%v, want \"\" / false", got, IsDisabled())
	}
}
