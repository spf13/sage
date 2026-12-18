package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/go-git/go-git/v6/plumbing/transport"
)

// --- Item 1: Stream separation (stdout = data, stderr = progress/logs/errors) ---

func TestStreamSeparationAddSyncRemoveAndList(t *testing.T) {
	dir := setupTestAgentsDir(t)
	srcDir := t.TempDir()
	mkFile(t, srcDir, "skills/alpha/SKILL.md", "---\nname: alpha\ndescription: alpha skill\n---\nbody\n")

	// 1. Live `sage add`: stdout must be empty; progress + receipt go to stderr.
	stdout, stderr, err := runCLI(t, "add", srcDir)
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if stdout != "" {
		t.Errorf("live `sage add` wrote to stdout (want empty):\n%s", stdout)
	}
	if !strings.Contains(stderr, "Installed 1 resource") {
		t.Errorf("live `sage add` missing receipt on stderr:\n%s", stderr)
	}

	// 2. Live `sage sync`: stdout must be empty; progress + receipt go to stderr.
	stdout, stderr, err = runCLI(t, "sync")
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if stdout != "" {
		t.Errorf("live `sage sync` wrote to stdout (want empty):\n%s", stdout)
	}
	if !strings.Contains(stderr, "Synced 1 resource") {
		t.Errorf("live `sage sync` missing receipt on stderr:\n%s", stderr)
	}

	// 3. `sage list`: table goes to stdout; trailing hint goes to stderr.
	stdout, stderr, err = runCLI(t, "list")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(stdout, "alpha") {
		t.Errorf("`sage list` missing resource on stdout:\n%s", stdout)
	}
	if strings.Contains(stdout, "→ sage show") {
		t.Errorf("`sage list` leaked hint onto stdout:\n%s", stdout)
	}
	if !strings.Contains(stderr, "→ sage show") {
		t.Errorf("`sage list` missing hint on stderr:\n%s", stderr)
	}

	// 4. `sage list --json`: pure JSON on stdout, empty stderr.
	stdout, stderr, err = runCLI(t, "list", "--json")
	if err != nil {
		t.Fatalf("list --json: %v", err)
	}
	if stderr != "" {
		t.Errorf("`sage list --json` wrote to stderr:\n%s", stderr)
	}
	var listDoc listOutput
	if err := json.Unmarshal([]byte(stdout), &listDoc); err != nil {
		t.Fatalf("`sage list --json` invalid JSON: %v\n%s", err, stdout)
	}

	// 5. `sage sync -n --json` on empty manifest after remove.
	stdout, stderr, err = runCLI(t, "skills", "remove", "alpha")
	if err != nil {
		t.Fatalf("skills remove: %v", err)
	}
	if stdout != "" {
		t.Errorf("live `sage skills remove` wrote to stdout:\n%s", stdout)
	}
	if !strings.Contains(stderr, `Removed skill "alpha"`) {
		t.Errorf("live `sage skills remove` missing confirmation on stderr:\n%s", stderr)
	}

	stdout, stderr, err = runCLI(t, "sync", "-n", "--json")
	if err != nil {
		t.Fatalf("sync -n --json (empty): %v", err)
	}
	if stderr != "" {
		t.Errorf("`sage sync -n --json` (empty) wrote to stderr:\n%s", stderr)
	}
	var syncDoc syncPreviewJSONOutput
	if err := json.Unmarshal([]byte(stdout), &syncDoc); err != nil {
		t.Fatalf("`sage sync -n --json` (empty) invalid JSON: %v\n%s", err, stdout)
	}
	if syncDoc.Drift || len(syncDoc.Entries) != 0 {
		t.Errorf("unexpected empty sync preview doc: %+v", syncDoc)
	}

	// 6. Empty-manifest onboarding hints consistently go to stderr across list, show, bare sage, and sync.
	for _, tc := range []struct {
		name       string
		args       []string
		wantStdout string
	}{
		{"list", []string{"list"}, "No resources in manifest"},
		{"show", []string{"show"}, "No resources in manifest"},
		{"root", nil, "No resources in manifest"},
		{"sync", []string{"sync"}, ""},
	} {
		t.Run("empty_hint_"+tc.name, func(t *testing.T) {
			out, errOut, err := runCLI(t, tc.args...)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if strings.Contains(out, "Get started:") {
				t.Errorf("%s leaked onboarding hint onto stdout:\n%s", tc.name, out)
			}
			if !strings.Contains(errOut, "Get started:") {
				t.Errorf("%s missing onboarding hint on stderr:\n%s", tc.name, errOut)
			}
			if tc.wantStdout == "" {
				if out != "" {
					t.Errorf("%s wrote unexpected stdout:\n%s", tc.name, out)
				}
			} else if !strings.Contains(out, tc.wantStdout) {
				t.Errorf("%s stdout = %q, want %q", tc.name, out, tc.wantStdout)
			}
		})
	}
	_ = dir

	// Per-kind empty states follow the same split: status on stdout, hints on
	// stderr, so `sage skills list | jq`-style consumers see data only.
	for _, tc := range []struct {
		kind   string
		status string
		hint   string
	}{
		{"skills", "No skills in manifest.", "Try a starter skill:"},
		{"agents", "No agents in manifest.", "Get started with an agent:"},
		{"tasks", "No tasks in manifest.", "Get started with a task:"},
		{"memories", "No memories in manifest.", "Get started with a memory:"},
	} {
		t.Run("empty_hint_"+tc.kind+"_list", func(t *testing.T) {
			out, errOut, err := runCLI(t, tc.kind, "list")
			if err != nil {
				t.Fatalf("%s list: %v", tc.kind, err)
			}
			if !strings.Contains(out, tc.status) {
				t.Errorf("%s list stdout = %q, want %q", tc.kind, out, tc.status)
			}
			if strings.Contains(out, tc.hint) {
				t.Errorf("%s list leaked hint onto stdout:\n%s", tc.kind, out)
			}
			if !strings.Contains(errOut, tc.hint) {
				t.Errorf("%s list missing hint on stderr:\n%s", tc.kind, errOut)
			}
		})
	}
}

