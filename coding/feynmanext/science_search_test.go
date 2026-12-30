package feynmanext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/coding/fastxivext"
)

func newTestScienceClient(baseURL string) *scienceClient {
	zeroSleep := func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	nowFn := func() time.Time { return time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC) }
	c := defaultScienceClient()
	c.httpClient = &http.Client{}
	c.openAlexBase = baseURL + "/openalex"
	c.semanticScholarBase = baseURL + "/s2"
	c.arxivQueryURL = baseURL + "/arxiv/query"
	c.ncbiEutilsBase = baseURL + "/ncbi"
	c.pmcIDConvURL = baseURL + "/idconv/"
	c.europePMCBase = baseURL + "/epmc"
	c.preprintAPIBase = baseURL + "/preprints"
	c.crossrefBase = baseURL + "/crossref"
	c.nowFn = nowFn
	c.sleepFn = zeroSleep
	c.randFloat = func() float64 { return 0 }
	c.openAlexSemanticGap = 0
	c.arxivMinGap = 0
	c.arxivRetryBase = 0
	c.arxivRetryJitterMax = 0
	c.crossrefPoliteGap = 0
	c.crossrefAnonGap = 0
	c.crossrefRetryWait = 0
	c.s2RetryBase = 0
	c.pubmedRetryWait = 0
	c.epmcRetryBase = 0
	c.openAlexSemanticPacer = newRequestPacer(nowFn, zeroSleep)
	c.arxivPacer = newRequestPacer(nowFn, zeroSleep)
	c.crossrefPacer = newRequestPacer(nowFn, zeroSleep)
	c.ncbiPacer = newNCBIStartPacer(0, 0, map[string]struct{}{}, nowFn, zeroSleep)
	c.fastxivEnabledFn = func() bool { return false }
	c.fastxivDataDirFn = func() string { return "" }
	return c
}

func clearScienceEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"OPENALEX_API_KEY",
		"SEMANTIC_SCHOLAR_API_KEY",
		"S2_API_KEY",
		"NCBI_API_KEY",
		"NCBI_EMAIL",
		"NCBI_MIN_REQUEST_GAP_MS",
		"CROSSREF_MAILTO",
	} {
		t.Setenv(k, "")
	}
}

func TestSciencePacersSerializationStartGapAndCancellation(t *testing.T) {
	clearScienceEnv(t)

	// 1. requestPacer must serialize (maxRunning == 1) and enforce gap + context cancellation.
	var mu sync.Mutex
	var slept []time.Duration
	fakeNow := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	p := newRequestPacer(
		func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return fakeNow
		},
		func(ctx context.Context, d time.Duration) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			mu.Lock()
			slept = append(slept, d)
			fakeNow = fakeNow.Add(d)
			mu.Unlock()
			return nil
		},
	)

	var running atomic.Int32
	var maxRunning atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := p.Do(context.Background(), 50*time.Millisecond, func(_ context.Context) error {
				cur := running.Add(1)
				for {
					prev := maxRunning.Load()
					if cur <= prev || maxRunning.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(2 * time.Millisecond)
				running.Add(-1)
				return nil
			})
			if err != nil {
				t.Errorf("requestPacer.Do unexpected err: %v", err)
			}
		}()
	}
	wg.Wait()
	if maxRunning.Load() != 1 {
		t.Fatalf("expected requestPacer maxRunning=1, got %d", maxRunning.Load())
	}
	if len(slept) != 3 {
		t.Fatalf("expected 3 pacing waits for 4 calls, got %d (%v)", len(slept), slept)
	}
	for i, d := range slept {
		if d != 50*time.Millisecond {
			t.Fatalf("wait %d = %v, want 50ms", i, d)
		}
	}

	// Context cancellation before wait returns ctx.Err() without blocking.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Do(canceledCtx, time.Second, func(_ context.Context) error {
		t.Error("fn should not run on canceled context")
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// 2. ncbiStartPacer: host gating, api_key-in-URL gap selection, env override, and overlapping in-flight execution.
	var ncbiSlept []time.Duration
	ncbiNow := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	np := newNCBIStartPacer(
		500*time.Millisecond,
		125*time.Millisecond,
		map[string]struct{}{
			"eutils.ncbi.nlm.nih.gov": {},
			"pmc.ncbi.nlm.nih.gov":    {},
		},
		func() time.Time { return ncbiNow },
		func(_ context.Context, d time.Duration) error {
			ncbiSlept = append(ncbiSlept, d)
			ncbiNow = ncbiNow.Add(d)
			return nil
		},
	)

	nonNCBI, _ := url.Parse("https://www.ebi.ac.uk/europepmc/webservices/rest/search")
	eutilsAnon, _ := url.Parse("https://eutils.ncbi.nlm.nih.gov/entrez/eutils/esearch.fcgi?db=pubmed")
	eutilsKeyed, _ := url.Parse("https://eutils.ncbi.nlm.nih.gov/entrez/eutils/esummary.fcgi?api_key=secret")
	idconvNoKey, _ := url.Parse("https://pmc.ncbi.nlm.nih.gov/tools/idconv/api/v1/articles/?ids=123")

	// Non-NCBI host bypasses completely.
	if err := np.Wait(context.Background(), nonNCBI); err != nil {
		t.Fatalf("non-NCBI wait: %v", err)
	}
	if len(ncbiSlept) != 0 {
		t.Fatalf("expected 0 waits for non-NCBI host, got %v", ncbiSlept)
	}
	// First NCBI call sets lastStarted without sleeping.
	if err := np.Wait(context.Background(), eutilsAnon); err != nil {
		t.Fatalf("first NCBI wait: %v", err)
	}
	// Keyed call waits 125ms.
	if err := np.Wait(context.Background(), eutilsKeyed); err != nil {
		t.Fatalf("keyed NCBI wait: %v", err)
	}
	// PMC ID converter (no api_key) waits 500ms even if NCBI_API_KEY were set in env.
	t.Setenv("NCBI_API_KEY", "env-key-ignored-for-idconv")
	if err := np.Wait(context.Background(), idconvNoKey); err != nil {
		t.Fatalf("idconv NCBI wait: %v", err)
	}
	// NCBI_MIN_REQUEST_GAP_MS overrides both anonymous and keyed gaps.
	t.Setenv("NCBI_MIN_REQUEST_GAP_MS", "25")
	if err := np.Wait(context.Background(), eutilsKeyed); err != nil {
		t.Fatalf("override NCBI wait: %v", err)
	}

	wantWaits := []time.Duration{125 * time.Millisecond, 500 * time.Millisecond, 25 * time.Millisecond}
	if !slices.Equal(ncbiSlept, wantWaits) {
		t.Fatalf("ncbi waits = %v, want %v", ncbiSlept, wantWaits)
	}
}

