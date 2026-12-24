package cmd

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestSanitizeSkillManifestName(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
		ok    bool
	}{
		{name: "valid stays unchanged", input: "design-system", want: "design-system", ok: true},
		{name: "valid leading dot stays unchanged", input: ".net", want: ".net", ok: true},
		{name: "valid trailing dot stays unchanged", input: "go.", want: "go.", ok: true},
		{name: "valid repeated spaces stay unchanged", input: "two  spaces", want: "two  spaces", ok: true},
		{name: "valid repeated hyphens stay unchanged", input: "double--dash", want: "double--dash", ok: true},
		{name: "colon becomes dash", input: "ckm:design", want: "ckm-design", ok: true},
		{name: "multiple invalid characters collapse", input: "react:/components", want: "react-components", ok: true},
		{name: "all invalid becomes empty", input: ":::", want: "", ok: false},
		{name: "unicode accented letters unchanged", input: "café-skill", want: "café-skill", ok: true},
		{name: "cjk characters unchanged", input: "中文技能", want: "中文技能", ok: true},
		{name: "unicode invalid separator repaired", input: "café:skill", want: "café-skill", ok: true},
		{name: "cjk invalid separator repaired", input: "中文:技能", want: "中文-技能", ok: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := sanitizeSkillManifestName(tt.input)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("sanitizeSkillManifestName(%q) = (%q, %v), want (%q, %v)", tt.input, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestSanitizeSkillManifestNameNFD(t *testing.T) {
	// NFD: "café" where 'é' is decomposed into 'e' + U+0301 (combining acute accent)
	nfdCafe := "cafe\u0301-skill"
	got, ok := sanitizeSkillManifestName(nfdCafe)
	if !ok || got != nfdCafe {
		t.Fatalf("sanitizeSkillManifestName(%q) = (%q, %v), want (%q, true)", nfdCafe, got, ok, nfdCafe)
	}

	// NFD: "naïve" where 'ï' is decomposed into 'i' + U+0308 (combining diaeresis)
	nfdNaive := "nai\u0308ve-skill"
	got, ok = sanitizeSkillManifestName(nfdNaive)
	if !ok || got != nfdNaive {
		t.Fatalf("sanitizeSkillManifestName(%q) = (%q, %v), want (%q, true)", nfdNaive, got, ok, nfdNaive)
	}
}

func TestParseSkillManifestNameRejectsBlockScalar(t *testing.T) {
	tests := []struct {
		name        string
		frontmatter string
	}{
		{
			name:        "literal style",
			frontmatter: "name: |\n  ckm:design\nmetadata:\n  author: claudekit\n",
		},
		{
			name:        "folded style",
			frontmatter: "name: >-\n  ckm:design\nmetadata:\n  author: claudekit\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, _, err := parseSkillManifestName(tt.frontmatter)
			if err == nil {
				t.Fatal("expected parseSkillManifestName error, got nil")
			}
			if !strings.Contains(err.Error(), "single-line scalar") {
				t.Fatalf("error = %q, want substring %q", err.Error(), "single-line scalar")
			}
		})
	}
}

func TestParseSkillManifestNameRejectsMultiLinePlainScalar(t *testing.T) {
	input := "name: ckm:design\n  more:stuff\nmetadata:\n  author: claudekit\n"
	_, _, _, err := parseSkillManifestName(input)
	if err == nil {
		t.Fatal("expected parseSkillManifestName error, got nil")
	}
	if !strings.Contains(err.Error(), "single-line scalar") {
		t.Fatalf("error = %q, want substring %q", err.Error(), "single-line scalar")
	}
}

func TestRewriteSkillManifestNameRejectsMultiLinePlainScalar(t *testing.T) {
	input := "---\nname: ckm:design\n  more:stuff\n---\nbody\n"
	_, _, err := rewriteSkillManifestName([]byte(input))
	if err == nil {
		t.Fatal("expected rewriteSkillManifestName error, got nil")
	}
	if !strings.Contains(err.Error(), "single-line scalar") {
		t.Fatalf("error = %q, want substring %q", err.Error(), "single-line scalar")
	}
}

func TestRewriteSkillManifestName(t *testing.T) {
	input := "---\nname: ckm:design\nmetadata:\n  author: claudekit\n---\n\n# Design\n"
	got, repair, err := rewriteSkillManifestName([]byte(input))
	if err != nil {
		t.Fatalf("rewriteSkillManifestName: %v", err)
	}
	if !repair.Applied {
		t.Fatal("expected repair to be applied")
	}
	if repair.OriginalName != "ckm:design" || repair.SanitizedName != "ckm-design" {
		t.Fatalf("unexpected repair: %#v", repair)
	}
	want := "---\nname: ckm-design\nmetadata:\n  author: claudekit\n---\n\n# Design\n"
	if string(got) != want {
		t.Fatalf("rewritten manifest = %q, want %q", string(got), want)
	}
}

func TestRewriteSkillManifestNameCRLF(t *testing.T) {
	input := "---\r\nname: ckm:design\r\nmetadata:\r\n  author: claudekit\r\n---\r\n\r\n# Design\r\n"
	got, repair, err := rewriteSkillManifestName([]byte(input))
	if err != nil {
		t.Fatalf("rewriteSkillManifestName: %v", err)
	}
	if !repair.Applied {
		t.Fatal("expected repair to be applied")
	}
	want := "---\r\nname: ckm-design\r\nmetadata:\r\n  author: claudekit\r\n---\r\n\r\n# Design\r\n"
	if string(got) != want {
		t.Fatalf("rewritten manifest = %q, want %q", string(got), want)
	}
}

func TestRewriteSkillManifestNameBOMLF(t *testing.T) {
	input := "\uFEFF---\nname: ckm:design\nmetadata:\n  author: claudekit\n---\n\n# Design\n"
	got, repair, err := rewriteSkillManifestName([]byte(input))
	if err != nil {
		t.Fatalf("rewriteSkillManifestName: %v", err)
	}
	if !repair.Applied {
		t.Fatal("expected repair to be applied")
	}
	want := "\uFEFF---\nname: ckm-design\nmetadata:\n  author: claudekit\n---\n\n# Design\n"
	if string(got) != want {
		t.Fatalf("rewritten manifest = %q, want %q", string(got), want)
	}
}

func TestRewriteSkillManifestNameBOMCRLF(t *testing.T) {
	input := "\uFEFF---\r\nname: ckm:design\r\nmetadata:\r\n  author: claudekit\r\n---\r\n\r\n# Design\r\n"
	got, repair, err := rewriteSkillManifestName([]byte(input))
	if err != nil {
		t.Fatalf("rewriteSkillManifestName: %v", err)
	}
	if !repair.Applied {
		t.Fatal("expected repair to be applied")
	}
	want := "\uFEFF---\r\nname: ckm-design\r\nmetadata:\r\n  author: claudekit\r\n---\r\n\r\n# Design\r\n"
	if string(got) != want {
		t.Fatalf("rewritten manifest = %q, want %q", string(got), want)
	}
}

func TestRewriteSkillManifestNameQuotedValidUnchanged(t *testing.T) {
	input := "---\nname: \"valid name\"\nmetadata:\n  author: claudekit\n---\n"
	got, repair, err := rewriteSkillManifestName([]byte(input))
	if err != nil {
		t.Fatalf("rewriteSkillManifestName: %v", err)
	}
	if repair.Applied {
		t.Fatalf("expected no repair, got %#v", repair)
	}
	if string(got) != input {
		t.Fatalf("rewritten manifest = %q, want unchanged %q", string(got), input)
	}
}

func TestRewriteSkillManifestNamePreservesInlineComment(t *testing.T) {
	input := "---\nname: ckm:design # keep comment\nmetadata:\n  author: claudekit\n---\n"
	got, repair, err := rewriteSkillManifestName([]byte(input))
	if err != nil {
		t.Fatalf("rewriteSkillManifestName: %v", err)
	}
	if !repair.Applied {
		t.Fatal("expected repair to be applied")
	}
	want := "---\nname: ckm-design # keep comment\nmetadata:\n  author: claudekit\n---\n"
	if string(got) != want {
		t.Fatalf("rewritten manifest = %q, want %q", string(got), want)
	}
}

func TestRewriteSkillManifestNamePreservesQuoteStyleWhenRewriting(t *testing.T) {
	input := "---\nname: \"ckm:design\"\nmetadata:\n  author: claudekit\n---\n"
	got, repair, err := rewriteSkillManifestName([]byte(input))
	if err != nil {
		t.Fatalf("rewriteSkillManifestName: %v", err)
	}
	if !repair.Applied {
		t.Fatal("expected repair to be applied")
	}
	want := "---\nname: \"ckm-design\"\nmetadata:\n  author: claudekit\n---\n"
	if string(got) != want {
		t.Fatalf("rewritten manifest = %q, want %q", string(got), want)
	}
}

func TestRewriteSkillManifestNameDoubleQuotedKey(t *testing.T) {
	input := "---\n\"name\": ckm:design\nmetadata:\n  author: claudekit\n---\n"
	got, repair, err := rewriteSkillManifestName([]byte(input))
	if err != nil {
		t.Fatalf("rewriteSkillManifestName: %v", err)
	}
	if !repair.Applied {
		t.Fatal("expected repair to be applied")
	}
	want := "---\n\"name\": ckm-design\nmetadata:\n  author: claudekit\n---\n"
	if string(got) != want {
		t.Fatalf("rewritten manifest = %q, want %q", string(got), want)
	}
}

func TestRewriteSkillManifestNameDoubleQuotedTrailingBackslash(t *testing.T) {
	input := "---\nname: \"ckm:design\\\\\"\nmetadata:\n  author: claudekit\n---\n"
	got, repair, err := rewriteSkillManifestName([]byte(input))
	if err != nil {
		t.Fatalf("rewriteSkillManifestName: %v", err)
	}
	if !repair.Applied {
		t.Fatal("expected repair to be applied")
	}
	want := "---\nname: \"ckm-design\"\nmetadata:\n  author: claudekit\n---\n"
	if string(got) != want {
		t.Fatalf("rewritten manifest = %q, want %q", string(got), want)
	}
}

func TestRewriteSkillManifestNameEOFClosingDelimiterLF(t *testing.T) {
	input := "---\nname: ckm:design\nmetadata:\n  author: claudekit\n---"
	got, repair, err := rewriteSkillManifestName([]byte(input))
	if err != nil {
		t.Fatalf("rewriteSkillManifestName: %v", err)
	}
	if !repair.Applied {
		t.Fatal("expected repair to be applied")
	}
	want := "---\nname: ckm-design\nmetadata:\n  author: claudekit\n---"
	if string(got) != want {
		t.Fatalf("rewritten manifest = %q, want %q", string(got), want)
	}
}

func TestRewriteSkillManifestNameEOFClosingDelimiterCRLF(t *testing.T) {
	input := "---\r\nname: ckm:design\r\nmetadata:\r\n  author: claudekit\r\n---"
	got, repair, err := rewriteSkillManifestName([]byte(input))
	if err != nil {
		t.Fatalf("rewriteSkillManifestName: %v", err)
	}
	if !repair.Applied {
		t.Fatal("expected repair to be applied")
	}
	want := "---\r\nname: ckm-design\r\nmetadata:\r\n  author: claudekit\r\n---"
	if string(got) != want {
		t.Fatalf("rewritten manifest = %q, want %q", string(got), want)
	}
}

func TestSyncResourceFromDirRepairsInvalidSkillManifestName(t *testing.T) {
	tmpDir := t.TempDir()
	agentsDir := t.TempDir()

	srcDir := filepath.Join(tmpDir, "remote-skill")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	input := "---\nname: ckm:design\nmetadata:\n  author: claudekit\n---\n\n# Design\n"
	if err := os.WriteFile(filepath.Join(srcDir, "SKILL.md"), []byte(input), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var errBuf bytes.Buffer
	txns, err := syncResourceFromDirContext(t.Context(), agentsDir, KindSkill, tmpDir, Resource{
		Name: "design",
		Path: "remote-skill",
	}, &errBuf)
	if err != nil {
		t.Fatalf("syncResourceFromDir: %v", err)
	}
	output := errBuf.String()
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	manifestPath := filepath.Join(agentsDir, "skills", "design", "SKILL.md")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	got := string(data)
	if strings.Contains(got, "name: ckm:design") {
		t.Fatalf("manifest name was not repaired: %q", got)
	}
	if !strings.Contains(got, "name: ckm-design") {
		t.Fatalf("manifest missing repaired name: %q", got)
	}
	if !strings.Contains(output, `repaired skill manifest name "ckm:design" -> "ckm-design"`) {
		t.Fatalf("unexpected output: %q", output)
	}
}

func TestSyncResourceFromDirRepairsBOMPrefixedSkillManifestName(t *testing.T) {
	tmpDir := t.TempDir()
	agentsDir := t.TempDir()

	srcDir := filepath.Join(tmpDir, "remote-skill")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	input := "\uFEFF---\nname: ckm:design\nmetadata:\n  author: claudekit\n---\n\n# Design\n"
	if err := os.WriteFile(filepath.Join(srcDir, "SKILL.md"), []byte(input), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var errBuf bytes.Buffer
	txns, err := syncResourceFromDirContext(t.Context(), agentsDir, KindSkill, tmpDir, Resource{
		Name: "design",
		Path: "remote-skill",
	}, &errBuf)
	if err != nil {
		t.Fatalf("syncResourceFromDir: %v", err)
	}
	output := errBuf.String()
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	manifestPath := filepath.Join(agentsDir, "skills", "design", "SKILL.md")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	got := string(data)
	if !strings.HasPrefix(got, "\uFEFF---\n") {
		t.Fatalf("expected installed manifest to preserve BOM, got %q", got)
	}
	if strings.Contains(got, "name: ckm:design") {
		t.Fatalf("manifest name was not repaired: %q", got)
	}
	if !strings.Contains(got, "name: ckm-design") {
		t.Fatalf("manifest missing repaired name: %q", got)
	}
	if !strings.Contains(output, `repaired skill manifest name "ckm:design" -> "ckm-design"`) {
		t.Fatalf("unexpected output: %q", output)
	}
}

func TestSyncResourceFromDirRepairsQuotedSkillManifestNameKey(t *testing.T) {
	tmpDir := t.TempDir()
	agentsDir := t.TempDir()

	srcDir := filepath.Join(tmpDir, "remote-skill")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	input := "---\n\"name\": ckm:design\nmetadata:\n  author: claudekit\n---\n\n# Design\n"
	if err := os.WriteFile(filepath.Join(srcDir, "SKILL.md"), []byte(input), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var errBuf bytes.Buffer
	txns, err := syncResourceFromDirContext(t.Context(), agentsDir, KindSkill, tmpDir, Resource{
		Name: "design",
		Path: "remote-skill",
	}, &errBuf)
	if err != nil {
		t.Fatalf("syncResourceFromDir: %v", err)
	}
	output := errBuf.String()
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	manifestPath := filepath.Join(agentsDir, "skills", "design", "SKILL.md")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	got := string(data)
	if strings.Contains(got, "\"name\": ckm:design") {
		t.Fatalf("manifest name was not repaired: %q", got)
	}
	if !strings.Contains(got, "\"name\": ckm-design") {
		t.Fatalf("manifest missing repaired name: %q", got)
	}
	if !strings.Contains(output, `repaired skill manifest name "ckm:design" -> "ckm-design"`) {
		t.Fatalf("unexpected output: %q", output)
	}
}

func TestSyncResourceFromDirKeepsExistingSkillWhenRepairFails(t *testing.T) {
	tests := []struct {
		name           string
		manifest       string
		wantErrContain string
	}{
		{
			name:           "missing frontmatter",
			manifest:       "# Design\n",
			wantErrContain: "missing YAML frontmatter",
		},
		{
			name:           "missing name",
			manifest:       "---\nmetadata:\n  author: claudekit\n---\n\n# Design\n",
			wantErrContain: "does not define name",
		},
		{
			name:           "sanitizes to empty",
			manifest:       "---\nname: ':::'\nmetadata:\n  author: claudekit\n---\n\n# Design\n",
			wantErrContain: "cannot be sanitized",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			agentsDir := t.TempDir()

			srcDir := filepath.Join(tmpDir, "remote-skill")
			if err := os.MkdirAll(srcDir, 0755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := os.WriteFile(filepath.Join(srcDir, "SKILL.md"), []byte(tt.manifest), 0644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}

			destDir := filepath.Join(agentsDir, "skills", "design")
			if err := os.MkdirAll(destDir, 0755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			const existingManifest = "---\nname: existing-skill\n---\n"
			if err := os.WriteFile(filepath.Join(destDir, "SKILL.md"), []byte(existingManifest), 0644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}

			output := captureStdout(t, func() {
				_, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, Resource{
					Name: "design",
					Path: "remote-skill",
				})
				if err == nil {
					t.Fatal("expected syncResourceFromDir error, got nil")
				}
				if !strings.Contains(err.Error(), tt.wantErrContain) {
					t.Fatalf("error = %q, want substring %q", err.Error(), tt.wantErrContain)
				}
			})

			data, err := os.ReadFile(filepath.Join(destDir, "SKILL.md"))
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			if string(data) != existingManifest {
				t.Fatalf("existing manifest changed: %q", string(data))
			}
			if output != "" {
				t.Fatalf("unexpected output: %q", output)
			}

			entries, err := os.ReadDir(filepath.Join(agentsDir, "skills"))
			if err != nil {
				t.Fatalf("ReadDir: %v", err)
			}
			var names []string
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			if got, want := fmt.Sprint(names), "[design]"; got != want {
				t.Fatalf("skills dir entries = %s, want %s", got, want)
			}
		})
	}
}

func TestSyncLocalResourceKeepsValidSkillSymlink(t *testing.T) {
	srcRoot := t.TempDir()
	agentsDir := t.TempDir()

	srcDir := filepath.Join(srcRoot, "valid-skill")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	const validManifest = "---\nname: valid-skill\n---\n# Valid\n"
	if err := os.WriteFile(filepath.Join(srcDir, "SKILL.md"), []byte(validManifest), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	output := captureStdout(t, func() {
		txns, err := syncLocalResource(agentsDir, KindSkill, Resource{
			Name:      "valid-skill",
			LocalPath: srcRoot,
			Path:      "valid-skill",
		})
		if err != nil {
			t.Fatalf("syncLocalResource: %v", err)
		}
		if err := commitAll(txns); err != nil {
			t.Fatalf("commitAll: %v", err)
		}
	})

	installed := filepath.Join(agentsDir, "skills", "valid-skill")
	fi, err := os.Lstat(installed)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("expected valid local skill to remain a symlink")
	}
	if output != "" {
		t.Fatalf("unexpected output for valid skill: %q", output)
	}
}

func TestSyncLocalResourceKeepsSymlinkForValidSkillManifestName(t *testing.T) {
	srcRoot := t.TempDir()
	mkFile(t, srcRoot, "valid/SKILL.md", "---\nname: valid-skill\n---\n")

	agentsDir := t.TempDir()
	r := Resource{Name: "valid", LocalPath: srcRoot, Path: "valid"}
	txns, err := syncLocalResource(agentsDir, KindSkill, r)
	if err != nil {
		t.Fatalf("syncLocalResource: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	fi, err := os.Lstat(filepath.Join(agentsDir, "skills", "valid"))
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("expected symlink for valid local skill")
	}
}

func TestSyncResourceFromDirInstallsMarkerlessSkillDirectory(t *testing.T) {
	tmpDir := t.TempDir()
	agentsDir := t.TempDir()

	srcDir := filepath.Join(tmpDir, "my-skill")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "prompt.md"), []byte("prompt"), 0644); err != nil {
		t.Fatalf("WriteFile prompt: %v", err)
	}

	txns, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, Resource{Name: "my-skill", Path: "my-skill"})
	if err != nil {
		t.Fatalf("syncResourceFromDir: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	installed := filepath.Join(agentsDir, "skills", "my-skill")
	fi, err := os.Lstat(installed)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	if !fi.IsDir() {
		t.Fatal("expected markerless skill to install as a directory")
	}
}

func TestRepairCopiedSkillManifestErrorsWhenStageLosesSourceManifest(t *testing.T) {
	stageDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stageDir, "prompt.md"), []byte("prompt"), 0644); err != nil {
		t.Fatalf("WriteFile prompt: %v", err)
	}

	_, err := repairCopiedSkillManifest(stageDir, true)
	if err == nil {
		t.Fatal("expected error when source had manifest but staged copy lost it, got nil")
	}
	if !strings.Contains(err.Error(), "skill manifest missing from staged copy") {
		t.Fatalf("error = %q, want substring %q", err.Error(), "skill manifest missing from staged copy")
	}
}

func TestSyncLocalResourceMirrorsAndRepairsInvalidSkill(t *testing.T) {
	srcRoot := t.TempDir()
	agentsDir := t.TempDir()

	srcDir := filepath.Join(srcRoot, "local-skill")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	const sourceManifest = "---\nname: ckm:design\nmetadata:\n  author: claudekit\n---\n\n# Design\n"
	if err := os.WriteFile(filepath.Join(srcDir, "SKILL.md"), []byte(sourceManifest), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "prompt.md"), []byte("prompt"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var errBuf bytes.Buffer
	txns, err := syncLocalResourceContext(t.Context(), agentsDir, KindSkill, Resource{
		Name:      "design",
		LocalPath: srcRoot,
		Path:      "local-skill",
	}, &errBuf, nil)
	if err != nil {
		t.Fatalf("syncLocalResource: %v", err)
	}
	output := errBuf.String()
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	installed := filepath.Join(agentsDir, "skills", "design")
	fi, err := os.Lstat(installed)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatal("expected invalid local skill to be mirrored instead of symlinked")
	}
	if !fi.IsDir() {
		t.Fatal("expected mirrored local skill to install as a directory")
	}

	installedManifest, err := os.ReadFile(filepath.Join(installed, "SKILL.md"))
	if err != nil {
		t.Fatalf("ReadFile installed manifest: %v", err)
	}
	if strings.Contains(string(installedManifest), "name: ckm:design") {
		t.Fatalf("installed manifest was not repaired: %q", string(installedManifest))
	}
	if !strings.Contains(string(installedManifest), "name: ckm-design") {
		t.Fatalf("installed manifest missing repaired name: %q", string(installedManifest))
	}

	sourceData, err := os.ReadFile(filepath.Join(srcDir, "SKILL.md"))
	if err != nil {
		t.Fatalf("ReadFile source manifest: %v", err)
	}
	if string(sourceData) != sourceManifest {
		t.Fatalf("source manifest changed: %q", string(sourceData))
	}

	if !strings.Contains(output, `repaired skill manifest name "ckm:design" -> "ckm-design"`) {
		t.Fatalf("unexpected output: %q", output)
	}
}

func TestSyncLocalResourceUsesMirrorForInvalidSkillManifestName(t *testing.T) {
	srcRoot := t.TempDir()
	mkFile(t, srcRoot, "design/SKILL.md", "---\nname: ckm:design\n---\n")
	mkFile(t, srcRoot, "design/prompt.md", "prompt")

	agentsDir := t.TempDir()
	r := Resource{Name: "design", LocalPath: srcRoot, Path: "design"}
	txns, err := syncLocalResource(agentsDir, KindSkill, r)
	if err != nil {
		t.Fatalf("syncLocalResource: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	dest := filepath.Join(agentsDir, "skills", "design")
	fi, err := os.Lstat(dest)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatal("expected mirrored directory for invalid local skill")
	}

	data, err := os.ReadFile(filepath.Join(dest, "SKILL.md"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.Contains(string(data), "name: ckm-design") {
		t.Fatalf("expected sanitized manifest, got %s", data)
	}
}

func TestSyncLocalResourceConvertsSageManagedMirroredSkillInstallBackToSymlink(t *testing.T) {
	srcRoot := t.TempDir()
	agentsDir := t.TempDir()

	srcDir := filepath.Join(srcRoot, "local-skill")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "prompt.md"), []byte("prompt"), 0644); err != nil {
		t.Fatalf("WriteFile prompt: %v", err)
	}
	const invalidManifest = "---\nname: ckm:design\n---\n"
	if err := os.WriteFile(filepath.Join(srcDir, "SKILL.md"), []byte(invalidManifest), 0644); err != nil {
		t.Fatalf("WriteFile invalid manifest: %v", err)
	}

	resource := Resource{
		Name:      "design",
		LocalPath: srcRoot,
		Path:      "local-skill",
	}
	txns, err := syncLocalResource(agentsDir, KindSkill, resource)
	if err != nil {
		t.Fatalf("syncLocalResource invalid manifest: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	installed := filepath.Join(agentsDir, "skills", "design")
	fi, err := os.Lstat(installed)
	if err != nil {
		t.Fatalf("Lstat mirrored install: %v", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatal("expected repaired install to be mirrored before source manifest is fixed")
	}
	managed, err := hasLocalMirroredSkillInstallMarker(installed, filepath.Join(srcRoot, "local-skill"))
	if err != nil {
		t.Fatalf("hasLocalMirroredSkillInstallMarker: %v", err)
	}
	if !managed {
		t.Fatal("expected mirrored install to be marked as Sage-managed")
	}

	const validManifest = "---\nname: design\n---\n"
	if err := os.WriteFile(filepath.Join(srcDir, "SKILL.md"), []byte(validManifest), 0644); err != nil {
		t.Fatalf("WriteFile valid manifest: %v", err)
	}

	txns, err = syncLocalResource(agentsDir, KindSkill, resource)
	if err != nil {
		t.Fatalf("syncLocalResource valid manifest: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	fi, err = os.Lstat(installed)
	if err != nil {
		t.Fatalf("Lstat replaced install: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("expected mirrored install to be replaced by a symlink after source manifest is fixed")
	}
	target, err := os.Readlink(installed)
	if err != nil {
		t.Fatalf("Readlink: %v", err)
	}
	if want := filepath.Join(srcRoot, "local-skill"); target != want {
		t.Fatalf("symlink target = %q, want %q", target, want)
	}
}

func TestSyncLocalResourceDoesNotReplaceUnrelatedRealSkillDirectory(t *testing.T) {
	srcRoot := t.TempDir()
	agentsDir := t.TempDir()

	srcDir := filepath.Join(srcRoot, "local-skill")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("MkdirAll source: %v", err)
	}
	const validManifest = "---\nname: design\n---\n"
	if err := os.WriteFile(filepath.Join(srcDir, "SKILL.md"), []byte(validManifest), 0644); err != nil {
		t.Fatalf("WriteFile source manifest: %v", err)
	}

	installed := filepath.Join(agentsDir, "skills", "design")
	if err := os.MkdirAll(installed, 0755); err != nil {
		t.Fatalf("MkdirAll installed: %v", err)
	}
	const unrelatedManifest = "---\nname: custom-design\n---\n"
	if err := os.WriteFile(filepath.Join(installed, "SKILL.md"), []byte(unrelatedManifest), 0644); err != nil {
		t.Fatalf("WriteFile installed manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(installed, "notes.txt"), []byte("keep me"), 0644); err != nil {
		t.Fatalf("WriteFile installed notes: %v", err)
	}

	_, err := syncLocalResource(agentsDir, KindSkill, Resource{
		Name:      "design",
		LocalPath: srcRoot,
		Path:      "local-skill",
	})
	if err == nil {
		t.Fatal("expected syncLocalResource error, got nil")
	}
	if !strings.Contains(err.Error(), "already exists as a real file/directory") {
		t.Fatalf("error = %q, want substring %q", err.Error(), "already exists as a real file/directory")
	}

	fi, statErr := os.Lstat(installed)
	if statErr != nil {
		t.Fatalf("Lstat installed: %v", statErr)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatal("expected unrelated real directory to remain a directory")
	}

	gotManifest, readErr := os.ReadFile(filepath.Join(installed, "SKILL.md"))
	if readErr != nil {
		t.Fatalf("ReadFile installed manifest: %v", readErr)
	}
	if string(gotManifest) != unrelatedManifest {
		t.Fatalf("installed manifest changed: got %q want %q", string(gotManifest), unrelatedManifest)
	}
}

func TestSyncLocalResourceKeepsMirroredSkillWhenSymlinkTransitionFails(t *testing.T) {
	srcRoot := t.TempDir()
	agentsDir := t.TempDir()

	srcDir := filepath.Join(srcRoot, "local-skill")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "prompt.md"), []byte("prompt"), 0644); err != nil {
		t.Fatalf("WriteFile prompt: %v", err)
	}

	const invalidManifest = "---\nname: ckm:design\n---\n"
	if err := os.WriteFile(filepath.Join(srcDir, "SKILL.md"), []byte(invalidManifest), 0644); err != nil {
		t.Fatalf("WriteFile invalid manifest: %v", err)
	}

	resource := Resource{
		Name:      "design",
		LocalPath: srcRoot,
		Path:      "local-skill",
	}
	txns, err := syncLocalResource(agentsDir, KindSkill, resource)
	if err != nil {
		t.Fatalf("syncLocalResource invalid manifest: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	installed := filepath.Join(agentsDir, "skills", "design")
	beforeManifest, err := os.ReadFile(filepath.Join(installed, "SKILL.md"))
	if err != nil {
		t.Fatalf("ReadFile mirrored manifest: %v", err)
	}

	const validManifest = "---\nname: design\n---\n"
	if err := os.WriteFile(filepath.Join(srcDir, "SKILL.md"), []byte(validManifest), 0644); err != nil {
		t.Fatalf("WriteFile valid manifest: %v", err)
	}

	oldSymlinkFn := symlinkFn
	symlinkFn = func(_, _ string) error {
		return errors.New("simulated symlink failure")
	}
	defer func() {
		symlinkFn = oldSymlinkFn
	}()

	_, err = syncLocalResource(agentsDir, KindSkill, resource)
	if err == nil {
		t.Fatal("expected syncLocalResource error, got nil")
	}
	if !strings.Contains(err.Error(), "creating staged symlink") {
		t.Fatalf("error = %q, want substring %q", err.Error(), "creating staged symlink")
	}

	fi, err := os.Lstat(installed)
	if err != nil {
		t.Fatalf("Lstat mirrored install after failure: %v", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatal("expected mirrored install to remain a directory after symlink failure")
	}

	afterManifest, err := os.ReadFile(filepath.Join(installed, "SKILL.md"))
	if err != nil {
		t.Fatalf("ReadFile mirrored manifest after failure: %v", err)
	}
	if string(afterManifest) != string(beforeManifest) {
		t.Fatalf("mirrored manifest changed after failed transition: got %q want %q", string(afterManifest), string(beforeManifest))
	}
}

func TestSyncLocalResourceReturnsErrorForUnrepairableSkillManifest(t *testing.T) {
	srcRoot := t.TempDir()
	agentsDir := t.TempDir()

	srcDir := filepath.Join(srcRoot, "local-skill")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	const unrepairableManifest = "---\nname: ':::'\n---\n"
	if err := os.WriteFile(filepath.Join(srcDir, "SKILL.md"), []byte(unrepairableManifest), 0644); err != nil {
		t.Fatalf("WriteFile unrepairable manifest: %v", err)
	}

	_, err := syncLocalResource(agentsDir, KindSkill, Resource{
		Name:      "local-skill",
		LocalPath: srcRoot,
		Path:      "local-skill",
	})
	if err == nil {
		t.Fatal("expected error for unrepairable manifest, got nil")
	}
	if !strings.Contains(err.Error(), "cannot be sanitized") {
		t.Fatalf("error = %q, want substring %q", err.Error(), "cannot be sanitized")
	}
}

func TestSyncResourceFromDirPreservesUnicodeSkillManifestName(t *testing.T) {
	tmpDir := t.TempDir()
	agentsDir := t.TempDir()

	skills := []struct {
		dirName      string
		manifestName string
	}{
		{dirName: "accented", manifestName: "café-skill"},
		{dirName: "cjk", manifestName: "中文技能"},
	}

	for _, s := range skills {
		srcDir := filepath.Join(tmpDir, s.dirName)
		if err := os.MkdirAll(srcDir, 0755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		manifestContent := fmt.Sprintf("---\nname: %s\n---\n", s.manifestName)
		if err := os.WriteFile(filepath.Join(srcDir, "SKILL.md"), []byte(manifestContent), 0644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		output := captureStdout(t, func() {
			txns, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, Resource{
				Name: s.dirName,
				Path: s.dirName,
			})
			if err != nil {
				t.Fatalf("syncResourceFromDir %s failed: %v", s.dirName, err)
			}
			if err := commitAll(txns); err != nil {
				t.Fatalf("commitAll: %v", err)
			}
		})

		data, err := os.ReadFile(filepath.Join(agentsDir, "skills", s.dirName, "SKILL.md"))
		if err != nil {
			t.Fatalf("ReadFile %s: %v", s.dirName, err)
		}
		if !strings.Contains(string(data), fmt.Sprintf("name: %s", s.manifestName)) {
			t.Fatalf("manifest name was mangled or changed, got %q, want name: %s", string(data), s.manifestName)
		}
		if strings.Contains(output, "repaired skill manifest name") {
			t.Fatalf("expected no repair output for valid unicode name %q, got %q", s.manifestName, output)
		}
	}
}

func TestSyncLocalResourcePreservesUnicodeSkillManifestName(t *testing.T) {
	srcRoot := t.TempDir()
	agentsDir := t.TempDir()

	skills := []struct {
		dirName      string
		manifestName string
	}{
		{dirName: "accented", manifestName: "café-skill"},
		{dirName: "cjk", manifestName: "中文技能"},
	}

	for _, s := range skills {
		srcDir := filepath.Join(srcRoot, s.dirName)
		if err := os.MkdirAll(srcDir, 0755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		manifestContent := fmt.Sprintf("---\nname: %s\n---\n", s.manifestName)
		if err := os.WriteFile(filepath.Join(srcDir, "SKILL.md"), []byte(manifestContent), 0644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		output := captureStdout(t, func() {
			txns, err := syncLocalResource(agentsDir, KindSkill, Resource{
				Name:      s.dirName,
				LocalPath: srcRoot,
				Path:      s.dirName,
			})
			if err != nil {
				t.Fatalf("syncLocalResource %s failed: %v", s.dirName, err)
			}
			if err := commitAll(txns); err != nil {
				t.Fatalf("commitAll: %v", err)
			}
		})

		installed := filepath.Join(agentsDir, "skills", s.dirName)
		fi, err := os.Lstat(installed)
		if err != nil {
			t.Fatalf("Lstat %s: %v", s.dirName, err)
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected valid unicode skill %q to be symlinked", s.dirName)
		}
		if strings.Contains(output, "repaired skill manifest name") {
			t.Fatalf("expected no repair output for valid unicode name %q, got %q", s.manifestName, output)
		}
	}
}

func TestSyncResourceFromDirRejectsCollidingSanitizedSkillManifestNames(t *testing.T) {
	tmpDir := t.TempDir()
	agentsDir := t.TempDir()

	skill1Dir := filepath.Join(tmpDir, "skill1")
	if err := os.MkdirAll(skill1Dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skill1Dir, "SKILL.md"), []byte("---\nname: a:b\n---\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	skill2Dir := filepath.Join(tmpDir, "skill2")
	if err := os.MkdirAll(skill2Dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skill2Dir, "SKILL.md"), []byte("---\nname: a?b\n---\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	tracker := newSkillManifestCollisionTracker()

	txns, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, Resource{Name: "skill1", Path: "skill1"}, tracker)
	if err != nil {
		t.Fatalf("syncResourceFromDir first skill failed: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	_, err = syncResourceFromDir(agentsDir, KindSkill, tmpDir, Resource{Name: "skill2", Path: "skill2"}, tracker)
	if err == nil {
		t.Fatal("expected collision error for second skill, got nil")
	}

	var colErr *SkillManifestCollisionError
	if !errors.As(err, &colErr) {
		t.Fatalf("expected SkillManifestCollisionError, got %T: %v", err, err)
	}
	if colErr.SanitizedName != "a-b" || colErr.FirstOriginal != "a:b" || colErr.SecondOriginal != "a?b" {
		t.Fatalf("unexpected collision error fields: %#v", colErr)
	}
	if !strings.Contains(err.Error(), `skill manifest repair collision: "a:b" and "a?b" both sanitize to "a-b"`) {
		t.Fatalf("error message = %q, want collision message", err.Error())
	}

	// Ensure second skill was not installed.
	if _, statErr := os.Stat(filepath.Join(agentsDir, "skills", "skill2")); !os.IsNotExist(statErr) {
		t.Fatalf("expected skill2 not to be installed, got statErr = %v", statErr)
	}
}

func TestSkillManifestCollisionTrackerDetectsCollisionWithValidName(t *testing.T) {
	tr := newSkillManifestCollisionTracker()
	if err := tr.check(skillManifestRepair{Applied: false, OriginalName: "a-b", SanitizedName: "a-b"}); err != nil {
		t.Fatalf("unexpected error on first check: %v", err)
	}
	err := tr.check(skillManifestRepair{Applied: true, OriginalName: "a:b", SanitizedName: "a-b"})
	if err == nil {
		t.Fatal("expected collision error between valid and repaired name, got nil")
	}
	var colErr *SkillManifestCollisionError
	if !errors.As(err, &colErr) {
		t.Fatalf("expected SkillManifestCollisionError, got %T: %v", err, err)
	}
	if colErr.SanitizedName != "a-b" || colErr.FirstOriginal != "a-b" || colErr.SecondOriginal != "a:b" {
		t.Fatalf("unexpected collision error fields: %#v", colErr)
	}
}

func TestSkillManifestCollisionTrackerAllowsIdenticalValidNames(t *testing.T) {
	tr := newSkillManifestCollisionTracker()
	if err := tr.check(skillManifestRepair{Applied: false, OriginalName: "a-b", SanitizedName: "a-b"}); err != nil {
		t.Fatalf("unexpected error on first check: %v", err)
	}
	if err := tr.check(skillManifestRepair{Applied: false, OriginalName: "a-b", SanitizedName: "a-b"}); err != nil {
		t.Fatalf("unexpected error on second check with identical original: %v", err)
	}
}

func TestSyncResourceFromDirRejectsCollisionBetweenValidAndRepairedSkill(t *testing.T) {
	tmpDir := t.TempDir()
	agentsDir := t.TempDir()

	skill1Dir := filepath.Join(tmpDir, "skill1")
	if err := os.MkdirAll(skill1Dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skill1Dir, "SKILL.md"), []byte("---\nname: a-b\n---\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	skill2Dir := filepath.Join(tmpDir, "skill2")
	if err := os.MkdirAll(skill2Dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skill2Dir, "SKILL.md"), []byte("---\nname: a:b\n---\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	tracker := newSkillManifestCollisionTracker()

	txns, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, Resource{Name: "skill1", Path: "skill1"}, tracker)
	if err != nil {
		t.Fatalf("syncResourceFromDir first skill failed: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	_, err = syncResourceFromDir(agentsDir, KindSkill, tmpDir, Resource{Name: "skill2", Path: "skill2"}, tracker)
	if err == nil {
		t.Fatal("expected collision error for second skill, got nil")
	}

	var colErr *SkillManifestCollisionError
	if !errors.As(err, &colErr) {
		t.Fatalf("expected SkillManifestCollisionError, got %T: %v", err, err)
	}
	if colErr.SanitizedName != "a-b" {
		t.Fatalf("unexpected sanitized name: %q", colErr.SanitizedName)
	}
}

func TestSyncResourceFromDirAllowsNonCollidingRepairsInBatch(t *testing.T) {
	tmpDir := t.TempDir()
	agentsDir := t.TempDir()

	skill1Dir := filepath.Join(tmpDir, "skill1")
	if err := os.MkdirAll(skill1Dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skill1Dir, "SKILL.md"), []byte("---\nname: a:b\n---\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	skill2Dir := filepath.Join(tmpDir, "skill2")
	if err := os.MkdirAll(skill2Dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skill2Dir, "SKILL.md"), []byte("---\nname: c:d\n---\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	tracker := newSkillManifestCollisionTracker()

	txns1, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, Resource{Name: "skill1", Path: "skill1"}, tracker)
	if err != nil {
		t.Fatalf("syncResourceFromDir skill1: %v", err)
	}
	if err := commitAll(txns1); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	txns2, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, Resource{Name: "skill2", Path: "skill2"}, tracker)
	if err != nil {
		t.Fatalf("syncResourceFromDir skill2: %v", err)
	}
	if err := commitAll(txns2); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	s1Data, err := os.ReadFile(filepath.Join(agentsDir, "skills", "skill1", "SKILL.md"))
	if err != nil {
		t.Fatalf("ReadFile skill1: %v", err)
	}
	if !strings.Contains(string(s1Data), "name: a-b") {
		t.Fatalf("expected repaired name a-b, got %q", string(s1Data))
	}

	s2Data, err := os.ReadFile(filepath.Join(agentsDir, "skills", "skill2", "SKILL.md"))
	if err != nil {
		t.Fatalf("ReadFile skill2: %v", err)
	}
	if !strings.Contains(string(s2Data), "name: c-d") {
		t.Fatalf("expected repaired name c-d, got %q", string(s2Data))
	}
}

func TestSyncLocalResourceRejectsCollidingSanitizedSkillManifestNames(t *testing.T) {
	srcRoot := t.TempDir()
	agentsDir := t.TempDir()

	skill1Dir := filepath.Join(srcRoot, "skill1")
	if err := os.MkdirAll(skill1Dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skill1Dir, "SKILL.md"), []byte("---\nname: a:b\n---\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	skill2Dir := filepath.Join(srcRoot, "skill2")
	if err := os.MkdirAll(skill2Dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skill2Dir, "SKILL.md"), []byte("---\nname: a?b\n---\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	tracker := newSkillManifestCollisionTracker()

	txns, err := syncLocalResource(agentsDir, KindSkill, Resource{Name: "skill1", LocalPath: srcRoot, Path: "skill1"}, tracker)
	if err != nil {
		t.Fatalf("syncLocalResource first skill: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	_, err = syncLocalResource(agentsDir, KindSkill, Resource{Name: "skill2", LocalPath: srcRoot, Path: "skill2"}, tracker)
	if err == nil {
		t.Fatal("expected collision error for second local skill, got nil")
	}

	var colErr *SkillManifestCollisionError
	if !errors.As(err, &colErr) {
		t.Fatalf("expected SkillManifestCollisionError, got %T: %v", err, err)
	}
	if colErr.SanitizedName != "a-b" {
		t.Fatalf("SanitizedName = %q, want a-b", colErr.SanitizedName)
	}

	if _, statErr := os.Lstat(filepath.Join(agentsDir, "skills", "skill2")); !os.IsNotExist(statErr) {
		t.Fatalf("expected skill2 not to be installed, got statErr = %v", statErr)
	}
}

func TestSyncLocalResourceRejectsCollisionBetweenValidAndRepairedSkill(t *testing.T) {
	srcRoot := t.TempDir()
	agentsDir := t.TempDir()

	skill1Dir := filepath.Join(srcRoot, "skill1")
	if err := os.MkdirAll(skill1Dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skill1Dir, "SKILL.md"), []byte("---\nname: a-b\n---\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	skill2Dir := filepath.Join(srcRoot, "skill2")
	if err := os.MkdirAll(skill2Dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skill2Dir, "SKILL.md"), []byte("---\nname: a:b\n---\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	tracker := newSkillManifestCollisionTracker()

	txns, err := syncLocalResource(agentsDir, KindSkill, Resource{Name: "skill1", LocalPath: srcRoot, Path: "skill1"}, tracker)
	if err != nil {
		t.Fatalf("syncLocalResource first skill: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	_, err = syncLocalResource(agentsDir, KindSkill, Resource{Name: "skill2", LocalPath: srcRoot, Path: "skill2"}, tracker)
	if err == nil {
		t.Fatal("expected collision error for second local skill, got nil")
	}

	var colErr *SkillManifestCollisionError
	if !errors.As(err, &colErr) {
		t.Fatalf("expected SkillManifestCollisionError, got %T: %v", err, err)
	}
	if colErr.SanitizedName != "a-b" {
		t.Fatalf("SanitizedName = %q, want a-b", colErr.SanitizedName)
	}
}

func TestSyncLocalResourceForgetsTrackerOnInstallFailure(t *testing.T) {
	srcRoot := t.TempDir()
	agentsDir := t.TempDir()

	skill1Dir := filepath.Join(srcRoot, "skill1")
	if err := os.MkdirAll(skill1Dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skill1Dir, "SKILL.md"), []byte("---\nname: a:b\n---\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Create unmanaged destination for skill1 to cause install failure.
	dest1 := filepath.Join(agentsDir, "skills", "skill1")
	if err := os.MkdirAll(dest1, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dest1, "unmanaged.txt"), []byte("user data"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	skill2Dir := filepath.Join(srcRoot, "skill2")
	if err := os.MkdirAll(skill2Dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skill2Dir, "SKILL.md"), []byte("---\nname: a?b\n---\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	tracker := newSkillManifestCollisionTracker()

	_, err := syncLocalResource(agentsDir, KindSkill, Resource{Name: "skill1", LocalPath: srcRoot, Path: "skill1"}, tracker)
	if err == nil {
		t.Fatal("expected install to fail for skill1, got nil")
	}

	txns, err := syncLocalResource(agentsDir, KindSkill, Resource{Name: "skill2", LocalPath: srcRoot, Path: "skill2"}, tracker)
	if err != nil {
		t.Fatalf("expected skill2 install to succeed, got: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}
}

func TestSkillManifestCollisionTrackerForget(t *testing.T) {
	tr := newSkillManifestCollisionTracker()
	repair1 := skillManifestRepair{Applied: true, OriginalName: "a:b", SanitizedName: "a-b"}
	if err := tr.check(repair1); err != nil {
		t.Fatalf("unexpected check error: %v", err)
	}
	// Rollback
	tr.forget(repair1)

	// Now another skill with different original that sanitizes to "a-b" succeeds
	repair2 := skillManifestRepair{Applied: true, OriginalName: "a?b", SanitizedName: "a-b"}
	if err := tr.check(repair2); err != nil {
		t.Fatalf("expected check to succeed after forget, got: %v", err)
	}
}

func TestSkillManifestCollisionTrackerForgetPreservesOtherSameOriginal(t *testing.T) {
	tr := newSkillManifestCollisionTracker()
	repair1 := skillManifestRepair{Applied: false, OriginalName: "design", SanitizedName: "design"}
	repair2 := skillManifestRepair{Applied: false, OriginalName: "design", SanitizedName: "design"}

	if err := tr.check(repair1); err != nil {
		t.Fatalf("check repair1: %v", err)
	}
	if err := tr.check(repair2); err != nil {
		t.Fatalf("check repair2: %v", err)
	}

	// repair2 fails and is forgotten
	tr.forget(repair2)

	// repair1 is still active, so a colliding repair3 should be rejected
	repair3 := skillManifestRepair{Applied: true, OriginalName: "design!", SanitizedName: "design"}
	err := tr.check(repair3)
	if err == nil {
		t.Fatal("expected collision error with active repair1, got nil")
	}
}

func TestSyncResourceFromDirForgetsTrackerOnInstallFailure(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("relies on Windows file-locking semantics to fail directory rename")
	}
	tmpDir := t.TempDir()
	agentsDir := t.TempDir()

	skill1Dir := filepath.Join(tmpDir, "skill1")
	if err := os.MkdirAll(skill1Dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skill1Dir, "SKILL.md"), []byte("---\nname: a:b\n---\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	skill2Dir := filepath.Join(tmpDir, "skill2")
	if err := os.MkdirAll(skill2Dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skill2Dir, "SKILL.md"), []byte("---\nname: a?b\n---\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Create dest directory with a locked/open file on Windows, preventing rename of dest.
	dest1 := filepath.Join(agentsDir, "skills", "skill1")
	if err := os.MkdirAll(dest1, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	lockFile, err := os.OpenFile(filepath.Join(dest1, "locked.txt"), os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	defer func() { _ = lockFile.Close() }()

	tracker := newSkillManifestCollisionTracker()

	// skill1 install should fail because dest cannot be replaced
	_, err = syncResourceFromDir(agentsDir, KindSkill, tmpDir, Resource{Name: "skill1", Path: "skill1"}, tracker)
	if err == nil {
		t.Fatal("expected syncResourceFromDir to fail for skill1, got nil")
	}

	// skill2 install should succeed because skill1 was rolled back
	txns, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, Resource{Name: "skill2", Path: "skill2"}, tracker)
	if err != nil {
		t.Fatalf("expected skill2 install to succeed after skill1 failed, got: %v", err)
	}
	if err := commitAll(txns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}
}

func TestAddAllKindsRejectsCollidingSanitizedSkillManifestNames(t *testing.T) {
	tmpDir := t.TempDir()
	agentsDir := t.TempDir()

	skill1Dir := filepath.Join(tmpDir, "skill1")
	if err := os.MkdirAll(skill1Dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skill1Dir, "SKILL.md"), []byte("---\nname: a:b\n---\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	skill2Dir := filepath.Join(tmpDir, "skill2")
	if err := os.MkdirAll(skill2Dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skill2Dir, "SKILL.md"), []byte("---\nname: a?b\n---\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg := &Config{}
	opts := &addOptions{root: &rootOptions{agentsDir: agentsDir, quiet: true}}
	err := opts.addAllKinds(t.Context(), cfg, "test/repo", "main", tmpDir)
	if err == nil {
		t.Fatal("expected addAllKinds collision error, got nil")
	}
	if !strings.Contains(err.Error(), "skill manifest repair collision") {
		t.Fatalf("expected collision error in addAllKinds, got: %v", err)
	}
}

func TestSyncDeterministicConvergence(t *testing.T) {
	agentsDir := setupTestAgentsDir(t)

	localRoot := t.TempDir()
	// 1. Invalid local skill (will be mirrored and repaired)
	mkFile(t, localRoot, "invalid-local/SKILL.md", "---\nname: bad:local\n---\n# Bad Local\n")
	// 2. Valid local skill (will be symlinked)
	mkFile(t, localRoot, "valid-local/SKILL.md", "---\nname: good-local\n---\n# Good Local\n")

	remoteRoot := t.TempDir()
	// 3. Invalid remote skill (will be copied and repaired)
	mkFile(t, remoteRoot, "invalid-remote/SKILL.md", "---\nname: bad:remote\n---\n# Bad Remote\n")

	cfg := &Config{
		Skills: []Resource{
			{Name: "invalid-local", LocalPath: localRoot, Path: "invalid-local"},
			{Name: "valid-local", LocalPath: localRoot, Path: "valid-local"},
			{Name: "invalid-remote", Repo: "https://github.com/example/skills", Path: "invalid-remote"},
		},
	}
	if err := cfg.Save(agentsDir); err != nil {
		t.Fatalf("cfg.Save: %v", err)
	}

	// First sync run:
	tracker1 := newSkillManifestCollisionTracker()
	txns1, err := syncLocalResource(agentsDir, KindSkill, cfg.Skills[0], tracker1)
	if err != nil {
		t.Fatalf("syncLocalResource invalid-local: %v", err)
	}
	if err := commitAll(txns1); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	txns2, err := syncLocalResource(agentsDir, KindSkill, cfg.Skills[1], tracker1)
	if err != nil {
		t.Fatalf("syncLocalResource valid-local: %v", err)
	}
	if err := commitAll(txns2); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	txns3, err := syncResourceFromDir(agentsDir, KindSkill, remoteRoot, cfg.Skills[2], tracker1)
	if err != nil {
		t.Fatalf("syncResourceFromDir invalid-remote: %v", err)
	}
	if err := commitAll(txns3); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	// Collect contents and hashes of all files under agentsDir
	hashTree := func(root string) map[string]string {
		hashes := make(map[string]string)
		err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			if info.Mode()&os.ModeSymlink != 0 {
				target, _ := os.Readlink(path)
				hashes[rel] = "symlink:" + target
				return nil
			}
			if !info.IsDir() {
				data, _ := os.ReadFile(path)
				sum := sha256.Sum256(data)
				hashes[rel] = fmt.Sprintf("%x", sum)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("hashTree: %v", err)
		}
		return hashes
	}

	firstRunHashes := hashTree(agentsDir)

	// Second sync run:
	tracker2 := newSkillManifestCollisionTracker()
	txns4, err := syncLocalResource(agentsDir, KindSkill, cfg.Skills[0], tracker2)
	if err != nil {
		t.Fatalf("second syncLocalResource invalid-local: %v", err)
	}
	if err := commitAll(txns4); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	txns5, err := syncLocalResource(agentsDir, KindSkill, cfg.Skills[1], tracker2)
	if err != nil {
		t.Fatalf("second syncLocalResource valid-local: %v", err)
	}
	if err := commitAll(txns5); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	txns6, err := syncResourceFromDir(agentsDir, KindSkill, remoteRoot, cfg.Skills[2], tracker2)
	if err != nil {
		t.Fatalf("second syncResourceFromDir invalid-remote: %v", err)
	}
	if err := commitAll(txns6); err != nil {
		t.Fatalf("commitAll: %v", err)
	}

	secondRunHashes := hashTree(agentsDir)

	if len(firstRunHashes) != len(secondRunHashes) {
		t.Fatalf("first run produced %d entries, second run produced %d", len(firstRunHashes), len(secondRunHashes))
	}
	for path, h1 := range firstRunHashes {
		h2, exists := secondRunHashes[path]
		if !exists {
			t.Fatalf("path %q missing in second run", path)
		}
		if h1 != h2 {
			t.Fatalf("path %q hash mismatch: run 1 = %s, run 2 = %s", path, h1, h2)
		}
	}
}

func TestNonSkillResourcesUnaffected(t *testing.T) {
	agentsDir := t.TempDir()
	srcDir := t.TempDir()

	// Memory
	mkFile(t, srcDir, "notes.md", "# Notes\n")
	memTxns, err := syncLocalResource(agentsDir, KindMemory, Resource{Name: "notes", LocalPath: srcDir, Path: "notes.md"})
	if err != nil {
		t.Fatalf("syncLocalResource memory: %v", err)
	}
	if err := commitAll(memTxns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}
	fi, err := os.Lstat(filepath.Join(agentsDir, "memories", "notes"))
	if err != nil {
		t.Fatalf("Lstat memory: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("expected memory to be symlinked")
	}

	// Agent from remote dir
	tmpDir := t.TempDir()
	mkFile(t, tmpDir, "my-agent/agent.md", "# Agent\n")
	agentTxns, err := syncResourceFromDir(agentsDir, KindAgent, tmpDir, Resource{Name: "my-agent", Path: "my-agent"})
	if err != nil {
		t.Fatalf("syncResourceFromDir agent: %v", err)
	}
	if err := commitAll(agentTxns); err != nil {
		t.Fatalf("commitAll: %v", err)
	}
	agentData, err := os.ReadFile(filepath.Join(agentsDir, "agents", "my-agent", "agent.md"))
	if err != nil {
		t.Fatalf("ReadFile agent: %v", err)
	}
	if string(agentData) != "# Agent\n" {
		t.Fatalf("agent data changed: %q", string(agentData))
	}
}

func TestStagedRepairFailureSurvivesPreviousInstall(t *testing.T) {
	tmpDir := t.TempDir()
	agentsDir := t.TempDir()

	// Install v1 of skill
	v1Dir := filepath.Join(tmpDir, "v1")
	mkFile(t, v1Dir, "SKILL.md", "---\nname: my-skill\n---\n# Version 1\n")
	txns1, err := syncResourceFromDir(agentsDir, KindSkill, tmpDir, Resource{Name: "my-skill", Path: "v1"})
	if err != nil {
		t.Fatalf("v1 install: %v", err)
	}
	if err := commitAll(txns1); err != nil {
		t.Fatalf("commitAll v1: %v", err)
	}

	destManifest := filepath.Join(agentsDir, "skills", "my-skill", "SKILL.md")
	v1Data, err := os.ReadFile(destManifest)
	if err != nil {
		t.Fatalf("read v1: %v", err)
	}

	// Prepare v2
	v2Dir := filepath.Join(tmpDir, "v2")
	mkFile(t, v2Dir, "SKILL.md", "---\nname: invalid:skill\n---\n# Version 2\n")

	// Inject error into staged repair hook
	testRepairHook = func(stage string) error {
		return errors.New("simulated staged repair failure")
	}
	defer func() { testRepairHook = nil }()

	_, err = syncResourceFromDir(agentsDir, KindSkill, tmpDir, Resource{Name: "my-skill", Path: "v2"})
	if err == nil {
		t.Fatal("expected syncResourceFromDir to fail on injected repair error, got nil")
	}
	if !strings.Contains(err.Error(), "simulated staged repair failure") {
		t.Fatalf("error = %q, want simulated staged repair failure", err.Error())
	}

	// Verify v1 install survives completely intact!
	afterData, err := os.ReadFile(destManifest)
	if err != nil {
		t.Fatalf("read after failure: %v", err)
	}
	if !bytes.Equal(v1Data, afterData) {
		t.Fatalf("previous install corrupted! got %q, want %q", string(afterData), string(v1Data))
	}
}

func TestParseSkillFrontmatter(t *testing.T) {
	t.Run("mapping exposes arbitrary keys", func(t *testing.T) {
		fm, err := parseSkillFrontmatter([]byte("---\nname: alpha\ndescription: d\nallowed-tools: Read\n---\nbody\n"))
		if err != nil {
			t.Fatal(err)
		}
		if got := fm["name"].Value; got != "alpha" {
			t.Errorf("name = %q, want alpha", got)
		}
		if got := fm["description"].Value; got != "d" {
			t.Errorf("description = %q, want d", got)
		}
		if fm["allowed-tools"].Value != "Read" {
			t.Errorf("allowed-tools = %q, want Read", fm["allowed-tools"].Value)
		}
	})

	t.Run("list value keeps its kind", func(t *testing.T) {
		fm, err := parseSkillFrontmatter([]byte("---\nname: alpha\nallowed-tools:\n  - Read\n  - Grep\n---\n"))
		if err != nil {
			t.Fatal(err)
		}
		if fm["allowed-tools"].Kind == yaml.ScalarNode {
			t.Error("allowed-tools decoded as a scalar, want a sequence")
		}
	})

	t.Run("CRLF delimiters accepted", func(t *testing.T) {
		fm, err := parseSkillFrontmatter([]byte("---\r\nname: alpha\r\n---\r\nbody\r\n"))
		if err != nil {
			t.Fatal(err)
		}
		if fm["name"].Value != "alpha" {
			t.Errorf("name = %q, want alpha", fm["name"].Value)
		}
	})

	t.Run("missing delimiters", func(t *testing.T) {
		if _, err := parseSkillFrontmatter([]byte("name: alpha\n")); err == nil {
			t.Error("parseSkillFrontmatter accepted a document without frontmatter")
		}
	})

	t.Run("non-mapping frontmatter", func(t *testing.T) {
		if _, err := parseSkillFrontmatter([]byte("---\n- a\n- b\n---\n")); err == nil {
			t.Error("parseSkillFrontmatter accepted a sequence frontmatter")
		}
	})
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()

	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	defer func() {
		os.Stdout = old
	}()

	fn()

	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return string(data)
}

// caseInsensitiveFS reports whether dir's filesystem folds ASCII case. Probed
// empirically rather than from runtime.GOOS: case folding is a property of the
// mounted filesystem (ext4 casefold, FUSE, and SMB mounts fold case on linux;
// a case-sensitive APFS volume does not fold it on darwin).
func caseInsensitiveFS(t *testing.T, dir string) bool {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "case-probe"), nil, 0o644); err != nil {
		t.Fatalf("writing case probe in %q: %v", dir, err)
	}
	_, err := os.Lstat(filepath.Join(dir, "CASE-PROBE"))
	if err == nil {
		return true
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("probing case sensitivity in %q: %v", dir, err)
	}
	return false
}

func TestReadSkillManifestCaseAndTieBreakParity(t *testing.T) {
	t.Run("standard SKILL.md preserves exact casing", func(t *testing.T) {
		dir := t.TempDir()
		wantPath := filepath.Join(dir, "SKILL.md")
		wantData := []byte("---\nname: alpha\ndescription: alpha\n---\n")
		if err := os.WriteFile(wantPath, wantData, 0o644); err != nil {
			t.Fatal(err)
		}
		gotData, gotPath, err := readSkillManifest(dir)
		if err != nil {
			t.Fatalf("readSkillManifest: %v", err)
		}
		if gotPath != wantPath {
			t.Fatalf("manifestPath = %q, want %q", gotPath, wantPath)
		}
		if string(gotData) != string(wantData) {
			t.Fatalf("data = %q, want %q", gotData, wantData)
		}
	})

	t.Run("SKILL.mD wins lexicographically over SKILL.md on case-sensitive fs", func(t *testing.T) {
		dir := t.TempDir()
		if caseInsensitiveFS(t, dir) {
			t.Skip("case-insensitive filesystem cannot hold SKILL.mD and SKILL.md as distinct entries")
		}
		mDPath := filepath.Join(dir, "SKILL.mD")
		mdPath := filepath.Join(dir, "SKILL.md")
		if err := os.WriteFile(mDPath, []byte("from-mD"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mdPath, []byte("from-md"), 0o644); err != nil {
			t.Fatal(err)
		}
		gotData, gotPath, err := readSkillManifest(dir)
		if err != nil {
			t.Fatalf("readSkillManifest: %v", err)
		}
		if gotPath != mDPath || string(gotData) != "from-mD" {
			t.Fatalf("got (%q, %q), want (%q, %q)", gotPath, gotData, mDPath, "from-mD")
		}
	})

	t.Run("non-directory skillDir reports error on skillDir", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, err := readSkillManifest(file)
		if err == nil {
			t.Fatal("expected error for non-directory skillDir, got nil")
		}
		wantPrefix := "reading " + file + ":"
		if !strings.HasPrefix(err.Error(), wantPrefix) {
			t.Fatalf("error = %q, want prefix %q", err.Error(), wantPrefix)
		}
	})

	t.Run("broken symlink SKILL.MD shadows SKILL.md like ReadDir", func(t *testing.T) {
		dir := t.TempDir()
		if caseInsensitiveFS(t, dir) {
			t.Skip("case-insensitive filesystem cannot hold SKILL.MD and SKILL.md as distinct entries")
		}
		// Write SKILL.md first: on a filesystem that folds case, creating the
		// symlink second would fail with EEXIST instead of materializing its
		// target through the sibling name.
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("valid"), 0o644); err != nil {
			t.Fatal(err)
		}
		broken := filepath.Join(dir, "SKILL.MD")
		if err := os.Symlink(filepath.Join(dir, "does-not-exist"), broken); err != nil {
			t.Skipf("symlink creation not supported: %v", err)
		}
		if _, _, err := readSkillManifest(dir); err == nil {
			t.Fatal("expected error for broken symlink SKILL.MD, got nil")
		} else if wantPrefix := "reading " + broken + ":"; !strings.HasPrefix(err.Error(), wantPrefix) {
			t.Fatalf("error = %q, want prefix %q", err.Error(), wantPrefix)
		}
	})
}
