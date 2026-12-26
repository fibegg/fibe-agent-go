package github

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGithubOrganizationAndAccount(t *testing.T) {
	require.Equal(t, "org", GithubOrganization("Org/repo"))
	require.Equal(t, "org", GithubOrganization("github.com/Org/repo"))
	require.Equal(t, "org", GithubOrganization("https://x:y@github.com/Org/repo.git"))
	require.Equal(t, "org", GithubOrganization("git@github.com:Org/repo.git\n"))
	require.Equal(t, "org", GithubOrganization("ssh://git@github.com/Org/repo"))
	require.Equal(t, "", GithubOrganization("https://gitlab.com/org/repo"))
	require.Equal(t, "", GithubOrganization("ghe.example.com/org/repo"))
	require.Equal(t, "", GithubOrganization(""))

	require.Equal(t, "VibrezUniverse", GithubAccount("VibrezUniverse"))
	require.Equal(t, "", GithubAccount("-bad"))
	require.Equal(t, "", GithubAccount("bad/org"))
	require.Equal(t, "", GithubAccount(""))

	require.Equal(t, "/a:/b", WithGHWrapper("/a:/b", ""))
	require.Equal(t, "/w:/a:/b", WithGHWrapper("/a:/w:/b", "/w"))
}

func TestConfigureGitCredentialHelperInMap(t *testing.T) {
	env := map[string]string{
		"GIT_CONFIG_COUNT":   "1",
		"GIT_CONFIG_KEY_0":   "core.editor",
		"GIT_CONFIG_VALUE_0": "vi",
	}
	require.True(t, ConfigureGitCredentialHelperInMap("/tmp/it's/helper", env))
	// Idempotent on second call.
	require.True(t, ConfigureGitCredentialHelperInMap("/tmp/it's/helper", env))
	require.Equal(t, map[string]string{
		"GIT_CONFIG_COUNT":   "3",
		"GIT_CONFIG_KEY_0":   "core.editor",
		"GIT_CONFIG_VALUE_0": "vi",
		"GIT_CONFIG_KEY_1":   "credential.https://github.com.helper",
		"GIT_CONFIG_VALUE_1": `!'/tmp/it'\''s/helper'`,
		"GIT_CONFIG_KEY_2":   "credential.https://github.com.useHttpPath",
		"GIT_CONFIG_VALUE_2": "true",
	}, env)

	malformed := map[string]string{"GIT_CONFIG_COUNT": "x"}
	require.False(t, ConfigureGitCredentialHelperInMap("/tmp/helper", malformed))
	require.Equal(t, map[string]string{"GIT_CONFIG_COUNT": "x"}, malformed)
}