func TestScienceOpenAlexModesAbstractsAndKeyRedaction(t *testing.T) {
	clearScienceEnv(t)
	secretKey := "oa_super_secret_key_987654"
	t.Setenv("OPENALEX_API_KEY", secretKey)

	var receivedSemantic int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/openalex/works" && r.URL.Query().Get("search.semantic") != "":
			atomic.AddInt32(&receivedSemantic, 1)
			_, _ = io.WriteString(w, `{
				"meta": {"count": 2},
				"results": [
					{
						"id": "https://openalex.org/W100",
						"title": "Open Abstract Work",
						"publication_year": 2025,
						"cited_by_count": 42,
						"primary_location": {"license": "https://creativecommons.org/licenses/cc-by/4.0/", "source": {"id": "https://openalex.org/S1", "display_name": "Nature"}},
						"open_access": {"is_oa": true, "oa_status": "gold"},
						"abstract_inverted_index": {"world": [1], "Hello": [0], "again": [2]}
					},
					{
						"id": "https://openalex.org/W101",
						"title": "Closed License Work",
						"publication_year": 2024,
						"cited_by_count": 10,
						"primary_location": {"license": "publisher-specific-oa"},
						"open_access": {"is_oa": false, "oa_status": "closed"},
						"abstract_inverted_index": {"secret": [0], "text": [1]}
					}
				]
			}`)
		case r.URL.Path == "/openalex/works" && strings.HasPrefix(r.URL.Query().Get("filter"), "doi:10.1000/dup"):
			_, _ = io.WriteString(w, `{
				"meta": {"count": 2},
				"results": [
					{"id": "https://openalex.org/W201", "title": "Low Cite", "cited_by_count": 5, "is_retracted": true},
					{"id": "https://openalex.org/W202", "title": "High Cite", "cited_by_count": 500, "abstract_inverted_index": {"Canonical": [0], "claimant": [1]}}
				]
			}`)
		case r.URL.Path == "/openalex/works/W202":
			_, _ = io.WriteString(w, `{
				"id": "https://openalex.org/W202",
				"title": "Exact Work",
				"cited_by_count": 500,
				"primary_location": {"license": "proprietary"},
				"abstract_inverted_index": {"Unconditional": [0], "abstract": [1]},
				"referenced_works": ["https://openalex.org/W301", "https://openalex.org/W302"]
			}`)
		case r.URL.Path == "/openalex/works" && strings.HasPrefix(r.URL.Query().Get("filter"), "openalex:W301|W302"):
			// Return reversed order to verify order preservation + not_hydrated tracking.
			_, _ = io.WriteString(w, `{
				"meta": {"count": 1},
				"results": [
					{"id": "https://openalex.org/W302", "title": "Second Ref", "cited_by_count": 9}
				]
			}`)
		case r.URL.Path == "/openalex/works/W99999":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprintf(w, `{"error":"boom for api_key=%s and encoded=%s"}`, secretKey, url.QueryEscape(secretKey))
		case r.URL.Path == "/openalex/authors/A123":
			_, _ = io.WriteString(w, `{"id":"https://openalex.org/A123","display_name":"Jennifer Doudna","works_count":200,"cited_by_count":50000}`)
		case r.URL.Path == "/openalex/works" && r.URL.Query().Get("filter") == "author.id:A123":
			_, _ = io.WriteString(w, `{"meta":{"count":1},"results":[{"id":"https://openalex.org/W777","title":"CRISPR","cited_by_count":9000}]}`)
		case r.URL.Path == "/openalex/sources/0028-0836":
			_, _ = io.WriteString(w, `{"id":"https://openalex.org/S137773608","display_name":"Nature","issn_l":"0028-0836","is_oa":false}`)
		case r.URL.Path == "/openalex/rate-limit":
			_, _ = io.WriteString(w, `{"rate_limit":{"daily_remaining":9999}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"not found"}`)
		}
	}))
	defer srv.Close()

	c := newTestScienceClient(srv.URL)

	// Semantic search with abstracts=true: open-license work gets reconstructed abstract; closed-license gets abstractPolicy.
	res, err := c.search(context.Background(), scienceSearchRequest{
		Source: "openalex",
		Query:  "semantic: test-time compute abstracts=true",
	})
	if err != nil {
		t.Fatalf("openalex semantic search: %v", err)
	}
	if atomic.LoadInt32(&receivedSemantic) != 1 {
		t.Fatalf("expected 1 semantic call, got %d", receivedSemantic)
	}
	if res["mode"] != "work-semantic-search" || res["sort"] != "semantic" {
		t.Fatalf("unexpected mode/sort: %v / %v", res["mode"], res["sort"])
	}
	rows := res["results"].([]map[string]any)
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(rows))
	}
	if rows[0]["abstract"] != "Hello world again" {
		t.Fatalf("reconstructed open abstract = %q, want %q", rows[0]["abstract"], "Hello world again")
	}
	if _, hasAbs := rows[1]["abstract"]; hasAbs {
		t.Fatalf("expected closed-license abstract to be omitted in search, got %v", rows[1]["abstract"])
	}
	if !strings.Contains(mapString(rows[1], "abstractPolicy"), "open license") {
		t.Fatalf("expected abstractPolicy note, got %v", rows[1]["abstractPolicy"])
	}
	// Verify API key is redacted in provenance endpoints.
	endpoints := res["provenance"].(map[string]any)["endpoints"].([]string)
	if len(endpoints) != 1 || strings.Contains(endpoints[0], secretKey) || !strings.Contains(endpoints[0], "redacted") {
		t.Fatalf("expected redacted api_key in endpoint, got %v", endpoints)
	}

	// Exact openalex_get_work reconstructs abstract unconditionally even on proprietary license.
	exactWork, err := c.search(context.Background(), scienceSearchRequest{
		Source: "openalex",
		Query:  "openalex_get_work:W202",
	})
	if err != nil {
		t.Fatalf("openalex_get_work: %v", err)
	}
	if exactWork["abstract"] != "Unconditional abstract" {
		t.Fatalf("openalex_get_work abstract = %v, want Unconditional abstract", exactWork["abstract"])
	}

	// DOI multi-claimant resolution selects highest-cited claimant.
	doiRes, err := c.search(context.Background(), scienceSearchRequest{
		Source: "openalex",
		Query:  "doi:10.1000/dup",
	})
	if err != nil {
		t.Fatalf("openalex doi resolution: %v", err)
	}
	if doiRes["workId"] != "W202" {
		t.Fatalf("expected highest-cited claimant W202, got %v", doiRes["workId"])
	}
	if !strings.Contains(mapString(doiRes, "doiResolutionNote"), "2 OpenAlex works claim") {
		t.Fatalf("expected doiResolutionNote, got %v", doiRes["doiResolutionNote"])
	}
	claimants, ok := doiRes["doiClaimants"].([]map[string]any)
	if !ok || len(claimants) != 2 {
		t.Fatalf("expected 2 doiClaimants, got %v", doiRes["doiClaimants"])
	}
	gotRetracted := []bool{claimants[0]["isRetracted"] == true, claimants[1]["isRetracted"] == true}
	if !slices.Equal(gotRetracted, []bool{false, true}) {
		t.Fatalf("doiClaimants isRetracted = %v, want [false true] (claimants=%v)", gotRetracted, claimants)
	}

	// Exact openalex_references hydrates and tracks references_not_hydrated.
	refRes, err := c.search(context.Background(), scienceSearchRequest{
		Source: "openalex",
		Query:  "openalex_references:W202",
	})
	if err != nil {
		t.Fatalf("openalex_references: %v", err)
	}
	notHydrated := refRes["references_not_hydrated"].([]string)
	if !slices.Equal(notHydrated, []string{"W301"}) {
		t.Fatalf("references_not_hydrated = %v, want [W301]", notHydrated)
	}

	// Exact openalex_get_author & openalex_venue_info (ISSN) & rate-limit.
	authRes, err := c.search(context.Background(), scienceSearchRequest{Source: "openalex", Query: "openalex_get_author:A123"})
	if err != nil || authRes["name"] != "Jennifer Doudna" {
		t.Fatalf("openalex_get_author failed: res=%v err=%v", authRes, err)
	}
	venueRes, err := c.search(context.Background(), scienceSearchRequest{Source: "openalex", Query: "openalex_venue_info:issn:0028-0836"})
	if err != nil || venueRes["display_name"] != "Nature" {
		t.Fatalf("openalex_venue_info failed: res=%v err=%v", venueRes, err)
	}
	rlRes, err := c.search(context.Background(), scienceSearchRequest{Source: "openalex", Query: "rate-limit"})
	if err != nil || rlRes["mode"] != "rate-limit" {
		t.Fatalf("openalex rate-limit failed: res=%v err=%v", rlRes, err)
	}

	// Error response body must scrub OPENALEX_API_KEY before surfacing error.
	_, err = c.search(context.Background(), scienceSearchRequest{Source: "openalex", Query: "W99999"})
	if err == nil {
		t.Fatal("expected error for W99999")
	}
	if strings.Contains(err.Error(), secretKey) || strings.Contains(err.Error(), url.QueryEscape(secretKey)) {
		t.Fatalf("error leaked OPENALEX_API_KEY: %v", err)
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("expected [redacted] in error snippet, got: %v", err)
	}
}