// --- Item 2: Semantic exit codes (2–5, 130, 143) & JSON error envelope ---

func TestSemanticExitCodesClassification(t *testing.T) {
	dir := setupTestAgentsDir(t)
	srcDir := t.TempDir()
	mkFile(t, srcDir, "skills/taken/SKILL.md", "---\nname: taken\ndescription: taken\n---\n")

	if _, _, err := runCLI(t, "add", srcDir); err != nil {
		t.Fatalf("seed add: %v", err)
	}

	cases := []struct {
		name     string
		args     []string
		wantCode int
	}{
		{"usage: unknown flag", []string{"list", "--no-such-flag"}, ExitUsage},
		{"usage: unknown command", []string{"definitely-not-a-command"}, ExitUsage},
		{"usage: json without preview on sync", []string{"sync", "--json"}, ExitUsage},
		{"usage: json without preview on add", []string{"add", "--json", "owner/repo"}, ExitUsage},
		{"usage: invalid name", []string{"add", "--name", "bad/name", srcDir}, ExitUsage},
		{"usage: credentials in URL", []string{"add", "https://user:secret@github.com/owner/repo"}, ExitUsage},
		{"usage: latest-tag on local", []string{"add", "--latest-tag", srcDir}, ExitUsage},
		{"usage: missing positional arg", []string{"skills", "remove"}, ExitUsage},
		{"not found: show missing", []string{"show", "does-not-exist"}, ExitNotFound},
		{"not found: remove missing", []string{"skills", "remove", "does-not-exist"}, ExitNotFound},
		{"not found: sync missing selector", []string{"sync", "does-not-exist"}, ExitNotFound},
		{"not found: profile show missing", []string{"profile", "show", "does-not-exist"}, ExitNotFound},
		{"not found: add nonexistent local path", []string{"add", filepath.Join(t.TempDir(), "missing")}, ExitNotFound},
		{"conflict: case-fold collision", []string{"skills", "add", srcDir, "--name", "TAKEN"}, ExitConflict},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := runCLI(t, tc.args...)
			if err == nil {
				t.Fatalf("args %v: expected error, got nil", tc.args)
			}
			got := ClassifyError(t.Context(), err)
			if got.ExitCode != tc.wantCode {
				t.Errorf("args %v: exit code = %d (%s), want %d (err=%v)", tc.args, got.ExitCode, got.Code, tc.wantCode, err)
			}
		})
	}

	// Auth error (3) from formatCloneError and os.ErrPermission.
	authErr := formatCloneError("https://github.com/owner/private", errors.New("authentication required"))
	if got := ClassifyError(t.Context(), authErr); got.ExitCode != ExitAuth {
		t.Errorf("auth error exit code = %d, want %d", got.ExitCode, ExitAuth)
	}
	if got := ClassifyError(t.Context(), fmt.Errorf("reading secret: %w", os.ErrPermission)); got.ExitCode != ExitAuth {
		t.Errorf("permission error exit code = %d, want %d", got.ExitCode, ExitAuth)
	}

	// Conflict (5) on invalid manifest schema.
	badDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badDir, "sage.yaml"), []byte("schema_version: 99\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := runCLI(t, "--agents-dir", badDir, "list")
	if got := ClassifyError(t.Context(), err); got == nil || got.ExitCode != ExitConflict {
		t.Errorf("unsupported schema_version exit = %+v, want %d", got, ExitConflict)
	}

	// Signals (130 / 143).
	sigintCtx, cancelInt := context.WithCancelCause(t.Context())
	cancelInt(&signalCauseError{sig: os.Interrupt})
	if got := ClassifyError(sigintCtx, context.Canceled); got.ExitCode != ExitSIGINT || !got.Retryable {
		t.Errorf("SIGINT classification = %+v, want code=130 retryable=true", got)
	}

	sigtermCtx, cancelTerm := context.WithCancelCause(t.Context())
	cancelTerm(&signalCauseError{sig: syscall.SIGTERM})
	if got := ClassifyError(sigtermCtx, context.Canceled); got.ExitCode != ExitSIGTERM || !got.Retryable {
		t.Errorf("SIGTERM classification = %+v, want code=143 retryable=true", got)
	}
	_ = dir
}

