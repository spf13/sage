package cmd

import (
	"bytes"
	"context"
	"crypto/sha1"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	gitobject "github.com/go-git/go-git/v6/plumbing/object"
)

func TestSparsePatterns(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{name: "single directory", in: []string{"skills/lex"}, want: []string{"skills/lex"}},
		{name: "single file", in: []string{"SKILL.md"}, want: []string{"SKILL.md"}},
		{name: "dedupe and sort", in: []string{"skills/b", "skills/a", "skills/b/"}, want: []string{"skills/a", "skills/b"}},
		{name: "dot segments cleaned", in: []string{"./skills/a/./b"}, want: []string{"skills/a/b"}},
		{name: "glob characters escaped", in: []string{"skills/[ab]?", "we*ird"}, want: []string{`skills/\[ab\]\?`, `we\*ird`}},
		{name: "leading bang escaped", in: []string{"!important"}, want: []string{`\!important`}},
		{name: "inner bang literal", in: []string{"a!b"}, want: []string{"a!b"}},
		{name: "whole repo root", in: []string{"."}, want: nil},
		{name: "empty path is whole repo", in: []string{""}, want: nil},
		{name: "root among paths disables narrowing", in: []string{"skills/a", "."}, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := sparsePatterns(tc.in)
			if err != nil {
				t.Fatalf("sparsePatterns(%q): %v", tc.in, err)
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("sparsePatterns(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestSparsePatternBackslash covers a path holding a literal backslash: on
// Windows it is a separator and normalizes to "/", elsewhere it is a character
// that must be escaped for the pattern to match it literally.
func TestSparsePatternBackslash(t *testing.T) {
	want := `skills\\a`
	if runtime.GOOS == "windows" {
		want = "skills/a"
	}
	got, err := sparsePatterns([]string{`skills\a`})
	if err != nil {
		t.Fatalf("sparsePatterns: %v", err)
	}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("sparsePatterns = %q, want [%q]", got, want)
	}
}

func TestSparsePatternsRejectEscapes(t *testing.T) {
	for _, p := range []string{"..", "../elsewhere", "a/../../b", "/etc/passwd", "skills/a\nb"} {
		if _, err := sparsePatterns([]string{p}); err == nil {
			t.Errorf("sparsePatterns(%q) accepted an unsafe path", p)
		}
	}
}

// withSparseFallbackLog records fallback notices for one test, resetting the
// process-wide once so each test observes its own first fallback.
func withSparseFallbackLog(t *testing.T) *[]string {
	t.Helper()
	prevLog := sparseFallbackLog
	var notices []string
	resetSparseFallback()
	sparseFallbackLog = func(format string, args ...any) {
		notices = append(notices, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() {
		sparseFallbackLog = prevLog
		resetSparseFallback()
	})
	return &notices
}

// sparseFixture is a source repo with one wanted skill directory, one skipped
// sibling, and a large blob outside the wanted path.
type sparseFixture struct {
	dir       string
	hash      plumbing.Hash
	heavyBlob string
	wantBlob  string
}

const (
	sparseWantedPath   = "skills/wanted/SKILL.md"
	sparseUnwantedPath = "skills/unwanted/SKILL.md"
	sparseHeavyPath    = "assets/heavy.bin"
)

func newSparseFixture(t *testing.T) sparseFixture {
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
	files := map[string][]byte{
		sparseWantedPath:   []byte("wanted skill\n"),
		sparseUnwantedPath: []byte("unwanted skill\n"),
		sparseHeavyPath:    bytes.Repeat([]byte("x"), 1<<21),
	}
	for name, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, content, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add(name); err != nil {
			t.Fatalf("Add(%s): %v", name, err)
		}
	}
	hash, err := wt.Commit("fixture", &git.CommitOptions{Author: &gitobject.Signature{
		Name: "tester", Email: "tester@example.com", When: time.Now(),
	}})
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if _, err := repo.CreateTag("v1.0.0", hash, nil); err != nil {
		t.Fatalf("CreateTag: %v", err)
	}
	return sparseFixture{
		dir:       dir,
		hash:      hash,
		heavyBlob: gitBlobHash(files[sparseHeavyPath]),
		wantBlob:  gitBlobHash(files[sparseWantedPath]),
	}
}

// gitBlobHash computes the object id a blob with content would get, so a test
// can ask whether that blob was downloaded.
func gitBlobHash(content []byte) string {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(content))
	_, _ = h.Write(content)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// filterBareRepo publishes src as a bare repo that honors blob filters and
// returns a file:// URL that forces the upload-pack protocol (a plain path
// clone would hardlink everything locally and download nothing).
func filterBareRepo(t *testing.T, src string) string {
	t.Helper()
	gitBin := requireSystemGit(t)
	bare := filepath.Join(t.TempDir(), "bare.git")
	runGitCmd(t, "", gitBin, "clone", "--bare", "--quiet", src, bare)
	runGitCmd(t, "", gitBin, "-C", bare, "config", "uploadpack.allowFilter", "true")
	return previewFileURL(t, bare)
}

func requireSystemGit(t *testing.T) string {
	t.Helper()
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("system git not available: sparse partial clone not exercised")
	}
	out, err := exec.Command(gitBin, "version").Output()
	if err != nil {
		t.Skipf("git version probing failed: %v", err)
	}
	m := gitVersionRe.FindStringSubmatch(strings.TrimSpace(string(out)))
	if m == nil {
		t.Skipf("unrecognized git version output %q", out)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < sparseCheckoutMinMajor || (major == sparseCheckoutMinMajor && minor < sparseCheckoutMinMinor) {
		t.Skipf("git %s predates sparse partial clones (need 2.27)", strings.TrimSpace(string(out)))
	}
	return gitBin
}

func runGitCmd(t *testing.T, dir, gitBin string, args ...string) string {
	t.Helper()
	cmd := exec.Command(gitBin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// localObjects lists the objects present in the clone's own object database,
// which is what a partial clone is supposed to leave incomplete.
func localObjects(t *testing.T, dir, gitBin string) map[string]bool {
	t.Helper()
	out := runGitCmd(t, dir, gitBin, "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)")
	present := make(map[string]bool)
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		if len(fields) > 0 {
			present[fields[0]] = true
		}
	}
	return present
}

// TestClonePathsSparseCheckout is the end-to-end proof: against a local bare
// repo that honors filters, only the requested path's blobs land in the clone.
func TestClonePathsSparseCheckout(t *testing.T) {
	requireSystemGit(t)
	isolatedTmpDir(t)
	withSparseFallbackLog(t)
	f := newSparseFixture(t)
	url := filterBareRepo(t, f.dir)

	for _, ref := range []struct{ name, ref string }{
		{"default branch", ""},
		{"branch", "master"},
		{"tag", "v1.0.0"},
	} {
		t.Run(ref.name, func(t *testing.T) {
			dir, err := cloneRepoPathsContext(context.Background(), url, ref.ref, []string{"skills/wanted"})
			if err != nil {
				t.Fatalf("cloneRepoPathsContext(%q): %v", ref.ref, err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })

			got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(sparseWantedPath)))
			if err != nil || string(got) != "wanted skill\n" {
				t.Fatalf("wanted path not checked out: %q, %v", got, err)
			}
			for _, skipped := range []string{"skills/unwanted", "assets"} {
				if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(skipped))); !os.IsNotExist(err) {
					t.Fatalf("%s should not be in a sparse checkout (stat err = %v)", skipped, err)
				}
			}

			gitBin := requireSystemGit(t)
			present := localObjects(t, dir, gitBin)
			if !present[f.wantBlob] {
				t.Errorf("wanted blob %s missing from the clone", f.wantBlob)
			}
			if present[f.heavyBlob] {
				t.Errorf("blob %s outside the requested path was downloaded", f.heavyBlob)
			}
			if got := runGitCmd(t, dir, gitBin, "config", "--get", "remote.origin.promisor"); strings.TrimSpace(got) != "true" {
				t.Errorf("clone is not partial: promisor = %q", got)
			}
		})
	}
}