func TestScienceSemanticScholarModesAndAnonymousFallback(t *testing.T) {
	clearScienceEnv(t)

	var seenKey string
	var seenYear string
	var relAttempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenKey = r.Header.Get("x-api-key")
		seenYear = r.URL.Query().Get("year")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/s2/paper/search":
			atomic.AddInt32(&relAttempts, 1)
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"message":"rate limited"}`)
		case "/s2/paper/search/bulk":
			if r.Header.Get("x-api-key") == "bad-key" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"message":"forbidden"}`)
				return
			}
			_, _ = io.WriteString(w, `{
				"total": 12,
				"data": [
					{
						"paperId": "abc123",
						"title": "Scaling Laws",
						"year": 2024,
						"venue": "NeurIPS",
						"citationCount": 250,
						"authors": [{"name": "A. Researcher"}],
						"externalIds": {"DOI": "10.1000/s2", "ArXiv": "2401.00001", "PubMed": "12345"},
						"openAccessPdf": {"url": "https://arxiv.org/pdf/2401.00001.pdf"},
						"abstract": "`+strings.Repeat("x", 650)+`"
					}
				]
			}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestScienceClient(srv.URL)

	// 1. Anonymous relevance 429 falls back to citation bulk with note + year_from/year_to parsing.
	res, err := c.search(context.Background(), scienceSearchRequest{
		Source: "semanticscholar",
		Query:  "semantic: scaling laws year_from=2023 year_to=2025",
		Sort:   "relevance",
	})
	if err != nil {
		t.Fatalf("s2 anonymous relevance fallback: %v", err)
	}
	if atomic.LoadInt32(&relAttempts) != 2 {
		t.Fatalf("expected 2 anonymous relevance attempts before bulk fallback, got %d", relAttempts)
	}
	if seenYear != "2023-2025" || res["year"] != "2023-2025" {
		t.Fatalf("year = %q / %v, want 2023-2025", seenYear, res["year"])
	}
	if res["sort"] != "citationCount:desc" {
		t.Fatalf("sort = %v, want citationCount:desc", res["sort"])
	}
	if !strings.Contains(mapString(res, "note"), "citation-sorted bulk results") {
		t.Fatalf("expected fallback note, got %v", res["note"])
	}
	rows := res["results"].([]map[string]any)
	if len(rows) != 1 || !strings.HasSuffix(mapString(rows[0], "abstract"), "\u2026") {
		t.Fatalf("expected 1 record with ellipsis-truncated abstract, got %v", rows)
	}

	// 2. S2_API_KEY fallback alias works.
	t.Setenv("S2_API_KEY", "alias-key-123")
	if _, err := c.search(context.Background(), scienceSearchRequest{Source: "semanticscholar", Query: "scaling"}); err != nil {
		t.Fatalf("s2 with S2_API_KEY alias: %v", err)
	}
	if seenKey != "alias-key-123" {
		t.Fatalf("expected x-api-key=alias-key-123, got %q", seenKey)
	}

	// 3. HTTP 403 on bad key fails immediately without OpenAlex failover.
	t.Setenv("SEMANTIC_SCHOLAR_API_KEY", "bad-key")
	_, err = c.search(context.Background(), scienceSearchRequest{Source: "semanticscholar", Query: "scaling"})
	if err == nil || !strings.Contains(err.Error(), "rejected SEMANTIC_SCHOLAR_API_KEY (HTTP 403)") {
		t.Fatalf("expected 403 invalid-key diagnostic, got %v", err)
	}
}

func TestScienceArxivFastxivCacheHitLiveMissesAndVersionPreservation(t *testing.T) {
	clearScienceEnv(t)

	// Populate a temporary fastxiv corpus directory with one cached bare paper (2405.11111).
	fastxivDir := t.TempDir()
	cachedPaper := fastxivext.Paper{
		ID:         "2405.11111",
		Title:      "Cached Local Paper",
		Authors:    []string{"Alice Cache", "Bob Local"},
		Categories: []string{"cs.AI", "cs.LG"},
		Updated:    "2024-05-10",
		DOI:        "10.1000/cached",
		Abstract:   "Abstract served directly from fastxiv local corpus.",
	}
	cachedPath := filepath.Join(fastxivDir, "corpus", fastxivext.RelPath(cachedPaper.ID))
	if err := os.MkdirAll(filepath.Dir(cachedPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachedPath, []byte(cachedPaper.ToMarkdown()), 0o600); err != nil {
		t.Fatal(err)
	}

	var liveQueries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		liveQueries = append(liveQueries, r.URL.Query().Get("id_list"))
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xmlns:arxiv="http://arxiv.org/schemas/atom">
  <entry>
    <id>http://arxiv.org/abs/2405.22222v2</id>
    <title>Live Batch Paper</title>
    <summary>Fetched live from export.arxiv.org.</summary>
    <published>2024-05-01T00:00:00Z</published>
    <updated>2024-05-05T00:00:00Z</updated>
    <author><name>Carol Live</name></author>
    <arxiv:primary_category term="cs.CL"/>
    <category term="cs.CL"/>
    <link title="pdf" type="application/pdf" href="https://arxiv.org/pdf/2405.22222v2"/>
  </entry>
  <entry>
    <id>http://arxiv.org/abs/2405.11111v1</id>
    <title>Cached Paper Explicit V1</title>
    <summary>Older v1 fetched live because explicit version was pinned.</summary>
    <author><name>Alice Cache</name></author>
    <arxiv:primary_category term="cs.AI"/>
    <category term="cs.AI"/>
  </entry>
</feed>`)
	}))
	defer srv.Close()

	c := newTestScienceClient(srv.URL)
	c.fastxivEnabledFn = func() bool { return true }
	c.fastxivDataDirFn = func() string { return fastxivDir }

	// 1. Pure cache hit: zero HTTP calls.
	cacheOnly, err := c.search(context.Background(), scienceSearchRequest{
		Source: "arxiv",
		Query:  "2405.11111",
	})
	if err != nil {
		t.Fatalf("cache-only arxiv lookup: %v", err)
	}
	if len(liveQueries) != 0 {
		t.Fatalf("expected 0 live arXiv requests on cache hit, got %v", liveQueries)
	}
	if cacheOnly["cache_hits"] != 1 || cacheOnly["n_found"] != 1 {
		t.Fatalf("unexpected cache_hits/n_found: %v / %v", cacheOnly["cache_hits"], cacheOnly["n_found"])
	}
	cacheRows := cacheOnly["results"].([]map[string]any)
	if cacheRows[0]["title"] != "Cached Local Paper" || cacheRows[0]["cache"] != "fastxiv" {
		t.Fatalf("unexpected cached row: %v", cacheRows[0])
	}

	// 2. Mixed batch: bare cached ID (cache hit) + uncached bare ID (live) + explicit v1 on cached ID (live, no cache bypass!) + duplicate + missing version (v9).
	mixed, err := c.search(context.Background(), scienceSearchRequest{
		Source: "arxiv",
		Query:  "arxiv_get_papers: 2405.11111, 2405.22222, 2405.22222v2, 2405.11111v1, 2405.22222v9, bad-token",
	})
	if err != nil {
		t.Fatalf("mixed arxiv batch: %v", err)
	}
	if len(liveQueries) != 1 {
		t.Fatalf("expected exactly 1 batched live query, got %v", liveQueries)
	}
	if strings.Contains(liveQueries[0], "2405.11111,") || strings.HasPrefix(liveQueries[0], "2405.11111,") {
		t.Fatalf("bare cached ID should not be sent live; got id_list=%q", liveQueries[0])
	}
	if !strings.Contains(liveQueries[0], "2405.11111v1") || !strings.Contains(liveQueries[0], "2405.22222") {
		t.Fatalf("expected version-pinned and miss IDs in live batch; got id_list=%q", liveQueries[0])
	}
	if mixed["n_found"] != 3 {
		t.Fatalf("expected 3 unique found papers, got %v (records=%v)", mixed["n_found"], mixed["records"])
	}
	dups := mixed["duplicates"].([]map[string]any)
	if len(dups) != 1 || dups[0]["requested"] != "2405.22222v2" || dups[0]["resolved_as"] != "2405.22222" {
		t.Fatalf("unexpected duplicates: %v", dups)
	}
	notFound := mixed["not_found"].([]string)
	if !slices.Contains(notFound, "2405.22222v9") || !slices.Contains(notFound, "bad-token") {
		t.Fatalf("expected 2405.22222v9 and bad-token in not_found, got %v", notFound)
	}

	// 3. arxiv_search command is rejected with no fallback.
	if _, err := c.search(context.Background(), scienceSearchRequest{Source: "arxiv", Query: "arxiv_search: transformers"}); err == nil || !strings.Contains(err.Error(), "arXiv topic search was removed") {
		t.Fatalf("expected arxiv_search rejection, got %v", err)
	}
}

func TestScienceCrossSourceFailoverChains(t *testing.T) {
	clearScienceEnv(t)

	var s2Fail atomic.Bool
	var oaFail atomic.Bool
	var arxivFail atomic.Bool
	var oaNoArxivDOI atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/s2/"):
			if s2Fail.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":"s2 down"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if strings.HasPrefix(r.URL.Path, "/s2/paper/ARXIV:") {
				_, _ = io.WriteString(w, `{"paperId":"s2-arxiv-1","title":"From S2 Fallback","year":2024}`)
				return
			}
			_, _ = io.WriteString(w, `{"total":1,"data":[{"paperId":"s2-1","title":"From S2","year":2025}]}`)

		case strings.HasPrefix(r.URL.Path, "/openalex/"):
			if oaFail.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":"oa down"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if oaNoArxivDOI.Load() && strings.Contains(r.URL.Query().Get("filter"), "doi:10.48550/arXiv.") {
				_, _ = io.WriteString(w, `{"meta":{"count":0},"results":[]}`)
				return
			}
			_, _ = io.WriteString(w, `{"meta":{"count":1},"results":[{"id":"https://openalex.org/W555","title":"From OpenAlex","cited_by_count":15}]}`)

		case strings.HasPrefix(r.URL.Path, "/arxiv/"):
			if arxivFail.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, "arXiv down")
				return
			}
			w.Header().Set("Content-Type", "application/atom+xml")
			_, _ = io.WriteString(w, `<feed><entry><id>http://arxiv.org/abs/2406.00001v1</id><title>From arXiv Direct</title></entry></feed>`)
		}
	}))
	defer srv.Close()

	c := newTestScienceClient(srv.URL)

	// 1. S2 503 -> OpenAlex failover.
	s2Fail.Store(true)
	res, err := c.search(context.Background(), scienceSearchRequest{Source: "semanticscholar", Query: "diffusion models"})
	if err != nil {
		t.Fatalf("S2->OpenAlex failover: %v", err)
	}
	if res["source"] != "openalex" || !strings.Contains(mapString(res, "fallbackNote"), "these results are from OpenAlex") {
		t.Fatalf("unexpected S2 failover response: %v", res)
	}
	s2Fail.Store(false)

	// 2. OpenAlex topic 503 -> S2 failover.
	oaFail.Store(true)
	res, err = c.search(context.Background(), scienceSearchRequest{Source: "openalex", Query: "protein folding"})
	if err != nil {
		t.Fatalf("OpenAlex->S2 failover: %v", err)
	}
	if res["source"] != "semanticscholar" || !strings.Contains(mapString(res, "fallbackNote"), "these results are from Semantic Scholar") {
		t.Fatalf("unexpected OpenAlex topic failover: %v", res)
	}
	// OpenAlex ID lookup (W...) must NOT fail over to S2.
	if _, err := c.search(context.Background(), scienceSearchRequest{Source: "openalex", Query: "W555"}); err == nil {
		t.Fatal("expected OpenAlex ID lookup W555 NOT to fail over to S2")
	}
	oaFail.Store(false)

	// 3. OpenAlex missing arXiv DOI -> arXiv ID lookup.
	oaNoArxivDOI.Store(true)
	res, err = c.search(context.Background(), scienceSearchRequest{Source: "openalex", Query: "doi:10.48550/arXiv.2406.00001"})
	if err != nil {
		t.Fatalf("OpenAlex missing arXiv DOI failover: %v", err)
	}
	if res["source"] != "arxiv" || !strings.Contains(mapString(res, "fallbackNote"), "looked up on arXiv (2406.00001)") {
		t.Fatalf("unexpected missing arXiv DOI failover: %v", res)
	}
	oaNoArxivDOI.Store(false)

	// 4. arXiv topic query -> auto-redirect to OpenAlex semantic search.
	res, err = c.search(context.Background(), scienceSearchRequest{Source: "arxiv", Query: `ti:"sparse autoencoders" AND submittedDate:[20240101 TO 20250101]`})
	if err != nil {
		t.Fatalf("arXiv topic redirect: %v", err)
	}
	if res["source"] != "openalex" || res["mode"] != "work-semantic-search" || !strings.Contains(mapString(res, "fallbackNote"), "OpenAlex semantic search") {
		t.Fatalf("unexpected arXiv topic redirect: %v", res)
	}

	// 5. arXiv 503 -> S2 -> OpenAlex chain.
	arxivFail.Store(true)
	res, err = c.search(context.Background(), scienceSearchRequest{Source: "arxiv", Query: "2406.00001"})
	if err != nil {
		t.Fatalf("arXiv->S2 failover: %v", err)
	}
	if res["source"] != "semanticscholar" || !strings.Contains(mapString(res, "fallbackNote"), "from Semantic Scholar") {
		t.Fatalf("unexpected arXiv->S2 failover: %v", res)
	}
	s2Fail.Store(true)
	res, err = c.search(context.Background(), scienceSearchRequest{Source: "arxiv", Query: "2406.00001"})
	if err != nil {
		t.Fatalf("arXiv->S2->OpenAlex failover: %v", err)
	}
	if res["source"] != "openalex" || !strings.Contains(mapString(res, "fallbackNote"), "from OpenAlex") {
		t.Fatalf("unexpected arXiv->S2->OpenAlex failover: %v", res)
	}
}

