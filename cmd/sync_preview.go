package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// syncPlanStatus is the drift verdict for one tracked resource under
// `sage sync --preview`.
type syncPlanStatus string

const (
	// syncPlanChanged: the installed copy differs from its source (source
	// edited upstream, or a file added/removed inside the subtree).
	syncPlanChanged syncPlanStatus = "changed"
	// syncPlanIdentical: the installed copy matches the source byte for byte.
	syncPlanIdentical syncPlanStatus = "identical"
	// syncPlanNew: tracked in the manifest but nothing is installed yet.
	syncPlanNew syncPlanStatus = "new"
	// syncPlanRemoved: files are installed that the source no longer has.
	syncPlanRemoved syncPlanStatus = "removed"
	// syncPlanLive: a local (symlinked) source, which is live by construction.
	syncPlanLive syncPlanStatus = "live"
)

// syncPlanEntry is one row of the preview report. It carries the verdict as
// data so tests can assert the truth table without scraping stdout; printing
// is a thin layer over it.
type syncPlanEntry struct {
	Kind   ResourceKind
	Name   string
	Source string
	Status syncPlanStatus
	// Err is set when the resource could not be inspected (e.g. its clone
	// failed or its source path is missing from the clone). A failed entry has
	// no Status and is counted in syncPlanSummary.Failed.
	Err error
}

// syncPlanSummary aggregates a preview run.
type syncPlanSummary struct {
	Changed   int
	Identical int
	New       int
	Removed   int
	Live      int
	Failed    int
}

func (s *syncPlanSummary) add(st syncPlanStatus) {
	switch st {
	case syncPlanChanged:
		s.Changed++
	case syncPlanIdentical:
		s.Identical++
	case syncPlanNew:
		s.New++
	case syncPlanRemoved:
		s.Removed++
	case syncPlanLive:
		s.Live++
	}
}

// Drift reports whether the manifest has drifted from what is installed, which
// is exactly what makes `sage sync --preview` exit non-zero.
func (s syncPlanSummary) Drift() bool {
	return s.Changed > 0 || s.New > 0 || s.Removed > 0
}

// testPreviewClone lets tests observe the temp directory cloneRepo hands back,
// so they can assert preview leaves no clone residue behind. It follows the
// testSwapHook / testCopyFileHook convention used elsewhere in this package.
var testPreviewClone func(ctx context.Context, repo, ref string) (string, error)

// localPreviewStatus measures how the installed entry for src differs from it.
func localPreviewStatus(agentsDir string, kind ResourceKind, r Resource, src string) (syncPlanStatus, error) {
	if _, err := os.Stat(src); err != nil {
		return "", fmt.Errorf("local source not found: %w", err)
	}
	dest, err := containedResourceDestination(agentsDir, kind, r.Name)
	if err != nil {
		return "", err
	}
	candidates := []string{dest}
	if kind == KindMemory {
		candidates = append(candidates, dest+".md")
	}
	cleanSrc := filepath.Clean(src)
	for _, cand := range candidates {
		fi, err := os.Lstat(cand)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			if kind == KindSkill && fi.IsDir() {
				if ok, _ := isLocalMirroredSkillInstallManagedBySage(cand); ok {
					return syncPlanLive, nil
				}
			}
			return "", fmt.Errorf("destination exists as file or directory, not symlink: %s", cand)
		}
		target, rerr := os.Readlink(cand)
		if rerr == nil && filepath.IsAbs(target) && target == src {
			// src was already statted above; cand holds the exact same raw absolute path.
			return syncPlanLive, nil
		}
		if _, err := os.Stat(cand); err != nil {
			if os.IsNotExist(err) {
				return "", fmt.Errorf("broken symlink at %s", cand)
			}
			return "", err
		}
		if rerr == nil {
			absTarget := target
			if !filepath.IsAbs(target) {
				absTarget = filepath.Join(filepath.Dir(cand), target)
			}
			if filepath.Clean(absTarget) != cleanSrc {
				return syncPlanChanged, nil
			}
		}
		return syncPlanLive, nil
	}
	return syncPlanNew, nil
}

