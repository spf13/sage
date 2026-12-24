package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/go-git/go-git/v6/plumbing/client"
	"github.com/go-git/go-git/v6/plumbing/transport"
	githttp "github.com/go-git/go-git/v6/plumbing/transport/http"
)

var githubTreeRe = regexp.MustCompile(`^https://github\.com/([^/]+/[^/]+)/tree/([^/]+)/(.+)$`)

var urlCredRegex = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/@\s]+)@`)

// schemeEditedCredRegex matches malformed sources whose "//" collapsed to "/",
// which is exactly what filepath.Clean does to every stat/read path it echoes
// back ("https://user:pw@host/x" -> "https:/user:pw@host/x"). The scheme needs
// at least two characters so a Windows drive prefix ("C:/dir/file@v1") and
// ordinary local paths never match.
var schemeEditedCredRegex = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]{1,}):/([^/@\s]+)@`)

// bareCredRegex matches scheme-less userinfo that carries a password
// ("user:pass@host/path"). The colon inside the userinfo is the credential
// signal: scp-style "git@github.com:owner/repo" and ordinary paths such as
// "/home/me/skills@v1" have no colon before the "@" and stay untouched.
var bareCredRegex = regexp.MustCompile(`(^|[\s"'(\[=,:;/])([^/@\s:]+:[^/@\s]+)@`)

var credentialQueryRe = regexp.MustCompile(`(?i)(?:^|[?&;])(access_?token|private_?token|token|api_?key|apikey|auth|authorization|password|passwd|secret|client_secret|signature|sig|credential|credentials)=([^&;\s"']*)`)

// parseGitHubTreeURL parses a GitHub tree URL of the form
// https://github.com/<owner>/<repo>/tree/<branch>/<path>
// and returns (repoURL, ref, skillPath, true) when matched.
func parseGitHubTreeURL(u string) (repoURL, ref, skillPath string, ok bool) {
	m := githubTreeRe.FindStringSubmatch(strings.TrimRight(u, "/"))
	if m == nil {
		return
	}
	repoURL = "https://github.com/" + m[1]
	ref = m[2]
	skillPath = m[3]
	ok = true
	return
}

// parseGitHubShorthand parses a shorthand of the form <owner>/<repo> or
// <owner>/<repo>/<path> (e.g. "sickn33/antigravity-awesome-skills" or
// "mattpocock/skills/tdd") and returns (repoURL, skillPath, true).
// It requires at least two slash-separated segments and no URL scheme.
func parseGitHubShorthand(s string) (repoURL, skillPath string, ok bool) {
	if strings.Contains(s, "://") {
		return
	}
	parts := strings.SplitN(s, "/", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return
	}
	// "https:/user:pw@host/x" is a malformed URL whose "//" collapsed to "/",
	// not an <owner>/<repo> shorthand; expanding it would invent a github repo
	// named after the scheme and strand the userinfo in the path.
	if strings.Contains(parts[0], ":") {
		return
	}
	repoURL = "https://github.com/" + parts[0] + "/" + parts[1]
	if len(parts) == 3 && parts[2] != "" {
		skillPath = parts[2]
	}
	ok = true
	return
}

// parseNpxInstallCommand detects an npx-style install command of the form
// "npx <package> add <owner>/<repo>/<path>" and returns the owner/repo/path
// shorthand so it can be resolved via parseGitHubShorthand.
func parseNpxInstallCommand(s string) (shorthand string, ok bool) {
	fields := strings.Fields(s)
	if len(fields) < 4 || fields[0] != "npx" || fields[len(fields)-2] != "add" {
		return
	}
	shorthand = fields[len(fields)-1]
	ok = true
	return
}

// parseRepoArg is the shared URL resolver used by all add commands.
// It accepts any supported input format (full URL, GitHub tree URL, GitHub shorthand,
// or npx install command) together with the current flag values for ref and path,
// and returns the canonical repo URL, resolved ref, and resolved resource path.
//
// A trailing "@<ref>" version selector is accepted on GitHub shorthand, full git
// URLs, and tree URLs. The resolved ref follows the precedence --ref, then the
// tree-URL ref, then the "@ref" selector. Local paths are resolved verbatim:
// "@" sugar is refused there, and an empty selector ("owner/repo@") is an error.
func parseRepoArg(arg, flagRef, flagPath string) (repo, ref, path string, err error) {
	repo, ref, path = arg, flagRef, flagPath

	if isLocalPath(arg) {
		if strings.Contains(arg, "@") {
			return "", "", "", usageErrorf(`"@" ref sugar is not supported on local paths: %s`, arg)
		}
		return repo, ref, path, nil
	}

	base, sugarRef, hasSugar, err := splitRefSugar(arg)
	if err != nil {
		return "", "", "", err
	}
	withSugar := func(cur string) string {
		if cur == "" && hasSugar {
			return sugarRef
		}
		return cur
	}

	if repoURL, treeRef, treePath, ok := parseGitHubTreeURL(base); ok {
		repo = repoURL
		if ref == "" {
			ref = treeRef
		}
		if path == "" {
			path = treePath
		}
		ref = withSugar(ref)
		return repo, ref, path, nil
	}

	shorthand := base
	if sh, ok := parseNpxInstallCommand(base); ok {
		shorthand = sh
	}
	if repoURL, shortPath, ok := parseGitHubShorthand(shorthand); ok {
		repo = repoURL
		if path == "" {
			path = shortPath
		}
		ref = withSugar(ref)
		return repo, ref, path, nil
	}

	repo = base
	ref = withSugar(ref)
	return repo, ref, path, nil
}

