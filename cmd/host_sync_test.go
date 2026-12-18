package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestPortableLocalPathAndResolveLocalPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	codeRoot := filepath.Join(home, "code")
	skillRepo := filepath.Join(codeRoot, "go-skills")
	mkFile(t, skillRepo, "go/SKILL.md", "---\nname: go\ndescription: Go skill\n---\nbody\n")

	envCodeRoot := filepath.Join(t.TempDir(), "custom-code")
	envSkillRepo := filepath.Join(envCodeRoot, "env-skills")
	mkFile(t, envSkillRepo, "cobra/SKILL.md", "---\nname: cobra\ndescription: Cobra skill\n---\nbody\n")

	t.Run("portableLocalPath normalizes configured and default code roots", func(t *testing.T) {
		t.Setenv("SAGE_CODE_DIR", envCodeRoot)
		t.Setenv("SAGE_CODE_ROOTS", `D:/Work/code,/srv/work/code`)
		cases := []struct {
			name string
			in   string
			want string
		}{
			{name: "configured windows drive code root", in: `D:\Work\code\go-skills`, want: "~/code/go-skills"},
			{name: "configured windows forward slash", in: "D:/Work/code/go-skills/sub", want: "~/code/go-skills/sub"},
			{name: "configured linux code root", in: "/srv/work/code/go-skills", want: "~/code/go-skills"},
			{name: "already portable", in: "~/code/go-skills", want: "~/code/go-skills"},
			{name: "current home code root", in: skillRepo, want: "~/code/go-skills"},
			{name: "SAGE_CODE_DIR root", in: envSkillRepo, want: "~/code/env-skills"},
			{name: "outside code roots unchanged", in: "/tmp/other-dir/skill", want: "/tmp/other-dir/skill"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := portableLocalPath(tc.in); got != tc.want {
					t.Errorf("portableLocalPath(%q) = %q, want %q", tc.in, got, tc.want)
				}
			})
		}
	})

	t.Run("resolveLocalPath resolves cross-host prefixes to existing candidate root", func(t *testing.T) {
		t.Setenv("SAGE_CODE_DIR", "")
		t.Setenv("SAGE_CODE_ROOTS", `D:/Work/code,/srv/work/code`)
		cases := []struct {
			name string
			raw  string
			want string
		}{
			{name: "portable tilde path", raw: "~/code/go-skills", want: skillRepo},
			{name: "configured windows drive path on any host", raw: `D:\Work\code\go-skills`, want: skillRepo},
			{name: "configured linux path on any host", raw: "/srv/work/code/go-skills", want: skillRepo},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, err := resolveLocalPath(tc.raw)
				if err != nil {
					t.Fatalf("resolveLocalPath(%q) unexpected error: %v", tc.raw, err)
				}
				if !samePath(got, tc.want) {
					t.Errorf("resolveLocalPath(%q) = %q, want %q", tc.raw, got, tc.want)
				}
			})
		}
	})

	t.Run("resolveLocalPath prefers SAGE_CODE_DIR when set", func(t *testing.T) {
		t.Setenv("SAGE_CODE_DIR", envCodeRoot)
		t.Setenv("SAGE_CODE_ROOTS", `D:/Work/code,/srv/work/code`)
		for _, raw := range []string{
			"~/code/env-skills",
			"$SAGE_CODE_DIR/env-skills",
			"${SAGE_CODE_DIR}/env-skills",
			`D:\Work\code\env-skills`,
			"/srv/work/code/env-skills",
		} {
			got, err := resolveLocalPath(raw)
			if err != nil {
				t.Fatalf("resolveLocalPath(%q) error: %v", raw, err)
			}
			if !samePath(got, envSkillRepo) {
				t.Errorf("resolveLocalPath(%q) = %q, want %q", raw, got, envSkillRepo)
			}
		}
	})

	t.Run("sameResource treats cross-host local_path spellings as identical", func(t *testing.T) {
		t.Setenv("SAGE_CODE_ROOTS", `D:/Work/code,/srv/work/code`)
		a := Resource{Name: "go", LocalPath: `D:\Work\code\go-skills`, Path: "go"}
		b := Resource{Name: "go", LocalPath: "~/code/go-skills", Path: "go"}
		c := Resource{Name: "go", LocalPath: "/srv/work/code/go-skills", Path: "go"}
		if !sameResource(a, b) || !sameResource(b, c) {
			t.Errorf("expected sameResource to match portable equivalents: a=%+v b=%+v c=%+v", a, b, c)
		}
	})

	t.Run("sage add stores portable ~/code/<rel> in sage.yaml", func(t *testing.T) {
		t.Setenv("SAGE_CODE_DIR", "")
		agents := setupTestAgentsDir(t)
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)

		if _, _, runErr := runCLI(t, "--agents-dir", agents, "add", skillRepo); runErr != nil {
			t.Fatalf("add failed: %v", runErr)
		}

		cfg, err := LoadConfig(agents)
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if len(cfg.Skills) != 1 {
			t.Fatalf("len(cfg.Skills) = %d, want 1", len(cfg.Skills))
		}
		if cfg.Skills[0].LocalPath != "~/code/go-skills" {
			t.Errorf("saved LocalPath = %q, want %q", cfg.Skills[0].LocalPath, "~/code/go-skills")
		}
	})
}

