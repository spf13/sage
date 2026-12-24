package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
)

// sparseCheckoutMinVersion is the oldest git that supports both a blobless
// partial clone (--filter=blob:none) and a non-cone sparse checkout, the pair
// this path needs. Anything older takes the full shallow clone.
const (
	sparseCheckoutMinMajor = 2
	sparseCheckoutMinMinor = 27
)

var (
	// errGitCLITooOld marks a git binary that predates sparse partial clones.
	errGitCLITooOld = errors.New("git is older than 2.27")

	// sparseFallbackLog receives the one-time notice that a clone fell back to
	// a full fetch. `sage sync` binds it to its info writer; other commands
	// leave it silent, and it fires at most once per process.
	sparseFallbackLog = func(format string, args ...any) {}

	sparseFallbackMu   sync.Mutex
	sparseFallbackDone bool
)

// noteSparseFallback reports a fallback once per process: every repo after the
// first fails for the same reason, and repeating it per repo buries the sync.
func noteSparseFallback(reason error) {
	sparseFallbackMu.Lock()
	already := sparseFallbackDone
	sparseFallbackDone = true
	sparseFallbackMu.Unlock()
	if already {
		return
	}
	sparseFallbackLog("sparse clone unavailable (%v); fetching full repositories\n", redactError(reason))
}

// resetSparseFallback clears the once-per-process notice; tests use it so each
// case observes its own first fallback.
func resetSparseFallback() {
	sparseFallbackMu.Lock()
	sparseFallbackDone = false
	sparseFallbackMu.Unlock()
}

// sparsePatterns maps repo-relative resource paths to non-cone sparse-checkout
// patterns. A resource that spans the whole repository ("." or "") yields nil:
// nothing can be narrowed, so the caller takes the full clone.
func sparsePatterns(paths []string) ([]string, error) {
	seen := make(map[string]bool, len(paths))
	patterns := make([]string, 0, len(paths))
	for _, p := range paths {
		pattern, err := sparsePathPattern(p)
		if err != nil {
			return nil, err
		}
		if pattern == "" {
			return nil, nil
		}
		if seen[pattern] {
			continue
		}
		seen[pattern] = true
		patterns = append(patterns, pattern)
	}
	sort.Strings(patterns)
	return patterns, nil
}

// sparsePathPattern normalizes one repo-relative resource path into a
// gitignore pattern, escaping the metacharacters sparse-checkout would
// otherwise read as a wildcard. It returns "" for the repository root.
func sparsePathPattern(p string) (string, error) {
	clean := path.Clean(filepath.ToSlash(strings.TrimSpace(p)))
	if clean == "." || clean == "/" || clean == "" {
		return "", nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
		return "", fmt.Errorf("path %q escapes the repository root", p)
	}
	for i := range len(clean) {
		if clean[i] < 0x20 || clean[i] == 0x7f {
			return "", fmt.Errorf("path %q contains a control character", p)
		}
	}
	var b strings.Builder
	for i := range len(clean) {
		c := clean[i]
		switch c {
		case '\\', '*', '?', '[', ']':
			b.WriteByte('\\')
		case '!', '#':
			// Only special as the first character of a pattern.
			if i == 0 {
				b.WriteByte('\\')
			}
		}
		b.WriteByte(c)
	}
	return b.String(), nil
}

