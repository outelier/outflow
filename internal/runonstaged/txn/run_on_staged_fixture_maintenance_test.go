package txn

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestTransactionFixturesDisableAmbientSigningAndMaintenance verifies the
// fixture-local config written by both existing transaction fixture
// constructors without using Git config query modes newer than the supported
// Git 2.43 envelope or deprecated query modes. It reads each local config file
// directly and exercises effective commit-signing behavior with real commits.
//
// The testRepo subtest creates its repository under the hostile ambient config.
// seedRepository copies a seed materialized earlier in TestMain; its subtest
// verifies the copied seed's local config and commit behavior under the same
// hostile ambient config, but does not claim seed materialization itself ran
// under that per-test environment. The test is sequential and its process
// environment mutations are scoped to this test and restored by testing
// cleanup.
func TestTransactionFixturesDisableAmbientSigningAndMaintenance(t *testing.T) {
	ambientDir := txnTempDir(t)
	ambientPath := filepath.Join(ambientDir, "global.gitconfig")
	const missingGPGProgram = "outflow-missing-gpg-program"
	ambientContents := []byte("[commit]\n\tgpgSign = true\n[gpg]\n\tprogram = " + missingGPGProgram + "\n[maintenance]\n\tauto = true\n")
	if err := os.WriteFile(ambientPath, ambientContents, 0o644); err != nil {
		t.Fatal(err)
	}
	emptyPath := filepath.Join(ambientDir, "system.gitconfig")
	if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	unsetGitConfigEnv(t, "GIT_CONFIG_PARAMETERS")
	unsetGitConfigEnv(t, "GIT_CONFIG")
	t.Setenv("GIT_CONFIG_GLOBAL", ambientPath)
	t.Setenv("GIT_CONFIG_SYSTEM", emptyPath)
	t.Setenv("GIT_CONFIG_COUNT", "0")

	userRoot := txnTempDir(t)
	initUser := exec.CommandContext(t.Context(), "git", "init", "--quiet", "--template=", userRoot)
	if out, err := initUser.CombinedOutput(); err != nil {
		t.Fatalf("init user repository: %v\n%s", err, out)
	}
	userConfigPath := filepath.Join(userRoot, ".git", "config")
	userConfigBefore, err := os.ReadFile(userConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	assertNoLocalConfigOverrides(t, parseLocalGitConfig(t, userConfigPath))

	// A plain user repository must still inherit the hostile ambient signing
	// policy, proving the ambient configuration is effective and fixture-local
	// config did not change it.
	userCommit := exec.CommandContext(t.Context(), "git", "-C", userRoot,
		"-c", "user.name=Ambient User", "-c", "user.email=ambient@outflow.invalid",
		"commit", "--allow-empty", "-m", "ambient commit")
	userOutput, userErr := userCommit.CombinedOutput()
	if userErr == nil {
		t.Fatalf("user repository unexpectedly ignored ambient commit signing: %s", userOutput)
	}
	if !strings.Contains(strings.ToLower(string(userOutput)), missingGPGProgram) {
		t.Fatalf("user repository commit failed without invoking ambient gpg program %q: %v\n%s", missingGPGProgram, userErr, userOutput)
	}

	assertFixtureLocalConfig := func(t *testing.T, root string) {
		t.Helper()
		values := parseLocalGitConfig(t, filepath.Join(root, ".git", "config"))
		for _, key := range []string{"maintenance.auto", "commit.gpgsign"} {
			if got, ok := values[key]; !ok || got != "false" {
				t.Fatalf("local %s = %q (present=%t), want %q", key, got, ok, "false")
			}
		}
	}

	t.Run("testRepo", func(t *testing.T) {
		root, repo := testRepo(t)
		assertFixtureLocalConfig(t, root)
		runGit(t, repo, "commit", "--allow-empty", "-m", "fixture signing override")
	})
	t.Run("seedRepository", func(t *testing.T) {
		_, repo := seedRepository(t, seedStagedOriginal)
		assertFixtureLocalConfig(t, repo.Root)
		runGit(t, repo, "commit", "--allow-empty", "-m", "fixture signing override")
	})

	userValuesAfter := parseLocalGitConfig(t, userConfigPath)
	assertNoLocalConfigOverrides(t, userValuesAfter)
	userConfigAfter, err := os.ReadFile(userConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(userConfigAfter, userConfigBefore) {
		t.Fatalf("user repository config changed from %q to %q", userConfigBefore, userConfigAfter)
	}
	ambientAfter, err := os.ReadFile(ambientPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ambientAfter, ambientContents) {
		t.Fatalf("ambient global config changed from %q to %q", ambientContents, ambientAfter)
	}
}

func unsetGitConfigEnv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

func assertNoLocalConfigOverrides(t *testing.T, values map[string]string) {
	t.Helper()
	for _, key := range []string{"maintenance.auto", "commit.gpgsign"} {
		if got, ok := values[key]; ok {
			t.Fatalf("user repository has unexpected local %s = %q", key, got)
		}
	}
}

// parseLocalGitConfig reads the simple section/key/value form emitted by
// git-init and the fixture config writer. It is test-only and avoids Git config
// query syntax outside the repository's Git 2.43 compatibility envelope.
func parseLocalGitConfig(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	values := make(map[string]string)
	section := ""
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		key, value, hasValue := strings.Cut(line, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		if !hasValue {
			value = "true"
		} else {
			value = strings.TrimSpace(value)
		}
		if section != "" {
			key = section + "." + key
		}
		values[key] = value
	}
	return values
}
