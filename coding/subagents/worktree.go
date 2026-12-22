package subagents

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/MichaelKinsy/PiG/internal/codingagent/tools"
)

// ErrNotGitRepo reports that worktree isolation was requested outside a Git repository.
var ErrNotGitRepo = errors.New("not a git repository")

// ErrDirtyRootRepo reports that squash-merging was refused because the root repository has uncommitted edits.
var ErrDirtyRootRepo = errors.New("root repository has uncommitted changes")

// MergeResult summarizes the outcome of squash-merging a subagent worktree back into the active branch.
type MergeResult struct {
	Changed        bool   `json:"changed"`
	Branch         string `json:"branch"`
	CommitMessage  string `json:"commitMessage,omitempty"`
	Conflict       bool   `json:"conflict,omitempty"`
	ConflictOutput string `json:"conflictOutput,omitempty"`
	CleanedUp      bool   `json:"cleanedUp"`
}

var (
	branchSanitizeRE = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)
	repoMergeMuMap   sync.Map // map[string]*sync.Mutex keyed by canonical git root
)

func repoMergeMutex(root string) *sync.Mutex {
	cleaned := filepath.Clean(root)
	if v, ok := repoMergeMuMap.Load(cleaned); ok {
		return v.(*sync.Mutex)
	}
	mu := &sync.Mutex{}
	actual, _ := repoMergeMuMap.LoadOrStore(cleaned, mu)
	return actual.(*sync.Mutex)
}

func randomHexSuffix(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "0000"
	}
	return hex.EncodeToString(b)
}

