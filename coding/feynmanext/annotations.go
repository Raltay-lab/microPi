package feynmanext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/coding/extension"
)

const (
	paperAnnotateToolName        = "paper_annotate"
	paperListAnnotationsToolName = "paper_list_annotations"
)

var (
	annotationsMu sync.Mutex

	arxivNewIDRe = regexp.MustCompile(`^\d{4}\.\d{4,5}$`)
	arxivOldIDRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9-]*(?:\.[a-zA-Z-]+)?/\d{7}$`)
	arxivVerRe   = regexp.MustCompile(`(?i)v\d+$`)
	doiBodyRe    = regexp.MustCompile(`^10\.\d{4,9}/\S+$`)

	paperAnnotateParamsSchema = json.RawMessage(`{
		"type": "object",
		"properties": {
			"paper": {
				"type": "string",
				"description": "Paper identifier: arXiv ID, arXiv/ar5iv/alphaXiv URL, DOI, or URL."
			},
			"note": {
				"type": "string",
				"description": "Annotation text to save for this paper."
			},
			"clear": {
				"type": "boolean",
				"description": "If true, remove the saved annotation for this paper."
			}
		},
		"required": ["paper"],
		"additionalProperties": false
	}`)

	paperListAnnotationsParamsSchema = json.RawMessage(`{
		"type": "object",
		"properties": {},
		"additionalProperties": false
	}`)
)

// annotationEntry stores a persistent user research note keyed by a canonical paper/source ID.
type annotationEntry struct {
	ID        string `json:"id"`
	Note      string `json:"note"`
	UpdatedAt string `json:"updatedAt"`
}

type annotationStore struct {
	Version     int                        `json:"version"`
	Annotations map[string]annotationEntry `json:"annotations"`
}

func annotationsPath() string {
	return filepath.Join(StateDir(), "annotations.json")
}

// canonicalizePaperID normalizes arXiv IDs (new & old formats), arXiv/ar5iv/alphaXiv URLs,
// DOIs, and general HTTP/HTTPS URLs into stable keys for local annotation persistence.
func canonicalizePaperID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("paper identifier is required")
	}

	if id, ok := normalizeArxivAnnotationID(s); ok {
		return id, nil
	}
	if doi, ok := normalizeDOIAnnotationID(s); ok {
		return doi, nil
	}
	if u, err := url.Parse(s); err == nil && (strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) && u.Host != "" {
		u.Scheme = strings.ToLower(u.Scheme)
		u.Host = strings.ToLower(u.Host)
		u.Fragment = ""
		if u.Path != "" && u.Path != "/" {
			u.Path = strings.TrimRight(u.Path, "/")
		}
		return u.String(), nil
	}

	return s, nil
}

func normalizeArxivAnnotationID(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}

	// Handle arXiv / ar5iv / alphaXiv URLs only on recognized hosts.
	if u, err := url.Parse(s); err == nil && (strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) && u.Host != "" {
		host := strings.ToLower(u.Hostname())
		if !isArxivLikeHost(host) {
			return "", false
		}
		p := u.Path
		matched := false
		for _, prefix := range []string{"/abs/", "/pdf/", "/html/", "/overview/", "/e-print/", "/src/"} {
			if strings.HasPrefix(strings.ToLower(p), prefix) {
				s = p[len(prefix):]
				matched = true
				break
			}
		}
		if !matched {
			return "", false
		}
	} else {
		// Strip case-insensitive "arXiv:" prefix.
		if len(s) >= 6 && strings.EqualFold(s[:6], "arxiv:") {
			s = strings.TrimSpace(s[6:])
		}
		if idx := strings.IndexAny(s, "?#"); idx >= 0 {
			s = s[:idx]
		}
	}

	s = strings.Trim(s, "/")
	if len(s) >= 4 && strings.EqualFold(s[len(s)-4:], ".pdf") {
		s = s[:len(s)-4]
	}
	s = arxivVerRe.ReplaceAllString(s, "")

	if arxivNewIDRe.MatchString(s) {
		return s, true
	}
	if arxivOldIDRe.MatchString(s) {
		return s, true
	}
	return "", false
}

func isArxivLikeHost(host string) bool {
	switch host {
	case "arxiv.org", "www.arxiv.org", "export.arxiv.org",
		"ar5iv.labs.arxiv.org", "ar5iv.org",
		"alphaxiv.org", "www.alphaxiv.org":
		return true
	default:
		return false
	}
}

func normalizeDOIAnnotationID(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "https://doi.org/"):
		s = s[len("https://doi.org/"):]
	case strings.HasPrefix(lower, "http://doi.org/"):
		s = s[len("http://doi.org/"):]
	case strings.HasPrefix(lower, "https://dx.doi.org/"):
		s = s[len("https://dx.doi.org/"):]
	case strings.HasPrefix(lower, "http://dx.doi.org/"):
		s = s[len("http://dx.doi.org/"):]
	case strings.HasPrefix(lower, "doi:"):
		s = strings.TrimSpace(s[len("doi:"):])
	}
	if idx := strings.IndexAny(s, "?#"); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimRight(strings.TrimSpace(s), "/")
	if !doiBodyRe.MatchString(s) {
		return "", false
	}
	return "doi:" + strings.ToLower(s), true
}

func readAnnotationStoreLocked() (annotationStore, error) {
	store := annotationStore{
		Version:     1,
		Annotations: make(map[string]annotationEntry),
	}
	raw, err := os.ReadFile(annotationsPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return store, nil
		}
		return store, fmt.Errorf("read annotations: %w", err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return store, nil
	}
	if err := json.Unmarshal(raw, &store); err != nil {
		return annotationStore{}, fmt.Errorf("parse annotations.json: %w", err)
	}
	if store.Version == 0 {
		store.Version = 1
	}
	if store.Annotations == nil {
		store.Annotations = make(map[string]annotationEntry)
	}
	return store, nil
}

func writeAnnotationStoreLocked(store annotationStore) error {
	if store.Version == 0 {
		store.Version = 1
	}
	if store.Annotations == nil {
		store.Annotations = make(map[string]annotationEntry)
	}
	raw, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(annotationsPath(), append(raw, '\n'), 0o600)
}

// lookupAnnotation retrieves the saved local annotation for paper, if one exists.
// Used by Slice 4 (paper_read) to attach local notes when reading papers.
func lookupAnnotation(paper string) (annotationEntry, bool) {
	id, err := canonicalizePaperID(paper)
	if err != nil {
		return annotationEntry{}, false
	}
	annotationsMu.Lock()
	defer annotationsMu.Unlock()
	store, err := readAnnotationStoreLocked()
	if err != nil {
		return annotationEntry{}, false
	}
	entry, ok := store.Annotations[id]
	return entry, ok
}

func (e *feynmanExt) annotationTools() []extension.ToolDefinition {
	return []extension.ToolDefinition{
		{
			Name:          paperAnnotateToolName,
			Label:         "Paper Annotate",
			Description:   "Save, update, or clear a local research annotation for a paper (arXiv ID, arXiv/ar5iv/alphaXiv URL, DOI, or URL) persisted in ~/.micropi/state/feynman/annotations.json.",
			PromptSnippet: "Save or clear a persistent local research note attached to a paper ID, DOI, or URL.",
			Parameters:    paperAnnotateParamsSchema,
			ExecutionMode: "sequential",
			DefaultActive: new(false),
			Execute: func(_ context.Context, _ string, raw json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
				return e.executePaperAnnotate(raw)
			},
		},
		{
			Name:          paperListAnnotationsToolName,
			Label:         "Paper List Annotations",
			Description:   "List all locally saved paper annotations from ~/.micropi/state/feynman/annotations.json.",
			PromptSnippet: "List locally saved paper annotations.",
			Parameters:    paperListAnnotationsParamsSchema,
			ExecutionMode: "parallel",
			DefaultActive: new(false),
			Annotations:   &extension.ToolAnnotations{ReadOnlyHint: new(true)},
			Execute: func(_ context.Context, _ string, _ json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
				return executePaperListAnnotations()
			},
		},
	}
}

func (e *feynmanExt) executePaperAnnotate(raw json.RawMessage) (extension.AgentToolResult, error) {
	var in struct {
		Paper string `json:"paper"`
		Note  string `json:"note"`
		Clear bool   `json:"clear"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return extension.AgentToolResult{}, fmt.Errorf("invalid paper_annotate arguments: %w", err)
	}
	paperID, err := canonicalizePaperID(in.Paper)
	if err != nil {
		return extension.AgentToolResult{}, err
	}

	annotationsMu.Lock()
	defer annotationsMu.Unlock()

	store, err := readAnnotationStoreLocked()
	if err != nil {
		return extension.AgentToolResult{}, err
	}

	if in.Clear {
		if _, exists := store.Annotations[paperID]; !exists {
			return jsonToolResult(map[string]any{
				"status":  "not_found",
				"paperId": paperID,
			})
		}
		delete(store.Annotations, paperID)
		if err := writeAnnotationStoreLocked(store); err != nil {
			return extension.AgentToolResult{}, err
		}
		return jsonToolResult(map[string]any{
			"status":  "cleared",
			"paperId": paperID,
		})
	}

	note := strings.TrimSpace(in.Note)
	if note == "" {
		return extension.AgentToolResult{}, errors.New("Provide either note or clear=true.")
	}

	entry := annotationEntry{
		ID:        paperID,
		Note:      note,
		UpdatedAt: e.now().UTC().Format(time.RFC3339),
	}
	store.Annotations[paperID] = entry
	if err := writeAnnotationStoreLocked(store); err != nil {
		return extension.AgentToolResult{}, err
	}

	return jsonToolResult(map[string]any{
		"status":     "saved",
		"annotation": entry,
	})
}

func executePaperListAnnotations() (extension.AgentToolResult, error) {
	annotationsMu.Lock()
	defer annotationsMu.Unlock()

	store, err := readAnnotationStoreLocked()
	if err != nil {
		return extension.AgentToolResult{}, err
	}

	list := make([]annotationEntry, 0, len(store.Annotations))
	for _, entry := range store.Annotations {
		list = append(list, entry)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].UpdatedAt != list[j].UpdatedAt {
			return list[i].UpdatedAt > list[j].UpdatedAt
		}
		return list[i].ID < list[j].ID
	})

	return jsonToolResult(map[string]any{
		"total":       len(list),
		"annotations": list,
	})
}
