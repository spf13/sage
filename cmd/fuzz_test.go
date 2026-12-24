package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/pathologize"
)

func FuzzParseSkillFrontmatter(f *testing.F) {
	f.Add([]byte("---\nname: go\ndescription: Go idioms\n---\nbody\n"))
	f.Add([]byte("\uFEFF---\r\nname: \"bad/name\"\r\ndescription: test\r\n---\r\nbody"))
	f.Add([]byte("---\nname: |\n  multiline\n---\n"))
	f.Add([]byte("---\nallowed-tools: [Bash, Read]\n---\n"))
	f.Add([]byte("no frontmatter at all"))
	f.Add([]byte("---\nunterminated"))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64*1024 {
			return
		}
		_, _ = parseSkillFrontmatter(data)
		_, _, _ = rewriteSkillManifestName(data)
	})
}

func FuzzLoadConfigYAML(f *testing.F) {
	f.Add([]byte("schema_version: 1\nskills:\n  - name: go\n    repo: https://github.com/spf13/go-skills\n    path: go\n"))
	f.Add([]byte("schema_version: 0\n"))
	f.Add([]byte("unknown_field: true\n"))
	f.Add([]byte("---\nschema_version: 1\n---\nextra: 2\n"))
	f.Add([]byte(""))
	f.Add([]byte(":::invalid:::\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64*1024 {
			return
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "sage.yaml"), data, 0o644); err != nil {
			t.Fatal(err)
		}
		_, _ = LoadConfig(dir)
		_, _ = LoadConfigForRemove(dir)
	})
}

func FuzzParseScopedRule(f *testing.F) {
	f.Add("go.md", []byte("---\nglobs:\n  - \"**/*.go\"\n---\n# Rule\n"))
	f.Add("web.md", []byte("---\nglobs: [\"*.ts\", \"*.tsx\"]\n---\nbody"))
	f.Add("plain.md", []byte("no frontmatter"))
	f.Add("empty.md", []byte("---\nglobs:\n---\n"))

	f.Fuzz(func(t *testing.T, name string, data []byte) {
		if len(data) > 64*1024 {
			return
		}
		rule, ok := parseScopedRule(name, data)
		if ok {
			_ = renderClaudeScopedRule(rule)
			_ = renderAntigravityScopedRule(rule)
		}
	})
}

func FuzzParseRepoArgAndRedactURL(f *testing.F) {
	f.Add("spf13/go-skills/go@v1.0.0", "", "")
	f.Add("https://user:secret@github.com/owner/repo?token=abc", "", "")
	f.Add("https://github.com/owner/repo/tree/main/skills/go", "v2", "")
	f.Add("npx skills@latest add owner/repo/skill", "", "")
	f.Add("./local/dir", "", "sub")
	f.Add("ssh://user:pass@host/repo.git", "", "")

	f.Fuzz(func(t *testing.T, arg, flagRef, flagPath string) {
		if len(arg) > 4096 || len(flagRef) > 512 || len(flagPath) > 512 {
			return
		}
		_, _, _, _ = parseRepoArg(arg, flagRef, flagPath)
		_ = hasCredentials(arg)
		redacted := redactURL(arg)
		// If a URL carried user:pass@ in an http(s) scheme, the raw password must not survive intact.
		if strings.HasPrefix(arg, "https://user:supersecret@") && strings.Contains(redacted, "supersecret") {
			t.Fatalf("redactURL failed to strip secret from %q -> %q", arg, redacted)
		}
	})
}

func FuzzParseImportSources(f *testing.F) {
	f.Add([]byte("# comment\nsage add spf13/go-skills/go@v1.0.0\nsage add 'a'\\''b'\n"))
	f.Add([]byte(`{"entries":[{"repo":"https://github.com/a/b","path":"c","ref":"main"}]}`))
	f.Add([]byte(`{"entries":[{"install_cmd":"sage add owner/repo/skill"}]}`))
	f.Add([]byte(`{invalid json`))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64*1024 {
			return
		}
		_, _ = parseImportSources(data)
	})
}

// FuzzIsTriviallyCleanPortableName enforces the same invariant as
// TestIsTriviallyCleanPortableNameParity: an accepted name is one that
// pathologize.Clean returns unchanged.
func FuzzIsTriviallyCleanPortableName(f *testing.F) {
	for _, seed := range []string{
		"", "a", "abcd", "abcde", "MY_SKILL", "agent-007", "CON", "CON_",
		"com1", "COM1x", "clock$", " task", "task.", "task ", "café",
		"日本", strings.Repeat("a", 255), strings.Repeat("a", 256),
		strings.Repeat("-", 40), "\xff\xfe-skill", "COM¹",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 4096 {
			return // bound the sanitizer cost per exec; the invariant holds at every length
		}
		if !isTriviallyCleanPortableName(s) {
			return
		}
		if got := pathologize.Clean(s); got != s {
			t.Fatalf("isTriviallyCleanPortableName(%q) = true, but pathologize.Clean gives %q", s, got)
		}
	})
}