// buildSyncPlan computes the drift report for every tracked resource without
// writing anything. Local (symlinked) resources are live; remote resources are
// cloned at their tracked ref and compared against the installed subtree, with
// each (repo, ref) cloned at most once. Optional filters narrow the input set
// (used by `sage sync <selector> --preview`); a resource must pass every
// filter to appear in the report.
//
// The comparison runs against syncInstallRoot, the directory `sage sync`
// actually writes (the profile catalog when active profiles move installs
// there), never the derived active tree alone. Active-tree drift a sync would
// repair is folded in from the reconciler's own plan.
func buildSyncPlan(agentsDir string, cfg *Config, filters ...resourceFilter) ([]syncPlanEntry, syncPlanSummary) {
	entries, summary, _ := buildSyncPlanContext(context.Background(), agentsDir, cfg, filters...)
	return entries, summary
}

// resourceKey identifies a tracked resource across the preview's status maps.
type resourceKey struct {
	kind ResourceKind
	name string
}

// profileActivationDrift returns the resources whose entry in the active tree
// a sync would relink or prune. The install root holds the authoritative copy
// when profiles are active (syncInstallRoot returns the catalog); the active
// tree is derived from it, so comparing only the install root would miss a
// missing, stale, or prunable active entry that a sync repairs. Detection uses
// the same planProfileActivation the reconciler applies, so the two cannot
// disagree. Nil when sync installs straight into agentsDir, where the install
// root and the active tree are the same directory.
func profileActivationDrift(agentsDir string, cfg *Config) map[resourceKey]bool {
	if samePath(syncInstallRoot(agentsDir, cfg), agentsDir) {
		return nil
	}
	_, actions := planProfileActivation(agentsDir, cfg)
	drift := make(map[resourceKey]bool, len(actions))
	for _, a := range actions {
		drift[resourceKey{kind: a.Kind, name: a.Name}] = true
	}
	return drift
}

// activationAdjusted folds an active-tree mismatch into the install status.
// Install drift wins (it names the more specific problem); otherwise an
// activation mismatch is reported as changed because a sync would rewrite it.
func activationAdjusted(st syncPlanStatus, drift bool) syncPlanStatus {
	if !drift {
		return st
	}
	switch st {
	case syncPlanNew, syncPlanChanged, syncPlanRemoved:
		return st
	default:
		return syncPlanChanged
	}
}

