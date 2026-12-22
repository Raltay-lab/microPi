package feynmanext

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/MichaelKinsy/PiG/coding"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

const (
	defaultSlugFallback = "research"
	maxSlugWords        = 5
	maxSlugLen          = 64
)

var (
	outputWalkDirs = []string{"papers", "outputs", "experiments", "notes"}
	outputExts     = map[string]struct{}{
		".md":   {},
		".tex":  {},
		".pdf":  {},
		".py":   {},
		".csv":  {},
		".json": {},
		".html": {},
		".txt":  {},
		".log":  {},
	}
	h1HeadingRe = regexp.MustCompile(`(?m)^#\s+(.+)`)
)

// ArtifactPaths describes Feynman's hybrid workspace layout:
//   - Intermediate scratch & workflow state live strictly out-of-repo under
//     <agentDir>/artifacts/<sessionID>/feynman/{plans,drafts,notes} + state.json.
//   - Final deliverables live under <outputDir>/{outputs,papers,notes} + notes/research-log.md
//     and are created lazily only when a workflow writes deliverables or `/feynman init` runs.
type ArtifactPaths struct {
	// Out-of-repo scratch & controller state paths.
	ScratchRoot string
	PlansDir    string
	DraftsDir   string
	NotesDir    string
	StateFile   string

	// Workspace deliverable paths (never created eagerly on session start).
	OutputRoot      string
	OutputsDir      string
	PapersDir       string
	WorkspaceNotes  string
	SessionLogsDir  string
	ResearchLogPath string
}

// ResolveArtifactPaths computes the hybrid scratch and deliverable paths for sess without creating directories.
func ResolveArtifactPaths(sess *coding.Session, s Settings) ArtifactPaths {
	agentDir := AgentDir()
	sessionID := "ephemeral"
	cwd := sessionCWD(sess)
	if sess != nil {
		if svcs := sess.Services(); svcs != nil && strings.TrimSpace(svcs.AgentDir()) != "" {
			agentDir = svcs.AgentDir()
		}
		if id := strings.TrimSpace(sess.ID()); id != "" {
			sessionID = id
		}
	}
	return ResolveArtifactPathsFor(agentDir, sessionID, cwd, s)
}

// ResolveArtifactPathsFor computes hybrid scratch and deliverable paths from explicit inputs without creating directories.
func ResolveArtifactPathsFor(agentDir, sessionID, cwd string, s Settings) ArtifactPaths {
	if strings.TrimSpace(agentDir) == "" {
		agentDir = AgentDir()
	}
	safeSessionID := sanitizeSessionIDSegment(sessionID)
	scratchRoot := filepath.Join(filepath.Clean(agentDir), "artifacts", safeSessionID, ExtensionName)

	outputRoot := ResolveOutputDir(cwd, s)
	workspaceNotes := filepath.Join(outputRoot, "notes")

	return ArtifactPaths{
		ScratchRoot:     scratchRoot,
		PlansDir:        filepath.Join(scratchRoot, "plans"),
		DraftsDir:       filepath.Join(scratchRoot, "drafts"),
		NotesDir:        filepath.Join(scratchRoot, "notes"),
		StateFile:       filepath.Join(scratchRoot, "state.json"),
		OutputRoot:      outputRoot,
		OutputsDir:      filepath.Join(outputRoot, "outputs"),
		PapersDir:       filepath.Join(outputRoot, "papers"),
		WorkspaceNotes:  workspaceNotes,
		SessionLogsDir:  filepath.Join(workspaceNotes, "session-logs"),
		ResearchLogPath: filepath.Join(workspaceNotes, "research-log.md"),
	}
}

// EnsureScratchDirs lazily creates the out-of-repo scratch directory tree (`0700`).
func (p ArtifactPaths) EnsureScratchDirs() error {
	for _, dir := range []string{p.ScratchRoot, p.PlansDir, p.DraftsDir, p.NotesDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create feynman scratch dir %s: %w", dir, err)
		}
	}
	return nil
}

