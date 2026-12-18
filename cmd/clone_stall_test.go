package cmd

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
)

// cloneFixture is a local repo with three linear commits, two tags, and one
// extra branch, so a shallow single-ref clone is distinguishable from a full one.
type cloneFixture struct {
	dir    string
	h1, h2 plumbing.Hash
}

func newCloneFixture(t *testing.T) cloneFixture {
	t.Helper()
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}
	commit := func(msg string) plumbing.Hash {
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(msg+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add("SKILL.md"); err != nil {
			t.Fatal(err)
		}
		h, err := wt.Commit(msg, &git.CommitOptions{Author: &object.Signature{
			Name: "tester", Email: "tester@example.com", When: time.Now(),
		}})
		if err != nil {
			t.Fatalf("commit %s: %v", msg, err)
		}
		return h
	}
	f := cloneFixture{dir: dir}
	f.h1 = commit("one")
	f.h2 = commit("two")
	commit("three")
	if _, err := repo.CreateTag("v1.0.0", f.h1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateTag("v2.0.0", f.h2, nil); err != nil {
		t.Fatal(err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName("side"), f.h2)); err != nil {
		t.Fatal(err)
	}
	return f
}

// assertShallowClone fails unless the clone records a shallow boundary and its
// head's parent object was not fetched (more than one commit of history).
func assertShallowClone(t *testing.T, dir string) {
	t.Helper()
	r, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatalf("PlainOpen: %v", err)
	}
	shallow, err := r.Storer.Shallow()
	if err != nil {
		t.Fatalf("Shallow: %v", err)
	}
	if len(shallow) == 0 {
		t.Fatalf("clone is not shallow: %s has no shallow commits", dir)
	}
	head, err := r.Head()
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	c, err := r.CommitObject(head.Hash())
	if err != nil {
		t.Fatalf("head commit %s missing: %v", head.Hash(), err)
	}
	if c.NumParents() > 0 {
		if _, err := r.CommitObject(c.ParentHashes[0]); err == nil {
			t.Fatalf("parent of %s was fetched: clone carries more than depth 1", head.Hash())
		}
	}
}

// refNames lists every local reference under the clone.
func refNames(t *testing.T, dir string) []string {
	t.Helper()
	r, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatalf("PlainOpen: %v", err)
	}
	iter, err := r.References()
	if err != nil {
		t.Fatalf("References: %v", err)
	}
	defer iter.Close()
	var names []string
	if err := iter.ForEach(func(ref *plumbing.Reference) error {
		names = append(names, ref.Name().String())
		return nil
	}); err != nil {
		t.Fatalf("iterating references: %v", err)
	}
	return names
}

func assertNoRef(t *testing.T, dir, name string) {
	t.Helper()
	for _, got := range refNames(t, dir) {
		if got == name {
			t.Fatalf("clone fetched %s, want only the pinned ref", name)
		}
	}
}

func readSkill(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if err != nil {
		t.Fatalf("reading SKILL.md: %v", err)
	}
	return string(data)
}

