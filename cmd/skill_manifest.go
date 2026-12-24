package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

var invalidSkillNameChars = regexp.MustCompile(`[^\p{L}\p{M}\p{N}._ -]+`)
var repeatedSeparators = regexp.MustCompile(`[- ]{2,}`)
var skillManifestNameLine = regexp.MustCompile(`^(\s*(?:"name"|'name'|name)\s*:\s*)(.*)$`)

const (
	utf8BOM                             = "\uFEFF"
	localMirroredSkillInstallMarkerName = ".sage-local-mirrored-skill-install"
	maxSkillManifestBytes               = 2 << 20 // 2 MiB cap for SKILL.md frontmatter parsing
)

type skillManifestRepair struct {
	Applied       bool
	OriginalName  string
	SanitizedName string
}

// SkillManifestCollisionError is returned when two distinct invalid skill manifest
// names sanitize to the same replacement within the same operation.
type SkillManifestCollisionError struct {
	SanitizedName  string
	FirstOriginal  string
	SecondOriginal string
}

func (e *SkillManifestCollisionError) Error() string {
	return fmt.Sprintf("skill manifest repair collision: %q and %q both sanitize to %q", e.FirstOriginal, e.SecondOriginal, e.SanitizedName)
}

type skillManifestCollisionTracker struct {
	repairedNames map[string]string // sanitizedName -> originalName
	counts        map[string]int    // sanitizedName -> active refcount
}

func newSkillManifestCollisionTracker() *skillManifestCollisionTracker {
	return &skillManifestCollisionTracker{
		repairedNames: make(map[string]string),
		counts:        make(map[string]int),
	}
}

func (t *skillManifestCollisionTracker) check(repair skillManifestRepair) error {
	if t == nil || repair.SanitizedName == "" {
		return nil
	}
	if orig, exists := t.repairedNames[repair.SanitizedName]; exists && orig != repair.OriginalName {
		return &SkillManifestCollisionError{
			SanitizedName:  repair.SanitizedName,
			FirstOriginal:  orig,
			SecondOriginal: repair.OriginalName,
		}
	}
	t.repairedNames[repair.SanitizedName] = repair.OriginalName
	if t.counts == nil {
		t.counts = make(map[string]int)
	}
	t.counts[repair.SanitizedName]++
	return nil
}

func (t *skillManifestCollisionTracker) forget(repair skillManifestRepair) {
	if t == nil || repair.SanitizedName == "" {
		return
	}
	if orig, exists := t.repairedNames[repair.SanitizedName]; exists && orig == repair.OriginalName {
		if t.counts != nil {
			t.counts[repair.SanitizedName]--
			if t.counts[repair.SanitizedName] <= 0 {
				delete(t.counts, repair.SanitizedName)
				delete(t.repairedNames, repair.SanitizedName)
			}
		} else {
			delete(t.repairedNames, repair.SanitizedName)
		}
	}
}

func firstCollisionTracker(trackers []*skillManifestCollisionTracker) *skillManifestCollisionTracker {
	for _, t := range trackers {
		if t != nil {
			return t
		}
	}
	return nil
}

func sanitizeSkillManifestName(name string) (string, bool) {
	if !invalidSkillNameChars.MatchString(name) {
		return name, name != ""
	}
	s := invalidSkillNameChars.ReplaceAllString(name, "-")
	s = repeatedSeparators.ReplaceAllString(s, "-")
	s = strings.Trim(s, " -.")
	return s, s != ""
}

func rewriteSkillManifestName(data []byte) ([]byte, skillManifestRepair, error) {
	bom, block, err := splitSkillFrontmatter(data)
	if err != nil {
		return nil, skillManifestRepair{}, err
	}

	original, lineIndex, style, err := parseSkillManifestName(block.yamlText)
	if err != nil {
		return nil, skillManifestRepair{}, err
	}
	sanitized, ok := sanitizeSkillManifestName(original)
	if !ok {
		return nil, skillManifestRepair{}, fmt.Errorf("skill manifest name %q cannot be sanitized", original)
	}
	if sanitized == original {
		return data, skillManifestRepair{
			Applied:       false,
			OriginalName:  original,
			SanitizedName: original,
		}, nil
	}

	lines := strings.Split(block.raw, block.newline)
	if lineIndex <= 0 || lineIndex >= len(lines) {
		return nil, skillManifestRepair{}, fmt.Errorf("skill manifest name line %d is out of range", lineIndex)
	}
	rewrittenLine, err := rewriteSkillManifestNameLine(lines[lineIndex], sanitized, style)
	if err != nil {
		return nil, skillManifestRepair{}, err
	}
	lines[lineIndex] = rewrittenLine
	rewritten := bom + strings.Join(lines, block.newline) + block.body
	return []byte(rewritten), skillManifestRepair{
		Applied:       true,
		OriginalName:  original,
		SanitizedName: sanitized,
	}, nil
}

