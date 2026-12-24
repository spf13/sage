package cmd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// buildLargeCatalogFixture creates a local skill catalog containing numSkills
// skills (each with SKILL.md + helper files) plus agents, tasks, memories, and
// commands, returning the catalog directory and the matching Config.
func buildLargeCatalogFixture(b *testing.B, numSkills int) (string, *Config) {
	b.Helper()
	root := b.TempDir()
	cfg := &Config{
		SchemaVersion: CurrentSchemaVersion,
		Profiles: map[string]ProfileSpec{
			"core": {Description: "Core skills"},
			"go":   {Description: "Go skills", Includes: []string{"core"}, DetectFiles: []string{"go.mod"}},
			"web":  {Description: "Web skills", Includes: []string{"core"}, DetectFiles: []string{"package.json"}},
		},
	}

	profiles := []string{"core", "go", "web"}
	for i := range numSkills {
		name := fmt.Sprintf("skill-%04d", i)
		dir := filepath.Join(root, "skills", name)
		if err := os.MkdirAll(filepath.Join(dir, "references"), 0o755); err != nil {
			b.Fatal(err)
		}
		md := fmt.Sprintf("---\nname: %s\ndescription: Benchmark skill %d\n---\n# %s\nInstructions.\n", name, i, name)
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(md), 0o644); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "references", "guide.md"), []byte("# Guide\n"), 0o644); err != nil {
			b.Fatal(err)
		}
		cfg.Skills = append(cfg.Skills, Resource{
			Name:      name,
			LocalPath: root,
			Path:      "skills/" + name,
			Profiles:  []string{profiles[i%len(profiles)]},
		})
	}

	for i := range 20 {
		name := fmt.Sprintf("agent-%02d", i)
		dir := filepath.Join(root, "agents", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "agent.md"), []byte("# Agent\n"), 0o644); err != nil {
			b.Fatal(err)
		}
		cfg.Agents = append(cfg.Agents, Resource{
			Name:      name,
			LocalPath: root,
			Path:      "agents/" + name,
			Profiles:  []string{"core"},
		})
	}

	for i := range 20 {
		name := fmt.Sprintf("mem-%02d", i)
		memDir := filepath.Join(root, "memories")
		if err := os.MkdirAll(memDir, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(memDir, name+".md"), []byte("# Memory\n"), 0o644); err != nil {
			b.Fatal(err)
		}
		cfg.Memories = append(cfg.Memories, Resource{
			Name:      name,
			LocalPath: root,
			Path:      "memories/" + name + ".md",
			Profiles:  []string{"core"},
		})
	}

	cmdDir := filepath.Join(root, "commands")
	if err := os.MkdirAll(cmdDir, 0o755); err != nil {
		b.Fatal(err)
	}
	for i := range 10 {
		name := fmt.Sprintf("cmd-%02d.md", i)
		if err := os.WriteFile(filepath.Join(cmdDir, name), []byte("# Command\n"), 0o644); err != nil {
			b.Fatal(err)
		}
	}

	return root, cfg
}

func BenchmarkDetectKinds400Skills(b *testing.B) {
	catalogDir, _ := buildLargeCatalogFixture(b, 400)
	b.ResetTimer()
	for b.Loop() {
		kinds, err := detectKinds(catalogDir)
		if err != nil {
			b.Fatal(err)
		}
		if len(kinds[KindSkill]) != 400 {
			b.Fatalf("found %d skills, want 400", len(kinds[KindSkill]))
		}
	}
}