func TestGitCredentialStoreAndGHWrapperScripts(t *testing.T) {
	root := t.TempDir()
	store, err := NewGitCredentialStore(root)
	require.NoError(t, err)
	defer func() { _ = store.Remove() }()

	dirInfo, err := os.Stat(store.Dir())
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())

	require.NoError(t, store.Write([]InstallationCredential{
		{Account: "First-Org", Token: "ghs_seven"},
		{Account: "Second-Org", Token: "ghs_nine"},
		{Account: "bad", Token: "invalid token with space"},
	}))

	tokInfo, err := os.Stat(store.TokensPath())
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), tokInfo.Mode().Perm())

	// Execute real git-credential-github helper directly.
	askHelper := func(action, stdin string) string {
		cmd := exec.Command(store.Helper(), action)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		require.NoError(t, err)
		return string(out)
	}
	require.Equal(t, "username=x-access-token\npassword=ghs_nine\n",
		askHelper("get", "protocol=https\nhost=github.com\npath=SECOND-ORG/repo.git\n\n"))
	require.Equal(t, "username=x-access-token\npassword=ghs_seven\n",
		askHelper("get", "protocol=https\nhost=github.com\npath=unknown-org/repo.git\n\n"))
	require.Equal(t, "", askHelper("get", "protocol=https\nhost=gitlab.com\npath=a/b\n\n"))
	require.Equal(t, "", askHelper("get", "protocol=http\nhost=github.com\npath=a/b\n\n"))
	require.Equal(t, "", askHelper("store", "protocol=https\nhost=github.com\npath=a/b\n\n"))

	// Test real gh wrapper script with a fake `gh` binary.
	fakeBin := filepath.Join(root, "fakebin")
	require.NoError(t, os.MkdirAll(fakeBin, 0o755))
	fakeGh := filepath.Join(fakeBin, "gh")
	require.NoError(t, os.WriteFile(fakeGh, []byte("#!/bin/sh\nprintf '%s\\n%s\\n' \"$GH_TOKEN\" \"$*\"\nexit 7\n"), 0o755))

	wrapperDir, err := store.InstallGHWrapper(fakeBin + ":" + os.Getenv("PATH"))
	require.NoError(t, err)
	require.NotEmpty(t, wrapperDir)

	runGh := func(cwd string, extraEnv []string, args ...string) (string, string, int) {
		cmd := exec.Command(filepath.Join(wrapperDir, "gh"), args...)
		cmd.Dir = cwd
		env := []string{"PATH=" + os.Getenv("PATH")}
		env = append(env, extraEnv...)
		cmd.Env = env
		out, err := cmd.Output()
		exitCode := 0
		if err != nil {
			var ee *exec.ExitError
			require.ErrorAs(t, err, &ee)
			exitCode = ee.ExitCode()
		}
		lines := strings.Split(string(out), "\n")
		tok := ""
		argv := ""
		if len(lines) > 0 {
			tok = lines[0]
		}
		if len(lines) > 1 {
			argv = lines[1]
		}
		return tok, argv, exitCode
	}

	tok, argv, code := runGh(root, nil, "pr", "list", "-R", "second-org/x")
	require.Equal(t, "ghs_nine", tok)
	require.Equal(t, "pr list -R second-org/x", argv)
	require.Equal(t, 7, code)

	tok, _, _ = runGh(root, nil, "pr", "--repo=github.com/second-org/x")
	require.Equal(t, "ghs_nine", tok)
	tok, _, _ = runGh(root, nil, "pr", "-R", "ghe.example.com/second-org/x")
	require.Equal(t, "ghs_seven", tok)
	tok, _, _ = runGh(root, nil, "api", "repos/Second-Org/x/pulls")
	require.Equal(t, "ghs_nine", tok)
	tok, _, _ = runGh(root, nil, "api", "orgs/second-org/repos")
	require.Equal(t, "ghs_nine", tok)
	tok, _, _ = runGh(root, nil, "repo", "view", "second-org/x")
	require.Equal(t, "ghs_nine", tok)
	tok, _, _ = runGh(root, nil, "pr", "view", "https://github.com/second-org/x/pull/1")
	require.Equal(t, "ghs_nine", tok)
	tok, _, _ = runGh(root, []string{"GH_REPO=second-org/x"}, "pr")
	require.Equal(t, "ghs_nine", tok)
	tok, _, _ = runGh(root, nil, "api", "--", "-R", "second-org/x")
	require.Equal(t, "ghs_seven", tok)

	// Git origin remote fallback.
	if _, err := exec.LookPath("git"); err == nil {
		repoDir := filepath.Join(root, "repo-ssh")
		require.NoError(t, os.MkdirAll(repoDir, 0o755))
		require.NoError(t, exec.Command("git", "-C", repoDir, "init", "-q").Run())
		require.NoError(t, exec.Command("git", "-C", repoDir, "remote", "add", "origin", "git@github.com:second-org/r.git").Run())
		tok, _, _ = runGh(repoDir, nil, "pr")
		require.Equal(t, "ghs_nine", tok)
	}

	// Empty tokens file leaves GH_TOKEN untouched.
	require.NoError(t, store.Write(nil))
	tok, _, code = runGh(root, nil, "pr")
	require.Equal(t, "", tok)
	require.Equal(t, 7, code)
}

func TestConcurrentCredentialSnapshotsRemainWholeAndPrivate(t *testing.T) {
	store, err := NewGitCredentialStore(t.TempDir())
	require.NoError(t, err)
	defer store.Remove()
	first := []InstallationCredential{{Account: "one", Token: "ghs_first"}, {Account: "two", Token: "ghs_second"}}
	second := []InstallationCredential{{Account: "three", Token: "ghs_third"}}
	ready := make(chan struct{})
	done := make(chan error, 24)
	for i := range cap(done) {
		go func() {
			<-ready
			if i%2 == 0 {
				done <- store.Write(first)
			} else {
				done <- store.Write(second)
			}
		}()
	}
	close(ready)
	for range cap(done) {
		require.NoError(t, <-done)
	}
	info, err := os.Stat(store.tokens)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	contents, err := os.ReadFile(store.tokens)
	require.NoError(t, err)
	require.Contains(t, []string{"one ghs_first\ntwo ghs_second\n", "three ghs_third\n"}, string(contents))
	leftovers, err := filepath.Glob(filepath.Join(store.dir, "*.next"))
	require.NoError(t, err)
	require.Empty(t, leftovers)
}
