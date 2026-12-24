package cmd

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/pathologize"
)

func TestValidateResourceName(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
		desc    string
	}{
		// Valid names
		{name: "valid simple", input: "cobra-viper", wantErr: false},
		{name: "valid with underscores", input: "my_skill_name", wantErr: false},
		{name: "valid agent", input: "agent-007", wantErr: false},
		{name: "valid with dots", input: "task.v1", wantErr: false},
		{name: "valid defused reserved", input: "CON_", wantErr: false},

		// In-flight transaction suffixes
		{name: "reserved backup suffix", input: "x.sage-backup", wantErr: true, desc: "backup suffix is reserved"},
		{name: "reserved stage suffix", input: "x.sage-stage", wantErr: true, desc: "stage suffix is reserved"},
		{name: "reserved suffix case-insensitive", input: "x.Sage-Backup", wantErr: true, desc: "backup suffix differs only by case"},

		// Empty and relative
		{name: "empty", input: "", wantErr: true, desc: "empty name"},
		{name: "dot", input: ".", wantErr: true, desc: "single dot"},
		{name: "dot-dot", input: "..", wantErr: true, desc: "double dot"},

		// Path separators & traversal
		{name: "forward slash traversal", input: "../../outside", wantErr: true, desc: "slash traversal"},
		{name: "backslash traversal", input: `..\..\outside`, wantErr: true, desc: "backslash traversal"},
		{name: "internal slash", input: "skills/foo", wantErr: true, desc: "internal forward slash"},
		{name: "internal backslash", input: `skills\foo`, wantErr: true, desc: "internal backslash"},
		{name: "leading slash", input: "/foo", wantErr: true, desc: "leading slash"},
		{name: "leading backslash", input: `\foo`, wantErr: true, desc: "leading backslash"},

		// Absolute & Windows drive / UNC
		{name: "windows drive with backslash", input: `C:\outside`, wantErr: true, desc: "windows drive path"},
		{name: "windows drive with slash", input: "C:/outside", wantErr: true, desc: "windows drive slash"},
		{name: "windows drive relative", input: "C:outside", wantErr: true, desc: "windows drive relative"},
		{name: "unc path backslash", input: `\\server\share`, wantErr: true, desc: "unc path"},
		{name: "unc path slash", input: "//server/share", wantErr: true, desc: "unc slash"},

		// Control characters
		{name: "null byte", input: "foo\x00bar", wantErr: true, desc: "null byte"},
		{name: "newline", input: "foo\nbar", wantErr: true, desc: "newline"},
		{name: "tab", input: "foo\tbar", wantErr: true, desc: "tab"},
		{name: "carriage return", input: "foo\rbar", wantErr: true, desc: "cr"},
		{name: "del byte", input: "foo\x7fbar", wantErr: true, desc: "del"},

		// Whitespace
		{name: "leading space", input: " foo", wantErr: true, desc: "leading space"},
		{name: "trailing space", input: "foo ", wantErr: true, desc: "trailing space"},
		{name: "trailing dot", input: "foo.", wantErr: true, desc: "trailing dot"},
		{name: "trailing dots", input: "foo..", wantErr: true, desc: "trailing dots"},

		// Non-portable reserved device names
		{name: "reserved CON uppercase", input: "CON", wantErr: true, desc: "CON"},
		{name: "reserved con lowercase", input: "con", wantErr: true, desc: "con"},
		{name: "reserved PRN", input: "PRN", wantErr: true, desc: "PRN"},
		{name: "reserved prn", input: "prn", wantErr: true, desc: "prn"},
		{name: "reserved AUX", input: "AUX", wantErr: true, desc: "AUX"},
		{name: "reserved aux", input: "aux", wantErr: true, desc: "aux"},
		{name: "reserved NUL", input: "NUL", wantErr: true, desc: "NUL"},
		{name: "reserved nul", input: "nul", wantErr: true, desc: "nul"},
		{name: "reserved COM1", input: "COM1", wantErr: true, desc: "COM1"},
		{name: "reserved com1", input: "com1", wantErr: true, desc: "com1"},
		{name: "reserved COM9", input: "COM9", wantErr: true, desc: "COM9"},
		{name: "reserved LPT1", input: "LPT1", wantErr: true, desc: "LPT1"},
		{name: "reserved lpt1", input: "lpt1", wantErr: true, desc: "lpt1"},
		{name: "reserved CLOCK$", input: "CLOCK$", wantErr: true, desc: "CLOCK$"},
		{name: "reserved with ext con.txt", input: "con.txt", wantErr: true, desc: "con.txt"},
		{name: "reserved with ext NUL.tar.gz", input: "NUL.tar.gz", wantErr: true, desc: "NUL.tar.gz"},

		// Illegal characters
		{name: "asterisk", input: "foo*bar", wantErr: true, desc: "asterisk"},
		{name: "question mark", input: "foo?bar", wantErr: true, desc: "question mark"},
		{name: "colon", input: "foo:bar", wantErr: true, desc: "colon"},
		{name: "colon prefix", input: ":foo", wantErr: true, desc: "leading colon"},
		{name: "colon suffix", input: "foo:", wantErr: true, desc: "trailing colon"},
		{name: "windows drive prefix only", input: "C:", wantErr: true, desc: "drive prefix only"},
		{name: "quote", input: `foo"bar`, wantErr: true, desc: "quote"},
		{name: "pipe", input: "foo|bar", wantErr: true, desc: "pipe"},
		{name: "angle brackets", input: "foo<bar>", wantErr: true, desc: "angle brackets"},

		// Over length limit
		{name: "over 255 bytes", input: strings.Repeat("a", 256), wantErr: true, desc: "length limit"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := validateResourceName(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateResourceName(%q) err = %v, wantErr = %v (%s)", tt.input, err, tt.wantErr, tt.desc)
			}
			if !tt.wantErr && got != tt.input {
				t.Errorf("validateResourceName(%q) = %q, want %q", tt.input, got, tt.input)
			}
		})
	}
}

