package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"
)

// --- fixtures ---------------------------------------------------------------

// previewGitFixture is a real (file-path) git repository the preview tests
// clone through cloneRepo, matching the fixture pattern used by clone_test.go.
type previewGitFixture struct {
	t    *testing.T
	dir  string
	repo *git.Repository
	wt   *git.Worktree
}

func newPreviewGitFixture(t *testing.T) *previewGitFixture {
	t.Helper()
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	return &previewGitFixture{t: t, dir: dir, repo: repo, wt: wt}
}

// write creates or overwrites a file relative to the repo root and commits it.
func (g *previewGitFixture) write(rel, content string) {
	g.t.Helper()
	full := filepath.Join(g.dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		g.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		g.t.Fatal(err)
	}
	g.commit(rel)
}

// remove deletes a tracked file and commits the deletion.
func (g *previewGitFixture) remove(rel string) {
	g.t.Helper()
	if _, err := g.wt.Remove(rel); err != nil {
		g.t.Fatal(err)
	}
	g.commit("")
}

func (g *previewGitFixture) commit(rel string) {
	g.t.Helper()
	if rel != "" {
		if _, err := g.wt.Add(rel); err != nil {
			g.t.Fatal(err)
		}
	}
	sig := &object.Signature{Name: "tester", Email: "tester@example.com", When: time.Now()}
	if _, err := g.wt.Commit("update "+rel, &git.CommitOptions{Author: sig, Committer: sig}); err != nil {
		g.t.Fatal(err)
	}
}