func TestSciencePubMedInlineXMLAffiliationsAndModes(t *testing.T) {
	clearScienceEnv(t)
	ncbiKey := "ncbi_secret_key_555666"
	t.Setenv("NCBI_API_KEY", ncbiKey)
	t.Setenv("NCBI_EMAIL", "research@example.org")

	var idconvSawAPIKey atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ncbi/esearch.fcgi":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"esearchresult":{"count":"1","idlist":["35486828"],"querytranslation":"crispr[All Fields]"}}`)
		case "/ncbi/esummary.fcgi":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"result":{"35486828":{"title":"CRISPR review","fulljournalname":"Nature","pubdate":"2022 May","authors":[{"name":"Doudna JA"}],"articleids":[{"idtype":"doi","value":"10.1038/test"}],"pubtype":["Review"]}}}`)
		case "/ncbi/efetch.fcgi":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<?xml version="1.0"?>
<PubmedArticleSet>
  <PubmedArticle>
    <MedlineCitation>
      <PMID>35486828</PMID>
      <Article>
        <Journal>
          <JournalIssue><Volume>604</Volume><Issue>7907</Issue><PubDate><Year>2022</Year><Month>May</Month><Day>5</Day></PubDate></JournalIssue>
          <Title>Nature</Title>
          <ISOAbbreviation>Nature</ISOAbbreviation>
        </Journal>
        <ArticleTitle>Role of H<sub>2</sub>O and <i>BRCA<b>1</b></i> in A<i>X</i>B repair</ArticleTitle>
        <Pagination><MedlinePgn>123-130</MedlinePgn></Pagination>
        <Abstract>
          <AbstractText>Water (H<sub>2</sub>O) interacts with <i>TP53</i>.</AbstractText>
          <AbstractText>Second paragraph.</AbstractText>
          <CopyrightInformation>Copyright 2022 Nature Publishing.</CopyrightInformation>
        </Abstract>
        <AuthorList>
          <Author>
            <LastName>Smith</LastName><ForeName>Jane</ForeName><Initials>J</Initials>
            <AffiliationInfo>
              <Affiliation>Department of Biology</Affiliation>
              <Identifier Source="ROR">https://ror.org/ignored</Identifier>
            </AffiliationInfo>
            <AffiliationInfo>
              <Affiliation>Broad Institute</Affiliation>
            </AffiliationInfo>
          </Author>
          <Author>
            <CollectiveName>International Genome Consortium</CollectiveName>
          </Author>
        </AuthorList>
        <Language>eng</Language>
      </Article>
    </MedlineCitation>
    <PubmedData>
      <ArticleIdList>
        <ArticleId IdType="pubmed">35486828</ArticleId>
        <ArticleId IdType="pmc">PMC9046468</ArticleId>
        <ArticleId IdType="doi">10.1038/test</ArticleId>
      </ArticleIdList>
    </PubmedData>
  </PubmedArticle>
</PubmedArticleSet>`)
		case "/idconv/":
			if r.URL.Query().Has("api_key") {
				idconvSawAPIKey.Store(true)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"records":[{"requested-id":"35486828","pmid":"35486828","pmcid":"PMC9046468","doi":"10.1038/test","status":"live"}]}`)
		case "/ncbi/elink.fcgi":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"linksets":[{"dbfrom":"pubmed","ids":["35486828"],"linksetdbs":[{"dbto":"pubmed","linkname":"pubmed_pubmed","links":["111","222","333"]}]}]}`)
		case "/ncbi/ecitmatch.cgi":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "Nature|2022|604|123|Doudna|citation-1|35486828\n")
		case "/epmc/search":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"resultList":{"result":[{"pmid":"35486828","pmcid":"PMC9046468","doi":"10.1038/test","title":"OA Paper","isOpenAccess":"Y"}]}}`)
		case "/epmc/PMC9046468/fullTextXML":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<article><front><article-meta>
				<article-id pub-id-type="pmid">35486828</article-id>
				<article-id pub-id-type="doi">10.1038/test</article-id>
				<title-group><article-title>OA Title</article-title></title-group>
				<abstract><p>Abstract with H<sub>2</sub>O.</p></abstract>
				<permissions><copyright-statement>CC BY</copyright-statement><copyright-year>2022</copyright-year><license license-type="open-access" xlink:href="https://creativecommons.org/licenses/by/4.0/"></license></permissions>
			</article-meta></front><body><sec><title>Intro</title><p>Main text.</p><sec><title>Nested</title><p>Nested excluded in PubMed parser.</p></sec></sec></body></article>`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestScienceClient(srv.URL)

	// 1. Metadata XML inline text order + collective/multiple author affiliations + api_key redaction.
	metaRes, err := c.search(context.Background(), scienceSearchRequest{Source: "pubmed", Query: "pmid:35486828"})
	if err != nil {
		t.Fatalf("pubmed metadata: %v", err)
	}
	eps := metaRes["provenance"].(map[string]any)["endpoints"].([]string)
	if strings.Contains(eps[0], ncbiKey) || !strings.Contains(eps[0], "redacted") {
		t.Fatalf("expected api_key redacted in PubMed endpoint, got %v", eps)
	}
	articles := metaRes["results"].([]map[string]any)
	if len(articles) != 1 {
		t.Fatalf("expected 1 article, got %d", len(articles))
	}
	art := articles[0]
	wantTitle := "Role of H2O and BRCA1 in AXB repair"
	if art["title"] != wantTitle {
		t.Fatalf("PubMed title = %q, want %q", art["title"], wantTitle)
	}
	wantAbs := "Water (H2O) interacts with TP53.\nSecond paragraph."
	if art["abstract"] != wantAbs {
		t.Fatalf("PubMed abstract = %q, want %q", art["abstract"], wantAbs)
	}
	authors := art["authors"].([]map[string]any)
	if len(authors) != 2 {
		t.Fatalf("expected 2 authors, got %d", len(authors))
	}
	if !slices.Equal(authors[0]["affiliations"].([]string), []string{"Department of Biology", "Broad Institute"}) {
		t.Fatalf("author[0] affiliations = %v", authors[0]["affiliations"])
	}
	if authors[1]["collectiveName"] != "International Genome Consortium" || len(authors[1]["affiliations"].([]string)) != 0 {
		t.Fatalf("collective author = %v", authors[1])
	}
	pubDate := art["publicationDate"].(map[string]string)
	if pubDate["year"] != "2022" || pubDate["month"] != "05" || pubDate["day"] != "05" {
		t.Fatalf("pubDate = %v", pubDate)
	}

	// 2. ID conversion must NEVER send api_key to PMC ID Converter.
	convRes, err := c.search(context.Background(), scienceSearchRequest{Source: "pubmed", Query: "convert:35486828 id_type=pmid"})
	if err != nil {
		t.Fatalf("pubmed convert: %v", err)
	}
	if idconvSawAPIKey.Load() {
		t.Fatal("PMC ID Converter received api_key query param; it must be omitted")
	}
	if convRes["mode"] != "id-conversion" || convRes["returned"] != 1 {
		t.Fatalf("unexpected convert result: %v", convRes)
	}

	// 3. Search, related, citation, copyright, and fulltext delegation.
	searchRes, err := c.search(context.Background(), scienceSearchRequest{Source: "pubmed", Query: "crispr"})
	if err != nil || searchRes["returned"] != 1 {
		t.Fatalf("pubmed search: res=%v err=%v", searchRes, err)
	}
	relRes, err := c.search(context.Background(), scienceSearchRequest{Source: "pubmed", Query: "related:35486828 max_results=2"})
	if err != nil || relRes["returned"] != 2 {
		t.Fatalf("pubmed related: res=%v err=%v", relRes, err)
	}
	citRes, err := c.search(context.Background(), scienceSearchRequest{Source: "pubmed", Query: "citation journal=Nature year=2022 volume=604 first_page=123 author=Doudna"})
	if err != nil || citRes["results"].([]map[string]any)[0]["pmid"] != "35486828" {
		t.Fatalf("pubmed citation: res=%v err=%v", citRes, err)
	}
	copyRes, err := c.search(context.Background(), scienceSearchRequest{Source: "pubmed", Query: "copyright:35486828"})
	if err != nil || copyRes["summary"].(map[string]any)["foundInPmc"] != 1 {
		t.Fatalf("pubmed copyright: res=%v err=%v", copyRes, err)
	}
	ftRes, err := c.search(context.Background(), scienceSearchRequest{Source: "pubmed", Query: "fulltext:PMC9046468"})
	if err != nil {
		t.Fatalf("pubmed fulltext: %v", err)
	}
	ftRow := ftRes["results"].([]map[string]any)[0]
	ftSecs := ftRow["sections"].([]map[string]any)
	if len(ftSecs) != 1 || ftSecs[0]["index"] != 1 || strings.Contains(mapString(ftSecs[0], "textSnippet"), "Nested excluded") {
		t.Fatalf("unexpected PubMed fulltext sections: %v", ftSecs)
	}
}

