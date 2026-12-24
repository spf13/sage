package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	securejoin "github.com/cyphar/filepath-securejoin"
	"github.com/spf13/pathologize"
)

// validationError represents an error where a resource name does not meet
// portable naming standards.
type validationError struct {
	Err error
}

func (e *validationError) Error() string { return e.Err.Error() }
func (e *validationError) Unwrap() error { return e.Err }

func validationErrorf(format string, a ...any) error {
	return &validationError{Err: fmt.Errorf(format, a...)}
}

// validateResourceName verifies that name is safe to use across all modern
// operating and file systems. It rejects:
//   - empty names
//   - "." and ".."
//   - path separators ('/' and '\')
//   - absolute paths
//   - Windows drive, UNC, or volume prefixes
//   - control characters
//   - leading or trailing whitespace
//   - non-portable reserved device names (e.g. CON, NUL, AUX, COM1)
//
// It requires name to equal its portable sanitized form (pathologize.Clean(name));
// invalid names are rejected, never silently renamed.
func validateResourceName(name string) (string, error) {
	if name == "" {
		return "", &validationError{Err: errors.New("resource name cannot be empty")}
	}

	if name == "." || name == ".." {
		return "", validationErrorf("invalid resource name %q: reserved relative path", name)
	}

	if strings.ContainsAny(name, `/\`) {
		return "", validationErrorf("invalid resource name %q: contains path separators", name)
	}

	if strings.Contains(name, ":") {
		return "", validationErrorf("invalid resource name %q: drive letter, UNC, or volume prefix not allowed", name)
	}

	for _, r := range name {
		if unicode.IsControl(r) || r <= 0x1f || r == 0x7f {
			return "", validationErrorf("invalid resource name %q: contains control character", name)
		}
	}

	if strings.TrimSpace(name) != name {
		return "", validationErrorf("invalid resource name %q: leading or trailing whitespace not allowed", name)
	}

	if !isTriviallyCleanPortableName(name) {
		cleaned := pathologize.Clean(name)
		if name != cleaned {
			return "", validationErrorf("invalid resource name %q: not in portable clean form (would sanitize to %q)", name, cleaned)
		}
	}

	// These suffixes identify this package's in-flight transaction paths; a
	// resource using one would be renamed or deleted by recovery.
	for _, suffix := range []string{".sage-backup", ".sage-stage"} {
		if strings.HasSuffix(strings.ToLower(name), suffix) {
			return "", validationErrorf("invalid resource name %q: %q is reserved for in-flight updates", name, suffix)
		}
	}

	return name, nil
}

// isTriviallyCleanPortableName reports whether name is guaranteed to pass
// pathologize.Clean unchanged, keeping the common case off the sanitizer:
// removing it makes BenchmarkValidateBatch400Skills and
// BenchmarkPartitionBatch400Skills 2-3x slower. The guarantee is 5..255 bytes
// of ASCII [A-Za-z0-9_-] only, against the pathologize release pinned in go.mod:
//   - 5..255 bytes sits inside Clean's 255-byte window, so truncation — the one
//     step that can expose trailing whitespace or dots — never runs.
//   - The character set excludes every byte Clean strips (controls and
//     \/:*?"<>|), every whitespace rune, and '.', so trimName and
//     defuseReservedBase (which splits at the first '.') are no-ops.
//   - No reserved device name is 5+ bytes of ASCII [A-Za-z0-9_-]: the
//     ASCII-only entries (CON, PRN, AUX, NUL, COM0-9, LPT0-9) are 3-4 bytes,
//     and every other entry carries '$' or a non-ASCII superscript.
//
// A pathologize upgrade can invalidate any of these:
// TestIsTriviallyCleanPortableNameParity and FuzzIsTriviallyCleanPortableName
// fail loudly when it does.
func isTriviallyCleanPortableName(name string) bool {
	if len(name) < 5 || len(name) > 255 {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

// canonicalResourceName returns the lowercased portable clean form of name.
// Used to detect when two names sanitize or case-fold to the same portable name.
func canonicalResourceName(name string) string {
	if isTriviallyCleanPortableName(name) {
		return strings.ToLower(name)
	}
	return strings.ToLower(pathologize.Clean(name))
}

// containedResourceDestination resolves and validates the destination path for
// a resource under root/<subDir(kind)>/<name>. It ensures:
//  1. name is a valid portable resource name
//  2. the destination is constructed from trusted root + kind + sanitized name
//  3. the destination stays strictly below the expected kind root (lexically and via securejoin)
//  4. no ancestor inside root is an unexpected symlink or reparse point
func containedResourceDestination(root string, kind ResourceKind, name string) (string, error) {
	validName, err := validateResourceName(name)
	if err != nil {
		return "", err
	}

	if root == "" {
		return "", errors.New("managed root cannot be empty")
	}

	cleanRoot := filepath.Clean(root)
	sub := subDir(kind)
	expectedKindRoot := filepath.Join(cleanRoot, sub)

	// validName is already verified equal to pathologize.Clean(name) with no
	// separators, and expectedKindRoot is a trusted root plus one kind directory,
	// so filepath.Join matches pathologize.Join without re-running pathologize.Clean.
	dest := filepath.Join(expectedKindRoot, validName)

	// Verify lexical containment under expectedKindRoot
	rel, err := filepath.Rel(expectedKindRoot, dest)
	if err != nil || rel == "." || escapesRel(rel) {
		return "", fmt.Errorf("destination %q escapes expected resource root %q", dest, expectedKindRoot)
	}

	// Verify via securejoin that the path cannot escape expectedKindRoot.
	// SecureJoin rejects roots containing "..", so resolve the kind root to an
	// absolute path first (a relative --agents-dir such as ../shared/.agents is
	// otherwise a hard failure).
	secRoot := expectedKindRoot
	if !filepath.IsAbs(expectedKindRoot) {
		if abs, absErr := filepath.Abs(expectedKindRoot); absErr == nil {
			secRoot = abs
		}
	}
	secDest, err := securejoin.SecureJoin(secRoot, validName)
	if err != nil {
		return "", fmt.Errorf("secure destination resolution failed for %q: %w", validName, err)
	}
	secRel, err := filepath.Rel(secRoot, secDest)
	if err != nil || secRel == "." || escapesRel(secRel) {
		return "", fmt.Errorf("secure destination %q escapes expected resource root %q", secDest, expectedKindRoot)
	}

	// Check that no ancestor inside cleanRoot is a symlink or reparse point.
	if err := checkNoSymlinkAncestors(cleanRoot, dest); err != nil {
		return "", err
	}

	return dest, nil
}

// checkNoSymlinkAncestors verifies that no ancestor directory strictly between
// cleanRoot and dest (i.e. components inside cleanRoot, up to the parent of dest)
// is an unexpected symbolic link or reparse point.
func checkNoSymlinkAncestors(cleanRoot, dest string) error {
	rel, err := filepath.Rel(cleanRoot, dest)
	if err != nil || rel == "." || escapesRel(rel) {
		return fmt.Errorf("path %q is not within root %q", dest, cleanRoot)
	}

	parts := strings.Split(rel, string(filepath.Separator))
	curr := cleanRoot
	for i := 0; i < len(parts)-1; i++ {
		curr = filepath.Join(curr, parts[i])
		fi, err := os.Lstat(curr)
		if err != nil {
			if os.IsNotExist(err) {
				break
			}
			return fmt.Errorf("checking ancestor directory %q: %w", curr, err)
		}
		// Reject anything that is not a real directory. A symbolic link does not
		// report IsDir under Lstat, and on Windows a directory junction (a
		// reparse point) reports os.ModeIrregular with IsDir false rather than
		// os.ModeSymlink, so both must be caught to contain the destination.
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return fmt.Errorf("ancestor directory %q inside managed root is a symbolic link or reparse point", curr)
		}
	}
	return nil
}

// escapesRel reports whether a relative path returned by filepath.Rel
// traverses outside its base directory.
func escapesRel(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
