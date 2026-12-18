package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --- helpers ----------------------------------------------------------------

// selectReadFile reads a path below agentsDir.
func selectReadFile(t *testing.T, agentsDir, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(agentsDir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("reading %s: %v", rel, err)
	}
	return string(data)
}

// mustSelect compiles selectors that are expected to be valid.
func mustSelect(t *testing.T, cfg *Config, selectors ...string) *resourceSelector {
	t.Helper()
	sel, err := compileSelectors(selectors, cfg)
	if err != nil {
		t.Fatalf("compileSelectors(%v): %v", selectors, err)
	}
	return sel
}

// selectCountingClone installs a clone hook that counts invocations and
// delegates to the real cloneRepo, restoring the previous hook afterwards.
func selectCountingClone(t *testing.T) *int {
	t.Helper()
	clones := new(int)
	prev := testSyncClone
	testSyncClone = func(_ context.Context, repo, ref string) (string, error) {
		*clones++
		return cloneRepo(repo, ref)
	}
	t.Cleanup(func() { testSyncClone = prev })
	return clones
}

func selectRunSync(t *testing.T, args ...string) (string, error) {
	t.Helper()
	stdout, stderr, err := runCLI(t, append([]string{"sync"}, args...)...)
	return stdout + stderr, err
}

// --- 1. name selector: exactly one resource updated -------------------------

func TestSyncSelectorByNameUpdatesExactlyTheNamedResource(t *testing.T) {
	agentsDir := setupTestAgentsDir(t)
	fx := newPreviewGitFixture(t)
	fx.write("skill-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-a", "a-v1"))
	fx.write("skill-b/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-b", "b-v1"))

	cfg := &Config{Skills: []Resource{
		{Name: "skill-a", Repo: fx.dir, Path: "skill-a"},
		{Name: "skill-b", Repo: fx.dir, Path: "skill-b"},
	}}
	if err := cfg.Save(agentsDir); err != nil {
		t.Fatal(err)
	}

	previewInstall(t, agentsDir, fx.dir, "skill-a", "skill-a", KindSkill)
	previewInstall(t, agentsDir, fx.dir, "skill-b", "skill-b", KindSkill)

	// Upstream moves both resources on; only the selected one may be re-synced.
	fx.write("skill-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-a", "a-v2"))
	fx.write("skill-b/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-b", "b-v2"))

	if _, err := selectRunSync(t, "skill-a"); err != nil {
		t.Fatalf("sync skill-a: %v", err)
	}

	if got, want := selectReadFile(t, agentsDir, "skills/skill-a/SKILL.md"), fmt.Sprintf(previewSkillManifest, "skill-a", "a-v2"); got != want {
		t.Errorf("selected skill-a not updated:\n got %q\nwant %q", got, want)
	}
	if got, want := selectReadFile(t, agentsDir, "skills/skill-b/SKILL.md"), fmt.Sprintf(previewSkillManifest, "skill-b", "b-v1"); got != want {
		t.Errorf("unselected skill-b was touched:\n got %q\nwant %q", got, want)
	}
}

// --- 2. name canonicalization (case + spacing) ------------------------------

func TestSyncSelectorNameCanonicalization(t *testing.T) {
	agentsDir := setupTestAgentsDir(t)
	fx := newPreviewGitFixture(t)
	fx.write("cobra-viper/SKILL.md", fmt.Sprintf(previewSkillManifest, "cobra-viper", "v1"))

	cfg := &Config{Skills: []Resource{{Name: "cobra-viper", Repo: fx.dir, Path: "cobra-viper"}}}
	if err := cfg.Save(agentsDir); err != nil {
		t.Fatal(err)
	}

	want := fmt.Sprintf(previewSkillManifest, "cobra-viper", "v1")
	for _, sel := range []string{"cobra-viper", "Cobra-Viper", "COBRA-VIPER", "  Cobra-Viper  "} {
		t.Run(sel, func(t *testing.T) {
			if err := os.RemoveAll(filepath.Join(agentsDir, "skills", "cobra-viper")); err != nil {
				t.Fatal(err)
			}
			out, err := selectRunSync(t, sel)
			if err != nil {
				t.Fatalf("sync %q: %v", sel, err)
			}
			if got := selectReadFile(t, agentsDir, "skills/cobra-viper/SKILL.md"); got != want {
				t.Errorf("sync %q installed %q, want %q", sel, got, want)
			}
			// Output preserves the manifest spelling, not the selector's.
			if !strings.Contains(out, `"cobra-viper"`) {
				t.Errorf("output does not preserve manifest spelling for %q:\n%s", sel, out)
			}
		})
	}
}

