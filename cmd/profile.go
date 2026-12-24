package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

const profileManagedMarkerFile = ".sage-profile-links"

// ProfileDiffEntry describes one resource link or prune operation during
// `sage profile use` or `sage profile clear`.
type ProfileDiffEntry struct {
	Action  string       `json:"action"` // "link", "prune", "unchanged", "skip"
	Kind    ResourceKind `json:"kind"`
	Name    string       `json:"name"`
	Source  string       `json:"source,omitempty"`
	Target  string       `json:"target"`
	Warning string       `json:"warning,omitempty"`
}

// ProfileUseReport is the structured result for `sage profile use` and `clear`.
type ProfileUseReport struct {
	Scope            string             `json:"scope"` // "local" or "global"
	AgentsDir        string             `json:"agents_dir"`
	Requested        []string           `json:"requested_profiles"`
	ExpandedProfiles []string           `json:"expanded_profiles"`
	Preview          bool               `json:"preview,omitempty"`
	Linked           int                `json:"linked"`
	Pruned           int                `json:"pruned"`
	Unchanged        int                `json:"unchanged"`
	Skipped          int                `json:"skipped,omitempty"`
	Changes          []ProfileDiffEntry `json:"changes"`
}

// ProfileListEntry is one row in `sage profile list`.
type ProfileListEntry struct {
	Name         string   `json:"name"`
	Description  string   `json:"description,omitempty"`
	Includes     []string `json:"includes,omitempty"`
	SkillsCount  int      `json:"skills_count"`
	AgentsCount  int      `json:"agents_count"`
	DetectRules  []string `json:"detect_rules,omitempty"`
	ActiveGlobal bool     `json:"active_global"`
	ActiveLocal  bool     `json:"active_local"`
}

// ProfileShowReport is the structured output of `sage profile show <name>`.
type ProfileShowReport struct {
	Name             string   `json:"name"`
	Description      string   `json:"description,omitempty"`
	Includes         []string `json:"includes,omitempty"`
	ExpandedProfiles []string `json:"expanded_profiles"`
	DetectFiles      []string `json:"detect_files,omitempty"`
	DetectGrep       []string `json:"detect_grep,omitempty"`
	Skills           []string `json:"skills"`
	Agents           []string `json:"agents"`
	Tasks            []string `json:"tasks,omitempty"`
	Memories         []string `json:"memories,omitempty"`
}

// ProfileDetectReport is the structured output of `sage profile detect`.
type ProfileDetectReport struct {
	Directory        string                  `json:"directory"`
	MatchedProfiles  []string                `json:"matched_profiles"`
	ExpandedProfiles []string                `json:"expanded_profiles"`
	Matches          []ProfileDetectionMatch `json:"matches"`
}

