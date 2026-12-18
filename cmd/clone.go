package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v6"
	gitconfig "github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/client"
	gitobject "github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage/memory"
)

// ResourceKind identifies the type of a .agents resource.
type ResourceKind string

const (
	KindSkill   ResourceKind = "skill"
	KindAgent   ResourceKind = "agent"
	KindTask    ResourceKind = "task"
	KindMemory  ResourceKind = "memory"
	KindCommand ResourceKind = "command"
)

func isCommitSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// Clone time budgets. go-git has no transfer timeout of its own: a stalled pack
// write used to hang `sage sync` forever (github.com/stablyai/orca froze at
// exactly 627 MB). Every clone therefore runs under a stall guard (no progress
// for cloneStallTimeout) and an overall cap (cloneTimeout). `sage sync` exposes
// them as --clone-stall-timeout and --clone-timeout; the environment variables
// apply to every command that clones.
const (
	envCloneStallTimeout = "SAGE_CLONE_STALL_TIMEOUT"
	envCloneTimeout      = "SAGE_CLONE_TIMEOUT"

	defaultCloneStallTimeout = 120 * time.Second
	defaultCloneTimeout      = 15 * time.Minute
)

// The budgets every clone reads: seeded from the environment so `sage add`,
// `sage import`, and `sage install` honor SAGE_CLONE_* too; `sage sync` then
// overrides them from its flags.
var (
	cloneStallTimeout = cloneStallTimeoutDefault()
	cloneTimeout      = cloneTimeoutDefault()
)

// cloneStallTimeoutDefault resolves the stall budget: SAGE_CLONE_STALL_TIMEOUT
// (a Go duration or a bare number of seconds) when set and valid.
func cloneStallTimeoutDefault() time.Duration {
	return durationFromEnv(envCloneStallTimeout, defaultCloneStallTimeout)
}

// cloneTimeoutDefault resolves the overall budget from SAGE_CLONE_TIMEOUT.
func cloneTimeoutDefault() time.Duration {
	return durationFromEnv(envCloneTimeout, defaultCloneTimeout)
}

// durationFromEnv parses a Go duration ("90s") or a bare number of seconds,
// falling back to def when the variable is unset, unparsable, or non-positive.
func durationFromEnv(name string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return def
}

var (
	// errCloneStalled marks a clone aborted for lack of progress.
	errCloneStalled = errors.New("clone stalled: no progress")
	// errCloneTimeout marks a clone aborted for exceeding its overall budget.
	errCloneTimeout = errors.New("clone timed out")
	// errGitCLIUnavailable means the system git fallback cannot run.
	errGitCLIUnavailable = errors.New("system git not found on PATH")
)

// gitLookPath resolves the system git binary. Tests replace it to exercise both
// the fallback and its absence.
var gitLookPath = func() (string, error) {
	return exec.LookPath("git")
}

// plainCloneContext is the go-git clone entry point. Tests replace it to model
// a transfer that ignores cancellation or fails as the guard trips.
var plainCloneContext = git.PlainCloneContext

// cloneGuard aborts a clone that stops making progress. Liveness comes from two
// independent signals — sideband progress the remote reports, and pack bytes
// landing on disk — so a silent server still counts as alive while it writes,
// and a frozen pack write is caught even when the remote keeps talking.
type cloneGuard struct {
	ctx     context.Context
	parent  context.Context
	cancel  context.CancelFunc
	dir     string
	stall   time.Duration
	wake    chan struct{}
	tripped chan struct{}
	done    chan struct{}

	mu       sync.Mutex
	last     time.Time
	packSize int64
	workSize int64
	why      error
}

func newCloneGuard(parent context.Context, dir string, stall, overall time.Duration) *cloneGuard {
	ctx, cancel := context.WithTimeout(parent, overall)
	g := &cloneGuard{
		ctx:     ctx,
		parent:  parent,
		cancel:  cancel,
		dir:     dir,
		stall:   stall,
		last:    time.Now(),
		wake:    make(chan struct{}),
		tripped: make(chan struct{}),
		done:    make(chan struct{}),
	}
	go g.watch()
	return g
}

// Write is the go-git Progress sink: any server-reported progress is liveness.
func (g *cloneGuard) Write(p []byte) (int, error) {
	g.touch()
	return len(p), nil
}

