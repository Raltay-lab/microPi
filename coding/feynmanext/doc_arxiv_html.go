package feynmanext

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"

	"github.com/MichaelKinsy/PiG/coding/fastxivext"
	"github.com/MichaelKinsy/PiG/coding/websearchext"
)

const (
	defaultAr5ivHTMLBase = "https://ar5iv.labs.arxiv.org/html"
	docHTMLMaxBytes      = 12 << 20 // 12 MiB safety cap for HTML paper pages
	docHTMLTimeout       = 25 * time.Second
	docReaderUserAgent   = "microPi-feynman/1.0"
)

var (
	multiNewlineRe = regexp.MustCompile(`\n{3,}`)
	inlineSpaceRe  = regexp.MustCompile(`[ \t\r\n]+`)
)

type htmlPaperResult struct {
	Title      string
	Markdown   string
	URL        string
	Source     string // "arxiv_html" or "ar5iv_html"
	Cached     bool
	CachedPath string
}

func resolveArxivBaseURL(cfg *docReaderConfig) string {
	if cfg != nil {
		if base := strings.TrimRight(strings.TrimSpace(cfg.arxivBaseURL), "/"); base != "" {
			return base
		}
		if htmlBase := strings.TrimRight(strings.TrimSpace(cfg.arxivHTMLBase), "/"); htmlBase != "" {
			if trimmed, ok := strings.CutSuffix(htmlBase, "/html"); ok && trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func fetchArxivHTMLViaFastxiv(
	ctx context.Context,
	cfg *docReaderConfig,
	arxivID string,
) (res htmlPaperResult, fallbackPDF *fastxivext.FetchedPaper, antiBotReason string, err error) {
	baseURL := resolveArxivBaseURL(cfg)
	checkURL := "https://arxiv.org/html/" + arxivID
	if baseURL != "" {
		checkURL = baseURL + "/html/" + arxivID
	}
	parsedURL, parseErr := url.Parse(checkURL)
	if parseErr != nil {
		return htmlPaperResult{}, nil, "", fmt.Errorf("invalid URL %q: %w", checkURL, parseErr)
	}
	validate := websearchext.IsPublicWebURL
	if cfg != nil && cfg.validateURL != nil {
		validate = cfg.validateURL
	}
	if !validate(parsedURL) {
		return htmlPaperResult{}, nil, "", fmt.Errorf("refused non-public URL %q", checkURL)
	}

	timeout := docHTMLTimeout
	if cfg != nil && cfg.timeout > 0 {
		timeout = cfg.timeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := docHTTPClientFor(cfg, timeout)
	dataDir := cfg.resolveFastxivDataDir()

	fetched, fetchErr := fetchFastxivPaperSerialized(reqCtx, client, baseURL, dataDir, arxivID, "html")
	if fetchErr != nil {
		if errors.Is(fetchErr, fastxivext.ErrCaptchaOrRateLimit) {
			return htmlPaperResult{URL: checkURL, Source: "arxiv_html"}, nil, "fastxiv_captcha_or_rate_limit", fetchErr
		}
		return htmlPaperResult{}, nil, "", fetchErr
	}
	if fetched.Format == "pdf" {
		fb := fetched
		return htmlPaperResult{}, &fb, "", errors.New("HTML unavailable (fastxiv fallback pdf)")
	}
	if fetched.Format != "html" {
		return htmlPaperResult{}, nil, "", fmt.Errorf("unexpected fastxiv format %q", fetched.Format)
	}

	body, readErr := readFileBounded(fetched.Path, docHTMLMaxBytes+1)
	if readErr != nil {
		return htmlPaperResult{}, nil, "", fmt.Errorf("read cached HTML: %w", readErr)
	}
	parsed, botReason, parseHTMLErr := parseArxivHTMLBytes(body, "arxiv_html", fetched.URL)
	if botReason != "" {
		if !fetched.Cached {
			_ = os.Remove(fetched.Path)
		}
		return htmlPaperResult{URL: fetched.URL, Source: "arxiv_html"}, nil, botReason, fmt.Errorf("anti-bot gate (%s)", botReason)
	}
	if parseHTMLErr != nil {
		if !fetched.Cached {
			_ = os.Remove(fetched.Path)
		}
		return htmlPaperResult{}, nil, "", parseHTMLErr
	}
	parsed.Cached = fetched.Cached
	parsed.CachedPath = fetched.Path
	return parsed, nil, "", nil
}

func fetchAr5ivHTML(ctx context.Context, cfg *docReaderConfig, arxivID string) (htmlPaperResult, string, error) {
	ar5ivBase := defaultAr5ivHTMLBase
	if cfg != nil && strings.TrimSpace(cfg.ar5ivHTMLBase) != "" {
		ar5ivBase = strings.TrimRight(strings.TrimSpace(cfg.ar5ivHTMLBase), "/")
	}
	return fetchSingleArxivHTML(ctx, cfg, "ar5iv_html", ar5ivBase+"/"+arxivID)
}

func fetchSingleArxivHTML(ctx context.Context, cfg *docReaderConfig, sourceName, targetURL string) (htmlPaperResult, string, error) {
	parsedURL, err := url.Parse(targetURL)
	if err != nil {
		return htmlPaperResult{}, "", fmt.Errorf("invalid URL %q: %w", targetURL, err)
	}
	validate := websearchext.IsPublicWebURL
	if cfg != nil && cfg.validateURL != nil {
		validate = cfg.validateURL
	}
	if !validate(parsedURL) {
		return htmlPaperResult{}, "", fmt.Errorf("refused non-public URL %q", targetURL)
	}

	timeout := docHTMLTimeout
	if cfg != nil && cfg.timeout > 0 {
		timeout = cfg.timeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return htmlPaperResult{}, "", err
	}
	req.Header.Set("User-Agent", docReaderUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.1")

	client := docHTTPClientFor(cfg, timeout)

	resp, err := client.Do(req)
	if err != nil {
		return htmlPaperResult{}, "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return htmlPaperResult{}, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	rawCT := resp.Header.Get("Content-Type")
	if rawCT != "" {
		mediaType, _, _ := mime.ParseMediaType(rawCT)
		mediaType = strings.ToLower(strings.TrimSpace(mediaType))
		if mediaType != "" && mediaType != "text/html" && mediaType != "application/xhtml+xml" {
			return htmlPaperResult{}, "", fmt.Errorf("unexpected content type %q", mediaType)
		}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, docHTMLMaxBytes+1))
	if err != nil {
		return htmlPaperResult{}, "", err
	}

	finalURL := parsedURL.String()
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	return parseArxivHTMLBytes(body, sourceName, finalURL)
}

func parseArxivHTMLBytes(body []byte, sourceName, finalURL string) (htmlPaperResult, string, error) {
	if len(body) > docHTMLMaxBytes {
		body = body[:docHTMLMaxBytes]
	}

	rawText := string(body)
	if reason, blocked := websearchext.DetectAntiBot(http.StatusOK, nil, rawText, ""); blocked {
		return htmlPaperResult{URL: finalURL, Source: sourceName}, reason, fmt.Errorf("anti-bot gate (%s)", reason)
	}

	// Reject arXiv/ar5iv "HTML not available" stub pages that occasionally return HTTP 200.
	lower := strings.ToLower(rawText)
	if strings.Contains(lower, "html is not available for the source") ||
		strings.Contains(lower, "no html for this paper") {
		return htmlPaperResult{}, "", errors.New("HTML conversion unavailable for this paper")
	}

	title, md, err := arxivHTMLToMarkdown(bytes.NewReader(body))
	if err != nil {
		return htmlPaperResult{}, "", err
	}
	if len(strings.TrimSpace(md)) < 40 {
		return htmlPaperResult{}, "", errors.New("HTML contained insufficient article content")
	}

	return htmlPaperResult{
		Title:    title,
		Markdown: md,
		URL:      finalURL,
		Source:   sourceName,
	}, "", nil
}

// arxivHTMLToMarkdown converts arXiv / ar5iv LaTeXML HTML into structured Markdown
// preserving section headings, tables, lists, and LaTeX alttext math expressions.
func arxivHTMLToMarkdown(r io.Reader) (string, string, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return "", "", fmt.Errorf("parse HTML: %w", err)
	}

	title := extractHTMLTitle(doc)
	root := findArticleRoot(doc)
	if root == nil {
		root = doc
	}

	var b strings.Builder
	renderHTMLNode(&b, root)
	md := cleanMarkdownSpacing(b.String())
	return title, md, nil
}

func extractHTMLTitle(doc *html.Node) string {
	var h1Title, headTitle string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.Data {
			case "h1":
				if h1Title == "" && (hasClass(n, "ltx_title") || hasClass(n, "ltx_title_document")) {
					h1Title = collapseInlineWhitespace(renderInlineNode(n))
				}
			case "title":
				if headTitle == "" {
					headTitle = collapseInlineWhitespace(plainNodeText(n))
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	if h1Title != "" {
		return h1Title
	}
	return headTitle
}

func findArticleRoot(doc *html.Node) *html.Node {
	var articleNode, mainNode, bodyNode *html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.Data {
			case "article":
				if articleNode == nil {
					articleNode = n
				}
			case "main":
				if mainNode == nil {
					mainNode = n
				}
			case "body":
				if bodyNode == nil {
					bodyNode = n
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	if articleNode != nil {
		return articleNode
	}
	if mainNode != nil {
		return mainNode
	}
	return bodyNode
}

func shouldSkipHTMLNode(n *html.Node) bool {
	if n.Type != html.ElementNode {
		return false
	}
	switch n.Data {
	case "script", "style", "nav", "footer", "noscript", "svg", "button", "iframe", "form":
		return true
	}
	cls := strings.ToLower(getAttr(n, "class"))
	for _, skip := range []string{
		"ltx_page_navbar",
		"ltx_page_footer",
		"ltx_toc",
		"ar5iv-footer",
		"ar5iv-header",
		"sr-only",
		"ltx_pagination",
	} {
		if strings.Contains(cls, skip) {
			return true
		}
	}
	return false
}

func renderHTMLNode(b *strings.Builder, n *html.Node) {
	if n == nil || shouldSkipHTMLNode(n) {
		return
	}
	if n.Type == html.TextNode {
		txt := collapseInlineWhitespace(n.Data)
		if txt != "" {
			b.WriteString(txt)
			b.WriteByte(' ')
		}
		return
	}
	if n.Type != html.ElementNode {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			renderHTMLNode(b, c)
		}
		return
	}

	switch n.Data {
	case "h1", "h2", "h3", "h4", "h5", "h6":
		level := int(n.Data[1] - '0')
		if level < 1 || level > 6 {
			level = 2
		}
		text := strings.TrimSpace(collapseInlineWhitespace(renderInlineNode(n)))
		if text != "" {
			b.WriteString("\n\n")
			b.WriteString(strings.Repeat("#", level))
			b.WriteByte(' ')
			b.WriteString(text)
			b.WriteString("\n\n")
		}
		return

	case "section":
		b.WriteString("\n\n")
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			renderHTMLNode(b, c)
		}
		b.WriteString("\n\n")
		return

	case "div":
		if hasClass(n, "ltx_abstract") {
			renderAbstractDiv(b, n)
			return
		}
		if hasClass(n, "ltx_equation") || hasClass(n, "ltx_equationgroup") {
			text := strings.TrimSpace(renderInlineNode(n))
			if text != "" {
				b.WriteString("\n\n")
				b.WriteString(text)
				b.WriteString("\n\n")
			}
			return
		}
		b.WriteByte('\n')
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			renderHTMLNode(b, c)
		}
		b.WriteByte('\n')
		return

	case "p", "figcaption", "caption":
		text := strings.TrimSpace(collapseInlineWhitespace(renderInlineNode(n)))
		if text != "" {
			b.WriteString("\n\n")
			b.WriteString(text)
			b.WriteString("\n\n")
		}
		return

	case "table":
		// LaTeXML wraps numbered equations in <table class="ltx_equation ...">.
		if hasClass(n, "ltx_equation") || hasClass(n, "ltx_equationgroup") || hasClass(n, "ltx_eqn_table") {
			text := strings.TrimSpace(renderInlineNode(n))
			if text != "" {
				b.WriteString("\n\n")
				b.WriteString(text)
				b.WriteString("\n\n")
			}
			return
		}
		mdTable := renderHTMLTable(n)
		if mdTable != "" {
			b.WriteString("\n\n")
			b.WriteString(mdTable)
			b.WriteString("\n\n")
		}
		return

	case "ul", "ol":
		ordered := n.Data == "ol"
		idx := 1
		b.WriteString("\n\n")
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode || c.Data != "li" {
				continue
			}
			item := strings.TrimSpace(collapseInlineWhitespace(renderInlineNode(c)))
			if item == "" {
				continue
			}
			if ordered {
				b.WriteString(strconv.Itoa(idx))
				b.WriteString(". ")
				idx++
			} else {
				b.WriteString("- ")
			}
			b.WriteString(item)
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
		return

	case "pre":
		code := strings.TrimRight(plainNodeText(n), "\r\n")
		if strings.TrimSpace(code) != "" {
			b.WriteString("\n\n```\n")
			b.WriteString(code)
			b.WriteString("\n```\n\n")
		}
		return

	case "blockquote":
		quote := strings.TrimSpace(collapseInlineWhitespace(renderInlineNode(n)))
		if quote != "" {
			b.WriteString("\n\n> ")
			b.WriteString(quote)
			b.WriteString("\n\n")
		}
		return

	case "math":
		b.WriteString(renderMathNode(n))
		return

	default:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			renderHTMLNode(b, c)
		}
	}
}

func renderAbstractDiv(b *strings.Builder, n *html.Node) {
	b.WriteString("\n\n## Abstract\n\n")
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && (c.Data == "h6" || hasClass(c, "ltx_title_abstract")) {
			title := strings.TrimSpace(collapseInlineWhitespace(renderInlineNode(c)))
			if strings.EqualFold(strings.TrimSuffix(title, "."), "abstract") {
				continue
			}
		}
		renderHTMLNode(b, c)
	}
	b.WriteString("\n\n")
}

func renderInlineNode(n *html.Node) string {
	var b strings.Builder
	writeInlineNode(&b, n)
	return b.String()
}

func writeInlineNode(b *strings.Builder, n *html.Node) {
	if n == nil || shouldSkipHTMLNode(n) {
		return
	}
	if n.Type == html.TextNode {
		b.WriteString(n.Data)
		return
	}
	if n.Type != html.ElementNode {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			writeInlineNode(b, c)
		}
		return
	}

	switch n.Data {
	case "math":
		b.WriteString(renderMathNode(n))
	case "br":
		b.WriteByte('\n')
	case "code":
		txt := strings.TrimSpace(plainNodeText(n))
		if txt != "" {
			b.WriteByte('`')
			b.WriteString(txt)
			b.WriteByte('`')
		}
	case "sup":
		txt := strings.TrimSpace(renderInlineNode(n))
		if txt != "" {
			b.WriteString("^")
			b.WriteString(txt)
		}
	case "sub":
		txt := strings.TrimSpace(renderInlineNode(n))
		if txt != "" {
			b.WriteString("_")
			b.WriteString(txt)
		}
	case "span":
		// Ensure ltx_tag (section numbers like "3") is separated from the heading title.
		if hasClass(n, "ltx_tag") {
			txt := strings.TrimSpace(plainNodeText(n))
			if txt != "" {
				b.WriteString(txt)
				b.WriteByte(' ')
			}
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			writeInlineNode(b, c)
		}
	default:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			writeInlineNode(b, c)
		}
	}
}

func renderMathNode(n *html.Node) string {
	alt := strings.TrimSpace(getAttr(n, "alttext"))
	if alt == "" {
		alt = findMathTexAnnotation(n)
	}
	displayBlock := strings.EqualFold(strings.TrimSpace(getAttr(n, "display")), "block")
	if alt != "" {
		if displayBlock {
			return "\n$$\n" + alt + "\n$$\n"
		}
		return "$" + alt + "$"
	}
	txt := collapseInlineWhitespace(plainMathFallbackText(n))
	if txt == "" {
		return ""
	}
	if displayBlock {
		return "\n$$\n" + txt + "\n$$\n"
	}
	return txt
}

func findMathTexAnnotation(n *html.Node) string {
	var found string
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		if found != "" || cur == nil {
			return
		}
		if cur.Type == html.ElementNode && cur.Data == "annotation" {
			enc := strings.ToLower(getAttr(cur, "encoding"))
			if strings.Contains(enc, "tex") {
				found = strings.TrimSpace(plainNodeText(cur))
				return
			}
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return found
}

func plainMathFallbackText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		if cur == nil {
			return
		}
		if cur.Type == html.ElementNode && (cur.Data == "annotation" || cur.Data == "annotation-xml") {
			return
		}
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
			return
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

func renderHTMLTable(table *html.Node) string {
	var rows [][]string
	var walkRows func(*html.Node)
	walkRows = func(cur *html.Node) {
		if cur == nil || shouldSkipHTMLNode(cur) {
			return
		}
		if cur.Type == html.ElementNode && cur.Data == "tr" {
			var cells []string
			for c := cur.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.ElementNode && (c.Data == "td" || c.Data == "th") {
					cell := strings.TrimSpace(collapseInlineWhitespace(renderInlineNode(c)))
					cell = strings.ReplaceAll(cell, "|", `\|`)
					cells = append(cells, cell)
				}
			}
			if len(cells) > 0 {
				rows = append(rows, cells)
			}
			return
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			// Avoid descending into nested tables as rows of the outer table.
			if c.Type == html.ElementNode && c.Data == "table" {
				continue
			}
			walkRows(c)
		}
	}
	walkRows(table)
	return formatMarkdownTable(rows)
}

func formatMarkdownTable(rows [][]string) string {
	if len(rows) == 0 {
		return ""
	}
	cols := 0
	for _, r := range rows {
		if len(r) > cols {
			cols = len(r)
		}
	}
	if cols == 0 {
		return ""
	}
	var b strings.Builder
	writeRow := func(r []string) {
		b.WriteString("| ")
		for i := range cols {
			if i > 0 {
				b.WriteString(" | ")
			}
			if i < len(r) {
				b.WriteString(r[i])
			}
		}
		b.WriteString(" |\n")
	}
	writeRow(rows[0])
	b.WriteByte('|')
	for range cols {
		b.WriteString(" --- |")
	}
	b.WriteByte('\n')
	for _, r := range rows[1:] {
		writeRow(r)
	}
	return strings.TrimRight(b.String(), "\n")
}

func plainNodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		if cur == nil {
			return
		}
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
			return
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func hasClass(n *html.Node, want string) bool {
	cls := getAttr(n, "class")
	if cls == "" {
		return false
	}
	for _, part := range strings.Fields(cls) {
		if strings.EqualFold(part, want) {
			return true
		}
	}
	return false
}

func collapseInlineWhitespace(s string) string {
	return inlineSpaceRe.ReplaceAllString(s, " ")
}

func cleanMarkdownSpacing(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	joined := strings.Join(lines, "\n")
	joined = multiNewlineRe.ReplaceAllString(joined, "\n\n")
	return strings.TrimSpace(joined)
}
