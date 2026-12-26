package github

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// GHWrapperDirEnv names the environment variable that tells PATH builders where the `gh` wrapper lives.
const GHWrapperDirEnv = "FIBE_GH_WRAPPER_DIR"

const githubCredentialKey = "credential.https://github.com"

var (
	githubAccountRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	githubTokenRe   = regexp.MustCompile(`^[\x21-\x7e]+$`)
	githubOrgRe     = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
	sshRemoteRe     = regexp.MustCompile(`^[^/@]*@[^/:]*:`)
	digitsOnlyRe    = regexp.MustCompile(`^\d+$`)
)

// InstallationCredential represents one GitHub installation token and its optional organization account.
type InstallationCredential struct {
	Account string
	Token   string
}

// GitCredentialHelperScript is the POSIX /bin/sh Git credential helper for https://github.com.
// It reads the sibling `tokens` file on every `get` invocation and selects the token matching
// the repository path's organization (falling back to the first held token).
const GitCredentialHelperScript = `#!/bin/sh
[ "$1" = get ] || exit 0
tokens="$(dirname "$0")/tokens"
protocol= host= path=
while IFS= read -r line; do
  [ -n "$line" ] || break
  case $line in
    protocol=*) protocol=${line#protocol=} ;;
    host=*) host=${line#host=} ;;
    path=*) path=${line#path=} ;;
  esac
done
[ "$protocol" = https ] && [ "$host" = github.com ] && [ -r "$tokens" ] || exit 0
org=$(printf '%s' "${path%%/*}" | tr '[:upper:]' '[:lower:]')
token= fallback=
while read -r account value; do
  [ -n "$value" ] || continue
  [ -n "$fallback" ] || fallback=$value
  if [ -n "$org" ] && [ "$account" = "$org" ]; then
    token=$value
    break
  fi
done < "$tokens"
token=${token:-$fallback}
[ -n "$token" ] || exit 0
printf 'username=x-access-token\npassword=%s\n' "$token"
`

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// GHWrapperScript builds the POSIX /bin/sh wrapper for `gh` that selects the
// organization-scoped GH_TOKEN from tokensFile and execs realGh.
func GHWrapperScript(realGh, tokensFile string) string {
	return fmt.Sprintf(`#!/bin/sh
real=%s
tokens=%s
# org_of SPEC: the lower-cased GitHub organization of a repository spec or remote URL.
org_of() {
  s=$1
  case $s in
    *://*) s=${s#*://}; s=${s#*@}; host=${s%%%%/*}; s=${s#*/} ;;
    *@*:*) s=${s#*@}; host=${s%%%%:*}; s=${s#*:} ;;
    github.com:*) host=github.com; s=${s#*:} ;;
    */*/*) host=${s%%%%/*}; s=${s#*/} ;;
    *) host=github.com ;;
  esac
  host=${host%%%%:*}
  [ "$host" = github.com ] || return 1
  s=${s#/}
  o=${s%%%%/*}
  case $o in '' | *[!A-Za-z0-9-]*) return 1 ;; esac
  printf '%%s' "$o" | tr '[:upper:]' '[:lower:]'
}
# spec_from_args ARGS: the repository a command names itself; nothing after `+"`--`"+`.
spec_from_args() {
  cmd=${1-}
  n=0
  for arg in "$@"; do
    n=$((n + 1))
    [ "$n" -gt 1 ] || continue
    case $arg in
      --) return 1 ;;
      https://github.com/*/* | http://github.com/*/* | github.com/*/*) printf '%%s' "$arg"; return 0 ;;
    esac
    if [ "$cmd" = api ]; then
      case $arg in
        /repos/*/* | repos/*/* | /orgs/?* | orgs/?* | /users/?* | users/?*)
          a=${arg#/}; a=${a#*/}; printf 'github.com/%%s/x' "${a%%%%/*}"; return 0 ;;
      esac
    elif [ "$cmd" = repo ] && [ "$n" -gt 2 ]; then
      case $arg in
        -*) ;;
        ?*/?*) printf '%%s' "$arg"; return 0 ;;
      esac
    fi
  done
  return 1
}
if [ -r "$tokens" ]; then
  spec=
  want=
  for arg in "$@"; do
    if [ -n "$want" ]; then spec=$arg; break; fi
    case $arg in
      --) break ;;
      -R | --repo) want=1 ;;
      --repo=*) spec=${arg#--repo=}; break ;;
      -R?*) spec=${arg#-R}; spec=${spec#=}; break ;;
    esac
  done
  [ -n "$spec" ] || spec=$(spec_from_args "$@")
  [ -n "$spec" ] || spec=${GH_REPO-}
  org=
  if [ -n "$spec" ]; then
    org=$(org_of "$spec") || org=
  else
    remote=$(git remote get-url origin 2>/dev/null) && org=$(org_of "$remote") || org=
  fi
  token= fallback=
  while read -r account value; do
    [ -n "$value" ] || continue
    [ -n "$fallback" ] || fallback=$value
    if [ -n "$org" ] && [ "$account" = "$org" ]; then
      token=$value
      break
    fi
  done < "$tokens"
  token=${token:-$fallback}
  if [ -n "$token" ]; then
    GH_TOKEN=$token
    export GH_TOKEN
  fi
fi
exec "$real" "$@"
`, shellQuote(realGh), shellQuote(tokensFile))
}

