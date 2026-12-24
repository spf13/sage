package cmd

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDetectKindsSinglePassParity(t *testing.T) {
	root := t.TempDir()
	mkFile(t, root, "skills/alpha/SKILL.md", "---\nname: alpha\ndescription: a\n---\n")
	mkFile(t, root, "skills/beta/skill.md", "---\nname: beta\ndescription: b\n---\n")
	mkFile(t, root, "agents/reviewer/agent.md", "# Reviewer\n")
	mkFile(t, root, "tasks/daily/task.md", "# Daily\n")
	mkFile(t, root, "memories/notes.md", "# Notes\n")
	mkFile(t, root, "commands/deploy.md", "# Deploy\n")
	// Pruned directories must never be discovered.
	mkFile(t, root, "templates/scaffold/SKILL.md", "---\nname: scaffold\n---\n")
	mkFile(t, root, "testdata/fixture/SKILL.md", "---\nname: fixture\n---\n")
	mkFile(t, root, "vendor/dep/SKILL.md", "---\nname: dep\n---\n")
	mkFile(t, root, "node_modules/pkg/SKILL.md", "---\nname: pkg\n---\n")

	// Escaping symlink in commands/ must be skipped just like findCommands.
	outside := filepath.Join(t.TempDir(), "escape.md")
	if err := os.WriteFile(outside, []byte("# outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(outside, filepath.Join(root, "commands", "escape.md"))

	got, err := detectKinds(root)
	if err != nil {
		t.Fatalf("detectKinds: %v", err)
	}

	checks := []struct {
		kind ResourceKind
		fn   func(string) ([]string, error)
	}{
		{KindSkill, findSkills},
		{KindAgent, findAgents},
		{KindTask, findTasks},
		{KindMemory, findMemories},
		{KindCommand, findCommands},
	}
	for _, c := range checks {
		want, err := c.fn(root)
		if err != nil {
			t.Fatalf("finder %s: %v", c.kind, err)
		}
		gotSlice := slices.Clone(got[c.kind])
		slices.Sort(gotSlice)
		slices.Sort(want)
		if !slices.Equal(gotSlice, want) {
			t.Errorf("kind %s mismatch: got %v, want %v", c.kind, gotSlice, want)
		}
	}
}

func TestSyncMultiRepoGroupedClonesOncePerRepoRef(t *testing.T) {
	agents := setupTestAgentsDir(t)

	repoA := t.TempDir()
	mkFile(t, repoA, "skills/s1/SKILL.md", "---\nname: s1\ndescription: s1\n---\n")
	mkFile(t, repoA, "skills/s2/SKILL.md", "---\nname: s2\ndescription: s2\n---\n")

	repoB := t.TempDir()
	mkFile(t, repoB, "agents/a1/agent.md", "# a1\n")
	mkFile(t, repoB, "tasks/t1/task.md", "# t1\n")

	cfg := &Config{
		SchemaVersion: CurrentSchemaVersion,
		Skills: []Resource{
			{Name: "s1", Repo: "https://example.com/repo-a", Path: "skills/s1", Ref: "v1"},
			{Name: "s2", Repo: "https://example.com/repo-a", Path: "skills/s2", Ref: "v1"},
		},
		Agents: []Resource{
			{Name: "a1", Repo: "https://example.com/repo-b", Path: "agents/a1", Ref: "main"},
		},
		Tasks: []Resource{
			{Name: "t1", Repo: "https://example.com/repo-b", Path: "tasks/t1", Ref: "main"},
		},
	}
	if err := cfg.Save(agents); err != nil {
		t.Fatal(err)
	}

	cloneCounts := make(map[string]int)
	prevClone := testSyncClone
	testSyncClone = func(_ context.Context, repo, ref string) (string, error) {
		cloneCounts[repo+"@"+ref]++
		dst := t.TempDir()
		src := repoA
		if repo == "https://example.com/repo-b" {
			src = repoB
		}
		if err := copyDir(src, dst); err != nil {
			return "", err
		}
		return dst, nil
	}
	t.Cleanup(func() { testSyncClone = prevClone })

	if _, _, runErr := runCLI(t, "sync"); runErr != nil {
		t.Fatalf("sync failed: %v", runErr)
	}

	if cloneCounts["https://example.com/repo-a@v1"] != 1 {
		t.Errorf("repo-a clone count = %d, want 1", cloneCounts["https://example.com/repo-a@v1"])
	}
	if cloneCounts["https://example.com/repo-b@main"] != 1 {
		t.Errorf("repo-b clone count = %d, want 1", cloneCounts["https://example.com/repo-b@main"])
	}
	for _, rel := range []string{
		"skills/s1/SKILL.md",
		"skills/s2/SKILL.md",
		"agents/a1/agent.md",
		"tasks/t1/task.md",
	} {
		if _, err := os.Stat(filepath.Join(agents, rel)); err != nil {
			t.Errorf("expected synced %s: %v", rel, err)
		}
	}
}

func TestSyncLocalRescanDiscoversAllKindsInBatch(t *testing.T) {
	agents := setupTestAgentsDir(t)

	srcDir := t.TempDir()
	mkFile(t, srcDir, "skills/initial/SKILL.md", "---\nname: initial\ndescription: initial\n---\n")

	cfg := &Config{
		SchemaVersion: CurrentSchemaVersion,
		Skills: []Resource{
			{Name: "initial", LocalPath: srcDir, Path: "skills/initial"},
		},
	}
	if err := cfg.Save(agents); err != nil {
		t.Fatal(err)
	}

	// Add new resources of every kind after initial registration.
	mkFile(t, srcDir, "skills/added-skill/SKILL.md", "---\nname: added-skill\ndescription: added\n---\n")
	mkFile(t, srcDir, "agents/added-agent/agent.md", "# Agent\n")
	mkFile(t, srcDir, "tasks/added-task/task.md", "# Task\n")
	mkFile(t, srcDir, "memories/added-mem.md", "# Memory\n")
	mkFile(t, srcDir, "commands/added-cmd.md", "# Command\n")

	if _, _, runErr := runCLI(t, "sync"); runErr != nil {
		t.Fatalf("sync rescan failed: %v", runErr)
	}

	reloaded, err := LoadConfig(agents)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(reloaded.Skills) != 2 || len(reloaded.Agents) != 1 || len(reloaded.Tasks) != 1 || len(reloaded.Memories) != 1 || len(reloaded.Commands) != 1 {
		t.Errorf("unexpected counts after rescan: skills=%d agents=%d tasks=%d memories=%d commands=%d",
			len(reloaded.Skills), len(reloaded.Agents), len(reloaded.Tasks), len(reloaded.Memories), len(reloaded.Commands))
	}
}

func TestGlobalProfileSyncCatalogSeedingAndActivePruning(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	globalAgents := filepath.Join(home, ".agents")
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "config"), 0o755); err != nil {
		t.Fatal(err)
	}

	srcDir := t.TempDir()
	mkFile(t, srcDir, "skills/core-skill/SKILL.md", "---\nname: core-skill\ndescription: core\n---\n")
	mkFile(t, srcDir, "skills/extra-skill/SKILL.md", "---\nname: extra-skill\ndescription: extra\n---\n")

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
	if err := cfg.Save(globalAgents); err != nil {
		t.Fatal(err)
	}

	if _, _, runErr := runCLI(t, "sync"); runErr != nil {
		t.Fatalf("global profile sync failed: %v", runErr)
	}

	// Both skills must exist in catalog/.
	for _, name := range []string{"core-skill", "extra-skill"} {
		if _, err := os.Stat(filepath.Join(globalAgents, "catalog", "skills", name, "SKILL.md")); err != nil {
			t.Errorf("expected %s in catalog: %v", name, err)
		}
	}
	// Only core-skill should be active in ~/.agents/skills, ~/.gemini/config/skills, and ~/.claude/skills.
	for _, root := range []string{
		filepath.Join(globalAgents, "skills"),
		filepath.Join(home, ".gemini", "config", "skills"),
		filepath.Join(home, ".claude", "skills"),
	} {
		if _, err := os.Stat(filepath.Join(root, "core-skill", "SKILL.md")); err != nil {
			t.Errorf("expected core-skill active in %s: %v", root, err)
		}
		if _, err := os.Lstat(filepath.Join(root, "extra-skill")); !os.IsNotExist(err) {
			t.Errorf("expected extra-skill pruned from %s, err=%v", root, err)
		}
	}
}