// --- 3. cross-kind name selector --------------------------------------------

func TestSyncSelectorCrossKindNameUpdatesBoth(t *testing.T) {
	agentsDir := setupTestAgentsDir(t)
	fx := newPreviewGitFixture(t)
	fx.write("skill-go/SKILL.md", fmt.Sprintf(previewSkillManifest, "go", "skill body"))
	fx.write("agent-go/AGENT.md", "agent body\n")

	cfg := &Config{
		Skills: []Resource{{Name: "go", Repo: fx.dir, Path: "skill-go"}},
		Agents: []Resource{{Name: "go", Repo: fx.dir, Path: "agent-go"}},
	}
	if err := cfg.Save(agentsDir); err != nil {
		t.Fatal(err)
	}

	out, err := selectRunSync(t, "go")
	if err != nil {
		t.Fatalf("sync go: %v", err)
	}

	if got := selectReadFile(t, agentsDir, "skills/go/SKILL.md"); got != fmt.Sprintf(previewSkillManifest, "go", "skill body") {
		t.Errorf("skill go not installed: %q", got)
	}
	if got := selectReadFile(t, agentsDir, "agents/go/AGENT.md"); got != "agent body\n" {
		t.Errorf("agent go not installed: %q", got)
	}
	// Kinds are distinguishable in the per-resource output lines.
	if !strings.Contains(out, `Syncing skill "go"`) || !strings.Contains(out, `Syncing agent "go"`) {
		t.Errorf("output does not distinguish kinds:\n%s", out)
	}
}

// --- 4. repo selector spelling table ----------------------------------------

func TestSyncSelectorRepoSpellings(t *testing.T) {
	cfg := &Config{Skills: []Resource{
		{Name: "a", Repo: "https://github.com/spf13/go-skills", Path: "a"},
		{Name: "b", Repo: "https://github.com/spf13/go-skills", Path: "b"},
	}}
	other := Resource{Name: "c", Repo: "https://github.com/other/repo", Path: "c"}

	spellings := []string{
		"https://github.com/spf13/go-skills",
		"https://github.com/spf13/go-skills.git",
		"github.com/spf13/go-skills",
		"spf13/go-skills",
		"spf13/go-skills.git",
		"https://github.com/spf13/go-skills/",
		"HTTPS://GitHub.com/SPF13/GO-SKILLS",
	}

	var sets []string
	for _, sel := range spellings {
		sel := sel
		t.Run(sel, func(t *testing.T) {
			m := mustSelect(t, cfg, sel)
			got := selectedNames(m, cfg.Skills)
			if got != "a,b" {
				t.Errorf("selector %q selected %q, want %q", sel, got, "a,b")
			}
			if m.matches(other) {
				t.Errorf("selector %q matched an unrelated repo", sel)
			}
			sets = append(sets, got)
		})
	}
	for _, s := range sets {
		if s != "a,b" {
			t.Fatalf("spellings selected different sets: %q", sets)
		}
	}
}

// selectedNames renders the matched resource names as a comma list.
func selectedNames(m *resourceSelector, rs []Resource) string {
	var names []string
	for _, r := range rs {
		if m.matches(r) {
			names = append(names, r.Name)
		}
	}
	return strings.Join(names, ",")
}

// --- 5. 3-segment shorthand still resolves to repo scope --------------------