func buildSyncPlanContext(ctx context.Context, agentsDir string, cfg *Config, filters ...resourceFilter) ([]syncPlanEntry, syncPlanSummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var entries []syncPlanEntry
	var summary syncPlanSummary

	// Every status below is measured at the directory `sage sync` installs
	// into — the profile catalog when active profiles move installs there —
	// and then adjusted for the derived active tree. One plan, two consumers.
	installRoot := syncInstallRoot(agentsDir, cfg)
	activationDrift := profileActivationDrift(agentsDir, cfg)
	localPaths := make(map[string]string)

	keep := func(r Resource) bool {
		for _, f := range filters {
			if f != nil && !f(r) {
				return false
			}
		}
		return true
	}

	type kindRes struct {
		kind ResourceKind
		res  Resource
	}
	var remote []kindRes

	appendKind := func(kind ResourceKind, rs []Resource) error {
		for _, r := range rs {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !keep(r) {
				continue
			}
			if r.LocalPath != "" {
				resolved, rerr := resolveLocalPathCached(r.LocalPath, localPaths)
				if rerr != nil {
					entries = append(entries, syncPlanEntry{Kind: kind, Name: r.Name, Source: r.LocalPath, Err: rerr})
					summary.Failed++
					continue
				}
				src := resolved
				if r.Path != "" && r.Path != "." {
					src = filepath.Join(resolved, filepath.FromSlash(r.Path))
				}
				status, serr := localPreviewStatus(installRoot, kind, r, src)
				if serr != nil {
					entries = append(entries, syncPlanEntry{Kind: kind, Name: r.Name, Source: r.LocalPath, Err: serr})
					summary.Failed++
					continue
				}
				status = activationAdjusted(status, activationDrift[resourceKey{kind: kind, name: r.Name}])
				entries = append(entries, syncPlanEntry{Kind: kind, Name: r.Name, Source: r.LocalPath, Status: status})
				summary.add(status)
				continue
			}
			remote = append(remote, kindRes{kind, r})
		}
		return nil
	}
	for _, pair := range []struct {
		kind ResourceKind
		rs   []Resource
	}{
		{KindSkill, cfg.Skills},
		{KindAgent, cfg.Agents},
		{KindTask, cfg.Tasks},
		{KindMemory, cfg.Memories},
	} {
		if err := appendKind(pair.kind, pair.rs); err != nil {
			return nil, summary, err
		}
	}

	// Group by (repo, ref) so each repo is cloned at most once.
	type repoKey struct{ repo, ref string }
	groups := make(map[repoKey][]kindRes)
	var order []repoKey
	for _, e := range remote {
		k := repoKey{e.res.Repo, e.res.Ref}
		if _, seen := groups[k]; !seen {
			order = append(order, k)
		}
		groups[k] = append(groups[k], e)
	}

	cloneFn := func(ctx context.Context, repo, ref string, paths []string) (string, error) {
		if testPreviewClone != nil {
			return testPreviewClone(ctx, repo, ref)
		}
		return cloneRepoPathsContext(ctx, repo, ref, paths)
	}

	for _, k := range order {
		if err := ctx.Err(); err != nil {
			return nil, summary, err
		}
		source := redactURL(k.repo)
		paths := make([]string, 0, len(groups[k]))
		for _, e := range groups[k] {
			paths = append(paths, e.res.Path)
		}
		// One slow source must not hold the whole preview, so each clone runs
		// under the same per-source budget a sync gives it; a source past the
		// budget is reported as failed and the rest of the plan still prints.
		sourceCtx, cancelSource := context.WithTimeout(ctx, syncRemoteTimeout)
		tmpDir, err := cloneFn(sourceCtx, k.repo, k.ref, paths)
		cancelSource()
		if err != nil {
			if ctx.Err() != nil {
				return nil, summary, ctx.Err()
			}
			cloneErr := redactError(err)
			if errors.Is(err, context.DeadlineExceeded) {
				cloneErr = remoteTimeoutSkipError()
			}
			for _, e := range groups[k] {
				entries = append(entries, syncPlanEntry{
					Kind:   e.kind,
					Name:   e.res.Name,
					Source: source,
					Err:    cloneErr,
				})
				summary.Failed++
			}
			continue
		}

		if err := func() error {
			// Always clean the clone, even if a comparison fails or ctx cancels.
			defer func() { _ = os.RemoveAll(tmpDir) }()
			for _, e := range groups[k] {
				if err := ctx.Err(); err != nil {
					return err
				}
				entry := syncPlanEntry{Kind: e.kind, Name: e.res.Name, Source: source}
				status, cerr := compareRemoteResource(installRoot, e.kind, e.res, tmpDir)
				if cerr != nil {
					entry.Err = redactError(cerr)
					summary.Failed++
				} else {
					entry.Status = activationAdjusted(status, activationDrift[resourceKey{kind: e.kind, name: e.res.Name}])
					summary.add(entry.Status)
				}
				entries = append(entries, entry)
			}
			return nil
		}(); err != nil {
			return nil, summary, err
		}
	}

	return entries, summary, nil
}