func TestSyncLocalProfileSyncDoesNotTouchGlobalHarness(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}

	project := t.TempDir()
	agents := filepath.Join(project, ".agents")
	if err := os.MkdirAll(agents, 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(project, "src")
	mkFile(t, src, "SKILL.md", "---\nname: local-skill\ndescription: d\n---\nbody\n")

	cfg := &Config{
		SchemaVersion:  CurrentSchemaVersion,
		ActiveProfiles: []string{"core"},
		Profiles:       map[string]ProfileSpec{"core": {Description: "Core"}},
		Skills: []Resource{
			{Name: "local-skill", LocalPath: src, Path: ".", Profiles: []string{"core"}},
		},
	}
	if err := cfg.Save(agents); err != nil {
		t.Fatal(err)
	}

	if _, stderr, err := runCLI(t, "--agents-dir", agents, "sync"); err != nil {
		t.Fatalf("local profile sync failed: %v\n%s", err, stderr)
	}
	// Profile reconciliation for a project-local .agents must not mirror into
	// the user's global harness directories.
	if _, err := os.Lstat(filepath.Join(home, ".claude", "skills")); !os.IsNotExist(err) {
		t.Fatalf("project-local sync wrote %s, err=%v", filepath.Join(home, ".claude", "skills"), err)
	}
}