// previewInstall installs a remote resource exactly the way `sage add` does,
// using a real clone plus the production install path.
func previewInstall(t *testing.T, agentsDir, repo, name, path string, kind ResourceKind) {
	t.Helper()
	tmp, err := cloneRepo(repo, "")
	if err != nil {
		t.Fatalf("clone %s: %v", repo, err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	txns, err := syncResourceFromDir(agentsDir, kind, tmp, Resource{Name: name, Repo: repo, Path: path})
	if err != nil {
		t.Fatalf("install %s: %v", name, err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commit %s: %v", name, err)
	}
}

const previewSkillManifest = "---\nname: %s\ndescription: a skill for preview tests\n---\nbody of %s\n"

// --- truth table ------------------------------------------------------------

// TestSyncPreviewTruthTable pins every per-resource verdict against a real
// go-git fixture, asserted as typed data rather than scraped stdout.
func TestSyncPreviewTruthTable(t *testing.T) {
	t.Run("identical", func(t *testing.T) {
		agentsDir := t.TempDir()
		fx := newPreviewGitFixture(t)
		fx.write("skill-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-a", "skill-a"))
		previewInstall(t, agentsDir, fx.dir, "skill-a", "skill-a", KindSkill)

		cfg := &Config{Skills: []Resource{{Name: "skill-a", Repo: fx.dir, Path: "skill-a"}}}
		entries, summary := buildSyncPlan(agentsDir, cfg)

		requireSingleStatus(t, entries, syncPlanIdentical)
		if summary.Identical != 1 || summary.Drift() {
			t.Fatalf("summary = %+v, want one identical and no drift", summary)
		}
	})

	t.Run("changed", func(t *testing.T) {
		agentsDir := t.TempDir()
		fx := newPreviewGitFixture(t)
		fx.write("skill-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-a", "one"))
		previewInstall(t, agentsDir, fx.dir, "skill-a", "skill-a", KindSkill)

		fx.write("skill-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-a", "two"))

		cfg := &Config{Skills: []Resource{{Name: "skill-a", Repo: fx.dir, Path: "skill-a"}}}
		entries, summary := buildSyncPlan(agentsDir, cfg)

		requireSingleStatus(t, entries, syncPlanChanged)
		if summary.Changed != 1 || !summary.Drift() {
			t.Fatalf("summary = %+v, want one changed and drift", summary)
		}
	})

	t.Run("new", func(t *testing.T) {
		agentsDir := t.TempDir()
		fx := newPreviewGitFixture(t)
		fx.write("skill-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-a", "skill-a"))
		// Deliberately not installed.

		cfg := &Config{Skills: []Resource{{Name: "skill-a", Repo: fx.dir, Path: "skill-a"}}}
		entries, summary := buildSyncPlan(agentsDir, cfg)

		requireSingleStatus(t, entries, syncPlanNew)
		if summary.New != 1 || !summary.Drift() {
			t.Fatalf("summary = %+v, want one new and drift", summary)
		}
	})

	t.Run("removed", func(t *testing.T) {
		agentsDir := t.TempDir()
		fx := newPreviewGitFixture(t)
		fx.write("skill-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-a", "skill-a"))
		fx.write("skill-a/extra.txt", "extra file\n")
		previewInstall(t, agentsDir, fx.dir, "skill-a", "skill-a", KindSkill)

		// The installed copy keeps extra.txt; the source dropped it.
		fx.remove("skill-a/extra.txt")

		cfg := &Config{Skills: []Resource{{Name: "skill-a", Repo: fx.dir, Path: "skill-a"}}}
		entries, summary := buildSyncPlan(agentsDir, cfg)

		requireSingleStatus(t, entries, syncPlanRemoved)
		if summary.Removed != 1 || !summary.Drift() {
			t.Fatalf("summary = %+v, want one removed and drift", summary)
		}
	})

	t.Run("live", func(t *testing.T) {
		agentsDir := t.TempDir()
		local := t.TempDir()
		if err := os.MkdirAll(filepath.Join(local, "live"), 0o755); err != nil {
			t.Fatal(err)
		}

		// Install before asserting: a local with no destination is "new", not "live".
		wantPreview := Config{Skills: []Resource{{Name: "live", LocalPath: local, Path: "live"}}}
		// Simulate the installed symlink for live assertion using the production path.
		cfg := &wantPreview
		if err := os.MkdirAll(filepath.Join(agentsDir, "skills"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(local, "live"), filepath.Join(agentsDir, "skills", "live")); err != nil {
			t.Fatal(err)
		}
		entries, summary := buildSyncPlan(agentsDir, cfg)

		requireSingleStatus(t, entries, syncPlanLive)
		if summary.Live != 1 || summary.Drift() {
			t.Fatalf("summary = %+v, want one live and no drift", summary)
		}
	})

	t.Run("live-new", func(t *testing.T) {
		agentsDir := t.TempDir()
		local := t.TempDir()
		if err := os.MkdirAll(filepath.Join(local, "gone"), 0o755); err != nil {
			t.Fatal(err)
		}
		// Not yet installed: preview must report new/drift, not live.
		cfg := &Config{Skills: []Resource{{Name: "gone", LocalPath: local, Path: "gone"}}}
		entries, summary := buildSyncPlan(agentsDir, cfg)
		requireSingleStatus(t, entries, syncPlanNew)
		if summary.New != 1 || !summary.Drift() {
			t.Fatalf("summary = %+v, want one new and drift", summary)
		}
	})

	t.Run("live-missing-source", func(t *testing.T) {
		agentsDir := t.TempDir()
		cfg := &Config{Skills: []Resource{{Name: "dead", LocalPath: "/nonexistent/xyz", Path: "."}}}
		entries, summary := buildSyncPlan(agentsDir, cfg)
		if len(entries) != 1 || entries[0].Err == nil {
			t.Fatalf("want one failed entry, got %+v", entries)
		}
		if summary.Failed != 1 {
			t.Fatalf("summary = %+v, want one failed", summary)
		}
	})

	t.Run("live-broken-symlink", func(t *testing.T) {
		agentsDir := t.TempDir()
		local := t.TempDir()
		if err := os.MkdirAll(filepath.Join(local, "hole"), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := &Config{Skills: []Resource{{Name: "hole", LocalPath: local, Path: "hole"}}}
		if err := os.MkdirAll(filepath.Join(agentsDir, "skills"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/nonexistent-target", filepath.Join(agentsDir, "skills", "hole")); err != nil {
			t.Fatal(err)
		}
		entries, summary := buildSyncPlan(agentsDir, cfg)
		if len(entries) != 1 || entries[0].Err == nil {
			t.Fatalf("want one failed entry on broken symlink, got %+v", entries)
		}
		if summary.Failed != 1 {
			t.Fatalf("summary = %+v, want one failed", summary)
		}
	})
}

func requireSingleStatus(t *testing.T, entries []syncPlanEntry, want syncPlanStatus) {
	t.Helper()
	if len(entries) != 1 {
		t.Fatalf("got %d plan entries, want 1: %+v", len(entries), entries)
	}
	e := entries[0]
	if e.Err != nil {
		t.Fatalf("entry has an unexpected error: %v", e.Err)
	}
	if e.Status != want {
		t.Fatalf("status = %q, want %q (entry %+v)", e.Status, want, e)
	}
}

// --- output -----------------------------------------------------------------

func TestPrintSyncPlanShowsEveryStatusAndTrailer(t *testing.T) {
	entries := []syncPlanEntry{
		{Kind: KindSkill, Name: "a", Source: "repo-a", Status: syncPlanChanged},
		{Kind: KindAgent, Name: "b", Source: "repo-b", Status: syncPlanIdentical},
		{Kind: KindTask, Name: "c", Source: "repo-c", Status: syncPlanNew},
		{Kind: KindMemory, Name: "d", Source: "repo-d", Status: syncPlanRemoved},
		{Kind: KindSkill, Name: "e", Source: "/local/e", Status: syncPlanLive},
	}
	summary := syncPlanSummary{Changed: 1, Identical: 1, New: 1, Removed: 1, Live: 1}

	var buf bytes.Buffer
	printSyncPlanTo(&buf, entries, summary, false)
	out := buf.String()

	// New grid: "● changed    skill   a  repo-a" etc. Assert per-token so
	// spacing/alignment tweaks don't break the test.
	for _, want := range []struct{ status, kind, name, source string }{
		{"changed", "skill", "a", "repo-a"},
		{"identical", "agent", "b", "repo-b"},
		{"new", "task", "c", "repo-c"},
		{"removed", "memory", "d", "repo-d"},
		{"live", "skill", "e", "/local/e"},
	} {
		for _, token := range []string{want.status, want.kind, want.name, want.source} {
			if !strings.Contains(out, token) {
				t.Errorf("output missing %q for %v:\n%s", token, want, out)
			}
		}
	}
	trailer := "preview only, nothing changed."
	if !strings.Contains(out, trailer) {
		t.Errorf("output missing trailer %q:\n%s", trailer, out)
	}
	// Rule line and glyph presence.
	if !strings.Contains(out, "─") {
		t.Errorf("output missing rule line:\n%s", out)
	}
	if !strings.Contains(out, "●") && !strings.Contains(out, "○") {
		t.Errorf("output missing status glyph:\n%s", out)
	}
}

// --- exit codes (return value) ----------------------------------------------

func TestSyncPreviewExitCodes(t *testing.T) {
	t.Run("clean returns nil", func(t *testing.T) {
		agentsDir := t.TempDir()
		fx := newPreviewGitFixture(t)
		fx.write("skill-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-a", "skill-a"))
		previewInstall(t, agentsDir, fx.dir, "skill-a", "skill-a", KindSkill)

		cfg := &Config{Skills: []Resource{{Name: "skill-a", Repo: fx.dir, Path: "skill-a"}}}
		captureStdout(t, func() {
			if err := runSyncPreview(agentsDir, cfg); err != nil {
				t.Fatalf("clean preview returned an error: %v", err)
			}
		})
	})

	t.Run("drift returns an error", func(t *testing.T) {
		agentsDir := t.TempDir()
		fx := newPreviewGitFixture(t)
		fx.write("skill-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-a", "one"))
		previewInstall(t, agentsDir, fx.dir, "skill-a", "skill-a", KindSkill)
		fx.write("skill-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-a", "two"))

		cfg := &Config{Skills: []Resource{{Name: "skill-a", Repo: fx.dir, Path: "skill-a"}}}
		captureStdout(t, func() {
			if err := runSyncPreview(agentsDir, cfg); err == nil {
				t.Fatal("drifted preview returned nil, want an error")
			}
		})
	})

	t.Run("clone failure returns an error", func(t *testing.T) {
		agentsDir := t.TempDir()
		missing := filepath.Join(t.TempDir(), "no-such-repo")
		cfg := &Config{Skills: []Resource{{Name: "ghost", Repo: missing, Path: "ghost"}}}

		entries, summary := buildSyncPlan(agentsDir, cfg)
		if len(entries) != 1 || entries[0].Err == nil {
			t.Fatalf("expected one errored entry, got %+v", entries)
		}
		if entries[0].Status != "" {
			t.Fatalf("an errored entry must carry no status, got %q", entries[0].Status)
		}
		if summary.Failed != 1 {
			t.Fatalf("summary.Failed = %d, want 1", summary.Failed)
		}
		captureStdout(t, func() {
			if err := runSyncPreview(agentsDir, cfg); err == nil {
				t.Fatal("clone failure returned nil, want an error")
			}
		})
	})
}

