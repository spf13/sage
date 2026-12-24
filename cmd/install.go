package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	securejoin "github.com/cyphar/filepath-securejoin"
)

const (
	dirMode  os.FileMode = 0755
	fileMode os.FileMode = 0644
)

func specialFileType(mode os.FileMode) string {
	switch {
	case mode&os.ModeNamedPipe != 0:
		return "named pipe (FIFO)"
	case mode&os.ModeSocket != 0:
		return "socket"
	case mode&os.ModeDevice != 0 || mode&os.ModeCharDevice != 0:
		return "device file"
	default:
		return "special file"
	}
}

// installTxn represents an in-flight resource update transaction on one install root.
type installTxn struct {
	dest    string
	backup  string
	stage   string
	hadDest bool
	swapped bool
}

var (
	testCopyFileHook func(src, dst string) error
	testSwapHook     func(stage, dest string) error
	testRepairHook   func(stage string) error
	symlinkFn        = os.Symlink
)

// Commit finalizes the update on this root by removing backup and staging paths.
func (t *installTxn) Commit() error {
	var errs []error
	if t.backup != "" {
		if err := os.RemoveAll(t.backup); err != nil {
			errs = append(errs, fmt.Errorf("removing backup %s: %w", t.backup, err))
		}
	}
	if t.stage != "" {
		_ = os.RemoveAll(t.stage)
	}
	return errors.Join(errs...)
}

// Rollback restores the previous state on this root and cleans up staging/backup.
func (t *installTxn) Rollback() error {
	var errs []error
	if t.swapped {
		if err := os.RemoveAll(t.dest); err != nil {
			errs = append(errs, fmt.Errorf("removing failed destination %s: %w", t.dest, err))
		}
		if t.hadDest && t.backup != "" {
			if err := os.Rename(t.backup, t.dest); err != nil {
				errs = append(errs, fmt.Errorf("restoring backup %s to %s: %w", t.backup, t.dest, err))
			}
		}
	} else if t.hadDest && t.backup != "" {
		if _, err := os.Lstat(t.backup); err == nil {
			if _, destErr := os.Lstat(t.dest); os.IsNotExist(destErr) {
				if err := os.Rename(t.backup, t.dest); err != nil {
					errs = append(errs, fmt.Errorf("restoring backup %s to %s: %w", t.backup, t.dest, err))
				}
			}
		}
	}
	if t.stage != "" {
		_ = os.RemoveAll(t.stage)
	}
	return errors.Join(errs...)
}