func TestInvertedSymlinkRepairAndHostHarnessSync(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SAGE_HOSTNAME", "workstation")
	t.Setenv("SAGE_CODE_ROOTS", `D:/Work/code`)

	agentsDir := filepath.Join(home, ".agents")

	// Create local skill in ~/code/test-skills
	skillRepo := filepath.Join(home, "code", "test-skills")
	mkFile(t, skillRepo, "alpha/SKILL.md", "---\nname: alpha\ndescription: alpha skill\n---\nalpha body\n")

	// Set up ~/.omp/agent/skills with an existing file that must NOT be deleted when
	// repairing inverted symlinks on ~/.agents/skills and ~/.gemini/config/skills.
	ompAgentDir := filepath.Join(home, ".omp", "agent")
	ompSkillsDir := filepath.Join(ompAgentDir, "skills")
	mkFile(t, ompSkillsDir, "preserved-skill/SKILL.md", "---\nname: preserved-skill\ndescription: preserved\n---\npreserved\n")

	if err := os.MkdirAll(agentsDir, 0755); err != nil {
		t.Fatal(err)
	}
	geminiConfigDir := filepath.Join(home, ".gemini", "config")
	if err := os.MkdirAll(geminiConfigDir, 0755); err != nil {
		t.Fatal(err)
	}
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0755); err != nil {
		t.Fatal(err)
	}
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0755); err != nil {
		t.Fatal(err)
	}
	copilotDir := filepath.Join(home, ".copilot")
	if err := os.MkdirAll(copilotDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Create inverted symlinks: ~/.agents/skills -> ~/.omp/agent/skills and ~/.gemini/config/skills -> ~/.omp/agent/skills
	agentsSkills := filepath.Join(agentsDir, "skills")
	geminiSkills := filepath.Join(geminiConfigDir, "skills")
	if err := createLink(ompSkillsDir, agentsSkills); err != nil {
		t.Skipf("symlinks/junctions not supported: %v", err)
	}
	if err := createLink(ompSkillsDir, geminiSkills); err != nil {
		t.Skipf("symlinks/junctions not supported: %v", err)
	}

	// Populate ~/.agents with AGENTS.md, omp configs/agents, claude agents, and mcp/workstation.json
	wantInstructions := "# Global Instructions\nBe concise.\n"
	mkFile(t, agentsDir, "AGENTS.md", wantInstructions)
	mkFile(t, agentsDir, "omp/agents/pm.md", "# PM Agent\n")
	mkFile(t, agentsDir, "omp/config.yml", "theme: dark\n")
	mkFile(t, agentsDir, "omp/models.yml", "providers:\n  proxy:\n    apiKey: \"${PROXY_API_KEY}\"\n")
	mkFile(t, agentsDir, "claude/agents/reviewer.md", "# Reviewer Agent\n")
	mkFile(t, agentsDir, "mcp/workstation.json", `{"mcpServers":{"codegraph":{"command":"/usr/bin/codegraph","args":["serve","--mcp"]}}}`)

	// Pre-populate ~/.omp/agent/models.yml with a concrete secret to verify preservation
	mkFile(t, ompAgentDir, "models.yml", "providers:\n  proxy:\n    apiKey: \"sk_existing_secret_key_999\"\n")

	// Save manifest with a cross-host Windows LocalPath (`D:\Work\code\test-skills`)
	cfg := &Config{
		SchemaVersion: CurrentSchemaVersion,
		Skills: []Resource{
			{Name: "alpha", LocalPath: `D:\Work\code\test-skills`, Path: "alpha"},
		},
	}
	if err := cfg.Save(agentsDir); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PROXY_API_KEY", "")
	if _, _, syncErr := runCLI(t, "sync"); syncErr != nil {
		t.Fatalf("sync failed: %v", syncErr)
	}

	// 1. Verify ~/.agents/skills and ~/.gemini/config/skills are now real directories
	for _, dir := range []string{agentsSkills, geminiSkills} {
		fi, err := os.Lstat(dir)
		if err != nil {
			t.Fatalf("Lstat(%s): %v", dir, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			t.Errorf("expected %s to be repaired into a real directory, got mode %v", dir, fi.Mode())
		}
	}

	// Verify preserved-skill was not destroyed during symlink removal and was migrated
	if _, err := os.Stat(filepath.Join(agentsSkills, "preserved-skill", "SKILL.md")); err != nil {
		t.Errorf("expected preserved-skill to survive in %s: %v", agentsSkills, err)
	}

	// Verify ~/.omp/agent/skills now links to ~/.agents/skills
	ompSkillsFi, err := os.Lstat(ompSkillsDir)
	if err != nil {
		t.Fatalf("Lstat(%s): %v", ompSkillsDir, err)
	}
	if ompSkillsFi.Mode()&os.ModeSymlink == 0 && ompSkillsFi.IsDir() {
		t.Errorf("expected %s to be a symlink/junction to %s", ompSkillsDir, agentsSkills)
	}
	if _, err := os.Stat(filepath.Join(ompSkillsDir, "alpha", "SKILL.md")); err != nil {
		t.Errorf("expected skill alpha to be reachable via ~/.omp/agent/skills: %v", err)
	}

	// 2. Verify AGENTS.md propagated to RULES.md, GEMINI.md, CLAUDE.md, Codex's AGENTS.md, and Copilot's instructions
	for _, dst := range []string{
		filepath.Join(ompAgentDir, "RULES.md"),
		filepath.Join(home, ".gemini", "GEMINI.md"),
		filepath.Join(claudeDir, "CLAUDE.md"),
		filepath.Join(codexDir, "AGENTS.md"),
		filepath.Join(copilotDir, "copilot-instructions.md"),
	} {
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatalf("reading synced %s: %v", dst, err)
		}
		if string(got) != wantInstructions {
			t.Errorf("%s = %q, want %q", dst, string(got), wantInstructions)
		}
	}

	// 3. Verify OMP agents, config.yml, and models.yml secret preservation
	if got, err := os.ReadFile(filepath.Join(ompAgentDir, "agents", "pm.md")); err != nil || string(got) != "# PM Agent\n" {
		t.Errorf("omp/agents/pm.md = %q (err=%v)", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(ompAgentDir, "config.yml")); err != nil || string(got) != "theme: dark\n" {
		t.Errorf("omp/config.yml = %q (err=%v)", string(got), err)
	}
	modelsGot, err := os.ReadFile(filepath.Join(ompAgentDir, "models.yml"))
	if err != nil {
		t.Fatalf("reading models.yml: %v", err)
	}
	if !strings.Contains(string(modelsGot), "sk_existing_secret_key_999") {
		t.Errorf("models.yml did not preserve existing key:\n%s", string(modelsGot))
	}
	if strings.Contains(string(modelsGot), "${PROXY_API_KEY}") {
		t.Errorf("models.yml still contains placeholder:\n%s", string(modelsGot))
	}

	// Verify PROXY_API_KEY env var substitution as well
	t.Setenv("PROXY_API_KEY", "sk_env_override_key_777")
	if err := syncOMPModelsYML(agentsDir, filepath.Join(agentsDir, "omp", "models.yml"), filepath.Join(ompAgentDir, "models.yml")); err != nil {
		t.Fatalf("syncOMPModelsYML with env: %v", err)
	}
	modelsEnvGot, err := os.ReadFile(filepath.Join(ompAgentDir, "models.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(modelsEnvGot), "sk_env_override_key_777") {
		t.Errorf("models.yml did not apply PROXY_API_KEY env var:\n%s", string(modelsEnvGot))
	}

	// Verify multi-provider preservation: sibling providers sharing an apiKey field
	// each retain their own previous secret when env vars are unset.
	multiDir := t.TempDir()
	multiSrc := filepath.Join(multiDir, "src.yml")
	multiDst := filepath.Join(multiDir, "dst.yml")
	if err := os.WriteFile(multiSrc, []byte("providers:\n  alpha:\n    apiKey: \"${ALPHA_KEY}\"\n  beta:\n    apiKey: \"${BETA_KEY}\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(multiDst, []byte("providers:\n  alpha:\n    apiKey: \"sk_alpha_111\"\n  beta:\n    apiKey: \"sk_beta_222\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALPHA_KEY", "")
	t.Setenv("BETA_KEY", "")
	if err := syncOMPModelsYML(multiDir, multiSrc, multiDst); err != nil {
		t.Fatalf("syncOMPModelsYML multi-provider: %v", err)
	}
	multiGot, err := os.ReadFile(multiDst)
	if err != nil {
		t.Fatal(err)
	}
	wantMulti := "providers:\n  alpha:\n    apiKey: \"sk_alpha_111\"\n  beta:\n    apiKey: \"sk_beta_222\"\n"
	if string(multiGot) != wantMulti {
		t.Errorf("multi-provider models.yml mismatch:\ngot:\n%s\nwant:\n%s", string(multiGot), wantMulti)
	}

	// 4. Verify Claude agents synced
	if got, err := os.ReadFile(filepath.Join(claudeDir, "agents", "reviewer.md")); err != nil || string(got) != "# Reviewer Agent\n" {
		t.Errorf("claude/agents/reviewer.md = %q (err=%v)", string(got), err)
	}

	// 5. Verify Host MCP Config synced to ~/.gemini/config/mcp_config.json and ~/.omp/agent/mcp.json
	for _, mcpDst := range []string{
		filepath.Join(geminiConfigDir, "mcp_config.json"),
		filepath.Join(ompAgentDir, "mcp.json"),
	} {
		raw, err := os.ReadFile(mcpDst)
		if err != nil {
			t.Fatalf("reading %s: %v", mcpDst, err)
		}
		var parsed map[string]any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("unmarshaling %s: %v", mcpDst, err)
		}
		servers, ok := parsed["mcpServers"].(map[string]any)
		if !ok || servers["codegraph"] == nil {
			t.Errorf("%s missing mcpServers.codegraph: %+v", mcpDst, parsed)
		}
	}
}

func TestSyncHostCommandsMirrorsAndPrunes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	agentsDir := filepath.Join(home, ".agents")
	ompAgentDir := filepath.Join(home, ".omp", "agent")
	claudeDir := filepath.Join(home, ".claude")
	codexDir := filepath.Join(home, ".codex")
	for _, dir := range []string{agentsDir, ompAgentDir, claudeDir, codexDir} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}

	mkFile(t, agentsDir, "commands/sage-profile.md", "---\ndescription: switch profile\n---\nrun sage profile use $ARGUMENTS\n")
	mkFile(t, agentsDir, "commands/second.md", "---\ndescription: second\n---\nbody\n")

	if err := syncHostCommands(agentsDir, home, ompAgentDir); err != nil {
		t.Fatalf("syncHostCommands: %v", err)
	}

	wantDirs := []string{
		filepath.Join(ompAgentDir, "commands"),
		filepath.Join(claudeDir, "commands"),
		filepath.Join(codexDir, "commands"),
	}
	for _, dir := range wantDirs {
		for _, name := range []string{"sage-profile.md", "second.md"} {
			got, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("%s/%s not mirrored: %v", dir, name, err)
			}
			if !strings.Contains(string(got), "description:") {
				t.Errorf("%s/%s content not copied verbatim: %q", dir, name, got)
			}
		}
		if _, err := os.Stat(filepath.Join(dir, commandMirrorManifest)); err != nil {
			t.Errorf("%s missing manifest: %v", dir, err)
		}
	}

	// A command deleted upstream is pruned from the harness mirrors.
	if err := os.Remove(filepath.Join(agentsDir, "commands", "second.md")); err != nil {
		t.Fatal(err)
	}
	if err := syncHostCommands(agentsDir, home, ompAgentDir); err != nil {
		t.Fatalf("second syncHostCommands: %v", err)
	}
	for _, dir := range wantDirs {
		if _, err := os.Stat(filepath.Join(dir, "second.md")); !os.IsNotExist(err) {
			t.Errorf("%s/second.md should be pruned, stat err = %v", dir, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "sage-profile.md")); err != nil {
			t.Errorf("%s/sage-profile.md should survive: %v", dir, err)
		}
	}

	// A hand-authored command of the same name is never overwritten.
	handAuthored := filepath.Join(claudeDir, "commands", "second.md")
	if err := os.MkdirAll(filepath.Dir(handAuthored), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(handAuthored, []byte("mine\n"), 0644); err != nil {
		t.Fatal(err)
	}
	mkFile(t, agentsDir, "commands/second.md", "---\ndescription: second\n---\nbody\n")
	err := syncHostCommands(agentsDir, home, ompAgentDir)
	if err == nil {
		t.Fatalf("expected a refusal to overwrite %s", handAuthored)
	}
	if !strings.Contains(err.Error(), "not created by sage") {
		t.Errorf("unexpected error: %v", err)
	}
	if got, _ := os.ReadFile(handAuthored); string(got) != "mine\n" {
		t.Errorf("hand-authored command was modified: %q", got)
	}

	// No source directory is a no-op, not an error.
	if err := os.RemoveAll(filepath.Join(agentsDir, "commands")); err != nil {
		t.Fatal(err)
	}
	if err := syncHostCommands(agentsDir, home, ompAgentDir); err != nil {
		t.Fatalf("syncHostCommands with no source dir: %v", err)
	}
}