// skillFrontmatterBlock is a located YAML frontmatter block. raw is the whole
// block including both delimiter lines; yamlText is just the YAML between them;
// body is everything after the closing delimiter.
type skillFrontmatterBlock struct {
	raw      string
	yamlText string
	body     string
	newline  string
}

// splitSkillFrontmatter locates the YAML frontmatter block in SKILL.md data and
// returns it together with any leading byte-order mark. It is the single place
// that recognises the --- delimiters, so name repair and read-only validation
// cannot drift apart. A document without delimiters, or with an unterminated
// block, is an error.
func splitSkillFrontmatter(data []byte) (bom string, block skillFrontmatterBlock, err error) {
	text := string(data)
	if strings.HasPrefix(text, utf8BOM) {
		bom = utf8BOM
		text = strings.TrimPrefix(text, utf8BOM)
	}
	switch {
	case strings.HasPrefix(text, "---\r\n"):
		block.newline = "\r\n"
	case strings.HasPrefix(text, "---\n"):
		block.newline = "\n"
	default:
		return bom, skillFrontmatterBlock{}, fmt.Errorf("SKILL.md is missing YAML frontmatter")
	}

	prefix := "---" + block.newline
	terminator := block.newline + "---"
	search := text[len(prefix):]
	end := -1
	terminatorLen := 0
	for offset := 0; offset < len(search); {
		idx := strings.Index(search[offset:], terminator)
		if idx < 0 {
			break
		}
		idx += offset
		next := idx + len(terminator)
		switch {
		case next == len(search):
			end = len(prefix) + idx
			terminatorLen = len(terminator)
		case strings.HasPrefix(search[next:], block.newline):
			end = len(prefix) + idx
			terminatorLen = len(terminator) + len(block.newline)
		}
		if end >= 0 {
			break
		}
		offset = next
	}
	if end < 0 {
		return bom, skillFrontmatterBlock{}, fmt.Errorf("SKILL.md frontmatter is not terminated")
	}

	block.raw = text[:end+terminatorLen]
	block.yamlText = text[len(prefix):end]
	block.body = text[end+terminatorLen:]
	return bom, block, nil
}

// parseSkillFrontmatter parses the YAML frontmatter of a SKILL.md into a map
// from top-level key to its value node, so a caller can inspect arbitrary keys
// (allowed-tools, for example) without adding a second frontmatter parser. It
// errors when the delimiters are missing or the frontmatter is not a mapping.
func parseSkillFrontmatter(data []byte) (map[string]*yaml.Node, error) {
	_, block, err := splitSkillFrontmatter(data)
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(block.yamlText), &doc); err != nil {
		return nil, fmt.Errorf("SKILL.md frontmatter is invalid YAML: %w", err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("SKILL.md frontmatter is not a mapping")
	}
	root := doc.Content[0]
	m := make(map[string]*yaml.Node, len(root.Content)/2)
	for i := 0; i+1 < len(root.Content); i += 2 {
		m[root.Content[i].Value] = root.Content[i+1]
	}
	return m, nil
}

