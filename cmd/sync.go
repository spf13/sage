package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// testSyncClone lets tests observe (and count) the clones `sage sync` performs
// on its grouped remote path, so they can assert one clone per (repo, ref) and
// that a rejected selector list triggers no clone at all. It follows the
// testPreviewClone convention and is nil in production. The context is the
// source's own budget, so a fake that never answers is cut off like a real one.
var testSyncClone func(ctx context.Context, repo, ref string) (string, error)

// Remote source budget. The clone guards bound one clone attempt, and a guard
// trip still retries through the system git CLI under another full clone
// budget, so a remote that blackholes or trickles bytes held the whole sync
// for tens of minutes: three such sources and the run never exits. Every
// (repo, ref) source therefore runs under its own deadline, and past it that
// source is reported and skipped so the rest of the sync still runs.
const (
	envRemoteTimeout     = "SAGE_REMOTE_TIMEOUT"
	defaultRemoteTimeout = 3 * time.Minute
)

// syncRemoteTimeout is the budget each remote source gets; `sage sync` sets it
// from its flag.
var syncRemoteTimeout = durationFromEnv(envRemoteTimeout, defaultRemoteTimeout)

// remoteTimeoutFromEnv resolves SAGE_REMOTE_TIMEOUT strictly: a value that is
// set but unusable is a usage error rather than a silent fall back to the
// default, because this budget is the only thing that keeps one slow source
// from holding the whole run.
func remoteTimeoutFromEnv() (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(envRemoteTimeout))
	if raw == "" {
		return defaultRemoteTimeout, nil
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d, nil
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second, nil
	}
	return 0, usageErrorf("%s must be a positive duration (e.g. 3m or 180), got %q", envRemoteTimeout, raw)
}

// remoteTimeoutDefault is what --remote-timeout starts from: the environment
// when it is usable, the built-in default otherwise. The command rejects an
// unusable environment value when it runs, so the flag still shows a sane
// default in --help.
func remoteTimeoutDefault() time.Duration {
	d, err := remoteTimeoutFromEnv()
	if err != nil {
		return defaultRemoteTimeout
	}
	return d
}

// remoteTimeoutSkipError names a source abandoned at its per-source budget, so
// sync and preview report the same cause.
func remoteTimeoutSkipError() error {
	return fmt.Errorf("skipped after %s: raise the budget with --remote-timeout or %s", syncRemoteTimeout, envRemoteTimeout)
}

// syncEntry is one tracked resource queued for a sync pass.
type syncEntry struct {
	kind ResourceKind
	res  Resource
}

// resourceFilter decides whether a tracked resource participates in a sync
// run. Selectors compile to one filter that narrows the input set before any
// clone, copy, or manifest write; a nil filter leaves the set untouched.
type resourceFilter func(Resource) bool

// resourceSelector is the compiled form of the positional `sage sync`
// selectors. A selector selects a resource by name (compared through
// canonicalResourceName) or by source repo (compared through canonicalRepo
// after shorthand/host normalization); a resource is selected when any
// selector matches it either way. An empty selector selects everything, which
// is exactly the zero-arg behavior.
type resourceSelector struct {
	names map[string]bool
	repos map[string]bool
}

func (s *resourceSelector) empty() bool {
	return len(s.names) == 0 && len(s.repos) == 0
}

// matches reports whether r is selected. An empty selector matches every
// resource so the zero-arg path is unchanged.
func (s *resourceSelector) matches(r Resource) bool {
	if s.empty() {
		return true
	}
	if s.names[canonicalResourceName(r.Name)] {
		return true
	}
	return r.Repo != "" && s.repos[canonicalRepo(r.Repo)]
}

// trackedResources returns every resource `sage sync` manages (skills, agents,
// tasks, memories). Commands are not synced today and so are not selectable.
func trackedResources(cfg *Config) []Resource {
	all := make([]Resource, 0, len(cfg.Skills)+len(cfg.Agents)+len(cfg.Tasks)+len(cfg.Memories))
	all = append(all, cfg.Skills...)
	all = append(all, cfg.Agents...)
	all = append(all, cfg.Tasks...)
	all = append(all, cfg.Memories...)
	return all
}