// TestIsAuthErrorRequiresRealAuthSignal pins the macOS CI regression: a
// t.TempDir() suffix ended in "403" (…E2E4216380403), and the old bare-"403"
// substring match turned a stat not-found into AUTH_REQUIRED (exit 3, want 4).
func TestIsAuthErrorRequiresRealAuthSignal(t *testing.T) {
	for _, path := range []string{
		"/tmp/TestCLIStyleE2E4216380403/001/src/does-not-exist",
		"/tmp/TestCLIStyleE2E403998489/001/src/does-not-exist",
		"/tmp/x/0401/src/does-not-exist",
		"/tmp/x/403/does-not-exist",
		"/tmp/x/1407",
	} {
		err := &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
		if got := ClassifyError(t.Context(), err); got.ExitCode != ExitNotFound || got.Code != "NOT_FOUND" {
			t.Errorf("not-found error with path %q classified as %s/%d, want NOT_FOUND/%d", path, got.Code, got.ExitCode, ExitNotFound)
		}
	}

	for _, msg := range []string{
		"fatal: unable to access 'https://github.com/owner/repo/': The requested URL returned error: 403",
		"HTTP 403 Forbidden",
		"status 403",
		"401 Unauthorized",
		"407 Proxy Authentication Required",
		// go-git's HTTP transport phrases (NewErr, http/common.go).
		"authorization failed: Forbidden",
		"invalid auth method",
		`unexpected requesting "https://proxy.example" status code: 407`,
		"fatal: Authentication failed for 'https://github.com/owner/private/'",
		"fatal: could not read Username for 'https://github.com': terminal prompts disabled",
		"remote: repository not found",
		"authentication required",
	} {
		if got := ClassifyError(t.Context(), errors.New(msg)); got.ExitCode != ExitAuth || got.Code != "AUTH_REQUIRED" {
			t.Errorf("auth error %q classified as %s/%d, want AUTH_REQUIRED/%d", msg, got.Code, got.ExitCode, ExitAuth)
		}
	}

	// go-git wraps these with %w; match them by identity, not by text.
	for _, err := range []error{
		fmt.Errorf("%w: %s", transport.ErrAuthenticationRequired, "bad credentials"),
		fmt.Errorf("%w: %s", transport.ErrAuthorizationFailed, "Forbidden"),
		transport.ErrInvalidAuthMethod,
	} {
		if got := ClassifyError(t.Context(), err); got.ExitCode != ExitAuth || got.Code != "AUTH_REQUIRED" {
			t.Errorf("go-git sentinel %v classified as %s/%d, want AUTH_REQUIRED/%d", err, got.Code, got.ExitCode, ExitAuth)
		}
	}
}

