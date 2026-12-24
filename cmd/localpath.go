package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func isLocalPath(s string) bool {
	if s == "." || s == ".." || s == "~" ||
		strings.HasPrefix(s, "~/") || strings.HasPrefix(s, `~\`) ||
		strings.HasPrefix(s, "./") || strings.HasPrefix(s, `.\`) ||
		strings.HasPrefix(s, "../") || strings.HasPrefix(s, `..\`) ||
		strings.HasPrefix(s, "/") || strings.HasPrefix(s, `\`) ||
		strings.HasPrefix(s, "$SAGE_CODE_DIR") || strings.HasPrefix(s, "${SAGE_CODE_DIR}") ||
		filepath.VolumeName(s) != "" ||
		filepath.IsAbs(s) {
		return true
	}
	// Smart auto-inference: a bare name that exists on disk is local — no
	// prefix needed. This collapses `sage add ./my-skill` to `sage add my-skill`
	// and handles ad-hoc directories without asking the user for a form.
	if p, err := expandPath(s); err == nil {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	if expanded := os.ExpandEnv(s); expanded != s {
		if p, err := expandPath(expanded); err == nil {
			if _, err := os.Stat(p); err == nil {
				return true
			}
		}
	}
	return false
}

var knownCodeRoots = []string{
	"~/code",
	"$SAGE_CODE_DIR",
	"${SAGE_CODE_DIR}",
}

// configuredCodeRoots returns user-supplied cross-host code roots from
// SAGE_CODE_ROOTS. Entries may be separated by the OS path-list separator or
// commas so the same value works across platforms (e.g.
// SAGE_CODE_ROOTS="/srv/code,D:/Projects/code").
func configuredCodeRoots() []string {
	raw := strings.TrimSpace(os.Getenv("SAGE_CODE_ROOTS"))
	if raw == "" {
		return nil
	}
	var out []string
	for _, chunk := range strings.Split(raw, ",") {
		chunk = strings.TrimSpace(chunk)
		if chunk == "" {
			continue
		}
		// Only split on filepath.ListSeparator when not a Windows drive letter like D:/...
		if filepath.ListSeparator == ':' && len(chunk) >= 2 && chunk[1] == ':' && ((chunk[0] >= 'A' && chunk[0] <= 'Z') || (chunk[0] >= 'a' && chunk[0] <= 'z')) {
			out = append(out, chunk)
			continue
		}
		for _, part := range filepath.SplitList(chunk) {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func codeRootPrefixes() []string {
	var roots []string
	if env := strings.TrimSpace(os.Getenv("SAGE_CODE_DIR")); env != "" {
		roots = append(roots, strings.TrimRight(strings.ReplaceAll(env, `\`, "/"), "/"))
		if abs, err := filepath.Abs(env); err == nil {
			roots = append(roots, strings.TrimRight(strings.ReplaceAll(abs, `\`, "/"), "/"))
		}
	}
	for _, r := range configuredCodeRoots() {
		roots = append(roots, strings.TrimRight(strings.ReplaceAll(r, `\`, "/"), "/"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		roots = append(roots, strings.TrimRight(strings.ReplaceAll(filepath.Join(home, "code"), `\`, "/"), "/"))
	}
	roots = append(roots, knownCodeRoots...)
	return roots
}

func extractCodeSubpath(p string) (string, bool) {
	norm := strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"), "/")
	for _, root := range codeRootPrefixes() {
		if root == "" {
			continue
		}
		if strings.EqualFold(norm, root) {
			return "", true
		}
		if len(norm) > len(root) && strings.EqualFold(norm[:len(root)], root) && norm[len(root)] == '/' {
			return norm[len(root)+1:], true
		}
	}
	return "", false
}

// candidateCodeRoots returns the ordered list of candidate code directories to
// search on the current host.
func candidateCodeRoots() []string {
	var candidates []string
	if env := strings.TrimSpace(os.Getenv("SAGE_CODE_DIR")); env != "" {
		candidates = append(candidates, env)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, "code"))
	}
	candidates = append(candidates, configuredCodeRoots()...)
	return candidates
}

// resolveLocalPath expands environment variables and ~, and resolves portable
// or cross-host code-root paths against existing local candidate code roots.
func resolveLocalPath(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	expandedEnv := os.ExpandEnv(raw)
	expanded, err := expandPath(expandedEnv)
	if err != nil {
		return "", err
	}

	sub, hasCodePrefix := extractCodeSubpath(raw)
	if !hasCodePrefix && expandedEnv != raw {
		sub, hasCodePrefix = extractCodeSubpath(expandedEnv)
	}
	if !hasCodePrefix && expanded != expandedEnv && expanded != raw {
		sub, hasCodePrefix = extractCodeSubpath(expanded)
	}

	_, statErr := os.Stat(expanded)
	if hasCodePrefix || statErr != nil {
		if hasCodePrefix {
			for _, root := range candidateCodeRoots() {
				cand := root
				if sub != "" {
					cand = filepath.Join(root, filepath.FromSlash(sub))
				}
				if _, err := os.Stat(cand); err == nil {
					if abs, aerr := filepath.Abs(cand); aerr == nil {
						return abs, nil
					}
					return cand, nil
				}
			}
		}
	}
	return expanded, nil
}

// resolveLocalPathCached resolves raw via resolveLocalPath, memoizing
// successes in cache for one command pass. Pass nil to bypass memoization.
func resolveLocalPathCached(raw string, cache map[string]string) (string, error) {
	if cache != nil {
		if resolved, ok := cache[raw]; ok {
			return resolved, nil
		}
	}
	resolved, err := resolveLocalPath(raw)
	if err != nil {
		return "", err
	}
	if cache != nil {
		cache[raw] = resolved
	}
	return resolved, nil
}

// portableLocalPath normalizes any path inside a candidate or known code root
// to ~/code/<rel> using forward slashes. Paths outside code roots are returned
// unchanged.
func portableLocalPath(absDir string) string {
	if absDir == "" {
		return ""
	}
	sub, ok := extractCodeSubpath(absDir)
	if !ok {
		return absDir
	}
	if sub == "" {
		return "~/code"
	}
	return "~/code/" + sub
}

// expandPath resolves a leading ~ and returns an absolute path.
func expandPath(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolving home directory: %w", err)
		}
		if p == "~" {
			return home, nil
		}
		rel := strings.ReplaceAll(p[2:], `\`, "/")
		p = filepath.Join(home, filepath.FromSlash(rel))
	}
	return filepath.Abs(p)
}
