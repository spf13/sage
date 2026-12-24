package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type addOptions struct {
	root        *rootOptions
	path        string
	name        string
	ref         string
	latestTag   bool
	preview     bool
	previewJSON bool
	profiles    []string
}

func newAddCmd(root *rootOptions) *cobra.Command {
	opts := &addOptions{root: root}
	cmd := &cobra.Command{
		Use:   "add <repo|local-path>",
		Short: "Add resources from a git repo or local directory",
		Long: `Add resources from a git repository or local directory. Detects
skills, agents, tasks, memories, and commands and installs them all.

Local directory (symlinked — edits are live):
  sage add ~/code/my-skills
  sage add ./my-skill
  sage add /absolute/path/to/skills

Accepted formats for remote <repo>:

  Full git URL:
    sage add https://github.com/owner/repo.git

  GitHub tree URL (sets repo, branch, and path automatically):
    sage add https://github.com/owner/repo/tree/main/resource-name

  GitHub shorthand owner/repo/path (uses repo's default branch):
    sage add owner/repo/resource-name
    sage add spf13/go-skills/cobra-viper

  npx install command (paste directly from a resource's README):
    sage add npx skills@latest add owner/repo/resource-name

When --path is omitted, the entire repo is scanned and all resources found
are installed. When --path points to a directory, the resource type is
inferred from its marker file (SKILL.md, agent.md, task.md). When --path
points to a .md file, it is installed as a memory.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return opts.run(cmd.Context(), args)
		},
	}

	cmd.Flags().StringVar(&opts.path, "path", "", "resource path within source (file or directory)")
	cmd.Flags().StringVar(&opts.name, "name", "", "local resource name (default: from path)")
	cmd.Flags().StringVar(&opts.ref, "ref", "", "git branch, tag, or commit to track")
	cmd.Flags().BoolVar(&opts.latestTag, "latest-tag", false, "track the newest remote tag (semver-aware)")
	cmd.Flags().BoolVarP(&opts.preview, "preview", "n", false, "show what would install without writing anything")
	cmd.Flags().BoolVar(&opts.previewJSON, "json", false, "output preview report as JSON (requires --preview)")
	cmd.Flags().StringSliceVar(&opts.profiles, "profile", nil, "profile(s) to tag added resource(s) with")
	return cmd
}

func (o *addOptions) run(ctx context.Context, args []string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if o.previewJSON && !o.preview {
		return usageErrorf("--json requires --preview")
	}
	if o.name != "" {
		if _, err := validateResourceName(o.name); err != nil {
			return err
		}
	}
	arg := strings.Join(args, " ")
	if isLocalPath(arg) {
		if o.latestTag {
			return usageErrorf("--latest-tag requires a remote repository, not a local path")
		}
		return o.addLocalSource(ctx, arg)
	}

	repo, ref, resPath, err := parseRepoArg(arg, o.ref, o.path)
	if err != nil {
		return err
	}
	if hasCredentials(repo) {
		return usageErrorf("source URL must not contain credentials: %s", redactURL(repo))
	}

	if o.latestTag {
		if ref != "" {
			return usageErrorf("cannot combine --latest-tag with an explicit ref")
		}
		latest, err := resolveLatestTagContext(ctx, repo)
		if err != nil {
			return err
		}
		ref = latest
	}

	if !o.preview || !o.previewJSON {
		o.root.infof("Cloning %s ...\n", redactURL(repo))
	}
	tmpDir, err := cloneRepoContext(ctx, repo, ref)
	if err != nil {
		return redactError(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	cfg, err := LoadConfig(o.root.agentsDir)
	if err != nil {
		return err
	}

	if resPath != "" {
		if o.preview {
			plans, err := o.planSingleRepo(repo, resPath, tmpDir)
			if err != nil {
				return err
			}
			o.printAddPreview(cfg, plans, repo, ref)
			return nil
		}
		return o.addSinglePath(ctx, cfg, repo, ref, resPath, tmpDir)
	}

	if o.preview {
		_, plans, err := o.planAllRepo(repo, tmpDir)
		if err != nil {
			return err
		}
		o.printAddPreview(cfg, plans, repo, ref)
		return nil
	}

	return o.addAllKinds(ctx, cfg, repo, ref, tmpDir)
}

// kindPathItem is a detected resource: its kind and repo- or local-relative path.
type kindPathItem struct {
	kind ResourceKind
	path string
}

// kindPathItems flattens a detectKinds result into the canonical kind order
// used for install summaries and batch validation.
func kindPathItems(kinds map[ResourceKind][]string) []kindPathItem {
	var items []kindPathItem
	for _, k := range allResourceKinds {
		for _, p := range kinds[k] {
			items = append(items, kindPathItem{k, p})
		}
	}
	return items
}

// kindSummary renders the "N skill(s), M agent(s)" summary for detected kinds.
func kindSummary(kinds map[ResourceKind][]string) string {
	var summary []string
	for _, k := range allResourceKinds {
		n := len(kinds[k])
		if n == 0 {
			continue
		}
		switch k {
		case KindMemory:
			summary = append(summary, fmt.Sprintf("%d memory file(s)", n))
		case KindCommand:
			summary = append(summary, fmt.Sprintf("%d command(s)", n))
		default:
			summary = append(summary, fmt.Sprintf("%d %s(s)", n, k))
		}
	}
	return strings.Join(summary, ", ")
}

// resourcePlan is one resource an `add` invocation has resolved to install: its
// kind, local name, source sub-path, and primary destination under agentsDir.
// The install path and --preview both build plans through planItems so kind
// detection, naming, and destination resolution cannot drift between them.
type resourcePlan struct {
	Kind      ResourceKind
	Name      string
	Path      string // repo-relative or local-relative sub-path
	LocalPath string // local source directory; empty for remote resources
	Dest      string // primary destination under agentsDir
}

// planItems names and locates each detected item. base is the repo URL or local
// directory resourceName derives root-level names from; the --name override
// applies only when exactly one item is detected, matching install behaviour.
func planItems(agentsDir, nameOverride, base string, items []kindPathItem) ([]resourcePlan, error) {
	plans := make([]resourcePlan, 0, len(items))
	for _, it := range items {
		name := kindResourceName(it.kind, it.path, base)
		if len(items) == 1 && nameOverride != "" {
			name = nameOverride
		}
		dest, err := containedResourceDestination(agentsDir, it.kind, name)
		if err != nil {
			return nil, err
		}
		plans = append(plans, resourcePlan{Kind: it.kind, Name: name, Path: it.path, Dest: dest})
	}
	return plans, nil
}

// detectRepoResource resolves the single resource at resPath inside a cloned
// repo to a kind/path item, applying the same Lstat, symlink, and special-file
// refusals the install path makes so preview and install reject identically.
func detectRepoResource(resPath, tmpDir string) (kindPathItem, error) {
	cleanRel, err := repoRelPath(resPath)
	if err != nil {
		return kindPathItem{}, usageError(err)
	}
	fullPath, err := containedRepoPath(tmpDir, cleanRel)
	if err != nil {
		return kindPathItem{}, usageError(err)
	}
	info, err := os.Lstat(fullPath)
	if err != nil {
		return kindPathItem{}, notFoundError(fmt.Errorf("path %q not found in repo: %w", resPath, err))
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return kindPathItem{}, conflictErrorf("unsupported symlink in remote resource: %s", fullPath)
	}
	if !info.Mode().IsRegular() && !info.IsDir() {
		return kindPathItem{}, conflictErrorf("unsupported special file (%s): %s", specialFileType(info.Mode()), fullPath)
	}

	if !info.IsDir() {
		if !strings.EqualFold(filepath.Ext(resPath), ".md") {
			return kindPathItem{}, usageErrorf("path %q is not a directory or .md file", resPath)
		}
		return kindPathItem{KindMemory, resPath}, nil
	}

	entries, err := os.ReadDir(fullPath)
	if err != nil {
		return kindPathItem{}, fmt.Errorf("reading directory %q: %w", resPath, err)
	}
	kind := KindSkill // default when no recognised marker is found
	for _, e := range entries {
		switch strings.ToLower(e.Name()) {
		case "agent.md":
			kind = KindAgent
		case "task.md":
			kind = KindTask
		case "skill.md":
			kind = KindSkill
		}
	}
	return kindPathItem{kind, resPath}, nil
}

func (o *addOptions) planSingleRepo(repo, resPath, tmpDir string) ([]resourcePlan, error) {
	return planSingleRepoIn(o.root.agentsDir, o.name, repo, resPath, tmpDir)
}

func planSingleRepoIn(agentsDir, nameOverride, repo, resPath, tmpDir string) ([]resourcePlan, error) {
	item, err := detectRepoResource(resPath, tmpDir)
	if err != nil {
		return nil, err
	}
	return planItems(agentsDir, nameOverride, repo, []kindPathItem{item})
}

func (o *addOptions) planAllRepo(repo, tmpDir string) (map[ResourceKind][]string, []resourcePlan, error) {
	return planAllRepoIn(o.root.agentsDir, o.name, repo, tmpDir)
}

func planAllRepoIn(agentsDir, nameOverride, repo, tmpDir string) (map[ResourceKind][]string, []resourcePlan, error) {
	kinds, err := detectKinds(tmpDir)
	if err != nil {
		return nil, nil, fmt.Errorf("detecting resources: %w", err)
	}
	items := kindPathItems(kinds)
	if len(items) == 0 {
		return kinds, nil, notFoundErrorf("no resources (skills, agents, tasks, memories, or commands) found in %s", redactURL(repo))
	}
	plans, err := planItems(agentsDir, nameOverride, repo, items)
	if err != nil {
		return nil, nil, err
	}
	return kinds, plans, nil
}

// localResourcePlan resolves a single local resource to an install plan.
func localResourcePlan(agentsDir string, kind ResourceKind, name, localPath, path string) (resourcePlan, error) {
	dest, err := containedResourceDestination(agentsDir, kind, name)
	if err != nil {
		return resourcePlan{}, err
	}
	return resourcePlan{Kind: kind, Name: name, Path: path, LocalPath: localPath, Dest: dest}, nil
}

// printAddPreview renders the resolved plan to stdout and returns without
// touching disk.
func (o *addOptions) printAddPreview(cfg *Config, plans []resourcePlan, remoteRepo, ref string) {
	printAddPreviewTo(o.root.stdout(), cfg, plans, remoteRepo, ref, o.previewJSON)
}

func printAddPreviewTo(out interface{ Write([]byte) (int, error) }, cfg *Config, plans []resourcePlan, remoteRepo, ref string, asJSON bool) {
	if asJSON {
		printAddPreviewJSONTo(out, cfg, plans, remoteRepo, ref)
		return
	}
	for _, p := range plans {
		var src string
		if p.LocalPath != "" {
			src = "symlink → " + localSourcePath(p.LocalPath, p.Path)
		} else {
			refDisplay := ref
			if refDisplay == "" {
				refDisplay = "default"
			}
			src = fmt.Sprintf("copy from %s (path: %s, ref: %s)", redactURL(remoteRepo), p.Path, refDisplay)
		}
		status := ""
		if _, ok := findConfigResource(cfg, p.Kind, p.Name); ok {
			status = " (already tracked)"
		}
		_, _ = fmt.Fprintf(out, "  %s %q → %s [%s]%s\n", p.Kind, p.Name, p.Dest, src, status)
	}
	hasExisting := false
	for _, p := range plans {
		if _, ok := findConfigResource(cfg, p.Kind, p.Name); ok {
			hasExisting = true
			break
		}
	}
	if hasExisting {
		_, _ = fmt.Fprintf(out, "%d resource(s) would be installed (some already tracked). Preview only — nothing changed. Re-run without --preview to apply.\n", len(plans))
	} else {
		_, _ = fmt.Fprintf(out, "%d resource(s) would be installed. Preview only — nothing changed. Re-run without --preview to apply.\n", len(plans))
	}
}

// addPreviewJSONEntry is one row of the JSON preview report for `sage add --preview --json`.
type addPreviewJSONEntry struct {
	Kind           ResourceKind `json:"kind"`
	Name           string       `json:"name"`
	Path           string       `json:"path"`
	Dest           string       `json:"dest"`
	Source         string       `json:"source"`
	Ref            string       `json:"ref,omitempty"`
	AlreadyTracked bool         `json:"already_tracked"`
}

// addPreviewJSONOutput is the stable machine-readable shape of
// `sage add --preview --json`. Entries mirrors the install plan; source and
// ref are top-level for convenience. Keys are additive-only.
type addPreviewJSONOutput struct {
	Entries []addPreviewJSONEntry `json:"entries"`
	Source  string                `json:"source,omitempty"`
	Ref     string                `json:"ref,omitempty"`
	Count   int                   `json:"count"`
}

func printAddPreviewJSONTo(w interface{ Write([]byte) (int, error) }, cfg *Config, plans []resourcePlan, remoteRepo, ref string) {
	je := make([]addPreviewJSONEntry, 0, len(plans))
	for _, p := range plans {
		_, already := findConfigResource(cfg, p.Kind, p.Name)
		src := ""
		if p.LocalPath != "" {
			src = localSourcePath(p.LocalPath, p.Path)
		} else {
			src = redactURL(remoteRepo)
		}
		je = append(je, addPreviewJSONEntry{
			Kind:           p.Kind,
			Name:           p.Name,
			Path:           p.Path,
			Dest:           p.Dest,
			Source:         src,
			Ref:            ref,
			AlreadyTracked: already,
		})
	}
	out := addPreviewJSONOutput{
		Entries: je,
		Source:  redactURL(remoteRepo),
		Ref:     ref,
		Count:   len(je),
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(out)
}

// localSourcePath is the link target a local resource installs from, matching
// syncLocalResource's source resolution.
func localSourcePath(localPath, path string) string {
	resolved, err := resolveLocalPath(localPath)
	if err == nil && resolved != "" {
		localPath = resolved
	}
	if path != "" && path != "." {
		return filepath.Join(localPath, filepath.FromSlash(path))
	}
	return localPath
}

// addSinglePath installs one resource from a known path within a cloned repo,
// auto-detecting its kind from markers found at that path.
func (o *addOptions) addSinglePath(ctx context.Context, cfg *Config, repo, ref, resPath, tmpDir string) error {
	plans, err := o.planSingleRepo(repo, resPath, tmpDir)
	if err != nil {
		return err
	}
	p := plans[0]
	r := Resource{Name: p.Name, Repo: repo, Path: p.Path, Ref: ref, Profiles: normalizeProfileList(o.profiles)}
	if err := cfg.AddResource(p.Kind, r); err != nil {
		return err
	}
	tracker := newSkillManifestCollisionTracker()
	o.root.infof("Syncing %s %q from %s (path: %s) ...\n", p.Kind, p.Name, redactURL(repo), p.Path)
	txns, err := syncResourceFromDirContext(ctx, o.root.agentsDir, p.Kind, tmpDir, r, o.root.stderr(), tracker)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return fmt.Errorf("sync failed: %w", err)
	}
	if err := cfg.Save(o.root.agentsDir); err != nil {
		_ = rollbackAll(txns)
		return err
	}
	if err := commitAll(txns); err != nil {
		return err
	}
	o.root.infof("  ✓ %s\n", p.Name)
	touchLastSyncTo(o.root.agentsDir, cfg, o.root.stderr())
	printAddDone(o.root, 1)
	return nil
}

// installBatch installs a batch of resources from an already-cloned tmpDir,
// staging each resource and persisting sage.yaml once for the batch (or
// flushing prior successes if an item fails mid-batch). On context cancellation,
// uncommitted staged transactions are rolled back cleanly so no partial state
// remains.
func installBatch(ctx context.Context, root *rootOptions, cfg *Config, items []batchItem, tmpDir string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	tracker := newSkillManifestCollisionTracker()
	idx := cfg.buildCollisionIndex()
	var pendingTxns []installTxn

	flushPending := func() error {
		if len(pendingTxns) == 0 {
			return nil
		}
		if err := cfg.Save(root.agentsDir); err != nil {
			_ = rollbackAll(pendingTxns)
			return err
		}
		if err := commitAll(pendingTxns); err != nil {
			return err
		}
		pendingTxns = nil
		return nil
	}

	for _, b := range items {
		if err := ctx.Err(); err != nil {
			_ = rollbackAll(pendingTxns)
			return err
		}
		name := b.Resource.Name
		r := b.Resource
		validName, err := validateResourceName(name)
		if err != nil {
			_ = flushPending()
			return err
		}
		key := strings.ToLower(validName)
		if err := checkCollisionAgainst(idx[key], b.Kind, r); err != nil {
			_ = flushPending()
			return err
		}
		previous, hadPrevious := findConfigResource(cfg, b.Kind, name)
		restore := func() {
			if hadPrevious {
				_ = cfg.addResourceValidated(b.Kind, previous)
				return
			}
			_, _ = cfg.RemoveResource(b.Kind, name)
		}
		if err := cfg.addResourceValidated(b.Kind, r); err != nil {
			_ = flushPending()
			return err
		}
		root.infof("  Syncing %s %q ...\n", b.Kind, name)
		txns, err := syncResourceFromDirContext(ctx, root.agentsDir, b.Kind, tmpDir, r, root.stderr(), tracker)
		if err != nil {
			restore()
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				_ = rollbackAll(pendingTxns)
				return err
			}
			_ = flushPending()
			return fmt.Errorf("sync failed for %q: %w", name, err)
		}
		idx[key] = append(idx[key], indexedResource{kind: b.Kind, resource: r})
		pendingTxns = append(pendingTxns, txns...)
		root.infof("  ✓ %s\n", name)
	}
	if err := ctx.Err(); err != nil {
		_ = rollbackAll(pendingTxns)
		return err
	}
	if err := flushPending(); err != nil {
		return fmt.Errorf("saving manifest: %w", err)
	}
	return nil
}

func (o *addOptions) addAllKinds(ctx context.Context, cfg *Config, repo, ref, tmpDir string) error {
	kinds, plans, err := o.planAllRepo(repo, tmpDir)
	if err != nil {
		return err
	}
	o.root.infof("  Found %s\n", kindSummary(kinds))
	o.root.infoln("  Installing all ...")

	var batch []batchItem
	for _, p := range plans {
		r := Resource{Name: p.Name, Repo: repo, Path: p.Path, Ref: ref, Profiles: normalizeProfileList(o.profiles)}
		batch = append(batch, batchItem{Kind: p.Kind, Resource: r})
	}
	if err := validateBatch(cfg, batch); err != nil {
		return err
	}
	if err := installBatch(ctx, o.root, cfg, batch, tmpDir); err != nil {
		return err
	}
	touchLastSyncTo(o.root.agentsDir, cfg, o.root.stderr())
	printAddDone(o.root, len(batch))
	return nil
}

// findConfigResource returns a copy of the tracked resource with the given name
// in the given kind, if one exists.
func findConfigResource(cfg *Config, kind ResourceKind, name string) (Resource, bool) {
	slice := cfg.Resources(kind)
	for _, r := range slice {
		if r.Name == name {
			return r, true
		}
	}
	// Match the case-insensitive fallback used by removeResource, so the remove
	// handlers resolve the same entry the removal actually acts on.
	for _, r := range slice {
		if strings.EqualFold(r.Name, name) {
			return r, true
		}
	}
	return Resource{}, false
}

// installLocalOne installs one local resource: validates, optionally previews,
// then links via syncLocalResourceContext with transactional manifest handling.
// srcDesc is shown in "Linking … → <srcDesc>" progress output.
func (o *addOptions) installLocalOne(ctx context.Context, cfg *Config, kind ResourceKind, name, localPath, path, srcDesc string, tracker *skillManifestCollisionTracker) error {
	if o.preview {
		plan, err := localResourcePlan(o.root.agentsDir, kind, name, localPath, path)
		if err != nil {
			return err
		}
		o.printAddPreview(cfg, []resourcePlan{plan}, "", "")
		return nil
	}
	before := manifestBytes(o.root.agentsDir)
	r := Resource{Name: name, LocalPath: portableLocalPath(localPath), Path: path, Profiles: normalizeProfileList(o.profiles)}
	if err := cfg.AddResource(kind, r); err != nil {
		return err
	}
	o.root.infof("Linking %s %q → %s\n", kind, name, srcDesc)
	txns, err := syncLocalResourceContext(ctx, o.root.agentsDir, kind, r, o.root.stderr(), nil, tracker)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			_ = rollbackAll(txns)
			_, _ = cfg.RemoveResource(kind, name)
			return err
		}
		if len(txns) == 0 {
			_, _ = cfg.RemoveResource(kind, name)
			return err
		}
		if serr := cfg.Save(o.root.agentsDir); serr != nil {
			_ = rollbackAll(txns)
			_, _ = cfg.RemoveResource(kind, name)
			return fmt.Errorf("%w (saving manifest: %v)", err, serr)
		}
		if cerr := commitAll(txns); cerr != nil {
			return fmt.Errorf("%w (commit: %v)", err, cerr)
		}
		return err
	}
	if err := cfg.Save(o.root.agentsDir); err != nil {
		_ = rollbackAll(txns)
		return err
	}
	if err := commitAll(txns); err != nil {
		return err
	}
	o.root.infof("  ✓ %s\n", name)
	touchLastSyncIfChanged(o.root.agentsDir, cfg, before, o.root.stderr())
	printAddDone(o.root, 1)
	return nil
}

func resourceEqual(a, b Resource) bool {
	return a.Name == b.Name &&
		a.Repo == b.Repo &&
		a.Path == b.Path &&
		a.Ref == b.Ref &&
		a.LocalPath == b.LocalPath &&
		slices.Equal(a.Profiles, b.Profiles)
}

func installLocalBatch(ctx context.Context, root *rootOptions, cfg *Config, batch []batchItem, tracker *skillManifestCollisionTracker) error {
	if ctx == nil {
		ctx = context.Background()
	}
	idx := cfg.buildCollisionIndex()
	localPaths := make(map[string]string)
	var pendingTxns []installTxn
	var cfgChanged bool

	flushPending := func(touchSync bool) error {
		if len(pendingTxns) == 0 {
			return nil
		}
		prevLastSynced := cfg.LastSyncedAt
		if touchSync && cfgChanged {
			cfg.LastSyncedAt = nowFunc().UTC().Format(time.RFC3339)
		}
		if err := cfg.Save(root.agentsDir); err != nil {
			cfg.LastSyncedAt = prevLastSynced
			_ = rollbackAll(pendingTxns)
			return err
		}
		if err := commitAll(pendingTxns); err != nil {
			return err
		}
		pendingTxns = nil
		return nil
	}

	for _, b := range batch {
		if err := ctx.Err(); err != nil {
			_ = rollbackAll(pendingTxns)
			return err
		}
		name := b.Resource.Name
		r := b.Resource
		validName, err := validateResourceName(name)
		if err != nil {
			_ = flushPending(false)
			return err
		}
		key := strings.ToLower(validName)
		if err := checkCollisionAgainst(idx[key], b.Kind, r); err != nil {
			_ = flushPending(false)
			return err
		}
		previous, hadPrevious := findConfigResource(cfg, b.Kind, name)
		restore := func() {
			if hadPrevious {
				_ = cfg.addResourceValidated(b.Kind, previous)
				return
			}
			_, _ = cfg.RemoveResource(b.Kind, name)
		}
		if err := cfg.addResourceValidated(b.Kind, r); err != nil {
			_ = flushPending(false)
			return err
		}
		root.infof("  Linking %s %q ...\n", b.Kind, name)
		txns, err := syncLocalResourceContext(ctx, root.agentsDir, b.Kind, r, root.stderr(), localPaths, tracker)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				restore()
				_ = rollbackAll(txns)
				_ = rollbackAll(pendingTxns)
				return err
			}
			if len(txns) == 0 {
				restore()
				_ = flushPending(false)
				return fmt.Errorf("link failed for %q: %w", name, err)
			}
			pendingTxns = append(pendingTxns, txns...)
			if serr := cfg.Save(root.agentsDir); serr != nil {
				_ = rollbackAll(pendingTxns)
				restore()
				return fmt.Errorf("link failed for %q: %w (saving manifest: %v)", name, err, serr)
			}
			if cerr := commitAll(pendingTxns); cerr != nil {
				return fmt.Errorf("link failed for %q: %w (commit: %v)", name, err, cerr)
			}
			return fmt.Errorf("link failed for %q: %w", name, err)
		}
		if !hadPrevious {
			cfgChanged = true
		} else {
			effective := r
			if len(effective.Profiles) == 0 && len(previous.Profiles) > 0 {
				effective.Profiles = previous.Profiles
			}
			if !resourceEqual(previous, effective) {
				cfgChanged = true
			}
		}
		idx[key] = append(idx[key], indexedResource{kind: b.Kind, resource: r})
		pendingTxns = append(pendingTxns, txns...)
		root.infof("  ✓ %s\n", name)
	}
	if err := ctx.Err(); err != nil {
		_ = rollbackAll(pendingTxns)
		return err
	}
	if err := flushPending(true); err != nil {
		return fmt.Errorf("saving manifest: %w", err)
	}
	return nil
}

// addLocalSource handles `sage add <local-path>`.
// Resources are symlinked (not copied) so edits in the source are live.
// Running `sage sync` later will discover new resources added to the directory.
func (o *addOptions) addLocalSource(ctx context.Context, arg string) error {
	if o.name != "" {
		if _, err := validateResourceName(o.name); err != nil {
			return err
		}
	}
	absDir, err := resolveLocalPath(arg)
	if err != nil {
		return err
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return redactError(fmt.Errorf("local path %q: %w", redactURL(arg), err))
	}

	cfg, err := LoadConfig(o.root.agentsDir)
	if err != nil {
		return err
	}
	tracker := newSkillManifestCollisionTracker()

	// Single .md file → memory.
	if !info.IsDir() {
		if !strings.EqualFold(filepath.Ext(absDir), ".md") {
			return usageErrorf("local path %q is not a directory or .md file", redactURL(arg))
		}
		name := o.name
		if name == "" {
			name = strings.TrimSuffix(filepath.Base(absDir), filepath.Ext(absDir))
		}
		if _, err := validateResourceName(name); err != nil {
			return err
		}
		return o.installLocalOne(ctx, cfg, KindMemory, name, filepath.Dir(absDir), filepath.Base(absDir), absDir, tracker)
	}

	// --path: install a specific sub-resource within absDir.
	if o.path != "" {
		cleanSub, err := repoRelPath(o.path)
		if err != nil {
			return usageError(err)
		}
		if filepath.IsAbs(cleanSub) {
			return usageErrorf("path %q escapes source root", o.path)
		}
		subAbs := filepath.Join(absDir, cleanSub)
		rel, rerr := filepath.Rel(absDir, subAbs)
		if rerr != nil || escapesRel(rel) {
			return usageErrorf("path %q escapes source root", o.path)
		}
		subInfo, err := os.Stat(subAbs)
		if err != nil {
			return redactError(fmt.Errorf("local path %q: %w", redactURL(subAbs), err))
		}
		if !subInfo.IsDir() {
			if !strings.EqualFold(filepath.Ext(o.path), ".md") {
				return usageErrorf("path %q is not a directory or .md file", o.path)
			}
			name := o.name
			if name == "" {
				name = strings.TrimSuffix(filepath.Base(o.path), filepath.Ext(o.path))
			}
			if _, err := validateResourceName(name); err != nil {
				return err
			}
			return o.installLocalOne(ctx, cfg, KindMemory, name, absDir, filepath.ToSlash(o.path), subAbs, tracker)
		}
		kind, _ := localResourceKind(subAbs)
		if kind == "" {
			kind = KindSkill
		}
		name := o.name
		if name == "" {
			name = filepath.Base(o.path)
		}
		if _, err := validateResourceName(name); err != nil {
			return err
		}
		return o.installLocalOne(ctx, cfg, kind, name, absDir, filepath.ToSlash(o.path), subAbs, tracker)
	}

	if kind, ok := localResourceKind(absDir); ok {
		name := o.name
		if name == "" {
			name = filepath.Base(absDir)
		}
		if _, err := validateResourceName(name); err != nil {
			return err
		}
		return o.installLocalOne(ctx, cfg, kind, name, filepath.Dir(absDir), filepath.Base(absDir), absDir, tracker)
	}

	// Scan absDir for all resource types.
	if !o.preview || !o.previewJSON {
		o.root.infof("Scanning %s ...\n", absDir)
	}
	kinds, err := detectKinds(absDir)
	if err != nil {
		return fmt.Errorf("detecting resources: %w", err)
	}

	items := kindPathItems(kinds)
	if len(items) == 0 {
		return notFoundErrorf("no resources in %s (looked for SKILL.md, agent.md, task.md, memories/*.md, commands/*) — try: sage add spf13/go-skills/go --preview", absDir)
	}

	if !o.preview || !o.previewJSON {
		o.root.infof("  Found %s\n", kindSummary(kinds))
	}

	plans, err := planItems(o.root.agentsDir, o.name, absDir, items)
	if err != nil {
		return err
	}
	for i := range plans {
		plans[i].LocalPath = absDir
	}
	// Preview reports the plan and exits before any mutation-adjacent
	// validation (validateBatch/collision checks) or install progress output.
	if o.preview {
		o.printAddPreview(cfg, plans, "", "")
		return nil
	}

	o.root.infoln("  Linking all ...")

	var batch []batchItem
	portableDir := portableLocalPath(absDir)
	for _, p := range plans {
		r := Resource{Name: p.Name, LocalPath: portableDir, Path: p.Path, Profiles: normalizeProfileList(o.profiles)}
		batch = append(batch, batchItem{Kind: p.Kind, Resource: r})
	}
	if err := validateBatch(cfg, batch); err != nil {
		return err
	}

	if err := installLocalBatch(ctx, o.root, cfg, batch, tracker); err != nil {
		return err
	}
	printAddDone(o.root, len(batch))
	return nil
}