// splitRefSugar separates a trailing "@<ref>" version selector from a remote
// argument. The "@" in URL userinfo ("scheme://user@host") is not a selector and
// is left in place. It returns the base argument, the selector, and whether one
// was present; a selector is required to be non-empty.
func splitRefSugar(arg string) (base, ref string, has bool, err error) {
	at := strings.LastIndex(arg, "@")
	if at < 0 {
		return arg, "", false, nil
	}
	if i := strings.Index(arg, "://"); i >= 0 {
		rest := arg[i+3:]
		if slash := strings.IndexByte(rest, '/'); slash < 0 || at < i+3+slash {
			return arg, "", false, nil
		}
	} else {
		before := arg[:at]
		if !strings.Contains(before, "/") {
			return arg, "", false, nil
		}
		// Malformed credentialed sources ("https:/user:pw@host/x", where the
		// "//" collapsed to "/") keep a colon inside the userinfo. Splitting
		// there would leave "https:/user:pw" behind as a URL fragment that no
		// redactor can recognise; keep the whole argument instead so userinfo
		// redaction still sees the "@". A real ref selector cannot contain ":"
		// (git forbids it), so this never blocks legitimate "@<ref>" sugar.
		if strings.Contains(before[strings.LastIndexByte(before, '/')+1:], ":") {
			return arg, "", false, nil
		}
	}
	ref = arg[at+1:]
	if ref == "" {
		return "", "", false, usageErrorf(`empty ref after "@"`)
	}
	return arg[:at], ref, true, nil
}

// authStatusRe matches an HTTP authentication/authorization status code only
// where the text around it makes it a status: "HTTP 403", "status 403",
// "returned error: 403". A bare "403" anywhere in a message is not enough — a
// temp directory such as ".../TestE2E4216380403" or a file named "403" would
// otherwise turn a plain not-found error into an auth error.
var authStatusRe = regexp.MustCompile(`(?i)(?:\bhttp(?:/\d(?:\.\d)?)?|\bstatus|\breturned error:?|\berror:)\s*(?:code:?\s*)?(?:401|403|407)\b`)

// authReasonRe matches an auth status code written with its reason phrase,
// which is how servers and git usually report it ("403 Forbidden").
var authReasonRe = regexp.MustCompile(`(?i)\b(?:401|403|407)\s+(?:forbidden|unauthorized|proxy authentication required)\b`)

// isAuthError reports whether an error is an authentication/authorization
// failure. Only an auth phrase or an HTTP auth status counts; digits that
// merely appear in a path or filename do not.
func isAuthError(err error) bool {
	if err == nil {
		return false
	}
	// go-git's HTTP transport wraps its status-derived sentinels with %w, so
	// match them by identity: a 403 ("authorization failed") and an
	// unusable credential ("invalid auth method") carry no digits and no
	// phrase the text checks below would catch.
	if errors.Is(err, transport.ErrAuthenticationRequired) ||
		errors.Is(err, transport.ErrAuthorizationFailed) ||
		errors.Is(err, transport.ErrInvalidAuthMethod) {
		return true
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "authentication required") ||
		strings.Contains(lower, "authentication failed") ||
		strings.Contains(lower, "authorization failed") ||
		strings.Contains(lower, "invalid auth method") ||
		strings.Contains(lower, "repository not found") ||
		strings.Contains(lower, "unauthorized") ||
		strings.Contains(lower, "invalid username or password") ||
		strings.Contains(lower, "could not read username") {
		return true
	}
	return authStatusRe.MatchString(msg) || authReasonRe.MatchString(msg)
}

// hasCredentialQueryParam reports whether a raw query string carries a credential.
func hasCredentialQueryParam(rawQuery string) bool {
	for _, m := range credentialQueryRe.FindAllStringSubmatch(rawQuery, -1) {
		if strings.TrimSpace(m[2]) != "" {
			return true
		}
	}
	return false
}

// redactCredentialQuery replaces the value of every credential-carrying query parameter.
func redactCredentialQuery(rawQuery string) string {
	return credentialQueryRe.ReplaceAllStringFunc(rawQuery, func(m string) string {
		i := strings.IndexByte(m, '=')
		return m[:i+1] + "REDACTED"
	})
}