// compareRemoteResource resolves a remote resource's source path inside an
// already-cloned tmpDir and its installed destination, then compares them.
func compareRemoteResource(agentsDir string, kind ResourceKind, r Resource, tmpDir string) (syncPlanStatus, error) {
	cleanRel, err := repoRelPath(r.Path)
	if err != nil {
		return "", err
	}
	srcPath, err := containedRepoPath(tmpDir, cleanRel)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(srcPath); err != nil {
		return "", fmt.Errorf("path %q not found in repo: %w", r.Path, err)
	}
	dst, err := containedResourceDestination(agentsDir, kind, r.Name)
	if err != nil {
		return "", err
	}
	return compareInstalledToSource(srcPath, dst, kind)
}

// compareInstalledToSource recursively compares an installed destination
// subtree against the source subtree it was installed from.
//
//   - dest absent            -> new
//   - dest is a symlink      -> live (a local install is live by construction)
//   - source and dest differ -> changed (source-only files or per-file hash/mode)
//   - dest has files the source lacks (and nothing else differs) -> removed
//   - otherwise              -> identical
//
// kind decides whether the source fingerprint needs the install path's skill
// manifest repair applied first: install rewrites an invalid frontmatter name,
// so a raw-source comparison would report drift on every run.
func compareInstalledToSource(srcPath, dstPath string, kind ResourceKind) (syncPlanStatus, error) {
	dstInfo, err := os.Lstat(dstPath)
	if os.IsNotExist(err) {
		return syncPlanNew, nil
	} else if err != nil {
		return "", err
	}
	if dstInfo.Mode()&os.ModeSymlink != 0 {
		return syncPlanLive, nil
	}

	srcFiles, err := scanResourceFiles(srcPath)
	if err != nil {
		return "", err
	}
	if kind == KindSkill {
		if err := applyExpectedSkillManifestRepair(srcPath, srcFiles); err != nil {
			return "", err
		}
	}
	dstFiles, err := scanResourceFiles(dstPath)
	if err != nil {
		return "", err
	}

	changed := false
	for rel, sf := range srcFiles {
		df, ok := dstFiles[rel]
		if !ok {
			changed = true
			continue
		}
		if sf.hash != df.hash || sf.mode != df.mode {
			changed = true
		}
	}

	removed := false
	for rel := range dstFiles {
		if _, ok := srcFiles[rel]; !ok {
			removed = true
		}
	}

	switch {
	case changed:
		return syncPlanChanged, nil
	case removed:
		return syncPlanRemoved, nil
	default:
		return syncPlanIdentical, nil
	}
}

// applyExpectedSkillManifestRepair rewrites the source SKILL.md fingerprint to
// the content the install path will write, so a skill whose checked-in name
// sage sanitizes (e.g. "a::b" -> "a-b") compares equal instead of drifting
// forever. A repair error leaves the raw fingerprint: the install fails on it,
// and the preview already reports the difference.
func applyExpectedSkillManifestRepair(srcPath string, files map[string]fileState) error {
	data, manifestPath, err := readSkillManifest(srcPath)
	if err != nil {
		return err
	}
	if manifestPath == "" || len(data) > maxSkillManifestBytes {
		return nil
	}
	rewritten, repair, err := rewriteSkillManifestName(data)
	if err != nil || !repair.Applied {
		return nil
	}
	rel, err := filepath.Rel(srcPath, manifestPath)
	if err != nil {
		return err
	}
	rel = filepath.ToSlash(rel)
	st, ok := files[rel]
	if !ok {
		return nil
	}
	st.hash = sha256.Sum256(rewritten)
	files[rel] = st
	return nil
}

// fileState is the per-file fingerprint used for drift comparison.
type fileState struct {
	hash [sha256.Size]byte
	mode os.FileMode
}

// scanResourceFiles fingerprints every regular file under root. A regular-file
// root is returned under the relative path ".". Symlinks and special files are
// refused: the install path refuses them too, so a comparison that met one
// would be comparing something sage cannot install.
func scanResourceFiles(root string) (map[string]fileState, error) {
	files := make(map[string]fileState)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// VCS metadata inside an installed copy is clone scaffolding, not
			// resource content. Installs no longer carry it, but older ones do;
			// ignoring it keeps the comparison about what sage installs.
			if d.Name() == ".git" && p != root {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("unsupported symlink in resource: %s", p)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("unsupported special file (%s): %s", specialFileType(d.Type()), p)
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return relErr
		}
		sum, hashErr := hashResourceFile(p)
		if hashErr != nil {
			return hashErr
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		files[filepath.ToSlash(rel)] = fileState{hash: sum, mode: info.Mode().Perm()}
		return nil
	})
	return files, err
}