func commitAll(txns []installTxn) error {
	var errs []error
	for i := range txns {
		if err := txns[i].Commit(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func rollbackAll(txns []installTxn) error {
	var errs []error
	for i := len(txns) - 1; i >= 0; i-- {
		if err := txns[i].Rollback(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// recoverAbandoned restores or cleans any abandoned backup or staging paths for dest.
// If dest is missing and dest.sage-backup exists, it restores the backup to dest.
// If dest exists and dest.sage-backup exists, it removes the backup.
// It unconditionally cleans any dest.sage-stage path.
func recoverAbandoned(dest string) error {
	staging := dest + ".sage-stage"
	backup := dest + ".sage-backup"

	_, backupErr := os.Lstat(backup)
	_, destErr := os.Lstat(dest)

	if backupErr == nil {
		if os.IsNotExist(destErr) {
			if err := os.Rename(backup, dest); err != nil {
				return fmt.Errorf("recovering backup %s to %s: %w", backup, dest, err)
			}
		} else if destErr == nil {
			if err := os.RemoveAll(backup); err != nil {
				return fmt.Errorf("removing abandoned backup %s: %w", backup, err)
			}
		}
	}

	if _, stageErr := os.Lstat(staging); stageErr == nil {
		if err := os.RemoveAll(staging); err != nil {
			return fmt.Errorf("removing abandoned staging %s: %w", staging, err)
		}
	}
	return nil
}

// recoverAbandonedInRoots scans all managed resource subdirectories under agentsDir
// (and Gemini mirror roots) and recovers any abandoned staging or backup files.
func recoverAbandonedInRoots(agentsDir string) error {
	seenDirs := make(map[string]bool)

	for _, kind := range allResourceKinds {
		for _, root := range resourceInstallRoots(agentsDir, kind) {
			kindDir := filepath.Join(root, subDir(kind))
			if seenDirs[kindDir] {
				continue
			}
			seenDirs[kindDir] = true

			entries, err := os.ReadDir(kindDir)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return fmt.Errorf("reading %s for recovery: %w", kindDir, err)
			}

			for _, entry := range entries {
				name := entry.Name()
				suffix := ""
				switch {
				case strings.HasSuffix(name, ".sage-backup"):
					suffix = ".sage-backup"
				case strings.HasSuffix(name, ".sage-stage"):
					suffix = ".sage-stage"
				default:
					continue
				}
				// An entry named exactly ".sage-backup" or ".sage-stage" carries
				// no resource name. Recovering it would take the kind directory
				// itself as the destination and act on its sibling paths, which
				// belong to no resource: skip it instead of deleting them.
				targetName := strings.TrimSuffix(name, suffix)
				if targetName == "" {
					continue
				}
				if err := recoverAbandoned(filepath.Join(kindDir, targetName)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// syncResourceContext clones the repo, copies the resource path into
// agentsDir/<subDir(kind)>/<name>, and cleans up the temp clone. Only the
// resource's own path is fetched when the clone can be narrowed to it.
func syncResourceContext(ctx context.Context, agentsDir string, kind ResourceKind, r Resource, errOut io.Writer, tracker ...*skillManifestCollisionTracker) ([]installTxn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tmpDir, err := cloneRepoPathsContext(ctx, r.Repo, r.Ref, []string{r.Path})
	if err != nil {
		return nil, redactError(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	return syncResourceFromDirContext(ctx, agentsDir, kind, tmpDir, r, errOut, tracker...)
}

// syncResourceFromDir copies the resource from an already-cloned tmpDir.
//
// Conflict policy for managed destinations:
//  1. Existing directory/file: updated transactionally by copying new content
//     to a sibling .sage-stage path on the same filesystem, backing up the current
//     destination to .sage-backup, and renaming staging into place. The backup is
//     retained until the caller successfully persists the manifest.
//  2. Existing symlink: replaced safely without traversing it. The symlink itself
//     is moved to .sage-backup and replaced with the new resource; rollback restores
//     the symlink, and commit removes the backup symlink. The external target is never
//     modified.
//  3. Type mismatch: if destination exists as a file when incoming is a directory,
//     or vice versa, an explicit conflict error is returned.
func syncResourceFromDir(agentsDir string, kind ResourceKind, tmpDir string, r Resource, tracker ...*skillManifestCollisionTracker) ([]installTxn, error) {
	return syncResourceFromDirContext(context.Background(), agentsDir, kind, tmpDir, r, os.Stderr, tracker...)
}

func syncResourceFromDirContext(ctx context.Context, agentsDir string, kind ResourceKind, tmpDir string, r Resource, errOut io.Writer, tracker ...*skillManifestCollisionTracker) ([]installTxn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanTmp, err := filepath.Abs(tmpDir)
	if err != nil {
		cleanTmp = filepath.Clean(tmpDir)
	}
	cleanRel, err := repoRelPath(r.Path)
	if err != nil {
		return nil, err
	}

	// Reject any symlink or special file in the path components before resolving.
	curr := cleanTmp
	for _, part := range strings.Split(cleanRel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		curr = filepath.Join(curr, part)
		fi, lerr := os.Lstat(curr)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				break
			}
			return nil, fmt.Errorf("checking path %q in repo: %w", r.Path, lerr)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, conflictErrorf("unsupported symlink in remote resource: %s", curr)
		}
		if !fi.Mode().IsRegular() && !fi.IsDir() {
			return nil, conflictErrorf("unsupported special file (%s): %s", specialFileType(fi.Mode()), curr)
		}
	}

	srcPath, err := containedRepoPath(cleanTmp, cleanRel)
	if err != nil {
		return nil, err
	}
	lstatInfo, err := os.Lstat(srcPath)
	if err != nil {
		return nil, notFoundError(fmt.Errorf("path %q not found in repo: %w", r.Path, err))
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 {
		return nil, conflictErrorf("unsupported symlink in remote resource: %s", srcPath)
	}
	if !lstatInfo.Mode().IsRegular() && !lstatInfo.IsDir() {
		return nil, conflictErrorf("unsupported special file (%s): %s", specialFileType(lstatInfo.Mode()), srcPath)
	}
	info := lstatInfo
	var skillRepair skillManifestRepair
	var checkedTracker bool

	roots := resourceInstallRoots(agentsDir, kind)
	var txns []installTxn

	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			_ = rollbackAll(txns)
			if tr := firstCollisionTracker(tracker); tr != nil {
				tr.forget(skillRepair)
			}
			return nil, err
		}
		dest, err := containedResourceDestination(root, kind, r.Name)
		if err != nil {
			_ = rollbackAll(txns)
			if tr := firstCollisionTracker(tracker); tr != nil {
				tr.forget(skillRepair)
			}
			return nil, err
		}

		if err := recoverAbandoned(dest); err != nil {
			_ = rollbackAll(txns)
			if tr := firstCollisionTracker(tracker); tr != nil {
				tr.forget(skillRepair)
			}
			return nil, fmt.Errorf("recovering abandoned paths for %s: %w", dest, err)
		}

		var hadDest bool
		if fi, err := os.Lstat(dest); err == nil {
			if fi.Mode()&os.ModeSymlink == 0 {
				if info.IsDir() && !fi.IsDir() {
					_ = rollbackAll(txns)
					if tr := firstCollisionTracker(tracker); tr != nil {
						tr.forget(skillRepair)
					}
					return nil, conflictErrorf("destination %s already exists as a file, but incoming resource is a directory", dest)
				}
				if !info.IsDir() && fi.IsDir() {
					_ = rollbackAll(txns)
					if tr := firstCollisionTracker(tracker); tr != nil {
						tr.forget(skillRepair)
					}
					return nil, conflictErrorf("destination %s already exists as a directory, but incoming resource is a file", dest)
				}
			}
			hadDest = true
		} else if !os.IsNotExist(err) {
			_ = rollbackAll(txns)
			if tr := firstCollisionTracker(tracker); tr != nil {
				tr.forget(skillRepair)
			}
			return nil, fmt.Errorf("checking destination %s: %w", dest, err)
		}

		staging := dest + ".sage-stage"
		backup := dest + ".sage-backup"

		_ = os.RemoveAll(staging)

		if err := os.MkdirAll(filepath.Dir(dest), dirMode); err != nil {
			_ = rollbackAll(txns)
			if tr := firstCollisionTracker(tracker); tr != nil {
				tr.forget(skillRepair)
			}
			return nil, fmt.Errorf("creating parent dir for %s: %w", dest, err)
		}

		if info.IsDir() {
			if err := copyDirContext(ctx, srcPath, staging); err != nil {
				_ = os.RemoveAll(staging)
				_ = rollbackAll(txns)
				if tr := firstCollisionTracker(tracker); tr != nil {
					tr.forget(skillRepair)
				}
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return nil, err
				}
				return nil, fmt.Errorf("staging %s: %w", dest, err)
			}
		} else {
			if err := copyFileContext(ctx, srcPath, staging); err != nil {
				_ = os.RemoveAll(staging)
				_ = rollbackAll(txns)
				if tr := firstCollisionTracker(tracker); tr != nil {
					tr.forget(skillRepair)
				}
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return nil, err
				}
				return nil, fmt.Errorf("staging %s: %w", dest, err)
			}
		}

		if err := ctx.Err(); err != nil {
			_ = os.RemoveAll(staging)
			_ = rollbackAll(txns)
			if tr := firstCollisionTracker(tracker); tr != nil {
				tr.forget(skillRepair)
			}
			return nil, err
		}

		if kind == KindSkill && info.IsDir() {
			had, err := hasSkillManifest(staging)
			if err != nil {
				_ = os.RemoveAll(staging)
				_ = rollbackAll(txns)
				if tr := firstCollisionTracker(tracker); tr != nil && checkedTracker {
					tr.forget(skillRepair)
				}
				return nil, err
			}
			if had {
				rep, err := repairCopiedSkillManifest(staging, true)
				if err != nil {
					_ = os.RemoveAll(staging)
					_ = rollbackAll(txns)
					if tr := firstCollisionTracker(tracker); tr != nil && checkedTracker {
						tr.forget(skillRepair)
					}
					return nil, fmt.Errorf("repairing staged skill %s: %w", staging, err)
				}
				skillRepair = rep
				tr := firstCollisionTracker(tracker)
				if tr != nil && !checkedTracker {
					if err := tr.check(skillRepair); err != nil {
						_ = os.RemoveAll(staging)
						_ = rollbackAll(txns)
						return nil, conflictError(err)
					}
					checkedTracker = true
				}
			}
		}

		if err := ctx.Err(); err != nil {
			_ = os.RemoveAll(staging)
			_ = rollbackAll(txns)
			if tr := firstCollisionTracker(tracker); tr != nil && checkedTracker {
				tr.forget(skillRepair)
			}
			return nil, err
		}

		txn := installTxn{
			dest:    dest,
			stage:   staging,
			backup:  backup,
			hadDest: hadDest,
		}

		if hadDest {
			if err := os.Rename(dest, backup); err != nil {
				_ = os.RemoveAll(staging)
				_ = rollbackAll(txns)
				if tr := firstCollisionTracker(tracker); tr != nil {
					tr.forget(skillRepair)
				}
				return nil, fmt.Errorf("backing up %s to %s: %w", dest, backup, err)
			}
		}

		if testSwapHook != nil {
			if err := testSwapHook(staging, dest); err != nil {
				if hadDest {
					_ = os.Rename(backup, dest)
				}
				_ = os.RemoveAll(staging)
				_ = rollbackAll(txns)
				if tr := firstCollisionTracker(tracker); tr != nil {
					tr.forget(skillRepair)
				}
				return nil, fmt.Errorf("activating staged resource at %s: %w", dest, err)
			}
		}

		if err := os.Rename(staging, dest); err != nil {
			if hadDest {
				_ = os.Rename(backup, dest)
			}
			_ = os.RemoveAll(staging)
			_ = rollbackAll(txns)
			if tr := firstCollisionTracker(tracker); tr != nil {
				tr.forget(skillRepair)
			}
			return nil, fmt.Errorf("activating staged resource at %s: %w", dest, err)
		}

		txn.swapped = true
		txns = append(txns, txn)
	}

	if kind == KindSkill && skillRepair.Applied && errOut != nil {
		_, _ = fmt.Fprintf(errOut, "repaired skill manifest name %q -> %q\n", skillRepair.OriginalName, skillRepair.SanitizedName)
	}

	return txns, nil
}

// resourceInstallRoots returns each root that should receive a resource.
// Gemini discovers global skills directly from ~/.gemini/config/skills.
func resourceInstallRoots(agentsDir string, kind ResourceKind) []string {
	roots := []string{agentsDir}
	if kind != KindSkill {
		return roots
	}

	home, err := os.UserHomeDir()
	if err != nil || !samePath(agentsDir, filepath.Join(home, ".agents")) {
		return roots
	}
	return append(roots, filepath.Join(home, ".gemini", "config"))
}

func mirrorExistingSkills(agentsDir string) error {
	return mirrorExistingSkillsContext(context.Background(), agentsDir, os.Stderr)
}

// mirrorExistingSkillsContext mirrors the skills under the primary agents root
// into the Gemini config root. A skill whose entry can be read but whose files
// cannot - on Windows a junction on the path yields "The path cannot be
// traversed because it contains an untrusted mount point" - is skipped with a
// warning and the rest of the mirror still runs: reaching one unreadable skill
// must not void the mirror for every other skill. Errors are returned only for
// whole-mirror problems: an unreadable source root, an unusable destination
// root, a failed destination write, or ctx cancellation.
func mirrorExistingSkillsContext(ctx context.Context, agentsDir string, errOut io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	roots := resourceInstallRoots(agentsDir, KindSkill)
	if len(roots) < 2 {
		return nil
	}

	sourceRoot := filepath.Join(roots[0], "skills")
	entries, err := os.ReadDir(sourceRoot)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading %s: %w", sourceRoot, err)
	}

	mirrored, skipped := 0, 0
	skipSkill := func(name string, reason error) {
		skipped++
		if errOut != nil {
			_, _ = fmt.Fprintf(errOut, "warning: skipping skill %q: %v\n", name, reason)
		}
	}

	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		source := filepath.Join(sourceRoot, name)
		info, err := os.Stat(source)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			skipSkill(name, fmt.Errorf("reading %s: %w", source, err))
			continue
		}
		if !info.IsDir() {
			continue
		}
		marker := filepath.Join(source, "SKILL.md")
		if _, err := os.Stat(marker); os.IsNotExist(err) {
			continue
		} else if err != nil {
			skipSkill(name, fmt.Errorf("reading %s: %w", marker, err))
			continue
		}

		dest, err := containedResourceDestination(roots[1], KindSkill, name)
		if err != nil {
			if _, ok := errors.AsType[*validationError](err); ok {
				skipped++
				if errOut != nil {
					_, _ = fmt.Fprintf(errOut, "warning: skipping unportable skill directory: %v\n", err)
				}
				continue
			}
			return fmt.Errorf("resolving mirror destination for %q: %w", name, err)
		}
		if _, err := os.Lstat(dest); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("checking %s: %w", dest, err)
		}

		sourceInfo, err := os.Lstat(source)
		if err != nil {
			skipSkill(name, fmt.Errorf("reading %s: %w", source, err))
			continue
		}
		if sourceInfo.Mode()&os.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(source)
			if err != nil {
				skipSkill(name, fmt.Errorf("resolving %s: %w", source, err))
				continue
			}
			if err := linkPath(target, dest, KindSkill); err != nil {
				return err
			}
			mirrored++
			continue
		}
		// Stage copy into a sibling directory and atomically rename so an
		// interruption never leaves a half-written skill directory in dest.
		staging := dest + ".sage-stage"
		_ = os.RemoveAll(staging)
		if err := os.MkdirAll(filepath.Dir(dest), dirMode); err != nil {
			return err
		}
		if err := copyDirContext(ctx, source, staging); err != nil {
			_ = os.RemoveAll(staging)
			return err
		}
		if err := ctx.Err(); err != nil {
			_ = os.RemoveAll(staging)
			return err
		}
		if err := os.Rename(staging, dest); err != nil {
			_ = os.RemoveAll(staging)
			return err
		}
		mirrored++
	}

	if (mirrored > 0 || skipped > 0) && errOut != nil {
		_, _ = fmt.Fprintf(errOut, "mirrored %d skill(s) to Gemini, skipped %d\n", mirrored, skipped)
	}
	return nil
}

func samePath(left, right string) bool {
	left, err := filepath.Abs(left)
	if err != nil {
		return false
	}
	right, err = filepath.Abs(right)
	if err != nil {
		return false
	}
	return strings.EqualFold(filepath.Clean(left), filepath.Clean(right))
}

// repoRelPath cleans a repository-relative resource path and rejects one that
// leaves the repository. Callers that also reject symlinked components walk the
// returned cleaned path themselves, before resolving it.
func repoRelPath(resPath string) (string, error) {
	cleanRel := filepath.Clean(filepath.FromSlash(resPath))
	if escapesRel(cleanRel) {
		return "", fmt.Errorf("path %q escapes repo root", resPath)
	}
	return cleanRel, nil
}

// containedRepoPath resolves an already-cleaned repository-relative path inside
// repoDir and rejects anything that lands outside it. The install path and the
// path used to inspect a resource before installing both go through this, so the
// rule cannot drift between them.
func containedRepoPath(repoDir, cleanRel string) (string, error) {
	abs, err := securejoin.SecureJoin(repoDir, cleanRel)
	if err != nil {
		return "", fmt.Errorf("invalid path %q in repo: %w", cleanRel, err)
	}
	rel, err := filepath.Rel(repoDir, abs)
	if err != nil || escapesRel(rel) {
		return "", fmt.Errorf("path %q escapes repo root", cleanRel)
	}
	return abs, nil
}

// removalHint names the command that removes a resource of this kind. Every hint
// must name a command the CLI actually implements - pointing a stuck user at a
// command that does not exist is worse than saying nothing - and
// cmd/root_test.go fails the build if one ever drifts.
func removalHint(kind ResourceKind, name string) string {
	if kind == KindCommand {
		return fmt.Sprintf("delete the %q entry from sage.yaml and the installed file", name)
	}
	return fmt.Sprintf("sage %s remove %s", subDir(kind), name)
}

// existingDestinationError reports a destination sage refuses to overwrite,
// together with the exact command that clears it.
func existingDestinationError(kind ResourceKind, dst string) error {
	hint := removalHint(kind, filepath.Base(dst))
	run := ""
	if kind != KindCommand {
		run = hint
	}
	return conflictError(
		fmt.Errorf(
			"%s already exists as a real file/directory.\n"+
				"To replace it with a local link, remove it first:\n"+
				"  %s\n"+
				"  (or rm -rf %s)",
			dst, hint, dst,
		),
		run,
	)
}

// linkPath creates a symlink at dst pointing to src.
// An existing symlink at dst is silently replaced.
// A regular file or directory at dst causes an error so the user can decide.
func linkPath(src, dst string, kind ResourceKind) error {
	fi, err := os.Lstat(dst)
	if err == nil {
		if fi.Mode()&os.ModeSymlink == 0 {
			return existingDestinationError(kind, dst)
		}
		if err := os.Remove(dst); err != nil {
			return fmt.Errorf("removing existing symlink %s: %w", dst, err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("checking %s: %w", dst, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), dirMode); err != nil {
		return fmt.Errorf("creating parent dir for %s: %w", dst, err)
	}
	if err := symlinkFn(src, dst); err != nil {
		return fmt.Errorf("creating symlink %s → %s: %w", dst, src, err)
	}
	return nil
}

// syncLocalResource creates (or refreshes) a symlink for a locally-sourced resource.
// The symlink destination is agentsDir/<subDir(kind)>/<r.Name>.
// The symlink source is r.LocalPath when r.Path is empty or ".", otherwise r.LocalPath/r.Path.
//
// Conflict policy for local (symlinked) resources:
//  1. Existing real file or directory: refused with an explicit error to prevent
//     accidental destruction of unmanaged or previously cloned data.
//  2. Existing symlink: updated transactionally by backing up the existing symlink
//     to .sage-backup, linking to the new local path, and retaining the backup
//     until caller commits. Rollback restores the prior symlink.
func syncLocalResource(agentsDir string, kind ResourceKind, r Resource, tracker ...*skillManifestCollisionTracker) ([]installTxn, error) {
	return syncLocalResourceContext(context.Background(), agentsDir, kind, r, os.Stderr, nil, tracker...)
}

// syncLocalResourceContext installs one locally-sourced resource. localPaths
// may be nil, in which case r.LocalPath is resolved fresh.
func syncLocalResourceContext(ctx context.Context, agentsDir string, kind ResourceKind, r Resource, errOut io.Writer, localPaths map[string]string, tracker ...*skillManifestCollisionTracker) ([]installTxn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resolvedLocal, err := resolveLocalPathCached(r.LocalPath, localPaths)
	if err != nil {
		return nil, fmt.Errorf("local source %q: %w", r.LocalPath, err)
	}
	src := resolvedLocal
	if r.Path != "" && r.Path != "." {
		src = filepath.Join(resolvedLocal, filepath.FromSlash(r.Path))
	}
	info, err := os.Stat(src)
	if err != nil {
		return nil, fmt.Errorf("local source %q: %w", src, err)
	}

	var sourceHadManifest bool
	var skillRepair skillManifestRepair
	if kind == KindSkill && info.IsDir() {
		rep, had, err := inspectSkillManifestRepair(src)
		if err != nil {
			return nil, err
		}
		sourceHadManifest = had
		if sourceHadManifest {
			skillRepair = rep
			tr := firstCollisionTracker(tracker)
			if tr != nil {
				if err := tr.check(skillRepair); err != nil {
					return nil, err
				}
			}
		}
	}

	needsMirror := (kind == KindSkill && info.IsDir() && sourceHadManifest && skillRepair.Applied)

	var txns []installTxn
	var firstErr error

	if needsMirror {
		for _, root := range resourceInstallRoots(agentsDir, kind) {
			if err := ctx.Err(); err != nil {
				_ = rollbackAll(txns)
				if tr := firstCollisionTracker(tracker); tr != nil {
					tr.forget(skillRepair)
				}
				return nil, err
			}
			dst, err := containedResourceDestination(root, kind, r.Name)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if err := recoverAbandoned(dst); err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("recovering abandoned paths for %s: %w", dst, err)
				}
				continue
			}

			var hadDest bool
			backup := dst + ".sage-backup"
			staging := dst + ".sage-stage"
			_ = os.RemoveAll(staging)

			if fi, err := os.Lstat(dst); err == nil {
				if fi.Mode()&os.ModeSymlink == 0 {
					if !fi.IsDir() {
						if firstErr == nil {
							firstErr = existingDestinationError(kind, dst)
						}
						continue
					}
					managed, merr := isLocalMirroredSkillInstallManagedBySage(dst)
					if merr != nil {
						if firstErr == nil {
							firstErr = merr
						}
						continue
					}
					if !managed {
						if firstErr == nil {
							firstErr = existingDestinationError(kind, dst)
						}
						continue
					}
				}
				hadDest = true
			} else if !os.IsNotExist(err) {
				if firstErr == nil {
					firstErr = fmt.Errorf("checking %s: %w", dst, err)
				}
				continue
			}

			if err := os.MkdirAll(filepath.Dir(dst), dirMode); err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("creating dir for %s: %w", dst, err)
				}
				continue
			}

			if err := copyDirContext(ctx, src, staging); err != nil {
				_ = os.RemoveAll(staging)
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					_ = rollbackAll(txns)
					if tr := firstCollisionTracker(tracker); tr != nil {
						tr.forget(skillRepair)
					}
					return nil, err
				}
				if firstErr == nil {
					firstErr = fmt.Errorf("staging %s: %w", dst, err)
				}
				continue
			}

			if err := ctx.Err(); err != nil {
				_ = os.RemoveAll(staging)
				_ = rollbackAll(txns)
				if tr := firstCollisionTracker(tracker); tr != nil {
					tr.forget(skillRepair)
				}
				return nil, err
			}

			if _, err := repairCopiedSkillManifest(staging, true); err != nil {
				_ = os.RemoveAll(staging)
				if firstErr == nil {
					firstErr = fmt.Errorf("repairing staged skill %s: %w", dst, err)
				}
				continue
			}

			if err := writeLocalMirroredSkillInstallMarker(staging, src); err != nil {
				_ = os.RemoveAll(staging)
				if firstErr == nil {
					firstErr = fmt.Errorf("writing mirror marker for %s: %w", dst, err)
				}
				continue
			}

			txn := installTxn{
				dest:    dst,
				stage:   staging,
				backup:  backup,
				hadDest: hadDest,
			}

			if hadDest {
				if err := os.Rename(dst, backup); err != nil {
					_ = os.RemoveAll(staging)
					if firstErr == nil {
						firstErr = fmt.Errorf("backing up %s to %s: %w", dst, backup, err)
					}
					continue
				}
			}

			if testSwapHook != nil {
				if err := testSwapHook(staging, dst); err != nil {
					if hadDest {
						_ = os.Rename(backup, dst)
					}
					_ = os.RemoveAll(staging)
					if firstErr == nil {
						firstErr = fmt.Errorf("activating staged resource at %s: %w", dst, err)
					}
					continue
				}
			}

			if err := os.Rename(staging, dst); err != nil {
				if hadDest {
					_ = os.Rename(backup, dst)
				}
				_ = os.RemoveAll(staging)
				if firstErr == nil {
					firstErr = fmt.Errorf("activating staged resource at %s: %w", dst, err)
				}
				continue
			}

			txn.swapped = true
			txns = append(txns, txn)
		}
	} else {
		for _, root := range resourceInstallRoots(agentsDir, kind) {
			if err := ctx.Err(); err != nil {
				_ = rollbackAll(txns)
				return nil, err
			}
			dst, err := containedResourceDestination(root, kind, r.Name)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if err := recoverAbandoned(dst); err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("recovering abandoned paths for %s: %w", dst, err)
				}
				continue
			}

			var hadDest bool
			var replacedManagedMirror bool
			backup := dst + ".sage-backup"
			if fi, err := os.Lstat(dst); err == nil {
				if fi.Mode()&os.ModeSymlink == 0 {
					if kind == KindSkill && fi.IsDir() {
						managed, merr := hasLocalMirroredSkillInstallMarker(dst, src)
						if merr != nil {
							if firstErr == nil {
								firstErr = merr
							}
							continue
						}
						if !managed {
							managedAny, _ := isLocalMirroredSkillInstallManagedBySage(dst)
							if managedAny {
								managed = true
							}
						}
						if managed {
							replacedManagedMirror = true
						}
					}
					if !replacedManagedMirror {
						if firstErr == nil {
							firstErr = existingDestinationError(kind, dst)
						}
						continue
					}
				}
				hadDest = true
			} else if !os.IsNotExist(err) {
				if firstErr == nil {
					firstErr = fmt.Errorf("checking %s: %w", dst, err)
				}
				continue
			}

			if replacedManagedMirror {
				parentDir := filepath.Dir(dst)
				if err := os.MkdirAll(parentDir, dirMode); err != nil {
					if firstErr == nil {
						firstErr = fmt.Errorf("creating parent dir for %s: %w", dst, err)
					}
					continue
				}

				stageLink := filepath.Join(parentDir, fmt.Sprintf(".%s.link-%d", filepath.Base(dst), time.Now().UnixNano()))
				if err := symlinkFn(src, stageLink); err != nil {
					if firstErr == nil {
						firstErr = fmt.Errorf("creating staged symlink %s → %s: %w", stageLink, src, err)
					}
					continue
				}

				if err := os.Rename(dst, backup); err != nil {
					_ = os.Remove(stageLink)
					if firstErr == nil {
						firstErr = fmt.Errorf("backing up %s to %s: %w", dst, backup, err)
					}
					continue
				}

				if err := os.Rename(stageLink, dst); err != nil {
					_ = os.Rename(backup, dst)
					_ = os.Remove(stageLink)
					if firstErr == nil {
						firstErr = fmt.Errorf("activating symlink at %s: %w", dst, err)
					}
					continue
				}

				txns = append(txns, installTxn{
					dest:    dst,
					backup:  backup,
					hadDest: true,
					swapped: true,
				})
			} else {
				if hadDest {
					if err := os.Rename(dst, backup); err != nil {
						if firstErr == nil {
							firstErr = fmt.Errorf("backing up %s to %s: %w", dst, backup, err)
						}
						continue
					}
				}

				if err := linkPath(src, dst, kind); err != nil {
					if hadDest {
						_ = os.Rename(backup, dst)
					}
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				txns = append(txns, installTxn{
					dest:    dst,
					backup:  backup,
					hadDest: hadDest,
					swapped: true,
				})
			}
		}
	}

	if len(txns) == 0 && firstErr != nil {
		if tr := firstCollisionTracker(tracker); tr != nil {
			tr.forget(skillRepair)
		}
		return nil, firstErr
	}

	if skillRepair.Applied && len(txns) > 0 && errOut != nil {
		_, _ = fmt.Fprintf(errOut, "repaired skill manifest name %q -> %q\n", skillRepair.OriginalName, skillRepair.SanitizedName)
	}

	return txns, firstErr
}

