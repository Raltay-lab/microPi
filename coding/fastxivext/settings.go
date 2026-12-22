package fastxivext

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/MichaelKinsy/PiG/internal/codingagent"
)

const (
	// DefaultPrior is FastXiV's default citation prior weight.
	DefaultPrior = 0.2
	// DefaultPool is the number of top text matches re-ranked when citations are loaded.
	DefaultPool = 200
)

// Settings holds persisted FastXiV configuration (`~/.micropi/fastxiv.json`).
type Settings struct {
	Enabled    bool     `json:"enabled"`
	DataDir    string   `json:"dataDir,omitempty"`
	Categories []string `json:"categories,omitempty"`
	Prior      *float64 `json:"prior,omitempty"`
	Pool       int      `json:"pool,omitempty"`
}

var (
	agentDirMu sync.RWMutex
	agentDirFn = codingagent.ResolveAgentDir
)

// SetAgentDir overrides the agent directory resolver (used by tests).
func SetAgentDir(fn func() (string, error)) {
	agentDirMu.Lock()
	defer agentDirMu.Unlock()
	if fn == nil {
		agentDirFn = codingagent.ResolveAgentDir
	} else {
		agentDirFn = fn
	}
}

// SettingsPath returns the path to `fastxiv.json` inside the active agent config directory.
func SettingsPath() string {
	agentDirMu.RLock()
	fn := agentDirFn
	agentDirMu.RUnlock()
	if fn != nil {
		if dir, err := fn(); err == nil && dir != "" {
			return filepath.Join(dir, "fastxiv.json")
		}
	}
	return filepath.Join(codingagent.DefaultAgentDir(), "fastxiv.json")
}

// DefaultDataDir returns `~/.local/share/fastxiv` (matching FastXiV's default layout).
func DefaultDataDir() string {
	if env := strings.TrimSpace(os.Getenv("FASTXIV_DATA")); env != "" {
		return env
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "fastxiv")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "share", "fastxiv")
	}
	return filepath.Join(codingagent.StateDir("fastxiv"))
}

// DefaultSettings returns the default opt-in FastXiV configuration.
func DefaultSettings() Settings {
	prior := DefaultPrior
	return Settings{
		Enabled:    false,
		DataDir:    DefaultDataDir(),
		Categories: slices.Clone(DefaultCategories),
		Prior:      &prior,
		Pool:       DefaultPool,
	}
}

// LoadSettings loads `fastxiv.json` and applies `MICROPI_FASTXIV`, `FASTXIV_DATA`, and `FASTXIV_CATEGORIES` overrides.
func LoadSettings() Settings {
	s := DefaultSettings()
	if raw, err := os.ReadFile(SettingsPath()); err == nil {
		var disk Settings
		if json.Unmarshal(raw, &disk) == nil {
			s.Enabled = disk.Enabled
			if strings.TrimSpace(disk.DataDir) != "" {
				s.DataDir = strings.TrimSpace(disk.DataDir)
			}
			if len(disk.Categories) > 0 {
				s.Categories = slices.Clone(disk.Categories)
			}
			if disk.Prior != nil {
				v := *disk.Prior
				s.Prior = &v
			}
			if disk.Pool > 0 {
				s.Pool = disk.Pool
			}
		}
	}
	if env := strings.TrimSpace(os.Getenv("FASTXIV_DATA")); env != "" {
		s.DataDir = env
	}
	if env := strings.TrimSpace(os.Getenv("FASTXIV_CATEGORIES")); env != "" {
		if parsed := ParseCategoryList(env); len(parsed) > 0 {
			s.Categories = parsed
		}
	}
	if env := strings.ToLower(strings.TrimSpace(os.Getenv("MICROPI_FASTXIV"))); env != "" {
		switch env {
		case "1", "true", "on", "yes", "enabled":
			s.Enabled = true
		case "0", "false", "off", "no", "disabled":
			s.Enabled = false
		}
	}
	return s
}

// IsEnabled reports whether `builtin:fastxiv` is enabled via env or `fastxiv.json`.
func IsEnabled() bool {
	return LoadSettings().Enabled
}

// SaveSettings persists Settings atomically to `fastxiv.json`.
func SaveSettings(s Settings) error {
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomicMode(SettingsPath(), append(raw, '\n'), 0o700, 0o600)
}