func newProfileCmd(root *rootOptions) *cobra.Command {
	profileCmd := &cobra.Command{
		Use:     "profile",
		Aliases: []string{"profiles"},
		Short:   "Manage profile-scoped skill and agent loading",
		Long: `Manage profile-scoped skill and agent loading across global (~/.agents)
and project-local (./.agents) workspaces.

Examples:
  sage profile list
  sage profile show game-dev
  sage profile detect
  sage profile use game-dev --preview
  sage profile use --auto
  sage profile use core --global`,
	}

	var listJSON bool
	profileListCmd := &cobra.Command{
		Use:   "list",
		Short: "List all available profiles and their resource counts",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			globalDir := root.resolveGlobalAgentsDir()
			globalCfg, err := LoadConfig(globalDir)
			if err != nil {
				return err
			}
			localCfg, _ := LoadConfig(".agents")

			entries := buildProfileListEntries(globalCfg, localCfg)
			out := root.stdout()
			if listJSON {
				return writeJSON(out, entries)
			}
			if len(entries) == 0 {
				_, err := fmt.Fprintln(out, "No profiles defined in manifest.")
				return err
			}

			w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "PROFILE\tINCLUDES\tSKILLS\tAGENTS\tACTIVE\tDESCRIPTION")
			for _, e := range entries {
				inc := "-"
				if len(e.Includes) > 0 {
					inc = strings.Join(e.Includes, ",")
				}
				active := "-"
				switch {
				case e.ActiveGlobal && e.ActiveLocal:
					active = "global,local"
				case e.ActiveGlobal:
					active = "global"
				case e.ActiveLocal:
					active = "local"
				}
				_, _ = fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%s\t%s\n",
					e.Name, inc, e.SkillsCount, e.AgentsCount, active, e.Description)
			}
			return w.Flush()
		},
	}
	profileListCmd.Flags().BoolVar(&listJSON, "json", false, "output as JSON")

	var showJSON bool
	profileShowCmd := &cobra.Command{
		Use:               "show <profile>",
		Short:             "Show skills, agents, and detection criteria for a profile",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeProfileNames(root),
		RunE: func(cmd *cobra.Command, args []string) error {
			globalDir := root.resolveGlobalAgentsDir()
			cfg, err := LoadConfig(globalDir)
			if err != nil {
				return err
			}
			validated, err := cfg.ValidateProfiles(args[:1])
			if err != nil {
				return err
			}
			name := validated[0]
			spec, _ := lookupProfileSpec(cfg.Profiles, name)
			expanded := cfg.ExpandProfiles([]string{name})

			report := ProfileShowReport{
				Name:             name,
				Description:      spec.Description,
				Includes:         spec.Includes,
				ExpandedProfiles: expanded,
				DetectFiles:      spec.DetectFiles,
				DetectGrep:       spec.DetectGrep,
				Skills:           resourceNames(cfg.FilterResourcesByProfiles(KindSkill, []string{name})),
				Agents:           cfg.ProfileAgentNames([]string{name}),
				Tasks:            resourceNames(cfg.FilterResourcesByProfiles(KindTask, []string{name})),
				Memories:         resourceNames(cfg.FilterResourcesByProfiles(KindMemory, []string{name})),
			}

			out := root.stdout()
			if showJSON {
				return writeJSON(out, report)
			}

			_, _ = fmt.Fprintf(out, "Profile: %s\n", report.Name)
			if report.Description != "" {
				_, _ = fmt.Fprintf(out, "  Description: %s\n", report.Description)
			}
			if len(report.Includes) > 0 {
				_, _ = fmt.Fprintf(out, "  Includes:    %s (expanded: %s)\n", strings.Join(report.Includes, ", "), strings.Join(report.ExpandedProfiles, ", "))
			}
			if len(report.DetectFiles) > 0 {
				_, _ = fmt.Fprintf(out, "  DetectFiles: %s\n", strings.Join(report.DetectFiles, ", "))
			}
			if len(report.DetectGrep) > 0 {
				_, _ = fmt.Fprintf(out, "  DetectGrep:  %s\n", strings.Join(report.DetectGrep, ", "))
			}
			_, _ = fmt.Fprintf(out, "  Skills (%d): %s\n", len(report.Skills), strings.Join(report.Skills, ", "))
			_, _ = fmt.Fprintf(out, "  Agents (%d): %s\n", len(report.Agents), strings.Join(report.Agents, ", "))
			return nil
		},
	}
	profileShowCmd.Flags().BoolVar(&showJSON, "json", false, "output as JSON")

	var detectJSON bool
	profileDetectCmd := &cobra.Command{
		Use:   "detect [dir]",
		Short: "Detect matching profiles for a project directory",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetDir := "."
			if len(args) == 1 {
				targetDir = args[0]
			}
			absDir, err := filepath.Abs(targetDir)
			if err != nil {
				absDir = filepath.Clean(targetDir)
			}

			globalDir := root.resolveGlobalAgentsDir()
			cfg, err := LoadConfig(globalDir)
			if err != nil {
				return err
			}

			matches, err := cfg.DetectProfiles(absDir)
			if err != nil {
				return err
			}
			var matchedNames []string
			for _, m := range matches {
				matchedNames = append(matchedNames, m.Profile)
			}
			expanded := cfg.ExpandProfiles(matchedNames)

			report := ProfileDetectReport{
				Directory:        absDir,
				MatchedProfiles:  matchedNames,
				ExpandedProfiles: expanded,
				Matches:          matches,
			}

			out := root.stdout()
			if detectJSON {
				return writeJSON(out, report)
			}
			if len(matches) == 0 {
				_, err := fmt.Fprintf(out, "No profiles detected in %s.\n", absDir)
				return err
			}
			_, _ = fmt.Fprintf(out, "Detected profiles in %s: %s (expanded: %s)\n",
				absDir, strings.Join(matchedNames, ", "), strings.Join(expanded, ", "))
			for _, m := range matches {
				_, _ = fmt.Fprintf(out, "  ✓ %-12s (%s)\n", m.Profile, strings.Join(m.Reasons, "; "))
			}
			return nil
		},
	}
	profileDetectCmd.Flags().BoolVar(&detectJSON, "json", false, "output as JSON")

	var useAuto bool
	var useGlobal bool
	var usePreview bool
	var useJSON bool
	profileUseCmd := &cobra.Command{
		Use:               "use [<profile>...]",
		Short:             "Activate one or more profiles in ./.agents (or ~/.agents with --global)",
		Args:              cobra.ArbitraryArgs,
		ValidArgsFunction: completeProfileNames(root),
		RunE: func(cmd *cobra.Command, args []string) error {
			globalDir := root.resolveGlobalAgentsDir()
			globalCfg, err := LoadConfig(globalDir)
			if err != nil {
				return err
			}

			requested := args
			if useAuto {
				if len(requested) > 0 {
					return usageErrorf("cannot combine positional profile names with --auto")
				}
				// If ./.agents/sage.yaml already declares active_profiles, honor it first.
				if localCfg, lerr := LoadConfig(".agents"); lerr == nil && len(localCfg.ActiveProfiles) > 0 {
					requested = localCfg.ActiveProfiles
				} else {
					matches, derr := globalCfg.DetectProfiles(".")
					if derr != nil {
						return derr
					}
					for _, m := range matches {
						requested = append(requested, m.Profile)
					}
				}
				if len(requested) == 0 {
					if useJSON {
						return writeJSON(root.stdout(), ProfileUseReport{
							Scope:     "local",
							AgentsDir: ".agents",
							Preview:   usePreview,
							Changes:   []ProfileDiffEntry{},
						})
					}
					if root.isQuiet() {
						return nil
					}
					if usePreview {
						_, err := fmt.Fprintln(root.stdout(), "No matching profiles detected for current directory.")
						return err
					}
					root.infoln("No matching profiles detected for current directory.")
					return nil
				}
			}

			validated, err := globalCfg.ValidateProfiles(requested)
			if err != nil {
				return err
			}

			reportOut := root.stderr()
			if useJSON || usePreview {
				reportOut = root.stdout()
			}
			quiet := root.isQuiet()
			if usePreview {
				quiet = false
			}

			if useGlobal {
				return executeGlobalProfileUse(globalDir, globalCfg, validated, usePreview, useJSON, quiet, reportOut)
			}
			targetLocalDir := ".agents"
			if cmd.Root().PersistentFlags().Changed("agents-dir") && !isGlobalAgentsDir(root.agentsDir) {
				targetLocalDir = root.agentsDir
			}
			return executeLocalProfileUse(globalDir, globalCfg, targetLocalDir, validated, usePreview, useJSON, quiet, reportOut)
		},
	}
	profileUseCmd.Flags().BoolVar(&useAuto, "auto", false, "auto-detect profiles from current directory or .agents/sage.yaml")
	profileUseCmd.Flags().BoolVar(&useGlobal, "global", false, "apply profile filter to global ~/.agents instead of ./.agents")
	profileUseCmd.Flags().BoolVarP(&usePreview, "preview", "n", false, "show link/prune changes without modifying disk")
	profileUseCmd.Flags().BoolVar(&useJSON, "json", false, "output report as JSON")

	var clearGlobal bool
	var clearPreview bool
	var clearJSON bool
	profileClearCmd := &cobra.Command{
		Use:   "clear",
		Short: "Clear active profiles in ./.agents (or restore all global resources with --global)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			globalDir := root.resolveGlobalAgentsDir()
			globalCfg, err := LoadConfig(globalDir)
			if err != nil {
				return err
			}
			reportOut := root.stderr()
			if clearJSON || clearPreview {
				reportOut = root.stdout()
			}
			quiet := root.isQuiet() && !clearPreview
			if clearGlobal {
				return executeGlobalProfileClearQuiet(globalDir, globalCfg, clearPreview, clearJSON, quiet, reportOut)
			}
			targetLocalDir := ".agents"
			if cmd.Root().PersistentFlags().Changed("agents-dir") && !isGlobalAgentsDir(root.agentsDir) {
				targetLocalDir = root.agentsDir
			}
			return executeLocalProfileClearQuiet(targetLocalDir, clearPreview, clearJSON, quiet, reportOut)
		},
	}
	profileClearCmd.Flags().BoolVar(&clearGlobal, "global", false, "clear global profile filter and restore all catalog resources")
	profileClearCmd.Flags().BoolVarP(&clearPreview, "preview", "n", false, "show changes without modifying disk")
	profileClearCmd.Flags().BoolVar(&clearJSON, "json", false, "output report as JSON")

	var hookPreview bool
	var hookJSON bool
	profileInitHookCmd := &cobra.Command{
		Use:   "init-hook",
		Short: "Install a git post-checkout hook for automatic worktree profile materialization",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			reportOut := root.stderr()
			if hookJSON || hookPreview {
				reportOut = root.stdout()
			}
			if root.isQuiet() && !hookJSON && !hookPreview {
				reportOut = io.Discard
			}
			return installGitPostCheckoutHookContext(cmd.Context(), ".", hookPreview, hookJSON, reportOut)
		},
	}
	profileInitHookCmd.Flags().BoolVarP(&hookPreview, "preview", "n", false, "preview hook installation without writing")
	profileInitHookCmd.Flags().BoolVar(&hookJSON, "json", false, "output as JSON")

	profileCmd.AddCommand(
		profileListCmd,
		profileShowCmd,
		profileDetectCmd,
		profileUseCmd,
		profileClearCmd,
		profileInitHookCmd,
	)
	return profileCmd
}

