package e2e_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"
)

// cliPath is the binary every test drives. TestMain builds it once.
var cliPath string

// realHome is the machine's home directory before any test overrides it. The
// tests assert they leave it alone.
var realHome string

func TestMain(m *testing.M) {
	realHome, _ = os.UserHomeDir()

	dir, err := os.MkdirTemp("", "sage-e2e-bin")
	if err != nil {
		fmt.Fprintf(os.Stderr, "creating a directory for the built binary: %v\n", err)
		os.Exit(1)
	}

	cliPath = filepath.Join(dir, "sage"+exeSuffix())
	build := exec.Command("go", "build", "-trimpath", "-o", cliPath, ".")
	build.Dir = moduleRoot()
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "building the sage binary: %v\n", err)
		_ = os.RemoveAll(dir)
		os.Exit(1)
	}

	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// moduleRoot returns the absolute path of the module this test belongs to.
func moduleRoot() string {
	list := exec.Command("go", "list", "-m", "-f", "{{.Dir}}")
	if out, err := list.Output(); err == nil {
		if root := strings.TrimSpace(string(out)); root != "" {
			return root
		}
	}
	// Fall back to this file's location: <root>/e2e/e2e_test.go.
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "."
	}
	return filepath.Dir(filepath.Dir(file))
}

// env is one isolated machine: a home directory, a scratch directory for
// sources, and a working directory for the CLI process.
type env struct {
	t    *testing.T
	home string
	root string
	work string
}

func newEnv(t *testing.T) *env {
	t.Helper()

	base := t.TempDir()
	e := &env{
		t:    t,
		home: filepath.Join(base, "home"),
		root: filepath.Join(base, "src"),
		work: filepath.Join(base, "work"),
	}
	for _, dir := range []string{e.home, e.root, e.work} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Everything below assumes the CLI resolves its home from this environment.
	// Assert that before running a command that could write somewhere real.
	e.assertIsolatedHome()
	t.Cleanup(e.assertRealHomeUntouched)
	return e
}

// assertIsolatedHome fails unless the binary resolves its default agents
// directory inside this environment's home. If the override ever stops working,
// the rest of the cycle would run against the machine's real ~/.agents, so this
// checks first rather than after.
func (e *env) assertIsolatedHome() {
	e.t.Helper()

	defaultDir := e.parseDefaultAgentsDir(e.sage("--help").stdout)
	want := filepath.Join(e.home, ".agents")
	if !samePath(defaultDir, want) {
		e.t.Fatalf("the CLI resolves --agents-dir to %q, not %q; HOME/USERPROFILE isolation is not in effect", defaultDir, want)
	}
	if realHome != "" && samePath(e.home, realHome) {
		e.t.Fatalf("refusing to run: the test home is the real home %q", realHome)
	}
}

// parseDefaultAgentsDir pulls the quoted default out of the --help output.
func (e *env) parseDefaultAgentsDir(help string) string {
	e.t.Helper()

	const marker = `(default "`
	i := strings.Index(help, marker)
	if i < 0 {
		e.t.Fatalf("--help does not report a default agents directory:\n%s", help)
	}
	rest := help[i+len(marker):]
	end := strings.Index(rest, `")`)
	if end < 0 {
		e.t.Fatalf("--help default agents directory is not quoted as expected:\n%s", help)
	}
	value, err := strconv.Unquote(`"` + rest[:end] + `"`)
	if err != nil {
		e.t.Fatalf("unquoting the default agents directory: %v", err)
	}
	return value
}

// assertRealHomeUntouched fails if anything created or changed the machine's
// own ~/.agents or ~/.gemini. On a fresh CI runner neither exists, so a bug
// that ignored HOME would show up as a new directory here.
func (e *env) assertRealHomeUntouched() {
	if realHome == "" {
		return
	}
	for _, name := range []string{".agents", ".gemini"} {
		path := filepath.Join(realHome, name)
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			if _, err := os.Lstat(path); err == nil {
				e.t.Errorf("%s appeared during the test; a command wrote to the real home", path)
			}
			continue
		}
		if err != nil {
			e.t.Errorf("checking %s: %v", path, err)
			continue
		}
		// Pre-existing (a developer machine): it must at least keep its mtime,
		// which changes whenever entries are added or removed inside it.
		if after, err := os.Lstat(path); err == nil && !after.ModTime().Equal(info.ModTime()) {
			e.t.Errorf("%s was modified during the test (mtime %s -> %s)", path, info.ModTime(), after.ModTime())
		}
	}
}

// result is one completed CLI invocation.
type result struct {
	stdout string
	stderr string
	code   int
}

