package feynmanext

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

const (
	docxMaxZipBytes = 32 << 20 // 32 MiB max input .docx/.docm archive
	docxMaxXMLBytes = 16 << 20 // 16 MiB max decompressed word/document.xml
)

// readLocalDocxFile extracts paragraphs and tables from a local .docx or .docm file using Go stdlib.
func readLocalDocxFile(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%q is a directory, not a DOCX file", path)
	}
	data, err := readFileBounded(path, docxMaxZipBytes+1)
	if err != nil {
		return "", err
	}
	if len(data) > docxMaxZipBytes {
		return "", fmt.Errorf("DOCX file exceeds %d byte safety limit", docxMaxZipBytes)
	}
	return extractDocxBytes(data)
}

// extractDocxBytes parses word/document.xml from raw .docx/.docm bytes into structured Markdown.
func extractDocxBytes(data []byte) (string, error) {
	if len(data) == 0 {
		return "", errors.New("empty DOCX payload")
	}
	if len(data) > docxMaxZipBytes {
		return "", fmt.Errorf("DOCX payload exceeds %d byte safety limit", docxMaxZipBytes)
	}

	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("open DOCX zip archive: %w", err)
	}

	var docEntry *zip.File
	for _, f := range zr.File {
		if f.Name == "word/document.xml" {
			docEntry = f
			break
		}
		if docEntry == nil && strings.EqualFold(f.Name, "word/document.xml") {
			docEntry = f
		}
	}
	if docEntry == nil {
		return "", errors.New("DOCX archive is missing word/document.xml")
	}

	rc, err := docEntry.Open()
	if err != nil {
		return "", fmt.Errorf("open word/document.xml: %w", err)
	}
	defer func() { _ = rc.Close() }()

	xmlBytes, err := io.ReadAll(io.LimitReader(rc, docxMaxXMLBytes+1))
	if err != nil {
		return "", fmt.Errorf("read word/document.xml: %w", err)
	}
	if len(xmlBytes) > docxMaxXMLBytes {
		return "", fmt.Errorf("word/document.xml exceeds %d byte decompression limit", docxMaxXMLBytes)
	}

	return parseWordDocumentXML(xmlBytes)
}

func parseWordDocumentXML(xmlBytes []byte) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(xmlBytes))
	var blocks []string

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("parse word/document.xml: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "p":
			p, err := parseWordParagraph(dec, true)
			if err != nil {
				return "", err
			}
			blocks = append(blocks, p)
		case "tbl":
			tbl, err := parseWordTable(dec)
			if err != nil {
				return "", err
			}
			if tbl != "" {
				blocks = append(blocks, tbl)
			}
		}
	}

	joined := strings.Join(blocks, "\n")
	joined = multiNewlineRe.ReplaceAllString(joined, "\n\n")
	return strings.TrimSpace(joined), nil
}

func parseWordParagraph(dec *xml.Decoder, allowHeading bool) (string, error) {
	var b strings.Builder
	headingLevel := 0
	depth := 1
	inText := false
	skipDepth := 0

	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return "", fmt.Errorf("parse DOCX paragraph: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if skipDepth > 0 {
				skipDepth++
				continue
			}
			switch t.Name.Local {
			case "del", "instrText":
				skipDepth = 1
			case "pStyle":
				if headingLevel == 0 {
					headingLevel = detectDocxHeadingLevel(xmlAttrVal(t.Attr, "val"))
				}
			case "t":
				inText = true
			case "tab":
				b.WriteByte('\t')
			case "br", "cr":
				b.WriteByte('\n')
			}
		case xml.EndElement:
			depth--
			if skipDepth > 0 {
				skipDepth--
				continue
			}
			if t.Name.Local == "t" {
				inText = false
			}
		case xml.CharData:
			if inText && skipDepth == 0 {
				b.Write(t)
			}
		}
	}

	text := strings.TrimSpace(b.String())
	if text == "" {
		return "", nil
	}
	if allowHeading && headingLevel > 0 {
		return "\n" + strings.Repeat("#", headingLevel) + " " + text + "\n", nil
	}
	return text, nil
}

func parseWordTable(dec *xml.Decoder) (string, error) {
	var rows [][]string
	var curRow []string
	var curCellParts []string
	rowDepth := 0
	cellDepth := 0
	depth := 1

	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return "", fmt.Errorf("parse DOCX table: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			switch t.Name.Local {
			case "tr":
				if rowDepth == 0 {
					rowDepth = depth
					curRow = nil
				}
			case "tc":
				if rowDepth > 0 && cellDepth == 0 {
					cellDepth = depth
					curCellParts = nil
				}
			case "p":
				if cellDepth > 0 {
					// parseWordParagraph consumes matching </w:p>, so decrement depth after it returns.
					p, err := parseWordParagraph(dec, false)
					if err != nil {
						return "", err
					}
					depth--
					p = strings.TrimSpace(p)
					if p != "" {
						curCellParts = append(curCellParts, collapseInlineWhitespace(p))
					}
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "tc":
				if cellDepth > 0 && depth == cellDepth {
					cell := strings.Join(curCellParts, " ")
					cell = strings.ReplaceAll(cell, "|", `\|`)
					curRow = append(curRow, cell)
					cellDepth = 0
					curCellParts = nil
				}
			case "tr":
				if rowDepth > 0 && depth == rowDepth {
					if len(curRow) > 0 {
						rows = append(rows, curRow)
					}
					rowDepth = 0
					curRow = nil
				}
			}
			depth--
		}
	}

	md := formatMarkdownTable(rows)
	if md == "" {
		return "", nil
	}
	return "\n" + md + "\n", nil
}

func detectDocxHeadingLevel(styleVal string) int {
	s := strings.ToLower(strings.TrimSpace(styleVal))
	if s == "title" {
		return 1
	}
	for _, prefix := range []string{"heading", "heading "} {
		if rest, ok := strings.CutPrefix(s, prefix); ok {
			n, err := strconv.Atoi(strings.TrimSpace(rest))
			if err == nil && n >= 1 && n <= 6 {
				return n
			}
		}
	}
	return 0
}

func xmlAttrVal(attrs []xml.Attr, localName string) string {
	for _, a := range attrs {
		if strings.EqualFold(a.Name.Local, localName) {
			return a.Value
		}
	}
	return ""
}