func TestSyncSelectorRepoShorthandThirdSegmentIsRepoScope(t *testing.T) {
	cfg := &Config{Skills: []Resource{
		{Name: "tdd", Repo: "https://github.com/spf13/go-skills", Path: "tdd"},
		{Name: "spec", Repo: "https://github.com/spf13/go-skills", Path: "spec"},
	}}

	m := mustSelect(t, cfg, "spf13/go-skills/tdd")
	if got := selectedNames(m, cfg.Skills); got != "tdd,spec" {
		t.Errorf("3-segment shorthand selected %q, want the whole repo %q", got, "tdd,spec")
	}
	if m.matches(Resource{Name: "x", Repo: "https://github.com/spf13/other", Path: "x"}) {
		t.Error("3-segment shorthand leaked to an unrelated repo")
	}
}

// --- 6. unknown selector: error, zero mutation, no clone --------------------

func TestSyncSelectorUnknownFailsFastWithoutMutation(t *testing.T) {
	agentsDir := setupTestAgentsDir(t)
	fx := newPreviewGitFixture(t)
	fx.write("skill-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-a", "a"))
	fx.write("skill-b/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-b", "b"))

	cfg := &Config{Skills: []Resource{
		{Name: "skill-a", Repo: fx.dir, Path: "skill-a"},
		{Name: "skill-b", Repo: fx.dir, Path: "skill-b"},
	}}
	if err := cfg.Save(agentsDir); err != nil {
		t.Fatal(err)
	}

	clones := selectCountingClone(t)
	manifestBefore := selectReadFile(t, agentsDir, "sage.yaml")
	treeBefore := previewTreeHash(t, agentsDir)

	out, err := selectRunSync(t, "no-such-resource")
	if err == nil {
		t.Fatalf("unknown selector returned nil; output:\n%s", out)
	}
	if !strings.Contains(err.Error(), "no-such-resource") {
		t.Errorf("error does not name the unmatched selector: %v", err)
	}
	if *clones != 0 {
		t.Errorf("cloned %d time(s) despite an unknown selector", *clones)
	}
	if got := previewTreeHash(t, agentsDir); got != treeBefore {
		t.Errorf("unknown selector mutated the agents tree:\n%s -> %s", treeBefore, got)
	}
	if got := selectReadFile(t, agentsDir, "sage.yaml"); got != manifestBefore {
		t.Errorf("unknown selector rewrote sage.yaml:\n%s\n->\n%s", manifestBefore, got)
	}
}

// --- 7. multiple unknown selectors all listed -------------------------------

func TestSyncSelectorMultipleUnknownAllListedInOneError(t *testing.T) {
	agentsDir := setupTestAgentsDir(t)
	fx := newPreviewGitFixture(t)
	fx.write("skill-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-a", "a"))
	fx.write("skill-b/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-b", "b"))

	cfg := &Config{Skills: []Resource{
		{Name: "skill-a", Repo: fx.dir, Path: "skill-a"},
		{Name: "skill-b", Repo: fx.dir, Path: "skill-b"},
	}}
	if err := cfg.Save(agentsDir); err != nil {
		t.Fatal(err)
	}

	clones := selectCountingClone(t)

	// Mixed valid + invalid must fail fast and list every unmatched selector.
	_, err := selectRunSync(t, "ghost-one", "skill-a", "ghost-two")
	if err == nil {
		t.Fatal("mixed valid+invalid selectors returned nil")
	}
	for _, want := range []string{"ghost-one", "ghost-two"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not list %q: %v", want, err)
		}
	}
	if *clones != 0 {
		t.Errorf("cloned %d time(s) despite unmatched selectors", *clones)
	}
	if _, statErr := os.Lstat(filepath.Join(agentsDir, "skills", "skill-a")); !os.IsNotExist(statErr) {
		t.Errorf("mixed run installed a resource despite failing fast (err=%v)", statErr)
	}
}

// --- 8. one clone per repo across multiple selectors ------------------------

