// Package feynmanext provides microPi's opt-in built-in scientific research extension (`builtin:feynman`).
//
// When disabled (the default), only the `/feynman` slash command is registered and zero tools,
// workflow commands, prompt hooks, resources, or workspace directories are created.
package feynmanext

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/internal/codingagent"
)

const (
	// DefaultOutputDir is the default deliverable root relative to the workspace.
	DefaultOutputDir = "."
	// DefaultMaxSettleNudges caps bounded OnAgentBeforeSettle verification nudges per workflow run.
	DefaultMaxSettleNudges = 3
	// DefaultWebFetchMaxChars is the default character cap for web_fetch responses.
	DefaultWebFetchMaxChars = 24000

	// EnvEnabled overrides Settings.Enabled (`on|off|1|0|true|false`).
	EnvEnabled = "MICROPI_FEYNMAN"
	// EnvOutputDir overrides Settings.OutputDir.
	EnvOutputDir = "MICROPI_FEYNMAN_DIR"
)

// Settings holds persisted configuration for `builtin:feynman` (`<agentDir>/feynman.json`).
type Settings struct {
	Enabled          bool   `json:"enabled"`
	OutputDir        string `json:"outputDir,omitempty"`
	MaxSettleNudges  int    `json:"maxSettleNudges,omitempty"`
	WebFetchMaxChars int    `json:"webFetchMaxChars,omitempty"`
}

var (
	dirMu             sync.RWMutex
	agentDirFn        = codingagent.ResolveAgentDir
	agentDirCustomSet bool
	stateDirFn        func() string
)

// SetAgentDir overrides the agent directory resolver (used by tests).
// Passing nil restores codingagent.ResolveAgentDir.
func SetAgentDir(fn func() (string, error)) {
	dirMu.Lock()
	defer dirMu.Unlock()
	if fn == nil {
		agentDirFn = codingagent.ResolveAgentDir
		agentDirCustomSet = false
		return
	}
	agentDirFn = fn
	agentDirCustomSet = true
}

// SetStateDir overrides the persistent state directory resolver (used by tests).
// Passing nil restores the default behavior (`~/.micropi/state/feynman`, or `<agentDir>/state/feynman`
// when SetAgentDir is active).
func SetStateDir(fn func() string) {
	dirMu.Lock()
	defer dirMu.Unlock()
	stateDirFn = fn
}

// AgentDir returns the active agent configuration directory.
func AgentDir() string {
	dirMu.RLock()
	fn := agentDirFn
	dirMu.RUnlock()
	if fn != nil {
		if dir, err := fn(); err == nil && dir != "" {
			return dir
		}
	}
	return codingagent.DefaultAgentDir()
}

// SettingsPath returns the path to `feynman.json` inside the active agent directory.
func SettingsPath() string {
	return filepath.Join(AgentDir(), "feynman.json")
}

// StateDir returns the persistent state directory for Feynman (`~/.micropi/state/feynman`).
// When SetAgentDir is overridden in tests without SetStateDir, state stays isolated inside that temp agent directory.
func StateDir() string {
	dirMu.RLock()
	sfn := stateDirFn
	afn := agentDirFn
	customAgent := agentDirCustomSet
	dirMu.RUnlock()
	if sfn != nil {
		if dir := strings.TrimSpace(sfn()); dir != "" {
			return dir
		}
	}
	if customAgent && afn != nil {
		if dir, err := afn(); err == nil && dir != "" {
			return filepath.Join(dir, "state", ExtensionName)
		}
	}
	return codingagent.StateDir(ExtensionName)
}

// DefaultSettings returns the default opt-in configuration for `builtin:feynman`.
func DefaultSettings() Settings {
	return Settings{
		Enabled:          false,
		OutputDir:        DefaultOutputDir,
		MaxSettleNudges:  DefaultMaxSettleNudges,
		WebFetchMaxChars: DefaultWebFetchMaxChars,
	}
}

// LoadSettings reads `feynman.json` and applies `MICROPI_FEYNMAN` and `MICROPI_FEYNMAN_DIR` environment overrides.
func LoadSettings() Settings {
	s := DefaultSettings()
	if raw, err := os.ReadFile(SettingsPath()); err == nil {
		var disk Settings
		if json.Unmarshal(raw, &disk) == nil {
			s.Enabled = disk.Enabled
			if dir := strings.TrimSpace(disk.OutputDir); dir != "" {
				s.OutputDir = dir
			}
			if disk.MaxSettleNudges > 0 {
				s.MaxSettleNudges = disk.MaxSettleNudges
			}
			if disk.WebFetchMaxChars > 0 {
				s.WebFetchMaxChars = disk.WebFetchMaxChars
			}
		}
	}
	if env := strings.TrimSpace(os.Getenv(EnvOutputDir)); env != "" {
		s.OutputDir = env
	}
	if env := strings.ToLower(strings.TrimSpace(os.Getenv(EnvEnabled))); env != "" {
		switch env {
		case "1", "true", "on", "yes", "enabled":
			s.Enabled = true
		case "0", "false", "off", "no", "disabled":
			s.Enabled = false
		}
	}
	return s
}

// IsEnabled reports whether `builtin:feynman` is enabled via environment override or `feynman.json`.
func IsEnabled() bool {
	return LoadSettings().Enabled
}

// SaveSettings writes Settings atomically with `0600` permissions to `feynman.json`.
func SaveSettings(s Settings) error {
	if strings.TrimSpace(s.OutputDir) == "" {
		s.OutputDir = DefaultOutputDir
	}
	if s.MaxSettleNudges <= 0 {
		s.MaxSettleNudges = DefaultMaxSettleNudges
	}
	if s.WebFetchMaxChars <= 0 {
		s.WebFetchMaxChars = DefaultWebFetchMaxChars
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(SettingsPath(), append(raw, '\n'), 0o600)
}

// ResolveOutputDir resolves Settings.OutputDir against cwd, expanding a leading tilde when present.
func ResolveOutputDir(cwd string, s Settings) string {
	dir := strings.TrimSpace(s.OutputDir)
	if dir == "" || dir == "." {
		if cwd != "" {
			return filepath.Clean(cwd)
		}
		return "."
	}
	dir = codingagent.ExpandTildePath(dir)
	if filepath.IsAbs(dir) {
		return filepath.Clean(dir)
	}
	if cwd == "" {
		return filepath.Clean(dir)
	}
	return filepath.Clean(filepath.Join(cwd, dir))
}

// writeFileAtomic creates parent directories and atomically writes data with perm (e.g., 0o600).
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), time.Now().UnixNano())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