// TestSyncPreviewNoDriftAfterProfileSync is the regression for the profile
// drift bug: with active profiles, `sage sync` installs every tracked resource
// into the catalog and links only the active ones into ~/.agents/skills, while
// `--preview` compared against ~/.agents alone. Every inactive resource then
// reported `new` forever, even after a successful sync. Preview must measure
// the directory sync installs into, and must still catch an active-tree link a
// sync would repair.
func TestSyncPreviewNoDriftAfterProfileSync(t *testing.T) {
	agents := setupTestAgentsDir(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(home, ".claude"), filepath.Join(home, ".gemini", "config")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	srcDir := t.TempDir()
	mkFile(t, srcDir, "skills/core-skill/SKILL.md", fmt.Sprintf(previewSkillManifest, "core-skill", "core"))
	mkFile(t, srcDir, "skills/extra-skill/SKILL.md", fmt.Sprintf(previewSkillManifest, "extra-skill", "extra"))

	cfg := &Config{
		SchemaVersion:  CurrentSchemaVersion,
		ActiveProfiles: []string{"core"},
		Profiles: map[string]ProfileSpec{
			"core":  {Description: "Core"},
			"extra": {Description: "Extra"},
		},
		Skills: []Resource{
			{Name: "core-skill", LocalPath: srcDir, Path: "skills/core-skill", Profiles: []string{"core"}},
			{Name: "extra-skill", LocalPath: srcDir, Path: "skills/extra-skill", Profiles: []string{"extra"}},
		},
	}
	if err := cfg.Save(agents); err != nil {
		t.Fatal(err)
	}

	if _, stderr, err := runCLI(t, "sync"); err != nil {
		t.Fatalf("sync failed: %v\n%s", err, stderr)
	}

	out, stderr, err := runCLI(t, "sync", "--preview", "--json")
	if err != nil {
		t.Fatalf("preview after sync reported drift: %v\n%s%s", err, out, stderr)
	}
	var report syncPreviewJSONOutput
	if jerr := json.Unmarshal([]byte(out), &report); jerr != nil {
		t.Fatalf("preview JSON: %v\n%s", jerr, out)
	}
	if report.Drift || report.Summary.New != 0 || report.Summary.Changed != 0 || report.Summary.Removed != 0 {
		t.Fatalf("preview after sync reports drift: %+v", report.Summary)
	}
	for _, e := range report.Entries {
		if e.Status != syncPlanLive {
			t.Errorf("local skill %q status = %q, want live", e.Name, e.Status)
		}
	}

	// The derived active tree is still part of the plan: a missing active link
	// is work `sage sync` would do, so preview must report it.
	if err := os.Remove(filepath.Join(agents, "skills", "core-skill")); err != nil {
		t.Fatal(err)
	}
	out, _, err = runCLI(t, "sync", "--preview", "--json")
	if err == nil {
		t.Fatalf("preview missed a missing active link: %s", out)
	}
	if jerr := json.Unmarshal([]byte(out), &report); jerr != nil {
		t.Fatalf("preview JSON: %v\n%s", jerr, out)
	}
	if report.Summary.Changed != 1 || !report.Drift {
		t.Fatalf("missing active link: summary = %+v, drift = %v; want 1 changed", report.Summary, report.Drift)
	}
}

// TestSyncPreviewProjectLocalProfilesAgreement pins the same preview/sync
// parity for a project-local .agents that carries active_profiles. Sync installs
// every tracked resource straight into the project tree (there is no catalog),
// so reconciling the global activation plan there would prune the inactive
// resources it just installed — and preview, which folds activation drift only
// for the global install root, would then report them `new` forever.
func TestSyncPreviewProjectLocalProfilesAgreement(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	project := t.TempDir()
	agents := filepath.Join(project, ".agents")
	if err := os.MkdirAll(agents, 0o755); err != nil {
		t.Fatal(err)
	}
	srcDir := t.TempDir()
	mkFile(t, srcDir, "skills/pl-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "pl-a", "a"))
	mkFile(t, srcDir, "skills/pl-b/SKILL.md", fmt.Sprintf(previewSkillManifest, "pl-b", "b"))

	cfg := &Config{
		SchemaVersion:  CurrentSchemaVersion,
		ActiveProfiles: []string{"core"},
		Profiles: map[string]ProfileSpec{
			"core":  {Description: "Core"},
			"extra": {Description: "Extra"},
		},
		Skills: []Resource{
			{Name: "pl-a", LocalPath: srcDir, Path: "skills/pl-a", Profiles: []string{"core"}},
			{Name: "pl-b", LocalPath: srcDir, Path: "skills/pl-b", Profiles: []string{"extra"}},
		},
	}
	if err := cfg.Save(agents); err != nil {
		t.Fatal(err)
	}

	if _, stderr, err := runCLI(t, "--agents-dir", agents, "sync"); err != nil {
		t.Fatalf("project-local profile sync failed: %v\n%s", err, stderr)
	}
	// A second sync must stay clean too: seeding a catalog from the project tree
	// would leave stale copies nothing reads back.
	if _, stderr, err := runCLI(t, "--agents-dir", agents, "sync"); err != nil {
		t.Fatalf("second project-local profile sync failed: %v\n%s", err, stderr)
	}
	// A project-local sync installs everything directly: the inactive resource
	// survives and no global-style catalog appears.
	for _, name := range []string{"pl-a", "pl-b"} {
		if _, err := os.Stat(filepath.Join(agents, "skills", name, "SKILL.md")); err != nil {
			t.Errorf("project-local sync dropped %s: %v", name, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(agents, "catalog")); !os.IsNotExist(err) {
		t.Errorf("project-local sync created a catalog: err=%v", err)
	}

	out, stderr, err := runCLI(t, "--agents-dir", agents, "sync", "--preview", "--json")
	if err != nil {
		t.Fatalf("preview after sync reported drift: %v\n%s%s", err, out, stderr)
	}
	var report syncPreviewJSONOutput
	if jerr := json.Unmarshal([]byte(out), &report); jerr != nil {
		t.Fatalf("preview JSON: %v\n%s", jerr, out)
	}
	if report.Drift || report.Summary.New != 0 || report.Summary.Changed != 0 || report.Summary.Removed != 0 {
		t.Fatalf("preview after sync reports drift: %+v", report.Summary)
	}
}

// TestSyncRemoteInstallOmitsVCSMetadataAndPreviewMatches covers a repository
// tracked at its root (`path: .`): the clone carries .git, which is scaffolding
// rather than resource content. Installing it polluted the destination and made
// every preview report the installed copy as changed, because a fresh clone's
// index can never match a stale one.
func TestSyncRemoteInstallOmitsVCSMetadataAndPreviewMatches(t *testing.T) {
	agents := setupTestAgentsDir(t)
	fx := newPreviewGitFixture(t)
	fx.write("SKILL.md", fmt.Sprintf(previewSkillManifest, "repo-skill", "repo-skill"))

	cfg := &Config{Skills: []Resource{{Name: "repo-skill", Repo: fx.dir, Path: "."}}}
	if err := cfg.Save(agents); err != nil {
		t.Fatal(err)
	}

	if _, stderr, err := runCLI(t, "sync"); err != nil {
		t.Fatalf("sync failed: %v\n%s", err, stderr)
	}
	dest := filepath.Join(agents, "skills", "repo-skill")
	if _, err := os.Lstat(filepath.Join(dest, ".git")); !os.IsNotExist(err) {
		t.Fatalf("installed copy carries .git metadata, want none (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "SKILL.md")); err != nil {
		t.Fatalf("installed copy is missing SKILL.md: %v", err)
	}

	out, stderr, err := runCLI(t, "sync", "--preview", "--json")
	if err != nil {
		t.Fatalf("preview after sync reported drift: %v\n%s%s", err, out, stderr)
	}
	var report syncPreviewJSONOutput
	if jerr := json.Unmarshal([]byte(out), &report); jerr != nil {
		t.Fatalf("preview JSON: %v\n%s", jerr, out)
	}
	if report.Drift || report.Summary.Identical != 1 {
		t.Fatalf("preview after sync: summary = %+v, drift = %v; want 1 identical", report.Summary, report.Drift)
	}
}

// TestSyncPreviewMatchesSanitizedSkillManifest covers the other half of the
// same comparison: sync rewrites an invalid frontmatter name on install, so
// preview must compare against the repaired content. Comparing raw source made
// every affected skill report `changed` after a clean sync.
func TestSyncPreviewMatchesSanitizedSkillManifest(t *testing.T) {
	agents := setupTestAgentsDir(t)
	fx := newPreviewGitFixture(t)
	fx.write("SKILL.md", "---\nname: stitch::react-components\ndescription: d\n---\nbody\n")

	cfg := &Config{Skills: []Resource{{Name: "react-components", Repo: fx.dir, Path: "."}}}
	if err := cfg.Save(agents); err != nil {
		t.Fatal(err)
	}

	if _, stderr, err := runCLI(t, "sync"); err != nil {
		t.Fatalf("sync failed: %v\n%s", err, stderr)
	}
	installed, err := os.ReadFile(filepath.Join(agents, "skills", "react-components", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(installed), "name: stitch-react-components") {
		t.Fatalf("install did not sanitize the manifest name:\n%s", installed)
	}

	out, stderr, err := runCLI(t, "sync", "--preview", "--json")
	if err != nil {
		t.Fatalf("preview after sync reported drift: %v\n%s%s", err, out, stderr)
	}
	var report syncPreviewJSONOutput
	if jerr := json.Unmarshal([]byte(out), &report); jerr != nil {
		t.Fatalf("preview JSON: %v\n%s", jerr, out)
	}
	if report.Drift || report.Summary.Identical != 1 {
		t.Fatalf("preview after sync: summary = %+v, drift = %v; want 1 identical", report.Summary, report.Drift)
	}
}

func TestSyncPreviewEmptyManifestExitsZero(t *testing.T) {
	dir := t.TempDir()

	_, stderr, err := runCLI(t, "--agents-dir", dir, "sync", "--preview")
	if err != nil {
		t.Fatalf("sync --preview on an empty manifest returned an error: %v", err)
	}
	if !strings.Contains(stderr, "No resources") {
		t.Errorf("empty-manifest stderr = %q, want the existing 'No resources' notice", stderr)
	}
}

// --- mutation guarantee -----------------------------------------------------

// TestSyncPreviewDoesNotMutate asserts the strongest promise of --preview: a
// drifted fixture is reported, yet the installed tree, the manifest, and the
// temporary clone all end exactly as they began.
func TestSyncPreviewDoesNotMutate(t *testing.T) {
	agentsDir := t.TempDir()
	fx := newPreviewGitFixture(t)
	fx.write("skill-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-a", "one"))
	previewInstall(t, agentsDir, fx.dir, "skill-a", "skill-a", KindSkill)

	// Record the manifest the way `sage add` would have.
	cfg := &Config{Skills: []Resource{{Name: "skill-a", Repo: fx.dir, Path: "skill-a"}}}
	if err := cfg.Save(agentsDir); err != nil {
		t.Fatal(err)
	}

	// Drift: upstream moves on.
	fx.write("skill-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-a", "two"))

	treeBefore := previewTreeHash(t, agentsDir)
	manifestBefore, err := os.ReadFile(filepath.Join(agentsDir, "sage.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	var cloneDirs []string
	prevHook := testPreviewClone
	testPreviewClone = func(_ context.Context, repo, ref string) (string, error) {
		dir, err := cloneRepo(repo, ref)
		cloneDirs = append(cloneDirs, dir)
		return dir, err
	}
	t.Cleanup(func() { testPreviewClone = prevHook })

	captureStdout(t, func() {
		if err := runSyncPreview(agentsDir, cfg); err == nil {
			t.Fatal("drifted preview returned nil, want an error")
		}
	})

	if treeAfter := previewTreeHash(t, agentsDir); treeAfter != treeBefore {
		t.Errorf("preview mutated the agents tree:\n%s -> %s", treeBefore, treeAfter)
	}
	manifestAfter, err := os.ReadFile(filepath.Join(agentsDir, "sage.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(manifestBefore, manifestAfter) {
		t.Errorf("preview rewrote sage.yaml:\n%s\n->\n%s", manifestBefore, manifestAfter)
	}
	if len(cloneDirs) == 0 {
		t.Fatal("no clone was observed; the fixture is not exercising the remote path")
	}
	for _, dir := range cloneDirs {
		if _, err := os.Lstat(dir); err == nil {
			t.Errorf("preview left its clone behind: %s", dir)
		}
	}
}

// --- flag safety ------------------------------------------------------------

func TestSyncPreviewFlagRegisteredAndNoDryRun(t *testing.T) {
	root := NewRootCmd()
	syncCmd, _, err := root.Find([]string{"sync"})
	if err != nil || syncCmd == nil || syncCmd == root {
		t.Fatalf("find sync: %v", err)
	}
	f := syncCmd.Flags().Lookup("preview")
	if f == nil {
		t.Fatal("sync does not register --preview")
	}
	if f.Shorthand != "n" {
		t.Errorf("sync --preview shorthand = %q, want %q", f.Shorthand, "n")
	}
	// Build the forbidden name from parts so this source file never contains
	// the literal flag spelling, while still failing if any flag matches it.
	forbidden := "dry" + "-" + "run"
	if f := syncCmd.Flags().Lookup(forbidden); f != nil {
		t.Fatalf("sync exposes the %q flag; the only preview spelling is --preview", forbidden)
	}
}

// --- helpers ----------------------------------------------------------------

// previewTreeHash digests a directory the same way the e2e tests do, so a
// preview run can be shown to leave links, directories, file modes, and file
// contents byte-for-byte unchanged.
func previewTreeHash(t *testing.T, root string) string {
	t.Helper()

	var lines []string
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)

		info, lerr := os.Lstat(path)
		if lerr != nil {
			return lerr
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, terr := os.Readlink(path)
			if terr != nil {
				return terr
			}
			lines = append(lines, fmt.Sprintf("link %s -> %s", rel, filepath.ToSlash(target)))
		case d.IsDir():
			lines = append(lines, fmt.Sprintf("dir  %s %o", rel, info.Mode().Perm()))
		default:
			sum, herr := previewHashFile(path)
			if herr != nil {
				return herr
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

func previewHashFile(path string) (string, error) {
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

// TestSyncPreviewRemoteTimeoutSkipsStalledSource pins the per-source budget on
// the read-only path: a preview clone that never answers is cut off, reported
// as a failed entry, and the remaining sources are still inspected.
func TestSyncPreviewRemoteTimeoutSkipsStalledSource(t *testing.T) {
	agentsDir := t.TempDir()
	fx := newPreviewGitFixture(t)
	fx.write("skill-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-a", "one"))
	fx.write("skill-b/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-b", "one"))
	previewInstall(t, agentsDir, fx.dir, "skill-a", "skill-a", KindSkill)
	previewInstall(t, agentsDir, fx.dir, "skill-b", "skill-b", KindSkill)

	cfg := &Config{SchemaVersion: CurrentSchemaVersion, Skills: []Resource{
		{Name: "stalled-1", Repo: "https://example.com/stalled", Path: "s1"},
		{Name: "stalled-2", Repo: "https://example.com/stalled", Path: "s2"},
		{Name: "skill-a", Repo: fx.dir, Path: "skill-a"},
		{Name: "skill-b", Repo: fx.dir, Path: "skill-b"},
	}}
	if err := cfg.Save(agentsDir); err != nil {
		t.Fatal(err)
	}

	prevHook := testPreviewClone
	testPreviewClone = func(ctx context.Context, repo, ref string) (string, error) {
		if repo == "https://example.com/stalled" {
			<-ctx.Done()
			return "", ctx.Err()
		}
		return cloneRepo(repo, ref)
	}
	t.Cleanup(func() { testPreviewClone = prevHook })

	start := time.Now()
	out, stderr, err := runCLI(t, "--agents-dir", agentsDir, "sync", "--preview", "--json", "--remote-timeout=250ms")
	elapsed := time.Since(start)

	if err == nil || !strings.Contains(err.Error(), "2 resource(s) failed to preview") {
		t.Fatalf("preview error = %v (stderr=%s)\n%s", err, stderr, out)
	}
	if elapsed > 30*time.Second {
		t.Errorf("preview took %s, want the 250ms budget to cut the stalled source", elapsed)
	}
	var report syncPreviewJSONOutput
	if jerr := json.Unmarshal([]byte(out), &report); jerr != nil {
		t.Fatalf("preview JSON: %v\n%s", jerr, out)
	}
	if report.Summary.Failed != 2 || report.Summary.Identical != 2 {
		t.Errorf("summary = %+v, want 2 failed and 2 identical", report.Summary)
	}
	for _, e := range report.Entries {
		switch {
		case strings.HasPrefix(e.Name, "stalled-"):
			if !strings.Contains(e.Error, "--remote-timeout") {
				t.Errorf("entry %s error = %q, want the budget named", e.Name, e.Error)
			}
		case e.Error != "":
			t.Errorf("entry %s failed after the stalled source: %s", e.Name, e.Error)
		}
	}
}

func TestLocalPreviewStatusRejectsBrokenSymlinks(t *testing.T) {
	pv := resolvedTempDir(t)

	// Repro A: relative symlink inside a symlinked agentsDir matches cleanSrc
	// lexically, while the kernel resolves ".." from the physical parent (ENOENT).
	physAgents := filepath.Join(pv, "deep", "a", "b", "c", "agents")
	physSkills := filepath.Join(physAgents, "skills")
	if err := os.MkdirAll(physSkills, 0o755); err != nil {
		t.Fatal(err)
	}
	srcAlpha := filepath.Join(pv, "src", "alpha")
	if err := os.MkdirAll(srcAlpha, 0o755); err != nil {
		t.Fatal(err)
	}
	symAgents := filepath.Join(pv, "sym-agents")
	if err := os.Symlink(physAgents, symAgents); err != nil {
		t.Skipf("symlink creation not supported: %v", err)
	}
	if err := os.Symlink(filepath.Join("..", "..", "src", "alpha"), filepath.Join(physSkills, "rel-broken-lexical")); err != nil {
		t.Skipf("symlink creation not supported: %v", err)
	}

	status, err := localPreviewStatus(symAgents, KindSkill, Resource{Name: "rel-broken-lexical"}, srcAlpha)
	if err == nil || !strings.Contains(err.Error(), "broken symlink at ") {
		t.Fatalf("Repro A: got (status=%q, err=%v), want broken symlink error", status, err)
	}

	// Repro B: src contains symlink/.. that exists physically; cand points to the
	// lexically cleaned path which does not exist.
	realSibling := filepath.Join(pv, "deep", "a", "b", "real-sibling")
	if err := os.MkdirAll(realSibling, 0o755); err != nil {
		t.Fatal(err)
	}
	jump := filepath.Join(pv, "jump")
	if err := os.Symlink(filepath.Join(pv, "deep", "a", "b", "c"), jump); err != nil {
		t.Skipf("symlink creation not supported: %v", err)
	}
	sep := string(filepath.Separator)
	srcViaJump := jump + sep + ".." + sep + "real-sibling"
	cleanedMissing := filepath.Join(pv, "real-sibling")
	if err := os.Symlink(cleanedMissing, filepath.Join(physSkills, "abs-broken-clean")); err != nil {
		t.Skipf("symlink creation not supported: %v", err)
	}

	status, err = localPreviewStatus(physAgents, KindSkill, Resource{Name: "abs-broken-clean"}, srcViaJump)
	if err == nil || !strings.Contains(err.Error(), "broken symlink at ") {
		t.Fatalf("Repro B: got (status=%q, err=%v), want broken symlink error", status, err)
	}

	// Control C: exact raw absolute target == src reports live.
	if err := os.Symlink(srcAlpha, filepath.Join(physSkills, "abs-live")); err != nil {
		t.Skipf("symlink creation not supported: %v", err)
	}
	if status, err := localPreviewStatus(physAgents, KindSkill, Resource{Name: "abs-live"}, srcAlpha); err != nil || status != syncPlanLive {
		t.Fatalf("Control C: got (status=%q, err=%v), want (%q, nil)", status, err, syncPlanLive)
	}

	// Control D: valid relative target matching src reports live.
	relToAlpha, err := filepath.Rel(physSkills, srcAlpha)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(relToAlpha, filepath.Join(physSkills, "rel-live")); err != nil {
		t.Skipf("symlink creation not supported: %v", err)
	}
	if status, err := localPreviewStatus(physAgents, KindSkill, Resource{Name: "rel-live"}, srcAlpha); err != nil || status != syncPlanLive {
		t.Fatalf("Control D: got (status=%q, err=%v), want (%q, nil)", status, err, syncPlanLive)
	}

	// Control E: valid symlink pointing to a different existing target reports changed.
	if err := os.Symlink(realSibling, filepath.Join(physSkills, "abs-changed")); err != nil {
		t.Skipf("symlink creation not supported: %v", err)
	}
	if status, err := localPreviewStatus(physAgents, KindSkill, Resource{Name: "abs-changed"}, srcAlpha); err != nil || status != syncPlanChanged {
		t.Fatalf("Control E: got (status=%q, err=%v), want (%q, nil)", status, err, syncPlanChanged)
	}
}