// managedDestinations resolves the install destinations for a tracked resource
// and splits the ones that exist into paths Sage manages (a symlink created by
// a local install, or any destination of a repo-sourced resource) and paths it
// must not delete. A real file or directory at a local resource's destination is
// unmanaged: the install path deliberately refuses to overwrite it, so removal
// must leave it alone. Absent destinations are returned in neither slice.
func managedDestinations(agentsDir string, kind ResourceKind, r Resource) (managed, skipped []string, err error) {
	for _, root := range resourceInstallRoots(agentsDir, kind) {
		dest, derr := containedResourceDestination(root, kind, r.Name)
		if derr != nil {
			return nil, nil, derr
		}
		// A memory may be stored either as <name> or as <name>.md, so each
		// variant is classified on its own.
		candidates := []string{dest}
		if kind == KindMemory {
			candidates = append(candidates, dest+".md")
		}
		for _, candidate := range candidates {
			fi, lerr := os.Lstat(candidate)
			if lerr != nil {
				if os.IsNotExist(lerr) {
					continue
				}
				return nil, nil, fmt.Errorf("checking %s: %w", candidate, lerr)
			}
			if r.LocalPath != "" && fi.Mode()&os.ModeSymlink == 0 {
				if kind == KindSkill && fi.IsDir() {
					managedBySage, err := isLocalMirroredSkillInstallManagedBySage(candidate)
					if err == nil && managedBySage {
						managed = append(managed, candidate)
						continue
					}
				}
				skipped = append(skipped, candidate)
				continue
			}
			managed = append(managed, candidate)
		}
	}
	return managed, skipped, nil
}