// selectorRepo normalizes a repo selector so it compares equal to a tracked
// resource's Repo under canonicalRepo. It resolves the supported spellings —
// full URLs, the scheme-less dotted host form ("github.com/owner/repo"), and
// owner/repo shorthand with an optional third path segment — to a repo URL.
//
// The dotted host form is handled before shorthand parsing because
// parseGitHubShorthand would otherwise read "github.com" as the owner and
// yield "https://github.com/github.com/owner".
func selectorRepo(sel string) string {
	s := strings.TrimSpace(sel)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		return s
	}
	const host = "github.com/"
	if len(s) >= len(host) && strings.EqualFold(s[:len(host)], host) {
		if repoURL, _, ok := parseGitHubShorthand(s[len(host):]); ok {
			return repoURL
		}
		return s
	}
	if repoURL, _, ok := parseGitHubShorthand(s); ok {
		return repoURL
	}
	return s
}

func selectorHint(selectors []string, cfg *Config) string {
	var names []string
	for _, r := range trackedResources(cfg) {
		names = append(names, r.Name)
	}
	for _, raw := range selectors {
		if s := didYouMean(raw, names); s != "" {
			return s
		}
	}
	return ""
}

// compileSelectors compiles the positional selectors into a matcher. Each
// selector must match at least one tracked resource by name or by source repo;
// if any does not, a single error lists every unmatched selector and nothing
// has been mutated. An empty selector list yields an empty selector that
// matches everything.
func compileSelectors(selectors []string, cfg *Config) (*resourceSelector, error) {
	sel := &resourceSelector{names: map[string]bool{}, repos: map[string]bool{}}
	if len(selectors) == 0 {
		return sel, nil
	}

	resources := trackedResources(cfg)
	var unmatched []string
	for _, raw := range selectors {
		nameKey := canonicalResourceName(raw)
		repoKey := canonicalRepo(selectorRepo(raw))

		matchedName, matchedRepo := false, false
		for _, r := range resources {
			if canonicalResourceName(r.Name) == nameKey {
				matchedName = true
			}
			if r.Repo != "" && canonicalRepo(r.Repo) == repoKey {
				matchedRepo = true
			}
		}
		if matchedName {
			sel.names[nameKey] = true
		}
		if matchedRepo {
			sel.repos[repoKey] = true
		}
		if !matchedName && !matchedRepo {
			unmatched = append(unmatched, raw)
		}
	}

	if len(unmatched) > 0 {
		msg := fmt.Sprintf("unknown selector(s): %s", strings.Join(unmatched, ", "))
		if hint := selectorHint(unmatched, cfg); hint != "" {
			msg += hint
		}
		return nil, notFoundError(fmt.Errorf("%s", msg), "sage list")
	}
	return sel, nil
}

func newSyncCmd(root *rootOptions) *cobra.Command {
	var preview bool
	var previewJSON bool
	// Flags bind to locals so building two command trees concurrently cannot
	// race; they reach the clone path when the command runs. A process runs one
	// sync at a time.
	stallTimeout := cloneStallTimeoutDefault()
	overallTimeout := cloneTimeoutDefault()
	remoteTimeout := remoteTimeoutDefault()

	cmd := &cobra.Command{
		Use:               "sync [<selector>...]",
		Short:             "Re-fetch remotes and re-scan local sources (selectors narrow by name or repo)",
		ValidArgsFunction: completeResourceNames(root),
		// Selectors are positional: a name or a source repo (see compileSelectors).
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cloneStallTimeout, cloneTimeout = stallTimeout, overallTimeout
			if cmd.Flags().Changed("remote-timeout") {
				if remoteTimeout <= 0 {
					return usageErrorf("--remote-timeout must be a positive duration, got %s", remoteTimeout)
				}
				syncRemoteTimeout = remoteTimeout
			} else {
				fromEnv, err := remoteTimeoutFromEnv()
				if err != nil {
					return err
				}
				syncRemoteTimeout = fromEnv
			}
			return runSync(cmd.Context(), root, args, preview, previewJSON)
		},
	}

	cmd.Flags().BoolVarP(&preview, "preview", "n", false, "report drift without changing anything (read-only; exit 1 on drift)")
	cmd.Flags().BoolVar(&previewJSON, "json", false, "output preview report as JSON (requires --preview)")
	cmd.Flags().DurationVar(&stallTimeout, "clone-stall-timeout", stallTimeout, "abort a clone after this long without progress (env SAGE_CLONE_STALL_TIMEOUT)")
	cmd.Flags().DurationVar(&overallTimeout, "clone-timeout", overallTimeout, "overall per-repo clone budget (env SAGE_CLONE_TIMEOUT)")
	cmd.Flags().DurationVar(&remoteTimeout, "remote-timeout", remoteTimeout, "skip a remote source after this long, keeping the rest of the sync (env SAGE_REMOTE_TIMEOUT)")
	return cmd
}