func TestCanonicalResourceNameCollision(t *testing.T) {
	pairs := []struct {
		name string
		a    string
		b    string
	}{
		{"case-folding lower/upper", "my-skill", "MY-SKILL"},
		{"case-folding mixed", "MySkill", "myskill"},
		{"defused and raw reserved", "con", "CON_"},
		{"trailing dot sanitized", "skill", "skill."},
		{"whitespace sanitized", "skill", " skill "},
	}

	for _, tt := range pairs {
		t.Run(tt.name, func(t *testing.T) {
			ca := canonicalResourceName(tt.a)
			cb := canonicalResourceName(tt.b)
			if ca != cb {
				t.Errorf("expected collision between %q (canonical: %q) and %q (canonical: %q)", tt.a, ca, tt.b, cb)
			}
		})
	}
}

// TestIsTriviallyCleanPortableNameParity pins the fast-path contract: every
// name the predicate accepts must survive pathologize.Clean unchanged, so the
// predicate can only ever skip work, never change a result.
func TestIsTriviallyCleanPortableNameParity(t *testing.T) {
	check := func(s string) {
		t.Helper()
		if !isTriviallyCleanPortableName(s) {
			return
		}
		if got := pathologize.Clean(s); got != s {
			t.Errorf("isTriviallyCleanPortableName(%q) = true, but pathologize.Clean gives %q", s, got)
		}
		if _, err := validateResourceName(s); err != nil {
			t.Errorf("validateResourceName(%q) rejected an accepted name: %v", s, err)
		}
	}

	// Boundaries of the accepted 5..255-byte window, and lengths beyond it.
	for n := range 301 {
		check(strings.Repeat("a", n))
		check("a" + strings.Repeat("B", n))
		check(strings.Repeat("-", n))
		check(strings.Repeat("9", n) + "_Z")
	}

	// Every ASCII byte, alone and inside an otherwise-clean name: the second
	// form covers the 5+ byte window where a lone byte cannot reach it.
	for b := range 128 {
		check(string(rune(b)))
		check("abc" + string(rune(b)) + "xyz")
	}

	// Reserved device names in every casing, with suffixes, extensions, and
	// dots: the accepted set has to exclude every one of them.
	reserved := []string{
		"CON", "PRN", "AUX", "NUL",
		"CLOCK$", "CONFIG$", "SCREEN$", "$IDLE$",
		"$Mft", "$MftMirr", "$LogFile", "$Volume", "$AttrDef", "$Bitmap",
		"$Boot", "$BadClus", "$Secure", "$Upcase", "$Extend", "$Quota",
		"$ObjId", "$Reparse", "COM¹", "COM²", "COM³", "LPT¹", "LPT²", "LPT³",
	}
	for i := range 10 {
		reserved = append(reserved, fmt.Sprintf("COM%d", i), fmt.Sprintf("LPT%d", i))
	}
	for _, base := range reserved {
		variants := []string{base, strings.ToLower(base), strings.ToUpper(base)}
		if len(base) > 1 {
			variants = append(variants, strings.ToLower(base[:1])+strings.ToUpper(base[1:]))
		}
		for _, variant := range variants {
			check(variant)
			for _, affix := range []string{" ", ".", "..", ".txt", " .txt", "-1", "_", "x", "1234"} {
				check(variant + affix)
				check(affix + variant)
			}
		}
	}

	// Leading and trailing dots, spaces, and dashes around clean cores.
	for _, core := range []string{"skill", "MY_SKILL", "agent-007", "a1234"} {
		for _, affix := range []string{"", ".", "..", " ", "  ", "-", "--", ".-", " -. "} {
			check(affix + core)
			check(core + affix)
			check(affix + core + affix)
		}
	}

	// Non-ASCII and invalid UTF-8: Clean rewrites or replaces both.
	for _, s := range []string{
		"café-skill", "日本語skill", "skill-✗", strings.Repeat("é", 20),
		"\xff\xfe-skill", "skill\x00", "ＳＫＩＬＬ", "Ⅻ-skill", "skill\u00a0",
	} {
		check(s)
	}

	// Exact boundary expectations, so a predicate that silently widens or
	// narrows fails instead of only losing (or gaining) speed.
	for _, tc := range []struct {
		input string
		fast  bool
	}{
		{"abcd", false},
		{"abcde", true},
		{strings.Repeat("a", 255), true},
		{strings.Repeat("a", 256), false},
		{"CON", false},
		{"CON_", false},
		{"clock$", false},
		{"task.v1", false},
		{"café", false},
		{"MY_SKILL", true},
	} {
		if got := isTriviallyCleanPortableName(tc.input); got != tc.fast {
			t.Errorf("isTriviallyCleanPortableName(%q) = %v, want %v", tc.input, got, tc.fast)
		}
	}
}