func sanitizeBranchSegment(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = branchSanitizeRE.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-.")
	if s == "" {
		return "worker"
	}
	if len(s) > 28 {
		s = s[:28]
	}
	return s
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // G204: runs git with internal worktree management subcommands and sanitized branch names
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// GitRepoRoot returns the top-level Git repository directory for cwd, or ErrNotGitRepo.
func GitRepoRoot(ctx context.Context, cwd string) (string, error) {
	out, err := runGit(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil || out == "" {
		return "", ErrNotGitRepo
	}
	return out, nil
}

// CreateWorktree creates an isolated git worktree and unique branch for a subagent.
// Returns ErrNotGitRepo when repoCWD is not inside a git repository.
func CreateWorktree(ctx context.Context, repoCWD, subagentID, role string) (wtPath, branch string, err error) {
	return CreateWorktreeIn(ctx, repoCWD, "", subagentID, role)
}

// CreateWorktreeIn creates an isolated git worktree under baseDir (when non-empty, e.g.
// <agentDir>/worktrees/<sessionID>) and a collision-free branch name.
func CreateWorktreeIn(ctx context.Context, repoCWD, baseDir, subagentID, role string) (wtPath, branch string, err error) {
	root, err := GitRepoRoot(ctx, repoCWD)
	if err != nil {
		return "", "", err
	}
	nonce := randomHexSuffix(4)
	branch = fmt.Sprintf("wt/sub-%s-%s-%s", sanitizeBranchSegment(subagentID), sanitizeBranchSegment(role), nonce)

	wtRoot := baseDir
	createdRoot := false
	if wtRoot == "" {
		wtRoot, err = os.MkdirTemp("", "micropi-worktrees-*")
		if err != nil {
			return "", "", fmt.Errorf("create worktree root: %w", err)
		}
		createdRoot = true
	} else {
		if err := os.MkdirAll(wtRoot, 0o700); err != nil {
			return "", "", fmt.Errorf("create worktree root: %w", err)
		}
	}
	// Allocate a unique directory name directly inside our private wtRoot so git worktree add
	// creates it atomically without a remove-then-recreate TOCTOU window.
	wtPath = filepath.Join(wtRoot, fmt.Sprintf("%s-%s", sanitizeBranchSegment(subagentID), nonce))

	if out, gitErr := runGit(ctx, root, "worktree", "add", "-b", branch, wtPath, "HEAD"); gitErr != nil {
		_ = os.RemoveAll(wtPath)
		if createdRoot {
			_ = os.Remove(wtRoot)
		}
		return "", "", fmt.Errorf("git worktree add failed: %s (%w)", out, gitErr)
	}
	return wtPath, branch, nil
}

func cleanupSquashMsg(ctx context.Context, root string) {
	if squashPath, err := runGit(ctx, root, "rev-parse", "--git-path", "SQUASH_MSG"); err == nil && squashPath != "" {
		if !filepath.IsAbs(squashPath) {
			squashPath = filepath.Join(root, squashPath)
		}
		_ = os.Remove(squashPath)
	}
}

// SquashMergeWorktree commits any pending worktree edits onto its temporary branch,
// squash-merges that branch into repoCWD's active branch, and cleans up the worktree and branch.
// Refuses to merge if repoCWD has uncommitted changes. Serializes merges per repository.
// On merge conflict, repoCWD is left clean (including SQUASH_MSG removal) and the worktree is preserved.
func SquashMergeWorktree(ctx context.Context, repoCWD, wtPath, branch, commitMessage string) (MergeResult, error) {
	res := MergeResult{Branch: branch}
	if wtPath == "" || branch == "" {
		return res, errors.New("worktree path and branch are required")
	}
	root, err := GitRepoRoot(ctx, repoCWD)
	if err != nil {
		return res, err
	}

	// Stage and commit any uncommitted worker edits inside the temporary worktree branch.
	statusOut, err := runGit(ctx, wtPath, "status", "--porcelain")
	if err != nil {
		return res, fmt.Errorf("inspect worktree status: %s (%w)", statusOut, err)
	}
	if statusOut != "" {
		if out, addErr := runGit(ctx, wtPath, "add", "-A"); addErr != nil {
			return res, fmt.Errorf("stage worktree changes: %s (%w)", out, addErr)
		}
		wtMsg := commitMessage
		if wtMsg == "" {
			wtMsg = "subagent worktree snapshot (" + branch + ")"
		}
		if out, cErr := runGit(ctx, wtPath, "-c", "user.name=microPi", "-c", "user.email=micropi@local", "commit", "-m", wtMsg); cErr != nil {
			return res, fmt.Errorf("commit worktree changes: %s (%w)", out, cErr)
		}
	}

	mu := repoMergeMutex(root)
	mu.Lock()
	defer mu.Unlock()

	// Check if branch has commits ahead of root HEAD.
	aheadOut, err := runGit(ctx, root, "rev-list", "--count", "HEAD.."+branch)
	if err != nil {
		return res, fmt.Errorf("count worktree commits: %s (%w)", aheadOut, err)
	}
	if strings.TrimSpace(aheadOut) == "0" {
		RemoveWorktree(ctx, root, wtPath, branch)
		res.CleanedUp = true
		return res, nil
	}

	// Refuse to squash-merge into a dirty root working tree so uncommitted user edits are never
	// accidentally committed or discarded by git reset --merge.
	rootStatus, err := runGit(ctx, root, "status", "--porcelain")
	if err != nil {
		return res, fmt.Errorf("inspect root repo status: %s (%w)", rootStatus, err)
	}
	if rootStatus != "" {
		return res, fmt.Errorf("%w: stash or commit local edits in %s before merging %s", ErrDirtyRootRepo, root, branch)
	}

	// Perform squash merge into root.
	mergeOut, mergeErr := runGit(ctx, root, "merge", "--squash", branch)
	if mergeErr != nil {
		// Restore root cleanly and keep worktree intact for escalation.
		_, _ = runGit(ctx, root, "reset", "--merge")
		cleanupSquashMsg(ctx, root)
		res.Conflict = true
		res.ConflictOutput = mergeOut
		return res, nil
	}

	if commitMessage == "" {
		commitMessage = "teamwork: squash-merge " + branch
	}
	res.CommitMessage = commitMessage
	if out, cErr := runGit(ctx, root, "-c", "user.name=microPi", "-c", "user.email=micropi@local", "commit", "-m", commitMessage); cErr != nil {
		_, _ = runGit(ctx, root, "reset", "--merge")
		cleanupSquashMsg(ctx, root)
		return res, fmt.Errorf("commit squash merge: %s (%w)", out, cErr)
	}
	res.Changed = true
	RemoveWorktree(ctx, root, wtPath, branch)
	res.CleanedUp = true
	return res, nil
}

// RemoveWorktree removes a temporary worktree directory and deletes its temporary branch.
func RemoveWorktree(ctx context.Context, repoCWD, wtPath, branch string) {
	if wtPath == "" && branch == "" {
		return
	}
	root, err := GitRepoRoot(ctx, repoCWD)
	if err != nil {
		if wtPath != "" {
			_ = os.RemoveAll(wtPath)
			if parent := filepath.Dir(wtPath); strings.HasPrefix(filepath.Base(parent), "micropi-worktrees-") {
				_ = os.Remove(parent)
			}
		}
		return
	}
	if wtPath != "" {
		_, _ = runGit(ctx, root, "worktree", "remove", "--force", wtPath)
		_ = os.RemoveAll(wtPath)
		if parent := filepath.Dir(wtPath); strings.HasPrefix(filepath.Base(parent), "micropi-worktrees-") {
			_ = os.Remove(parent)
		}
	}
	if branch != "" {
		_, _ = runGit(ctx, root, "branch", "-D", branch)
	}
}

// IsSafeReadOnlyBash reports whether a bash command is safe for read-only subagent roles,
// delegating to microPi's quote- and pipeline-aware shell tokenizer (tools.IsReadOnlyCommand).
func IsSafeReadOnlyBash(cmd string) bool {
	if strings.TrimSpace(cmd) == "" {
		return true
	}
	return tools.IsReadOnlyCommand(cmd)
}