func TestColorEnabledTTYAndEnvMatrix(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("SAGE_COLOR", "")

	noTTY := func() bool { return false }
	yesTTY := func() bool { return true }

	// Non-TTY stdout disables color by default (cli-style #32/#39).
	if colorEnabledFor(false, noTTY) {
		t.Error("expected colorEnabledFor=false when stream is not a TTY")
	}

	// TTY stdout enables color.
	if !colorEnabledFor(false, yesTTY) {
		t.Error("expected colorEnabledFor=true when stream is a TTY")
	}

	// --no-color disables even on TTY.
	if colorEnabledFor(true, yesTTY) {
		t.Error("expected colorEnabledFor=false when --no-color is set")
	}

	// NO_COLOR disables even on TTY.
	t.Setenv("NO_COLOR", "1")
	if colorEnabledFor(false, yesTTY) {
		t.Error("expected colorEnabledFor=false when NO_COLOR=1")
	}
	t.Setenv("NO_COLOR", "")

	// TERM=dumb disables even on TTY.
	t.Setenv("TERM", "dumb")
	if colorEnabledFor(false, yesTTY) {
		t.Error("expected colorEnabledFor=false when TERM=dumb")
	}
	t.Setenv("TERM", "xterm-256color")

	// SAGE_COLOR=always forces color even when piped.
	t.Setenv("SAGE_COLOR", "always")
	if !colorEnabledFor(false, noTTY) {
		t.Error("expected colorEnabledFor=true when SAGE_COLOR=always")
	}
}

func TestInstallLocalBatchPreservesPreviouslyTrackedOnMidBatchFailure(t *testing.T) {
	agents := setupTestAgentsDir(t)

	srcDir := t.TempDir()
	// Both skills sanitize to "a-b", so the second fails on the shared tracker
	// after the first succeeds.
	mkFile(t, srcDir, "first/SKILL.md", "---\nname: \"a:b\"\ndescription: first\n---\n")
	mkFile(t, srcDir, "second/SKILL.md", "---\nname: \"a?b\"\ndescription: second\n---\n")

	existing := Resource{Name: "second", LocalPath: srcDir, Path: "second"}
	cfg := &Config{
		SchemaVersion: CurrentSchemaVersion,
		Skills:        []Resource{existing},
	}
	if err := cfg.Save(agents); err != nil {
		t.Fatal(err)
	}

	batch := []batchItem{
		{Kind: KindSkill, Resource: Resource{Name: "first", LocalPath: srcDir, Path: "first"}},
		{Kind: KindSkill, Resource: existing},
	}
	tracker := newSkillManifestCollisionTracker()
	root := &rootOptions{agentsDir: agents, quiet: true}
	runErr := installLocalBatch(t.Context(), root, cfg, batch, tracker)
	if runErr == nil {
		t.Fatal("expected mid-batch collision error on second skill")
	}

	reloaded, err := LoadConfig(agents)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if _, ok := findConfigResource(reloaded, KindSkill, "second"); !ok {
		t.Fatalf("previously tracked resource \"second\" was dropped from sage.yaml after mid-batch failure")
	}
	if _, ok := findConfigResource(reloaded, KindSkill, "first"); !ok {
		t.Fatalf("earlier succeeded resource \"first\" was not flushed to sage.yaml")
	}
}