func TestContainedResourceDestination(t *testing.T) {
	root := t.TempDir()

	// Valid destination stays within expected kind root
	dest, err := containedResourceDestination(root, KindSkill, "safe-skill")
	if err != nil {
		t.Fatalf("unexpected error for safe-skill: %v", err)
	}
	expectedKindRoot := filepath.Join(root, "skills")
	rel, err := filepath.Rel(expectedKindRoot, dest)
	if err != nil || rel != "safe-skill" {
		t.Errorf("dest = %q, want relative to %q to be %q", dest, expectedKindRoot, "safe-skill")
	}

	// Invalid name rejected before destination is formed
	traversals := []string{
		"../../outside",
		`..\..\outside`,
		"/outside",
		`C:\outside`,
		"CON",
	}
	for _, tr := range traversals {
		if _, err := containedResourceDestination(root, KindSkill, tr); err == nil {
			t.Errorf("containedResourceDestination(%q) should have failed", tr)
		}
	}

	// A relative root containing a parent component (e.g. --agents-dir ../shared/.agents)
	// must still resolve; securejoin rejects roots that contain "..".
	if _, err := containedResourceDestination(filepath.Join("..", "rel-root"), KindSkill, "rel-skill"); err != nil {
		t.Errorf("containedResourceDestination with relative root containing .. should succeed, got: %v", err)
	}
}