func (g *cloneGuard) watch() {
	defer close(g.done)
	every := g.stall / 4
	switch {
	case every > 5*time.Second:
		every = 5 * time.Second
	case every < 100*time.Millisecond:
		every = 100 * time.Millisecond
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-g.wake:
			return
		case <-g.ctx.Done():
			// The overall budget expiring must trip the guard too: a wedged
			// transfer may never observe the cancellation, and cloneToTemp only
			// stops waiting on fired(). A parent cancel stays a plain
			// cancellation and is reported by the caller as such.
			if g.parent.Err() == nil {
				g.fail(errCloneTimeout)
			}
			return
		case <-ticker.C:
			if g.idle() > g.stall {
				g.fail(errCloneStalled)
				return
			}
		}
	}
}

// idle reports how long the clone has gone without progress. Pack growth is the
// transfer heartbeat and worktree growth covers the local checkout that follows
// a transfer, so a slow-but-moving clone is never mistaken for a dead one.
func (g *cloneGuard) idle() time.Duration {
	now := time.Now()
	pack := packBytes(filepath.Join(g.dir, ".git", "objects", "pack"))
	g.mu.Lock()
	grew := pack != g.packSize
	if grew {
		g.packSize = pack
	}
	g.mu.Unlock()
	if grew {
		g.touch()
		return 0
	}

	work := worktreeBytes(g.dir)
	g.mu.Lock()
	defer g.mu.Unlock()
	if work != g.workSize {
		g.workSize = work
		g.last = now
	}
	return now.Sub(g.last)
}

func (g *cloneGuard) touch() {
	g.mu.Lock()
	g.last = time.Now()
	g.mu.Unlock()
}

// fail records why before signalling the abort and cancelling the transfer. The
// order is load-bearing: every waiter that observes tripped or the transfer's
// context ending must see the reason already recorded, so a transfer returning
// the cancellation it was just given is recognised as the guard's own abort
// rather than as its verdict.
func (g *cloneGuard) fail(why error) {
	g.mu.Lock()
	if g.why == nil {
		g.why = why
		close(g.tripped)
	}
	g.mu.Unlock()
	g.cancel()
}

// fired closes when the guard aborts the clone, so a caller can stop waiting on
// a transfer that is never going to return.
func (g *cloneGuard) fired() <-chan struct{} {
	return g.tripped
}

// err reports why the guard aborted, or nil.
func (g *cloneGuard) err() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.why
}

// wait blocks until the transfer answers, the guard aborts, or the caller's
// context ends, and reports the error to surface plus whether the transfer
// answered on its own. The outcome does not depend on which ready signal it
// observes: a delivered answer is the transfer's own unless it is the
// cancellation echo of the abort, which deliver resolves back to the stall.
func (g *cloneGuard) wait(parent context.Context, result <-chan error) (error, bool) {
	var err error
	select {
	case delivered := <-result:
		return g.deliver(delivered)
	case <-g.fired():
		// fail records the reason before closing tripped, so it is never nil.
		err = g.err()
	case <-parent.Done():
		err = parent.Err()
	}
	// The transfer may answer between the trip and this probe. An answer already
	// delivered is the transfer's own, so it outranks the abort — but a
	// cancellation echo is resolved back to the abort by deliver.
	select {
	case delivered := <-result:
		return g.deliver(delivered)
	default:
	}
	return err, false
}

// deliver reports whether a transfer error is the transfer's own verdict. A
// cancellation error observed after the guard tripped only echoes the cancel
// fail just issued — go-git surfaces its dead context that way — so the recorded
// abort reason wins and the attempt counts as abandoned. Any other error, and
// any error seen without a trip, is the transfer's own and is reported as such.
func (g *cloneGuard) deliver(err error) (error, bool) {
	if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		if why := g.err(); why != nil {
			return why, false
		}
	}
	return err, true
}

// close stops the watchdog and reports why the clone was aborted, if it was.
func (g *cloneGuard) close() error {
	close(g.wake)
	<-g.done
	g.mu.Lock()
	why := g.why
	g.mu.Unlock()
	defer g.cancel()
	if why != nil {
		return why
	}
	if g.parent.Err() == nil && g.ctx.Err() != nil {
		return errCloneTimeout
	}
	return nil
}