func TestScienceEuropePMCLiteAndJATSDocumentOrder(t *testing.T) {
	clearScienceEnv(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/epmc/search":
			w.Header().Set("Content-Type", "application/json")
			q := r.URL.Query().Get("query")
			switch {
			case strings.Contains(q, "PMC111"):
				_, _ = io.WriteString(w, `{"resultList":{"result":[{"id":"111","source":"MED","pmid":"111","pmcid":"PMC111","title":"JATS Paper","isOpenAccess":"Y","inPMC":"Y","inEPMC":"Y"}]}}`)
			case strings.Contains(q, "PMC222"):
				_, _ = io.WriteString(w, `{"resultList":{"result":[{"id":"222","source":"MED","pmid":"222","pmcid":"PMC222","title":"Closed Paper","isOpenAccess":"N"}]}}`)
			default:
				_, _ = io.WriteString(w, `{"hitCount":5,"nextCursorMark":"AoE=","resultList":{"result":[{"id":"35486828","source":"MED","pmid":"35486828","pmcid":"PMC9046468","doi":"10.1038/epmc","title":"Lite Result","isOpenAccess":"Y","inPMC":"Y"}]}}`)
			}
		case "/epmc/PMC111/fullTextXML":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<article>
  <front><article-meta>
    <title-group><article-title>Effects of H<sub>2</sub>O on <italic>BRCA1</italic></article-title></title-group>
    <abstract><p>First sentence.</p><p>Second sentence.</p></abstract>
  </article-meta></front>
  <body>
    <sec sec-type="intro">
      <title>1. Background</title>
      <p>Water H<sub>2</sub>O binds A<italic>X</italic>B tightly.</p>
      <p>Separate paragraph.</p>
      <fig id="fig1"><label>Figure 1</label><caption><p>Binding curve for H<sub>2</sub>O.</p></caption></fig>
    </sec>
    <sec>
      <title>2. Materials and Methods</title>
      <p>We ran assays.</p>
      <table-wrap id="tab1"><label>Table 1</label><caption><p>Summary metrics.</p></caption></table-wrap>
    </sec>
    <sec>
      <title>3. Results and Discussion</title>
      <p>Observed 2x gain.</p>
    </sec>
  </body>
  <back><ref-list><ref id="r1"/><ref id="r2"/></ref-list></back>
</article>`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestScienceClient(srv.URL)

	// 1. Lite metadata search.
	liteRes, err := c.search(context.Background(), scienceSearchRequest{Source: "europepmc", Query: "crispr"})
	if err != nil {
		t.Fatalf("epmc lite: %v", err)
	}
	if liteRes["totalCount"] != 5 || liteRes["hasMore"] != true {
		t.Fatalf("unexpected epmc lite: %v", liteRes)
	}

	// 2. Full-text JATS extraction: document-order inline text, block spacing, IMRAD, captions, counts, and non-OA handling.
	ftRes, err := c.search(context.Background(), scienceSearchRequest{
		Source: "europepmc",
		Query:  "fulltext:PMC111 PMC222",
	})
	if err != nil {
		t.Fatalf("epmc fulltext: %v", err)
	}
	rows := ftRes["results"].([]map[string]any)
	if len(rows) != 2 {
		t.Fatalf("expected 2 results, got %d", len(rows))
	}
	r0 := rows[0]
	if r0["fullTextStatus"] != "retrieved" || r0["title"] != "Effects of H2O on BRCA1" {
		t.Fatalf("unexpected r0 title/status: %v / %v", r0["title"], r0["fullTextStatus"])
	}
	if r0["abstract"] != "First sentence. Second sentence." {
		t.Fatalf("unexpected r0 abstract: %q", r0["abstract"])
	}
	secs := r0["sections"].([]map[string]any)
	if len(secs) != 3 {
		t.Fatalf("expected 3 sections, got %d", len(secs))
	}
	if secs[0]["index"] != 0 || secs[0]["imrad"] != "introduction" {
		t.Fatalf("sec[0] = %v", secs[0])
	}
	if !strings.Contains(mapString(secs[0], "textSnippet"), "Water H2O binds AXB tightly. Separate paragraph.") {
		t.Fatalf("sec[0] textSnippet lost document order or block spacing: %q", secs[0]["textSnippet"])
	}
	if secs[1]["imrad"] != "methods" || secs[2]["imrad"] != "results_and_discussion" {
		t.Fatalf("unexpected IMRAD labels: %v, %v", secs[1]["imrad"], secs[2]["imrad"])
	}
	if r0["nFigures"] != 1 || r0["nTables"] != 1 || r0["nReferences"] != 2 {
		t.Fatalf("counts = figs:%v tabs:%v refs:%v", r0["nFigures"], r0["nTables"], r0["nReferences"])
	}
	figCaps := r0["figureCaptions"].([]map[string]any)
	if len(figCaps) != 1 || figCaps[0]["id"] != "fig1" || figCaps[0]["caption"] != "Binding curve for H2O." {
		t.Fatalf("unexpected figureCaptions: %v", figCaps)
	}
	if rows[1]["fullTextStatus"] != "not_open_access" {
		t.Fatalf("expected PMC222 not_open_access, got %v", rows[1]["fullTextStatus"])
	}

	// 3. Batch deadline exceeded marks article not_processed without fetching XML.
	tick := 0
	c.nowFn = func() time.Time {
		tick++
		if tick == 1 {
			return time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		}
		return time.Date(2026, 6, 15, 12, 5, 0, 0, time.UTC)
	}
	dlRes, err := c.search(context.Background(), scienceSearchRequest{Source: "europepmc", Query: "PMC111"})
	if err != nil {
		t.Fatalf("epmc deadline test: %v", err)
	}
	if dlRes["results"].([]map[string]any)[0]["fullTextStatus"] != "not_processed" {
		t.Fatalf("expected not_processed on deadline expiry, got %v", dlRes["results"])
	}
}

func TestSciencePreprintsAndCrossref(t *testing.T) {
	clearScienceEnv(t)
	t.Setenv("CROSSREF_MAILTO", "polite@example.org")

	var crossrefAttempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/preprints/details/biorxiv/10.1101/2025.01.01.123456/na/json"):
			_, _ = io.WriteString(w, `{"messages":[{"total":1}],"collection":[{"doi":"10.1101/2025.01.01.123456","title":"Preprint DOI Hit","version":"2","category":"neuroscience"}]}`)
		case strings.HasPrefix(r.URL.Path, "/preprints/details/medrxiv/"):
			_, _ = io.WriteString(w, `{"messages":[{"total":2}],"collection":[{"doi":"10.1101/m1","title":"Clinical Trial A","abstract":"cardiology"},{"doi":"10.1101/m2","title":"Other Study","abstract":"unrelated"}]}`)
		case strings.HasPrefix(r.URL.Path, "/preprints/pubs/biorxiv/"):
			_, _ = io.WriteString(w, `{"messages":[{"total":1}],"collection":[{"biorxiv_doi":"10.1101/p1","published_doi":"10.1038/pub1","published_journal":"Nature"}]}`)
		case strings.HasPrefix(r.URL.Path, "/preprints/funder/biorxiv/"):
			_, _ = io.WriteString(w, `{"messages":[{"total":1}],"collection":[{"doi":"10.1101/f1","title":"Funded Work","version":"1"}]}`)
		case r.URL.Path == "/preprints/sum/m/json":
			_, _ = io.WriteString(w, `{"messages":[],"bioRxiv content statistics":[{"month":"2025-01","new_papers":100},{"month":"2026-08","new_papers":200}]}`)
		case r.URL.Path == "/crossref/works":
			if atomic.AddInt32(&crossrefAttempts, 1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"status":"rate-limited"}`)
				return
			}
			_, _ = io.WriteString(w, `{"message":{"total-results":1,"items":[{"DOI":"10.1038/cr1","title":["Crossref Title"],"container-title":["Science"],"published-print":{"date-parts":[[2026,2,3]]},"author":[{"given":"Ada","family":"Lovelace"}],"is-referenced-by-count":99,"type":"journal-article"}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestScienceClient(srv.URL)

	// bioRxiv static categories (zero HTTP).
	catRes, err := c.search(context.Background(), scienceSearchRequest{Source: "biorxiv", Query: "categories"})
	if err != nil || catRes["searchMode"] != "categories" || catRes["returned"] != 27 {
		t.Fatalf("biorxiv categories: res=%v err=%v", catRes, err)
	}

	// bioRxiv DOI lookup.
	doiRes, err := c.search(context.Background(), scienceSearchRequest{Source: "biorxiv", Query: "doi:10.1101/2025.01.01.123456"})
	if err != nil || doiRes["searchMode"] != "doi" {
		t.Fatalf("biorxiv doi: res=%v err=%v", doiRes, err)
	}
	if doiRes["results"].([]map[string]any)[0]["url"] != "https://www.biorxiv.org/content/10.1101/2025.01.01.123456v2" {
		t.Fatalf("unexpected biorxiv url: %v", doiRes["results"])
	}

	// medRxiv date-window filter with substring search.
	medRes, err := c.search(context.Background(), scienceSearchRequest{Source: "medrxiv", Query: "cardiology 2026-01-01..2026-02-01"})
	if err != nil || medRes["returned"] != 1 {
		t.Fatalf("medrxiv filter: res=%v err=%v", medRes, err)
	}

	// bioRxiv published, funder ROR, content-stats with through=, and medrxiv content-stats rejection.
	pubRes, err := c.search(context.Background(), scienceSearchRequest{Source: "biorxiv", Query: "pubs 2026-01-01..2026-02-01"})
	if err != nil || pubRes["searchMode"] != "published-preprints" {
		t.Fatalf("biorxiv pubs: res=%v err=%v", pubRes, err)
	}
	funderRes, err := c.search(context.Background(), scienceSearchRequest{Source: "biorxiv", Query: "funder:02mhbdp94 2026-01-01..2026-02-01"})
	if err != nil || funderRes["rorId"] != "02mhbdp94" {
		t.Fatalf("biorxiv funder: res=%v err=%v", funderRes, err)
	}
	statsRes, err := c.search(context.Background(), scienceSearchRequest{Source: "biorxiv", Query: "content-stats through=2025-12"})
	if err != nil || statsRes["returned"] != 1 {
		t.Fatalf("biorxiv stats: res=%v err=%v", statsRes, err)
	}
	if _, err := c.search(context.Background(), scienceSearchRequest{Source: "medrxiv", Query: "content-stats"}); err == nil {
		t.Fatal("expected medrxiv content-stats to fail")
	}

	// Crossref 429 single retry + date-parts zero-padding + mailto polite param.
	crRes, err := c.search(context.Background(), scienceSearchRequest{Source: "crossref", Query: "analytical engine"})
	if err != nil {
		t.Fatalf("crossref: %v", err)
	}
	if atomic.LoadInt32(&crossrefAttempts) != 2 {
		t.Fatalf("expected 2 crossref attempts (initial + 1 retry), got %d", crossrefAttempts)
	}
	crRow := crRes["results"].([]map[string]any)[0]
	if crRow["publicationDate"] != "2026-02-03" || crRow["title"] != "Crossref Title" {
		t.Fatalf("unexpected crossref row: %v", crRow)
	}
	crEndpoint := crRes["provenance"].(map[string]any)["endpoints"].([]string)[0]
	if !strings.Contains(crEndpoint, "mailto=polite%40example.org") {
		t.Fatalf("expected polite mailto in Crossref endpoint, got %q", crEndpoint)
	}
}

func TestScienceSearchToolExecutionConcurrencyAndExtensionWiring(t *testing.T) {
	clearScienceEnv(t)
	agentDir, cwd := setupIsolatedFeynmanDirs(t)

	// 1. Disabled by default: science_search must NOT be registered or active.
	if err := SaveSettings(Settings{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	disabledSess := newTestSession(t, agentDir, cwd, newTestUI(), InlineExtension())
	if _, ok := disabledSess.GetToolDefinition(scienceSearchToolName); ok {
		t.Fatal("science_search must not register when feynman is disabled")
	}

	// 2. Enabled: science_search is registered (parallel, DefaultActive=false, ReadOnlyHint=true) and activated on SessionStart.
	if err := SaveSettings(Settings{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	enabledSess := newTestSession(t, agentDir, cwd, newTestUI(), InlineExtension())
	scienceTool, ok := enabledSess.GetToolDefinition(scienceSearchToolName)
	if !ok {
		t.Fatal("expected science_search tool to register when feynman is enabled")
	}
	if scienceTool.ExecutionMode != "parallel" {
		t.Fatalf("ExecutionMode = %q, want parallel", scienceTool.ExecutionMode)
	}
	if scienceTool.DefaultActive == nil || *scienceTool.DefaultActive {
		t.Fatalf("expected DefaultActive=false, got %v", scienceTool.DefaultActive)
	}
	if scienceTool.Annotations == nil || scienceTool.Annotations.ReadOnlyHint == nil || !*scienceTool.Annotations.ReadOnlyHint {
		t.Fatalf("expected ReadOnlyHint=true, got %+v", scienceTool.Annotations)
	}
	if !slices.Contains(enabledSess.ActiveToolNames(), scienceSearchToolName) {
		t.Fatalf("expected science_search to be activated on SessionStart, active=%v", enabledSess.ActiveToolNames())
	}

	// 3. Parallel tool Execute calls with normalized string limit & citation sort alias under -race.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"total":1,"data":[{"paperId":"p1","title":"Race Free Paper","year":2025}]}`)
	}))
	defer srv.Close()

	ext := &feynmanExt{science: newTestScienceClient(srv.URL)}
	tool := ext.scienceSearchTool()

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			args := json.RawMessage(`{"source":"semanticscholar","query":"transformers","limit":"5","sort":"citation"}`)
			res, err := tool.Execute(context.Background(), "call-1", args, nil)
			if err != nil {
				t.Errorf("science_search Execute error: %v", err)
				return
			}
			decoded := decodeToolResultJSON[map[string]any](t, res)
			if decoded["source"] != "semanticscholar" || decoded["sort"] != "citationCount:desc" {
				t.Errorf("unexpected decoded result: %v", decoded)
			}
		}()
	}
	wg.Wait()
}