func TestContainedResourceDestinationRejectsSymlinkAncestor(t *testing.T) {
	root := t.TempDir()
	outsideDir := t.TempDir()

	// Create a symlink for the "skills" directory inside root pointing outside
	skillsLink := filepath.Join(root, "skills")
	if err := os.Symlink(outsideDir, skillsLink); err != nil {
		t.Skipf("symlink creation not supported: %v", err)
	}

	// Attempting to resolve a skill destination under this root must fail
	// because the "skills" ancestor inside root is an unexpected symlink
	_, err := containedResourceDestination(root, KindSkill, "target-skill")
	if err == nil {
		t.Fatal("expected error due to symlink ancestor, got nil")
	}
	if !strings.Contains(err.Error(), "symbolic link or reparse point") {
		t.Errorf("expected symlink ancestor error, got: %v", err)
	}
}

// TestContainedResourceDestinationRejectsJunctionAncestor guards the Windows
// case where a managed-root ancestor is a directory junction (reparse point).
// A junction is not reported as os.ModeSymlink, so it must be rejected by the
// non-directory check instead.
func TestContainedResourceDestinationRejectsJunctionAncestor(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("directory junctions are Windows-specific")
	}

	root := t.TempDir()
	outside := t.TempDir()
	junction := filepath.Join(root, "skills")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, outside).CombinedOutput(); err != nil {
		t.Skipf("could not create directory junction: %v (%s)", err, out)
	}

	_, err := containedResourceDestination(root, KindSkill, "evil")
	if err == nil {
		t.Fatal("expected error for junction ancestor, got nil")
	}
	if !strings.Contains(err.Error(), "symbolic link or reparse point") {
		t.Errorf("expected junction/reparse ancestor error, got: %v", err)
	}
}

func TestAddFlagRejectsUnsafeNames(t *testing.T) {
	invalidNames := []string{
		"../../outside",
		`..\..\outside`,
		"/absolute/path",
		`\absolute\path`,
		`C:\outside`,
		"C:outside",
		`\\server\share`,
		"//server/share",
		"CON",
		"con",
		"NUL",
		"AUX",
		"COM1",
		"skill with spaces ",
	}

	for _, name := range invalidNames {
		t.Run(name, func(t *testing.T) {
			setupTestAgentsDir(t)

			// `sage add` should reject before attempting any network or disk operations
			if _, _, err := runCLI(t, "add", "--name", name, "owner/repo"); err == nil {
				t.Errorf("add accepted invalid --name %q", name)
			}

			// `sage skills add` should also reject
			if _, _, err := runCLI(t, "skills", "add", "--name", name, "owner/repo"); err == nil {
				t.Errorf("skills add accepted invalid --name %q", name)
			}
		})
	}
}

func TestEscapesRel(t *testing.T) {
	sep := string(filepath.Separator)
	tests := []struct {
		rel  string
		want bool
	}{
		{rel: "..", want: true},
		{rel: ".." + sep + "foo", want: true},
		{rel: ".." + sep + "foo" + sep + "bar", want: true},
		{rel: ".", want: false},
		{rel: "foo", want: false},
		{rel: "foo" + sep + "bar", want: false},
		{rel: "..foo", want: false},
		{rel: "..foo" + sep + "bar", want: false},
	}

	for _, tt := range tests {
		got := escapesRel(tt.rel)
		if got != tt.want {
			t.Errorf("escapesRel(%q) = %v, want %v", tt.rel, got, tt.want)
		}
	}
}