func BenchmarkValidateBatch400Skills(b *testing.B) {
	catalogDir, cfg := buildLargeCatalogFixture(b, 400)
	batch := make([]batchItem, 0, 400)
	for i := range 400 {
		name := fmt.Sprintf("new-skill-%04d", i)
		batch = append(batch, batchItem{
			Kind: KindSkill,
			Resource: Resource{
				Name:      name,
				LocalPath: catalogDir,
				Path:      "skills/" + name,
			},
		})
	}
	b.ResetTimer()
	for b.Loop() {
		if err := validateBatch(cfg, batch); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPartitionBatch400Skills(b *testing.B) {
	catalogDir, cfg := buildLargeCatalogFixture(b, 400)
	batch := make([]batchItem, 0, 400)
	for i := range 400 {
		name := fmt.Sprintf("new-skill-%04d", i)
		batch = append(batch, batchItem{
			Kind: KindSkill,
			Resource: Resource{
				Name:      name,
				LocalPath: catalogDir,
				Path:      "skills/" + name,
			},
		})
	}
	b.ResetTimer()
	for b.Loop() {
		accepted, errs := partitionBatch(cfg, batch)
		if len(errs) != 0 || len(accepted) != 400 {
			b.Fatalf("accepted=%d errs=%d", len(accepted), len(errs))
		}
	}
}

func BenchmarkBuildSyncPlan400Skills(b *testing.B) {
	catalogDir, cfg := buildLargeCatalogFixture(b, 400)
	home := b.TempDir()
	b.Setenv("HOME", home)
	b.Setenv("USERPROFILE", home)
	targetAgents := filepath.Join(home, "custom-agents")
	if err := cfg.Save(targetAgents); err != nil {
		b.Fatal(err)
	}
	tracker := newSkillManifestCollisionTracker()
	for _, r := range cfg.Skills {
		txns, err := syncLocalResource(targetAgents, KindSkill, r, tracker)
		if err != nil {
			b.Fatal(err)
		}
		if err := commitAll(txns); err != nil {
			b.Fatal(err)
		}
	}
	_ = catalogDir
	b.ResetTimer()
	for b.Loop() {
		entries, summary := buildSyncPlan(targetAgents, cfg)
		if summary.Failed != 0 || len(entries) != 440 {
			b.Fatalf("entries=%d failed=%d", len(entries), summary.Failed)
		}
	}
}

func BenchmarkInstallLocalBatch400Skills(b *testing.B) {
	_, baseCfg := buildLargeCatalogFixture(b, 400)
	batch := make([]batchItem, 0, len(baseCfg.Skills))
	for _, r := range baseCfg.Skills {
		batch = append(batch, batchItem{Kind: KindSkill, Resource: r})
	}
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		home := b.TempDir()
		b.Setenv("HOME", home)
		b.Setenv("USERPROFILE", home)
		targetAgents := filepath.Join(home, "custom-agents")
		cfg := &Config{SchemaVersion: CurrentSchemaVersion}
		tracker := newSkillManifestCollisionTracker()
		root := &rootOptions{agentsDir: targetAgents, quiet: true}
		b.StartTimer()

		err := installLocalBatch(b.Context(), root, cfg, batch, tracker)

		b.StopTimer()
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkProfileUse400Skills(b *testing.B) {
	_, cfg := buildLargeCatalogFixture(b, 400)
	home := b.TempDir()
	b.Setenv("HOME", home)
	b.Setenv("USERPROFILE", home)
	globalDir := filepath.Join(home, ".agents")
	if err := cfg.Save(globalDir); err != nil {
		b.Fatal(err)
	}
	projectDir := b.TempDir()
	localAgents := filepath.Join(projectDir, ".agents")
	b.ResetTimer()
	for b.Loop() {
		if err := executeLocalProfileUse(globalDir, cfg, localAgents, []string{"go"}, false, false, true, io.Discard); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRewriteSkillManifestName400(b *testing.B) {
	manifests := make([][]byte, 400)
	for i := range manifests {
		name := fmt.Sprintf("skill-%04d", i)
		manifests[i] = fmt.Appendf(nil, "---\nname: %s\ndescription: Benchmark skill %d\n---\n# %s\nInstructions.\n", name, i, name)
	}
	b.ResetTimer()
	for b.Loop() {
		for _, data := range manifests {
			if _, _, err := rewriteSkillManifestName(data); err != nil {
				b.Fatal(err)
			}
		}
	}
}