func TestHandleErrorJSONEnvelopeAndFlagDetection(t *testing.T) {
	if !JSONFlagRequested([]string{"show", "foo", "--json"}) {
		t.Error("expected --json to be detected")
	}
	if JSONFlagRequested([]string{"show", "foo", "--json=false"}) {
		t.Error("expected --json=false to be false")
	}
	if JSONFlagRequested([]string{"show", "--", "--json"}) {
		t.Error("expected --json after -- to be ignored")
	}

	var buf bytes.Buffer
	err := notFoundError(errors.New(`unknown resource(s): ghost`), "sage list")
	code := HandleError(&buf, t.Context(), err, []string{"show", "ghost", "--json"})
	if code != ExitNotFound {
		t.Fatalf("HandleError exit code = %d, want %d", code, ExitNotFound)
	}
	var env jsonErrorEnvelope
	if uerr := json.Unmarshal(buf.Bytes(), &env); uerr != nil {
		t.Fatalf("HandleError JSON invalid: %v\n%s", uerr, buf.String())
	}
	if env.Error.Code != "NOT_FOUND" || env.Error.ExitCode != ExitNotFound || env.Error.Run != "sage list" || env.Error.Retryable {
		t.Errorf("unexpected JSON error envelope: %+v", env.Error)
	}

	buf.Reset()
	code = HandleError(&buf, t.Context(), err, []string{"show", "ghost"})
	if code != ExitNotFound {
		t.Fatalf("human HandleError exit code = %d, want %d", code, ExitNotFound)
	}
	if !strings.HasPrefix(buf.String(), "Error: unknown resource(s): ghost") {
		t.Errorf("unexpected human error output: %q", buf.String())
	}
}

// --- Item 3: NewRootCmd() isolation & clean mid-sync Ctrl-C cancellation ---

