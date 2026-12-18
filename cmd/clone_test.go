package cmd

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
)

func TestParseGitHubTreeURL(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		wantRepoURL   string
		wantRef       string
		wantSkillPath string
		wantOK        bool
	}{
		{
			name:          "standard tree URL",
			input:         "https://github.com/mattpocock/skills/tree/main/tdd",
			wantRepoURL:   "https://github.com/mattpocock/skills",
			wantRef:       "main",
			wantSkillPath: "tdd",
			wantOK:        true,
		},
		{
			name:          "tree URL with nested path",
			input:         "https://github.com/owner/repo/tree/dev/some/nested/skill",
			wantRepoURL:   "https://github.com/owner/repo",
			wantRef:       "dev",
			wantSkillPath: "some/nested/skill",
			wantOK:        true,
		},
		{
			name:          "trailing slash stripped",
			input:         "https://github.com/mattpocock/skills/tree/main/tdd/",
			wantRepoURL:   "https://github.com/mattpocock/skills",
			wantRef:       "main",
			wantSkillPath: "tdd",
			wantOK:        true,
		},
		{
			name:   "plain repo URL without tree",
			input:  "https://github.com/owner/repo",
			wantOK: false,
		},
		{
			name:   "shorthand — not a full URL",
			input:  "owner/repo/path",
			wantOK: false,
		},
		{
			name:   "empty string",
			input:  "",
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoURL, ref, skillPath, ok := parseGitHubTreeURL(tt.input)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if repoURL != tt.wantRepoURL {
				t.Errorf("repoURL = %q, want %q", repoURL, tt.wantRepoURL)
			}
			if ref != tt.wantRef {
				t.Errorf("ref = %q, want %q", ref, tt.wantRef)
			}
			if skillPath != tt.wantSkillPath {
				t.Errorf("skillPath = %q, want %q", skillPath, tt.wantSkillPath)
			}
		})
	}
}

func TestParseNpxInstallCommand(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		wantShorthand string
		wantOK        bool
	}{
		{
			name:          "npx skills@latest add owner/repo/path",
			input:         "npx skills@latest add mattpocock/skills/grill-me",
			wantShorthand: "mattpocock/skills/grill-me",
			wantOK:        true,
		},
		{
			name:          "npx with any package name and add subcommand",
			input:         "npx other-pkg@1.2.3 add owner/repo/path",
			wantShorthand: "owner/repo/path",
			wantOK:        true,
		},
		{
			name:          "npx without version tag",
			input:         "npx skills add owner/repo/path",
			wantShorthand: "owner/repo/path",
			wantOK:        true,
		},
		{
			name:          "npx nested skill path",
			input:         "npx skills@latest add owner/repo/some/nested/skill",
			wantShorthand: "owner/repo/some/nested/skill",
			wantOK:        true,
		},
		{
			name:   "not an npx command",
			input:  "owner/repo/path",
			wantOK: false,
		},
		{
			name:   "npx missing add subcommand — not matched",
			input:  "npx skills@latest owner/repo/path",
			wantOK: false,
		},
		{
			name:   "plain https URL",
			input:  "https://github.com/owner/repo/tree/main/tdd",
			wantOK: false,
		},
		{
			name:   "empty string",
			input:  "",
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shorthand, ok := parseNpxInstallCommand(tt.input)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if shorthand != tt.wantShorthand {
				t.Errorf("shorthand = %q, want %q", shorthand, tt.wantShorthand)
			}
		})
	}
}

func TestParseGitHubShorthand(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		wantRepoURL   string
		wantSkillPath string
		wantOK        bool
	}{
		{
			name:          "basic shorthand",
			input:         "mattpocock/skills/tdd",
			wantRepoURL:   "https://github.com/mattpocock/skills",
			wantSkillPath: "tdd",
			wantOK:        true,
		},
		{
			name:          "nested skill path",
			input:         "owner/repo/some/nested/skill",
			wantRepoURL:   "https://github.com/owner/repo",
			wantSkillPath: "some/nested/skill",
			wantOK:        true,
		},
		{
			name:          "two-segment owner/repo with no path",
			input:         "sickn33/antigravity-awesome-skills",
			wantRepoURL:   "https://github.com/sickn33/antigravity-awesome-skills",
			wantSkillPath: "",
			wantOK:        true,
		},
		{
			name:   "full HTTPS URL rejected",
			input:  "https://github.com/owner/repo/tree/main/tdd",
			wantOK: false,
		},
		{
			name:          "only owner/repo — no path segment",
			input:         "owner/repo",
			wantRepoURL:   "https://github.com/owner/repo",
			wantSkillPath: "",
			wantOK:        true,
		},
		{
			name:   "empty string",
			input:  "",
			wantOK: false,
		},
		{
			name:   "leading slash — empty owner",
			input:  "/owner/repo/path",
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoURL, skillPath, ok := parseGitHubShorthand(tt.input)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if repoURL != tt.wantRepoURL {
				t.Errorf("repoURL = %q, want %q", repoURL, tt.wantRepoURL)
			}
			if skillPath != tt.wantSkillPath {
				t.Errorf("skillPath = %q, want %q", skillPath, tt.wantSkillPath)
			}
		})
	}
}