// hashResourceFile returns the SHA-256 digest of a file's contents.
func hashResourceFile(path string) ([sha256.Size]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return [sha256.Size]byte{}, err
	}
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// previewSymbol returns the colored glyph for a status, used as the first
// column of the preview grid. Color is layered on the glyph+word pair via
// the word's existing colorStatusFor, so every line passes the cli-style
// "color is enhancement, never information" rule: the symbol+word pair is
// legible when color is stripped.
func previewSymbol(st syncPlanStatus, useColor bool) string {
	switch st {
	case syncPlanChanged:
		return colorizeFor("●", ansiYellow, useColor)
	case syncPlanNew:
		return colorizeFor("●", ansiGreen, useColor)
	case syncPlanRemoved:
		return colorizeFor("●", ansiRed, useColor)
	case syncPlanLive:
		return colorizeFor("●", ansiCyan, useColor)
	case syncPlanIdentical:
		return colorizeFor("○", ansiDim, useColor)
	default:
		return colorizeFor("●", ansiDim, useColor)
	}
}

// previewRule returns a thin rule sized to the preview's widest data row so
// the header reads as one visual block.
func previewRule(entries []syncPlanEntry, useColor bool) string {
	w := 0
	for _, e := range entries {
		n := len(string(e.Status)) + 1 + len(string(e.Kind)) + 1 + len(e.Name) + 3 + len(e.Source) + 1
		if e.Err != nil {
			n += 2 + len(e.Err.Error())
		}
		if n > w {
			w = n
		}
	}
	if w < 48 {
		w = 48
	}
	if w > 120 {
		w = 120
	}
	return colorizeFor(strings.Repeat("─", w), ansiDim, useColor)
}

// printSyncPlanTo renders the report to out. One line per resource, then a
// summary trailer that states the run changed nothing.
func printSyncPlanTo(out io.Writer, entries []syncPlanEntry, summary syncPlanSummary, useColor bool) {
	if len(entries) == 0 {
		_, _ = fmt.Fprintf(out, "Summary: %d changed, %d identical, %d new, %d removed, %d live. Preview only — nothing changed.\n",
			summary.Changed, summary.Identical, summary.New, summary.Removed, summary.Live)
		return
	}
	// Column widths so NAME/KIND/SOURCE scan as a table at a glance.
	kindW, nameW := 0, 0
	for _, e := range entries {
		if l := len(string(e.Kind)); l > kindW {
			kindW = l
		}
		if l := len(e.Name); l > nameW {
			nameW = l
		}
	}
	// Stable column order: STATUS  KIND  NAME  SOURCE — status first so drift
	// pops in a vertical scan (F-pattern), name is the actor, source is context.
	for _, e := range entries {
		if e.Err != nil {
			_, _ = fmt.Fprintf(out, "%s %-9s  %-*s  %-*s  %s\n",
				colorCrossFor(useColor),
				colorizeFor("failed", ansiRed, useColor),
				kindW, e.Kind,
				nameW, e.Name,
				e.Source)
			_, _ = fmt.Fprintf(out, "   %s\n", colorizeFor("↳ "+e.Err.Error(), ansiDim, useColor))
			continue
		}
		_, _ = fmt.Fprintf(out, "%s %-9s  %-*s  %-*s  %s\n",
			previewSymbol(e.Status, useColor),
			colorStatusFor(e.Status, useColor),
			kindW, e.Kind,
			nameW, e.Name,
			e.Source)
	}
	_, _ = fmt.Fprintln(out, previewRule(entries, useColor))
	if summary.Drift() || summary.Failed > 0 {
		_, _ = fmt.Fprintf(out, "Drift: %d changed · %d new · %d removed", summary.Changed, summary.New, summary.Removed)
		if summary.Failed > 0 {
			_, _ = fmt.Fprintf(out, " · %d failed", summary.Failed)
		}
		_, _ = fmt.Fprintf(out, " — preview only, nothing changed. Run sage sync to apply.\n")
	} else {
		_, _ = fmt.Fprintf(out, "All up to date: %d identical · %d live — preview only, nothing changed.\n", summary.Identical, summary.Live)
	}
}