func TestRemovalRejectsSymlinkAncestorAndPreservesTarget(t *testing.T) {
	agentsDir := setupTestAgentsDir(t)

	// Create an outside directory containing important files
	outsideDir := t.TempDir()
	canaryFile := filepath.Join(outsideDir, "important.txt")
	if err := os.WriteFile(canaryFile, []byte("preserve me"), 0644); err != nil {
		t.Fatal(err)
	}

	// Symlink .agents/skills -> outsideDir
	skillsDir := filepath.Join(agentsDir, "skills")
	if err := os.Symlink(outsideDir, skillsDir); err != nil {
		t.Skipf("symlink creation not supported: %v", err)
	}

	// Save a manifest containing a skill entry
	if err := os.WriteFile(filepath.Join(agentsDir, "sage.yaml"), []byte("skills:\n  - name: my-skill\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Removing the skill must fail due to the symlink ancestor inside .agents
	if _, _, err := runCLI(t, "skills", "remove", "my-skill"); err == nil {
		t.Fatal("expected skills remove to fail on symlink ancestor, got nil")
	}

	// Verify canary file in outside directory was not touched or deleted
	if content, err := os.ReadFile(canaryFile); err != nil || string(content) != "preserve me" {
		t.Errorf("outside canary file was mutated or deleted! err = %v, content = %q", err, content)
	}
}

func TestInvalidManifestEntriesFailWithoutMutatingFiles(t *testing.T) {
	agentsDir := setupTestAgentsDir(t)

	// Write an invalid manifest with path traversal
	manifestContent := `skills:
  - name: ../../outside
    repo: https://example.com/repo
`
	manifestPath := filepath.Join(agentsDir, "sage.yaml")
	if err := os.WriteFile(manifestPath, []byte(manifestContent), 0644); err != nil {
		t.Fatal(err)
	}

	// LoadConfig must reject the manifest
	cfg, err := LoadConfig(agentsDir)
	if err == nil {
		t.Fatalf("LoadConfig succeeded on invalid manifest, got: %+v", cfg)
	}

	// sync must also fail on the invalid manifest without creating any skill files
	if _, _, err = runCLI(t, "sync"); err == nil {
		t.Fatal("sync succeeded on invalid manifest")
	}

	// Verify no "skills" directory or files were created
	entries, _ := os.ReadDir(agentsDir)
	for _, e := range entries {
		if e.Name() != "sage.yaml" {
			t.Errorf("unexpected file/directory created after failed sync: %s", e.Name())
		}
	}
}

func TestTwoNamesSanitizeOrCaseFoldRejected(t *testing.T) {
	testCases := []struct {
		name     string
		manifest string
	}{
		{
			name: "case-folding collision",
			manifest: `skills:
  - name: my-skill
    repo: https://example.com/repo1
  - name: My-Skill
    repo: https://example.com/repo2
`,
		},
		{
			name: "uppercase and lowercase reserved",
			manifest: `skills:
  - name: CON_
    repo: https://example.com/repo1
  - name: con_
    repo: https://example.com/repo2
`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "sage.yaml"), []byte(tc.manifest), 0644); err != nil {
				t.Fatal(err)
			}

			_, err := LoadConfig(dir)
			if err == nil {
				t.Errorf("LoadConfig accepted manifest with colliding names (%s)", tc.name)
			}
		})
	}

	// Also test Config.AddSkill runtime collision rejection
	t.Run("AddSkill collision rejection", func(t *testing.T) {
		cfg := &Config{}
		if err := cfg.AddSkill(Resource{Name: "my-skill"}); err != nil {
			t.Fatalf("AddSkill failed for first skill: %v", err)
		}

		// Exact match should update (not collide)
		if err := cfg.AddSkill(Resource{Name: "my-skill", Ref: "v2"}); err != nil {
			t.Fatalf("AddSkill failed on exact same name update: %v", err)
		}
		if len(cfg.Skills) != 1 || cfg.Skills[0].Ref != "v2" {
			t.Errorf("expected 1 skill with ref v2, got: %+v", cfg.Skills)
		}

		// Case-fold collision must be rejected
		if err := cfg.AddSkill(Resource{Name: "My-Skill"}); err == nil {
			t.Error("AddSkill accepted case-folding collision 'My-Skill'")
		}

		// Sanitization collision must be rejected
		if err := cfg.AddSkill(Resource{Name: "my-skill."}); err == nil {
			t.Error("AddSkill accepted sanitization collision 'my-skill.'")
		}
	})
}