func TestScienceClientConcurrentLazyInit(t *testing.T) {
	clearScienceEnv(t)
	setupIsolatedFeynmanDirs(t)

	// 1. Concurrent scienceClient() calls on a zero-value &feynmanExt{} must be race-free and return the same instance.
	ext := &feynmanExt{}
	const n = 12
	clients := make([]*scienceClient, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			clients[idx] = ext.scienceClient()
		}(i)
	}
	wg.Wait()
	if clients[0] == nil {
		t.Fatal("expected non-nil scienceClient")
	}
	for i := 1; i < n; i++ {
		if clients[i] != clients[0] {
			t.Fatalf("scienceClient[%d] = %p, want shared %p", i, clients[i], clients[0])
		}
	}

	// 2. Concurrent Execute calls on (&feynmanExt{}).scienceSearchTool() with a canceled context (zero network I/O).
	extExec := &feynmanExt{}
	tool := extExec.scienceSearchTool()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			args := json.RawMessage(`{"source":"arxiv","query":"2405.12345"}`)
			_, err := tool.Execute(canceledCtx, "call-race", args, nil)
			if err == nil || !errors.Is(err, context.Canceled) {
				t.Errorf("expected context.Canceled from canceled concurrent science_search, got %v", err)
			}
		}()
	}
	wg.Wait()
}

func TestScienceTransportErrorAPIKeyRedaction(t *testing.T) {
	clearScienceEnv(t)
	oaKey := "oa_transport_secret_987654"
	ncbiKey := "ncbi_transport_secret_123456"
	t.Setenv("OPENALEX_API_KEY", oaKey)
	t.Setenv("NCBI_API_KEY", ncbiKey)

	// Start and immediately close a test server so real http.Transport returns a genuine *url.Error (connection refused).
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()

	c := newTestScienceClient(closedURL)

	// OpenAlex lookup (no fallback to S2) must redact OPENALEX_API_KEY from *url.Error.
	_, oaErr := c.search(context.Background(), scienceSearchRequest{
		Source: "openalex",
		Query:  "W2741809807",
	})
	if oaErr == nil {
		t.Fatal("expected transport error from closed OpenAlex server")
	}
	if strings.Contains(oaErr.Error(), oaKey) {
		t.Fatalf("OPENALEX_API_KEY leaked in transport error: %v", oaErr)
	}
	if !strings.Contains(oaErr.Error(), "redacted") {
		t.Fatalf("expected redacted api_key in OpenAlex transport error, got: %v", oaErr)
	}

	// PubMed metadata lookup must redact NCBI_API_KEY from *url.Error.
	_, pmErr := c.search(context.Background(), scienceSearchRequest{
		Source: "pubmed",
		Query:  "pmid:35486828",
	})
	if pmErr == nil {
		t.Fatal("expected transport error from closed PubMed server")
	}
	if strings.Contains(pmErr.Error(), ncbiKey) {
		t.Fatalf("NCBI_API_KEY leaked in transport error: %v", pmErr)
	}
	if !strings.Contains(pmErr.Error(), "redacted") {
		t.Fatalf("expected redacted api_key in PubMed transport error, got: %v", pmErr)
	}

	// Verify error unwrapping for isTimeoutErr is preserved after URL redaction.
	timeoutClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return nil, &url.Error{
				Op:  "Get",
				URL: req.URL.String(),
				Err: context.DeadlineExceeded,
			}
		}),
	}
	_, _, _, _, toErr := scienceDoHTTP(context.Background(), timeoutClient, time.Second, "https://api.openalex.org/works?api_key="+oaKey, nil)
	if toErr == nil {
		t.Fatal("expected timeout error")
	}
	if !isTimeoutErr(toErr) {
		t.Fatalf("expected isTimeoutErr(err) == true after redaction, got false for %v", toErr)
	}
	if strings.Contains(toErr.Error(), oaKey) {
		t.Fatalf("api_key leaked in timeout *url.Error: %v", toErr)
	}
}

type errReadCloser struct {
	err error
}

func (e errReadCloser) Read(_ []byte) (int, error) {
	return 0, e.err
}

func (e errReadCloser) Close() error {
	return nil
}