// FindExecutable locates the first executable regular file named name in pathEnv,
// ignoring relative entries and skipDir. Returns "" if not found.
func FindExecutable(name, pathEnv, skipDir string) string {
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" || !strings.HasPrefix(dir, "/") || dir == skipDir {
			continue
		}
		candidate := filepath.Join(dir, name)
		info, err := os.Stat(candidate)
		if err != nil {
			continue
		}
		if info.Mode().IsRegular() && (info.Mode()&0o111) != 0 {
			return candidate
		}
	}
	return ""
}

// WithGHWrapper prepends wrapperDir once to the front of pathEnv (deduplicating any existing occurrence).
func WithGHWrapper(pathEnv, wrapperDir string) string {
	if wrapperDir == "" {
		return pathEnv
	}
	parts := []string{wrapperDir}
	for _, entry := range filepath.SplitList(pathEnv) {
		if entry != "" && entry != wrapperDir {
			parts = append(parts, entry)
		}
	}
	return strings.Join(parts, string(os.PathListSeparator))
}

// WithGHWrapperFromEnv prepends FIBE_GH_WRAPPER_DIR from the process environment (if set) to pathEnv.
func WithGHWrapperFromEnv(pathEnv string) string {
	return WithGHWrapper(pathEnv, os.Getenv(GHWrapperDirEnv))
}

// GithubOrganization extracts the lower-cased GitHub organization from owner/name,
// github.com/owner/name, or an https/ssh github.com remote URL; returns "" for other hosts.
func GithubOrganization(spec string) string {
	s := strings.TrimSpace(spec)
	if s == "" {
		return ""
	}
	host := "github.com"
	switch {
	case strings.Contains(s, "://"):
		idx := strings.Index(s, "://")
		s = s[idx+3:]
		if at := strings.IndexByte(s, '@'); at >= 0 {
			s = s[at+1:]
		}
		if slash := strings.IndexByte(s, '/'); slash >= 0 {
			host = s[:slash]
			s = s[slash+1:]
		} else {
			host = s
			s = ""
		}
	case sshRemoteRe.MatchString(s) || strings.HasPrefix(s, "github.com:"):
		if at := strings.IndexByte(s, '@'); at >= 0 {
			s = s[at+1:]
		}
		if colon := strings.IndexByte(s, ':'); colon >= 0 {
			host = s[:colon]
			s = s[colon+1:]
		}
	case len(strings.Split(s, "/")) >= 3:
		slash := strings.IndexByte(s, '/')
		host = s[:slash]
		s = s[slash+1:]
	}

	if colon := strings.IndexByte(host, ':'); colon >= 0 {
		host = host[:colon]
	}
	if strings.ToLower(host) != "github.com" {
		return ""
	}
	s = strings.TrimLeft(s, "/")
	org := s
	if slash := strings.IndexByte(s, '/'); slash >= 0 {
		org = s[:slash]
	}
	if !githubOrgRe.MatchString(org) {
		return ""
	}
	return strings.ToLower(org)
}

// GithubAccount returns value if it is a valid GitHub login, or "" otherwise.
func GithubAccount(value string) string {
	if githubAccountRe.MatchString(value) {
		return value
	}
	return ""
}

// GitCredentialStore owns a private 0700 directory containing the Git credential helper,
// the 0600 tokens file, and optionally the `gh` CLI wrapper.
type GitCredentialStore struct {
	dir    string
	helper string
	tokens string
}

