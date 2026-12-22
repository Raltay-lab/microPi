package feynmanext

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/MichaelKinsy/PiG/coding/extension"
)

//go:embed assets/skills/*/SKILL.md assets/themes/feynman.json
var embeddedResourcesFS embed.FS

var resourcesMu sync.Mutex

type embeddedResourceFile struct {
	embedPath string
	relPath   string
	data      []byte
}

// onResourcesDiscover materializes Feynman's embedded standalone skills and optional Everforest theme
// idempotently under `<stateDir>/resources/<hash[:16]>/` and returns their disk paths to the Session loader.
func (e *feynmanExt) onResourcesDiscover(_ context.Context, _ extension.ResourcesDiscoverEvent) (extension.ResourcesDiscoverResult, error) {
	if !IsEnabled() {
		return extension.ResourcesDiscoverResult{}, nil
	}
	skillPaths, themePaths, err := materializeEmbeddedResources()
	if err != nil {
		return extension.ResourcesDiscoverResult{}, err
	}
	return extension.ResourcesDiscoverResult{
		SkillPaths: skillPaths,
		ThemePaths: themePaths,
	}, nil
}

// materializeEmbeddedResources writes all embedded Feynman skills and the optional feynman theme
// into a content-addressed directory under StateDir()/resources/<sha256[:16]>, cleaning up stale
// sibling hash directories. Concurrent calls are serialized via resourcesMu.
func materializeEmbeddedResources() (skillPaths []string, themePaths []string, err error) {
	files, hashPrefix, err := collectEmbeddedResources()
	if err != nil {
		return nil, nil, err
	}

	resourcesMu.Lock()
	defer resourcesMu.Unlock()

	baseDir := filepath.Join(StateDir(), "resources")
	targetDir := filepath.Join(baseDir, hashPrefix)

	if !allMaterializedFilesPresent(targetDir, files) {
		if err := os.MkdirAll(baseDir, 0o700); err != nil {
			return nil, nil, fmt.Errorf("create feynman resources dir: %w", err)
		}
		tmpDir, err := os.MkdirTemp(baseDir, ".tmp-"+hashPrefix+"-*")
		if err != nil {
			return nil, nil, fmt.Errorf("create temp feynman resources dir: %w", err)
		}
		if err := os.Chmod(tmpDir, 0o700); err != nil {
			_ = os.RemoveAll(tmpDir)
			return nil, nil, fmt.Errorf("chmod temp feynman resources dir: %w", err)
		}
		if err := writeMaterializedTree(tmpDir, files); err != nil {
			_ = os.RemoveAll(tmpDir)
			return nil, nil, err
		}
		if err := os.Rename(tmpDir, targetDir); err != nil {
			// If a partial/stale targetDir existed or another process won the race, reconcile cleanly.
			if allMaterializedFilesPresent(targetDir, files) {
				_ = os.RemoveAll(tmpDir)
			} else {
				_ = os.RemoveAll(targetDir)
				if retryErr := os.Rename(tmpDir, targetDir); retryErr != nil {
					_ = os.RemoveAll(tmpDir)
					return nil, nil, fmt.Errorf("install feynman resources dir: %w", retryErr)
				}
			}
		}
	}

	cleanupStaleResourceDirs(baseDir, hashPrefix)

	for _, f := range files {
		full := filepath.Join(targetDir, filepath.FromSlash(f.relPath))
		switch {
		case strings.HasPrefix(f.relPath, "skills/") && strings.HasSuffix(f.relPath, "/SKILL.md"):
			skillPaths = append(skillPaths, full)
		case strings.HasPrefix(f.relPath, "themes/") && strings.HasSuffix(f.relPath, ".json"):
			themePaths = append(themePaths, full)
		}
	}
	return skillPaths, themePaths, nil
}

func collectEmbeddedResources() ([]embeddedResourceFile, string, error) {
	var paths []string
	err := fs.WalkDir(embeddedResourcesFS, "assets", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		paths = append(paths, p)
		return nil
	})
	if err != nil {
		return nil, "", fmt.Errorf("walk embedded feynman resources: %w", err)
	}
	sort.Strings(paths)

	h := sha256.New()
	files := make([]embeddedResourceFile, 0, len(paths))
	for _, p := range paths {
		data, err := embeddedResourcesFS.ReadFile(p)
		if err != nil {
			return nil, "", fmt.Errorf("read embedded resource %s: %w", p, err)
		}
		rel := strings.TrimPrefix(p, "assets/")
		_, _ = h.Write([]byte(rel))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{0})
		files = append(files, embeddedResourceFile{
			embedPath: p,
			relPath:   rel,
			data:      data,
		})
	}
	hashPrefix := hex.EncodeToString(h.Sum(nil))[:16]
	return files, hashPrefix, nil
}

func allMaterializedFilesPresent(targetDir string, files []embeddedResourceFile) bool {
	if len(files) == 0 {
		return false
	}
	for _, f := range files {
		full := filepath.Join(targetDir, filepath.FromSlash(f.relPath))
		info, err := os.Stat(full)
		if err != nil || info.IsDir() || info.Size() != int64(len(f.data)) {
			return false
		}
	}
	return true
}

func writeMaterializedTree(rootDir string, files []embeddedResourceFile) error {
	for _, f := range files {
		full := filepath.Join(rootDir, filepath.FromSlash(f.relPath))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			return fmt.Errorf("create resource parent dir for %s: %w", f.relPath, err)
		}
		if err := os.WriteFile(full, f.data, 0o600); err != nil {
			return fmt.Errorf("write materialized resource %s: %w", f.relPath, err)
		}
	}
	return nil
}

func cleanupStaleResourceDirs(baseDir, keepDirName string) {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || name == keepDirName || strings.HasPrefix(name, ".tmp-") {
			continue
		}
		_ = os.RemoveAll(filepath.Join(baseDir, name))
	}
}