// sparseCloneContext runs the three system-git steps of a blobless sparse
// partial clone under the same stall and overall budgets as a go-git clone:
// clone the commit graph without blobs, narrow the sparse paths, check them out.
//
// The clone URL carries no credentials. The machine's own git credentials are
// used when they exist; a private repo git cannot reach fails here and the
// caller falls back to the go-git clone that carries the resolved token.
func sparseCloneContext(ctx context.Context, repo string, ref plumbing.ReferenceName, patterns []string) (string, error) {
	gitBin, err := gitLookPath()
	if err != nil {
		return "", fmt.Errorf("%w: %v", errGitCLIUnavailable, err)
	}
	if err := requireSparseGit(ctx, gitBin); err != nil {
		return "", err
	}
	if ref != "" && ref != plumbing.HEAD && !ref.IsBranch() && !ref.IsTag() {
		return "", fmt.Errorf("sparse checkout cannot pin %s", ref)
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	tmpDir, err := os.MkdirTemp("", cloneTempPattern)
	if err != nil {
		return "", fmt.Errorf("creating temp dir: %w", err)
	}

	guard := newCloneGuard(ctx, tmpDir, cloneStallTimeout, cloneTimeout)
	cloneArgs := []string{"clone", "--depth", "1", "--single-branch", "--no-tags",
		"--progress", "--filter=blob:none", "--no-checkout"}
	if ref != "" && ref != plumbing.HEAD {
		cloneArgs = append(cloneArgs, "--branch", ref.Short())
	}
	cloneArgs = append(cloneArgs, "--", repo, tmpDir)

	sparseArgs := append([]string{"-C", tmpDir, "sparse-checkout", "set", "--no-cone"}, patterns...)
	steps := [][]string{cloneArgs, sparseArgs, {"-C", tmpDir, "checkout"}}

	var stepErr error
	for _, args := range steps {
		if stepErr = runGitGuarded(guard, gitBin, args...); stepErr != nil {
			break
		}
	}
	guardErr := guard.close()
	if stepErr != nil {
		_ = os.RemoveAll(tmpDir)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if guardErr != nil {
			return "", guardErr
		}
		return "", stepErr
	}
	// A checkout that finished is kept even when the budget tripped on its last
	// step, matching the go-git path, but a cancelled run still cleans up.
	if err := ctx.Err(); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	return tmpDir, nil
}

// requireSparseGit rejects a git binary that predates sparse partial clones, so
// the caller falls back instead of failing three steps in.
func requireSparseGit(ctx context.Context, gitBin string) error {
	vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(vctx, gitBin, "version").Output()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("git version: %w", err)
	}
	version := strings.TrimSpace(string(out))
	m := gitVersionRe.FindStringSubmatch(version)
	if m == nil {
		return fmt.Errorf("unrecognized git version output %q", summarizeStderr(version))
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < sparseCheckoutMinMajor || (major == sparseCheckoutMinMajor && minor < sparseCheckoutMinMinor) {
		return fmt.Errorf("%w (found %s)", errGitCLITooOld, version)
	}
	return nil
}

// runGitGuarded runs one git step bounded by the guard's context, keeps its
// stderr tail for the error, and never prompts for credentials.
func runGitGuarded(guard *cloneGuard, gitBin string, args ...string) error {
	// Pin the checked-out bytes: a Windows git with core.autocrlf on rewrites
	// every file to CRLF, which both differs from the LF bytes go-git writes
	// and makes every preview comparison report drift.
	label := args[0]
	if label == "-C" && len(args) > 2 {
		label = args[2]
	}
	args = append([]string{"-c", "core.autocrlf=false", "-c", "core.eol=lf"}, args...)
	cmd := exec.CommandContext(guard.ctx, gitBin, args...)
	isolateGitProcess(cmd)
	cmd.Env = gitCLIEnv()
	cmd.Stdout = io.Discard
	stderr := &tailBuffer{max: gitStderrLimit}
	// Progress bytes are the transfer heartbeat; the tail keeps the message.
	cmd.Stderr = io.MultiWriter(guard, stderr)
	// git's transport helpers inherit the stderr pipe; cancellation kills git
	// itself, so an orphan holding that pipe must not keep the wait blocked.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w: %s", label, err, summarizeStderr(stderr.String()))
	}
	return nil
}

// gitCLIEnv is the environment every system-git invocation runs with: the
// machine's configured credentials are used, interactive prompts never are.
func gitCLIEnv() []string {
	return append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
		"GCM_INTERACTIVE=never",
	)
}

var gitVersionRe = regexp.MustCompile(`^git version (\d+)\.(\d+)`)

// gitStderrLimit caps how much of a failing git step's stderr is kept for its
// error: a huge progress log must not be retained just to report three lines.
const gitStderrLimit = 8 << 10

// tailBuffer keeps the last max bytes written.
type tailBuffer struct {
	max  int
	tail []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.tail = append(b.tail, p...)
	if b.max > 0 && len(b.tail) > b.max {
		b.tail = append(b.tail[:0], b.tail[len(b.tail)-b.max:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string { return string(b.tail) }