// EnsureDeliverableDirs lazily creates the workspace deliverable directory tree (`0755`).
func (p ArtifactPaths) EnsureDeliverableDirs() error {
	for _, dir := range []string{p.OutputsDir, p.PapersDir, p.WorkspaceNotes, p.SessionLogsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create feynman deliverable dir %s: %w", dir, err)
		}
	}
	return nil
}

// OutputFile returns the canonical path for a deliverable file confined strictly inside OutputsDir.
func (p ArtifactPaths) OutputFile(name string) string {
	return confinedArtifactPath(p.OutputsDir, name)
}

// PaperFile returns the canonical path for a paper draft confined strictly inside PapersDir.
func (p ArtifactPaths) PaperFile(name string) string {
	return confinedArtifactPath(p.PapersDir, name)
}

// ScratchPlan returns the path for an intermediate plan file confined strictly inside PlansDir.
func (p ArtifactPaths) ScratchPlan(name string) string {
	return confinedArtifactPath(p.PlansDir, name)
}

// ScratchDraft returns the path for an intermediate draft/research note confined strictly inside DraftsDir.
func (p ArtifactPaths) ScratchDraft(name string) string {
	return confinedArtifactPath(p.DraftsDir, name)
}

// ScratchNote returns the path for an intermediate scratch note/chunk confined strictly inside NotesDir.
func (p ArtifactPaths) ScratchNote(name string) string {
	return confinedArtifactPath(p.NotesDir, name)
}

// confinedArtifactPath strips NUL and ASCII control bytes from name and confines the resolved path
// strictly within baseDir so traversal segments ("..") or absolute prefixes can never escape.
func confinedArtifactPath(baseDir, name string) string {
	cleanBase := filepath.Clean(baseDir)
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if r == '\\' {
			b.WriteByte('/')
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(b.String())), "/")
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		cleaned = defaultSlugFallback
	}
	joined := filepath.Join(cleanBase, filepath.FromSlash(cleaned))
	rel, err := filepath.Rel(cleanBase, joined)
	if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return filepath.Join(cleanBase, defaultSlugFallback)
	}
	return joined
}

func sanitizeSessionIDSegment(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "ephemeral"
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	cleaned := strings.Trim(b.String(), "-")
	if cleaned == "" {
		return "ephemeral"
	}
	return cleaned
}

// SlugifyTopic turns a free-form research topic into a filesystem-safe, lowercase,
// hyphenated slug of at most 5 words, stripping path traversal segments, slashes,
// null bytes, and punctuation. Falls back to "research" when no alphanumeric tokens remain.
func SlugifyTopic(topic string) string {
	// Replace every non-ASCII-alphanumeric rune with a space so traversal (".."),
	// slashes ("/", "\"), null bytes, and punctuation can never survive.
	var b strings.Builder
	b.Grow(len(topic))
	for _, r := range topic {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte(' ')
		}
	}
	words := strings.Fields(b.String())
	if len(words) == 0 {
		return defaultSlugFallback
	}
	if len(words) > maxSlugWords {
		words = words[:maxSlugWords]
	}
	slug := strings.Join(words, "-")
	if len(slug) > maxSlugLen {
		slug = strings.TrimRight(slug[:maxSlugLen], "-")
	}
	if slug == "" {
		return defaultSlugFallback
	}
	return slug
}

// outputArtifact represents one deliverable file discovered by `/feynman outputs`.
type outputArtifact struct {
	RelPath string
	AbsPath string
	Title   string
	Size    int64
	ModTime time.Time
}

func (e *feynmanExt) nonInteractiveOut() io.Writer {
	if e != nil && e.outputWriter != nil {
		return e.outputWriter
	}
	return os.Stdout
}