func (r result) combined() string { return r.stdout + r.stderr }

// sage runs the CLI with this environment's home, from a working directory
// inside the scratch tree so relative paths cannot reach anything real.
func (e *env) sage(args ...string) result {
	e.t.Helper()
	return e.sageIn(e.work, args...)
}

func (e *env) sageIn(dir string, args ...string) result {
	e.t.Helper()

	cmd := exec.Command(cliPath, args...)
	cmd.Dir = dir
	cmd.Env = append(environWithout("HOME", "USERPROFILE", "XDG_CONFIG_HOME", "GITHUB_TOKEN", "GH_TOKEN", "GIT_ASKPASS"),
		"HOME="+e.home,
		"USERPROFILE="+e.home,
		"XDG_CONFIG_HOME="+filepath.Join(e.home, ".config"),
	)

	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()

	res := result{stdout: stdout.String(), stderr: stderr.String()}
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			e.t.Fatalf("running %s %s: %v", cliPath, strings.Join(args, " "), err)
		}
		res.code = exit.ExitCode()
	}
	return res
}

func environWithout(keys ...string) []string {
	drop := make(map[string]bool, len(keys))
	for _, k := range keys {
		drop[strings.ToUpper(k)] = true
	}
	var kept []string
	for _, kv := range os.Environ() {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if !drop[strings.ToUpper(name)] {
			kept = append(kept, kv)
		}
	}
	return kept
}

// --- paths and on-disk assertions -------------------------------------------

func (e *env) agentsDir() string { return filepath.Join(e.home, ".agents") }
func (e *env) geminiDir() string { return filepath.Join(e.home, ".gemini", "config") }
func (e *env) manifest() string  { return filepath.Join(e.agentsDir(), "sage.yaml") }

func (e *env) requireCode(res result, want int, what string) {
	e.t.Helper()
	if res.code != want {
		e.t.Fatalf("%s: exit %d, want %d\nstdout:\n%s\nstderr:\n%s", what, res.code, want, res.stdout, res.stderr)
	}
}

// requireSymlink asserts path is a symbolic link and returns its target.
func (e *env) requireSymlink(path, what string) string {
	e.t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		e.t.Fatalf("%s: %s: %v", what, path, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		e.t.Fatalf("%s: %s is mode %s, want a symbolic link", what, path, info.Mode())
	}
	target, err := os.Readlink(path)
	if err != nil {
		e.t.Fatalf("%s: reading the link at %s: %v", what, path, err)
	}
	return target
}

// requireRealDir asserts path is a real directory (not a link to one).
func (e *env) requireRealDir(path, what string) {
	e.t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		e.t.Fatalf("%s: %s: %v", what, path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		e.t.Fatalf("%s: %s is a symbolic link, want a real directory", what, path)
	}
	if !info.IsDir() {
		e.t.Fatalf("%s: %s is mode %s, want a directory", what, path, info.Mode())
	}
}

func (e *env) requireAbsent(path, what string) {
	e.t.Helper()
	if _, err := os.Lstat(path); err == nil {
		e.t.Fatalf("%s: %s still exists", what, path)
	} else if !os.IsNotExist(err) {
		e.t.Fatalf("%s: checking %s: %v", what, path, err)
	}
}

func (e *env) requireContent(path, want, what string) {
	e.t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		e.t.Fatalf("%s: reading %s: %v", what, path, err)
	}
	if string(data) != want {
		e.t.Fatalf("%s: %s is\n%q\nwant\n%q", what, path, string(data), want)
	}
}

func (e *env) requireManifestContains(name, what string) {
	e.t.Helper()
	data, err := os.ReadFile(e.manifest())
	if err != nil {
		e.t.Fatalf("%s: reading the manifest: %v", what, err)
	}
	if !strings.Contains(string(data), name) {
		e.t.Fatalf("%s: %s does not mention %q:\n%s", what, e.manifest(), name, string(data))
	}
}

func (e *env) requireManifestOmits(name, what string) {
	e.t.Helper()
	data, err := os.ReadFile(e.manifest())
	if err != nil {
		e.t.Fatalf("%s: reading the manifest: %v", what, err)
	}
	if strings.Contains(string(data), name) {
		e.t.Fatalf("%s: %s still mentions %q:\n%s", what, e.manifest(), name, string(data))
	}
}