// syncRemoteSource fetches one (repo, ref) source under its own deadline and
// installs its resources. A source that runs past syncRemoteTimeout is
// reported and skipped so the rest of the sync still runs: only the caller's
// own cancellation ends the sync, and it is returned as the error. It reports
// how many resources it synced and how many failed.
func syncRemoteSource(parent context.Context, root *rootOptions, targetDir string, tracker *skillManifestCollisionTracker, repo, ref string, entries []syncEntry) (synced, failed int, abort error) {
	ctx, cancel := context.WithTimeout(parent, syncRemoteTimeout)
	defer cancel()

	// timedOut reports whether err is this source's own budget running out
	// rather than a failure of the source itself.
	timedOut := func(err error) bool {
		return errors.Is(err, context.DeadlineExceeded) && parent.Err() == nil
	}
	// skip reports srcErr as the source's failure and returns how many of its
	// resources did not make it, unless the caller itself was cancelled.
	skip := func(srcErr error, remaining int) error {
		if parent.Err() != nil {
			return parent.Err()
		}
		if timedOut(srcErr) {
			root.warnf("  ✗ %s: %v\n", redactURL(repo), remoteTimeoutSkipError())
		} else {
			root.warnf("  ✗ %s\n", redactError(srcErr))
		}
		failed += remaining
		return nil
	}

	if len(entries) == 1 {
		e := entries[0]
		root.infof("Syncing %s %q from %s ...\n", e.kind, e.res.Name, redactURL(e.res.Repo))
		txns, err := syncResourceContext(ctx, targetDir, e.kind, e.res, root.stderr(), tracker)
		if err != nil {
			_ = rollbackAll(txns)
			return synced, failed, skip(err, 1)
		}
		if err := commitAll(txns); err != nil {
			root.warnf("  ✗ commit failed: %s\n", err)
			return synced, failed + 1, nil
		}
		root.infof("  ✓ %s\n", e.res.Name)
		return synced + 1, failed, nil
	}

	root.infof("Cloning %s (for %d resources) ...\n", redactURL(repo), len(entries))
	paths := make([]string, 0, len(entries))
	for _, e := range entries {
		paths = append(paths, e.res.Path)
	}
	cloneFn := func(ctx context.Context, repo, ref string) (string, error) {
		if testSyncClone != nil {
			return testSyncClone(ctx, repo, ref)
		}
		return cloneRepoPathsContext(ctx, repo, ref, paths)
	}
	tmpDir, err := cloneFn(ctx, repo, ref)
	if err != nil {
		return synced, failed, skip(err, len(entries))
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	for i, e := range entries {
		// A source whose budget ran out mid-install is stopped here rather
		// than reported once per remaining resource.
		if err := ctx.Err(); err != nil {
			return synced, failed, skip(err, len(entries)-i)
		}
		root.infof("  Syncing %s %q ...\n", e.kind, e.res.Name)
		txns, err := syncResourceFromDirContext(ctx, targetDir, e.kind, tmpDir, e.res, root.stderr(), tracker)
		if err != nil {
			_ = rollbackAll(txns)
			if parent.Err() != nil {
				return synced, failed, parent.Err()
			}
			root.warnf("    ✗ %s\n", redactError(err))
			failed++
			continue
		}
		if err := commitAll(txns); err != nil {
			root.warnf("    ✗ commit failed: %s\n", err)
			failed++
			continue
		}
		root.infof("    ✓ %s\n", e.res.Name)
		synced++
	}
	return synced, failed, nil
}

func runSync(ctx context.Context, root *rootOptions, args []string, preview, previewJSON bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if previewJSON && !preview {
		return usageErrorf("--json requires --preview")
	}
	// Clone fallbacks report through the sync's info output, at most once per
	// run. A killed sync leaves its temp clone behind, and a real run reclaims
	// those from earlier runs before starting new ones; preview stays read-only.
	sparseFallbackLog = root.infof
	if !preview {
		if n := sweepStaleClones(os.TempDir(), time.Now()); n > 0 {
			root.verbosef("reclaimed %d leftover clone directories\n", n)
		}
	}
	cfg, err := LoadConfig(root.agentsDir)
	if err != nil {
		return err
	}

	selector, err := compileSelectors(args, cfg)
	if err != nil {
		return err
	}

	total := len(cfg.Skills) + len(cfg.Agents) + len(cfg.Tasks) + len(cfg.Memories)
	if total == 0 {
		if len(cfg.ActiveProfiles) > 0 && !isGlobalAgentsDir(root.agentsDir) {
			return runLocalProfileSync(root, root.agentsDir, cfg, preview, previewJSON)
		}
		if preview && previewJSON {
			printSyncPlanJSONTo(root.stdout(), nil, syncPlanSummary{})
			return nil
		}
		root.infoln("No resources in manifest. Use 'sage add' to add one.")
		root.infoln()
		root.infoln(emptyOnboardingHint())
		return nil
	}

	if preview {
		if selector.empty() {
			return runSyncPreviewContext(ctx, root.stdout(), root.stdoutColor(), root.agentsDir, cfg, previewJSON)
		}
		return runSyncPreviewContext(ctx, root.stdout(), root.stdoutColor(), root.agentsDir, cfg, previewJSON, selector.matches)
	}

	var failed int
	var syncedCount int

	if selector.empty() && isGlobalAgentsDir(root.agentsDir) {
		if err := ensureRealSkillsDirsForSync(root.agentsDir); err != nil {
			root.warnf("✗ repairing skills directories: %s\n", err)
			failed++
		}
	}

	syncTargetDir := syncInstallRoot(root.agentsDir, cfg)
	// The catalog is an install root only for the global ~/.agents; a
	// project-local sync installs straight into the project tree and never
	// reads a catalog back, so seeding one there would only leave stale copies.
	if len(cfg.ActiveProfiles) > 0 && isGlobalAgentsDir(root.agentsDir) {
		if err := seedCatalogFromActive(root.agentsDir, cfg); err != nil {
			root.warnf("✗ seeding catalog: %s\n", err)
			failed++
		}
	}
	tracker := newSkillManifestCollisionTracker()

	var all []syncEntry
	for _, r := range cfg.Skills {
		all = append(all, syncEntry{KindSkill, r})
	}
	for _, r := range cfg.Agents {
		all = append(all, syncEntry{KindAgent, r})
	}
	for _, r := range cfg.Tasks {
		all = append(all, syncEntry{KindTask, r})
	}
	for _, r := range cfg.Memories {
		all = append(all, syncEntry{KindMemory, r})
	}

	// Narrow the set to the selected resources before the local/remote
	// split, so unselected sources are neither re-scanned nor cloned. The
	// zero-arg path skips this entirely: no selector, no filtering, no
	// behavior change.
	if !selector.empty() {
		kept := make([]syncEntry, 0, len(all))
		for _, e := range all {
			if selector.matches(e.res) {
				kept = append(kept, e)
			}
		}
		all = kept
	}

	// Separate local (symlinked) resources from remote (git) resources.
	type localKey string
	localGroups := make(map[localKey][]syncEntry)
	var localOrder []localKey
	var remoteAll []syncEntry

	for _, e := range all {
		if e.res.LocalPath != "" {
			k := localKey(portableLocalPath(e.res.LocalPath))
			if _, seen := localGroups[k]; !seen {
				localOrder = append(localOrder, k)
			}
			localGroups[k] = append(localGroups[k], e)
		} else {
			remoteAll = append(remoteAll, e)
		}
	}

	// --- Local resources ---
	for _, k := range localOrder {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries := localGroups[k]
		localDir := string(k)
		resolvedDir, rerr := resolveLocalPath(localDir)
		if rerr != nil || resolvedDir == "" {
			resolvedDir = localDir
		}
		root.infof("Syncing local source %s ...\n", localDir)
		root.verbosef("  resolved local path: %s\n", resolvedDir)

		// Re-create symlinks for all known resources under this source.
		for _, e := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			root.infof("  Linking %s %q ...\n", e.kind, e.res.Name)
			txns, err := syncLocalResourceContext(ctx, syncTargetDir, e.kind, e.res, root.stderr(), nil, tracker)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					_ = rollbackAll(txns)
					return err
				}
				// Install roots are independent: keep whatever linked successfully.
				_ = commitAll(txns)
				root.warnf("    ✗ %s\n", err)
				failed++
			} else {
				if err := commitAll(txns); err != nil {
					root.warnf("    ✗ commit failed: %s\n", err)
					failed++
				} else {
					root.infof("    ✓ %s\n", e.res.Name)
					syncedCount++
				}
			}
		}
		// Discovery of resources that appeared since `sage add` is a
		// full-sync concern: a selective sync must visit exactly the
		// selected set, so it never adopts unselected siblings here.
		if !selector.empty() {
			continue
		}
		// Re-scan for resources that were added since the last `sage add`.
		// Only do this when we have "container" entries (path != "."),
		// meaning the whole directory was originally registered.
		hasContainer := false
		for _, e := range entries {
			if e.res.Path != "." && e.res.Path != "" {
				hasContainer = true
				break
			}
		}
		if !hasContainer {
			continue
		}

		if err := ctx.Err(); err != nil {
			return err
		}
		kinds, err := detectKinds(resolvedDir)
		if err != nil {
			root.warnf("  ✗ re-scan failed: %s\n", err)
			failed++
			continue
		}

		// Build the set of paths already tracked for this source.
		tracked := make(map[string]bool)
		for _, e := range entries {
			tracked[e.res.Path] = true
		}

		type newItem struct {
			kind ResourceKind
			path string
		}
		var newItems []newItem
		for _, k := range allResourceKinds {
			for _, p := range kinds[k] {
				if !tracked[p] {
					newItems = append(newItems, newItem{k, p})
				}
			}
		}

		var newBatch []batchItem
		portableDir := portableLocalPath(localDir)
		for _, it := range newItems {
			name := kindResourceName(it.kind, it.path, resolvedDir)
			if _, err := validateResourceName(name); err != nil {
				root.warnf("  warning: skipping unportable %s directory %q: %v\n", it.kind, name, err)
				continue
			}
			r := Resource{Name: name, LocalPath: portableDir, Path: it.path}
			newBatch = append(newBatch, batchItem{Kind: it.kind, Resource: r})
		}

		// Reject colliding entries up front (both sides of a within-batch
		// collision) while still syncing the source's unrelated new resources.
		accepted, rejectedErrs := partitionBatch(cfg, newBatch)
		for _, rerr := range rejectedErrs {
			root.warnf("  ✗ %s\n", rerr)
			failed++
		}
		var batchTxns []installTxn
		var batchUndos []func()
		var batchSucceeded int
		rollbackBatch := func() {
			_ = rollbackAll(batchTxns)
			for i := len(batchUndos) - 1; i >= 0; i-- {
				batchUndos[i]()
			}
		}
		for _, b := range accepted {
			if err := ctx.Err(); err != nil {
				rollbackBatch()
				return err
			}
			r := b.Resource
			name := r.Name
			previous, hadPrevious := findConfigResource(cfg, b.Kind, name)
			if err := cfg.addResourceValidated(b.Kind, r); err != nil {
				root.warnf("  ✗ %s\n", err)
				failed++
				continue
			}
			// undoInstall restores the config half of the transaction.
			undoInstall := func() {
				if hadPrevious {
					_ = cfg.addResourceValidated(b.Kind, previous)
					return
				}
				_, _ = cfg.RemoveResource(b.Kind, name)
			}
			root.infof("  New %s %q found, linking ...\n", b.Kind, name)
			txns, err := syncLocalResourceContext(ctx, syncTargetDir, b.Kind, r, root.stderr(), nil, tracker)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					_ = rollbackAll(txns)
					undoInstall()
					rollbackBatch()
					return err
				}
				root.warnf("    ✗ %s\n", err)
				failed++
				if len(txns) == 0 {
					// Nothing installed on any root; do not persist an entry.
					undoInstall()
					continue
				}
				// Install roots are independent: keep whatever installed and
				// record it, so a partial install is tracked, not orphaned.
				batchTxns = append(batchTxns, txns...)
				batchUndos = append(batchUndos, undoInstall)
				continue
			}
			batchTxns = append(batchTxns, txns...)
			batchUndos = append(batchUndos, undoInstall)
			batchSucceeded++
			root.infof("    ✓ %s\n", name)
		}
		if len(batchTxns) > 0 {
			if err := ctx.Err(); err != nil {
				rollbackBatch()
				return err
			}
			if err := cfg.Save(root.agentsDir); err != nil {
				rollbackBatch()
				root.warnf("    ✗ saving manifest: %s\n", err)
				failed += max(1, batchSucceeded)
			} else if err := commitAll(batchTxns); err != nil {
				root.warnf("    ✗ commit failed: %s\n", err)
				failed++
			} else {
				syncedCount += batchSucceeded
			}
		}
	}

	// --- Remote resources ---
	// Group by (repo, ref) so each repo is cloned at most once.
	type repoKey struct{ repo, ref string }
	groups := make(map[repoKey][]syncEntry)
	var order []repoKey
	for _, e := range remoteAll {
		k := repoKey{e.res.Repo, e.res.Ref}
		if _, seen := groups[k]; !seen {
			order = append(order, k)
		}
		groups[k] = append(groups[k], e)
	}

	for _, k := range order {
		if err := ctx.Err(); err != nil {
			return err
		}
		synced, groupFailed, serr := syncRemoteSource(ctx, root, syncTargetDir, tracker, k.repo, k.ref, groups[k])
		syncedCount += synced
		failed += groupFailed
		if serr != nil {
			return serr
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	// Profile activation reconciles the global catalog into ~/.agents/skills
	// (and the harness mirrors). A project-local .agents installs every tracked
	// resource directly, with no catalog, so reconciling there would prune the
	// inactive entries sync just installed and leave --preview reporting them
	// as drift forever. `sage profile use` owns project-local activation.
	if len(cfg.ActiveProfiles) > 0 && isGlobalAgentsDir(root.agentsDir) {
		if _, err := reconcileGlobalActiveProfiles(root.agentsDir, cfg, false); err != nil {
			root.warnf("✗ reconciling active profiles: %s\n", err)
			failed++
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if err := mirrorExistingSkillsContext(ctx, root.agentsDir, root.stderr()); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		root.warnf("✗ mirroring existing skills to Gemini: %s\n", err)
		failed++
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if isGlobalAgentsDir(root.agentsDir) {
		root.verbosef("syncing host harnesses for %s\n", root.agentsDir)
		if err := syncHostHarnessesContext(ctx, root.agentsDir, root.stderr()); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			root.warnf("✗ syncing host harnesses: %s\n", err)
			failed++
		}
	}

	if failed > 0 {
		return fmt.Errorf("%d resource(s) failed to sync", failed)
	}
	if selector.empty() {
		touchLastSyncTo(root.agentsDir, cfg, root.stderr())
	}
	printSyncDone(root, syncedCount)
	return nil
}