func TestSyncSelectorMultipleSelectorsCloneRepoOnce(t *testing.T) {
	agentsDir := setupTestAgentsDir(t)
	fx := newPreviewGitFixture(t)
	fx.write("skill-a/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-a", "a"))
	fx.write("skill-b/SKILL.md", fmt.Sprintf(previewSkillManifest, "skill-b", "b"))

	cfg := &Config{Skills: []Resource{
		{Name: "skill-a", Repo: fx.dir, Path: "skill-a"},
		{Name: "skill-b", Repo: fx.dir, Path: "skill-b"},
	}}
	if err := cfg.Save(agentsDir); err != nil {
		t.Fatal(err)
	}

	clones := selectCountingClone(t)

	// A name selector and a repo selector both hit the same repo; the group is
	// cloned once, not once per selector or per resource.
	if _, err := selectRunSync(t, "skill-a", fx.dir); err != nil {
		t.Fatalf("sync skill-a + repo: %v", err)
	}
	if *clones != 1 {
		t.Fatalf("repo cloned %d time(s) with multi selectors, want 1", *clones)
	}
	selectReadFile(t, agentsDir, "skills/skill-a/SKILL.md")
	selectReadFile(t, agentsDir, "skills/skill-b/SKILL.md")
}

// --- 9. preview composition -------------------------------------------------

func TestSyncSelectorPreviewComposition(t *testing.T) {
	agentsDir := setupTestAgentsDir(t)
	fxClean := newPreviewGitFixture(t)
	fxClean.write("clean/SKILL.md", fmt.Sprintf(previewSkillManifest, "clean", "v1"))
	fxDrift := newPreviewGitFixture(t)
	fxDrift.write("drift/SKILL.md", fmt.Sprintf(previewSkillManifest, "drift", "v1"))

	previewInstall(t, agentsDir, fxClean.dir, "clean", "clean", KindSkill)
	previewInstall(t, agentsDir, fxDrift.dir, "drift", "drift", KindSkill)

	// Only the unselected resource drifts.
	fxDrift.write("drift/SKILL.md", fmt.Sprintf(previewSkillManifest, "drift", "v2"))

	cfg := &Config{Skills: []Resource{
		{Name: "clean", Repo: fxClean.dir, Path: "clean"},
		{Name: "drift", Repo: fxDrift.dir, Path: "drift"},
	}}
	if err := cfg.Save(agentsDir); err != nil {
		t.Fatal(err)
	}

	manifestBefore := selectReadFile(t, agentsDir, "sage.yaml")
	treeBefore := previewTreeHash(t, agentsDir)

	cleanSel := mustSelect(t, cfg, "clean")
	var out string
	func() {
		out = captureStdout(t, func() {
			if err := runSyncPreview(agentsDir, cfg, cleanSel.matches); err != nil {
				t.Fatalf("clean selection returned %v, want nil despite unselected drift", err)
			}
		})
	}()
	if !strings.Contains(out, "clean") {
		t.Errorf("report omits the selected resource:\n%s", out)
	}
	if strings.Contains(out, "drift") {
		t.Errorf("report includes the unselected resource:\n%s", out)
	}

	// Selecting the drifted resource is a non-zero exit.
	driftSel := mustSelect(t, cfg, "drift")
	captureStdout(t, func() {
		if err := runSyncPreview(agentsDir, cfg, driftSel.matches); err == nil {
			t.Fatal("drifted selection returned nil, want an error")
		}
	})

	// Preview writes nothing, selected or not.
	if got := previewTreeHash(t, agentsDir); got != treeBefore {
		t.Errorf("preview mutated the agents tree:\n%s -> %s", treeBefore, got)
	}
	if got := selectReadFile(t, agentsDir, "sage.yaml"); got != manifestBefore {
		t.Errorf("preview rewrote sage.yaml:\n%s\n->\n%s", manifestBefore, got)
	}
}