// TestClonePathsFallbackSelection covers each reason the sparse path is
// skipped: no git, an old git, a failing git, and a commit SHA.
func TestClonePathsFallbackSelection(t *testing.T) {
	f := newSparseFixture(t)
	url := previewFileURL(t, f.dir)

	writeGitStub := func(t *testing.T, script string) string {
		t.Helper()
		binDir := t.TempDir()
		gitStub := filepath.Join(binDir, "git")
		if err := os.WriteFile(gitStub, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return gitStub
	}
	withGitStub := func(t *testing.T, gitStub string) {
		t.Helper()
		prev := gitLookPath
		gitLookPath = func() (string, error) { return gitStub, nil }
		t.Cleanup(func() { gitLookPath = prev })
	}
	fullCloneHasHeavy := func(t *testing.T, dir string) {
		t.Helper()
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(sparseHeavyPath))); err != nil {
			t.Fatalf("fallback clone is missing %s: %v", sparseHeavyPath, err)
		}
	}

	t.Run("no git on PATH", func(t *testing.T) {
		isolatedTmpDir(t)
		notices := withSparseFallbackLog(t)
		prev := gitLookPath
		gitLookPath = func() (string, error) { return "", errGitCLIUnavailable }
		t.Cleanup(func() { gitLookPath = prev })

		dir, err := cloneRepoPathsContext(context.Background(), url, "", []string{"skills/wanted"})
		if err != nil {
			t.Fatalf("clone: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		fullCloneHasHeavy(t, dir)
		if len(*notices) != 1 || !strings.Contains((*notices)[0], "git") {
			t.Fatalf("fallback notices = %q, want one naming git", *notices)
		}

		// A second fallback must not repeat the notice.
		dir2, err := cloneRepoPathsContext(context.Background(), url, "", []string{"skills/wanted"})
		if err != nil {
			t.Fatalf("second clone: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir2) })
		if len(*notices) != 1 {
			t.Fatalf("fallback logged %d times, want once", len(*notices))
		}
	})

	t.Run("git older than 2.27", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("the git stub is a shell script")
		}
		isolatedTmpDir(t)
		notices := withSparseFallbackLog(t)
		withGitStub(t, writeGitStub(t, "#!/bin/sh\nprintf 'git version 2.26.3\\n'\nexit 0\n"))

		dir, err := cloneRepoPathsContext(context.Background(), url, "", []string{"skills/wanted"})
		if err != nil {
			t.Fatalf("clone: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		fullCloneHasHeavy(t, dir)
		if len(*notices) != 1 || !strings.Contains((*notices)[0], "2.26.3") {
			t.Fatalf("fallback notices = %q, want one naming 2.26.3", *notices)
		}
	})

	t.Run("git rejects the sparse steps", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("the git stub is a shell script")
		}
		isolatedTmpDir(t)
		notices := withSparseFallbackLog(t)
		withGitStub(t, writeGitStub(t, "#!/bin/sh\n"+
			"if [ \"$1\" = version ]; then printf 'git version 2.47.0\\n'; exit 0; fi\n"+
			"printf 'fatal: filtering not supported\\n' >&2\nexit 3\n"))

		dir, err := cloneRepoPathsContext(context.Background(), url, "", []string{"skills/wanted"})
		if err != nil {
			t.Fatalf("clone: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		fullCloneHasHeavy(t, dir)
		if len(*notices) != 1 || !strings.Contains((*notices)[0], "filtering not supported") {
			t.Fatalf("fallback notices = %q, want one carrying git's error", *notices)
		}
	})

	t.Run("commit SHA keeps the full clone", func(t *testing.T) {
		isolatedTmpDir(t)
		notices := withSparseFallbackLog(t)
		dir, err := cloneRepoPathsContext(context.Background(), url, f.hash.String(), []string{"skills/wanted"})
		if err != nil {
			t.Fatalf("clone: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		fullCloneHasHeavy(t, dir)
		if len(*notices) != 0 {
			t.Fatalf("SHA clone should not attempt or report a sparse fallback, got %q", *notices)
		}
	})
}

// sparseStepStub writes a git stub that answers `version`, records each sparse
// step's argv, and exits 0 unless failOn names a substring the step must fail on.
func sparseStepStub(t *testing.T, failOn string) (gitBin, audit string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the git stub is a shell script")
	}
	binDir := t.TempDir()
	gitBin = filepath.Join(binDir, "git")
	audit = filepath.Join(binDir, "audit")
	fail := ""
	if failOn != "" {
		fail = "case \"$*\" in *" + failOn + "*) printf 'boom\\n' >&2; exit 1;; esac\n"
	}
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = version ]; then printf 'git version 2.47.0\\n'; exit 0; fi\n" +
		"printf '%s\\n' \"$*\" >> \"" + audit + "\"\n" +
		fail +
		"exit 0\n"
	if err := os.WriteFile(gitBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return gitBin, audit
}

func useGitStub(t *testing.T, gitBin string) {
	t.Helper()
	prev := gitLookPath
	gitLookPath = func() (string, error) { return gitBin, nil }
	t.Cleanup(func() { gitLookPath = prev })
}

// TestSparseClonePinsCheckoutConfig proves every sparse step pins the checkout
// bytes: a Windows git with core.autocrlf on would otherwise rewrite files to
// CRLF and make preview report drift on every run.
func TestSparseClonePinsCheckoutConfig(t *testing.T) {
	isolatedTmpDir(t)
	gitBin, audit := sparseStepStub(t, "")
	useGitStub(t, gitBin)

	dir, err := sparseCloneContext(context.Background(), "https://example.invalid/repo.git", "", []string{"skills/wanted"})
	if err != nil {
		t.Fatalf("sparseCloneContext: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	raw, err := os.ReadFile(audit)
	if err != nil {
		t.Fatalf("reading git argv: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("recorded %d git steps, want 3:\n%s", len(lines), raw)
	}
	for i, sub := range []string{" clone ", " sparse-checkout set --no-cone skills/wanted", " checkout"} {
		line := lines[i]
		if !strings.HasPrefix(line, "-c core.autocrlf=false -c core.eol=lf ") {
			t.Errorf("step %d does not pin the checkout config: %s", i+1, line)
		}
		if !strings.Contains(line, sub) {
			t.Errorf("step %d = %q, want it to contain %q", i+1, line, sub)
		}
	}
}

// TestSparseCloneNamesTheFailingStep reports the git subcommand, not the -C
// flag, when a sparse step fails.
func TestSparseCloneNamesTheFailingStep(t *testing.T) {
	isolatedTmpDir(t)
	gitBin, _ := sparseStepStub(t, "sparse-checkout")
	useGitStub(t, gitBin)

	_, err := sparseCloneContext(context.Background(), "https://example.invalid/repo.git", "", []string{"skills/wanted"})
	if err == nil {
		t.Fatal("sparseCloneContext succeeded against a failing stub")
	}
	msg := err.Error()
	if !strings.Contains(msg, "git sparse-checkout:") {
		t.Errorf("error does not name the failing step: %v", err)
	}
	if strings.Contains(msg, "git -C:") {
		t.Errorf("error reports the flag instead of the subcommand: %v", err)
	}
}

// TestSparseCloneRejectsUnsupportedRef keeps the caller's guarantee that only a
// branch or tag is attempted through --branch; anything else is a fallback.
func TestSparseCloneRejectsUnsupportedRef(t *testing.T) {
	tmp := isolatedTmpDir(t)
	_, err := sparseCloneContext(context.Background(), "file:///nonexistent/repo.git", plumbing.ReferenceName("refs/remotes/origin/head"), []string{"skills/wanted"})
	if err == nil {
		t.Fatal("sparseCloneContext accepted a non-branch, non-tag ref")
	}
	assertDirEmpty(t, tmp)
}

// TestSweepStaleClones proves old leftovers are reclaimed, fresh ones and ones
// a live process holds are not.
func TestSweepStaleClones(t *testing.T) {
	root := t.TempDir()
	now := time.Now()

	fresh := filepath.Join(root, "sage-clone-fresh")
	stale := filepath.Join(root, "sage-clone-stale")
	unrelated := filepath.Join(root, "other-dir")
	for _, dir := range []string{fresh, stale, unrelated} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ageDir(t, stale, 7*time.Hour)

	if got := sweepStaleClones(root, now); got != 1 {
		t.Fatalf("sweepStaleClones = %d, want 1", got)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale clone survived: %v", err)
	}
	for _, keep := range []string{fresh, unrelated} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("sweep removed %s: %v", filepath.Base(keep), err)
		}
	}

	if runtime.GOOS != "linux" {
		t.Skip("live-process detection reads /proc; not testable here")
	}
	held := filepath.Join(root, "sage-clone-held")
	if err := os.MkdirAll(held, 0o700); err != nil {
		t.Fatal(err)
	}
	ageDir(t, held, 7*time.Hour)
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not available to hold the directory open")
	}
	holder := exec.Command(sleep, "300")
	holder.Dir = held
	if err := holder.Start(); err != nil {
		t.Fatalf("starting holder: %v", err)
	}
	t.Cleanup(func() { _ = holder.Process.Kill(); _ = holder.Wait() })
	if !cloneDirInUse(held) {
		t.Fatal("cloneDirInUse missed a process whose working directory is the clone")
	}
	if got := sweepStaleClones(root, now); got != 0 {
		t.Fatalf("sweep reclaimed a held clone: %d", got)
	}
	if _, err := os.Stat(held); err != nil {
		t.Fatalf("held clone was removed: %v", err)
	}
}

// TestSyncPreviewDoesNotReclaimClones keeps preview read-only: a leftover clone
// directory is reclaimed by a real sync, never by --preview.
func TestSyncPreviewDoesNotReclaimClones(t *testing.T) {
	tmp := isolatedTmpDir(t)
	agents := setupTestAgentsDir(t)
	src := t.TempDir()
	mkFile(t, src, "alpha/SKILL.md", "---\nname: alpha\ndescription: a\n---\n")
	cfg := &Config{
		SchemaVersion: CurrentSchemaVersion,
		Skills:        []Resource{{Name: "alpha", LocalPath: src, Path: "alpha"}},
	}
	if err := cfg.Save(agents); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(tmp, "sage-clone-stale")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	ageDir(t, stale, 7*time.Hour)

	root := &rootOptions{agentsDir: agents, out: io.Discard, err: io.Discard}
	// Preview reports drift as an error; only its disk behavior is under test.
	_ = runSync(t.Context(), root, nil, true, false)
	if _, err := os.Stat(stale); err != nil {
		t.Fatalf("preview removed a leftover clone: %v", err)
	}

	if err := runSync(t.Context(), root, nil, false, false); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("sync did not reclaim the leftover clone: %v", err)
	}
}

// ageDir backdates every entry under dir by age, so newestModTime sees an old
// tree rather than a freshly created one.
func ageDir(t *testing.T, dir string, age time.Duration) {
	t.Helper()
	when := time.Now().Add(-age)
	_ = filepath.Walk(dir, func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		_ = os.Chtimes(p, when, when)
		return nil
	})
}
