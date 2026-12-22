package feynmanext

import (
	"regexp"
	"strings"
)

// Ported from Feynman extensions/research-tools/alpha-sections.ts (including 79aee3d subsection preservation).

var (
	sectionAliasOrder = []string{
		"abstract",
		"introduction",
		"methodology",
		"experiments",
		"results",
		"discussion",
		"limitations",
		"conclusion",
	}

	sectionAliases = map[string][]string{
		"abstract":     {"abstract", "summary", "overview"},
		"introduction": {"introduction", "background", "motivation"},
		"methodology":  {"methodology", "methods", "approach", "method"},
		"experiments":  {"experiments", "experimental setup", "evaluation setup", "setup"},
		"results":      {"results", "findings", "performance"},
		"discussion":   {"discussion", "analysis", "interpretation"},
		"limitations":  {"limitations", "limit", "weaknesses"},
		"conclusion":   {"conclusion", "conclusions", "closing"},
	}

	sectionHeadingLineRe   = regexp.MustCompile(`^\s*(?:#{1,6}\s*)?(?:[0-9]+(?:\.[0-9]+)*\s+)?[A-Za-z][A-Za-z\s\-/]{2,80}:?\s*$`)
	sectionEndMatterRe     = regexp.MustCompile(`(?i)^(?:references|bibliography|acknowledg(?:e)?ments|appendi(?:ces|x)(?: [a-z])?):?$`)
	sectionLeadingHashRe   = regexp.MustCompile(`^[#\s]+`)
	sectionLeadingNumRe    = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*\s+`)
	sectionNonAlphaSpaceRe = regexp.MustCompile(`[^a-z\s]`)
	sectionSpacesRe        = regexp.MustCompile(`\s+`)
	sectionFenceRe         = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
	sectionATXRe           = regexp.MustCompile(`^ {0,3}(#{1,6})(?:[ \t]+|$)`)
	sectionUnmarkedNumRe   = regexp.MustCompile(`^\s*\d+\s+[A-Z]`)
)

// paperSectionsResult holds canonical requested, selected, and missing paper sections.
type paperSectionsResult struct {
	Requested []string          `json:"requested"`
	Selected  map[string]string `json:"selected"`
	Missing   []string          `json:"missing"`
}

// normalizeSectionToken mirrors Feynman's alpha-sections normalizeToken, intentionally
// stripping digits and punctuation via [^a-z\s] so headings such as "## 3. Results" match "results".
func normalizeSectionToken(value string) string {
	s := strings.ToLower(strings.TrimSpace(value))
	s = sectionLeadingHashRe.ReplaceAllString(s, "")
	s = sectionLeadingNumRe.ReplaceAllString(s, "")
	s = sectionNonAlphaSpaceRe.ReplaceAllString(s, " ")
	s = sectionSpacesRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func canonicalizeSection(value string) string {
	token := normalizeSectionToken(value)
	if token == "" {
		return ""
	}
	for _, canonical := range sectionAliasOrder {
		for _, alias := range sectionAliases[canonical] {
			if alias == token {
				return canonical
			}
		}
	}
	return ""
}

func normalizeRequestedSections(section string, sections []string) []string {
	seen := make(map[string]struct{})
	var requested []string
	add := func(raw string) {
		canon := canonicalizeSection(raw)
		if canon == "" {
			return
		}
		if _, ok := seen[canon]; ok {
			return
		}
		seen[canon] = struct{}{}
		requested = append(requested, canon)
	}
	if section != "" {
		add(section)
	}
	for _, s := range sections {
		add(s)
	}
	return requested
}

// extractPaperSections extracts canonical sections from Markdown or plain text while
// preserving Markdown subsections and fenced code blocks until the next peer or end-matter heading.
func extractPaperSections(content, section string, sections []string) paperSectionsResult {
	requested := normalizeRequestedSections(section, sections)
	if len(requested) == 0 {
		return paperSectionsResult{
			Requested: nil,
			Selected:  map[string]string{},
			Missing:   nil,
		}
	}

	requestedSet := make(map[string]bool, len(requested))
	for _, name := range requested {
		requestedSet[name] = true
	}

	type activeSection struct {
		section string
		depth   int
		lines   *[]string
	}

	buffers := make(map[string]*[]string, len(requested))
	var active *activeSection
	var fence string

	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		marker := sectionFenceRe.FindStringSubmatch(line)
		if fence != "" || marker != nil {
			if active != nil {
				*active.lines = append(*active.lines, line)
			}
			if fence != "" {
				if marker != nil && strings.HasPrefix(marker[1], fence) && strings.TrimSpace(marker[2]) == "" {
					fence = ""
				}
			} else if marker != nil && (strings.HasPrefix(marker[1], "~") || !strings.Contains(marker[2], "`")) {
				fence = marker[1]
			}
			continue
		}

		depth := 0
		if m := sectionATXRe.FindStringSubmatch(line); m != nil {
			depth = len(m[1])
		}
		sec := canonicalizeSection(line)

		if active != nil && active.depth > 0 {
			// Converters can mix ATX headings with plain or differently nested peer sections.
			otherSection := sec != "" && sec != active.section
			var isBody bool
			if depth == 0 {
				isPeerOrEnd := sectionHeadingLineRe.MatchString(line) &&
					(otherSection || sectionUnmarkedNumRe.MatchString(line) || sectionEndMatterRe.MatchString(strings.TrimSpace(line)))
				isBody = !isPeerOrEnd
			} else {
				isBody = depth > active.depth && !otherSection
			}
			if isBody {
				*active.lines = append(*active.lines, line)
				continue
			}
			active = nil
		}

		switch {
		case sec != "" && requestedSet[sec]:
			buf := buffers[sec]
			if buf == nil {
				lines := make([]string, 0, 16)
				buf = &lines
				buffers[sec] = buf
			}
			active = &activeSection{
				section: sec,
				depth:   depth,
				lines:   buf,
			}
		case active != nil && sectionHeadingLineRe.MatchString(line):
			active = nil
		case active != nil:
			*active.lines = append(*active.lines, line)
		}
	}

	selected := make(map[string]string, len(requested))
	var missing []string
	for _, sec := range requested {
		buf := buffers[sec]
		if buf == nil {
			missing = append(missing, sec)
			continue
		}
		body := strings.TrimSpace(strings.Join(*buf, "\n"))
		if body == "" {
			missing = append(missing, sec)
			continue
		}
		selected[sec] = body
	}

	return paperSectionsResult{
		Requested: requested,
		Selected:  selected,
		Missing:   missing,
	}
}