func TestCloneDefaultBranchIsShallowAndTagless(t *testing.T) {
	f := newCloneFixture(t)
	dir, err := cloneRepo(f.dir, "")
	if err != nil {
		t.Fatalf("cloneRepo(default): %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	if got := readSkill(t, dir); !strings.Contains(got, "three") {
		t.Fatalf("default clone content = %q", got)
	}
	assertShallowClone(t, dir)
	assertNoRef(t, dir, "refs/tags/v1.0.0")
	assertNoRef(t, dir, "refs/tags/v2.0.0")
	assertNoRef(t, dir, "refs/heads/side")
}

func TestClonePinnedBranchIsShallowAndTagless(t *testing.T) {
	f := newCloneFixture(t)
	dir, err := cloneRepo(f.dir, "side")
	if err != nil {
		t.Fatalf("cloneRepo(side): %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	if got := readSkill(t, dir); !strings.Contains(got, "two") {
		t.Fatalf("branch clone content = %q", got)
	}
	assertShallowClone(t, dir)
	assertNoRef(t, dir, "refs/tags/v1.0.0")
	assertNoRef(t, dir, "refs/tags/v2.0.0")
}

func TestClonePinnedTagIsShallowAndSingleTag(t *testing.T) {
	f := newCloneFixture(t)
	dir, err := cloneRepo(f.dir, "v2.0.0")
	if err != nil {
		t.Fatalf("cloneRepo(v2.0.0): %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	if got := readSkill(t, dir); !strings.Contains(got, "two") {
		t.Fatalf("tag clone content = %q", got)
	}
	assertShallowClone(t, dir)
	assertNoRef(t, dir, "refs/tags/v1.0.0")
	assertNoRef(t, dir, "refs/heads/side")
}

// hangingGitServer accepts a smart-HTTP clone request, sends headers, and then
// never writes a byte: a transfer that makes no progress and no pack writes.
func hangingGitServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	return srv
}

// withoutGitCLI disables the git fallback for the duration of the test.
func withoutGitCLI(t *testing.T) {
	t.Helper()
	prev := gitLookPath
	gitLookPath = func() (string, error) { return "", errors.New("git unavailable") }
	t.Cleanup(func() { gitLookPath = prev })
}

// wedgedClone replaces the go-git transfer with one that never returns and never
// observes cancellation: the state a signal must still be able to escape.
func wedgedClone(t *testing.T) {
	t.Helper()
	release := make(chan struct{})
	started := make(chan struct{})
	prev := plainCloneContext
	plainCloneContext = func(context.Context, string, *git.CloneOptions) (*git.Repository, error) {
		close(started)
		<-release
		return nil, errors.New("released")
	}
	t.Cleanup(func() {
		// The abandoned goroutine read the seam before blocking, so restoring
		// the real clone after it starts is race-free.
		<-started
		plainCloneContext = prev
		close(release)
	})
}

// withCloneBudget lowers both clone budgets for the duration of the test.
func withCloneBudget(t *testing.T, stall, overall time.Duration) {
	t.Helper()
	prevStall, prevOverall := cloneStallTimeout, cloneTimeout
	cloneStallTimeout, cloneTimeout = stall, overall
	t.Cleanup(func() { cloneStallTimeout, cloneTimeout = prevStall, prevOverall })
}

// isolatedTmpDir points os.MkdirTemp and os.TempDir at a directory this test
// owns, so leftover clone directories are observable on every platform (Windows
// reads TMP/TEMP, not TMPDIR).
func isolatedTmpDir(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	return tmp
}

// assertDirEmpty (add_test.go) asserts the temp dir holds no leftover clone.

// TestCloneBudgetsResolveFromEnv covers the variables that every cloning
// command reads (sage add/import/install never pass through sync's flags).
func TestCloneBudgetsResolveFromEnv(t *testing.T) {
	t.Setenv("SAGE_CLONE_STALL_TIMEOUT", "45s")
	t.Setenv("SAGE_CLONE_TIMEOUT", "90")
	if got := cloneStallTimeoutDefault(); got != 45*time.Second {
		t.Errorf("stall budget from duration = %v, want 45s", got)
	}
	if got := cloneTimeoutDefault(); got != 90*time.Second {
		t.Errorf("overall budget from bare seconds = %v, want 90s", got)
	}
	t.Setenv("SAGE_CLONE_STALL_TIMEOUT", "not-a-duration")
	t.Setenv("SAGE_CLONE_TIMEOUT", "-5")
	if got := cloneStallTimeoutDefault(); got != defaultCloneStallTimeout {
		t.Errorf("invalid stall budget = %v, want the default %v", got, defaultCloneStallTimeout)
	}
	if got := cloneTimeoutDefault(); got != defaultCloneTimeout {
		t.Errorf("non-positive budget = %v, want the default %v", got, defaultCloneTimeout)
	}
}

func TestCloneStallAbortsWithNamedErrorAndCleansUp(t *testing.T) {
	tmp := isolatedTmpDir(t)
	withCloneBudget(t, 150*time.Millisecond, 20*time.Second)
	withoutGitCLI(t)

	srv := hangingGitServer(t)
	repo := srv.URL + "/stablyai/orca.git"

	start := time.Now()
	dir, err := cloneRepo(repo, "")
	elapsed := time.Since(start)

	if err == nil {
		_ = os.RemoveAll(dir)
		t.Fatal("expected a stalled clone to fail, got nil")
	}
	if dir != "" {
		t.Fatalf("expected no directory on failure, got %q", dir)
	}
	if !errors.Is(err, errCloneStalled) {
		t.Fatalf("expected errCloneStalled, got %v", err)
	}
	if !strings.Contains(err.Error(), "stablyai/orca") {
		t.Fatalf("error does not name the repo: %v", err)
	}
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode != ExitRuntime {
		t.Fatalf("expected runtime exit code, got %v", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("stall guard took %s, want an abort near the 150ms budget", elapsed)
	}
	assertDirEmpty(t, tmp)
}

// TestCloneParentCancelAbortsWedgedTransfer covers Ctrl-C on a wedged clone: the
// caller must return promptly with the parent's cancellation rather than wait
// out the stall budget and leak the temp dir.
func TestCloneParentCancelAbortsWedgedTransfer(t *testing.T) {
	tmp := isolatedTmpDir(t)
	withCloneBudget(t, 10*time.Second, 20*time.Second)
	wedgedClone(t)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	time.AfterFunc(100*time.Millisecond, cancel)

	start := time.Now()
	dir, err := cloneToTemp(ctx, "https://example.invalid/stablyai/orca.git", shallowCloneOptions(plumbing.HEAD, nil), plumbing.HEAD, false)
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if dir != "" {
		t.Fatalf("expected no directory on cancellation, got %q", dir)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("cancel took %s, want an abort near the 100ms mark", elapsed)
	}
	assertDirEmpty(t, tmp)
}

// cancellationEchoClone replaces the go-git transfer with one that honours the
// guard's cancel and returns it, the way go-git surfaces its dead context once a
// stall aborts the transfer.
func cancellationEchoClone(t *testing.T) {
	t.Helper()
	prev := plainCloneContext
	plainCloneContext = func(ctx context.Context, _ string, _ *git.CloneOptions) (*git.Repository, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	t.Cleanup(func() { plainCloneContext = prev })
}

// TestCloneStallSurvivesCancellationEcho covers a stalling transfer whose answer
// is the cancellation the guard just issued. That answer races the tripped
// signal into the waiter, and used to be reported as a bare context cancellation
// about half the time; the stall must win whichever ready channel it observes.
func TestCloneStallSurvivesCancellationEcho(t *testing.T) {
	tmp := isolatedTmpDir(t)
	withCloneBudget(t, 150*time.Millisecond, 20*time.Second)
	withoutGitCLI(t)
	cancellationEchoClone(t)

	dir, err := cloneToTemp(context.Background(), "https://example.invalid/stablyai/orca.git", shallowCloneOptions(plumbing.HEAD, nil), plumbing.HEAD, false)
	if dir != "" {
		_ = os.RemoveAll(dir)
		t.Fatalf("expected no directory on a stalled clone, got %q", dir)
	}
	if !errors.Is(err, errCloneStalled) {
		t.Fatalf("expected errCloneStalled, got %v", err)
	}
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != "CLONE_STALLED" {
		t.Fatalf("expected a CLONE_STALLED error, got %v", err)
	}
	assertDirEmpty(t, tmp)
}

// TestCloneGuardWaitReportsStallWhenBothSignalsReady pins the ordering directly:
// with the guard already tripped and a cancellation echo already delivered, both
// cases are ready at the same instant, so no select order may change the result.
func TestCloneGuardWaitReportsStallWhenBothSignalsReady(t *testing.T) {
	g := newCloneGuard(context.Background(), t.TempDir(), time.Hour, time.Hour)
	g.fail(errCloneStalled)

	result := make(chan error, 1)
	result <- context.Canceled

	got, answered := g.wait(context.Background(), result)
	if answered {
		t.Fatalf("cancellation echo was taken as the transfer's own answer: %v", got)
	}
	if !errors.Is(got, errCloneStalled) {
		t.Fatalf("expected errCloneStalled, got %v", got)
	}
	if err := g.close(); !errors.Is(err, errCloneStalled) {
		t.Fatalf("close lost the stall reason: %v", err)
	}
}

// TestCloneGuardWaitKeepsTransportAnswer makes sure the guard only reclaims a
// cancellation echo: a transfer that reported a real failure as the guard trips
// keeps its own error, and one that answered without any trip is not renamed.
func TestCloneGuardWaitKeepsTransportAnswer(t *testing.T) {
	tripped := newCloneGuard(context.Background(), t.TempDir(), time.Hour, time.Hour)
	tripped.fail(errCloneStalled)
	t.Cleanup(func() { _ = tripped.close() })
	transportErr := errors.New("dial tcp 10.0.0.1:443: connection refused")
	result := make(chan error, 1)
	result <- transportErr
	if got, answered := tripped.wait(context.Background(), result); !answered || !errors.Is(got, transportErr) {
		t.Fatalf("transport answer lost to the guard trip: got %v answered=%v", got, answered)
	}

	untripped := newCloneGuard(context.Background(), t.TempDir(), time.Hour, time.Hour)
	t.Cleanup(func() { _ = untripped.close() })
	echo := make(chan error, 1)
	echo <- context.Canceled
	if got, answered := untripped.wait(context.Background(), echo); !answered || !errors.Is(got, context.Canceled) {
		t.Fatalf("untripped cancellation was renamed: got %v answered=%v", got, answered)
	}
}

// TestCloneAttemptErrorPrefersTransportError covers a clone that reported its own
// failure as the guard trips: the transport's error must be reported and the
// doomed clone must not be retried through git, while a transfer the guard had
// to abandon still reports the stall.
func TestCloneAttemptErrorPrefersTransportError(t *testing.T) {
	repo := "https://example.invalid/stablyai/orca.git"
	realErr := errors.New("dial tcp 10.0.0.1:443: connection refused")

	fallbackRan := false
	prev := gitLookPath
	gitLookPath = func() (string, error) {
		fallbackRan = true
		return "", errGitCLIUnavailable
	}
	t.Cleanup(func() { gitLookPath = prev })

	dir, err := cloneAttemptError(context.Background(), repo, plumbing.HEAD, realErr, true, errCloneStalled, true)
	if fallbackRan {
		t.Fatal("git fallback ran for a clone that reported its own error")
	}
	if dir != "" {
		t.Fatalf("expected no directory, got %q", dir)
	}
	var exitErr *ExitError
	if errors.As(err, &exitErr) && exitErr.Code == "CLONE_STALLED" {
		t.Fatalf("guard trip masked the transport error: %v", err)
	}
	if !errors.Is(err, realErr) {
		t.Fatalf("expected the transport error, got %v", err)
	}

	_, err = cloneAttemptError(context.Background(), repo, plumbing.HEAD, nil, false, errCloneStalled, false)
	if !errors.Is(err, errCloneStalled) {
		t.Fatalf("expected the stall for an abandoned transfer, got %v", err)
	}
}

// TestResolveLatestTagTimesOutWithNamedError covers tag discovery, which has no
// progress signal: the overall budget must surface as a named stall, not as a
// bare deadline or an unbounded wait.
func TestResolveLatestTagTimesOutWithNamedError(t *testing.T) {
	withCloneBudget(t, 10*time.Second, 150*time.Millisecond)
	srv := hangingGitServer(t)

	_, err := resolveLatestTagContext(context.Background(), srv.URL+"/stablyai/orca.git")
	if !errors.Is(err, errCloneTimeout) {
		t.Fatalf("expected errCloneTimeout, got %v", err)
	}
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != "CLONE_STALLED" || exitErr.ExitCode != ExitRuntime {
		t.Fatalf("expected a CLONE_STALLED runtime error, got %v", err)
	}
}

func TestCloneGuardResetsWhilePackGrows(t *testing.T) {
	dir := t.TempDir()
	pack := filepath.Join(dir, ".git", "objects", "pack")
	if err := os.MkdirAll(pack, 0o755); err != nil {
		t.Fatal(err)
	}
	// A 1s stall budget against 100ms writes leaves room for scheduler and
	// race-detector jitter: a tick must never see 200ms+ of apparent silence.
	g := newCloneGuard(context.Background(), dir, time.Second, 10*time.Second)
	packFile := filepath.Join(pack, "tmp_pack_0")
	for i := range 8 {
		if err := os.WriteFile(packFile, make([]byte, 1024*(i+1)), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := g.close(); err != nil {
		t.Fatalf("guard tripped despite pack growth: %v", err)
	}
}

// TestCloneGuardResetsWhileWorktreeGrows covers the checkout that follows a
// fetch: the pack is final and no progress is reported, but files keep landing,
// so a slow checkout must not be mistaken for a dead transfer.
func TestCloneGuardResetsWhileWorktreeGrows(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git", "objects", "pack"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "objects", "pack", "final.pack"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	g := newCloneGuard(context.Background(), dir, time.Second, 10*time.Second)
	for i := range 8 {
		if err := os.WriteFile(filepath.Join(dir, "file-"+string(rune('a'+i))), make([]byte, 1024), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := g.close(); err != nil {
		t.Fatalf("guard tripped during a moving checkout: %v", err)
	}
}

// TestCloneGuardFiresOverallTimeout asserts the overall budget trips the guard
// even while the stall budget is quiet: cloneToTemp stops waiting on fired(), so
// a transfer that ignores cancellation must still be abandoned on budget expiry.
func TestCloneGuardFiresOverallTimeout(t *testing.T) {
	g := newCloneGuard(context.Background(), t.TempDir(), 10*time.Second, 50*time.Millisecond)
	select {
	case <-g.fired():
	case <-time.After(2 * time.Second):
		t.Fatal("guard never fired for the overall timeout")
	}
	if err := g.close(); !errors.Is(err, errCloneTimeout) {
		t.Fatalf("expected errCloneTimeout, got %v", err)
	}
}

func TestCloneGuardReportsOverallTimeout(t *testing.T) {
	dir := t.TempDir()
	g := newCloneGuard(context.Background(), dir, 10*time.Second, 50*time.Millisecond)
	time.Sleep(120 * time.Millisecond)
	if err := g.close(); !errors.Is(err, errCloneTimeout) {
		t.Fatalf("expected errCloneTimeout, got %v", err)
	}
}

func TestCloneWithGitCLIClonesPinnedTagShallow(t *testing.T) {
	if _, err := gitLookPath(); err != nil {
		t.Skip("system git not available")
	}
	f := newCloneFixture(t)
	dir, err := cloneWithGitCLI(context.Background(), previewFileURL(t, f.dir), plumbing.NewTagReferenceName("v2.0.0"))
	if err != nil {
		t.Fatalf("cloneWithGitCLI: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	if got := readSkill(t, dir); !strings.Contains(got, "two") {
		t.Fatalf("tag clone content = %q", got)
	}
	assertShallowClone(t, dir)
}
