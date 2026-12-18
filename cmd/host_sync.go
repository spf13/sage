package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/spf13/fileflow"
)

var (
	envPlaceholderRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)
	yamlKVLineRe     = regexp.MustCompile(`^(\s*)([^#:\s][^:]*)(:\s*)(.*)$`)
)

const (
	secretFileMode     os.FileMode = 0o600
	maxConfigFileBytes int64       = 10 << 20 // 10 MiB cap for local manifests/configs
)

var errPathEscapesRoot = errors.New("resolves outside")

// readContainedFile reads path only if the fully resolved path stays inside
// root (when root is non-empty), catching both intermediate directory symlinks
// and leaf symlinks that escape root, and only if it is a regular file within
// maxBytes.
func readContainedFile(root, path string, maxBytes int64) ([]byte, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	readPath := path
	if root != "" {
		realRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			return nil, fmt.Errorf("resolving root %s: %w", root, err)
		}
		realPath, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, fmt.Errorf("resolving %s: %w", path, err)
		}
		rel, err := filepath.Rel(realRoot, realPath)
		if err != nil || escapesRel(rel) {
			return nil, fmt.Errorf("path %s %w %s", path, errPathEscapesRoot, root)
		}
		fi, err = os.Stat(realPath)
		if err != nil {
			return nil, err
		}
		readPath = realPath
	} else if fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing symlink %s", path)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing non-regular file %s", path)
	}
	return readBoundedFile(readPath, maxBytes)
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if maxBytes <= 0 {
		return io.ReadAll(f)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds maximum size (%d bytes)", path, maxBytes)
	}
	return data, nil
}

// resolveGeminiPluginDir resolves ~/.gemini/config/plugins/<SAGE_GEMINI_PLUGIN>
// when Gemini/Antigravity plugin syncing applies. It fails loud when
// SAGE_GEMINI_PLUGIN is unset, invalid, or points to a missing directory so
// hosts never silently skip syncing against an unexpected default folder.
func resolveGeminiPluginDir(home string) (string, error) {
	pluginsRoot := filepath.Join(home, ".gemini", "config", "plugins")
	name := strings.TrimSpace(os.Getenv("SAGE_GEMINI_PLUGIN"))
	if name == "" {
		return "", fmt.Errorf("SAGE_GEMINI_PLUGIN is not set; set SAGE_GEMINI_PLUGIN=<plugin-name> to sync Gemini/Antigravity agents and rules into %s/<plugin-name>%s", pluginsRoot, formatFoundPluginDirs(pluginsRoot))
	}
	if _, err := validateResourceName(name); err != nil {
		return "", fmt.Errorf("invalid SAGE_GEMINI_PLUGIN %q: %w", name, err)
	}
	dir := filepath.Join(pluginsRoot, name)
	if !dirExists(dir) {
		return "", fmt.Errorf("gemini plugin directory %s does not exist (from SAGE_GEMINI_PLUGIN=%q)%s", dir, name, formatFoundPluginDirs(pluginsRoot))
	}
	return dir, nil
}

func formatFoundPluginDirs(pluginsRoot string) string {
	entries, err := os.ReadDir(pluginsRoot)
	if err != nil {
		return ""
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	return " (found: " + strings.Join(names, ", ") + ")"
}

func isGlobalAgentsDir(dir string) bool {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	return samePath(dir, filepath.Join(home, ".agents"))
}

func ensureRealSkillsDirsForSync(agentsDir string) error {
	return repairSkillsDirs(agentsDir, true)
}

func repairSkillsDirs(agentsDir string, checkGeminiTarget bool) error {
	dirs := []string{filepath.Join(agentsDir, "skills")}
	home, err := os.UserHomeDir()
	geminiSkills := ""
	if err == nil && home != "" && samePath(agentsDir, filepath.Join(home, ".agents")) {
		geminiSkills = filepath.Join(home, ".gemini", "config", "skills")
		dirs = append(dirs, geminiSkills)
	}

	for _, p := range dirs {
		fi, lerr := os.Lstat(p)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				continue
			}
			return fmt.Errorf("checking %s: %w", p, lerr)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			if checkGeminiTarget && p == geminiSkills && !isInvertedSkillsSymlink(home, p) {
				continue
			}
			// Remove only the symlink/junction leaf, never its target contents.
			if err := os.Remove(p); err != nil {
				return fmt.Errorf("removing inverted symlink %s: %w", p, err)
			}
			if err := os.MkdirAll(p, dirMode); err != nil {
				return fmt.Errorf("creating real directory %s: %w", p, err)
			}
		}
	}
	return nil
}