func TestScienceAPIKeyRedactionAllErrorPaths(t *testing.T) {
	clearScienceEnv(t)
	oaKey := "oa-SUPERSECRET+KEY/999888"
	ncbiKey := "ncbi-SUPERSECRET+KEY/777666"
	t.Setenv("OPENALEX_API_KEY", oaKey)
	t.Setenv("NCBI_API_KEY", ncbiKey)

	endpoints := []struct {
		name   string
		key    string
		rawURL string
	}{
		{
			name:   "openalex",
			key:    oaKey,
			rawURL: "https://openalex.invalid/works/W123?api_key=" + url.QueryEscape(oaKey),
		},
		{
			name:   "pubmed",
			key:    ncbiKey,
			rawURL: "https://ncbi.invalid/esearch.fcgi?db=pubmed&api_key=" + url.QueryEscape(ncbiKey),
		},
	}

	assertClean := func(t *testing.T, err error, key string) {
		t.Helper()
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		msg := err.Error()
		for _, forbidden := range []string{key, url.QueryEscape(key), url.PathEscape(key)} {
			if strings.Contains(msg, forbidden) {
				t.Fatalf("secret form %q leaked in error: %s", forbidden, msg)
			}
		}
		if !strings.Contains(msg, "redacted") {
			t.Fatalf("expected redaction marker in error, got: %s", msg)
		}
	}

	for _, ep := range endpoints {
		t.Run(ep.name+"/fmt_wrapped_url_error_preserves_timeout", func(t *testing.T) {
			client := &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					inner := &url.Error{Op: "Get", URL: req.URL.String(), Err: context.DeadlineExceeded}
					return nil, fmt.Errorf("proxy relay failed: %w", inner)
				}),
			}
			_, _, _, _, err := scienceDoHTTP(context.Background(), client, time.Second, ep.rawURL, nil)
			assertClean(t, err, ep.key)
			if !isTimeoutErr(err) {
				t.Fatalf("expected isTimeoutErr == true, got false for %v", err)
			}
		})

		t.Run(ep.name+"/errors_join_sibling_url_errors", func(t *testing.T) {
			client := &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					u1 := &url.Error{Op: "Get", URL: req.URL.String(), Err: errors.New("first")}
					u2 := &url.Error{Op: "Get", URL: req.URL.String(), Err: context.DeadlineExceeded}
					return nil, fmt.Errorf("outer multi: %w", errors.Join(u1, u2))
				}),
			}
			_, _, _, _, err := scienceDoHTTP(context.Background(), client, time.Second, ep.rawURL, nil)
			assertClean(t, err, ep.key)
			if !isTimeoutErr(err) {
				t.Fatalf("expected isTimeoutErr == true across joined error, got false for %v", err)
			}
		})

		t.Run(ep.name+"/resp_body_read_url_error", func(t *testing.T) {
			client := &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Status:     "200 OK",
						Header:     make(http.Header),
						Body:       errReadCloser{err: &url.Error{Op: "Read", URL: req.URL.String(), Err: context.DeadlineExceeded}},
					}, nil
				}),
			}
			_, _, _, _, err := scienceDoHTTP(context.Background(), client, time.Second, ep.rawURL, nil)
			assertClean(t, err, ep.key)
			if !isTimeoutErr(err) {
				t.Fatalf("expected isTimeoutErr == true on body read timeout, got false for %v", err)
			}
		})

		t.Run(ep.name+"/plain_transport_error_embedding_raw_url", func(t *testing.T) {
			client := &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					return nil, fmt.Errorf("dial tcp failed for %s (key=%s)", req.URL.String(), ep.key)
				}),
			}
			_, _, _, _, err := scienceDoHTTP(context.Background(), client, time.Second, ep.rawURL, nil)
			assertClean(t, err, ep.key)
		})

		t.Run(ep.name+"/unwrapped_url_error_uppercase_API_KEY", func(t *testing.T) {
			for _, paramName := range []string{"API_KEY", "Api_Key"} {
				upperURL := strings.Replace(ep.rawURL, "api_key=", paramName+"=", 1)
				client := &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						inner := &url.Error{Op: "Get", URL: req.URL.String(), Err: context.DeadlineExceeded}
						return nil, fmt.Errorf("upstream proxy timeout: %w", inner)
					}),
				}
				_, _, _, _, err := scienceDoHTTP(context.Background(), client, time.Second, upperURL, nil)
				assertClean(t, err, ep.key)
				if !isTimeoutErr(err) {
					t.Fatalf("%s: expected isTimeoutErr == true, got false for %v", paramName, err)
				}
				var uerr *url.Error
				if !errors.As(err, &uerr) {
					t.Fatalf("%s: expected errors.As(*url.Error) == true, got false for %v", paramName, err)
				}
				for _, forbidden := range []string{ep.key, url.QueryEscape(ep.key), url.PathEscape(ep.key)} {
					if strings.Contains(uerr.URL, forbidden) {
						t.Fatalf("%s: secret form %q leaked in unwrapped *url.Error.URL: %s", paramName, forbidden, uerr.URL)
					}
				}
				if !strings.Contains(uerr.URL, "redacted") {
					t.Fatalf("%s: expected redaction marker in unwrapped *url.Error.URL, got: %s", paramName, uerr.URL)
				}
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestScienceCrossrefDOILookupAndNotices(t *testing.T) {
	clearScienceEnv(t)

	// Guard parseScienceDOIQuery edge cases: literal '+' preservation and fallback hex decode on malformed '%'.
	if got := parseScienceDOIQuery("https://doi.org/10.1234%2Fa+b"); got != "10.1234/a+b" {
		t.Fatalf("parseScienceDOIQuery literal '+' = %q, want 10.1234/a+b", got)
	}
	if got := parseScienceDOIQuery("https://doi.org/10.1234%2Ffoo%ZZbar."); got != "10.1234/foo%ZZbar" {
		t.Fatalf("parseScienceDOIQuery malformed percent fallback = %q, want 10.1234/foo%%ZZbar", got)
	}

	type seenReq struct {
		escapedPath string
		query       url.Values
	}
	var (
		mu       sync.Mutex
		requests []seenReq
		handler  func(w http.ResponseWriter, r *http.Request, call int)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, seenReq{
			escapedPath: r.URL.EscapedPath(),
			query:       r.URL.Query(),
		})
		call := len(requests)
		h := handler
		mu.Unlock()
		h(w, r, call)
	}))
	defer srv.Close()

	c := newTestScienceClient(srv.URL)
	reset := func(h func(w http.ResponseWriter, r *http.Request, call int)) {
		mu.Lock()
		requests = nil
		handler = h
		mu.Unlock()
	}
	writeJSON := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}

	// 1. Direct /works/{escapedDOI} for bare DOI, doi: prefix, and doi.org URL without query/rows/select.
	for _, q := range []string{"10.1038/nature14539", "doi: 10.1038/nature14539", "https://doi.org/10.1038/nature14539"} {
		reset(func(w http.ResponseWriter, _ *http.Request, _ int) {
			writeJSON(w, `{"message":{"DOI":"10.1038/nature14539","title":["Deep learning"]}}`)
		})
		res, err := c.search(context.Background(), scienceSearchRequest{Source: "crossref", Query: q})
		if err != nil {
			t.Fatalf("crossref(%q): %v", q, err)
		}
		if len(requests) != 1 {
			t.Fatalf("crossref(%q): expected 1 request, got %d", q, len(requests))
		}
		wantPath := "/crossref/works/" + url.PathEscape("10.1038/nature14539")
		if requests[0].escapedPath != wantPath {
			t.Fatalf("crossref(%q): escapedPath = %q, want %q", q, requests[0].escapedPath, wantPath)
		}
		for _, forbidden := range []string{"query", "rows", "select"} {
			if requests[0].query.Has(forbidden) {
				t.Fatalf("crossref(%q): unexpected query param %q in %v", q, forbidden, requests[0].query)
			}
		}
		if res["returned"] != 1 || res["totalCount"] != 1 {
			t.Fatalf("crossref(%q): returned=%v totalCount=%v, want 1/1", q, res["returned"], res["totalCount"])
		}
		row := res["results"].([]map[string]any)[0]
		if row["title"] != "Deep learning" {
			t.Fatalf("crossref(%q): title = %v", q, row["title"])
		}
		for _, omitted := range []string{"isRetracted", "updatedBy", "updateTo"} {
			if _, exists := row[omitted]; exists {
				t.Fatalf("crossref(%q): expected %q to be omitted, got %v", q, omitted, row[omitted])
			}
		}
	}

	// 2. Trailing period DOI and percent-encoded UTF-8 DOI with mixed-case notice deduplication.
	reset(func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, `{"message":{"DOI":"10.1234/paper","title":["Paper"]}}`)
	})
	if _, err := c.search(context.Background(), scienceSearchRequest{Source: "crossref", Query: "10.1234/paper."}); err != nil {
		t.Fatalf("crossref trailing period: %v", err)
	}
	if want := "/crossref/works/" + url.PathEscape("10.1234/paper"); requests[0].escapedPath != want {
		t.Fatalf("trailing period escapedPath = %q, want %q", requests[0].escapedPath, want)
	}

	reset(func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, `{
			"message": {
				"DOI": "10.1234/café",
				"updated-by": [
					{"type": "correction", "DOI": "10.1234/correction", "source": "retraction-watch", "updated": {"date-parts": [[2010, 2, 6]]}},
					{"type": "Retraction", "DOI": "10.1234/NOTICE", "source": "retraction-watch"},
					{"type": "retraction", "DOI": "10.1234/notice", "source": "publisher", "updated": {"date-parts": [[2010, 2, 6]]}},
					{"type": "retraction", "DOI": "10.1234/notice", "source": "publisher", "updated": {"date-parts": [[2011, 3, 7]]}}
				]
			}
		}`)
	})
	utf8Res, err := c.search(context.Background(), scienceSearchRequest{
		Source: "crossref",
		Query:  "https://doi.org/10.1234%2Fcaf%C3%A9.",
	})
	if err != nil {
		t.Fatalf("crossref UTF-8 DOI: %v", err)
	}
	wantUTF8Path := "/crossref/works/" + url.PathEscape("10.1234/café")
	if requests[0].escapedPath != wantUTF8Path || !strings.Contains(requests[0].escapedPath, "%C3%A9") {
		t.Fatalf("UTF-8 escapedPath = %q, want %q", requests[0].escapedPath, wantUTF8Path)
	}
	utf8Row := utf8Res["results"].([]map[string]any)[0]
	if utf8Row["isRetracted"] != true {
		t.Fatalf("expected isRetracted=true, got %v", utf8Row["isRetracted"])
	}
	gotNotices, ok := utf8Row["updatedBy"].([]crossrefNotice)
	if !ok {
		t.Fatalf("expected []crossrefNotice, got %T", utf8Row["updatedBy"])
	}
	wantNotices := []crossrefNotice{
		{Type: "correction", DOI: "10.1234/correction", Date: "2010-02-06", Sources: []string{"retraction-watch"}},
		{Type: "Retraction", DOI: "10.1234/NOTICE", Date: "2010-02-06", Sources: []string{"retraction-watch", "publisher"}},
	}
	if !slices.EqualFunc(gotNotices, wantNotices, func(a, b crossrefNotice) bool {
		return a.Type == b.Type && a.DOI == b.DOI && a.Date == b.Date && slices.Equal(a.Sources, b.Sources)
	}) {
		t.Fatalf("updatedBy = %+v, want %+v", gotNotices, wantNotices)
	}

	// 3. Empty suffix after stripping trailing punctuation falls back to text search with update-to,updated-by in select.
	reset(func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, `{"message":{"total-results":0,"items":[]}}`)
	})
	if _, err := c.search(context.Background(), scienceSearchRequest{Source: "crossref", Query: "10.1038/."}); err != nil {
		t.Fatalf("crossref empty suffix fallback: %v", err)
	}
	if requests[0].escapedPath != "/crossref/works" {
		t.Fatalf("empty suffix path = %q, want /crossref/works", requests[0].escapedPath)
	}
	if requests[0].query.Get("query") != "10.1038/." {
		t.Fatalf("empty suffix query param = %q, want 10.1038/.", requests[0].query.Get("query"))
	}
	if !strings.HasSuffix(requests[0].query.Get("select"), ",update-to,updated-by") {
		t.Fatalf("select param missing update-to,updated-by: %q", requests[0].query.Get("select"))
	}

	// 4. Corrected papers and updateTo retraction notices are NOT marked isRetracted.
	reset(func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, `{"message":{"DOI":"10.1234/paper","updated-by":[{"type":"correction","DOI":"10.1234/corr","source":"publisher","updated":{"date-parts":[[2020,1,2]]}}]}}`)
	})
	corrRes, err := c.search(context.Background(), scienceSearchRequest{Source: "crossref", Query: "10.1234/paper"})
	if err != nil {
		t.Fatalf("crossref corrected: %v", err)
	}
	corrRow := corrRes["results"].([]map[string]any)[0]
	if _, hasRet := corrRow["isRetracted"]; hasRet {
		t.Fatalf("corrected paper must omit isRetracted, got %v", corrRow["isRetracted"])
	}
	if len(corrRow["updatedBy"].([]crossrefNotice)) != 1 {
		t.Fatalf("expected 1 correction notice, got %+v", corrRow["updatedBy"])
	}

	reset(func(w http.ResponseWriter, _ *http.Request, _ int) {
		writeJSON(w, `{"message":{"total-results":1,"items":[{"DOI":"10.1234/notice","update-to":[{"type":"retraction","DOI":"10.1234/paper","source":"publisher","updated":{"date-parts":[[2020,1,2]]}}]}]}}`)
	})
	noticeRes, err := c.search(context.Background(), scienceSearchRequest{Source: "crossref", Query: "retraction notices"})
	if err != nil {
		t.Fatalf("crossref update-to notice: %v", err)
	}
	noticeRow := noticeRes["results"].([]map[string]any)[0]
	if _, hasRet := noticeRow["isRetracted"]; hasRet {
		t.Fatalf("retraction notice (update-to) must omit isRetracted, got %v", noticeRow["isRetracted"])
	}
	updateTo := noticeRow["updateTo"].([]crossrefNotice)
	if len(updateTo) != 1 || updateTo[0].DOI != "10.1234/paper" {
		t.Fatalf("unexpected updateTo: %+v", updateTo)
	}

	// 5. HTTP 404 for a DOI lookup returns a note (not an error) mentioning arxiv or openalex.
	reset(func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "Resource not found.")
	})
	notFoundRes, err := c.search(context.Background(), scienceSearchRequest{Source: "crossref", Query: "10.48550/arXiv.1706.03762"})
	if err != nil {
		t.Fatalf("crossref 404 DOI should not return error, got: %v", err)
	}
	if notFoundRes["returned"] != 0 || notFoundRes["totalCount"] != 0 {
		t.Fatalf("expected returned=0 totalCount=0, got %v / %v", notFoundRes["returned"], notFoundRes["totalCount"])
	}
	if !strings.Contains(mapString(notFoundRes, "note"), "arxiv or openalex") {
		t.Fatalf("expected 404 note mentioning arxiv or openalex, got %q", notFoundRes["note"])
	}

	// 6. HTTP 429 on a DOI lookup retries once and succeeds.
	reset(func(w http.ResponseWriter, _ *http.Request, call int) {
		if call == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		writeJSON(w, `{"message":{"DOI":"10.1234/paper","title":["Recovered"]}}`)
	})
	retryRes, err := c.search(context.Background(), scienceSearchRequest{Source: "crossref", Query: "10.1234/paper"})
	if err != nil {
		t.Fatalf("crossref 429 retry: %v", err)
	}
	if len(requests) != 2 || retryRes["returned"] != 1 {
		t.Fatalf("expected 2 requests and returned=1, got %d requests / returned=%v", len(requests), retryRes["returned"])
	}
}