func assertNoFileflowStaging(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".fileflow-") {
			t.Errorf("staging file left behind in %s: %s", dir, e.Name())
		}
	}
}

func TestWriteFileAtomic(t *testing.T) {
	t.Run("creates missing parents and defaults zero perm to fileMode", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "nested", "dir")
		dst := filepath.Join(dir, "config.yml")

		if err := writeFileAtomic(dst, []byte("hello\n"), 0); err != nil {
			t.Fatalf("writeFileAtomic: %v", err)
		}
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if string(got) != "hello\n" {
			t.Errorf("content = %q, want %q", got, "hello\n")
		}
		if runtime.GOOS != "windows" {
			info, err := os.Lstat(dst)
			if err != nil {
				t.Fatalf("Lstat: %v", err)
			}
			if info.Mode().Perm() != fileMode {
				t.Errorf("perm = %o, want %o", info.Mode().Perm(), fileMode)
			}
		}
		assertNoFileflowStaging(t, dir)
	})

	t.Run("applies explicit perm on new file", func(t *testing.T) {
		dir := t.TempDir()
		dst := filepath.Join(dir, "post-checkout")

		if err := writeFileAtomic(dst, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatalf("writeFileAtomic: %v", err)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Lstat(dst)
			if err != nil {
				t.Fatalf("Lstat: %v", err)
			}
			if info.Mode().Perm() != 0o755 {
				t.Errorf("perm = %o, want 0755", info.Mode().Perm())
			}
		}
		assertNoFileflowStaging(t, dir)
	})

	t.Run("preserves existing regular file permissions instead of widening", func(t *testing.T) {
		dir := t.TempDir()
		dst := filepath.Join(dir, "models.yml")

		if err := os.WriteFile(dst, []byte("old-secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dst, 0o600); err != nil {
			t.Fatal(err)
		}

		if err := writeFileAtomic(dst, []byte("new-secret\n"), fileMode); err != nil {
			t.Fatalf("writeFileAtomic: %v", err)
		}
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if string(got) != "new-secret\n" {
			t.Errorf("content = %q, want %q", got, "new-secret\n")
		}
		if runtime.GOOS != "windows" {
			info, err := os.Lstat(dst)
			if err != nil {
				t.Fatalf("Lstat: %v", err)
			}
			if !info.Mode().IsRegular() {
				t.Fatalf("mode = %v, want regular file", info.Mode())
			}
			if info.Mode().Perm() != 0o600 {
				t.Errorf("perm = %o, want preserved 0600", info.Mode().Perm())
			}
		}
		assertNoFileflowStaging(t, dir)
	})

	t.Run("replaces symlink without modifying target or inheriting symlink mode", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target.txt")
		dst := filepath.Join(dir, "link.txt")

		if err := os.WriteFile(target, []byte("target-data\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, dst); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		if err := writeFileAtomic(dst, []byte("replaced\n"), 0o640); err != nil {
			t.Fatalf("writeFileAtomic over symlink: %v", err)
		}

		info, err := os.Lstat(dst)
		if err != nil {
			t.Fatalf("Lstat(dst): %v", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			t.Fatalf("dst mode = %v, want regular file (symlink replaced)", info.Mode())
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o640 {
			t.Errorf("dst perm = %o, want caller perm 0640", info.Mode().Perm())
		}
		gotDst, err := os.ReadFile(dst)
		if err != nil {
			t.Fatalf("ReadFile(dst): %v", err)
		}
		if string(gotDst) != "replaced\n" {
			t.Errorf("dst content = %q, want %q", gotDst, "replaced\n")
		}

		gotTarget, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("ReadFile(target): %v", err)
		}
		if string(gotTarget) != "target-data\n" {
			t.Errorf("target was modified: got %q, want %q", gotTarget, "target-data\n")
		}
		if runtime.GOOS != "windows" {
			tInfo, err := os.Lstat(target)
			if err != nil {
				t.Fatalf("Lstat(target): %v", err)
			}
			if tInfo.Mode().Perm() != 0o600 {
				t.Errorf("target perm = %o, want untouched 0600", tInfo.Mode().Perm())
			}
		}
		assertNoFileflowStaging(t, dir)
	})

	t.Run("replaces dangling symlink without creating target", func(t *testing.T) {
		dir := t.TempDir()
		missingTarget := filepath.Join(dir, "does-not-exist.txt")
		dst := filepath.Join(dir, "dangling.txt")

		if err := os.Symlink(missingTarget, dst); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		if err := writeFileAtomic(dst, []byte("materialized\n"), 0); err != nil {
			t.Fatalf("writeFileAtomic over dangling symlink: %v", err)
		}
		info, err := os.Lstat(dst)
		if err != nil {
			t.Fatalf("Lstat(dst): %v", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			t.Fatalf("dst mode = %v, want regular file", info.Mode())
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != fileMode {
			t.Errorf("dst perm = %o, want %o", info.Mode().Perm(), fileMode)
		}
		if got, err := os.ReadFile(dst); err != nil || string(got) != "materialized\n" {
			t.Errorf("dst content = %q (err=%v), want %q", got, err, "materialized\n")
		}
		if _, err := os.Lstat(missingTarget); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("missingTarget stat err = %v, want fs.ErrNotExist", err)
		}
		assertNoFileflowStaging(t, dir)
	})

	t.Run("replaces symlink to directory without touching directory", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows MoveFileEx rejects replacing a directory symlink with a file")
		}
		dir := t.TempDir()
		targetDir := filepath.Join(dir, "target-dir")
		mkFile(t, targetDir, "keep.txt", "keep\n")
		dst := filepath.Join(dir, "dir-link")

		if err := os.Symlink(targetDir, dst); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		if err := writeFileAtomic(dst, []byte("regular\n"), fileMode); err != nil {
			t.Fatalf("writeFileAtomic over dir symlink: %v", err)
		}
		info, err := os.Lstat(dst)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			t.Fatalf("dst Lstat = (%v, %v), want regular file", info, err)
		}
		if got, err := os.ReadFile(filepath.Join(targetDir, "keep.txt")); err != nil || string(got) != "keep\n" {
			t.Errorf("targetDir/keep.txt = %q (err=%v), want %q", got, err, "keep\n")
		}
		assertNoFileflowStaging(t, dir)
	})

	t.Run("failed replace in read-only directory leaves existing file and symlink untouched", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("directory read-only permission enforcement requires non-root Unix")
		}
		dir := t.TempDir()
		regDst := filepath.Join(dir, "existing.txt")
		target := filepath.Join(dir, "target.txt")
		linkDst := filepath.Join(dir, "link.txt")

		if err := os.WriteFile(regDst, []byte("original\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("target\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, linkDst); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

		if err := writeFileAtomic(regDst, []byte("new\n"), fileMode); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("writeFileAtomic(regDst) err = %v, want fs.ErrPermission", err)
		}
		if err := writeFileAtomic(linkDst, []byte("new\n"), fileMode); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("writeFileAtomic(linkDst) err = %v, want fs.ErrPermission", err)
		}

		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(regDst); err != nil || string(got) != "original\n" {
			t.Errorf("regDst = %q (err=%v), want %q", got, err, "original\n")
		}
		if info, err := os.Lstat(linkDst); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("linkDst Lstat = (%v, %v), want intact symlink after failed replace", info, err)
		}
		assertNoFileflowStaging(t, dir)
	})
}

