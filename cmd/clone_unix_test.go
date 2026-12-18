//go:build unix

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-git/go-git/v6/plumbing"
)

func TestSpecialFileRejected_FIFO(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	agentsDir := filepath.Join(home, ".agents")
	tmpDir := t.TempDir()

	skillDir := filepath.Join(tmpDir, "fifo-skill")
	if err := os.MkdirAll(skillDir, dirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("fifo skill test"), fileMode); err != nil {
		t.Fatal(err)
	}

	fifoPath := filepath.Join(skillDir, "test.fifo")
	if err := syscall.Mkfifo(fifoPath, 0644); err != nil {
		t.Fatalf("creating test FIFO: %v", err)
	}

	// 1. Special file inside directory resource.
	r := Resource{Name: "fifo-skill", Path: "fifo-skill"}
	_, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, r)
	if err == nil {
		t.Fatal("expected syncResourceFromDir to fail on FIFO in skill, got nil")
	}
	if !strings.Contains(err.Error(), "unsupported special file") && !strings.Contains(err.Error(), "FIFO") {
		t.Errorf("expected error to mention unsupported special file or FIFO, got: %v", err)
	}
	if !strings.Contains(err.Error(), "test.fifo") {
		t.Errorf("expected error to mention path 'test.fifo', got: %v", err)
	}

	// 2. Special file as single-file resource.
	rFile := Resource{Name: "fifo-file", Path: "fifo-skill/test.fifo"}
	_, err = syncResourceFromDir(agentsDir, KindCommand, tmpDir, rFile)
	if err == nil {
		t.Fatal("expected syncResourceFromDir to fail on FIFO as single-file resource, got nil")
	}
	if !strings.Contains(err.Error(), "unsupported special file") && !strings.Contains(err.Error(), "FIFO") {
		t.Errorf("expected error to mention unsupported special file or FIFO, got: %v", err)
	}
	if !strings.Contains(err.Error(), "test.fifo") {
		t.Errorf("expected error to mention path 'test.fifo', got: %v", err)
	}
}

// TestSyncResourcePreservesSourceMode asserts the copied mode follows the source
// file's permission bits rather than a blanket default, and that directories are
// created with dirMode regardless of the process umask.
func TestSyncResourcePreservesSourceMode(t *testing.T) {
	prev := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(prev) })

	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	agentsDir := filepath.Join(home, ".agents")
	tmpDir := t.TempDir()

	skillDir := filepath.Join(tmpDir, "mode-skill")
	if err := os.MkdirAll(skillDir, dirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: mode-skill\n---\n\nmode skill\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "tool.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	r := Resource{Name: "mode-skill", Path: "mode-skill"}
	txns, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, r)
	if err != nil {
		t.Fatalf("syncResourceFromDir: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	installed := filepath.Join(agentsDir, "skills", "mode-skill")

	// A non-executable source must stay non-executable.
	info, err := os.Stat(filepath.Join(installed, "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("SKILL.md mode = %v, want 0600", info.Mode().Perm())
	}

	// An executable source stays executable.
	info, err = os.Stat(filepath.Join(installed, "tool.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("tool.sh mode = %v, want 0755", info.Mode().Perm())
	}

	// Directories use dirMode, independent of umask.
	dirInfo, err := os.Stat(installed)
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != dirMode {
		t.Errorf("installed dir mode = %v, want %v", dirInfo.Mode().Perm(), dirMode)
	}
}

// TestCloneStallFallsBackToGitCLI proves the stall path actually shells out to
// git with the minimum fetch and without credential prompts: a stub git records
// its argv and environment, then materializes the destination.
func TestCloneStallFallsBackToGitCLI(t *testing.T) {
	isolatedTmpDir(t)
	withCloneBudget(t, 150*time.Millisecond, 20*time.Second)

	binDir := t.TempDir()
	audit := filepath.Join(binDir, "audit")
	gitStub := filepath.Join(binDir, "git")
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do printf '%s\\n' \"$a\"; done > " + audit + "\n" +
		"printf 'PROMPT=%s\\n' \"$GIT_TERMINAL_PROMPT\" >> " + audit + "\n" +
		"for dest in \"$@\"; do :; done\n" +
		"mkdir -p \"$dest\"\n" +
		"printf 'from-stub\\n' > \"$dest/stub.txt\"\n"
	if err := os.WriteFile(gitStub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	prev := gitLookPath
	gitLookPath = func() (string, error) { return gitStub, nil }
	t.Cleanup(func() { gitLookPath = prev })

	srv := hangingGitServer(t)
	dir, err := cloneRepo(srv.URL+"/stablyai/orca.git", "")
	if err != nil {
		t.Fatalf("expected the git fallback to succeed, got %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	if got, err := os.ReadFile(filepath.Join(dir, "stub.txt")); err != nil || string(got) != "from-stub\n" {
		t.Fatalf("fallback directory not used: got=%q err=%v", string(got), err)
	}
	raw, err := os.ReadFile(audit)
	if err != nil {
		t.Fatalf("reading git argv: %v", err)
	}
	args := string(raw)
	for _, want := range []string{"clone\n", "--depth\n1\n", "--single-branch\n", "--no-tags\n", "PROMPT=0\n"} {
		if !strings.Contains(args, want) {
			t.Errorf("git fallback argv/env missing %q in:\n%s", want, args)
		}
	}
}

// TestCloneWithGitCLIPassesBranchForPinnedRef covers the argv for a pinned tag:
// git must clone only that ref, at depth 1.
func TestCloneWithGitCLIPassesBranchForPinnedRef(t *testing.T) {
	binDir := t.TempDir()
	audit := filepath.Join(binDir, "audit")
	gitStub := filepath.Join(binDir, "git")
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do printf '%s\\n' \"$a\"; done > " + audit + "\n" +
		"for dest in \"$@\"; do :; done\n" +
		"mkdir -p \"$dest\"\n"
	if err := os.WriteFile(gitStub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	prev := gitLookPath
	gitLookPath = func() (string, error) { return gitStub, nil }
	t.Cleanup(func() { gitLookPath = prev })

	dir, err := cloneWithGitCLI(context.Background(), "https://github.com/stablyai/orca.git", plumbing.NewTagReferenceName("v1.4.238"))
	if err != nil {
		t.Fatalf("cloneWithGitCLI: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	raw, err := os.ReadFile(audit)
	if err != nil {
		t.Fatalf("reading git argv: %v", err)
	}
	args := string(raw)
	for _, want := range []string{"--branch\nv1.4.238\n", "--depth\n1\n", "--\nhttps://github.com/stablyai/orca.git\n"} {
		if !strings.Contains(args, want) {
			t.Errorf("git fallback argv missing %q in:\n%s", want, args)
		}
	}
}
