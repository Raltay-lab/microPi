package fastxivext

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// µPi: guards FastXiV arXiv ID normalization, submission month extraction, corpus path mapping,
// and Markdown round-trip compatibility with Code000-211/FastXiV.
func TestPaperIDNormalizationAndMarkdownRoundTrip(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"arXiv:2405.12345v2", "2405.12345", true},
		{"https://www.alphaxiv.org/abs/2405.1234", "2405.1234", true},
		{"https://arxiv.org/pdf/2405.12345v1.pdf", "2405.12345", true},
		{"hep-th/9901001v3", "hep-th/9901001", true},
		{"cs/0601001", "cs/0601001", true},
		{"attention", "", false},
		{"2405.123", "", false},
	}
	for _, tc := range cases {
		got, ok := NormalizeID(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("NormalizeID(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	if y, m, ok := IDMonth("2405.12345"); !ok || y != 2024 || m != 5 {
		t.Fatalf("IDMonth(2405.12345) = (%d, %d, %v)", y, m, ok)
	}
	if y, m, ok := IDMonth("hep-th/9901001"); !ok || y != 1999 || m != 1 {
		t.Fatalf("IDMonth(hep-th/9901001) = (%d, %d, %v)", y, m, ok)
	}
	if got := RelPath("cs/0601001"); got != filepath.Join("0601", "cs_0601001.md") {
		t.Fatalf("RelPath(cs/0601001) = %q", got)
	}
	if id, ok := IDOfPath(RelPath("cs/0601001")); !ok || id != "cs/0601001" {
		t.Fatalf("IDOfPath = (%q, %v)", id, ok)
	}

	authors := make([]string, 30)
	for i := range authors {
		authors[i] = "Author " + string(rune('A'+i%26))
	}
	p := Paper{
		ID:         "2405.12345",
		Title:      "LoRA: Low-Rank Adaptation",
		Authors:    authors,
		Categories: []string{"cs.CL", "cs.LG"},
		Updated:    "2024-06-01",
		Comments:   "ICLR 2025",
		DOI:        "10.1/x",
		Abstract:   "We propose LoRA. It works.",
	}
	p.CapAuthors()
	if p.MoreAuthors != 5 || len(p.Authors) != maxStoredAuthors {
		t.Fatalf("CapAuthors: len=%d more=%d", len(p.Authors), p.MoreAuthors)
	}
	back := ParseMarkdown("2405.12345", p.ToMarkdown())
	if back.Title != p.Title || back.MoreAuthors != 5 || !slices.Equal(back.Categories, p.Categories) || back.Abstract != p.Abstract {
		t.Fatalf("ParseMarkdown round-trip mismatch:\ngot:  %+v\nwant: %+v", back, p)
	}
}

// µPi: guards configurable arXiv tag/category filtering (exact, prefix wildcard, all) and automatic OAI-PMH set derivation.
func TestCategoriesAndDeriveSets(t *testing.T) {
	tags := ParseCategoryList("cs.AI, cs.SE; math.* quant-ph")
	wantTags := []string{"cs.AI", "cs.SE", "math.*", "quant-ph"}
	if !slices.Equal(tags, wantTags) {
		t.Fatalf("ParseCategoryList = %v, want %v", tags, wantTags)
	}
	if !MatchesCategories([]string{"cs.SE", "cs.PL"}, tags) {
		t.Fatal("expected exact match cs.SE")
	}
	if !MatchesCategories([]string{"math.LO"}, tags) {
		t.Fatal("expected wildcard match math.*")
	}
	if !MatchesCategories([]string{"quant-ph"}, tags) {
		t.Fatal("expected exact match quant-ph")
	}
	if MatchesCategories([]string{"q-bio.NC"}, tags) {
		t.Fatal("unexpected match for q-bio.NC")
	}
	if !MatchesCategories([]string{"q-bio.NC"}, ParseCategoryList("all")) {
		t.Fatal("expected 'all' to match any category")
	}

	sets := DeriveSets(tags)
	wantSets := []string{"cs", "math", "physics:quant-ph"}
	if !slices.Equal(sets, wantSets) {
		t.Fatalf("DeriveSets = %v, want %v", sets, wantSets)
	}
}

// µPi: guards OAI-PMH incremental harvest, deletion handling, category pruning, and state cursor persistence.
func TestHarvestEndToEndWithMockOAI(t *testing.T) {
	const page1 = `<?xml version="1.0" encoding="UTF-8"?>
<OAI-PMH xmlns="http://www.openarchives.org/OAI/2.0/">
  <responseDate>2026-11-11T12:49:48Z</responseDate>
  <ListRecords>
    <record>
      <header><identifier>oai:arXiv.org:2106.09685</identifier><datestamp>2026-11-05</datestamp></header>
      <metadata>
        <arXiv xmlns="http://arxiv.org/OAI/arXiv/">
          <id>2106.09685</id>
          <created>2021-06-17</created>
          <updated>2021-10-16</updated>
          <authors>
            <author><keyname>Hu</keyname><forenames>Edward J.</forenames></author>
            <author><keyname>Shen</keyname><forenames>Yelong</forenames></author>
          </authors>
          <title>LoRA: Low-Rank Adaptation of Large Language Models</title>
          <categories>cs.CL cs.AI cs.LG</categories>
          <comments>Draft V2 &amp; more</comments>
          <abstract>Low-rank adaptation freezes pretrained weights and injects trainable rank decomposition matrices.</abstract>
        </arXiv>
      </metadata>
    </record>
    <record>
      <header><identifier>oai:arXiv.org:2401.99999</identifier></header>
      <metadata>
        <arXiv xmlns="http://arxiv.org/OAI/arXiv/">
          <id>2401.99999</id>
          <created>2024-01-01</created>
          <title>Pure Biology Paper</title>
          <categories>q-bio.NC</categories>
          <abstract>Not matching cs.CL filter.</abstract>
        </arXiv>
      </metadata>
    </record>
    <record>
      <header status="deleted"><identifier>oai:arXiv.org:cs/0601001</identifier></header>
    </record>
  </ListRecords>
</OAI-PMH>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(page1))
	}))
	defer srv.Close()

	dir := t.TempDir()
	corpusDir := filepath.Join(dir, "corpus")
	stateFile := filepath.Join(dir, "state.json")

	// Seed a previously harvested file that will be deleted by the OAI deleted header.
	delPath := filepath.Join(corpusDir, RelPath("cs/0601001"))
	if err := writeFileAtomic(delPath, []byte("# Old Paper\n")); err != nil {
		t.Fatal(err)
	}
	// Seed an existing paper whose category does not match the temporary harvest filter;
	// storeHarvestRecord must leave it intact rather than deleting it.
	keepPath := filepath.Join(corpusDir, RelPath("2401.99999"))
	if err := writeFileAtomic(keepPath, []byte("# Existing Bio Paper\n")); err != nil {
		t.Fatal(err)
	}

	stats, err := RunHarvest(context.Background(), corpusDir, stateFile, HarvestOptions{
		BaseURL:    srv.URL,
		Categories: []string{"cs.CL"},
		Delay:      time.Millisecond,
		Client:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("RunHarvest: %v", err)
	}
	if stats.Written != 1 || stats.Removed != 1 || stats.Skipped != 1 {
		t.Fatalf("unexpected harvest stats: %+v", stats)
	}
	if got := LastHarvest(stateFile); got != "2026-11-11" {
		t.Fatalf("LastHarvest = %q, want 2026-11-11", got)
	}
	if _, err := os.Stat(delPath); !os.IsNotExist(err) {
		t.Fatalf("expected deleted paper to be removed")
	}
	if _, err := os.Stat(keepPath); err != nil {
		t.Fatalf("expected existing non-matching paper to be preserved, got %v", err)
	}
}

// µPi: guards Semantic Scholar citation persistence, prior re-ranking, Library search/related over docsearch,
// and live Atom API fallback for papers not yet in the local corpus.
func TestLibrarySearchCitationPriorAndLiveFallback(t *testing.T) {
	dir := t.TempDir()
	lib := NewLibrary(dir, DefaultPrior, 50)
	defer lib.Close()

	papers := []Paper{
		{
			ID:         "1706.03762",
			Title:      "Attention Is All You Need",
			Authors:    []string{"Ashish Vaswani", "Noam Shazeer"},
			Categories: []string{"cs.CL", "cs.LG"},
			Updated:    "2017-06-12",
			Abstract:   "We propose the Transformer, a network architecture based solely on self-attention mechanisms.",
		},
		{
			ID:         "2106.09685",
			Title:      "LoRA: Low-Rank Adaptation of Large Language Models",
			Authors:    []string{"Edward J. Hu", "Yelong Shen"},
			Categories: []string{"cs.CL", "cs.AI"},
			Updated:    "2021-10-16",
			Abstract:   "LoRA freezes pretrained Transformer weights and injects trainable low-rank adaptation matrices.",
		},
		{
			ID:         "2501.00001",
			Title:      "Self-Attention Variants for Tiny Robots",
			Authors:    []string{"Jane Doe"},
			Categories: []string{"cs.RO"},
			Updated:    "2025-01-15",
			Abstract:   "A robotics note mentioning self-attention and Transformer blocks on microcontrollers.",
		},
	}
	for _, p := range papers {
		if err := lib.SavePaper(p); err != nil {
			t.Fatalf("SavePaper(%s): %v", p.ID, err)
		}
	}

	// Save citations favoring 1706.03762 strongly.
	cites := &Citations{counts: map[string]*uint32{}}
	cClassic := uint32(200000)
	cFresh := uint32(2)
	cites.counts["1706.03762"] = &cClassic
	cites.counts["2501.00001"] = &cFresh
	cites.counts["2611.99999"] = nil
	citesPath := filepath.Join(dir, "citations.tsv")
	if err := cites.Save(citesPath); err != nil {
		t.Fatalf("Save citations: %v", err)
	}
	reloaded := LoadCitations(citesPath)
	if n, ok := reloaded.Get("1706.03762"); !ok || n != 200000 {
		t.Fatalf("reloaded citation = (%d, %v)", n, ok)
	}
	if _, ok := reloaded.Get("2611.99999"); ok || reloaded.Len() != 3 {
		t.Fatalf("expected unknown ID preserved in citations.tsv, len=%d", reloaded.Len())
	}

	// Search with category filter cs.CL must exclude cs.RO paper and rank Transformer/LoRA.
	ctx := context.Background()
	ans, err := lib.Search(ctx, Query{
		Text:       "Transformer self-attention",
		K:          5,
		Categories: []string{"cs.CL"},
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(ans.Found) == 0 {
		t.Fatal("expected search hits")
	}
	for _, f := range ans.Found {
		if f.Paper.ID == "2501.00001" {
			t.Fatal("cs.RO paper should have been filtered out by cs.CL filter")
		}
	}
	if ans.Found[0].Paper.ID != "1706.03762" {
		t.Fatalf("expected highly cited 1706.03762 first, got %s", ans.Found[0].Paper.ID)
	}

	// Related papers must exclude the seed itself.
	rel, err := lib.Related(ctx, papers[0], 5)
	if err != nil {
		t.Fatalf("Related: %v", err)
	}
	for _, f := range rel.Found {
		if f.Paper.ID == papers[0].ID {
			t.Fatalf("Related must exclude seed paper %s", papers[0].ID)
		}
	}

	// Mock live arXiv Atom fallback via arxiv_paper tool.
	atomSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <id>http://arxiv.org/abs/2305.18290v1</id>
    <updated>2023-05-29T00:00:00Z</updated>
    <title>Direct Preference Optimization</title>
    <summary>DPO optimizes language models directly from human preferences without RL.</summary>
    <author><name>Rafael Rafailov</name></author>
    <category term="cs.LG"/>
  </entry>
</feed>`))
	}))
	defer atomSrv.Close()

	agentDir := t.TempDir()
	SetAgentDir(func() (string, error) { return agentDir, nil })
	defer SetAgentDir(nil)
	t.Setenv("FASTXIV_DATA", dir)

	ctrl := &controller{atomAPIURL: atomSrv.URL, httpClient: atomSrv.Client()}
	defer ctrl.close()

	paperTool := makePaperTool(ctrl)
	rawParams, _ := json.Marshal(map[string]any{"id": "arXiv:2305.18290v1"})
	res, err := paperTool.Execute(ctx, "call-1", rawParams, nil)
	if err != nil {
		t.Fatalf("arxiv_paper live fallback failed: %v", err)
	}
	if len(res.Content) == 0 || !strings.Contains(FormatPaper(Paper{ID: "2305.18290", Title: "Direct Preference Optimization"}), "Direct Preference Optimization") {
		t.Fatalf("unexpected tool result: %+v", res)
	}
	// Must now be cached locally.
	if cached, ok := lib.Paper("2305.18290"); !ok || cached.Title != "Direct Preference Optimization" {
		t.Fatalf("expected live-fetched paper to be cached locally, got ok=%v paper=%+v", ok, cached)
	}
}