// resourceActive reports whether r of kind belongs to the active resource set.
//
// Commands are harness-level shortcuts that sage discovers from a `commands/`
// directory, so they usually carry no profile — and a resource with no profiles
// matches no profile. An unprofiled command therefore stays active; a command
// that names profiles follows them like every other kind.
func resourceActive(kind ResourceKind, r Resource, expanded []string) bool {
	if ResourceMatchesProfiles(r, expanded) {
		return true
	}
	return kind == KindCommand && len(r.Profiles) == 0
}

func catalogRoot(baseAgentsDir string) string {
	return filepath.Join(baseAgentsDir, "catalog")
}

func syncInstallRoot(baseAgentsDir string, cfg *Config) string {
	if cfg != nil && len(cfg.ActiveProfiles) > 0 && isGlobalAgentsDir(baseAgentsDir) {
		return catalogRoot(baseAgentsDir)
	}
	return baseAgentsDir
}

// seedCatalogFromActive ensures that before a global profile filter prunes
// inactive entries from <agentsDir>/<subDir(kind)>, every existing entry is
// preserved inside <agentsDir>/catalog/<subDir(kind)>/<name>.
func seedCatalogFromActive(baseAgentsDir string, cfg *Config) error {
	if cfg == nil {
		return nil
	}
	catRoot := catalogRoot(baseAgentsDir)
	for _, kind := range allResourceKinds {
		for _, r := range cfg.Resources(kind) {
			activePath, err := containedResourceDestination(baseAgentsDir, kind, r.Name)
			if err != nil {
				continue
			}
			catPath, err := containedResourceDestination(catRoot, kind, r.Name)
			if err != nil {
				continue
			}
			// If catalog already has it, skip.
			if _, cerr := os.Lstat(catPath); cerr == nil {
				continue
			}
			fi, aerr := os.Lstat(activePath)
			if aerr != nil {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(catPath), dirMode); err != nil {
				return err
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				target, rerr := os.Readlink(activePath)
				if rerr == nil {
					if !filepath.IsAbs(target) {
						target = filepath.Join(filepath.Dir(activePath), target)
					}
					if !samePath(target, catPath) {
						_ = createLink(target, catPath)
						continue
					}
				}
			}
			// Move real directory/file into catalog and replace activePath with link.
			if err := os.Rename(activePath, catPath); err != nil {
				if err := copyDir(activePath, catPath); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// resolveCatalogResourceSource locates the on-disk source for r in globalDir:
// 1. <globalDir>/catalog/<subDir(kind)>/<name>
// 2. <globalDir>/<subDir(kind)>/<name>
// 3. r.LocalPath + r.Path
// localPaths may be nil, in which case r.LocalPath is resolved fresh.
func resolveCatalogResourceSource(globalDir string, kind ResourceKind, r Resource, localPaths map[string]string) (string, error) {
	catPath, err := containedResourceDestination(catalogRoot(globalDir), kind, r.Name)
	if err == nil {
		if _, serr := os.Stat(catPath); serr == nil {
			return catPath, nil
		}
	}
	directPath, err := containedResourceDestination(globalDir, kind, r.Name)
	if err == nil {
		if _, serr := os.Stat(directPath); serr == nil {
			return directPath, nil
		}
	}
	if r.LocalPath != "" {
		resolved, lerr := resolveLocalPathCached(r.LocalPath, localPaths)
		if lerr == nil && resolved != "" {
			src := resolved
			if r.Path != "" && r.Path != "." {
				src = filepath.Join(resolved, filepath.FromSlash(r.Path))
			}
			if _, serr := os.Stat(src); serr == nil {
				return src, nil
			}
		}
	}
	return "", fmt.Errorf("%s %q is not installed in %s (run 'sage sync' first)", kind, r.Name, globalDir)
}

// profileAction is one mutation the reconciler applies to the active resource
// tree: link an active resource to its catalog copy, or prune an inactive one.
// Keeping the decision as data lets `sage sync --preview` report exactly the
// entries a sync would relink or prune, so plan and apply cannot drift apart.
type profileAction struct {
	Action string       // "link" or "prune"
	Kind   ResourceKind // resource kind the action belongs to
	Name   string       // resource name
	Source string       // link: path the active entry should point at
	Target string       // absolute path in the active tree
}

// planProfileActivation computes the active-tree actions the reconciler would
// apply for cfg. It never writes to disk. The caller must run
// seedCatalogFromActive first when it intends to apply the plan, because
// seeding changes which catalog sources exist.
func planProfileActivation(globalDir string, cfg *Config) (ProfileUseReport, []profileAction) {
	expanded := cfg.ExpandProfiles(cfg.ActiveProfiles)
	report := ProfileUseReport{ExpandedProfiles: expanded, Changes: []ProfileDiffEntry{}}
	var actions []profileAction

	home, _ := os.UserHomeDir()
	isGlobal := home != "" && samePath(globalDir, filepath.Join(home, ".agents"))
	geminiConfigRoot := ""
	if isGlobal {
		geminiConfigRoot = filepath.Join(home, ".gemini", "config")
	}

	for _, kind := range allResourceKinds {
		for _, r := range cfg.Resources(kind) {
			active := resourceActive(kind, r, expanded)
			dst, err := containedResourceDestination(globalDir, kind, r.Name)
			if err != nil {
				continue
			}
			catSrc, _ := containedResourceDestination(catalogRoot(globalDir), kind, r.Name)
			if _, serr := os.Stat(catSrc); serr != nil {
				if resolved, rerr := resolveCatalogResourceSource(globalDir, kind, r, nil); rerr == nil {
					catSrc = resolved
				}
			}
			// The catalog entry of a locally-sourced resource is itself a link,
			// so pointing the active entry at it would spend one of the two
			// reparse points Windows lets a single open traverse. Link to the
			// resource's real path instead; the catalog stays authoritative.
			catSrc = linkSourceTarget(catSrc)

			_, dstErr := os.Lstat(dst)
			dstExists := dstErr == nil

			if active {
				if dstExists && symlinkTargetIs(dst, catSrc) {
					report.Unchanged++
					continue
				}
				report.Linked++
				report.Changes = append(report.Changes, ProfileDiffEntry{
					Action: "link",
					Kind:   kind,
					Name:   r.Name,
					Source: catSrc,
					Target: dst,
				})
				if catSrc != "" {
					actions = append(actions, profileAction{Action: "link", Kind: kind, Name: r.Name, Source: catSrc, Target: dst})
				}
			} else {
				if dstExists {
					report.Pruned++
					report.Changes = append(report.Changes, ProfileDiffEntry{
						Action: "prune",
						Kind:   kind,
						Name:   r.Name,
						Target: dst,
					})
					actions = append(actions, profileAction{Action: "prune", Kind: kind, Name: r.Name, Target: dst})
				}
				if kind == KindSkill && geminiConfigRoot != "" {
					if gemDst, gerr := containedResourceDestination(geminiConfigRoot, KindSkill, r.Name); gerr == nil {
						if _, stErr := os.Lstat(gemDst); stErr == nil {
							if !dstExists {
								report.Pruned++
								report.Changes = append(report.Changes, ProfileDiffEntry{
									Action: "prune",
									Kind:   kind,
									Name:   r.Name,
									Target: gemDst,
								})
							}
							actions = append(actions, profileAction{Action: "prune", Kind: kind, Name: r.Name, Target: gemDst})
						}
					}
				}
			}
		}
	}
	return report, actions
}

// applyProfileActivation performs the plan planProfileActivation computed.
func applyProfileActivation(actions []profileAction) error {
	for _, a := range actions {
		switch a.Action {
		case "link":
			if a.Source == "" {
				continue
			}
			if _, err := os.Lstat(a.Target); err == nil {
				_ = os.RemoveAll(a.Target)
			}
			if err := createLink(a.Source, a.Target); err != nil {
				return err
			}
		case "prune":
			_ = os.RemoveAll(a.Target)
		}
	}
	return nil
}

func reconcileGlobalActiveProfiles(globalDir string, cfg *Config, preview bool) (ProfileUseReport, error) {
	if !preview {
		if err := seedCatalogFromActive(globalDir, cfg); err != nil {
			return ProfileUseReport{
				Scope:            "global",
				AgentsDir:        globalDir,
				Requested:        cfg.ActiveProfiles,
				ExpandedProfiles: cfg.ExpandProfiles(cfg.ActiveProfiles),
				Preview:          preview,
				Changes:          []ProfileDiffEntry{},
			}, err
		}
	}

	report, actions := planProfileActivation(globalDir, cfg)
	report.Scope = "global"
	report.AgentsDir = globalDir
	report.Requested = cfg.ActiveProfiles
	report.Preview = preview

	if !preview {
		if err := applyProfileActivation(actions); err != nil {
			return report, err
		}
		// Harness mirroring targets the user's global harnesses; a project-local
		// .agents run must never write into ~/.claude or ~/.gemini.
		home, _ := os.UserHomeDir()
		if home != "" && samePath(globalDir, filepath.Join(home, ".agents")) {
			_ = mirrorExistingSkills(globalDir)
			_ = syncClaudeGlobalSkills(globalDir, home)
		}
	}
	return report, nil
}

func executeGlobalProfileUse(globalDir string, cfg *Config, profiles []string, preview, asJSON, quiet bool, out io.Writer) error {
	cfg.ActiveProfiles = profiles
	report, err := reconcileGlobalActiveProfiles(globalDir, cfg, preview)
	if err != nil {
		return err
	}
	if !preview {
		if err := cfg.Save(globalDir); err != nil {
			return err
		}
	}
	return renderProfileUseReport(out, report, asJSON, quiet)
}

func executeGlobalProfileClear(globalDir string, cfg *Config, preview, asJSON bool, out io.Writer) error {
	return executeGlobalProfileClearQuiet(globalDir, cfg, preview, asJSON, false, out)
}

func executeGlobalProfileClearQuiet(globalDir string, cfg *Config, preview, asJSON, quiet bool, out io.Writer) error {
	allProfiles := cfg.KnownProfiles()
	cfg.ActiveProfiles = allProfiles
	report, err := reconcileGlobalActiveProfiles(globalDir, cfg, preview)
	if err != nil {
		return err
	}
	cfg.ActiveProfiles = nil
	report.Requested = nil
	report.ExpandedProfiles = nil
	if !preview {
		if err := cfg.Save(globalDir); err != nil {
			return err
		}
	}
	return renderProfileUseReport(out, report, asJSON, quiet)
}

func executeLocalProfileUse(globalDir string, globalCfg *Config, localAgentsDir string, profiles []string, preview, asJSON, quiet bool, out io.Writer) error {
	expanded := globalCfg.ExpandProfiles(profiles)
	absLocalDir, err := filepath.Abs(localAgentsDir)
	if err != nil {
		absLocalDir = filepath.Clean(localAgentsDir)
	}

	report := ProfileUseReport{
		Scope:            "local",
		AgentsDir:        localAgentsDir,
		Requested:        profiles,
		ExpandedProfiles: expanded,
		Preview:          preview,
		Changes:          []ProfileDiffEntry{},
	}

	desired := make(map[string]Resource) // "<kind>:<name>" -> Resource
	activeByKind := make(map[ResourceKind][]Resource, len(allResourceKinds))
	expandedSet := profileSet(expanded)
	for _, kind := range allResourceKinds {
		var list []Resource
		for _, r := range globalCfg.Resources(kind) {
			if resourceMatchesProfileSet(r, expandedSet) || (kind == KindCommand && len(r.Profiles) == 0) {
				list = append(list, r)
				desired[string(kind)+":"+r.Name] = r
			}
		}
		activeByKind[kind] = list
	}

	previouslyManaged := readProfileManagedMarker(absLocalDir)
	var nextManaged []string
	localPaths := make(map[string]string)

	// 1. Link desired resources.
	for _, kind := range allResourceKinds {
		for _, r := range activeByKind[kind] {
			key := string(kind) + ":" + r.Name
			nextManaged = append(nextManaged, key)

			src, serr := resolveCatalogResourceSource(globalDir, kind, r, localPaths)
			if serr != nil {
				// A single unavailable source must never fail the whole switch:
				// the other resources are still worth materializing.
				report.Skipped++
				report.Changes = append(report.Changes, ProfileDiffEntry{
					Action:  "skip",
					Kind:    kind,
					Name:    r.Name,
					Target:  filepath.Join(localAgentsDir, subDir(kind), r.Name),
					Warning: serr.Error(),
				})
				continue
			}
			dst, derr := containedResourceDestination(absLocalDir, kind, r.Name)
			if derr != nil {
				report.Skipped++
				report.Changes = append(report.Changes, ProfileDiffEntry{
					Action:  "skip",
					Kind:    kind,
					Name:    r.Name,
					Warning: derr.Error(),
				})
				continue
			}
			// resolveCatalogResourceSource answers the catalog entry, which is
			// itself a link for locally-sourced resources. Link the project tree
			// to the resource's real path so it stays traversable on a host that
			// refuses two reparse points in one open.
			src = linkSourceTarget(src)

			if fi, lerr := os.Lstat(dst); lerr == nil {
				if fi.Mode()&os.ModeSymlink != 0 && symlinkTargetIs(dst, src) {
					report.Unchanged++
					continue
				}
				// Do not overwrite user-authored non-symlink directory unless previously managed.
				if fi.Mode()&os.ModeSymlink == 0 && !previouslyManaged[key] {
					report.Unchanged++
					continue
				}
			}

			report.Linked++
			report.Changes = append(report.Changes, ProfileDiffEntry{
				Action: "link",
				Kind:   kind,
				Name:   r.Name,
				Source: src,
				Target: dst,
			})
			if !preview {
				_ = os.RemoveAll(dst)
				if err := createLink(src, dst); err != nil {
					return err
				}
			}
		}
	}

	// 1b. Link standalone .md agents declared in ProfileSpec.Agents from <globalDir>/agents/<name>.md.
	for _, agentName := range globalCfg.ProfileAgentNames(profiles) {
		if _, err := validateResourceName(agentName); err != nil {
			report.Skipped++
			report.Changes = append(report.Changes, ProfileDiffEntry{
				Action:  "skip",
				Kind:    KindAgent,
				Name:    agentName,
				Warning: err.Error(),
			})
			continue
		}
		key := "agent-md:" + agentName
		if _, isDirAgent := desired[string(KindAgent)+":"+agentName]; isDirAgent {
			continue
		}
		srcMD, serr := containedResourceDestination(globalDir, KindAgent, agentName+".md")
		if serr != nil {
			report.Skipped++
			report.Changes = append(report.Changes, ProfileDiffEntry{
				Action:  "skip",
				Kind:    KindAgent,
				Name:    agentName,
				Warning: serr.Error(),
			})
			continue
		}
		if _, serr := os.Stat(srcMD); serr != nil {
			continue
		}
		dstMD, derr := containedResourceDestination(absLocalDir, KindAgent, agentName+".md")
		if derr != nil {
			report.Skipped++
			report.Changes = append(report.Changes, ProfileDiffEntry{
				Action:  "skip",
				Kind:    KindAgent,
				Name:    agentName,
				Warning: derr.Error(),
			})
			continue
		}
		desired[key] = Resource{Name: agentName}
		nextManaged = append(nextManaged, key)
		srcMD = linkSourceTarget(srcMD)
		if fi, lerr := os.Lstat(dstMD); lerr == nil {
			if fi.Mode()&os.ModeSymlink != 0 && symlinkTargetIs(dstMD, srcMD) {
				report.Unchanged++
				continue
			}
			if fi.Mode()&os.ModeSymlink == 0 && !previouslyManaged[key] {
				report.Unchanged++
				continue
			}
		}
		report.Linked++
		report.Changes = append(report.Changes, ProfileDiffEntry{
			Action: "link",
			Kind:   KindAgent,
			Name:   agentName,
			Source: srcMD,
			Target: dstMD,
		})
		if !preview {
			_ = os.RemoveAll(dstMD)
			if err := createLink(srcMD, dstMD); err != nil {
				return err
			}
		}
	}

	// 2. Prune previously managed links that are no longer in the desired set.
	var prevKeys []string
	for k := range previouslyManaged {
		prevKeys = append(prevKeys, k)
	}
	sort.Strings(prevKeys)
	for _, key := range prevKeys {
		if _, stillWanted := desired[key]; stillWanted {
			continue
		}
		kind, name, dst, derr := resolveManagedKeyDestination(absLocalDir, key)
		if derr != nil {
			continue
		}
		fi, lerr := os.Lstat(dst)
		if lerr != nil || fi.Mode()&os.ModeSymlink == 0 {
			continue
		}
		report.Pruned++
		report.Changes = append(report.Changes, ProfileDiffEntry{
			Action: "prune",
			Kind:   kind,
			Name:   name,
			Target: dst,
		})
		if !preview {
			_ = os.Remove(dst)
		}
	}

	if !preview {
		localCfg, lerr := LoadConfig(absLocalDir)
		if lerr != nil {
			localCfg = &Config{SchemaVersion: CurrentSchemaVersion}
		}
		localCfg.ActiveProfiles = profiles
		if err := localCfg.Save(absLocalDir); err != nil {
			return err
		}
		if err := writeProfileManagedMarker(absLocalDir, nextManaged); err != nil {
			return err
		}
		if err := ensureLocalAgentsGitignore(absLocalDir); err != nil {
			return err
		}
		if err := ensureLocalClaudeSkillsBridge(absLocalDir); err != nil {
			return err
		}
	}

	return renderProfileUseReport(out, report, asJSON, quiet)
}

func executeLocalProfileClear(localAgentsDir string, preview, asJSON bool, out io.Writer) error {
	return executeLocalProfileClearQuiet(localAgentsDir, preview, asJSON, false, out)
}

func executeLocalProfileClearQuiet(localAgentsDir string, preview, asJSON, quiet bool, out io.Writer) error {
	absLocalDir, err := filepath.Abs(localAgentsDir)
	if err != nil {
		absLocalDir = filepath.Clean(localAgentsDir)
	}
	report := ProfileUseReport{
		Scope:     "local",
		AgentsDir: localAgentsDir,
		Preview:   preview,
		Changes:   []ProfileDiffEntry{},
	}

	previouslyManaged := readProfileManagedMarker(absLocalDir)
	var prevKeys []string
	for k := range previouslyManaged {
		prevKeys = append(prevKeys, k)
	}
	sort.Strings(prevKeys)

	for _, key := range prevKeys {
		kind, name, dst, derr := resolveManagedKeyDestination(absLocalDir, key)
		if derr != nil {
			continue
		}
		fi, lerr := os.Lstat(dst)
		if lerr != nil || fi.Mode()&os.ModeSymlink == 0 {
			continue
		}
		report.Pruned++
		report.Changes = append(report.Changes, ProfileDiffEntry{
			Action: "prune",
			Kind:   kind,
			Name:   name,
			Target: dst,
		})
		if !preview {
			_ = os.Remove(dst)
		}
	}

	if !preview {
		if localCfg, lerr := LoadConfig(absLocalDir); lerr == nil {
			localCfg.ActiveProfiles = nil
			_ = localCfg.Save(absLocalDir)
		}
		_ = os.Remove(filepath.Join(absLocalDir, profileManagedMarkerFile))
		removeLocalClaudeSkillsBridge(absLocalDir)
	}

	return renderProfileUseReport(out, report, asJSON, quiet)
}

func resolveManagedKeyDestination(absLocalDir, key string) (ResourceKind, string, string, error) {
	kindStr, name, ok := strings.Cut(key, ":")
	if !ok {
		return "", "", "", fmt.Errorf("invalid key %q", key)
	}
	if kindStr == "agent-md" {
		if _, err := validateResourceName(name); err != nil {
			return "", "", "", err
		}
		return KindAgent, name, filepath.Join(absLocalDir, "agents", name+".md"), nil
	}
	kind := ResourceKind(kindStr)
	dst, err := containedResourceDestination(absLocalDir, kind, name)
	return kind, name, dst, err
}

func runLocalProfileSync(root *rootOptions, localAgentsDir string, localCfg *Config, preview, asJSON bool) error {
	globalDir := root.resolveGlobalAgentsDir()
	globalCfg, err := LoadConfig(globalDir)
	if err != nil {
		return err
	}
	validated, err := globalCfg.ValidateProfiles(localCfg.ActiveProfiles)
	if err != nil {
		return err
	}
	out := root.stderr()
	if asJSON || preview {
		out = root.stdout()
	}
	quiet := root.isQuiet() && !preview
	return executeLocalProfileUse(globalDir, globalCfg, localAgentsDir, validated, preview, asJSON, quiet, out)
}

func sameSymlinkTarget(linkPath, wantTarget string) bool {
	got, err := os.Readlink(linkPath)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(got) {
		got = filepath.Join(filepath.Dir(linkPath), got)
	}
	if samePath(got, wantTarget) {
		return true
	}
	evalGot, err1 := filepath.EvalSymlinks(linkPath)
	evalWant, err2 := filepath.EvalSymlinks(wantTarget)
	return err1 == nil && err2 == nil && samePath(evalGot, evalWant)
}

// linkSourceTarget resolves a link source to the resource's own path so the
// installed link is one hop from the content. A catalog entry is itself a link
// for locally-sourced resources, and Windows refuses to traverse two reparse
// points in a single open, so linking at the catalog entry strands the resource
// behind an untraversable chain. An unresolvable source is returned unchanged:
// a broken source must still install as a broken link rather than disappear.
func linkSourceTarget(src string) string {
	if src == "" {
		return src
	}
	real, err := filepath.EvalSymlinks(src)
	if err != nil {
		return src
	}
	return real
}

// symlinkTargetIs reports whether the symlink at linkPath points at want
// directly, without following the chain behind either path. Matched through
// EvalSymlinks a two-hop chain would count as current and never be repaired by
// the next reconciliation, which is precisely the install a single-hop host
// cannot read.
func symlinkTargetIs(linkPath, want string) bool {
	got, err := os.Readlink(linkPath)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(got) {
		got = filepath.Join(filepath.Dir(linkPath), got)
	}
	return samePath(got, want)
}

func readProfileManagedMarker(localAgentsDir string) map[string]bool {
	out := make(map[string]bool)
	data, err := os.ReadFile(filepath.Join(localAgentsDir, profileManagedMarkerFile))
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			out[line] = true
		}
	}
	return out
}

func writeProfileManagedMarker(localAgentsDir string, keys []string) error {
	sort.Strings(keys)
	content := strings.Join(keys, "\n")
	if content != "" {
		content += "\n"
	}
	return writeFileAtomic(filepath.Join(localAgentsDir, profileManagedMarkerFile), []byte(content), fileMode)
}

func ensureLocalAgentsGitignore(localAgentsDir string) error {
	gitignorePath := filepath.Join(localAgentsDir, ".gitignore")
	if _, err := os.Stat(gitignorePath); err == nil {
		return nil
	}
	body := "# Managed by sage profile — ignore materialized profile state by default\n# Run 'git add -f .agents/sage.yaml' to pin active_profiles in git.\n*\n"
	return writeFileAtomic(gitignorePath, []byte(body), fileMode)
}

func renderProfileUseReport(out io.Writer, report ProfileUseReport, asJSON, quiet bool) error {
	if asJSON {
		return writeJSON(out, report)
	}
	if quiet {
		return nil
	}
	prefix := "Activated"
	if report.Preview {
		prefix = "Preview"
	}
	if len(report.Requested) == 0 {
		_, _ = fmt.Fprintf(out, "%s profile clear in %s (%s): -%d pruned\n",
			prefix, report.AgentsDir, report.Scope, report.Pruned)
	} else {
		_, _ = fmt.Fprintf(out, "%s profiles [%s] (expanded: %s) in %s (%s): +%d linked, -%d pruned, =%d unchanged",
			prefix,
			strings.Join(report.Requested, ", "),
			strings.Join(report.ExpandedProfiles, ", "),
			report.AgentsDir,
			report.Scope,
			report.Linked,
			report.Pruned,
			report.Unchanged,
		)
		if report.Skipped > 0 {
			_, _ = fmt.Fprintf(out, ", !%d skipped", report.Skipped)
		}
		_, _ = fmt.Fprintln(out)
	}
	for _, c := range report.Changes {
		switch c.Action {
		case "prune":
			_, _ = fmt.Fprintf(out, "  - %s %s\n", c.Kind, c.Name)
		case "skip":
			_, _ = fmt.Fprintf(out, "  ! %s %s (%s)\n", c.Kind, c.Name, c.Warning)
		default:
			_, _ = fmt.Fprintf(out, "  + %s %s\n", c.Kind, c.Name)
		}
	}
	return nil
}

func buildProfileListEntries(globalCfg, localCfg *Config) []ProfileListEntry {
	if globalCfg == nil {
		return nil
	}
	names := globalCfg.KnownProfiles()
	globalActive := make(map[string]bool)
	if globalCfg != nil {
		for _, p := range globalCfg.ExpandProfiles(globalCfg.ActiveProfiles) {
			globalActive[p] = true
		}
	}
	localActive := make(map[string]bool)
	if localCfg != nil {
		for _, p := range globalCfg.ExpandProfiles(localCfg.ActiveProfiles) {
			localActive[p] = true
		}
	}

	var entries []ProfileListEntry
	for _, name := range names {
		spec, _ := lookupProfileSpec(globalCfg.Profiles, name)
		var rules []string
		for _, f := range spec.DetectFiles {
			rules = append(rules, "file:"+f)
		}
		for _, g := range spec.DetectGrep {
			rules = append(rules, "grep:"+g)
		}
		entries = append(entries, ProfileListEntry{
			Name:         name,
			Description:  spec.Description,
			Includes:     spec.Includes,
			SkillsCount:  len(globalCfg.FilterResourcesByProfiles(KindSkill, []string{name})),
			AgentsCount:  len(globalCfg.ProfileAgentNames([]string{name})),
			DetectRules:  rules,
			ActiveGlobal: globalActive[name],
			ActiveLocal:  localActive[name],
		})
	}
	return entries
}

func resourceNames(rs []Resource) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.Name)
	}
	sort.Strings(out)
	return out
}

func writeJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func completeProfileNames(root *rootOptions) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		cfg, err := LoadConfig(root.resolveGlobalAgentsDir())
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		var out []string
		prefix := strings.ToLower(strings.TrimSpace(toComplete))
		for _, name := range cfg.KnownProfiles() {
			if slices.Contains(args, name) {
				continue
			}
			if prefix == "" || strings.HasPrefix(name, prefix) {
				out = append(out, name)
			}
		}
		return out, cobra.ShellCompDirectiveNoFileComp
	}
}

const sageHookStartMarker = "# >>> sage profile post-checkout >>>"
const sageHookEndMarker = "# <<< sage profile post-checkout <<<"

func installGitPostCheckoutHookContext(ctx context.Context, repoDir string, preview, asJSON bool, out io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	gitCommonDir := filepath.Join(repoDir, ".git")
	if outBytes, err := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "--git-common-dir").Output(); err == nil {
		resolved := strings.TrimSpace(string(outBytes))
		if resolved != "" {
			if !filepath.IsAbs(resolved) {
				resolved = filepath.Join(repoDir, resolved)
			}
			gitCommonDir = resolved
		}
	}
	if _, err := os.Stat(gitCommonDir); err != nil {
		return conflictErrorf("not a git repository: %s", repoDir)
	}

	hookPath := filepath.Join(gitCommonDir, "hooks", "post-checkout")
	snippet := fmt.Sprintf("%s\nif command -v sage >/dev/null 2>&1; then\n  sage profile use --auto --quiet || true\nfi\n%s\n",
		sageHookStartMarker, sageHookEndMarker)

	existing, _ := os.ReadFile(hookPath)
	content := string(existing)
	action := "installed"
	if strings.Contains(content, sageHookStartMarker) {
		action = "unchanged"
	} else if len(existing) == 0 {
		content = "#!/bin/sh\n" + snippet
	} else {
		if !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		content += "\n" + snippet
		action = "updated"
	}

	if !preview && action != "unchanged" {
		if err := writeFileAtomic(hookPath, []byte(content), 0o755); err != nil {
			return err
		}
		_ = os.Chmod(hookPath, 0o755)
	}

	if asJSON {
		return writeJSON(out, map[string]any{
			"hook_path": hookPath,
			"action":    action,
			"preview":   preview,
		})
	}
	if preview {
		_, err := fmt.Fprintf(out, "Preview post-checkout hook (%s): %s\n", action, hookPath)
		return err
	}
	_, err := fmt.Fprintf(out, "✓ post-checkout hook %s at %s\n", action, hookPath)
	return err
}
