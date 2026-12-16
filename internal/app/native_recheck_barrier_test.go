package app

// The native post-commit cleanup recheck is only reachable after the initial
// registry inspection has released its lease. This portable test-only Git shim
// pauses the second `rev-parse --git-common-dir` call (the recheck's registry
// open) so the test can acquire the registry lease deterministically before the
// recheck tries to acquire it. Unmatched commands delegate to the real Git with
// a cleaned environment. No production seam is added.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	appFakeGitFixtureEnv      = "OUTFLOW_APP_FAKE_GIT"
	appFakeGitRealEnv         = "OUTFLOW_APP_FAKE_GIT_REAL"
	appFakeGitOriginalPathEnv = "OUTFLOW_APP_FAKE_GIT_ORIGINAL_PATH"
	appFakeGitCounterEnv      = "OUTFLOW_APP_FAKE_GIT_COUNTER"
	appFakeGitTriggerEnv      = "OUTFLOW_APP_FAKE_GIT_TRIGGER"
	appFakeGitContinueEnv     = "OUTFLOW_APP_FAKE_GIT_CONTINUE"
	appFakeGitMatchEnv        = "OUTFLOW_APP_FAKE_GIT_MATCH"
	appFakeGitAtEnv           = "OUTFLOW_APP_FAKE_GIT_AT"
)

var appFakeGitCommonDirTokens = []string{"rev-parse", "--path-format=absolute", "--git-common-dir"}

func appGitShimInvocation() bool {
	name := filepath.Base(os.Args[0])
	return name == "git" || name == "git.exe"
}

func installAppFakeGit(t *testing.T, trigger, continuePath string) {
	t.Helper()
	installAppFakeGitMatcher(t, appFakeGitCommonDirTokens, 2, trigger, continuePath)
}

func installAppFakeGitMatcher(t *testing.T, tokens []string, at int, trigger, continuePath string) {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	realGit, err := filepath.Abs(gitPath)
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	name := "git"
	if runtime.GOOS == "windows" {
		name = "git.exe"
	}
	if err := copyAppFile(executable, filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
	originalPath := os.Getenv("PATH")
	t.Setenv(appFakeGitOriginalPathEnv, originalPath)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+originalPath)
	t.Setenv(appFakeGitFixtureEnv, "1")
	t.Setenv(appFakeGitRealEnv, realGit)
	t.Setenv(appFakeGitCounterEnv, filepath.Join(t.TempDir(), "count"))
	t.Setenv(appFakeGitTriggerEnv, trigger)
	t.Setenv(appFakeGitContinueEnv, continuePath)
	encoded, err := json.Marshal(tokens)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(appFakeGitMatchEnv, string(encoded))
	t.Setenv(appFakeGitAtEnv, strconv.Itoa(at))
}

func copyAppFile(source, dest string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func runAppFakeGit(args []string) int {
	tokens := appFakeGitCommonDirTokens
	at := 2
	if raw := os.Getenv(appFakeGitMatchEnv); raw != "" {
		if err := json.Unmarshal([]byte(raw), &tokens); err != nil {
			fmt.Fprintf(os.Stderr, "fake git matcher: %v\n", err)
			return 1
		}
		if raw := os.Getenv(appFakeGitAtEnv); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil {
				fmt.Fprintf(os.Stderr, "fake git barrier count: %v\n", err)
				return 1
			}
			at = parsed
		}
	}
	if appGitTokensMatch(args, tokens) {
		counter := os.Getenv(appFakeGitCounterEnv)
		count := 0
		if data, err := os.ReadFile(counter); err == nil {
			count, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
		count++
		if err := os.WriteFile(counter, []byte(strconv.Itoa(count)), 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "fake git counter: %v\n", err)
			return 1
		}
		if count == at {
			if err := os.WriteFile(os.Getenv(appFakeGitTriggerEnv), []byte("triggered\n"), 0o600); err != nil {
				fmt.Fprintf(os.Stderr, "fake git trigger: %v\n", err)
				return 1
			}
			continuePath := os.Getenv(appFakeGitContinueEnv)
			deadline := time.Now().Add(30 * time.Second)
			for {
				if _, err := os.Stat(continuePath); err == nil {
					break
				} else if !os.IsNotExist(err) {
					fmt.Fprintf(os.Stderr, "fake git continue: %v\n", err)
					return 1
				}
				if time.Now().After(deadline) {
					fmt.Fprintln(os.Stderr, "fake git barrier timed out")
					return 1
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
	}
	return delegateAppGit(args)
}

func appGitTokensMatch(args, tokens []string) bool {
	for start := 0; start+len(tokens) <= len(args); start++ {
		matched := true
		for offset, token := range tokens {
			if args[start+offset] != token {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func delegateAppGit(args []string) int {
	command := exec.Command(os.Getenv(appFakeGitRealEnv), args...)
	command.Env = appDelegatedEnv()
	command.Stdin = os.Stdin
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "fake git: %v\n", err)
		return 1
	}
	return 0
}

func appDelegatedEnv() []string {
	env := os.Environ()
	result := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if key == "PATH" || (runtime.GOOS == "windows" && strings.EqualFold(key, "PATH")) {
			continue
		}
		if appFakeGitEnvKey(key) {
			continue
		}
		result = append(result, entry)
	}
	return append(result, "PATH="+os.Getenv(appFakeGitOriginalPathEnv))
}

func appFakeGitEnvKey(key string) bool {
	for _, candidate := range []string{
		appFakeGitFixtureEnv,
		appFakeGitRealEnv,
		appFakeGitOriginalPathEnv,
		appFakeGitCounterEnv,
		appFakeGitTriggerEnv,
		appFakeGitContinueEnv,
		appFakeGitMatchEnv,
		appFakeGitAtEnv,
	} {
		if key == candidate || (runtime.GOOS == "windows" && strings.EqualFold(key, candidate)) {
			return true
		}
	}
	return false
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