func TestNewRootCmdInstancesAreIsolated(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	if err := (&Config{Skills: []Resource{{Name: "skill-a", LocalPath: "/a", Path: "a"}}}).Save(dirA); err != nil {
		t.Fatal(err)
	}
	if err := (&Config{Skills: []Resource{{Name: "skill-b", LocalPath: "/b", Path: "b"}}}).Save(dirB); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	run := func(dir, want, forbid string) {
		defer wg.Done()
		var outBuf, errBuf bytes.Buffer
		root := NewRootCmd()
		root.SetOut(&outBuf)
		root.SetErr(&errBuf)
		root.SetArgs([]string{"--agents-dir", dir, "list", "--json"})
		if err := root.ExecuteContext(t.Context()); err != nil {
			errs <- fmt.Errorf("%s: %w", dir, err)
			return
		}
		out := outBuf.String()
		if !strings.Contains(out, want) || strings.Contains(out, forbid) {
			errs <- fmt.Errorf("%s: got %q, want %q without %q", dir, out, want, forbid)
		}
	}
	wg.Add(2)
	go run(dirA, "skill-a", "skill-b")
	go run(dirB, "skill-b", "skill-a")
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestSyncCancelMidCopyLeavesNoHalfWrittenFiles(t *testing.T) {
	agentsDir := setupTestAgentsDir(t)
	fx := newPreviewGitFixture(t)
	v1Skill := "---\nname: multi\ndescription: v1\n---\nv1-body\n"
	fx.write("multi/SKILL.md", v1Skill)
	fx.write("multi/extra.txt", "v1-extra\n")

	cfg := &Config{
		SchemaVersion: CurrentSchemaVersion,
		Skills:        []Resource{{Name: "multi", Repo: fx.dir, Path: "multi"}},
	}
	if err := cfg.Save(agentsDir); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, "sync"); err != nil {
		t.Fatalf("initial sync: %v", err)
	}

	// Update upstream to v2 with multiple files.
	fx.write("multi/SKILL.md", "---\nname: multi\ndescription: v2\n---\nv2-body\n")
	fx.write("multi/extra.txt", "v2-extra\n")
	fx.write("multi/third.txt", "v2-third\n")

	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	// Cancel context on the second file copy (mid-staging of v2), simulating Ctrl-C.
	prevHook := testCopyFileHook
	copied := 0
	testCopyFileHook = func(src, dst string) error {
		copied++
		if copied == 2 {
			cancel(&signalCauseError{sig: os.Interrupt})
			return ctx.Err()
		}
		return nil
	}
	t.Cleanup(func() { testCopyFileHook = prevHook })

	_, _, err := runCLIContext(ctx, "sync")
	if err == nil {
		t.Fatal("expected sync to fail on mid-copy cancellation")
	}
	classified := ClassifyError(ctx, err)
	if classified.ExitCode != ExitSIGINT {
		t.Errorf("canceled sync exit code = %d, want %d (err=%v)", classified.ExitCode, ExitSIGINT, err)
	}

	// Existing v1 install must remain completely intact (not half-written v2).
	gotSkill, rerr := os.ReadFile(filepath.Join(agentsDir, "skills", "multi", "SKILL.md"))
	if rerr != nil {
		t.Fatalf("v1 SKILL.md missing after canceled sync: %v", rerr)
	}
	if string(gotSkill) != v1Skill {
		t.Errorf("v1 SKILL.md corrupted after cancel:\ngot:  %q\nwant: %q", string(gotSkill), v1Skill)
	}
	if _, serr := os.Lstat(filepath.Join(agentsDir, "skills", "multi", "third.txt")); !os.IsNotExist(serr) {
		t.Errorf("v2 file leaked into live skill dir after cancel (err=%v)", serr)
	}

	// No .sage-stage or .sage-backup residue anywhere under agentsDir.
	if err := filepath.WalkDir(agentsDir, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if strings.HasSuffix(d.Name(), ".sage-stage") || strings.HasSuffix(d.Name(), ".sage-backup") {
			t.Errorf("leftover transaction artifact after cancel: %s", p)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCopyFileContextRemovesPartialOnCancel(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "big.bin")
	// 128 KiB > default 32 KiB io.Copy buffer so multiple Read calls occur.
	if err := os.WriteFile(src, bytes.Repeat([]byte("A"), 128*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "partial.bin")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := copyFileContext(ctx, src, dst); !errors.Is(err, context.Canceled) {
		t.Fatalf("copyFileContext with canceled ctx = %v, want context.Canceled", err)
	}
	if _, err := os.Lstat(dst); !os.IsNotExist(err) {
		t.Errorf("partial destination file left behind after cancel: %s (err=%v)", dst, err)
	}
}

func TestSignalContextStopsCleanly(t *testing.T) {
	ctx, stop := SignalContext(t.Context())
	if ctx.Err() != nil {
		t.Fatalf("fresh SignalContext already done: %v", ctx.Err())
	}
	stop()
	if ctx.Err() == nil {
		t.Error("expected SignalContext to be canceled after stop()")
	}
}

// --- Item 4: Consistent -n / -q / -v across all commands ---

func TestConsistentShortFlagsPreviewQuietVerbose(t *testing.T) {
	root := NewRootCmd()

	// Persistent -q/--quiet and -v/--verbose on root.
	if f := root.PersistentFlags().Lookup("quiet"); f == nil || f.Shorthand != "q" {
		t.Fatalf("root missing -q/--quiet: %+v", f)
	}
	if f := root.PersistentFlags().Lookup("verbose"); f == nil || f.Shorthand != "v" {
		t.Fatalf("root missing -v/--verbose: %+v", f)
	}

	// Every command with --preview must also expose -n.
	previewPaths := [][]string{
		{"add"},
		{"sync"},
		{"import"},
		{"skills", "add"},
		{"skills", "remove"},
		{"agents", "add"},
		{"agents", "remove"},
		{"tasks", "add"},
		{"tasks", "remove"},
		{"memories", "add"},
		{"memories", "remove"},
		{"profile", "use"},
		{"profile", "clear"},
		{"profile", "init-hook"},
	}
	for _, path := range previewPaths {
		sub, _, err := root.Find(path)
		if err != nil || sub == nil || sub == root {
			t.Fatalf("find %v: %v", path, err)
		}
		f := sub.Flags().Lookup("preview")
		if f == nil {
			t.Errorf("%v missing --preview flag", path)
			continue
		}
		if f.Shorthand != "n" {
			t.Errorf("%v --preview shorthand = %q, want %q", path, f.Shorthand, "n")
		}
	}

	// `profile use` must inherit persistent -q rather than shadowing it locally.
	profileUse, _, err := root.Find([]string{"profile", "use"})
	if err != nil {
		t.Fatalf("find profile use: %v", err)
	}
	if profileUse.LocalFlags().Lookup("quiet") != nil {
		t.Error("profile use should inherit persistent -q/--quiet from root, not re-declare a local flag")
	}

	// Verify -n works on add/sync, -q silences stderr, and -v overrides -q.
	setupTestAgentsDir(t)
	srcDir := t.TempDir()
	mkFile(t, srcDir, "skills/alpha/SKILL.md", "---\nname: alpha\ndescription: alpha\n---\n")

	out, errOut, err := runCLI(t, "add", "-n", srcDir)
	if err != nil {
		t.Fatalf("add -n: %v", err)
	}
	if !strings.Contains(out, "Preview only") {
		t.Errorf("add -n missing preview output on stdout:\n%s", out)
	}
	if !strings.Contains(errOut, "Scanning") {
		t.Errorf("add -n missing Scanning progress on stderr:\n%s", errOut)
	}

	// -q silences stderr progress on `sage add`.
	out, errOut, err = runCLI(t, "add", "-q", srcDir)
	if err != nil {
		t.Fatalf("add -q: %v", err)
	}
	if out != "" || errOut != "" {
		t.Errorf("add -q expected empty stdout & stderr, got stdout=%q stderr=%q", out, errOut)
	}

	// -v overrides -q when both are passed.
	out, errOut, err = runCLI(t, "sync", "-q", "-v")
	if err != nil {
		t.Fatalf("sync -q -v: %v", err)
	}
	if out != "" {
		t.Errorf("sync -q -v wrote to stdout: %q", out)
	}
	if !strings.Contains(errOut, "using agents directory:") || !strings.Contains(errOut, "Synced 1 resource") {
		t.Errorf("sync -q -v expected verbose + progress on stderr, got:\n%s", errOut)
	}

	// --version must still work even though -v is bound to --verbose.
	verOut, _, err := runCLI(t, "--version")
	if err != nil {
		t.Fatalf("--version failed with -v bound to --verbose: %v", err)
	}
	if !strings.HasPrefix(verOut, "sage version ") {
		t.Errorf("unexpected --version output: %q", verOut)
	}
}

// --- Item 5: `profiles` alias ---

func TestProfilesAliasWorksAcrossSubcommands(t *testing.T) {
	globalDir, _ := setupProfileTestGlobalDir(t)

	outProfile, _, err := runCLI(t, "--agents-dir", globalDir, "profile", "list", "--json")
	if err != nil {
		t.Fatalf("profile list --json: %v", err)
	}
	outProfiles, _, err := runCLI(t, "--agents-dir", globalDir, "profiles", "list", "--json")
	if err != nil {
		t.Fatalf("profiles list --json: %v", err)
	}
	if outProfile != outProfiles {
		t.Errorf("`profiles list` output differs from `profile list`:\nprofile:\n%s\nprofiles:\n%s", outProfile, outProfiles)
	}

	showOut, _, err := runCLI(t, "--agents-dir", globalDir, "profiles", "show", "go")
	if err != nil {
		t.Fatalf("profiles show go: %v", err)
	}
	if !strings.Contains(showOut, "Profile: go") {
		t.Errorf("unexpected `profiles show go` output: %q", showOut)
	}

	localAgents := filepath.Join(t.TempDir(), ".agents")
	prevOut, prevErr, err := runCLI(t, "--agents-dir", localAgents, "profiles", "use", "go", "-n")
	if err != nil {
		t.Fatalf("profiles use go -n: %v", err)
	}
	if !strings.Contains(prevOut, "Preview profiles [go]") {
		t.Errorf("`profiles use go -n` expected preview on stdout, got stdout=%q stderr=%q", prevOut, prevErr)
	}
}