func isInvertedSkillsSymlink(home, linkPath string) bool {
	target, err := os.Readlink(linkPath)
	if err != nil {
		return true
	}
	lower := strings.ToLower(filepath.ToSlash(target))
	if strings.Contains(lower, ".omp") || strings.Contains(lower, ".agents") || strings.Contains(lower, "skills") {
		return true
	}
	absTarget := target
	if !filepath.IsAbs(absTarget) {
		absTarget = filepath.Join(filepath.Dir(linkPath), absTarget)
	}
	if home != "" {
		if rel, rerr := filepath.Rel(home, absTarget); rerr == nil && !escapesRel(rel) {
			return true
		}
	}
	return false
}

// createLink creates a symlink at dst pointing to src, falling back to a
// directory junction on Windows if unprivileged symlinks are unavailable.
func createLink(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), dirMode); err != nil {
		return fmt.Errorf("creating parent directory for %s: %w", dst, err)
	}
	if err := symlinkFn(src, dst); err != nil {
		if runtime.GOOS == "windows" {
			if info, serr := os.Stat(src); serr == nil && info.IsDir() {
				if jerr := exec.Command("cmd", "/c", "mklink", "/J", dst, src).Run(); jerr == nil {
					return nil
				}
			}
		}
		return fmt.Errorf("creating link %s -> %s: %w", dst, src, err)
	}
	return nil
}

// writeFileAtomic writes data to dst atomically via fileflow.ReplaceBytes,
// creating missing parent directories, replacing a destination symlink without
// following it, and clamping permissions: existing regular files keep their
// mode unless perm is secretFileMode (0600), which always tightens wider
// pre-existing files (such as 0644 from older sage releases) to 0600.
func writeFileAtomic(dst string, data []byte, perm os.FileMode) error {
	if perm == 0 {
		perm = fileMode
	}
	if perm != secretFileMode {
		if info, err := os.Lstat(dst); err == nil && info.Mode().IsRegular() {
			if p := info.Mode().Perm(); p != 0 {
				perm = p
			}
		}
	}
	flow := fileflow.Flow{DirMode: dirMode}
	if err := replaceBytesRetryingWindows(flow, dst, data, perm); err != nil {
		return fmt.Errorf("replacing %s: %w", dst, err)
	}
	return nil
}

// replaceBytesRetryingWindows publishes data with fileflow's atomic replace,
// retrying the transient failure Windows reports when two writers race on the
// same destination: MoveFileEx(MOVEFILE_REPLACE_EXISTING) returns
// ERROR_ACCESS_DENIED (fs.ErrPermission) while the other writer's rename is
// still in flight. POSIX rename does not have this failure mode, so other
// platforms make exactly one attempt.
func replaceBytesRetryingWindows(flow fileflow.Flow, dst string, data []byte, perm os.FileMode) error {
	err := flow.ReplaceBytes(dst, data, perm)
	if err == nil || runtime.GOOS != "windows" || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	for attempt := 1; attempt <= replaceRetryAttempts; attempt++ {
		time.Sleep(time.Duration(attempt) * time.Millisecond)
		if err = flow.ReplaceBytes(dst, data, perm); err == nil || !errors.Is(err, fs.ErrPermission) {
			return err
		}
	}
	return err
}