func TestInstallLocalBatchLastSyncedAtNoOpAndUpdate(t *testing.T) {
	agents := setupTestAgentsDir(t)
	srcDir := t.TempDir()
	mkFile(t, srcDir, "alpha/SKILL.md", "---\nname: alpha\ndescription: alpha\n---\n")
	mkFile(t, srcDir, "beta/SKILL.md", "---\nname: beta\ndescription: beta\n---\n")

	const initialSync = "2020-01-02T03:04:05Z"
	stored := Resource{Name: "alpha", LocalPath: srcDir, Path: "alpha", Profiles: []string{"core"}}
	cfg := &Config{
		SchemaVersion: CurrentSchemaVersion,
		LastSyncedAt:  initialSync,
		Skills:        []Resource{stored},
	}
	if err := cfg.Save(agents); err != nil {
		t.Fatal(err)
	}

	root := &rootOptions{agentsDir: agents, quiet: true}
	// Re-adding alpha with empty Profiles must inherit stored Profiles and NOT bump last_synced_at.
	noopBatch := []batchItem{{Kind: KindSkill, Resource: Resource{Name: "alpha", LocalPath: srcDir, Path: "alpha"}}}
	if err := installLocalBatch(t.Context(), root, cfg, noopBatch, newSkillManifestCollisionTracker()); err != nil {
		t.Fatalf("no-op batch failed: %v", err)
	}
	afterNoOp, err := LoadConfig(agents)
	if err != nil {
		t.Fatalf("LoadConfig after no-op: %v", err)
	}
	if afterNoOp.LastSyncedAt != initialSync {
		t.Fatalf("no-op re-add bumped LastSyncedAt: got %q, want %q", afterNoOp.LastSyncedAt, initialSync)
	}

	// Adding a new resource must bump LastSyncedAt to a non-empty RFC3339 timestamp.
	addBatch := []batchItem{{Kind: KindSkill, Resource: Resource{Name: "beta", LocalPath: srcDir, Path: "beta"}}}
	if err := installLocalBatch(t.Context(), root, cfg, addBatch, newSkillManifestCollisionTracker()); err != nil {
		t.Fatalf("add batch failed: %v", err)
	}
	afterAdd, err := LoadConfig(agents)
	if err != nil {
		t.Fatalf("LoadConfig after add: %v", err)
	}
	if afterAdd.LastSyncedAt == initialSync || afterAdd.LastSyncedAt == "" {
		t.Fatalf("add batch did not bump LastSyncedAt: got %q", afterAdd.LastSyncedAt)
	}
	if _, err := time.Parse(time.RFC3339, afterAdd.LastSyncedAt); err != nil {
		t.Fatalf("LastSyncedAt %q is not RFC3339: %v", afterAdd.LastSyncedAt, err)
	}
}