func TestParseRepoArg(t *testing.T) {
	tests := []struct {
		name     string
		arg      string
		flagRef  string
		flagPath string
		wantRepo string
		wantRef  string
		wantPath string
		wantErr  string
	}{
		{
			name:     "tree URL expands all three",
			arg:      "https://github.com/owner/repo/tree/main/skill-name",
			wantRepo: "https://github.com/owner/repo",
			wantRef:  "main",
			wantPath: "skill-name",
		},
		{
			name:     "tree URL flag ref wins over detected ref",
			arg:      "https://github.com/owner/repo/tree/main/skill-name",
			flagRef:  "dev",
			wantRepo: "https://github.com/owner/repo",
			wantRef:  "dev",
			wantPath: "skill-name",
		},
		{
			name:     "tree URL flag path wins over detected path",
			arg:      "https://github.com/owner/repo/tree/main/skill-name",
			flagPath: "other",
			wantRepo: "https://github.com/owner/repo",
			wantRef:  "main",
			wantPath: "other",
		},
		{
			name:     "shorthand owner/repo/path",
			arg:      "spf13/go-skills/go",
			wantRepo: "https://github.com/spf13/go-skills",
			wantRef:  "",
			wantPath: "go",
		},
		{
			name:     "npx command extracts shorthand",
			arg:      "npx skills@latest add spf13/go-skills/cobra-viper",
			wantRepo: "https://github.com/spf13/go-skills",
			wantRef:  "",
			wantPath: "cobra-viper",
		},
		{
			name:     "npx command with two-segment owner/repo (no path)",
			arg:      "npx skills add sickn33/antigravity-awesome-skills",
			wantRepo: "https://github.com/sickn33/antigravity-awesome-skills",
			wantRef:  "",
			wantPath: "",
		},
		{
			name:     "shorthand owner/repo expands with no path",
			arg:      "sickn33/antigravity-awesome-skills",
			wantRepo: "https://github.com/sickn33/antigravity-awesome-skills",
			wantRef:  "",
			wantPath: "",
		},
		{
			name:     "plain URL passthrough",
			arg:      "https://github.com/owner/repo.git",
			wantRepo: "https://github.com/owner/repo.git",
			wantRef:  "",
			wantPath: "",
		},
		{
			name:     "plain URL with flag path",
			arg:      "https://github.com/owner/repo.git",
			flagPath: "my-skill",
			wantRepo: "https://github.com/owner/repo.git",
			wantRef:  "",
			wantPath: "my-skill",
		},
		{
			name:     "@ref on shorthand with path",
			arg:      "spf13/go-skills/go@v1.2.0",
			wantRepo: "https://github.com/spf13/go-skills",
			wantRef:  "v1.2.0",
			wantPath: "go",
		},
		{
			name:     "@ref on two-segment shorthand",
			arg:      "sickn33/antigravity-awesome-skills@v2",
			wantRepo: "https://github.com/sickn33/antigravity-awesome-skills",
			wantRef:  "v2",
			wantPath: "",
		},
		{
			name:     "@ref on a full git URL",
			arg:      "https://github.com/owner/repo.git@v1.2.0",
			wantRepo: "https://github.com/owner/repo.git",
			wantRef:  "v1.2.0",
			wantPath: "",
		},
		{
			name:     "npx command carries @ref on the shorthand",
			arg:      "npx skills@latest add spf13/go-skills/cobra-viper@v1.0.0",
			wantRepo: "https://github.com/spf13/go-skills",
			wantRef:  "v1.0.0",
			wantPath: "cobra-viper",
		},
		{
			name:     "npx package version is not a ref",
			arg:      "npx skills@latest add spf13/go-skills/cobra-viper",
			wantRepo: "https://github.com/spf13/go-skills",
			wantRef:  "",
			wantPath: "cobra-viper",
		},
		{
			name:     "tree URL ref beats @ref",
			arg:      "https://github.com/owner/repo/tree/main/skill-name@v2",
			wantRepo: "https://github.com/owner/repo",
			wantRef:  "main",
			wantPath: "skill-name",
		},
		{
			name:     "--ref beats @ref on shorthand",
			arg:      "spf13/go-skills/go@v1.2.0",
			flagRef:  "dev",
			wantRepo: "https://github.com/spf13/go-skills",
			wantRef:  "dev",
			wantPath: "go",
		},
		{
			name:     "URL userinfo @ is not a ref selector",
			arg:      "https://user@github.com/owner/repo.git",
			wantRepo: "https://user@github.com/owner/repo.git",
			wantRef:  "",
			wantPath: "",
		},
		{
			// A collapsed "//" leaves "user:pw" before the "@"; splitting it as
			// ref sugar would strand the credential in a fragment no redactor
			// can see.
			name:     "collapsed-slash credential source is not ref sugar",
			arg:      "https:/user:pw@example.invalid/x",
			wantRepo: "https:/user:pw@example.invalid/x",
			wantRef:  "",
			wantPath: "",
		},
		{
			name:     "local path is returned verbatim",
			arg:      "./my-skills",
			flagPath: "sub",
			wantRepo: "./my-skills",
			wantRef:  "",
			wantPath: "sub",
		},
		{
			name:    "@ref on a local path is refused",
			arg:     "./my-skills@v1",
			wantErr: "@\" ref sugar is not supported on local paths",
		},
		{
			name:    "empty ref after @",
			arg:     "spf13/go-skills/go@",
			wantErr: `empty ref after "@"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, ref, path, err := parseRepoArg(tt.arg, tt.flagRef, tt.flagPath)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %q, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if repo != tt.wantRepo {
				t.Errorf("repo = %q, want %q", repo, tt.wantRepo)
			}
			if ref != tt.wantRef {
				t.Errorf("ref = %q, want %q", ref, tt.wantRef)
			}
			if path != tt.wantPath {
				t.Errorf("path = %q, want %q", path, tt.wantPath)
			}
		})
	}
}

// initTaggedRepo initializes a bare-worktree git repository for tag fixtures.
func initTaggedRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if _, err := git.PlainInit(dir, false); err != nil {
		t.Fatalf("PlainInit: %v", err)
	}
	return dir
}

// tagFixtureCommit commits a file at the given author time and returns its hash.
func tagFixtureCommit(t *testing.T, dir, rel, content string, when time.Time) plumbing.Hash {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatalf("PlainOpen: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.WriteFile(full, []byte(content), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := wt.Add(rel); err != nil {
		t.Fatalf("Add: %v", err)
	}
	h, err := wt.Commit("commit", &git.CommitOptions{Author: &object.Signature{
		Name: "tester", Email: "tester@example.com", When: when,
	}})
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	return h
}

// tagFixtureTag creates a lightweight tag at h.
func tagFixtureTag(t *testing.T, dir, name string, h plumbing.Hash) {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatalf("PlainOpen: %v", err)
	}
	if _, err := repo.CreateTag(name, h, nil); err != nil {
		t.Fatalf("CreateTag(%s): %v", name, err)
	}
}

// TestResolveLatestTag exercises tag selection against real go-git fixtures:
// semver tags pick the numerically newest, and non-semver tags fall back to the
// most recent commit.
func TestResolveLatestTag(t *testing.T) {
	t.Run("semver prefers numeric ordering", func(t *testing.T) {
		dir := initTaggedRepo(t)
		h := tagFixtureCommit(t, dir, "SKILL.md", "content", time.Now())
		for _, tag := range []string{"v1.0.0", "v2.0.0", "v10.0.0", "v9.1"} {
			tagFixtureTag(t, dir, tag, h)
		}
		got, err := resolveLatestTag(previewFileURL(t, dir))
		if err != nil {
			t.Fatalf("resolveLatestTag: %v", err)
		}
		if got != "v10.0.0" {
			t.Fatalf("resolveLatestTag = %q, want v10.0.0", got)
		}
	})

	t.Run("non-semver falls back to commit date", func(t *testing.T) {
		dir := initTaggedRepo(t)
		old := tagFixtureCommit(t, dir, "SKILL.md", "old", time.Now().Add(-2*time.Hour))
		tagFixtureTag(t, dir, "release-alpha", old)
		newer := tagFixtureCommit(t, dir, "SKILL.md", "new", time.Now())
		tagFixtureTag(t, dir, "release-beta", newer)

		got, err := resolveLatestTag(previewFileURL(t, dir))
		if err != nil {
			t.Fatalf("resolveLatestTag: %v", err)
		}
		if got != "release-beta" {
			t.Fatalf("resolveLatestTag = %q, want release-beta", got)
		}
	})
}

// helpers for finder tests ---------------------------------------------------
func mkFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func sortedStrings(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------------------

func TestFindAgents(t *testing.T) {
	dir := t.TempDir()
	mkFile(t, dir, "agents/code-reviewer/agent.md", "---\nid: code-reviewer\n---\n")
	mkFile(t, dir, "agents/deploy-specialist/agent.md", "---\nid: deploy\n---\n")
	mkFile(t, dir, ".git/agents/ignored/agent.md", "should be skipped")

	paths, err := findAgents(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := sortedStrings(paths)
	want := []string{"agents/code-reviewer", "agents/deploy-specialist"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] got %q, want %q", i, got[i], want[i])
		}
	}
}

func TestFindTasks(t *testing.T) {
	dir := t.TempDir()
	mkFile(t, dir, "tasks/daily-review/task.md", "---\nkind: task\n---\n")
	mkFile(t, dir, "tasks/weekly-sync/task.md", "---\nkind: task\n---\n")
	mkFile(t, dir, ".git/tasks/ignored/task.md", "should be skipped")

	paths, err := findTasks(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := sortedStrings(paths)
	want := []string{"tasks/daily-review", "tasks/weekly-sync"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] got %q, want %q", i, got[i], want[i])
		}
	}
}

func TestFindMemories(t *testing.T) {
	dir := t.TempDir()
	mkFile(t, dir, "memories/arch-decisions.md", "---\nid: arch_001\n---\n")
	mkFile(t, dir, "memories/user-prefs.md", "---\nid: prefs_001\n---\n")
	mkFile(t, dir, ".git/memories/ignored.md", "should be skipped")
	mkFile(t, dir, "memories/plain.md", "just plain text")

	paths, err := findMemories(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := sortedStrings(paths)
	want := []string{"memories/arch-decisions.md", "memories/plain.md", "memories/user-prefs.md"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] got %q, want %q", i, got[i], want[i])
		}
	}
}

// scaffoldDirs are the directory names discovery must prune. They must not be
// mistaken for real resource directories even when they contain marker files.
var scaffoldDirs = []string{"templates", "testdata", "vendor", "node_modules"}

// TestFindSkillsSkipsScaffoldDirs is the regression test for the go-skills
// scaffold: a repo holding a real skill plus templates/skill/SKILL.md must
// discover exactly the real skill, named "skill" never being registered.
func TestFindSkillsSkipsScaffoldDirs(t *testing.T) {
	dir := t.TempDir()
	mkFile(t, dir, "go/SKILL.md", "")
	for _, skip := range scaffoldDirs {
		mkFile(t, dir, skip+"/skill/SKILL.md", "scaffold")
		mkFile(t, dir, "nested/"+skip+"/x/SKILL.md", "scaffold")
	}
	mkFile(t, dir, ".git/skill/SKILL.md", "metadata")

	paths, err := findSkills(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := sortedStrings(paths)
	want := []string{"go"}
	if len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestFindAgentsSkipsScaffoldDirs(t *testing.T) {
	dir := t.TempDir()
	mkFile(t, dir, "agents/reviewer/agent.md", "")
	for _, skip := range scaffoldDirs {
		mkFile(t, dir, skip+"/reviewer/agent.md", "scaffold")
	}
	mkFile(t, dir, ".git/reviewer/agent.md", "metadata")

	paths, err := findAgents(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := sortedStrings(paths)
	if len(got) != 1 || got[0] != "agents/reviewer" {
		t.Fatalf("got %v, want [agents/reviewer]", got)
	}
}

func TestFindMemoriesSkipsScaffoldDirs(t *testing.T) {
	dir := t.TempDir()
	mkFile(t, dir, "memories/arch.md", "")
	for _, skip := range scaffoldDirs {
		mkFile(t, dir, skip+"/memories/notes.md", "scaffold")
	}
	mkFile(t, dir, ".git/memories/notes.md", "metadata")

	paths, err := findMemories(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := sortedStrings(paths)
	if len(got) != 1 || got[0] != "memories/arch.md" {
		t.Fatalf("got %v, want [memories/arch.md]", got)
	}
}

func TestFindCommandsSkipsScaffoldDirs(t *testing.T) {
	dir := t.TempDir()
	mkFile(t, dir, "commands/deploy.md", "")
	for _, skip := range scaffoldDirs {
		mkFile(t, dir, skip+"/commands/x.md", "scaffold")
	}
	mkFile(t, dir, ".git/commands/x.md", "metadata")

	paths, err := findCommands(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := sortedStrings(paths)
	if len(got) != 1 || got[0] != "commands/deploy.md" {
		t.Fatalf("got %v, want [commands/deploy.md]", got)
	}
}

// TestFindSkillsKeepsWalkRootNamedScaffold pins the guard that only prunes
// directories below the walk root: a user may legitimately point sage at a
// directory that itself is named after one of the pruned names.
func TestFindSkillsKeepsWalkRootNamedScaffold(t *testing.T) {
	root := filepath.Join(t.TempDir(), "templates")
	mkFile(t, root, "go/SKILL.md", "")

	paths, err := findSkills(root)
	if err != nil {
		t.Fatal(err)
	}
	got := sortedStrings(paths)
	if len(got) != 1 || got[0] != "go" {
		t.Fatalf("got %v, want [go]", got)
	}
}

func TestShouldSkipDir(t *testing.T) {
	for _, name := range append([]string{".git"}, scaffoldDirs...) {
		if !shouldSkipDir(name) {
			t.Errorf("shouldSkipDir(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"skills", "agents", "tasks", "memories", "commands", "go", "templates2"} {
		if shouldSkipDir(name) {
			t.Errorf("shouldSkipDir(%q) = true, want false", name)
		}
	}
}

func TestDetectKinds(t *testing.T) {
	dir := t.TempDir()
	mkFile(t, dir, "skills/go/SKILL.md", "")
	mkFile(t, dir, "templates/scaffold/SKILL.md", "scaffold, not a skill")
	mkFile(t, dir, "agents/reviewer/agent.md", "")
	mkFile(t, dir, "tasks/daily/task.md", "")
	mkFile(t, dir, "memories/prefs.md", "")

	found, err := detectKinds(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(found[KindSkill]) != 1 || found[KindSkill][0] != "skills/go" {
		t.Errorf("skills: got %v", found[KindSkill])
	}
	if len(found[KindAgent]) != 1 || found[KindAgent][0] != "agents/reviewer" {
		t.Errorf("agents: got %v", found[KindAgent])
	}
	if len(found[KindTask]) != 1 || found[KindTask][0] != "tasks/daily" {
		t.Errorf("tasks: got %v", found[KindTask])
	}
	if len(found[KindMemory]) != 1 || found[KindMemory][0] != "memories/prefs.md" {
		t.Errorf("memories: got %v", found[KindMemory])
	}
}

// ---------------------------------------------------------------------------
// Local-path helpers
// ---------------------------------------------------------------------------

func TestIsLocalPath(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		{".", true},
		{"..", true},
		{"~/code/skills", true},
		{`~\code\skills`, true},
		{"~", true},
		{".", true},
		{"..", true},
		{"./skills", true},
		{`.\skills`, true},
		{"../skills", true},
		{`..\skills`, true},
		{"/absolute/path", true},
		{`\absolute\path`, true},
		{"owner/repo", false},
		{"owner/repo/path", false},
		{"https://github.com/owner/repo", false},
		{"npx skills@latest add owner/repo/path", false},
	}
	for _, tt := range tests {
		if got := isLocalPath(tt.input); got != tt.want {
			t.Errorf("isLocalPath(%q) = %v, want %v", tt.input, got, tt.want)
		}
	}
}

func TestExpandPath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		input   string
		wantSuf string // expected suffix of the result
		wantErr bool
	}{
		{"~/foo/bar", "/foo/bar", false},
		{`~\foo\bar`, "/foo/bar", false},
		{`~/foo\bar`, "/foo/bar", false},
		{"~", "", false}, // result == home
		{"/abs/path", "/abs/path", false},
	}
	for _, tt := range tests {
		got, err := expandPath(tt.input)
		if (err != nil) != tt.wantErr {
			t.Errorf("expandPath(%q) err = %v, wantErr %v", tt.input, err, tt.wantErr)
			continue
		}
		if tt.input == "~" {
			if got != home {
				t.Errorf("expandPath(~) = %q, want %q", got, home)
			}
			continue
		}
		want := filepath.Join(home, filepath.FromSlash(tt.wantSuf))
		if tt.input == "/abs/path" {
			want, _ = filepath.Abs("/abs/path")
		}
		if got != want {
			t.Errorf("expandPath(%q) = %q, want %q", tt.input, got, want)
		}
	}
}

func TestLinkPath(t *testing.T) {
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "link")

	// Create symlink.
	if err := linkPath(src, dst, KindSkill); err != nil {
		t.Fatalf("linkPath: %v", err)
	}
	fi, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("Lstat after linkPath: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("expected a symlink, got a regular entry")
	}
	target, err := os.Readlink(dst)
	if err != nil {
		t.Fatal(err)
	}
	if target != src {
		t.Errorf("symlink target = %q, want %q", target, src)
	}

	// Replace existing symlink — should not error.
	src2 := t.TempDir()
	if err := linkPath(src2, dst, KindSkill); err != nil {
		t.Fatalf("linkPath (replace): %v", err)
	}
	target2, _ := os.Readlink(dst)
	if target2 != src2 {
		t.Errorf("replaced symlink target = %q, want %q", target2, src2)
	}

	// Real directory at dst — should error.
	realDir := t.TempDir()
	if err := linkPath(src, realDir, KindSkill); err == nil {
		t.Error("expected error when dst is a real directory, got nil")
	}
}

func TestSyncLocalResource(t *testing.T) {
	srcRoot := t.TempDir()
	mkFile(t, srcRoot, "cobra-viper/SKILL.md", "---\nname: cobra-viper\n---\n")
	mkFile(t, srcRoot, "cobra-viper/prompt.md", "prompt content")

	agentsD := t.TempDir()
	r := Resource{
		Name:      "cobra-viper",
		LocalPath: srcRoot,
		Path:      "cobra-viper",
	}

	txns, err := syncLocalResource(agentsD, KindSkill, r)
	if err != nil {
		t.Fatalf("syncLocalResource: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	link := filepath.Join(agentsD, "skills", "cobra-viper")
	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("Lstat %s: %v", link, err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("expected symlink at skills/cobra-viper")
	}
	target, _ := os.Readlink(link)
	if target != filepath.Join(srcRoot, "cobra-viper") {
		t.Errorf("symlink target = %q, want %q", target, filepath.Join(srcRoot, "cobra-viper"))
	}
}

func TestSyncLocalResourceMirrorsToGeminiWhenAgentsSkillExists(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	srcRoot := t.TempDir()
	mkFile(t, srcRoot, "cobra-viper/SKILL.md", "---\nname: cobra-viper\n---\nskill instructions")

	agentsDir := filepath.Join(home, ".agents")
	mkFile(t, agentsDir, "skills/cobra-viper/SKILL.md", "---\nname: cobra-viper\n---\nexisting skill")
	r := Resource{Name: "cobra-viper", LocalPath: srcRoot, Path: "cobra-viper"}

	if _, err := syncLocalResource(agentsDir, KindSkill, r); err == nil {
		t.Fatal("syncLocalResource succeeded despite the existing .agents skill directory")
	}

	geminiSkill := filepath.Join(home, ".gemini", "config", "skills", "cobra-viper")
	fi, err := os.Lstat(geminiSkill)
	if err != nil {
		t.Fatalf("Lstat mirrored Gemini skill: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("expected a symlink at the mirrored Gemini skill path")
	}
}

func TestSyncResourceFromDirMirrorsGlobalSkillsToGemini(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	tmpDir := t.TempDir()
	mkFile(t, tmpDir, "cobra-viper/SKILL.md", "---\nname: cobra-viper\n---\nskill instructions")

	r := Resource{Name: "cobra-viper", Path: "cobra-viper"}
	txns, err := syncResourceFromDir(filepath.Join(home, ".agents"), KindSkill, tmpDir, r)
	if err != nil {
		t.Fatalf("syncResourceFromDir: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	geminiSkill := filepath.Join(home, ".gemini", "config", "skills", "cobra-viper", "SKILL.md")
	contents, err := os.ReadFile(geminiSkill)
	if err != nil {
		t.Fatalf("reading mirrored Gemini skill: %v", err)
	}
	if !strings.Contains(string(contents), "skill instructions") {
		t.Errorf("Gemini skill contents = %q, want it to contain %q", contents, "skill instructions")
	}
}

func TestLocalResourceKind(t *testing.T) {
	dir := t.TempDir()

	// No marker → not a resource.
	if _, ok := localResourceKind(dir); ok {
		t.Error("expected no kind for empty directory")
	}

	// Add SKILL.md.
	mkFile(t, dir, "SKILL.md", "")
	kind, ok := localResourceKind(dir)
	if !ok {
		t.Fatal("expected KindSkill, got nothing")
	}
	if kind != KindSkill {
		t.Errorf("got %q, want KindSkill", kind)
	}
}

func TestSyncResourceFromDirDoesNotFollowSymlinkLeaf(t *testing.T) {
	agentsDir := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "prefs.md")
	originalContent := "SURVIVE: original sensitive user content"
	if err := os.WriteFile(outsideFile, []byte(originalContent), 0644); err != nil {
		t.Fatal(err)
	}

	memoriesDir := filepath.Join(agentsDir, "memories")
	if err := os.MkdirAll(memoriesDir, 0755); err != nil {
		t.Fatal(err)
	}

	destLink := filepath.Join(memoriesDir, "prefs")
	if err := os.Symlink(outsideFile, destLink); err != nil {
		t.Skipf("symlink creation not supported: %v", err)
	}

	tmpDir := t.TempDir()
	newContent := "NEW: repo content"
	if err := os.WriteFile(filepath.Join(tmpDir, "prefs.md"), []byte(newContent), 0644); err != nil {
		t.Fatal(err)
	}

	r := Resource{Name: "prefs", Path: "prefs.md"}
	txns, err := syncResourceFromDir(agentsDir, KindMemory, tmpDir, r)
	if err != nil {
		t.Fatalf("syncResourceFromDir: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	gotOutside, err := os.ReadFile(outsideFile)
	if err != nil {
		t.Fatalf("reading outside file: %v", err)
	}
	if string(gotOutside) != originalContent {
		t.Fatalf("OUT-OF-ROOT WRITE OCCURRED! outside file was overwritten: got %q, want %q", string(gotOutside), originalContent)
	}

	destFi, err := os.Lstat(destLink)
	if err != nil {
		t.Fatalf("Lstat destLink: %v", err)
	}
	if destFi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("destLink is still a symlink; expected regular file replacement")
	}
	gotDest, err := os.ReadFile(destLink)
	if err != nil {
		t.Fatalf("reading dest: %v", err)
	}
	if string(gotDest) != newContent {
		t.Fatalf("dest content = %q, want %q", string(gotDest), newContent)
	}
}

func TestSyncResourceFromDirAllowsPathBeginningWithDots(t *testing.T) {
	agentsDir := t.TempDir()
	tmpDir := t.TempDir()

	// Legitimate directory inside repo whose name starts with .. (e.g. ..foo)
	dotDir := filepath.Join(tmpDir, "..foo")
	if err := os.MkdirAll(dotDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dotDir, "SKILL.md"), []byte("---\nname: valid-skill\n---\nskill instructions"), 0644); err != nil {
		t.Fatal(err)
	}

	r := Resource{Name: "valid-skill", Path: "..foo"}
	txns, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, r)
	if err != nil {
		t.Fatalf("syncResourceFromDir failed for legitimate in-repo path %q: %v", r.Path, err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	dest := filepath.Join(agentsDir, "skills", "valid-skill", "SKILL.md")
	content, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("reading synced skill: %v", err)
	}
	if !strings.Contains(string(content), "skill instructions") {
		t.Fatalf("synced content = %q, want it to contain %q", string(content), "skill instructions")
	}
}

func TestOpenOutputFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "out.txt")

	// 1. Create a regular file.
	f, err := openOutputFile(target, fileMode)
	if err != nil {
		t.Fatalf("openOutputFile on new file: %v", err)
	}
	if _, err := f.WriteString("initial content"); err != nil {
		_ = f.Close()
		t.Fatalf("writing to file: %v", err)
	}
	_ = f.Close()

	// 2. Truncate existing file.
	f2, err := openOutputFile(target, fileMode)
	if err != nil {
		t.Fatalf("openOutputFile on existing file: %v", err)
	}
	if _, err := f2.WriteString("replaced"); err != nil {
		_ = f2.Close()
		t.Fatalf("writing to truncated file: %v", err)
	}
	_ = f2.Close()

	content, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("reading file: %v", err)
	}
	if string(content) != "replaced" {
		t.Errorf("content = %q, want %q", string(content), "replaced")
	}

	// 3. On Unix, openOutputFile must refuse a symlinked leaf (O_NOFOLLOW).
	if runtime.GOOS != "windows" {
		outside := filepath.Join(dir, "outside.txt")
		if err := os.WriteFile(outside, []byte("sensitive"), 0644); err != nil {
			t.Fatal(err)
		}
		symlinkTarget := filepath.Join(dir, "link.txt")
		if err := os.Symlink(outside, symlinkTarget); err != nil {
			t.Skipf("symlinks not supported: %v", err)
		}

		fSym, err := openOutputFile(symlinkTarget, fileMode)
		if err == nil {
			_ = fSym.Close()
			t.Errorf("expected openOutputFile to fail on symlink leaf with O_NOFOLLOW on Unix, got nil")
		}
	}
}

func TestTransactionalUpdate_FailedCopySurvivesPreviousResource(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	agentsDir := filepath.Join(home, ".agents")
	mkFile(t, agentsDir, "skills/my-skill/SKILL.md", "v1 original content")

	tmpDir := t.TempDir()
	mkFile(t, tmpDir, "my-skill/SKILL.md", "v2 updated content")

	testCopyFileHook = func(src, dst string) error {
		return errors.New("injected copy error")
	}
	t.Cleanup(func() { testCopyFileHook = nil })

	r := Resource{Name: "my-skill", Path: "my-skill"}
	_, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, r)
	if err == nil {
		t.Fatal("expected syncResourceFromDir to fail with copy error, got nil")
	}
	if !strings.Contains(err.Error(), "injected copy error") {
		t.Fatalf("unexpected error message: %v", err)
	}

	// Original resource must remain intact
	content, err := os.ReadFile(filepath.Join(agentsDir, "skills", "my-skill", "SKILL.md"))
	if err != nil {
		t.Fatalf("reading skill after failed copy: %v", err)
	}
	if string(content) != "v1 original content" {
		t.Fatalf("content = %q, want %q", string(content), "v1 original content")
	}

	// Staging and backup paths must not remain
	staging := filepath.Join(agentsDir, "skills", "my-skill.sage-stage")
	if _, err := os.Lstat(staging); !os.IsNotExist(err) {
		t.Fatalf("staging directory %s still exists", staging)
	}
	backup := filepath.Join(agentsDir, "skills", "my-skill.sage-backup")
	if _, err := os.Lstat(backup); !os.IsNotExist(err) {
		t.Fatalf("backup directory %s still exists", backup)
	}
}

func TestTransactionalUpdate_FailedSwapSurvivesPreviousResource(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	agentsDir := filepath.Join(home, ".agents")
	mkFile(t, agentsDir, "skills/my-skill/SKILL.md", "---\nname: my-skill\n---\nv1 original content")

	tmpDir := t.TempDir()
	mkFile(t, tmpDir, "my-skill/SKILL.md", "---\nname: my-skill\n---\nv2 updated content")

	testSwapHook = func(stage, dest string) error {
		return errors.New("injected swap error")
	}
	t.Cleanup(func() { testSwapHook = nil })

	r := Resource{Name: "my-skill", Path: "my-skill"}
	_, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, r)
	if err == nil {
		t.Fatal("expected syncResourceFromDir to fail with swap error, got nil")
	}
	if !strings.Contains(err.Error(), "injected swap error") {
		t.Fatalf("unexpected error message: %v", err)
	}

	// Original resource must remain intact
	content, err := os.ReadFile(filepath.Join(agentsDir, "skills", "my-skill", "SKILL.md"))
	if err != nil {
		t.Fatalf("reading skill after failed swap: %v", err)
	}
	if !strings.Contains(string(content), "v1 original content") {
		t.Fatalf("content = %q, want it to contain %q", string(content), "v1 original content")
	}

	// Staging and backup paths must not remain
	staging := filepath.Join(agentsDir, "skills", "my-skill.sage-stage")
	if _, err := os.Lstat(staging); !os.IsNotExist(err) {
		t.Fatalf("staging directory %s still exists", staging)
	}
	backup := filepath.Join(agentsDir, "skills", "my-skill.sage-backup")
	if _, err := os.Lstat(backup); !os.IsNotExist(err) {
		t.Fatalf("backup directory %s still exists", backup)
	}
}

func TestTransactionalUpdate_RollbackOnManifestSaveFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	agentsDir := filepath.Join(home, ".agents")
	mkFile(t, agentsDir, "skills/my-skill/SKILL.md", "---\nname: my-skill\n---\nv1 original content")

	tmpDir := t.TempDir()
	mkFile(t, tmpDir, "my-skill/SKILL.md", "---\nname: my-skill\n---\nv2 updated content")

	r := Resource{Name: "my-skill", Path: "my-skill"}
	txns, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, r)
	if err != nil {
		t.Fatalf("syncResourceFromDir: %v", err)
	}

	// Simulate manifest save failure -> rollbackAll
	if err := rollbackAll(txns); err != nil {
		t.Fatalf("rollbackAll: %v", err)
	}

	// Original v1 must be restored
	content, err := os.ReadFile(filepath.Join(agentsDir, "skills", "my-skill", "SKILL.md"))
	if err != nil {
		t.Fatalf("reading skill after rollback: %v", err)
	}
	if !strings.Contains(string(content), "v1 original content") {
		t.Fatalf("content = %q, want it to contain %q", string(content), "v1 original content")
	}

	// Backup and staging must be cleaned
	if _, err := os.Lstat(filepath.Join(agentsDir, "skills", "my-skill.sage-backup")); !os.IsNotExist(err) {
		t.Fatal("backup still exists after rollback")
	}
	if _, err := os.Lstat(filepath.Join(agentsDir, "skills", "my-skill.sage-stage")); !os.IsNotExist(err) {
		t.Fatal("stage still exists after rollback")
	}
}

func TestTransactionalUpdate_InterruptedActivationRecoveredOnNextRun(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	agentsDir := filepath.Join(home, ".agents")
	// Simulate an interrupted activation:
	// 1. dest was moved to backup
	// 2. stage was created
	// 3. dest is missing (process died between Rename(dest, backup) and Rename(stage, dest))
	mkFile(t, agentsDir, "skills/my-skill.sage-backup/SKILL.md", "v1 backup content")
	mkFile(t, agentsDir, "skills/my-skill.sage-stage/SKILL.md", "v2 staging content")

	dest := filepath.Join(agentsDir, "skills", "my-skill")
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatal("dest should not exist before recovery")
	}

	// Run recovery (runs on every sage command via rootCmd.PersistentPreRun)
	if err := recoverAbandonedInRoots(agentsDir); err != nil {
		t.Fatalf("recoverAbandonedInRoots: %v", err)
	}

	// dest should now exist with v1 content
	content, err := os.ReadFile(filepath.Join(dest, "SKILL.md"))
	if err != nil {
		t.Fatalf("reading recovered skill: %v", err)
	}
	if string(content) != "v1 backup content" {
		t.Fatalf("content = %q, want %q", string(content), "v1 backup content")
	}

	// Both .sage-backup and .sage-stage must be gone
	if _, err := os.Lstat(dest + ".sage-backup"); !os.IsNotExist(err) {
		t.Fatal("backup still exists after recovery")
	}
	if _, err := os.Lstat(dest + ".sage-stage"); !os.IsNotExist(err) {
		t.Fatal("stage still exists after recovery")
	}
}

func TestTransactionalUpdate_AbandonedBackupAndStagingCleanedOnNextRun(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	agentsDir := filepath.Join(home, ".agents")
	// Simulate process crash after activation but before commit:
	// dest exists with v2, but backup still exists with v1, and staging leftover exists.
	dest := filepath.Join(agentsDir, "skills", "my-skill")
	mkFile(t, agentsDir, "skills/my-skill/SKILL.md", "v2 activated content")
	mkFile(t, agentsDir, "skills/my-skill.sage-backup/SKILL.md", "v1 backup content")
	mkFile(t, agentsDir, "skills/my-skill.sage-stage/SKILL.md", "v2 staging leftover")

	if err := recoverAbandonedInRoots(agentsDir); err != nil {
		t.Fatalf("recoverAbandonedInRoots: %v", err)
	}

	// dest should retain v2
	content, err := os.ReadFile(filepath.Join(dest, "SKILL.md"))
	if err != nil {
		t.Fatalf("reading skill: %v", err)
	}
	if string(content) != "v2 activated content" {
		t.Fatalf("content = %q, want %q", string(content), "v2 activated content")
	}

	// Backup and staging must be cleaned
	if _, err := os.Lstat(dest + ".sage-backup"); !os.IsNotExist(err) {
		t.Fatal("backup still exists after cleanup")
	}
	if _, err := os.Lstat(dest + ".sage-stage"); !os.IsNotExist(err) {
		t.Fatal("stage still exists after cleanup")
	}
}

func TestConflictPolicy_ExistingDirectoryUpdatedTransactionally(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	agentsDir := filepath.Join(home, ".agents")
	mkFile(t, agentsDir, "skills/my-skill/SKILL.md", "---\nname: my-skill\n---\nv1 content")
	mkFile(t, agentsDir, "skills/my-skill/old-file.txt", "obsolete file")

	tmpDir := t.TempDir()
	mkFile(t, tmpDir, "my-skill/SKILL.md", "---\nname: my-skill\n---\nv2 content")
	mkFile(t, tmpDir, "my-skill/new-file.txt", "fresh file")

	r := Resource{Name: "my-skill", Path: "my-skill"}
	txns, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, r)
	if err != nil {
		t.Fatalf("syncResourceFromDir: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	dest := filepath.Join(agentsDir, "skills", "my-skill")
	skillContent, err := os.ReadFile(filepath.Join(dest, "SKILL.md"))
	if err != nil {
		t.Fatalf("reading SKILL.md: %v", err)
	}
	if !strings.Contains(string(skillContent), "v2 content") {
		t.Fatalf("SKILL.md = %q, want it to contain %q", string(skillContent), "v2 content")
	}
	if _, err := os.Lstat(filepath.Join(dest, "new-file.txt")); err != nil {
		t.Fatal("new-file.txt missing after update")
	}
	if _, err := os.Lstat(filepath.Join(dest, "old-file.txt")); !os.IsNotExist(err) {
		t.Fatal("old-file.txt should have been replaced, but still exists")
	}
}

func TestConflictPolicy_TypeMismatchReturnsError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	agentsDir := filepath.Join(home, ".agents")

	// Case 1: Destination exists as file, incoming is directory
	mkFile(t, agentsDir, "skills/conflict-item", "i am a file")
	tmpDir := t.TempDir()
	mkFile(t, tmpDir, "conflict-item/SKILL.md", "i am a directory")

	rDir := Resource{Name: "conflict-item", Path: "conflict-item"}
	_, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, rDir)
	if err == nil {
		t.Fatal("expected error when destination is file and incoming is directory")
	}
	if !strings.Contains(err.Error(), "already exists as a file, but incoming resource is a directory") {
		t.Fatalf("unexpected error message: %v", err)
	}

	// Case 2: Destination exists as directory, incoming is file
	mkFile(t, agentsDir, "memories/conflict-mem/sub.txt", "inside dir")
	mkFile(t, tmpDir, "conflict-mem", "incoming single file")

	rFile := Resource{Name: "conflict-mem", Path: "conflict-mem"}
	_, err = syncResourceFromDir(agentsDir, KindMemory, tmpDir, rFile)
	if err == nil {
		t.Fatal("expected error when destination is directory and incoming is file")
	}
	if !strings.Contains(err.Error(), "already exists as a directory, but incoming resource is a file") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

func TestConflictPolicy_SymlinkRestoredOnRollback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	agentsDir := filepath.Join(home, ".agents")
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.md")
	if err := os.WriteFile(outsideFile, []byte("outside target"), 0644); err != nil {
		t.Fatal(err)
	}

	memoriesDir := filepath.Join(agentsDir, "memories")
	if err := os.MkdirAll(memoriesDir, 0755); err != nil {
		t.Fatal(err)
	}
	destLink := filepath.Join(memoriesDir, "link-mem")
	if err := os.Symlink(outsideFile, destLink); err != nil {
		t.Skipf("symlink creation not supported: %v", err)
	}

	tmpDir := t.TempDir()
	mkFile(t, tmpDir, "link-mem.md", "new memory content")

	testSwapHook = func(stage, dest string) error {
		return errors.New("injected swap error")
	}
	t.Cleanup(func() { testSwapHook = nil })

	r := Resource{Name: "link-mem", Path: "link-mem.md"}
	_, err := syncResourceFromDir(agentsDir, KindMemory, tmpDir, r)
	if err == nil {
		t.Fatal("expected syncResourceFromDir to fail on injected swap error")
	}

	// Symlink must be restored and pointing to outsideFile
	fi, err := os.Lstat(destLink)
	if err != nil {
		t.Fatalf("Lstat destLink after rollback: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("expected destLink to be restored as a symlink")
	}
	target, err := os.Readlink(destLink)
	if err != nil {
		t.Fatal(err)
	}
	if target != outsideFile {
		t.Fatalf("symlink target = %q, want %q", target, outsideFile)
	}
	// Outside file content must be untouched
	outsideContent, err := os.ReadFile(outsideFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(outsideContent) != "outside target" {
		t.Fatalf("outside content changed: %q", string(outsideContent))
	}
}

func TestConflictPolicy_SyncLocalResourceRefusesRealDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	agentsDir := filepath.Join(home, ".agents")
	mkFile(t, agentsDir, "skills/existing-real/SKILL.md", "real dir content")

	srcDir := t.TempDir()
	mkFile(t, srcDir, "existing-real/SKILL.md", "---\nname: existing-real\n---\nlocal source")

	r := Resource{Name: "existing-real", LocalPath: srcDir, Path: "existing-real"}
	_, err := syncLocalResource(agentsDir, KindSkill, r)
	if err == nil {
		t.Fatal("expected syncLocalResource to refuse overwriting real directory")
	}
	if !strings.Contains(err.Error(), "already exists as a real file/directory") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

func TestConflictPolicy_SyncLocalResourceReplacesSymlinkTransactionally(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	agentsDir := filepath.Join(home, ".agents")
	src1 := t.TempDir()
	mkFile(t, src1, "item/SKILL.md", "---\nname: item\n---\nsrc 1")
	src2 := t.TempDir()
	mkFile(t, src2, "item/SKILL.md", "---\nname: item\n---\nsrc 2")

	r1 := Resource{Name: "item", LocalPath: src1, Path: "item"}
	txns1, err := syncLocalResource(agentsDir, KindSkill, r1)
	if err != nil {
		t.Fatalf("first syncLocalResource: %v", err)
	}
	if err := commitAll(txns1); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	destLink := filepath.Join(agentsDir, "skills", "item")
	target1, _ := os.Readlink(destLink)
	if target1 != filepath.Join(src1, "item") {
		t.Fatalf("target = %q, want %q", target1, filepath.Join(src1, "item"))
	}

	// Second link replaces symlink transactionally
	r2 := Resource{Name: "item", LocalPath: src2, Path: "item"}
	txns2, err := syncLocalResource(agentsDir, KindSkill, r2)
	if err != nil {
		t.Fatalf("second syncLocalResource: %v", err)
	}
	backup := destLink + ".sage-backup"
	if _, err := os.Lstat(backup); err != nil {
		t.Fatalf("expected backup symlink to exist before commit: %v", err)
	}
	if err := commitAll(txns2); err != nil {
		t.Fatalf("commitAll: %v", err)
	}
	if _, err := os.Lstat(backup); !os.IsNotExist(err) {
		t.Fatal("backup still exists after commit")
	}

	target2, _ := os.Readlink(destLink)
	if target2 != filepath.Join(src2, "item") {
		t.Fatalf("target = %q, want %q", target2, filepath.Join(src2, "item"))
	}
}

// TestTransactionalUpdate_MultiRootFailureRestoresEarlierRoot covers the
// cross-root atomicity that rollbackAll in syncResourceFromDir exists for: the
// first install root swaps successfully, the second fails, and the first must be
// restored to its previous content.
func TestTransactionalUpdate_MultiRootFailureRestoresEarlierRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	agentsDir := filepath.Join(home, ".agents")
	mkFile(t, agentsDir, "skills/multi-root/SKILL.md", "v1 original")

	// The second install root for skills is ~/.gemini. Make its destination a
	// regular file so the incoming directory is a type mismatch there.
	geminiSkills := filepath.Join(home, ".gemini", "config", "skills")
	if err := os.MkdirAll(geminiSkills, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(geminiSkills, "multi-root"), []byte("i am a file"), 0644); err != nil {
		t.Fatal(err)
	}

	tmpDir := t.TempDir()
	mkFile(t, tmpDir, "multi-root/SKILL.md", "v2 updated")

	r := Resource{Name: "multi-root", Path: "multi-root"}
	if _, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, r); err == nil {
		t.Fatal("expected failure on the second install root")
	}

	content, err := os.ReadFile(filepath.Join(agentsDir, "skills", "multi-root", "SKILL.md"))
	if err != nil {
		t.Fatalf("reading first-root skill after rollback: %v", err)
	}
	if string(content) != "v1 original" {
		t.Fatalf("first root content = %q, want %q", string(content), "v1 original")
	}

	for _, leftover := range []string{
		filepath.Join(agentsDir, "skills", "multi-root.sage-backup"),
		filepath.Join(agentsDir, "skills", "multi-root.sage-stage"),
	} {
		if _, err := os.Lstat(leftover); !os.IsNotExist(err) {
			t.Fatalf("leftover path %s remains after rollback", leftover)
		}
	}
}

// TestCloneRepoLocalPath exercises the actual go-git clone path (depth-1,
// single-branch, optional ref) against a local repository, which the URL and
// argument-parsing tests never reach.
func TestCloneRepoLocalPath(t *testing.T) {
	src := t.TempDir()
	repo, err := git.PlainInit(src, false)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}

	commit := func(content, msg string) plumbing.Hash {
		t.Helper()
		if err := os.WriteFile(filepath.Join(src, "SKILL.md"), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add("SKILL.md"); err != nil {
			t.Fatal(err)
		}
		h, err := wt.Commit(msg, &git.CommitOptions{Author: &object.Signature{
			Name: "tester", Email: "tester@example.com", When: time.Now(),
		}})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}

	hDefault := commit("---\nname: demo-default\n---\n", "default branch content")

	// Default branch.
	dir, err := cloneRepo(src, "")
	if err != nil {
		t.Fatalf("cloneRepo(default): %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	data, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "demo-default") {
		t.Fatalf("default clone content = %q", data)
	}

	// Explicit ref on a separate branch.
	if err := wt.Checkout(&git.CheckoutOptions{
		Branch: plumbing.NewBranchReferenceName("feature"),
		Create: true,
	}); err != nil {
		t.Fatal(err)
	}
	commit("---\nname: demo-feature\n---\n", "feature branch content")

	dirRef, err := cloneRepo(src, "feature")
	if err != nil {
		t.Fatalf("cloneRepo(feature): %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dirRef) })
	dataRef, err := os.ReadFile(filepath.Join(dirRef, "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dataRef), "demo-feature") {
		t.Fatalf("ref clone content = %q", dataRef)
	}

	// Explicit ref on a tag.
	hTag := commit("---\nname: demo-tag\n---\n", "tag content")
	if _, err := repo.CreateTag("v1.0.0", hTag, nil); err != nil {
		t.Fatal(err)
	}
	dirTag, err := cloneRepo(src, "v1.0.0")
	if err != nil {
		t.Fatalf("cloneRepo(tag): %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dirTag) })
	dataTag, err := os.ReadFile(filepath.Join(dirTag, "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dataTag), "demo-tag") {
		t.Fatalf("tag clone content = %q", dataTag)
	}

	// Explicit ref on a full commit SHA.
	dirCommit, err := cloneRepo(src, hDefault.String())
	if err != nil {
		t.Fatalf("cloneRepo(commit SHA): %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dirCommit) })
	dataCommit, err := os.ReadFile(filepath.Join(dirCommit, "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dataCommit), "demo-default") {
		t.Fatalf("commit clone content = %q", dataCommit)
	}
}

// TestCloneRepoSHA256 covers a repository whose object format is SHA-256:
// go-git v5 rejected the 64-character commit IDs GitHub advertises for such
// repositories ("no space after hash"), so both the default-branch clone and
// a pinned 64-character commit must work end to end.
func TestCloneRepoSHA256(t *testing.T) {
	gitBin := requireSystemGit(t)
	src := t.TempDir()
	if out, err := exec.Command(gitBin, "init", "--quiet", "--object-format=sha256", "-b", "main", src).CombinedOutput(); err != nil {
		t.Skipf("system git cannot create a SHA-256 repository: %v\n%s", err, out)
	}
	runGitCmd(t, src, gitBin, "config", "user.name", "tester")
	runGitCmd(t, src, gitBin, "config", "user.email", "tester@example.com")
	if err := os.WriteFile(filepath.Join(src, "SKILL.md"), []byte("---\nname: demo-sha256\n---\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, src, gitBin, "add", "SKILL.md")
	runGitCmd(t, src, gitBin, "commit", "--quiet", "-m", "sha256 content")
	head := strings.TrimSpace(runGitCmd(t, src, gitBin, "rev-parse", "HEAD"))
	if len(head) != 64 {
		t.Fatalf("HEAD = %q, want a 64-character SHA-256 commit ID", head)
	}

	// A file:// URL forces the upload-pack protocol, like a remote clone.
	url := filterBareRepo(t, src)

	dir, err := cloneRepo(url, "")
	if err != nil {
		t.Fatalf("cloneRepo(default): %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	data, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "demo-sha256") {
		t.Fatalf("default clone content = %q", data)
	}

	dirPinned, err := cloneRepo(url, head)
	if err != nil {
		t.Fatalf("cloneRepo(pinned SHA-256 commit): %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dirPinned) })
	dataPinned, err := os.ReadFile(filepath.Join(dirPinned, "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dataPinned), "demo-sha256") {
		t.Fatalf("pinned clone content = %q", dataPinned)
	}
}

// execFixtureRepo commits an executable script and returns the repository path,
// the commit hash, and the hash of the script blob.
func execFixtureRepo(t *testing.T) (dir string, commit, blob plumbing.Hash) {
	t.Helper()
	dir = t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}
	script := filepath.Join(dir, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	blob, err = wt.Add("run.sh")
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	// Record the exec bit in the index rather than in the mode the filesystem
	// reports, which Windows cannot express; update-index --chmod=+x equivalent.
	idx, err := repo.Storer.Index()
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	for i := range idx.Entries {
		if idx.Entries[i].Name == "run.sh" {
			idx.Entries[i].Mode = filemode.Executable
		}
	}
	if err := repo.Storer.SetIndex(idx); err != nil {
		t.Fatalf("SetIndex: %v", err)
	}
	commit, err = wt.Commit("script", &git.CommitOptions{Author: &object.Signature{
		Name: "tester", Email: "tester@example.com", When: time.Now(),
	}})
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	return dir, commit, blob
}

// TestCheckoutPinnedCommitToleratesDirtyWorktree covers the Windows pin
// failure: NTFS stores no exec bit, so go-git reports every 100755 file as
// modified right after the clone and a merge-mode checkout refuses the dirty
// worktree. Dropping the exec bit on Linux reproduces the same status.
func TestCheckoutPinnedCommitToleratesDirtyWorktree(t *testing.T) {
	src, commit, _ := execFixtureRepo(t)

	cloneDir := filepath.Join(t.TempDir(), "clone")
	if _, err := git.PlainClone(cloneDir, &git.CloneOptions{URL: src}); err != nil {
		t.Fatalf("PlainClone: %v", err)
	}
	script := filepath.Join(cloneDir, "run.sh")
	if err := os.Chmod(script, 0o644); err != nil {
		t.Fatalf("Chmod: %v", err)
	}

	repo, err := git.PlainOpen(cloneDir)
	if err != nil {
		t.Fatalf("PlainOpen: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}
	status, err := wt.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.IsClean() {
		t.Fatal("fixture is clean: the missing exec bit did not look like a change")
	}

	if err := checkoutPinnedCommit(cloneDir, commit); err != nil {
		t.Fatalf("checkoutPinnedCommit on a worktree git calls dirty: %v", err)
	}

	data, err := os.ReadFile(script)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "#!/bin/sh\necho hi\n" {
		t.Fatalf("pinned checkout content = %q", data)
	}
	// Windows cannot store an exec bit, so its worktree keeps looking dirty
	// against an index that records one; only check the mode where it exists.
	info, err := os.Stat(script)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("pinned checkout did not restore the recorded exec bit: %v", info.Mode())
	}
}

// TestCloneRepoPinnedObjectErrorsAreNotMasked pins the error mapping: a SHA that
// does not name a commit in the clone reports what actually went wrong, and only
// an unresolvable ref becomes "no branch, tag, or commit named".
func TestCloneRepoPinnedObjectErrorsAreNotMasked(t *testing.T) {
	src, _, blob := execFixtureRepo(t)

	dir, err := cloneRepo(src, blob.String())
	if err == nil {
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		t.Fatal("expected an error pinning a blob hash, got nil")
	}
	if dir != "" {
		t.Fatalf("expected empty dir path on error, got %q", dir)
	}
	if strings.Contains(err.Error(), "no branch, tag, or commit named") {
		t.Fatalf("a real checkout failure was reported as a missing ref: %v", err)
	}
	if !strings.Contains(err.Error(), "unsupported object type") {
		t.Fatalf("expected the underlying go-git error, got: %v", err)
	}

	dir, err = cloneRepo(src, strings.Repeat("a", 40))
	if err == nil {
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		t.Fatal("expected an error pinning an absent commit, got nil")
	}
	if !strings.Contains(err.Error(), "no branch, tag, or commit named") {
		t.Fatalf("a commit the clone does not carry should read as a missing ref, got: %v", err)
	}
}

func TestCloneRepoNonexistentRefFailsBeforeMutation(t *testing.T) {
	src := t.TempDir()
	repo, err := git.PlainInit(src, false)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "SKILL.md"), []byte("content"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Add("SKILL.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Commit("initial", &git.CommitOptions{Author: &object.Signature{
		Name: "tester", Email: "tester@example.com", When: time.Now(),
	}}); err != nil {
		t.Fatal(err)
	}

	dir, err := cloneRepo(src, "nonexistent-branch-or-tag")
	if err == nil {
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		t.Fatal("expected error cloning nonexistent ref, got nil")
	}
	if !strings.Contains(err.Error(), "nonexistent-branch-or-tag") {
		t.Fatalf("expected error to mention ref name, got: %v", err)
	}
	if dir != "" {
		t.Fatalf("expected empty dir path on error, got %q", dir)
	}
}

func TestCloneRepoAmbiguousRefFails(t *testing.T) {
	src := t.TempDir()
	repo, err := git.PlainInit(src, false)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "SKILL.md"), []byte("content"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Add("SKILL.md"); err != nil {
		t.Fatal(err)
	}
	h, err := wt.Commit("initial", &git.CommitOptions{Author: &object.Signature{
		Name: "tester", Email: "tester@example.com", When: time.Now(),
	}})
	if err != nil {
		t.Fatal(err)
	}

	// Create both a branch named "v1" and a tag named "v1".
	if err := wt.Checkout(&git.CheckoutOptions{
		Branch: plumbing.NewBranchReferenceName("v1"),
		Create: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateTag("v1", h, nil); err != nil {
		t.Fatal(err)
	}

	dir, err := cloneRepo(src, "v1")
	if err == nil {
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		t.Fatal("expected error cloning ambiguous ref, got nil")
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected error to mention 'ambiguous', got: %v", err)
	}
}

func TestRejectCredentialBearingURL(t *testing.T) {
	fakeToken := "ghp_fakeTokenSecretValue123456789"
	cases := []struct {
		name string
		url  string
	}{
		{"https with token username", "https://" + fakeToken + "@github.com/owner/repo"},
		{"https with user and token password", "https://x-access-token:" + fakeToken + "@github.com/owner/repo"},
		{"http with credentials", "http://user:" + fakeToken + "@example.com/repo.git"},
		{"ssh with credentials", "ssh://user:" + fakeToken + "@example.com/repo.git"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := cloneRepo(tc.url, "")
			if err == nil {
				t.Fatal("expected cloneRepo to reject credential-bearing URL, got nil")
			}
			if strings.Contains(err.Error(), fakeToken) {
				t.Fatalf("error echoed credentials: %v", err)
			}
			if !strings.Contains(err.Error(), "credentials") {
				t.Fatalf("expected error to mention credentials, got: %v", err)
			}

			// Also test `sage add` through NewRootCmd
			_, _, addErr := runCLI(t, "add", tc.url)
			if addErr == nil {
				t.Fatal("expected add to reject credential-bearing URL, got nil")
			}
			if strings.Contains(addErr.Error(), fakeToken) {
				t.Fatalf("add error echoed credentials: %v", addErr)
			}
		})
	}
}

func TestRedactURL(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"https://token@github.com/owner/repo", "https://github.com/owner/repo"},
		{"https://user:password@github.com/owner/repo", "https://github.com/owner/repo"},
		{"http://user:password@example.com/repo.git", "http://example.com/repo.git"},
		{"ssh://user:pass@host/repo", "ssh://host/repo"},
		{"ssh://git@github.com/owner/repo.git", "ssh://git@github.com/owner/repo.git"},
		{"git@github.com:owner/repo.git", "git@github.com:owner/repo.git"},
		{"https://github.com/owner/repo.git", "https://github.com/owner/repo.git"},
		{"owner/repo", "owner/repo"},
		{"", ""},
		{"git+ssh://git@github.com/owner/repo.git", "git+ssh://git@github.com/owner/repo.git"},
		{"git+ssh://user:pass@host/repo", "git+ssh://host/repo"},
		{"git+ssh://user@host/repo", "git+ssh://user@host/repo"},
		// Malformed sources: one slash (filepath.Clean) or no scheme at all.
		{"https:/user:pw@example.invalid/x", "https:/example.invalid/x"},
		{"https:/token_only@example.invalid/x", "https:/example.invalid/x"},
		{"user:pw@example.invalid/x", "example.invalid/x"},
		{"https:/user:pw@example.invalid/x?token=abc123", "https:/example.invalid/x?token=REDACTED"},
		// Ordinary local paths keep their "@" (and Windows drive prefixes their colon).
		{"/home/me/skills@v1", "/home/me/skills@v1"},
		{"./build@2024/out.md", "./build@2024/out.md"},
		{"~/code/repo@main", "~/code/repo@main"},
		{"C:/Users/me/docs/x@y", "C:/Users/me/docs/x@y"},
	}
	for _, tc := range cases {
		got := redactURL(tc.input)
		if got != tc.want {
			t.Errorf("redactURL(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestRedactCredURLs(t *testing.T) {
	fakeToken := "ghp_FAKE_SECRET_TOKEN_9876543210zyx"
	fakePassword := "fake_secret_password_super_secret"

	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "empty string",
			input: "",
			want:  "",
		},
		{
			name:  "no credentials in string",
			input: "fatal: remote repository not found at https://github.com/owner/repo",
			want:  "fatal: remote repository not found at https://github.com/owner/repo",
		},
		{
			name:  "credentialed HTTPS URL in error message",
			input: fmt.Sprintf("fatal: clone failed for https://user:%s@github.com/owner/repo.git: connection reset by peer", fakeToken),
			want:  "fatal: clone failed for https://github.com/owner/repo.git: connection reset by peer",
		},
		{
			name:  "token-only HTTPS URL in error message",
			input: fmt.Sprintf("unable to access 'https://%s@gitlab.com/group/project.git': HTTP 403", fakeToken),
			want:  "unable to access 'https://gitlab.com/group/project.git': HTTP 403",
		},
		{
			name:  "multiple credentialed URLs embedded in text",
			input: fmt.Sprintf("failed syncing https://u1:%s@host1/repo1 and https://u2:%s@host2/repo2", fakeToken, fakePassword),
			want:  "failed syncing https://host1/repo1 and https://host2/repo2",
		},
		{
			name:  "ssh git user allowance in error message",
			input: "fatal: could not read from remote repository ssh://git@github.com/owner/repo.git: please verify access rights",
			want:  "fatal: could not read from remote repository ssh://git@github.com/owner/repo.git: please verify access rights",
		},
		{
			name:  "git+ssh git user allowance in error message",
			input: "warning: cloning git+ssh://git@github.com/owner/repo.git requires private key authentication",
			want:  "warning: cloning git+ssh://git@github.com/owner/repo.git requires private key authentication",
		},
		{
			name:  "ssh with user and password in regex fallback",
			input: fmt.Sprintf("error: ssh://deployer:%s@internal.git.server:2222/org/repo failed", fakePassword),
			want:  "error: ssh://internal.git.server:2222/org/repo failed",
		},
		{
			name:  "git+ssh with user and password in regex fallback",
			input: fmt.Sprintf("error: git+ssh://builder:%s@internal.git.server/org/repo.git failed", fakePassword),
			want:  "error: git+ssh://internal.git.server/org/repo.git failed",
		},
		{
			name:  "ssh with non-git username in regex fallback",
			input: "error: ssh://customuser@ssh.example.com/repo.git connection refused",
			want:  "error: ssh://customuser@ssh.example.com/repo.git connection refused",
		},
		{
			name:  "collapsed-slash userinfo in a stat error",
			input: fmt.Sprintf("local path \"https://example.invalid/x\": stat /tmp/https:/user:%s@example.invalid/x: no such file or directory", fakePassword),
			want:  "local path \"https://example.invalid/x\": stat /tmp/https:/example.invalid/x: no such file or directory",
		},
		{
			name:  "scheme-less userinfo in a clone error",
			input: fmt.Sprintf("fatal: unable to access user:%s@example.invalid/x", fakePassword),
			want:  "fatal: unable to access example.invalid/x",
		},
		{
			name:  "credential query in a stat path is redacted",
			input: fmt.Sprintf("stat /tmp/https:/example.invalid/x?private_token=%s: no such file or directory", fakeToken),
			want:  "stat /tmp/https:/example.invalid/x?private_token=REDACTED no such file or directory",
		},
		{
			name:  "ordinary local paths keep their at sign",
			input: "warning: skipping /share/code/repo@main/skills/x.md and ./vendor@2.0/out",
			want:  "warning: skipping /share/code/repo@main/skills/x.md and ./vendor@2.0/out",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := redactCredURLs(tc.input)
			if got != tc.want {
				t.Errorf("redactCredURLs(%q) = %q, want %q", tc.input, got, tc.want)
			}
			if fakeToken != "" && strings.Contains(got, fakeToken) {
				t.Errorf("redactCredURLs leaked fakeToken: %q", got)
			}
			if fakePassword != "" && strings.Contains(got, fakePassword) {
				t.Errorf("redactCredURLs leaked fakePassword: %q", got)
			}
		})
	}
}

func TestRedactError(t *testing.T) {
	t.Run("nil error returns nil", func(t *testing.T) {
		if got := redactError(nil); got != nil {
			t.Fatalf("redactError(nil) = %v, want nil", got)
		}
	})

	t.Run("plain error message preserved", func(t *testing.T) {
		err := errors.New("repository not found: network unreachable")
		got := redactError(err)
		if got == nil || got.Error() != "repository not found: network unreachable" {
			t.Fatalf("redactError(%v) = %v, want original message", err, got)
		}
	})

	t.Run("credentialed URL embedded inside error message preserves context", func(t *testing.T) {
		fakeToken := "ghp_FAKE_SECRET_TOKEN_EMBEDDED_456789"
		err := fmt.Errorf("remote clone failure: fatal: unable to access 'https://oauth2:%s@github.com/org/repo.git/': 403 Forbidden", fakeToken)

		got := redactError(err)
		if got == nil {
			t.Fatal("redactError returned nil for non-nil error")
		}
		if strings.Contains(got.Error(), fakeToken) {
			t.Fatalf("redactError leaked secret token: %v", got)
		}
		if strings.Contains(got.Error(), "oauth2:") {
			t.Fatalf("redactError leaked userinfo prefix: %v", got)
		}
		want := "remote clone failure: fatal: unable to access 'https://github.com/org/repo.git/': 403 Forbidden"
		if got.Error() != want {
			t.Errorf("redactError() =\n  %q\nwant:\n  %q", got.Error(), want)
		}
	})

	t.Run("ssh git account preserved in error message", func(t *testing.T) {
		err := fmt.Errorf("git checkout failed: fatal: 'ssh://git@github.com/org/repo.git' does not appear to be a git repository")
		got := redactError(err)
		if got == nil {
			t.Fatal("redactError returned nil")
		}
		want := "git checkout failed: fatal: 'ssh://git@github.com/org/repo.git' does not appear to be a git repository"
		if got.Error() != want {
			t.Errorf("redactError() = %q, want %q", got.Error(), want)
		}
	})

	t.Run("ssh with password in error message redacted", func(t *testing.T) {
		fakePass := "fakeSecretPass777"
		err := fmt.Errorf("ssh dial failed: ssh://deployer:%s@cluster.local/repo.git: connection refused", fakePass)
		got := redactError(err)
		if got == nil {
			t.Fatal("redactError returned nil")
		}
		if strings.Contains(got.Error(), fakePass) {
			t.Fatalf("redactError leaked ssh password: %v", got)
		}
		want := "ssh dial failed: ssh://cluster.local/repo.git: connection refused"
		if got.Error() != want {
			t.Errorf("redactError() = %q, want %q", got.Error(), want)
		}
	})

	t.Run("multiline formatted error preserves structure and redacts secret", func(t *testing.T) {
		fakeSecret := "ghp_FAKE_MULTILINE_SECRET_abc123xyz"
		err := fmt.Errorf("sync failed:\n  endpoint: https://api-key:%s@services.internal/repo\n  code: 502 Bad Gateway", fakeSecret)
		got := redactError(err)
		if got == nil {
			t.Fatal("redactError returned nil")
		}
		if strings.Contains(got.Error(), fakeSecret) {
			t.Fatalf("redactError leaked secret: %v", got)
		}
		want := "sync failed:\n  endpoint: https://services.internal/repo\n  code: 502 Bad Gateway"
		if got.Error() != want {
			t.Errorf("redactError() =\n%q\nwant:\n%q", got.Error(), want)
		}
	})
}

func TestFormatCloneError(t *testing.T) {
	fakeToken := "ghp_FAKE_CLONE_TOKEN_12345"

	t.Run("github auth error yields the authentication guidance", func(t *testing.T) {
		// A plain github URL (credential-bearing URLs are rejected before clone).
		repo := "https://github.com/private/repo"
		err := fmt.Errorf("authentication required: repository not found")
		formatted := formatCloneError(repo, err)

		got := formatted.Error()
		if !strings.Contains(got, "authentication required") {
			t.Errorf("expected the authentication message, got: %v", formatted)
		}
		for _, want := range []string{"gh auth login", "GITHUB_TOKEN", "GH_TOKEN"} {
			if !strings.Contains(got, want) {
				t.Errorf("auth guidance missing %q in: %v", want, formatted)
			}
		}
	})

	t.Run("redacts credentials from repo and error in generic error", func(t *testing.T) {
		repo := fmt.Sprintf("https://x-access-token:%s@example.com/repo.git", fakeToken)
		err := fmt.Errorf("fatal: could not read from https://user:%s@example.com/repo.git: connection reset", fakeToken)
		formatted := formatCloneError(repo, err)
		if strings.Contains(formatted.Error(), fakeToken) {
			t.Fatalf("formatCloneError leaked token: %v", formatted)
		}
		want := "cloning https://example.com/repo.git: fatal: could not read from https://example.com/repo.git: connection reset"
		if formatted.Error() != want {
			t.Errorf("formatCloneError() = %q, want %q", formatted.Error(), want)
		}
	})
}

func TestListRedactsCredentials(t *testing.T) {
	dir := setupTestAgentsDir(t)

	fakeToken := "ghp_superSecretToken9876543210"
	manifestContent := fmt.Sprintf(`schema_version: 1
skills:
  - name: my-skill
    repo: https://%s@github.com/owner/repo
    path: .
`, fakeToken)

	if err := os.WriteFile(filepath.Join(dir, "sage.yaml"), []byte(manifestContent), 0644); err != nil {
		t.Fatal(err)
	}

	output, _, err := runCLI(t, "list")
	if err != nil {
		t.Fatalf("list failed: %v", err)
	}

	if strings.Contains(output, fakeToken) {
		t.Fatalf("list output contains secret token: %q", output)
	}
	if !strings.Contains(output, "https://github.com/owner/repo") {
		t.Fatalf("list output should contain redacted URL, got: %q", output)
	}
}

func TestSyncResourcePreservesExecutableBit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable bits are not supported on Windows")
	}

	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	agentsDir := filepath.Join(home, ".agents")
	tmpDir := t.TempDir()

	skillDir := filepath.Join(tmpDir, "exec-skill")
	if err := os.MkdirAll(skillDir, dirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: exec-skill\n---\n\nexecutable skill test\n"), fileMode); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(skillDir, "run.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho hello\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scriptPath, 0o755); err != nil {
		t.Fatal(err)
	}

	r := Resource{Name: "exec-skill", Path: "exec-skill"}
	txns, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, r)
	if err != nil {
		t.Fatalf("syncResourceFromDir: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	installedScript := filepath.Join(agentsDir, "skills", "exec-skill", "run.sh")
	info, err := os.Stat(installedScript)
	if err != nil {
		t.Fatalf("stat installed script: %v", err)
	}
	if info.Mode().Perm()&0111 == 0 {
		t.Fatalf("expected executable bit to be preserved, got mode %o", info.Mode().Perm())
	}
}

func TestSyncResourceRejectsRemoteSymlinks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	agentsDir := filepath.Join(home, ".agents")
	tmpDir := t.TempDir()

	// Case 1: Symlink inside a directory resource (e.g. KindSkill)
	skillDir := filepath.Join(tmpDir, "symlink-skill")
	if err := os.MkdirAll(skillDir, dirMode); err != nil {
		t.Fatal(err)
	}
	skillFile := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillFile, []byte("symlink skill test"), fileMode); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(skillDir, "link.txt")
	if err := os.Symlink(skillFile, symlinkPath); err != nil {
		t.Skipf("symlink creation not supported on this platform: %v", err)
	}

	rSkill := Resource{Name: "symlink-skill", Path: "symlink-skill"}
	_, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, rSkill)
	if err == nil {
		t.Fatal("expected syncResourceFromDir to fail when remote skill contains a symlink, got nil")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Errorf("expected error to mention 'symlink', got: %v", err)
	}
	if !strings.Contains(err.Error(), "link.txt") {
		t.Errorf("expected error to mention path 'link.txt', got: %v", err)
	}

	// Case 2: Symlink as a single-file resource (e.g. KindMemory)
	memDir := filepath.Join(tmpDir, "memories")
	if err := os.MkdirAll(memDir, dirMode); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(memDir, "real.md")
	if err := os.WriteFile(targetFile, []byte("real content"), fileMode); err != nil {
		t.Fatal(err)
	}
	symlinkMem := filepath.Join(memDir, "linked.md")
	if err := os.Symlink(targetFile, symlinkMem); err != nil {
		t.Skipf("symlink creation not supported on this platform: %v", err)
	}

	rMem := Resource{Name: "linked", Path: "memories/linked.md"}
	_, err = syncResourceFromDir(agentsDir, KindMemory, tmpDir, rMem)
	if err == nil {
		t.Fatal("expected syncResourceFromDir to fail when remote memory is a symlink, got nil")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Errorf("expected error to mention 'symlink', got: %v", err)
	}
	if !strings.Contains(err.Error(), "linked.md") {
		t.Errorf("expected error to mention path 'linked.md', got: %v", err)
	}
}

// maxDarwinSocketPath is macOS's sun_path capacity in bytes, including the
// terminator. Binding fails with EINVAL when the path is longer.
const maxDarwinSocketPath = 103

func TestSpecialFileRejected_Socket(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	agentsDir := filepath.Join(home, ".agents")

	// A unix socket path is capped at 104 bytes on macOS (sun_path, including
	// the terminator), and t.TempDir() spends most of that budget on the test
	// name: the resulting path is longer than the cap, so binding failed with
	// EINVAL and this case never ran on macOS. A short directory keeps the
	// socket inside the limit, so the refusal stays tested on every platform
	// that has unix sockets.
	tmpDir, err := os.MkdirTemp("", "sage-sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	skillDir := filepath.Join(tmpDir, "socket-skill")
	if err := os.MkdirAll(skillDir, dirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("socket skill test"), fileMode); err != nil {
		t.Fatal(err)
	}

	sockPath := filepath.Join(skillDir, "test.sock")
	// macOS caps sun_path at 104 bytes including the terminator; elsewhere the
	// cap is larger. Report the reason here rather than letting net.Listen
	// return an unexplained EINVAL if this path ever grows past the cap again.
	if runtime.GOOS == "darwin" && len(sockPath) > maxDarwinSocketPath {
		t.Fatalf("socket path is %d bytes; macOS sun_path holds at most %d: %s", len(sockPath), maxDarwinSocketPath, sockPath)
	}
	l, err := net.Listen("unix", sockPath)
	if err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("special files (unix sockets) not supported on this platform: %v", err)
		}
		t.Fatalf("creating test unix socket: %v", err)
	}
	defer func() { _ = l.Close() }()

	// 1. Socket inside directory resource.
	r := Resource{Name: "socket-skill", Path: "socket-skill"}
	_, syncErr := syncResourceFromDir(agentsDir, KindSkill, tmpDir, r)
	if syncErr == nil {
		t.Fatal("expected syncResourceFromDir to fail on socket in skill, got nil")
	}
	if !strings.Contains(syncErr.Error(), "unsupported special file") && !strings.Contains(syncErr.Error(), "socket") {
		t.Errorf("expected error to mention 'unsupported special file' or 'socket', got: %v", syncErr)
	}
	if !strings.Contains(syncErr.Error(), "test.sock") {
		t.Errorf("expected error to mention path 'test.sock', got: %v", syncErr)
	}

	// 2. Socket as a single-file resource.
	rFile := Resource{Name: "sock-file", Path: "socket-skill/test.sock"}
	_, syncErr = syncResourceFromDir(agentsDir, KindCommand, tmpDir, rFile)
	if syncErr == nil {
		t.Fatal("expected syncResourceFromDir to fail on socket as single-file resource, got nil")
	}
	if !strings.Contains(syncErr.Error(), "unsupported special file") && !strings.Contains(syncErr.Error(), "socket") {
		t.Errorf("expected error to mention 'unsupported special file' or 'socket', got: %v", syncErr)
	}
	if !strings.Contains(syncErr.Error(), "test.sock") {
		t.Errorf("expected error to mention path 'test.sock', got: %v", syncErr)
	}
}

// TestHasCredentialsRejectsCredentialQueryParameters covers a credential that
// arrives as a query parameter instead of as userinfo. Hosts such as GitLab
// accept one there, so it must be refused on input and redacted when a URL is
// rendered, exactly like a credential in the userinfo position.
func TestHasCredentialsRejectsCredentialQueryParameters(t *testing.T) {
	rejected := []string{
		"https://github.com/owner/repo?private_token=SECRET",
		"https://github.com/owner/repo?access_token=SECRET&ref=main",
		"https://gitlab.example.com/group/repo.git?private_token=SECRET",
		"https://github.com/owner/repo?a=1;api_key=SECRET",
		"https://github.com/owner/repo?client_secret=SECRET#frag",
		"ssh://host/repo?token=SECRET",
	}
	for _, raw := range rejected {
		if !hasCredentials(raw) {
			t.Errorf("hasCredentials(%q) = false, want true", raw)
		}
	}

	allowed := []string{
		"https://github.com/owner/repo",
		"https://github.com/owner/repo?ref=main",
		"https://github.com/owner/repo?depth=1&filter=blob:none",
		"https://github.com/owner/repo?token=",
		"https://github.com/owner/repo?monkey=banana",
	}
	for _, raw := range allowed {
		if hasCredentials(raw) {
			t.Errorf("hasCredentials(%q) = true, want false", raw)
		}
	}
}

// TestRedactURLRedactsCredentialQueryParameters asserts the value is hidden while
// the rest of the URL survives, so a reader can still tell what was requested.
func TestRedactURLRedactsCredentialQueryParameters(t *testing.T) {
	cases := []struct{ input, want string }{
		{
			"https://github.com/owner/repo?private_token=SECRET",
			"https://github.com/owner/repo?private_token=REDACTED",
		},
		{
			"https://github.com/owner/repo?ref=main&private_token=SECRET",
			"https://github.com/owner/repo?ref=main&private_token=REDACTED",
		},
		{
			"https://user:password@github.com/owner/repo?access_token=SECRET",
			"https://github.com/owner/repo?access_token=REDACTED",
		},
		{
			"https://github.com/owner/repo?depth=1",
			"https://github.com/owner/repo?depth=1",
		},
	}
	for _, tc := range cases {
		if got := redactURL(tc.input); got != tc.want {
			t.Errorf("redactURL(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

// TestHasCredentialsIgnoresNonSecretAtSigns guards against refusing legitimate
// URLs that merely contain '@' outside the userinfo position.
func TestHasCredentialsIgnoresNonSecretAtSigns(t *testing.T) {
	allowed := []string{
		"https://github.com/owner/repo@2",
		"https://git@github.com/owner/repo",
		"https://github.com/owner/repo",
		"git@github.com:owner/repo.git",
		"ssh://deploy@git.example.com/team/repo",
		"ssh://alice@github.com/owner/repo.git",
	}
	for _, raw := range allowed {
		if hasCredentials(raw) {
			t.Errorf("hasCredentials(%q) = true, want false", raw)
		}
	}

	rejected := []string{
		"https://user:token@github.com/owner/repo",
		"https://ghp_secret@github.com/owner/repo",
		"https://user@github.com/owner/repo",
	}
	for _, raw := range rejected {
		if !hasCredentials(raw) {
			t.Errorf("hasCredentials(%q) = false, want true", raw)
		}
	}
}

// TestIsCommitSHAAcceptsSHA1AndSHA256 pins the hash lengths go-git v6
// supports: 40 hex for SHA-1 repositories, 64 for SHA-256 ones.
func TestIsCommitSHAAcceptsSHA1AndSHA256(t *testing.T) {
	if !isCommitSHA(strings.Repeat("a", 40)) {
		t.Errorf("isCommitSHA(40 hex) = false, want true")
	}
	if !isCommitSHA(strings.Repeat("a", 64)) {
		t.Errorf("isCommitSHA(64 hex) = false, want true")
	}
	if isCommitSHA(strings.Repeat("a", 63)) {
		t.Errorf("isCommitSHA(63 hex) = true, want false")
	}
}

// TestCloneRepoRefFailureSurfacesRealError ensures a transport/auth failure is
// not disguised as a missing ref.
func TestCloneRepoRefFailureSurfacesRealError(t *testing.T) {
	_, err := cloneRepo(filepath.Join(t.TempDir(), "does-not-exist"), "somename")
	if err == nil {
		t.Fatal("expected cloneRepo to fail for a nonexistent source")
	}
	if strings.Contains(err.Error(), "no branch, tag, or commit named") {
		t.Fatalf("a clone failure was reported as a missing ref: %v", err)
	}
	if !strings.Contains(err.Error(), "cloning") {
		t.Fatalf("expected a cloning error, got: %v", err)
	}
}