// replaceRetryAttempts bounds the Windows concurrent-replace retry: 20
// attempts back off 1ms..20ms, so a write contends for at most ~210ms before
// the original error is reported.
const replaceRetryAttempts = 20

// syncHostHarnesses synchronizes global instructions, OMP/Claude agents and
// configs, and host-specific MCP configs after a global `sage sync`.
func syncHostHarnesses(agentsDir string, out io.Writer) error {
	return syncHostHarnessesContext(context.Background(), agentsDir, out)
}

func syncHostHarnessesContext(ctx context.Context, agentsDir string, out io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ensureRealSkillsDirsForSync(agentsDir); err != nil {
		return err
	}

	warn := func(format string, args ...any) {
		w := out
		if w == nil {
			w = os.Stderr
		}
		_, _ = fmt.Fprintf(w, "warning: "+format+"\n", args...)
	}

	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return fmt.Errorf("resolving home directory: %w", err)
	}

	var syncErrs []error
	var geminiPluginErr error
	if rawPlugin := strings.TrimSpace(os.Getenv("SAGE_GEMINI_PLUGIN")); rawPlugin != "" {
		if _, verr := validateResourceName(rawPlugin); verr != nil {
			geminiPluginErr = fmt.Errorf("invalid SAGE_GEMINI_PLUGIN %q: %w", rawPlugin, verr)
			syncErrs = append(syncErrs, geminiPluginErr)
		}
	}

	ompSourceDir := filepath.Join(agentsDir, "omp")
	ompAgentDir := filepath.Join(home, ".omp", "agent")
	hasOMP := dirExists(ompAgentDir) || dirExists(ompSourceDir)

	// 1. Skills Directory Link for OMP
	if hasOMP {
		targetSkills := filepath.Join(agentsDir, "skills")
		if err := os.MkdirAll(targetSkills, dirMode); err != nil {
			return fmt.Errorf("creating %s: %w", targetSkills, err)
		}
		if err := os.MkdirAll(ompAgentDir, dirMode); err != nil {
			return fmt.Errorf("creating %s: %w", ompAgentDir, err)
		}
		if err := ensureOMPSkillsLink(targetSkills, filepath.Join(ompAgentDir, "skills")); err != nil {
			return err
		}
	}

	// 2. Global Instructions (AGENTS.md)
	agentsMDPath := filepath.Join(agentsDir, "AGENTS.md")
	if data, err := readContainedFile(agentsDir, agentsMDPath, maxConfigFileBytes); err == nil {
		if dirExists(ompAgentDir) {
			if err := writeFileAtomic(filepath.Join(ompAgentDir, "RULES.md"), data, fileMode); err != nil {
				return err
			}
		}
		geminiDir := filepath.Join(home, ".gemini")
		if dirExists(geminiDir) {
			if err := writeFileAtomic(filepath.Join(geminiDir, "GEMINI.md"), data, fileMode); err != nil {
				return err
			}
		}
		claudeDir := filepath.Join(home, ".claude")
		if dirExists(claudeDir) {
			if err := writeFileAtomic(filepath.Join(claudeDir, "CLAUDE.md"), data, fileMode); err != nil {
				return err
			}
		}
		codexDir := filepath.Join(home, ".codex")
		if dirExists(codexDir) {
			if err := writeFileAtomic(filepath.Join(codexDir, "AGENTS.md"), data, fileMode); err != nil {
				return err
			}
		}
		copilotDir := filepath.Join(home, ".copilot")
		if dirExists(copilotDir) {
			if err := writeFileAtomic(filepath.Join(copilotDir, "copilot-instructions.md"), data, fileMode); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		warn("skipping %s: %v", agentsMDPath, err)
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	// 3. OMP Agents & Configs (<agentsDir>/omp/)
	if dirExists(ompSourceDir) {
		if err := os.MkdirAll(ompAgentDir, dirMode); err != nil {
			return fmt.Errorf("creating %s: %w", ompAgentDir, err)
		}
		ompAgentsSrc := filepath.Join(ompSourceDir, "agents")
		if dirExists(ompAgentsSrc) {
			if err := syncMarkdownFiles(agentsDir, ompAgentsSrc, filepath.Join(ompAgentDir, "agents")); err != nil {
				return err
			}
		}
		ompConfigSrc := filepath.Join(ompSourceDir, "config.yml")
		if data, err := readContainedFile(agentsDir, ompConfigSrc, maxConfigFileBytes); err == nil {
			if err := writeFileAtomic(filepath.Join(ompAgentDir, "config.yml"), data, fileMode); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			warn("skipping %s: %v", ompConfigSrc, err)
		}
		ompModelsSrc := filepath.Join(ompSourceDir, "models.yml")
		if err := syncOMPModelsYML(agentsDir, ompModelsSrc, filepath.Join(ompAgentDir, "models.yml")); err != nil {
			if errors.Is(err, errPathEscapesRoot) {
				warn("skipping %s: %v", ompModelsSrc, err)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}

	// 4. Claude Agents (<agentsDir>/claude/agents/)
	claudeAgentsSrc := filepath.Join(agentsDir, "claude", "agents")
	claudeDir := filepath.Join(home, ".claude")
	if dirExists(claudeAgentsSrc) && dirExists(claudeDir) {
		if err := syncMarkdownFiles(agentsDir, claudeAgentsSrc, filepath.Join(claudeDir, "agents")); err != nil {
			return err
		}
	}

	// 4b. Gemini/Antigravity Plugin Agents (<agentsDir>/gemini/agents/)
	geminiDir := filepath.Join(home, ".gemini")
	geminiAgentsSrc := filepath.Join(agentsDir, "gemini", "agents")
	if dirExists(geminiAgentsSrc) && (dirExists(geminiDir) || strings.TrimSpace(os.Getenv("SAGE_GEMINI_PLUGIN")) != "") {
		if geminiPluginErr == nil {
			pluginDir, perr := resolveGeminiPluginDir(home)
			if perr != nil {
				geminiPluginErr = perr
				syncErrs = append(syncErrs, perr)
			} else if err := syncMarkdownFiles(agentsDir, geminiAgentsSrc, filepath.Join(pluginDir, "agents")); err != nil {
				return err
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	// 5. Command Mirrors (<agentsDir>/commands/ -> each harness's own command dir)
	if err := syncHostCommands(agentsDir, home, ompAgentDir); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// 5b. Claude Global Skills (isolated ~/.claude/skills/*, preserving synced/)
	if err := syncClaudeGlobalSkills(agentsDir, home); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// 5c. Scoped Modular Rules (<agentsDir>/rules/*.md -> ~/.claude/rules & Gemini plugin rules)
	if err := syncScopedRules(agentsDir, home); err != nil {
		if geminiPluginErr == nil || err.Error() != geminiPluginErr.Error() {
			syncErrs = append(syncErrs, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// 6. Host MCP Config (<agentsDir>/mcp/)
	if err := syncHostMCPConfig(agentsDir, home, ompAgentDir); err != nil {
		syncErrs = append(syncErrs, err)
	}

	return errors.Join(syncErrs...)
}

// commandMirrorManifest records which command files a harness directory received
// from <agentsDir>/commands, so a later sync can prune exactly those and nothing
// else. It is hidden, so no harness treats it as a command.
const commandMirrorManifest = ".sage-commands.json"

// commandMirrorState is the on-disk manifest body.
type commandMirrorState struct {
	Files []string `json:"files"`
}

// hostCommandDirs returns the markdown slash-command directory of every agent
// harness installed on this host. <agentsDir>/commands is the source of truth
// (harnesses that read the .agents standard scan it directly); the rest keep a
// private directory that must be mirrored.
//
// Verified harness layouts: omp reads ~/.omp/agent/commands (native provider)
// and <cwd>/.agents/commands; Claude Code reads ~/.claude/commands recursively;
// Codex reads ~/.codex/commands; OpenCode reads ~/.config/opencode/commands.
func hostCommandDirs(home, ompAgentDir string) []string {
	candidates := []struct{ probe, dir string }{
		{ompAgentDir, filepath.Join(ompAgentDir, "commands")},
		{filepath.Join(home, ".claude"), filepath.Join(home, ".claude", "commands")},
		{filepath.Join(home, ".codex"), filepath.Join(home, ".codex", "commands")},
		{filepath.Join(home, ".config", "opencode"), filepath.Join(home, ".config", "opencode", "commands")},
	}
	dirs := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if dirExists(c.probe) {
			dirs = append(dirs, c.dir)
		}
	}
	return dirs
}

// syncHostCommands mirrors <agentsDir>/commands/*.md into every harness that
// only reads slash commands from its own directory. Sources are copied (not
// symlinked) so the result works on Windows without symlink privileges, and the
// per-directory manifest lets a later sync prune commands that were deleted
// upstream without ever touching files the operator authored in that harness.
func syncHostCommands(agentsDir, home, ompAgentDir string) error {
	srcDir := filepath.Join(agentsDir, "commands")
	if !dirExists(srcDir) {
		return nil
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return fmt.Errorf("reading %s: %w", srcDir, err)
	}
	realAgentsDir, err := filepath.EvalSymlinks(agentsDir)
	if err != nil {
		realAgentsDir = agentsDir
	}
	if !linksInside(srcDir, realAgentsDir) {
		return nil
	}
	sources := make(map[string]string, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".md") {
			continue
		}
		if _, err := validateResourceName(e.Name()); err != nil {
			continue
		}
		src := filepath.Join(srcDir, e.Name())
		if !linksInside(src, realAgentsDir) {
			continue
		}
		sources[e.Name()] = src
	}
	for _, dstDir := range hostCommandDirs(home, ompAgentDir) {
		if samePath(srcDir, dstDir) {
			continue
		}
		if err := mirrorCommandsInto(srcDir, dstDir, sources); err != nil {
			return err
		}
	}
	return nil
}

// mirrorCommandsInto copies sources into dstDir and prunes files that a previous
// sync placed there but that no longer exist upstream.
func mirrorCommandsInto(srcDir, dstDir string, sources map[string]string) error {
	if err := os.MkdirAll(dstDir, dirMode); err != nil {
		return fmt.Errorf("creating %s: %w", dstDir, err)
	}
	manifestPath := filepath.Join(dstDir, commandMirrorManifest)
	previous := make(map[string]bool)
	prevByCanonical := make(map[string][]string)
	var prevFiles []string
	if data, err := readBoundedFile(manifestPath, maxConfigFileBytes); err == nil {
		var state commandMirrorState
		if jerr := json.Unmarshal(data, &state); jerr == nil {
			for _, name := range state.Files {
				if _, verr := validateResourceName(name); verr == nil {
					if !previous[name] {
						previous[name] = true
						canon := canonicalResourceName(name)
						prevByCanonical[canon] = append(prevByCanonical[canon], name)
						prevFiles = append(prevFiles, name)
					}
				}
			}
		}
	}

	written := make([]string, 0, len(sources))
	currentCanonical := make(map[string]bool, len(sources))
	for name, src := range sources {
		if _, err := validateResourceName(name); err != nil {
			continue
		}
		data, err := readBoundedFile(src, maxConfigFileBytes)
		if err != nil {
			return fmt.Errorf("reading %s: %w", src, err)
		}
		dst := filepath.Join(dstDir, name)
		canon := canonicalResourceName(name)
		_, lerr := os.Lstat(dst)
		if lerr == nil && !isTrackedCommandTarget(dstDir, name, dst, previous, prevByCanonical) && !adoptableMirrorDestination(dst, data) {
			return fmt.Errorf(
				"%s already exists and was not created by sage; move or delete it, then re-run `sage sync` to pick up the %q command",
				dst, strings.TrimSuffix(name, filepath.Ext(name)))
		}
		if err := writeFileAtomic(dst, data, fileMode); err != nil {
			return err
		}
		written = append(written, name)
		currentCanonical[canon] = true
	}
	sort.Strings(written)

	for _, name := range prevFiles {
		if currentCanonical[canonicalResourceName(name)] {
			continue
		}
		if _, err := validateResourceName(name); err != nil {
			continue
		}
		target := filepath.Join(dstDir, name)
		if err := checkNoSymlinkAncestors(dstDir, target); err != nil {
			continue
		}
		if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("removing stale command %s: %w", target, err)
		}
	}

	data, err := json.Marshal(commandMirrorState{Files: written})
	if err != nil {
		return err
	}
	return writeFileAtomic(manifestPath, append(data, '\n'), fileMode)
}

// isTrackedCommandTarget reports whether dst is a command file previously
// written by sage: either an exact manifest match or the same physical file on
// disk as a tracked case-variant (case-insensitive filesystems).
func isTrackedCommandTarget(dstDir, name, dst string, previous map[string]bool, prevByCanonical map[string][]string) bool {
	if previous[name] {
		return true
	}
	dstInfo, err := os.Lstat(dst)
	if err != nil {
		return false
	}
	for _, tracked := range prevByCanonical[canonicalResourceName(name)] {
		if trackedInfo, serr := os.Lstat(filepath.Join(dstDir, tracked)); serr == nil && os.SameFile(dstInfo, trackedInfo) {
			return true
		}
	}
	return false
}

func ensureOMPSkillsLink(targetSkills, ompSkills string) error {
	fi, err := os.Lstat(ompSkills)
	if err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			if dest, rerr := os.Readlink(ompSkills); rerr == nil && samePath(dest, targetSkills) {
				return nil
			}
			if err := os.Remove(ompSkills); err != nil {
				return fmt.Errorf("removing old link %s: %w", ompSkills, err)
			}
		} else {
			// Real directory: migrate any skills not yet in targetSkills, then remove it.
			if entries, rerr := os.ReadDir(ompSkills); rerr == nil {
				for _, e := range entries {
					srcEntry := filepath.Join(ompSkills, e.Name())
					dstEntry := filepath.Join(targetSkills, e.Name())
					if _, lerr := os.Lstat(dstEntry); os.IsNotExist(lerr) {
						_ = os.Rename(srcEntry, dstEntry)
					}
				}
			}
			if err := os.RemoveAll(ompSkills); err != nil {
				return fmt.Errorf("replacing directory %s with link: %w", ompSkills, err)
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("checking %s: %w", ompSkills, err)
	}
	return createLink(targetSkills, ompSkills)
}

func syncMarkdownFiles(rootDir, srcDir, dstDir string) error {
	realRoot, err := filepath.EvalSymlinks(rootDir)
	if err != nil {
		realRoot = rootDir
	}
	if !linksInside(srcDir, realRoot) {
		return nil
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return fmt.Errorf("reading %s: %w", srcDir, err)
	}
	if err := os.MkdirAll(dstDir, dirMode); err != nil {
		return fmt.Errorf("creating %s: %w", dstDir, err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".md") {
			continue
		}
		if _, err := validateResourceName(e.Name()); err != nil {
			continue
		}
		src := filepath.Join(srcDir, e.Name())
		data, err := readContainedFile(rootDir, src, maxConfigFileBytes)
		if err != nil {
			if errors.Is(err, errPathEscapesRoot) {
				continue
			}
			return fmt.Errorf("reading %s: %w", src, err)
		}
		if err := writeFileAtomic(filepath.Join(dstDir, e.Name()), data, fileMode); err != nil {
			return err
		}
	}
	return nil
}

type yamlIndentKey struct {
	indent int
	key    string
}

func advanceYAMLKeyStack(stack []yamlIndentKey, indent int, key string) ([]yamlIndentKey, string) {
	for len(stack) > 0 && stack[len(stack)-1].indent >= indent {
		stack = stack[:len(stack)-1]
	}
	stack = append(stack, yamlIndentKey{indent: indent, key: strings.TrimSpace(key)})
	parts := make([]string, len(stack))
	for i, s := range stack {
		parts[i] = s.key
	}
	return stack, strings.Join(parts, ".")
}

// syncOMPModelsYML writes srcPath (contained within rootDir and bounded by
// maxConfigFileBytes) to dstPath while expanding ${ENV_VAR} / $ENV_VAR
// placeholders from the environment. When an environment variable is unset, any
// existing concrete value for the same full YAML key path in dstPath is preserved
// so host-local API keys are not clobbered by template placeholders.
func syncOMPModelsYML(rootDir, srcPath, dstPath string) error {
	srcBytes, err := readContainedFile(rootDir, srcPath, maxConfigFileBytes)
	if err != nil {
		return fmt.Errorf("reading %s: %w", srcPath, err)
	}

	// Collect existing concrete values keyed by full YAML key path (e.g.
	// "providers.proxy.apiKey") so sibling providers sharing a key name never
	// overwrite each other's secrets. Duplicate paths are marked ambiguous and
	// never reused.
	existingValues := make(map[string]string)
	ambiguousPaths := make(map[string]bool)
	if fi, lerr := os.Lstat(dstPath); lerr == nil && fi.Mode().IsRegular() {
		if existingBytes, err := readBoundedFile(dstPath, maxConfigFileBytes); err == nil {
			var stack []yamlIndentKey
			for _, line := range strings.Split(string(existingBytes), "\n") {
				trimmed := strings.TrimRight(line, "\r")
				if strings.TrimSpace(trimmed) == "" || strings.HasPrefix(strings.TrimSpace(trimmed), "#") {
					continue
				}
				m := yamlKVLineRe.FindStringSubmatch(trimmed)
				if m == nil {
					continue
				}
				var keyPath string
				stack, keyPath = advanceYAMLKeyStack(stack, len(m[1]), m[2])
				val := strings.TrimSpace(m[4])
				if val == "" || envPlaceholderRe.MatchString(val) {
					continue
				}
				if _, seen := existingValues[keyPath]; seen {
					ambiguousPaths[keyPath] = true
					delete(existingValues, keyPath)
				} else if !ambiguousPaths[keyPath] {
					existingValues[keyPath] = m[4]
				}
			}
		}
	}

	lines := strings.Split(string(srcBytes), "\n")
	var srcStack []yamlIndentKey
	for i, rawLine := range lines {
		cr := ""
		line := rawLine
		if strings.HasSuffix(line, "\r") {
			cr = "\r"
			line = strings.TrimSuffix(line, "\r")
		}
		var keyPath, prefix string
		if m := yamlKVLineRe.FindStringSubmatch(line); m != nil {
			srcStack, keyPath = advanceYAMLKeyStack(srcStack, len(m[1]), m[2])
			prefix = m[1] + m[2] + m[3]
		}
		if !envPlaceholderRe.MatchString(line) {
			continue
		}
		allResolved := true
		expanded := envPlaceholderRe.ReplaceAllStringFunc(line, func(tok string) string {
			sub := envPlaceholderRe.FindStringSubmatch(tok)
			name := sub[1]
			if name == "" {
				name = sub[2]
			}
			if val := strings.TrimSpace(os.Getenv(name)); val != "" {
				return val
			}
			allResolved = false
			return tok
		})
		if allResolved {
			lines[i] = expanded + cr
			continue
		}
		if keyPath != "" && prefix != "" {
			if prev, ok := existingValues[keyPath]; ok {
				lines[i] = prefix + prev + cr
				continue
			}
		}
		lines[i] = expanded + cr
	}

	return writeFileAtomic(dstPath, []byte(strings.Join(lines, "\n")), secretFileMode)
}

func syncHostMCPConfig(agentsDir, home, ompAgentDir string) error {
	mcpDir := filepath.Join(agentsDir, "mcp")
	if !dirExists(mcpDir) {
		return nil
	}

	host, _ := os.Hostname()
	if envHost := strings.TrimSpace(os.Getenv("SAGE_HOSTNAME")); envHost != "" {
		host = envHost
	}
	shortHost := strings.ToLower(strings.TrimSpace(host))
	if i := strings.IndexByte(shortHost, '.'); i >= 0 {
		shortHost = shortHost[:i]
	}

	var candidates []string
	if shortHost != "" {
		if _, err := validateResourceName(shortHost); err == nil {
			candidates = append(candidates, filepath.Join(mcpDir, shortHost+".json"))
		}
	}
	candidates = append(candidates, filepath.Join(mcpDir, strings.ToLower(runtime.GOOS)+".json"))

	var srcPath string
	for _, c := range candidates {
		if fileExists(c) {
			srcPath = c
			break
		}
	}
	if srcPath == "" {
		return nil
	}

	srcData, err := readContainedFile(agentsDir, srcPath, maxConfigFileBytes)
	if err != nil {
		if errors.Is(err, errPathEscapesRoot) {
			return nil
		}
		return fmt.Errorf("reading %s: %w", srcPath, err)
	}

	geminiMCP := filepath.Join(home, ".gemini", "config", "mcp_config.json")
	if err := mergeAndWriteMCPConfig(sanitizeAntigravityMCP(srcData), geminiMCP); err != nil {
		return err
	}

	if dirExists(ompAgentDir) {
		ompMCP := filepath.Join(ompAgentDir, "mcp.json")
		if err := mergeAndWriteMCPConfig(srcData, ompMCP); err != nil {
			return err
		}
	}

	return nil
}

func mergeAndWriteMCPConfig(srcData []byte, dstPath string) error {
	var srcMap map[string]any
	if err := json.Unmarshal(srcData, &srcMap); err != nil {
		return writeFileAtomic(dstPath, srcData, secretFileMode)
	}

	dstMap := make(map[string]any)
	if existing, err := os.ReadFile(dstPath); err == nil {
		_ = json.Unmarshal(existing, &dstMap)
	}
	if dstMap == nil {
		dstMap = make(map[string]any)
	}

	for k, v := range srcMap {
		if k == "mcpServers" {
			if srcServers, ok := v.(map[string]any); ok {
				dstMap["mcpServers"] = srcServers
				continue
			}
		}
		dstMap[k] = v
	}

	if _, has := dstMap["mcpServers"]; !has && len(srcMap) > 0 {
		dstMap["mcpServers"] = srcMap
	}

	formatted, err := json.MarshalIndent(dstMap, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling %s: %w", dstPath, err)
	}
	formatted = append(formatted, '\n')
	return writeFileAtomic(dstPath, formatted, secretFileMode)
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

// sanitizeAntigravityMCP filters each server object in mcpServers to the keys
// accepted by Antigravity's mcp_config.json schema (dropping type/timeout/etc.).
func sanitizeAntigravityMCP(srcData []byte) []byte {
	var raw map[string]any
	if err := json.Unmarshal(srcData, &raw); err != nil {
		return srcData
	}
	servers, ok := raw["mcpServers"].(map[string]any)
	if !ok {
		return srcData
	}
	allowed := map[string]bool{
		"command": true, "args": true, "env": true, "cwd": true,
		"url": true, "headers": true, "disabled": true, "variables": true,
	}
	cleaned := make(map[string]any, len(servers))
	for name, val := range servers {
		m, ok := val.(map[string]any)
		if !ok {
			cleaned[name] = val
			continue
		}
		entry := make(map[string]any, len(m))
		for k, v := range m {
			if allowed[k] {
				entry[k] = v
			}
		}
		cleaned[name] = entry
	}
	raw["mcpServers"] = cleaned
	out, err := json.Marshal(raw)
	if err != nil {
		return srcData
	}
	return out
}