// NewGitCredentialStore creates a private 0700 directory under root (defaults to os.TempDir())
// populated with an empty 0600 tokens file and executable 0700 git-credential-github helper.
func NewGitCredentialStore(root string) (*GitCredentialStore, error) {
	if root == "" {
		root = os.TempDir()
	}
	dir, err := os.MkdirTemp(root, "fibe-github-")
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	store := &GitCredentialStore{
		dir:    dir,
		helper: filepath.Join(dir, "git-credential-github"),
		tokens: filepath.Join(dir, "tokens"),
	}
	if err := store.Write(nil); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	if err := os.WriteFile(store.helper, []byte(GitCredentialHelperScript), 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	if err := os.Chmod(store.helper, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return store, nil
}

// Dir returns the private directory path.
func (s *GitCredentialStore) Dir() string { return s.dir }

// Helper returns the path to the executable git-credential-github script.
func (s *GitCredentialStore) Helper() string { return s.helper }

// TokensPath returns the path to the 0600 tokens file.
func (s *GitCredentialStore) TokensPath() string { return s.tokens }

// InstallGHWrapper writes the `gh` wrapper script to <dir>/bin/gh if a real `gh` binary exists on pathEnv,
// returning the wrapper bin directory or "" if no real `gh` was found.
func (s *GitCredentialStore) InstallGHWrapper(pathEnv string) (string, error) {
	binDir := filepath.Join(s.dir, "bin")
	realGh := FindExecutable("gh", pathEnv, binDir)
	if realGh == "" {
		return "", nil
	}
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(binDir, 0o700); err != nil {
		return "", err
	}
	wrapperPath := filepath.Join(binDir, "gh")
	if err := os.WriteFile(wrapperPath, []byte(GHWrapperScript(realGh, s.tokens)), 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(wrapperPath, 0o700); err != nil {
		return "", err
	}
	return binDir, nil
}

// Write atomically replaces the 0600 tokens file with the valid installation tokens in order.
func (s *GitCredentialStore) Write(credentials []InstallationCredential) error {
	var b strings.Builder
	for _, cred := range credentials {
		if !githubTokenRe.MatchString(cred.Token) {
			continue
		}
		account := strings.ToLower(cred.Account)
		if account == "" {
			account = "-"
		}
		b.WriteString(account)
		b.WriteByte(' ')
		b.WriteString(cred.Token)
		b.WriteByte('\n')
	}
	next, err := os.CreateTemp(s.dir, "tokens.*.next")
	if err != nil {
		return err
	}
	defer os.Remove(next.Name())
	if _, err := next.WriteString(b.String()); err != nil {
		_ = next.Close()
		return err
	}
	if err := next.Close(); err != nil {
		return err
	}
	return os.Rename(next.Name(), s.tokens)
}

// Remove deletes the private credential store directory recursively.
func (s *GitCredentialStore) Remove() error {
	if s.dir == "" {
		return nil
	}
	return os.RemoveAll(s.dir)
}

// ConfigureGitCredentialHelper appends credential.https://github.com.helper and useHttpPath
// entries to the process environment's GIT_CONFIG_* variables idempotently.
// Returns false without modifying the environment if GIT_CONFIG_COUNT is malformed.
func ConfigureGitCredentialHelper(helper string) bool {
	return configureGitCredentialHelperWithAccessors(helper, os.Getenv, func(k, v string) {
		_ = os.Setenv(k, v)
	})
}

// ConfigureGitCredentialHelperInMap appends Git credential helper entries to env map idempotently.
// Returns false without modifying env if GIT_CONFIG_COUNT is malformed.
func ConfigureGitCredentialHelperInMap(helper string, env map[string]string) bool {
	return configureGitCredentialHelperWithAccessors(
		helper,
		func(k string) string { return env[k] },
		func(k, v string) { env[k] = v },
	)
}

func configureGitCredentialHelperWithAccessors(
	helper string,
	getenv func(string) string,
	setenv func(string, string),
) bool {
	current := strings.TrimSpace(getenv("GIT_CONFIG_COUNT"))
	if current == "" {
		current = "0"
	}
	if !digitsOnlyRe.MatchString(current) {
		return false
	}
	count, err := strconv.Atoi(current)
	if err != nil {
		return false
	}
	command := "!" + shellQuote(helper)
	for i := 0; i < count; i++ {
		if getenv(fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)) == command {
			return true
		}
	}
	entries := [][2]string{
		{githubCredentialKey + ".helper", command},
		{githubCredentialKey + ".useHttpPath", "true"},
	}
	for offset, entry := range entries {
		setenv(fmt.Sprintf("GIT_CONFIG_KEY_%d", count+offset), entry[0])
		setenv(fmt.Sprintf("GIT_CONFIG_VALUE_%d", count+offset), entry[1])
	}
	setenv("GIT_CONFIG_COUNT", strconv.Itoa(count+len(entries)))
	return true
}