func TestWriteFileAtomicConcurrent(t *testing.T) {
	t.Run("readers never see missing or partial content during symlink and file replacement", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows open-file sharing can reject concurrent replacement while a reader holds a handle")
		}
		dir := t.TempDir()
		target := filepath.Join(dir, "target.md")
		dst := filepath.Join(dir, "RULES.md")

		payloadA := bytes.Repeat([]byte("A"), 32*1024)
		payloadB := bytes.Repeat([]byte("B"), 32*1024)

		if err := os.WriteFile(target, payloadA, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, dst); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		stop := make(chan struct{})
		readerErr := make(chan error, 1)
		go func() {
			// The first replacement swaps a symlink for a regular file. Rename
			// makes that directory-entry swap atomic, but a reader whose open
			// resolves the old symlink while the entry changes vnode type can
			// fail with EINVAL on macOS/APFS (open(2) reports "invalid
			// argument", not ENOENT): the kernel does not promise that a
			// lookup racing a type change succeeds. Retry those briefly — a
			// missing file or torn content still fails the test, and so does a
			// persistent EINVAL. See TestWriteFileAtomic for
			// the single-threaded guarantee the code does make.
			const maxInvalid = 100
			invalid := 0
			for {
				data, err := os.ReadFile(dst)
				if err != nil {
					// EINVAL is the sentinel: syscall.Errno(EINVAL) does not
					// map to fs.ErrInvalid, so the latter never matched.
					if errors.Is(err, syscall.EINVAL) && invalid < maxInvalid {
						invalid++
						time.Sleep(time.Millisecond)
						continue
					}
					readerErr <- fmt.Errorf("reader observed error: %w", err)
					return
				}
				if !bytes.Equal(data, payloadA) && !bytes.Equal(data, payloadB) {
					readerErr <- fmt.Errorf("reader observed torn content of len %d", len(data))
					return
				}
				select {
				case <-stop:
					readerErr <- nil
					return
				default:
				}
			}
		}()
		defer func() {
			close(stop)
			if err := <-readerErr; err != nil {
				t.Error(err)
			}
		}()

		for i := range 24 {
			data := payloadB
			if i%2 == 1 {
				data = payloadA
			}
			// First write replaces the symlink with mode 0o600; subsequent writes
			// pass wider fileMode and must keep the preserved 0o600 mode.
			perm := fileMode
			if i == 0 {
				perm = 0o600
			}
			if err := writeFileAtomic(dst, data, perm); err != nil {
				t.Fatalf("iteration %d: %v", i, err)
			}
		}

		info, err := os.Lstat(dst)
		if err != nil {
			t.Fatalf("Lstat(dst): %v", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			t.Fatalf("dst mode = %v, want regular file", info.Mode())
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("dst perm = %o, want preserved 0600", info.Mode().Perm())
		}
		gotTarget, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("ReadFile(target): %v", err)
		}
		if !bytes.Equal(gotTarget, payloadA) {
			t.Errorf("symlink target was modified during concurrent replacement")
		}
		assertNoFileflowStaging(t, dir)
	})

	t.Run("concurrent writers preserve mode and publish whole payloads", func(t *testing.T) {
		dir := t.TempDir()
		dst := filepath.Join(dir, "mcp.json")
		if err := os.WriteFile(dst, []byte("init"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dst, 0o600); err != nil {
			t.Fatal(err)
		}

		payloads := make([][]byte, 6)
		for i := range payloads {
			payloads[i] = bytes.Repeat([]byte{byte('a' + i)}, 4096)
		}

		var wg sync.WaitGroup
		errs := make(chan error, len(payloads))
		for _, payload := range payloads {
			wg.Go(func() {
				for range 12 {
					if err := writeFileAtomic(dst, payload, fileMode); err != nil {
						errs <- err
						return
					}
				}
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}

		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		matched := false
		for _, payload := range payloads {
			if bytes.Equal(got, payload) {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("final content (%d bytes) matched none of the written payloads", len(got))
		}
		if runtime.GOOS != "windows" {
			info, err := os.Lstat(dst)
			if err != nil {
				t.Fatalf("Lstat: %v", err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Errorf("perm = %o, want preserved 0600", info.Mode().Perm())
			}
		}
		assertNoFileflowStaging(t, dir)
	})
}

func TestSyncHostCommandsRefusesSymlinkedDestinationWithMatchingBytes(t *testing.T) {
	home := t.TempDir()
	agentsDir := filepath.Join(home, ".agents")
	claudeCmds := filepath.Join(home, ".claude", "commands")
	if err := os.MkdirAll(claudeCmds, 0o755); err != nil {
		t.Fatal(err)
	}
	mkFile(t, agentsDir, "commands/deploy.md", "# Deploy\n")
	dotfiles := filepath.Join(home, "dotfiles", "deploy.md")
	if err := os.MkdirAll(filepath.Dir(dotfiles), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dotfiles, []byte("# Deploy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(claudeCmds, "deploy.md")
	if err := os.Symlink(dotfiles, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	err := syncHostCommands(agentsDir, home, filepath.Join(home, ".omp", "agent"))
	if err == nil {
		t.Fatalf("expected syncHostCommands to refuse a symlinked command destination")
	}
	if !strings.Contains(err.Error(), "not created by sage") {
		t.Fatalf("unexpected error: %v", err)
	}
	fi, lerr := os.Lstat(link)
	if lerr != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected the user symlink to survive, lstat err=%v", lerr)
	}
}