func parseSkillManifestName(frontmatter string) (string, int, yaml.Style, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(frontmatter), &doc); err != nil {
		return "", 0, 0, fmt.Errorf("skill manifest frontmatter is invalid YAML: %w", err)
	}
	if len(doc.Content) == 0 {
		return "", 0, 0, fmt.Errorf("SKILL.md frontmatter does not define name")
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return "", 0, 0, fmt.Errorf("SKILL.md frontmatter does not define name")
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		keyNode := root.Content[i]
		valueNode := root.Content[i+1]
		if keyNode.Value != "name" {
			continue
		}
		if valueNode.Kind != yaml.ScalarNode {
			return "", 0, 0, fmt.Errorf("skill manifest name must be a scalar")
		}
		if valueNode.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
			return "", 0, 0, fmt.Errorf("skill manifest name must be a single-line scalar")
		}
		if keyNode.Line != valueNode.Line {
			return "", 0, 0, fmt.Errorf("skill manifest name must be a single-line scalar")
		}
		lines := strings.Split(frontmatter, "\n")
		if keyNode.Line <= 0 || keyNode.Line > len(lines) {
			return "", 0, 0, fmt.Errorf("skill manifest name line %d is out of range", keyNode.Line)
		}
		line := strings.TrimRight(lines[keyNode.Line-1], "\r")
		// The raw line must itself parse to the same name: a multi-line plain
		// scalar folds into one value that the line-level rewrite cannot edit.
		var singleDoc yaml.Node
		if err := yaml.Unmarshal([]byte(line), &singleDoc); err != nil {
			return "", 0, 0, fmt.Errorf("skill manifest name must be a single-line scalar")
		}
		var singleVal string
		var found bool
		if len(singleDoc.Content) > 0 && singleDoc.Content[0].Kind == yaml.MappingNode {
			m := singleDoc.Content[0]
			for j := 0; j+1 < len(m.Content); j += 2 {
				if m.Content[j].Value == "name" {
					singleVal = m.Content[j+1].Value
					found = true
					break
				}
			}
		}
		if !found || singleVal != valueNode.Value {
			return "", 0, 0, fmt.Errorf("skill manifest name must be a single-line scalar")
		}
		return valueNode.Value, keyNode.Line, valueNode.Style, nil
	}

	return "", 0, 0, fmt.Errorf("SKILL.md frontmatter does not define name")
}

func rewriteSkillManifestNameLine(line, sanitized string, style yaml.Style) (string, error) {
	matches := skillManifestNameLine.FindStringSubmatch(line)
	if matches == nil {
		return "", fmt.Errorf("skill manifest name line %q is not writable", line)
	}
	prefix := matches[1]
	rest := matches[2]
	suffix, quote, err := splitSkillManifestNameSuffix(rest)
	if err != nil {
		return "", err
	}
	return prefix + formatSkillManifestNameValue(sanitized, style, quote) + suffix, nil
}

func splitSkillManifestNameSuffix(rest string) (string, byte, error) {
	if rest == "" {
		return "", 0, nil
	}
	switch rest[0] {
	case '"':
		for i := 1; i < len(rest); i++ {
			if rest[i] == '"' && !hasOddTrailingBackslashes(rest[:i]) {
				return rest[i+1:], '"', nil
			}
		}
		return "", 0, fmt.Errorf("skill manifest name line has unterminated double-quoted scalar")
	case '\'':
		for i := 1; i < len(rest); i++ {
			if rest[i] != '\'' {
				continue
			}
			if i+1 < len(rest) && rest[i+1] == '\'' {
				i++
				continue
			}
			return rest[i+1:], '\'', nil
		}
		return "", 0, fmt.Errorf("skill manifest name line has unterminated single-quoted scalar")
	default:
		commentIndex := -1
		for i := 1; i < len(rest); i++ {
			if rest[i] == '#' && (rest[i-1] == ' ' || rest[i-1] == '\t') {
				commentIndex = i
				break
			}
		}
		if commentIndex >= 0 {
			trimmed := strings.TrimRight(rest[:commentIndex], " \t")
			return rest[len(trimmed):], 0, nil
		}
		trimmed := strings.TrimRight(rest, " \t")
		return rest[len(trimmed):], 0, nil
	}
}

func hasOddTrailingBackslashes(s string) bool {
	count := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\\'; i-- {
		count++
	}
	return count%2 == 1
}

func formatSkillManifestNameValue(value string, style yaml.Style, quote byte) string {
	switch {
	case quote == '"' || style&yaml.DoubleQuotedStyle != 0:
		return `"` + strings.ReplaceAll(value, `"`, `\"`) + `"`
	case quote == '\'' || style&yaml.SingleQuotedStyle != 0:
		return `'` + strings.ReplaceAll(value, `'`, `''`) + `'`
	default:
		return value
	}
}