// syncPreviewJSONEntry is one row of the JSON preview report.
type syncPreviewJSONEntry struct {
	Kind   ResourceKind   `json:"kind"`
	Name   string         `json:"name"`
	Source string         `json:"source"`
	Status syncPlanStatus `json:"status,omitempty"`
	Error  string         `json:"error,omitempty"`
}

// syncPreviewJSONOutput is the stable machine-readable shape of
// `sage sync --preview --json`. Entries mirrors buildSyncPlan output; summary
// mirrors syncPlanSummary; drift mirrors Drift(). Keys are additive-only.
type syncPreviewJSONOutput struct {
	Entries []syncPreviewJSONEntry `json:"entries"`
	Summary syncPreviewJSONSummary `json:"summary"`
	Drift   bool                   `json:"drift"`
}

type syncPreviewJSONSummary struct {
	Changed   int `json:"changed"`
	Identical int `json:"identical"`
	New       int `json:"new"`
	Removed   int `json:"removed"`
	Live      int `json:"live"`
	Failed    int `json:"failed"`
}

func printSyncPlanJSONTo(w io.Writer, entries []syncPlanEntry, summary syncPlanSummary) {
	je := make([]syncPreviewJSONEntry, 0, len(entries))
	for _, e := range entries {
		row := syncPreviewJSONEntry{Kind: e.Kind, Name: e.Name, Source: e.Source}
		if e.Err != nil {
			row.Error = e.Err.Error()
		} else {
			row.Status = e.Status
		}
		je = append(je, row)
	}
	out := syncPreviewJSONOutput{
		Entries: je,
		Summary: syncPreviewJSONSummary(summary),
		Drift:   summary.Drift(),
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(out)
}

// runSyncPreview prints the drift report and returns an error when there is
// something to do: any drift, or any resource that could not be inspected.
// It never writes. Optional filters restrict the report to a selection, so
// drift outside the selection does not affect the exit status.
func runSyncPreview(agentsDir string, cfg *Config, args ...any) error {
	return runSyncPreviewWithJSON(agentsDir, cfg, false, args...)
}

func runSyncPreviewWithJSON(agentsDir string, cfg *Config, asJSON bool, args ...any) error {
	return runSyncPreviewContext(context.Background(), os.Stdout, colorEnabledFor(false, stdoutIsTTY), agentsDir, cfg, asJSON, args...)
}

func runSyncPreviewContext(ctx context.Context, out io.Writer, useColor bool, agentsDir string, cfg *Config, asJSON bool, args ...any) error {
	var filters []resourceFilter
	for _, a := range args {
		switch v := a.(type) {
		case bool:
			asJSON = v
		case resourceFilter:
			filters = append(filters, v)
		case func(Resource) bool:
			filters = append(filters, resourceFilter(v))
		}
	}
	entries, summary, err := buildSyncPlanContext(ctx, agentsDir, cfg, filters...)
	if err != nil {
		return err
	}
	if asJSON {
		printSyncPlanJSONTo(out, entries, summary)
	} else {
		printSyncPlanTo(out, entries, summary, useColor)
	}
	if summary.Failed > 0 {
		return fmt.Errorf("%d resource(s) failed to preview", summary.Failed)
	}
	if summary.Drift() {
		return fmt.Errorf("drift detected: %d changed, %d new, %d removed", summary.Changed, summary.New, summary.Removed)
	}
	return nil
}