// treeHash digests every path under root: its type, permission bits, link
// target, and file content. Two equal digests mean nothing below root changed,
// which is how the tests show a rejected command mutated nothing.
func treeHash(t *testing.T, root string) string {
	t.Helper()

	var lines []string
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)

		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			lines = append(lines, fmt.Sprintf("link %s -> %s", rel, filepath.ToSlash(target)))
		case d.IsDir():
			lines = append(lines, fmt.Sprintf("dir  %s %o", rel, info.Mode().Perm()))
		default:
			sum, err := hashFile(path)
			if err != nil {
				return err
			}
			lines = append(lines, fmt.Sprintf("file %s %o %s", rel, info.Mode().Perm(), sum))
		}
		return nil
	})
	if walkErr != nil {
		if os.IsNotExist(walkErr) {
			return "absent"
		}
		t.Fatalf("hashing %s: %v", root, walkErr)
	}
	sort.Strings(lines)

	h := sha256.New()
	for _, line := range lines {
		_, _ = io.WriteString(h, line)
		_, _ = io.WriteString(h, "\n")
	}
	return hex.EncodeToString(h.Sum(nil))
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func samePath(a, b string) bool {
	ca, errA := filepath.Abs(filepath.Clean(a))
	cb, errB := filepath.Abs(filepath.Clean(b))
	if errA != nil || errB != nil {
		return false
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// --- test fixtures ----------------------------------------------------------

const (
	validSkillManifest   = "---\nname: %s\ndescription: a skill for the end-to-end cycle\n---\nbody of %s\n"
	invalidSkillManifest = "---\nname: bad/name\ndescription: the manifest name is not portable\n---\ninvalid body\n"
	// repairedInvalidSkillManifest is what the installed copy must contain: the
	// invalid name replaced by its portable form. The source keeps invalidSkillManifest.
	repairedInvalidSkillManifest = "---\nname: bad-name\ndescription: the manifest name is not portable\n---\ninvalid body\n"
)

// writeLocalSkills writes one directory per name under root and returns root.
func (e *env) writeLocalSkills(names ...string) string {
	e.t.Helper()

	source := filepath.Join(e.root, "local-skills")
	for _, name := range names {
		dir := filepath.Join(source, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			e.t.Fatal(err)
		}
		e.writeSkill(dir, fmt.Sprintf(validSkillManifest, name, name))
	}
	return source
}

// writeInvalidLocalSkill writes a skill whose manifest declares an unusable
// name, which sage repairs in the installed copy only.
func (e *env) writeInvalidLocalSkill(name string) string {
	e.t.Helper()

	dir := filepath.Join(e.root, "invalid-skills", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.t.Fatal(err)
	}
	e.writeSkill(dir, invalidSkillManifest)
	return dir
}

func (e *env) writeSkill(dir, manifest string) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(manifest), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

// newRemoteRepo creates a git repository outside the agents directory holding
// one skill, and returns it. Tests use a file:// URL, so the remote path needs
// neither the network nor a git binary.
func (e *env) newRemoteRepo(skill, manifest string) string {
	e.t.Helper()

	repoDir := filepath.Join(e.root, "remotes", skill)
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		e.t.Fatal(err)
	}
	if _, err := git.PlainInit(repoDir, false); err != nil {
		e.t.Fatalf("initialising %s: %v", repoDir, err)
	}
	e.commitRemote(repoDir, skill, manifest)
	return repoDir
}

// commitRemote adds a skill to an existing repository and commits it.
func (e *env) commitRemote(repoDir, skill, manifest string) {
	e.t.Helper()

	skillDir := filepath.Join(repoDir, skill)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(manifest), 0o644); err != nil {
		e.t.Fatal(err)
	}

	repo, err := git.PlainOpen(repoDir)
	if err != nil {
		e.t.Fatalf("opening %s: %v", repoDir, err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		e.t.Fatal(err)
	}
	rel, err := filepath.Rel(repoDir, filepath.Join(skillDir, "SKILL.md"))
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := wt.Add(filepath.ToSlash(rel)); err != nil {
		e.t.Fatalf("adding %s: %v", rel, err)
	}
	sig := &object.Signature{Name: "sage e2e", Email: "e2e@example.com", When: time.Now()}
	if _, err := wt.Commit("add "+skill, &git.CommitOptions{Author: sig, Committer: sig}); err != nil {
		e.t.Fatalf("committing %s: %v", skill, err)
	}
}

// tagRemote creates a lightweight tag at the repository's current HEAD, so a
// test can exercise the "@ref" selector and --latest-tag without a git binary.
func (e *env) tagRemote(repoDir, tag string) {
	e.t.Helper()

	repo, err := git.PlainOpen(repoDir)
	if err != nil {
		e.t.Fatalf("opening %s: %v", repoDir, err)
	}
	head, err := repo.Head()
	if err != nil {
		e.t.Fatalf("resolving HEAD of %s: %v", repoDir, err)
	}
	if _, err := repo.CreateTag(tag, head.Hash(), nil); err != nil {
		e.t.Fatalf("tagging %s as %s: %v", repoDir, tag, err)
	}
}

// fileURL renders an absolute path as a file:// URL, which sage treats as a
// remote source rather than a local directory.
func fileURL(path string) string {
	slash := filepath.ToSlash(path)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	return "file://" + slash
}

// --- the end-to-end cycle ---------------------------------------------------

// TestLocalSkillInstallsAsASymlinkAndLeavesTheSourceUntouched covers the first
// promise of `sage add` on a local directory: the agents directory links to the
// source instead of copying it, so edits stay live, and nothing in the source
// tree is rewritten.
func TestLocalSkillInstallsAsASymlinkAndLeavesTheSourceUntouched(t *testing.T) {
	e := newEnv(t)
	source := e.writeLocalSkills("alpha")

	before := treeHash(t, source)
	res := e.sage("add", source)
	e.requireCode(res, 0, "sage add <local skill>")

	skillSource := filepath.Join(source, "alpha")
	installed := filepath.Join(e.agentsDir(), "skills", "alpha")
	target := e.requireSymlink(installed, "a local skill installs as a symlink")
	if !samePath(target, skillSource) {
		t.Errorf("the link at %s points at %q, want %q", installed, target, skillSource)
	}
	// Live: an edit in the source is visible through the installed path.
	if err := os.WriteFile(filepath.Join(skillSource, "SKILL.md"), []byte("edited in place\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.requireContent(filepath.Join(installed, "SKILL.md"), "edited in place\n", "edits stay live through the link")

	if after := treeHash(t, source); after == before {
		t.Errorf("the edit did not change the source digest; the test is not observing %s", source)
	}
	e.requireManifestContains("alpha", "the manifest records the local skill")
}

// TestInvalidManifestNameIsRepairedInTheInstalledCopyWithTheSourceIntact covers
// the case that unit tests got wrong until a hand run caught it: a skill whose
// own manifest declares an unusable name must be mirrored as a real directory
// with a repaired manifest, while the user's source tree stays byte-identical.
func TestInvalidManifestNameIsRepairedInTheInstalledCopyWithTheSourceIntact(t *testing.T) {
	e := newEnv(t)
	source := e.writeInvalidLocalSkill("broken")

	before := treeHash(t, source)
	res := e.sage("add", source)
	e.requireCode(res, 0, "sage add <skill with an invalid manifest name>")

	if !strings.Contains(res.combined(), `repaired skill manifest name "bad/name" -> "bad-name"`) {
		t.Errorf("expected the repair notice naming both forms, got:\n%s", res.combined())
	}

	installed := filepath.Join(e.agentsDir(), "skills", "broken")
	e.requireRealDir(installed, "a repaired skill is mirrored, not linked")
	e.requireContent(filepath.Join(installed, "SKILL.md"), repairedInvalidSkillManifest, "the installed manifest is repaired")

	// The mirror for global installs gets the same repaired copy.
	e.requireRealDir(filepath.Join(e.geminiDir(), "skills", "broken"), "the Gemini mirror holds the repaired copy")

	if after := treeHash(t, source); after != before {
		t.Errorf("the source tree changed during an install: %s\n%s -> %s", source, before, after)
	}
	e.requireContent(filepath.Join(source, "SKILL.md"), invalidSkillManifest, "the source manifest is never rewritten")
}

// TestAddFromAGitRemoteInstallsACopy drives the remote path end to end: a real
// clone from a git repository, installed as a copy rather than a link.
func TestAddFromAGitRemoteInstallsACopy(t *testing.T) {
	e := newEnv(t)
	manifest := fmt.Sprintf(validSkillManifest, "remote-one", "remote-one")
	repoDir := e.newRemoteRepo("remote-one", manifest)

	res := e.sage("add", fileURL(repoDir))
	e.requireCode(res, 0, "sage add <remote>")

	installed := filepath.Join(e.agentsDir(), "skills", "remote-one")
	e.requireRealDir(installed, "a remote skill is copied")
	e.requireContent(filepath.Join(installed, "SKILL.md"), manifest, "the remote content is installed")
	e.requireManifestContains(fileURL(repoDir), "the manifest records the remote source")
}

// TestListReportsInstalledResourcesAndTheirSources covers `list` reporting what
// was installed rather than only exiting zero.
func TestListReportsInstalledResourcesAndTheirSources(t *testing.T) {
	e := newEnv(t)
	source := e.writeLocalSkills("listed")

	res := e.sage("add", source)
	e.requireCode(res, 0, "sage add <local skill>")

	res = e.sage("list")
	e.requireCode(res, 0, "sage list")
	for _, want := range []string{"listed", "Skills", source, "(local)"} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("sage list output does not mention %q:\n%s", want, res.stdout)
		}
	}
}

// listJSONEntry mirrors the stable snake_case shape of one `sage list --json`
// entry. The e2e test decodes into it rather than matching strings, so the
// output has to be real JSON.
type listJSONEntry struct {
	Name      string `json:"name"`
	Repo      string `json:"repo"`
	Path      string `json:"path"`
	Ref       string `json:"ref"`
	LocalPath string `json:"local_path"`
}

// listJSONDoc is the whole `sage list --json` document: all five kinds, always
// present.
type listJSONDoc struct {
	Skills   []listJSONEntry `json:"skills"`
	Agents   []listJSONEntry `json:"agents"`
	Tasks    []listJSONEntry `json:"tasks"`
	Memories []listJSONEntry `json:"memories"`
	Commands []listJSONEntry `json:"commands"`
}

// TestListJSONReportsInstalledResourcesInStableShape drives `sage list --json`
// through the built binary and decodes the result, proving the flag reaches a
// real process and emits the documented schema.
func TestListJSONReportsInstalledResourcesInStableShape(t *testing.T) {
	e := newEnv(t)
	source := e.writeLocalSkills("listed")

	res := e.sage("add", source)
	e.requireCode(res, 0, "sage add <local skill>")

	res = e.sage("list", "--json")
	e.requireCode(res, 0, "sage list --json")

	var doc listJSONDoc
	if err := json.Unmarshal([]byte(res.stdout), &doc); err != nil {
		t.Fatalf("sage list --json emitted invalid JSON: %v\n%s", err, res.stdout)
	}

	if len(doc.Skills) != 1 {
		t.Fatalf("skills = %+v, want exactly one entry", doc.Skills)
	}
	got := doc.Skills[0]
	if got.Name != "listed" {
		t.Errorf("skill name = %q, want %q", got.Name, "listed")
	}
	if got.LocalPath == "" {
		t.Errorf("local skill %+v has an empty local_path", got)
	}
	if got.Repo != "" {
		t.Errorf("local skill %+v has a non-empty repo", got)
	}
	if got.Ref != "" {
		t.Errorf("local skill %+v has a non-empty ref, want the raw value (no display label)", got)
	}

	for name, slice := range map[string][]listJSONEntry{
		"skills":   doc.Skills,
		"agents":   doc.Agents,
		"tasks":    doc.Tasks,
		"memories": doc.Memories,
		"commands": doc.Commands,
	} {
		if slice == nil {
			t.Errorf("kind %q decoded to nil, want an array (empty when unused)", name)
		}
	}
}

// TestListJSONEmptyManifestE2E covers the no-resources case through the binary.
func TestListJSONEmptyManifestE2E(t *testing.T) {
	e := newEnv(t)

	res := e.sage("list", "--json")
	e.requireCode(res, 0, "sage list --json")

	want := `{"skills":[],"agents":[],"tasks":[],"memories":[],"commands":[]}`
	if strings.TrimSpace(res.stdout) != want {
		t.Errorf("empty-manifest JSON = %q, want %q", strings.TrimSpace(res.stdout), want)
	}
}

// TestSyncRefetchesRemoteContentAndRescansLocalSources covers both halves of
// `sync`: remote content follows its source, and a local source directory is
// re-scanned for resources that appeared after the install.
func TestSyncRefetchesRemoteContentAndRescansLocalSources(t *testing.T) {
	e := newEnv(t)

	// Remote half.
	first := fmt.Sprintf(validSkillManifest, "remote-sync", "version one")
	updated := "---\nname: remote-sync\ndescription: a skill for the end-to-end cycle\n---\nversion two\n"

	repoDir := e.newRemoteRepo("remote-sync", first)
	res := e.sage("add", fileURL(repoDir))
	e.requireCode(res, 0, "sage add <remote>")

	remoteInstalled := filepath.Join(e.agentsDir(), "skills", "remote-sync", "SKILL.md")
	e.requireContent(remoteInstalled, first, "the first version is installed")

	e.commitRemote(repoDir, "remote-sync", updated)
	res = e.sage("sync")
	e.requireCode(res, 0, "sage sync")
	e.requireContent(remoteInstalled, updated, "sync refetches the remote content")

	// Local half: a skill added to a registered source directory afterwards.
	source := e.writeLocalSkills("local-sync")
	res = e.sage("add", source)
	e.requireCode(res, 0, "sage add <local skills>")

	late := filepath.Join(source, "appeared-later")
	if err := os.MkdirAll(late, 0o755); err != nil {
		t.Fatal(err)
	}
	e.writeSkill(late, fmt.Sprintf(validSkillManifest, "appeared-later", "appeared-later"))

	res = e.sage("sync")
	e.requireCode(res, 0, "sage sync (re-scan)")
	e.requireSymlink(filepath.Join(e.agentsDir(), "skills", "appeared-later"), "sync links a skill that appeared later")
}

// TestRemoveDeletesTheInstalledCopyAndTheManifestEntry covers `remove` for both
// kinds of install: a linked local skill and a mirrored one.
func TestRemoveDeletesTheInstalledCopyAndTheManifestEntry(t *testing.T) {
	e := newEnv(t)

	source := e.writeLocalSkills("remove-me")
	res := e.sage("add", source)
	e.requireCode(res, 0, "sage add <local skill>")

	invalid := e.writeInvalidLocalSkill("remove-mirrored")
	res = e.sage("add", invalid)
	e.requireCode(res, 0, "sage add <repaired skill>")

	res = e.sage("skills", "remove", "remove-me")
	e.requireCode(res, 0, "sage skills remove (linked)")
	e.requireAbsent(filepath.Join(e.agentsDir(), "skills", "remove-me"), "the linked install is gone")
	e.requireAbsent(filepath.Join(e.geminiDir(), "skills", "remove-me"), "the linked mirror is gone")
	e.requireManifestOmits("remove-me", "the manifest no longer records the removed skill")

	res = e.sage("skills", "remove", "remove-mirrored")
	e.requireCode(res, 0, "sage skills remove (mirrored)")
	e.requireAbsent(filepath.Join(e.agentsDir(), "skills", "remove-mirrored"), "the mirrored install is gone")

	// Removing an install never touches the user's source tree.
	e.requireContent(filepath.Join(source, "remove-me", "SKILL.md"), fmt.Sprintf(validSkillManifest, "remove-me", "remove-me"), "the source survives removal")
}

// TestRejectedNameMutatesNothing covers the failure path: a name that is not
// portable must fail without writing anything.
func TestRejectedNameMutatesNothing(t *testing.T) {
	e := newEnv(t)
	source := e.writeLocalSkills("portable")

	before := treeHash(t, e.home)
	res := e.sage("--agents-dir", e.agentsDir(), "skills", "add", source, "--name", "bad/name")
	if res.code == 0 {
		t.Fatalf("sage accepted a name containing a path separator:\n%s", res.combined())
	}
	if !strings.Contains(res.combined(), "invalid resource name") {
		t.Errorf("expected an invalid-name error, got:\n%s", res.combined())
	}
	if after := treeHash(t, e.home); after != before {
		t.Errorf("a rejected name still mutated the agents tree:\n%s -> %s", before, after)
	}
}

// TestCollidingNameMutatesNothing covers the other failure path: a name that
// case-folds onto an existing resource is refused before anything is written,
// rather than silently replacing what is installed.
func TestCollidingNameMutatesNothing(t *testing.T) {
	e := newEnv(t)
	source := e.writeLocalSkills("taken")

	res := e.sage("add", source)
	e.requireCode(res, 0, "sage add <local skill>")

	before := treeHash(t, e.home)
	res = e.sage("skills", "add", source, "--name", "TAKEN")
	if res.code == 0 {
		t.Fatalf("sage accepted a case-fold collision with an installed resource:\n%s", res.combined())
	}
	if !strings.Contains(res.combined(), "collides") {
		t.Errorf("expected a collision error, got:\n%s", res.combined())
	}
	if after := treeHash(t, e.home); after != before {
		t.Errorf("a refused collision still mutated the agents tree:\n%s -> %s", before, after)
	}
}

// TestTwoSkillsInOneSourceDirectoryAreBothLinked covers adding a directory that
// holds several resources, and that re-adding it is idempotent.
func TestTwoSkillsInOneSourceDirectoryAreBothLinked(t *testing.T) {
	e := newEnv(t)
	source := e.writeLocalSkills("first-skill", "second-skill")

	res := e.sage("add", source)
	e.requireCode(res, 0, "sage add <directory with two skills>")
	for _, name := range []string{"first-skill", "second-skill"} {
		e.requireSymlink(filepath.Join(e.agentsDir(), "skills", name), "each skill in the directory is linked")
	}

	// Adding the same directory again is a no-op, not a duplicate or a rebuild.
	before := treeHash(t, e.home)
	res = e.sage("add", source)
	e.requireCode(res, 0, "sage add <the same directory again>")
	if after := treeHash(t, e.home); after != before {
		t.Errorf("re-adding the same directory changed the agents tree:\n%s -> %s", before, after)
	}
}

// TestNamesCollidingWithinOneBatchMutateNothing covers two resources in one
// source that resolve to the same installed name: the whole batch is refused
// before anything is written, rather than one silently replacing the other.
func TestNamesCollidingWithinOneBatchMutateNothing(t *testing.T) {
	e := newEnv(t)

	source := e.writeLocalSkills("dup")
	memories := filepath.Join(source, "memories")
	if err := os.MkdirAll(memories, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(memories, "dup.md"), []byte("a memory named dup\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	before := treeHash(t, e.home)
	res := e.sage("add", source)
	if res.code == 0 {
		t.Fatalf("sage accepted a skill and a memory that resolve to the same name:\n%s", res.combined())
	}
	if !strings.Contains(res.combined(), `same portable name "dup"`) {
		t.Errorf("expected the collision to name the portable name, got:\n%s", res.combined())
	}
	if after := treeHash(t, e.home); after != before {
		t.Errorf("a refused batch still mutated the agents tree:\n%s -> %s", before, after)
	}
}

// TestSyncPreviewReportsDriftAndExitsNonZero covers `sage sync --preview` end
// to end: a clean tree exits 0, drifting remote content exits 1 and mutates
// nothing, and an unreachable source exits 1 as a failed resource.
func TestSyncPreviewReportsDriftAndExitsNonZero(t *testing.T) {
	e := newEnv(t)

	source := fmt.Sprintf(validSkillManifest, "remote-preview", "version one")
	updated := "---\nname: remote-preview\ndescription: a skill for the end-to-end cycle\n---\nversion two\n"
	repoDir := e.newRemoteRepo("remote-preview", source)

	res := e.sage("add", fileURL(repoDir))
	e.requireCode(res, 0, "sage add <remote>")

	installed := filepath.Join(e.agentsDir(), "skills", "remote-preview", "SKILL.md")
	e.requireContent(installed, source, "the first version is installed")

	// Clean: nothing drifted, so preview exits 0.
	res = e.sage("sync", "--preview")
	e.requireCode(res, 0, "sage sync --preview (clean)")
	if !strings.Contains(res.stdout, "identical") || !strings.Contains(res.stdout, "remote-preview") {
		t.Errorf("clean preview did not report the identical resource:\n%s", res.combined())
	}
	if !strings.Contains(res.stdout, "preview only, nothing changed.") {
		t.Errorf("clean preview is missing the summary trailer:\n%s", res.combined())
	}

	// Drift: upstream moves on. Preview must report it and exit 1.
	e.commitRemote(repoDir, "remote-preview", updated)
	before := treeHash(t, e.home)
	res = e.sage("sync", "--preview")
	e.requireCode(res, 1, "sage sync --preview (drift)")
	if !strings.Contains(res.stdout, "changed") || !strings.Contains(res.stdout, "remote-preview") {
		t.Errorf("drifted preview did not report the changed resource:\n%s", res.combined())
	}
	if after := treeHash(t, e.home); after != before {
		t.Errorf("sage sync --preview mutated the agents tree:\n%s -> %s", before, after)
	}
	e.requireContent(installed, source, "preview did not reinstall the drifted content")

	// Unreachable source: the resource fails to inspect, so preview exits 1.
	if err := os.RemoveAll(repoDir); err != nil {
		t.Fatal(err)
	}
	res = e.sage("sync", "--preview")
	e.requireCode(res, 1, "sage sync --preview (clone failure)")
	if !strings.Contains(res.combined(), "remote-preview") || !strings.Contains(res.combined(), "failed") && !strings.Contains(res.combined(), "✗") {
		t.Errorf("failed preview did not report an error line:\n%s", res.combined())
	}
}

// TestAddPreviewResolvesRefAndWritesNothing drives `sage add` end to end with
// the @ref sugar and --latest-tag selectors composed with --preview: the plan
// reports the resolved ref and the run writes nothing, so a pinned add can be
// inspected before it pins anything.
func TestAddPreviewResolvesRefAndWritesNothing(t *testing.T) {
	e := newEnv(t)

	repoDir := e.newRemoteRepo("pinned", fmt.Sprintf(validSkillManifest, "pinned", "one"))
	e.tagRemote(repoDir, "v1.2.0")

	agentsSkill := filepath.Join(e.agentsDir(), "skills", "pinned")

	// @ref sugar: preview shows the resolved tag and exits without writing.
	res := e.sage("add", fileURL(repoDir)+"@v1.2.0", "--preview")
	e.requireCode(res, 0, "sage add @ref --preview")
	if !strings.Contains(res.stdout, "ref: v1.2.0") {
		t.Errorf("@ref preview did not show the resolved ref:\n%s", res.combined())
	}
	if !strings.Contains(strings.ToLower(res.stdout), "preview only") {
		t.Errorf("@ref preview is missing the summary trailer:\n%s", res.combined())
	}
	e.requireAbsent(e.manifest(), "add @ref --preview created a manifest")
	e.requireAbsent(agentsSkill, "add @ref --preview installed the skill")

	// --latest-tag: preview resolves the newest tag the same way and still writes nothing.
	res = e.sage("add", fileURL(repoDir), "--latest-tag", "--preview")
	e.requireCode(res, 0, "sage add --latest-tag --preview")
	if !strings.Contains(res.stdout, "ref: v1.2.0") {
		t.Errorf("--latest-tag preview did not show the resolved ref:\n%s", res.combined())
	}
	e.requireAbsent(e.manifest(), "add --latest-tag --preview created a manifest")
	e.requireAbsent(agentsSkill, "add --latest-tag --preview installed the skill")
}

// TestValidateGoodFixturePassesAndWritesNothing covers the read-only happy
// path: a source tree of valid skills validates, exits 0, and is byte-for-byte
// unchanged, with no manifest created.
func TestValidateGoodFixturePassesAndWritesNothing(t *testing.T) {
	e := newEnv(t)
	source := e.writeLocalSkills("alpha", "beta")

	before := treeHash(t, source)
	res := e.sage("validate", source)
	e.requireCode(res, 0, "sage validate <good fixture>")

	for _, want := range []string{"ok alpha", "ok beta", "2 passed, 0 failed"} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("validate output is missing %q:\n%s", want, res.combined())
		}
	}
	if after := treeHash(t, source); after != before {
		t.Errorf("sage validate mutated the source tree:\n%s -> %s", before, after)
	}
	e.requireAbsent(e.manifest(), "validate created a manifest")
	if _, err := os.Stat(filepath.Join(source, "sage.yaml")); !os.IsNotExist(err) {
		t.Errorf("validate left a sage.yaml in the source tree (err=%v)", err)
	}
}

// TestValidateBadFixtureReportsEveryFailureAndExitsNonZero checks that each
// failing skill is named with its reason on one line, the trailer counts, and
// the command exits 1 without touching the tree.
func TestValidateBadFixtureReportsEveryFailureAndExitsNonZero(t *testing.T) {
	e := newEnv(t)

	source := filepath.Join(e.root, "validate-bad")
	write := func(name, manifest string) {
		dir := filepath.Join(source, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		e.writeSkill(dir, manifest)
	}
	write("goodone", "---\nname: goodone\ndescription: a fine skill\n---\n")
	write("mismatch", "---\nname: other\ndescription: the name does not match\n---\n")
	write("noname", "---\ndescription: no name key\n---\n")
	write("toolist", "---\nname: toolist\ndescription: tools as a list\nallowed-tools:\n  - Read\n  - Grep\n---\n")

	before := treeHash(t, source)
	res := e.sage("validate", source)
	e.requireCode(res, 1, "sage validate <bad fixture>")

	for _, want := range []string{
		"ok goodone",
		"FAIL mismatch: ",
		`name "other" does not match directory "mismatch"`,
		"FAIL noname: missing required key: name",
		"FAIL toolist: allowed-tools must be a string, not a list",
		"1 passed, 3 failed",
	} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("validate output is missing %q:\n%s", want, res.combined())
		}
	}
	if after := treeHash(t, source); after != before {
		t.Errorf("sage validate mutated the source tree:\n%s -> %s", before, after)
	}
	e.requireAbsent(e.manifest(), "validate created a manifest")
}

// TestValidateNoSkillsExitsNonZero checks the empty-discovery case.
func TestValidateNoSkillsExitsNonZero(t *testing.T) {
	e := newEnv(t)
	empty := filepath.Join(e.root, "validate-empty")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}

	res := e.sage("validate", empty)
	e.requireCode(res, 1, "sage validate <empty dir>")
	if !strings.Contains(res.combined(), "no skills found under "+empty) {
		t.Errorf("validate did not report the empty discovery:\n%s", res.combined())
	}
}