func writeLocalMirroredSkillInstallMarker(skillDir, srcPath string) error {
	markerPath := filepath.Join(skillDir, localMirroredSkillInstallMarkerName)
	data := []byte(fmt.Sprintf("managed-by: sage\nkind: skill\ninstall-mode: local-mirror-fallback\nsource: %s\n", srcPath))
	if err := writeFileAtomic(markerPath, data, fileMode); err != nil {
		return fmt.Errorf("writing %s: %w", markerPath, err)
	}
	return nil
}

func hasLocalMirroredSkillInstallMarker(skillDir, srcPath string) (bool, error) {
	markerPath := filepath.Join(skillDir, localMirroredSkillInstallMarkerName)
	data, err := os.ReadFile(markerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("reading %s: %w", markerPath, err)
	}
	want := fmt.Sprintf("managed-by: sage\nkind: skill\ninstall-mode: local-mirror-fallback\nsource: %s\n", srcPath)
	return string(data) == want, nil
}

func isLocalMirroredSkillInstallManagedBySage(skillDir string) (bool, error) {
	markerPath := filepath.Join(skillDir, localMirroredSkillInstallMarkerName)
	data, err := os.ReadFile(markerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("reading %s: %w", markerPath, err)
	}
	return strings.HasPrefix(string(data), "managed-by: sage\nkind: skill\ninstall-mode: local-mirror-fallback\nsource: "), nil
}

func hasSkillManifest(skillDir string) (bool, error) {
	entries, err := os.ReadDir(skillDir)
	if err != nil {
		return false, fmt.Errorf("reading %s: %w", skillDir, err)
	}
	for _, entry := range entries {
		if strings.EqualFold(entry.Name(), "SKILL.md") {
			return true, nil
		}
	}
	return false, nil
}

func readSkillManifest(skillDir string) ([]byte, string, error) {
	// os.ReadDir is the only portable source of the entry's on-disk spelling:
	// a case-folding mount (SMB, vfat, ext4 casefold) answers any case variant
	// of a probe, so probing names would report casing that is not on disk and
	// the callers' relative-path math would then miss the walked entry.
	entries, err := os.ReadDir(skillDir)
	if err != nil {
		return nil, "", fmt.Errorf("reading %s: %w", skillDir, err)
	}
	for _, entry := range entries {
		if strings.EqualFold(entry.Name(), "SKILL.md") {
			manifestPath := filepath.Join(skillDir, entry.Name())
			data, err := readBoundedFile(manifestPath, maxSkillManifestBytes)
			if err != nil {
				return nil, "", fmt.Errorf("reading %s: %w", manifestPath, err)
			}
			return data, manifestPath, nil
		}
	}
	return nil, "", nil
}

func inspectSkillManifestRepair(skillDir string) (skillManifestRepair, bool, error) {
	data, manifestPath, err := readSkillManifest(skillDir)
	if err != nil {
		return skillManifestRepair{}, false, err
	}
	if manifestPath == "" {
		return skillManifestRepair{}, false, nil
	}
	_, repair, err := rewriteSkillManifestName(data)
	if err != nil {
		return skillManifestRepair{}, true, fmt.Errorf("inspecting %s: %w", manifestPath, err)
	}
	return repair, true, nil
}

func repairCopiedSkillManifest(skillDir string, sourceHadManifest bool) (skillManifestRepair, error) {
	if testRepairHook != nil {
		if err := testRepairHook(skillDir); err != nil {
			return skillManifestRepair{}, err
		}
	}
	data, manifestPath, err := readSkillManifest(skillDir)
	if err != nil {
		return skillManifestRepair{}, err
	}
	if manifestPath == "" {
		if !sourceHadManifest {
			return skillManifestRepair{}, nil
		}
		return skillManifestRepair{}, fmt.Errorf("skill manifest missing from staged copy %s", skillDir)
	}
	rewritten, repair, err := rewriteSkillManifestName(data)
	if err != nil {
		return skillManifestRepair{}, fmt.Errorf("repairing %s: %w", manifestPath, err)
	}
	if !repair.Applied {
		return repair, nil
	}
	if err := writeFileAtomic(manifestPath, rewritten, fileMode); err != nil {
		return skillManifestRepair{}, fmt.Errorf("writing %s: %w", manifestPath, err)
	}
	return repair, nil
}