// TestRemoveCommandsSkipDeletionForInvalidStoredName covers the command-boundary
// guard in every remove command: a stored manifest name that is not a valid
// portable resource name is removed from the manifest but must never reach
// destination construction, so nothing outside the managed root is deleted.
func TestRemoveCommandsSkipDeletionForInvalidStoredName(t *testing.T) {
	agentsDir := setupTestAgentsDir(t)

	// Canary at the path a `../outside` traversal would resolve to from the
	// skills directory inside the managed root.
	canaryDir := filepath.Join(agentsDir, "outside")
	if err := os.MkdirAll(canaryDir, 0755); err != nil {
		t.Fatal(err)
	}
	canary := filepath.Join(canaryDir, "canary.txt")
	if err := os.WriteFile(canary, []byte("do not delete"), 0644); err != nil {
		t.Fatal(err)
	}

	entry := "  - name: \"../outside\"\n    repo: https://example.com/x\n    path: .\n"
	manifest := "skills:\n" + entry + "agents:\n" + entry + "tasks:\n" + entry + "memories:\n" + entry
	if err := os.WriteFile(filepath.Join(agentsDir, "sage.yaml"), []byte(manifest), 0644); err != nil {
		t.Fatal(err)
	}

	for _, kind := range []string{"skills", "agents", "tasks", "memories"} {
		t.Run(kind, func(t *testing.T) {
			if _, _, err := runCLI(t, kind, "remove", "../outside"); err != nil {
				t.Fatalf("%s remove failed for invalid stored name: %v", kind, err)
			}
		})
	}

	if _, err := os.Stat(canary); err != nil {
		t.Fatalf("file outside the managed root was deleted: %v", err)
	}
}

// TestMemoriesRemoveDeletesDotMdVariant covers the legacy layout where a memory
// is stored only as <name>.md: the managed-destination guard must still find and
// delete it.
func TestMemoriesRemoveDeletesDotMdVariant(t *testing.T) {
	agentsDir := setupTestAgentsDir(t)

	memFile := filepath.Join(agentsDir, "memories", "user-prefs.md")
	if err := os.MkdirAll(filepath.Dir(memFile), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(memFile, []byte("prefs"), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{Memories: []Resource{{Name: "user-prefs", Repo: "https://example.com/x", Path: "prefs.md"}}}
	if err := cfg.Save(agentsDir); err != nil {
		t.Fatal(err)
	}

	if _, _, err := runCLI(t, "memories", "remove", "user-prefs"); err != nil {
		t.Fatalf("memory remove failed: %v", err)
	}
	if _, err := os.Lstat(memFile); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be removed (err=%v)", memFile, err)
	}
}

// TestMemoriesRemoveKeepsUserAuthoredDotMdCompanion covers the inverse layout: a
// local memory whose base path is a Sage symlink may sit beside a real,
// user-authored <name>.md, which removal must not delete.
func TestMemoriesRemoveKeepsUserAuthoredDotMdCompanion(t *testing.T) {
	agentsDir := setupTestAgentsDir(t)

	// Sage-owned symlink at memories/<name> pointing at the local source file.
	source := t.TempDir()
	sourceFile := filepath.Join(source, "prefs")
	if err := os.WriteFile(sourceFile, []byte("source prefs"), 0644); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(agentsDir, "memories", "user-prefs")
	if err := os.MkdirAll(filepath.Dir(base), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sourceFile, base); err != nil {
		t.Skipf("symlink creation not supported: %v", err)
	}

	// User-authored real file beside it, not created by Sage.
	companion := base + ".md"
	if err := os.WriteFile(companion, []byte("user notes"), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{Memories: []Resource{{Name: "user-prefs", LocalPath: source, Path: "prefs"}}}
	if err := cfg.Save(agentsDir); err != nil {
		t.Fatal(err)
	}

	if _, _, err := runCLI(t, "memories", "remove", "user-prefs"); err != nil {
		t.Fatalf("memory remove failed: %v", err)
	}
	if _, err := os.Lstat(companion); err != nil {
		t.Fatalf("removal deleted the user-authored companion: %v", err)
	}
	if _, err := os.Lstat(base); !os.IsNotExist(err) {
		t.Fatalf("expected the Sage-managed symlink to be removed (err=%v)", err)
	}
}