// copyDir recursively copies src to dst.
func copyDir(src, dst string) error {
	return copyDirContext(context.Background(), src, dst)
}

// copyDirContext recursively copies src to dst while honoring ctx cancellation.
func copyDirContext(ctx context.Context, src, dst string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)

		if d.IsDir() {
			// VCS metadata is clone scaffolding, not resource content: installing
			// it pollutes the destination and makes a preview compare a fresh
			// clone's index against a stale copy forever.
			if d.Name() == ".git" && path != src {
				return fs.SkipDir
			}
			return os.MkdirAll(target, dirMode)
		}

		if d.Type()&os.ModeSymlink != 0 {
			return conflictErrorf("unsupported symlink in remote resource: %s", path)
		}
		if !d.Type().IsRegular() {
			return conflictErrorf("unsupported special file (%s): %s", specialFileType(d.Type()), path)
		}

		return copyFileContext(ctx, path, target)
	})
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// copyFile copies a single file from src to dst.
func copyFile(src, dst string) error {
	return copyFileContext(context.Background(), src, dst)
}

// copyFileContext copies a single file from src to dst, aborting promptly when
// ctx is canceled and removing any partially written destination file.
func copyFileContext(ctx context.Context, src, dst string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if testCopyFileHook != nil {
		if err := testCopyFileHook(src, dst); err != nil {
			return err
		}
	}

	srcInfo, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 {
		return conflictErrorf("unsupported symlink in remote resource: %s", src)
	}
	if !srcInfo.Mode().IsRegular() {
		return conflictErrorf("unsupported special file (%s): %s", specialFileType(srcInfo.Mode()), src)
	}

	mode := srcInfo.Mode().Perm() &^ 0o022
	if mode == 0 {
		mode = fileMode
	}

	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if err := os.MkdirAll(filepath.Dir(dst), dirMode); err != nil {
		return err
	}

	// Non-regular destination guard: remove any existing symlink or
	// non-regular leaf before writing.
	// On Unix systems, openOutputFile uses O_NOFOLLOW to atomically refuse
	// symlinked leaves and prevent TOCTOU races. On Windows, this
	// Lstat-then-remove sequence is the practical approximation under a
	// static on-disk threat model.
	if fi, err := os.Lstat(dst); err == nil && !fi.Mode().IsRegular() {
		if err := os.Remove(dst); err != nil {
			return err
		}
	}

	out, err := openOutputFile(dst, mode)
	if err != nil {
		return err
	}
	cleanupPartial := true
	defer func() {
		if out != nil {
			_ = out.Close()
		}
		if cleanupPartial {
			_ = os.Remove(dst)
		}
	}()

	if _, err := io.Copy(out, contextReader{ctx: ctx, r: in}); err != nil {
		return err
	}

	if err := out.Close(); err != nil {
		out = nil
		return err
	}
	out = nil

	if err := os.Chmod(dst, mode); err != nil {
		return err
	}
	cleanupPartial = false
	return nil
}