// TestSyncSelectorPreviewThroughCommand pins the exit codes of
// `sage sync <selector> --preview` as the command sees them.
func TestSyncSelectorPreviewThroughCommand(t *testing.T) {
	agentsDir := setupTestAgentsDir(t)
	fxClean := newPreviewGitFixture(t)
	fxClean.write("clean/SKILL.md", fmt.Sprintf(previewSkillManifest, "clean", "v1"))
	fxDrift := newPreviewGitFixture(t)
	fxDrift.write("drift/SKILL.md", fmt.Sprintf(previewSkillManifest, "drift", "v1"))

	previewInstall(t, agentsDir, fxClean.dir, "clean", "clean", KindSkill)
	previewInstall(t, agentsDir, fxDrift.dir, "drift", "drift", KindSkill)
	fxDrift.write("drift/SKILL.md", fmt.Sprintf(previewSkillManifest, "drift", "v2"))

	cfg := &Config{Skills: []Resource{
		{Name: "clean", Repo: fxClean.dir, Path: "clean"},
		{Name: "drift", Repo: fxDrift.dir, Path: "drift"},
	}}
	if err := cfg.Save(agentsDir); err != nil {
		t.Fatal(err)
	}

	if _, err := selectRunSync(t, "--preview", "clean"); err != nil {
		t.Fatalf("preview clean selection exited non-zero: %v", err)
	}
	if _, err := selectRunSync(t, "--preview", "drift"); err == nil {
		t.Fatal("preview drifted selection exited zero, want non-zero")
	}
}

// --- 10. zero-arg regression ------------------------------------------------

func TestSyncZeroArgsSelectsEverything(t *testing.T) {
	cfg := &Config{
		Skills: []Resource{{Name: "a", Repo: "https://github.com/o/r", Path: "a"}},
		Agents: []Resource{{Name: "b", Repo: "https://github.com/o/r2", Path: "b"}},
	}
	sel, err := compileSelectors(nil, cfg)
	if err != nil {
		t.Fatalf("compileSelectors(nil): %v", err)
	}
	if !sel.empty() {
		t.Fatal("zero args produced a non-empty selector")
	}
	for _, r := range trackedResources(cfg) {
		if !sel.matches(r) {
			t.Errorf("zero-arg selector rejected %s", r.Name)
		}
	}
}

// --- 11. selective sync must not adopt unselected local siblings ------------

// A local container source is re-scanned for new resources during a full sync.
// A selective sync must visit exactly the selected set, so it must not adopt an
// untracked sibling or re-link an unselected tracked one.
func TestSyncSelectorLocalContainerDoesNotAdoptUnselectedSiblings(t *testing.T) {
	agentsDir := setupTestAgentsDir(t)

	source := t.TempDir()
	mkFile(t, source, "tracked/SKILL.md", "---\nname: tracked\n---\ntracked skill")
	mkFile(t, source, "other/SKILL.md", "---\nname: other\n---\nother skill")
	mkFile(t, source, "sibling/SKILL.md", "---\nname: sibling\n---\nnew sibling")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg0 := &Config{Skills: []Resource{
		{Name: "tracked", LocalPath: source, Path: "tracked"},
		{Name: "other", LocalPath: source, Path: "other"},
	}}
	if err := cfg0.Save(agentsDir); err != nil {
		t.Fatal(err)
	}
	manifestBefore := selectReadFile(t, agentsDir, "sage.yaml")

	if _, err := selectRunSync(t, "tracked"); err != nil {
		t.Fatalf("sync tracked: %v", err)
	}

	if _, err := os.Lstat(filepath.Join(agentsDir, "skills", "tracked")); err != nil {
		t.Errorf("selected local resource was not linked: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(agentsDir, "skills", "other")); !os.IsNotExist(err) {
		t.Errorf("selective sync linked the unselected tracked sibling 'other' (err=%v)", err)
	}
	if _, err := os.Lstat(filepath.Join(agentsDir, "skills", "sibling")); !os.IsNotExist(err) {
		t.Errorf("selective sync adopted the untracked sibling 'sibling' (err=%v)", err)
	}
	if got := selectReadFile(t, agentsDir, "sage.yaml"); got != manifestBefore {
		t.Errorf("selective sync rewrote the manifest:\n%s\n->\n%s", manifestBefore, got)
	}
}