// TestSyncRemoteTimeoutSkipsStalledSource pins the per-source budget: a fetch
// that never answers is cut off, reported, and skipped, and the sources that
// come after it still sync in the same run.
func TestSyncRemoteTimeoutSkipsStalledSource(t *testing.T) {
	agents := setupTestAgentsDir(t)

	fast := t.TempDir()
	mkFile(t, fast, "skills/s3/SKILL.md", "---\nname: s3\ndescription: s3\n---\n")
	mkFile(t, fast, "skills/s4/SKILL.md", "---\nname: s4\ndescription: s4\n---\n")

	cfg := &Config{
		SchemaVersion: CurrentSchemaVersion,
		Skills: []Resource{
			{Name: "s1", Repo: "https://example.com/stalled", Path: "skills/s1"},
			{Name: "s2", Repo: "https://example.com/stalled", Path: "skills/s2"},
			{Name: "s3", Repo: "https://example.com/fast", Path: "skills/s3"},
			{Name: "s4", Repo: "https://example.com/fast", Path: "skills/s4"},
		},
	}
	if err := cfg.Save(agents); err != nil {
		t.Fatal(err)
	}

	prevClone := testSyncClone
	testSyncClone = func(ctx context.Context, repo, ref string) (string, error) {
		if repo == "https://example.com/stalled" {
			<-ctx.Done()
			return "", ctx.Err()
		}
		dst := t.TempDir()
		if err := copyDir(fast, dst); err != nil {
			return "", err
		}
		return dst, nil
	}
	t.Cleanup(func() { testSyncClone = prevClone })

	start := time.Now()
	stdout, stderr, runErr := runCLI(t, "sync", "--remote-timeout", "250ms")
	elapsed := time.Since(start)

	if runErr == nil {
		t.Fatal("sync succeeded despite a stalled source, want the fetch failure reported")
	}
	if !strings.Contains(runErr.Error(), "2 resource(s) failed to sync") {
		t.Errorf("error = %v, want both stalled resources counted", runErr)
	}
	out := stdout + stderr
	if !strings.Contains(out, "--remote-timeout") {
		t.Errorf("stalled source skip not reported in output:\n%s", out)
	}
	for _, rel := range []string{"skills/s3/SKILL.md", "skills/s4/SKILL.md"} {
		if _, err := os.Stat(filepath.Join(agents, rel)); err != nil {
			t.Errorf("later source did not sync %s: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(agents, "skills/s1/SKILL.md")); err == nil {
		t.Error("stalled source installed s1, want it skipped")
	}
	// The cut-off must come from the budget, not from a wait that never ends.
	if elapsed > 30*time.Second {
		t.Errorf("sync took %s, want the 250ms budget to cut the stalled source", elapsed)
	}
}

// TestSyncRejectsNonPositiveRemoteTimeout pins the budget's validation: an
// unusable value is a usage error naming where it came from, never a silent
// fall back to the default that would let a slow source hold the run again.
func TestSyncRejectsNonPositiveRemoteTimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		env  string
		want string
	}{
		{name: "flag zero", args: []string{"sync", "--remote-timeout=0s"}, want: "--remote-timeout must be a positive duration"},
		{name: "flag negative", args: []string{"sync", "--remote-timeout=-5s"}, want: "--remote-timeout must be a positive duration"},
		{name: "env zero", args: []string{"sync"}, env: "0", want: "SAGE_REMOTE_TIMEOUT must be a positive duration"},
		{name: "env unparsable", args: []string{"sync"}, env: "soon", want: "SAGE_REMOTE_TIMEOUT must be a positive duration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env != "" {
				t.Setenv("SAGE_REMOTE_TIMEOUT", tc.env)
			}
			_, _, err := runCLI(t, tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to name %q", err, tc.want)
			}
			if got := ClassifyError(t.Context(), err); got.ExitCode != ExitUsage {
				t.Errorf("exit code = %d (%s), want %d", got.ExitCode, got.Code, ExitUsage)
			}
		})
	}

	// A usable value, from either source, still runs the sync.
	t.Run("positive flag accepted", func(t *testing.T) {
		agents := setupTestAgentsDir(t)
		src := t.TempDir()
		mkFile(t, src, "skills/local-one/SKILL.md", "---\nname: local-one\ndescription: l\n---\n")
		cfg := &Config{SchemaVersion: CurrentSchemaVersion, Skills: []Resource{
			{Name: "local-one", LocalPath: src, Path: "skills/local-one"},
		}}
		if err := cfg.Save(agents); err != nil {
			t.Fatal(err)
		}
		if _, stderr, err := runCLI(t, "sync", "--remote-timeout=90s"); err != nil {
			t.Fatalf("sync with a positive --remote-timeout failed: %v\n%s", err, stderr)
		}
	})
}