// redactCredURLs strips userinfo from every credentialed URL found in s,
// including malformed forms that lost one slash ("https:/user:pw@host") or the
// scheme entirely ("user:pw@host"), then redacts credential-carrying query
// parameters anywhere in the text.
func redactCredURLs(s string) string {
	s = urlCredRegex.ReplaceAllStringFunc(s, func(m string) string {
		sub := urlCredRegex.FindStringSubmatch(m)
		if len(sub) == 3 {
			scheme := strings.ToLower(sub[1])
			if scheme == "ssh://" || scheme == "git+ssh://" {
				if !strings.Contains(sub[2], ":") {
					return m
				}
				return sub[1]
			}
			return sub[1]
		}
		return m
	})
	s = schemeEditedCredRegex.ReplaceAllString(s, "$1:/")
	s = bareCredRegex.ReplaceAllString(s, "$1")
	return redactCredentialQuery(s)
}

// redactURL removes userinfo (credentials or tokens) from a URL string.
func redactURL(raw string) string {
	if raw == "" {
		return ""
	}
	if u, err := url.Parse(raw); err == nil {
		redacted := false
		if hasCredentialQueryParam(u.RawQuery) {
			u.RawQuery = redactCredentialQuery(u.RawQuery)
			redacted = true
		}
		if u.User != nil {
			if u.Scheme == "ssh" || u.Scheme == "git+ssh" {
				if _, hasPass := u.User.Password(); hasPass {
					u.User = nil
				} else {
					u.User = url.User(u.User.Username())
				}
			} else {
				u.User = nil
			}
			redacted = true
		}
		if redacted {
			// url.Parse only understands well-formed userinfo; run the regex
			// fallback over the rebuilt string so a collapsed "//" (or a
			// scheme-less source) cannot survive alongside a redacted query.
			return redactCredURLs(u.String())
		}
	}
	return redactCredURLs(raw)
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// redactError wraps an error so any credential-bearing URLs in its message are
// redacted while preserving typed ExitError and sentinel error matching.
func redactError(err error) error {
	if err == nil {
		return nil
	}
	redacted := redactCredURLs(redactURL(err.Error()))
	if exitErr, ok := errors.AsType[*ExitError](err); ok {
		clone := *exitErr
		clone.Message = redacted
		clone.Err = &redactedError{msg: redacted, err: exitErr.Err}
		return &clone
	}
	return &redactedError{msg: redacted, err: err}
}

// hasCredentials reports whether a source URL contains user credentials or tokens.
func hasCredentials(raw string) bool {
	if u, err := url.Parse(raw); err == nil {
		if hasCredentialQueryParam(u.RawQuery) {
			return true
		}
	}
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		if u.Scheme == "http" || u.Scheme == "https" {
			if _, hasPass := u.User.Password(); hasPass {
				return true
			}
			return u.User.Username() != "" && u.User.Username() != "git"
		}
		if u.Scheme == "ssh" || u.Scheme == "git+ssh" {
			if _, hasPass := u.User.Password(); hasPass {
				return true
			}
		}
	}
	if strings.Contains(raw, "@") {
		lower := strings.ToLower(raw)
		if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
			rest := raw[strings.Index(raw, "://")+3:]
			if at := strings.Index(rest, "@"); at >= 0 {
				if slash := strings.Index(rest, "/"); slash < 0 || at < slash {
					return true
				}
			}
		}
	}
	return false
}

// resolveGitHubTokenContext returns a GitHub token from, in order:
//  1. the GITHUB_TOKEN environment variable
//  2. the GH_TOKEN environment variable
//  3. the output of `gh auth token`
func resolveGitHubTokenContext(ctx context.Context) string {
	for _, env := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if t := os.Getenv(env); t != "" {
			return t
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	out, err := exec.CommandContext(ctx, "gh", "auth", "token").Output()
	if err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}

func gitAuthForRepoContext(ctx context.Context, repo string) []client.Option {
	if strings.HasPrefix(repo, "https://github.com/") {
		if token := resolveGitHubTokenContext(ctx); token != "" {
			return []client.Option{client.WithHTTPAuth(&githttp.BasicAuth{
				Username: "x-access-token",
				Password: token,
			})}
		}
	}
	return nil
}

func formatCloneError(repo string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	cleanRepo := redactURL(repo)
	cleanErr := redactError(err)
	if strings.HasPrefix(repo, "https://github.com/") && isAuthError(err) {
		return authError(
			fmt.Errorf("cloning %s: authentication required: Repository not found.\n\nTo access private GitHub repositories, authenticate via one of:\n  • gh auth login\n  • export GITHUB_TOKEN=<your-token>\n  • export GH_TOKEN=<your-token>", cleanRepo),
			"gh auth login",
		)
	}
	if isAuthError(err) {
		return authError(fmt.Errorf("cloning %s: %w", cleanRepo, cleanErr), "")
	}
	return fmt.Errorf("cloning %s: %w", cleanRepo, cleanErr)
}