// worktreeBytes sums the checked-out file sizes, skipping .git: the local
// checkout after a fetch has no pack or progress output of its own.
func worktreeBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// packBytes sums the sizes of the pack directory entries, ignoring errors: it is
// only a heartbeat, and a half-written file still reports growth.
func packBytes(dir string) int64 {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var total int64
	for _, e := range entries {
		if info, err := e.Info(); err == nil {
			total += info.Size()
		}
	}
	return total
}

// cloneRepo clones a repo to a temp directory and returns the path.
// The caller is responsible for cleaning up the temp directory.
func cloneRepo(repo, ref string) (string, error) {
	return cloneRepoContext(context.Background(), repo, ref)
}

// cloneRepoContext clones a repo to a temp directory while honoring ctx
// cancellation and removing the temporary directory if cloning is aborted.
func cloneRepoContext(ctx context.Context, repo, ref string) (string, error) {
	return cloneRepoPathsContext(ctx, repo, ref, nil)
}

// cloneRepoPathsContext clones a repo while honoring ctx cancellation and
// removing the temporary directory if cloning is aborted. When paths name real
// sub-paths of the repo and the system git supports it, only those paths are
// checked out through a blobless sparse partial clone, so a monorepo is not
// downloaded in full to read one folder. Every other case, and every sparse
// failure, takes the full shallow clone.
func cloneRepoPathsContext(ctx context.Context, repo, ref string, paths []string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if hasCredentials(repo) {
		return "", usageErrorf("source URL must not contain credentials: %s", redactURL(repo))
	}

	auth := gitAuthForRepoContext(ctx, repo)

	// If ref is empty, shallow-clone the default branch only.
	if ref == "" {
		return cloneResolved(ctx, repo, auth, "", paths, true)
	}

	// ref != "": resolve branches, tags, and commit SHAs.
	// Inspect remote refs first to detect branch vs tag and catch ambiguity or missing refs
	// before any filesystem mutation. Listing has no progress signal, so it runs
	// under the overall budget: a dead server must not hang sync forever.
	rem := git.NewRemote(memory.NewStorage(), &gitconfig.RemoteConfig{
		Name: "origin",
		URLs: []string{repo},
	})
	listCtx, cancelList := context.WithTimeout(ctx, cloneTimeout)
	remoteRefs, listErr := rem.ListContext(listCtx, &git.ListOptions{
		ClientOptions: auth,
	})
	cancelList()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if errors.Is(listErr, context.DeadlineExceeded) {
		return "", stalledCloneError(repo, "", errCloneTimeout, nil)
	}
	if errors.Is(listErr, context.Canceled) {
		return "", listErr
	}

	var (
		matchedBranch plumbing.ReferenceName
		matchedTag    plumbing.ReferenceName
		hasBranch     bool
		hasTag        bool
	)

	if listErr == nil {
		if strings.HasPrefix(ref, "refs/heads/") {
			target := plumbing.ReferenceName(ref)
			for _, r := range remoteRefs {
				if r.Name() == target {
					hasBranch = true
					matchedBranch = target
					break
				}
			}
		} else if strings.HasPrefix(ref, "refs/tags/") {
			target := plumbing.ReferenceName(ref)
			for _, r := range remoteRefs {
				if r.Name() == target || r.Name() == target+"^{}" {
					hasTag = true
					matchedTag = target
					break
				}
			}
		} else {
			for _, r := range remoteRefs {
				if r.Name().IsBranch() && r.Name().Short() == ref {
					hasBranch = true
					matchedBranch = r.Name()
				} else if r.Name().IsTag() && (r.Name().Short() == ref || r.Name().Short() == ref+"^{}") {
					hasTag = true
					matchedTag = plumbing.NewTagReferenceName(ref)
				}
			}
		}

		if hasBranch && hasTag {
			return "", conflictErrorf("ref %q in %s is ambiguous: matches both branch and tag", ref, redactURL(repo))
		}

		if !hasBranch && !hasTag && !isCommitSHA(ref) {
			return "", notFoundErrorf("no branch, tag, or commit named %q in %s", ref, redactURL(repo))
		}
	}

	if err := ctx.Err(); err != nil {
		return "", err
	}

	// Now proceed with clone.
	if hasBranch {
		return cloneResolved(ctx, repo, auth, matchedBranch, paths, true)
	}

	if hasTag {
		return cloneResolved(ctx, repo, auth, matchedTag, paths, true)
	}

	// Commit SHA path: narrowing would mean fetching by object id before the
	// sparse checkout could apply, so it keeps the full clone and checks the
	// commit out of it.
	if isCommitSHA(ref) {
		hash := plumbing.NewHash(ref)
		if hash.IsZero() {
			return "", notFoundErrorf("no branch, tag, or commit named %q in %s", ref, redactURL(repo))
		}
		tmpDir, err := cloneToTemp(ctx, repo, &git.CloneOptions{ClientOptions: auth}, "", false)
		if err != nil {
			return "", err
		}
		if err := checkoutPinnedCommit(tmpDir, hash); err != nil {
			_ = os.RemoveAll(tmpDir)
			// Only a commit this clone really does not carry is a bad ref. Any
			// other failure (a dirty worktree, an I/O error) is the real cause
			// and must reach the user instead of being renamed a missing ref.
			if errors.Is(err, plumbing.ErrObjectNotFound) || errors.Is(err, plumbing.ErrReferenceNotFound) {
				return "", notFoundErrorf("no branch, tag, or commit named %q in %s", ref, redactURL(repo))
			}
			return "", fmt.Errorf("checking out commit %s in %s: %w", ref, redactURL(repo), redactError(err))
		}
		if err := ctx.Err(); err != nil {
			_ = os.RemoveAll(tmpDir)
			return "", err
		}
		return tmpDir, nil
	}

	// Fallback if rem.List was unavailable: try branch, then tag.
	branchRef := plumbing.NewBranchReferenceName(ref)
	dir, branchErr := cloneResolved(ctx, repo, auth, branchRef, paths, true)
	if branchErr == nil {
		return dir, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	tagRef := plumbing.NewTagReferenceName(ref)
	dir, tagErr := cloneResolved(ctx, repo, auth, tagRef, paths, true)
	if tagErr == nil {
		return dir, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	// Only report a missing ref when every attempt actually failed to resolve
	// one; a transport/auth failure must not be disguised as a bad ref.
	for _, cerr := range []error{branchErr, tagErr} {
		if cerr == nil || errors.Is(cerr, plumbing.ErrReferenceNotFound) {
			continue
		}
		if _, ok := errors.AsType[*ExitError](cerr); ok {
			return "", cerr
		}
		return "", formatCloneError(repo, cerr)
	}
	return "", notFoundErrorf("no branch, tag, or commit named %q in %s", ref, redactURL(repo))
}

// checkoutPinnedCommit switches the temporary clone at dir to commit hash.
// The clone belongs to sage and nothing else holds it, so the checkout is
// forced: a filesystem that cannot store the recorded file modes reports every
// executable file as modified straight after the clone (NTFS has no exec bit),
// and a merge-mode checkout refuses a dirty worktree. Discarding that phantom
// state costs nothing the pin needs.
func checkoutPinnedCommit(dir string, hash plumbing.Hash) error {
	r, err := git.PlainOpen(dir)
	if err != nil {
		return fmt.Errorf("opening clone: %w", err)
	}
	wt, err := r.Worktree()
	if err != nil {
		return fmt.Errorf("opening worktree: %w", err)
	}
	return wt.Checkout(&git.CheckoutOptions{Hash: hash, Force: true})
}

// shallowCloneOptions is the minimum fetch for a pinned branch or tag, or for
// the default branch when ref is empty: one commit, one branch, no tags.
func shallowCloneOptions(ref plumbing.ReferenceName, auth []client.Option) *git.CloneOptions {
	return &git.CloneOptions{
		ReferenceName: ref,
		SingleBranch:  true,
		Depth:         1,
		Tags:          git.NoTags,
		ClientOptions: auth,
	}
}

// cloneTempPattern names every clone's temp directory; sweepStaleClones
// reclaims these after a killed sync leaves them behind.
const cloneTempPattern = "sage-clone-*"

// cloneResolved fetches one resolved ref. It narrows the checkout to paths when
// those name sub-paths of the repo and the system git can serve a blobless
// sparse partial clone; any sparse failure falls back to the full shallow clone
// against the same ref, which is what every caller got before.
func cloneResolved(ctx context.Context, repo string, auth []client.Option, ref plumbing.ReferenceName, paths []string, canFallback bool) (string, error) {
	patterns, perr := sparsePatterns(paths)
	if perr != nil {
		noteSparseFallback(perr)
	} else if len(patterns) > 0 {
		dir, err := sparseCloneContext(ctx, repo, ref, patterns)
		if err == nil {
			return dir, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		noteSparseFallback(err)
	}
	return cloneToTemp(ctx, repo, shallowCloneOptions(ref, auth), ref, canFallback)
}

// cloneToTemp clones into a fresh temp directory under the stall guard and
// returns its path. A stall or overall timeout retries once through the system
// git CLI when canFallback is set and git is on PATH, because git's transport
// completes on packs where go-git freezes. Every failure removes the directory.
func cloneToTemp(ctx context.Context, repo string, opts *git.CloneOptions, fallbackRef plumbing.ReferenceName, canFallback bool) (string, error) {
	tmpDir, err := os.MkdirTemp("", cloneTempPattern)
	if err != nil {
		return "", fmt.Errorf("creating temp dir: %w", err)
	}

	guard := newCloneGuard(ctx, tmpDir, cloneStallTimeout, cloneTimeout)
	cloneOpts := *opts
	cloneOpts.URL = repo
	cloneOpts.Progress = guard
	result := make(chan error, 1)
	// Resolve the entry point before abandoning the goroutine: it outlives a
	// tripped guard, and a test that swaps the seam must not race its read.
	clone := plainCloneContext
	go func() {
		_, err := clone(guard.ctx, tmpDir, &cloneOpts)
		result <- err
	}()

	// A wedged go-git transfer need not observe cancellation at all, so stop
	// waiting when the guard trips or the parent is cancelled rather than
	// depending on it. The abandoned goroutine can only write into tmpDir, which
	// is removed below, and holds no state the rest of the sync needs. A transfer
	// that observed the guard's cancel reports it as context.Canceled; wait
	// resolves that echo back to the abort reason so the outcome does not depend
	// on which ready channel the select lands on.
	cloneErr, gotResult := guard.wait(ctx, result)
	guardErr := guard.close()

	if ctx.Err() != nil {
		_ = os.RemoveAll(tmpDir)
		return "", ctx.Err()
	}
	if cloneErr == nil {
		return tmpDir, nil
	}
	_ = os.RemoveAll(tmpDir)

	return cloneAttemptError(ctx, repo, fallbackRef, cloneErr, gotResult, guardErr, canFallback)
}

// cloneAttemptError reports a failed clone attempt. A transfer that reported its
// own error is reported with it: a guard trip racing that error must neither
// hide the cause nor send a clone that answered through the git fallback. Only a
// transfer the guard had to abandon is retried through the system git CLI.
func cloneAttemptError(ctx context.Context, repo string, ref plumbing.ReferenceName, cloneErr error, answered bool, guardErr error, canFallback bool) (string, error) {
	if guardErr == nil || answered {
		return "", formatCloneError(repo, cloneErr)
	}
	if !canFallback {
		return "", stalledCloneError(repo, ref, guardErr, nil)
	}
	fbCtx, cancelFB := context.WithTimeout(ctx, cloneTimeout)
	dir, ferr := cloneWithGitCLI(fbCtx, repo, ref)
	cancelFB()
	if ferr == nil {
		return dir, nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if errors.Is(ferr, errGitCLIUnavailable) {
		return "", stalledCloneError(repo, ref, guardErr, nil)
	}
	return "", stalledCloneError(repo, ref, guardErr, ferr)
}

// cloneWithGitCLI runs the system git binary for the same single ref, bounded
// by ctx, without ever prompting for credentials.
func cloneWithGitCLI(ctx context.Context, repo string, ref plumbing.ReferenceName) (string, error) {
	gitBin, err := gitLookPath()
	if err != nil {
		return "", fmt.Errorf("%w: %v", errGitCLIUnavailable, err)
	}
	tmpDir, err := os.MkdirTemp("", cloneTempPattern)
	if err != nil {
		return "", fmt.Errorf("creating temp dir: %w", err)
	}

	args := []string{"clone", "--depth", "1", "--single-branch", "--no-tags"}
	if ref != "" && ref != plumbing.HEAD {
		args = append(args, "--branch", ref.Short())
	}
	args = append(args, "--", repo, tmpDir)

	cmd := exec.CommandContext(ctx, gitBin, args...)
	isolateGitProcess(cmd)
	cmd.Env = gitCLIEnv()
	cmd.Stdout = io.Discard
	var stderr strings.Builder
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		_ = os.RemoveAll(tmpDir)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("git clone: %w: %s", err, summarizeStderr(stderr.String()))
	}
	return tmpDir, nil
}

// summarizeStderr keeps a git failure readable: the last few non-empty lines,
// capped, so a huge progress log cannot flood the error.
func summarizeStderr(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > 3 {
		lines = lines[len(lines)-3:]
	}
	out := strings.TrimSpace(strings.Join(lines, "; "))
	if len(out) > 500 {
		out = out[:500] + "…"
	}
	if out == "" {
		return "no output"
	}
	return out
}

// stalledCloneError names the repo, why the clone was aborted, and whether the
// git fallback also failed, so one dead source reports clearly while the sync
// continues with the others.
func stalledCloneError(repo string, ref plumbing.ReferenceName, cause, fallbackErr error) error {
	target := redactURL(repo)
	if ref != "" && ref != plumbing.HEAD {
		target += "@" + ref.Short()
	}
	msg := fmt.Sprintf("cloning %s: %v", target, cause)
	if fallbackErr != nil {
		msg += fmt.Sprintf(" (git CLI fallback failed: %v)", redactError(fallbackErr))
	}
	msg += fmt.Sprintf("; raise the budget with --clone-stall-timeout/--clone-timeout or %s/%s", envCloneStallTimeout, envCloneTimeout)
	return &ExitError{
		ExitCode:  ExitRuntime,
		Code:      "CLONE_STALLED",
		Message:   msg,
		Retryable: true,
		Err:       cause,
	}
}

// resolveLatestTag lists a remote's tags and returns the newest by semver-aware
// comparison: the highest valid semver tag wins, and when no tag is a valid
// semver the tag whose commit is newest wins. Listing is read-only; the selected
// tag is later cloned through the existing cloneRepo ref path.
func resolveLatestTag(repo string) (string, error) {
	return resolveLatestTagContext(context.Background(), repo)
}

func resolveLatestTagContext(ctx context.Context, repo string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	auth := gitAuthForRepoContext(ctx, repo)
	names, err := listRemoteTagsContext(ctx, repo, auth)
	if err != nil {
		return "", err
	}
	if len(names) == 0 {
		return "", notFoundErrorf("no tags found in %s", redactURL(repo))
	}
	if best, ok := newestSemverTag(names); ok {
		return best, nil
	}
	return newestTagByCommitDateContext(ctx, repo, auth, names)
}

// listRemoteTagsContext returns the short names of every tag advertised by the remote,
// folding peeled ("^{}") duplicates away.
func listRemoteTagsContext(ctx context.Context, repo string, auth []client.Option) ([]string, error) {
	rem := git.NewRemote(memory.NewStorage(), &gitconfig.RemoteConfig{
		Name: "origin",
		URLs: []string{repo},
	})
	// Listing has no progress signal, so the overall clone budget bounds a child
	// context: the parent staying alive is what tells a budget trip from a cancel.
	listCtx, cancel := context.WithTimeout(ctx, cloneTimeout)
	defer cancel()
	refs, err := rem.ListContext(listCtx, &git.ListOptions{ClientOptions: auth})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, stalledCloneError(repo, "", errCloneTimeout, nil)
		}
		return nil, formatCloneError(repo, err)
	}
	seen := make(map[string]bool)
	var names []string
	for _, r := range refs {
		if !r.Name().IsTag() {
			continue
		}
		name := strings.TrimSuffix(r.Name().Short(), "^{}")
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names, nil
}

// newestSemverTag returns the highest valid semver tag, comparing numeric
// components (so v10 outranks v2) rather than lexically.
func newestSemverTag(names []string) (string, bool) {
	var best string
	var bestV semver
	found := false
	for _, name := range names {
		v, ok := parseSemver(name)
		if !ok {
			continue
		}
		if !found || v.compare(bestV) > 0 {
			best, bestV, found = name, v, true
		}
	}
	return best, found
}

// semver is a loose semantic version: the leading "v" is optional and missing
// minor or patch components default to zero.
type semver struct {
	major, minor, patch int
	pre                 string
}

var semverRe = regexp.MustCompile(`^v?(\d+)(?:\.(\d+))?(?:\.(\d+))?(?:[-+](.*))?$`)

// parseSemver parses a loose semantic version, returning false for tags that are
// not version-numbered.
func parseSemver(s string) (semver, bool) {
	m := semverRe.FindStringSubmatch(s)
	if m == nil {
		return semver{}, false
	}
	var v semver
	var err error
	if v.major, err = strconv.Atoi(m[1]); err != nil {
		return semver{}, false
	}
	if m[2] != "" {
		if v.minor, err = strconv.Atoi(m[2]); err != nil {
			return semver{}, false
		}
	}
	if m[3] != "" {
		if v.patch, err = strconv.Atoi(m[3]); err != nil {
			return semver{}, false
		}
	}
	v.pre = m[4]
	return v, true
}

// compare orders two versions negative, zero, or positive. A release outranks
// any pre-release of the same numeric version.
func (a semver) compare(b semver) int {
	for _, d := range [][2]int{{a.major, b.major}, {a.minor, b.minor}, {a.patch, b.patch}} {
		if d[0] != d[1] {
			if d[0] < d[1] {
				return -1
			}
			return 1
		}
	}
	switch {
	case a.pre == b.pre:
		return 0
	case a.pre == "":
		return 1
	case b.pre == "":
		return -1
	default:
		return strings.Compare(a.pre, b.pre)
	}
}

// newestTagByCommitDateContext is the fallback ordering for repositories whose tags are
// not semantic versions: it fetches the tags into memory and returns the one
// pointing at the most recent commit.
func newestTagByCommitDateContext(ctx context.Context, repo string, auth []client.Option, names []string) (string, error) {
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}

	storer := memory.NewStorage()
	rem := git.NewRemote(storer, &gitconfig.RemoteConfig{
		Name: "origin",
		URLs: []string{repo},
	})
	fetchCtx, cancel := context.WithTimeout(ctx, cloneTimeout)
	defer cancel()
	err := rem.FetchContext(fetchCtx, &git.FetchOptions{
		ClientOptions: auth,
		RefSpecs:      []gitconfig.RefSpec{"+refs/tags/*:refs/tags/*"},
	})
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "", stalledCloneError(repo, "", errCloneTimeout, nil)
	}
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return "", formatCloneError(repo, err)
	}

	iter, err := storer.IterReferences()
	if err != nil {
		return "", fmt.Errorf("reading fetched tags: %w", err)
	}
	defer iter.Close()

	best := ""
	var bestWhen time.Time
	err = iter.ForEach(func(r *plumbing.Reference) error {
		if !r.Name().IsTag() {
			return nil
		}
		name := strings.TrimSuffix(r.Name().Short(), "^{}")
		if !want[name] {
			return nil
		}
		when, ok := tagCommitTime(storer, r.Hash())
		if !ok {
			return nil
		}
		if best == "" || when.After(bestWhen) {
			best, bestWhen = name, when
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if best == "" {
		return "", notFoundErrorf("no tags found in %s", redactURL(repo))
	}
	return best, nil
}

// tagCommitTime returns the commit time a tag ultimately points at, peeling an
// annotated tag object when necessary.
func tagCommitTime(storer *memory.Storage, hash plumbing.Hash) (time.Time, bool) {
	obj, err := storer.EncodedObject(plumbing.AnyObject, hash)
	if err != nil {
		return time.Time{}, false
	}
	switch obj.Type() {
	case plumbing.CommitObject:
		c, err := gitobject.GetCommit(storer, hash)
		if err != nil {
			return time.Time{}, false
		}
		return c.Committer.When, true
	case plumbing.TagObject:
		t, err := gitobject.GetTag(storer, hash)
		if err != nil {
			return time.Time{}, false
		}
		return tagCommitTime(storer, t.Target)
	default:
		return time.Time{}, false
	}
}