func TestScienceOpenAlexCopiedDOIsAndNoFallbackOnDOIURLError(t *testing.T) {
	clearScienceEnv(t)

	var (
		mu       sync.Mutex
		filters  []string
		s2Called atomic.Bool
		failOA   atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/s2/"):
			s2Called.Store(true)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"total":1,"data":[{"paperId":"s2-1","title":"Wrong Fallback"}]}`)
		case strings.HasPrefix(r.URL.Path, "/openalex/"):
			if failOA.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, "unavailable")
				return
			}
			mu.Lock()
			filters = append(filters, r.URL.Query().Get("filter"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"meta":{"count":1},"results":[{"id":"https://openalex.org/W1","doi":"https://doi.org/10.1016/S0140-6736(97)11096-0","title":"Retracted Paper","is_retracted":true}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestScienceClient(srv.URL)
	for _, query := range []string{
		"https://doi.org/10.1016%2FS0140-6736%2897%2911096-0",
		"10.1016/S0140-6736(97)11096-0.",
	} {
		res, err := c.search(context.Background(), scienceSearchRequest{Source: "openalex", Query: query})
		if err != nil {
			t.Fatalf("openalex(%q): %v", query, err)
		}
		mu.Lock()
		lastFilter := filters[len(filters)-1]
		mu.Unlock()
		if lastFilter != "doi:10.1016/S0140-6736(97)11096-0" {
			t.Fatalf("openalex(%q) filter = %q, want doi:10.1016/S0140-6736(97)11096-0", query, lastFilter)
		}
		rows := res["results"].([]map[string]any)
		if len(rows) != 1 || rows[0]["isRetracted"] != true {
			t.Fatalf("openalex(%q) expected isRetracted=true, got %v", query, rows)
		}
	}

	// OpenAlex HTTP 503 on a doi.org URL must NOT fall back to Semantic Scholar text search.
	failOA.Store(true)
	_, err := c.search(context.Background(), scienceSearchRequest{
		Source: "openalex",
		Query:  "https://doi.org/10.1038/nature14539",
	})
	if err == nil || !strings.Contains(err.Error(), "503 Service Unavailable") {
		t.Fatalf("expected 503 Service Unavailable error, got %v", err)
	}
	if s2Called.Load() {
		t.Fatal("OpenAlex DOI URL 503 must not fall back to Semantic Scholar")
	}
}

func TestSciencePreprintsCopiedDOILookup(t *testing.T) {
	clearScienceEnv(t)

	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"messages":[{"status":"ok","total":"1","cursor":0}],"collection":[{"doi":"10.1101/2025.03.22.123456","title":"Copied DOI preprint","server":"biorxiv"}]}`)
	}))
	defer srv.Close()

	c := newTestScienceClient(srv.URL)
	for _, query := range []string{
		"https://doi.org/10.1101%2F2025.03.22.123456",
		"doi:10.1101/2025.03.22.123456.",
	} {
		res, err := c.search(context.Background(), scienceSearchRequest{Source: "biorxiv", Query: query})
		if err != nil {
			t.Fatalf("biorxiv(%q): %v", query, err)
		}
		if res["searchMode"] != "doi" {
			t.Fatalf("biorxiv(%q) searchMode = %v, want doi", query, res["searchMode"])
		}
		rows := res["results"].([]map[string]any)
		if len(rows) != 1 || rows[0]["doi"] != "10.1101/2025.03.22.123456" {
			t.Fatalf("biorxiv(%q) unexpected rows: %v", query, rows)
		}
		wantPath := "/preprints/details/biorxiv/10.1101/2025.03.22.123456/na/json"
		if got := paths[len(paths)-1]; got != wantPath {
			t.Fatalf("biorxiv(%q) path = %q, want %q", query, got, wantPath)
		}
	}
}