func formatEditorArtifactPath(cwd string, item outputArtifact) string {
	target := item.AbsPath
	if target == "" {
		return item.RelPath
	}
	if strings.TrimSpace(cwd) != "" {
		if rel, err := filepath.Rel(cwd, target); err == nil && rel != "" && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(target)
}

func (e *feynmanExt) handleOutputsCommand(ctx context.Context, sess *coding.Session) error {
	paths := ResolveArtifactPaths(sess, LoadSettings())
	items := collectOutputArtifacts(paths.OutputRoot)
	ui := getUI(ctx)
	if len(items) == 0 {
		const emptyMsg = "No artifacts found. Use /lit, /draft, /review, or /deepresearch to create some."
		if ui != nil {
			ui.Notify(emptyMsg, "info")
		} else {
			_, _ = fmt.Fprintln(e.nonInteractiveOut(), emptyMsg)
		}
		return nil
	}

	if ui == nil {
		_, _ = fmt.Fprintln(e.nonInteractiveOut(), formatOutputsList(items))
		return nil
	}

	cwd := sessionCWD(sess)
	labels := make([]string, len(items))
	labelToPath := make(map[string]string, len(items))
	for i, item := range items {
		label := formatArtifactLabel(item)
		labels[i] = label
		labelToPath[label] = formatEditorArtifactPath(cwd, item)
	}

	selected, err := ui.Select(ctx, fmt.Sprintf("Artifacts (%d)", len(items)), labels, extension.ExtensionUIDialogOptions{})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		ui.Notify(formatOutputsList(items), "info")
		return nil
	}
	if selected == "" {
		ui.Notify(formatOutputsList(items), "info")
		return nil
	}
	if editorPath, ok := labelToPath[selected]; ok {
		ui.SetEditorText("read " + editorPath)
	}
	return nil
}

// collectOutputArtifacts walks `<outputDir>/{papers,outputs,experiments,notes}` recursively,
// skipping missing directories and hidden dot-directories, and returns matching artifacts sorted
// by ModTime descending (newest first).
func collectOutputArtifacts(outputDir string) []outputArtifact {
	var items []outputArtifact
	for _, sub := range outputWalkDirs {
		root := filepath.Join(outputDir, sub)
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			continue
		}
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if d.IsDir() {
				if p != root && strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			ext := strings.ToLower(filepath.Ext(d.Name()))
			if _, ok := outputExts[ext]; !ok {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return nil
			}
			rel, err := filepath.Rel(outputDir, p)
			if err != nil {
				rel = p
			}
			items = append(items, outputArtifact{
				RelPath: filepath.ToSlash(rel),
				AbsPath: p,
				Title:   extractH1Title(p),
				Size:    fi.Size(),
				ModTime: fi.ModTime(),
			})
			return nil
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].ModTime.Equal(items[j].ModTime) {
			return items[i].ModTime.After(items[j].ModTime)
		}
		return items[i].RelPath < items[j].RelPath
	})
	return items
}

func extractH1Title(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 200)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return ""
	}
	match := h1HeadingRe.FindSubmatch(buf[:n])
	if len(match) < 2 {
		return ""
	}
	return strings.TrimSpace(string(match[1]))
}

func formatArtifactSize(size int64) string {
	if size < 1024 {
		return fmt.Sprintf("%dB", size)
	}
	if size < 1024*1024 {
		return fmt.Sprintf("%dKB", (size+512)/1024)
	}
	return fmt.Sprintf("%.1fMB", float64(size)/(1024*1024))
}

func formatArtifactLabel(item outputArtifact) string {
	sizeStr := formatArtifactSize(item.Size)
	if item.Title != "" {
		return fmt.Sprintf("%s -- %s  (%s)", item.RelPath, item.Title, sizeStr)
	}
	return fmt.Sprintf("%s  (%s)", item.RelPath, sizeStr)
}

func formatOutputsList(items []outputArtifact) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Artifacts (%d):", len(items))
	for _, item := range items {
		b.WriteByte('\n')
		b.WriteString("  ")
		b.WriteString(formatArtifactLabel(item))
	}
	return b.String()
}
