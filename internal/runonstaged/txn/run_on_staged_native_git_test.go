package txn

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var (
	nativeGitSelected string
	nativeGitBinDir   string
	nativeGitExpected bool

	_ func() error = configureNativeGitFixture
)

func nativeGitHosted(goos, goarch string, getenv func(string) string) bool {
	return goos == "windows" && goarch == "arm64" &&
		getenv("GITHUB_ACTIONS") == "true" && getenv("RUNNER_ENVIRONMENT") == "github-hosted"
}

func nativeGitLauncherAllowed(root, launcher string) bool {
	return sameNativePath(launcher, filepath.Join(root, "bin", "git.exe")) ||
		sameNativePath(launcher, filepath.Join(root, "cmd", "git.exe"))
}

type nativePathAttrs struct {
	isDir   bool
	reparse bool
}

type nativeAttrsFunc func(string) (nativePathAttrs, error)

func checkNativePath(target string, wantDir bool, attrs nativeAttrsFunc) error {
	if !filepath.IsAbs(target) {
		return fmt.Errorf("path %q is not absolute", target)
	}
	if volume := filepath.VolumeName(target); volume != "" {
		if len(volume) != 2 || volume[1] != ':' || !isASCIIAlpha(volume[0]) {
			return fmt.Errorf("path %q is not on a local volume", target)
		}
	}
	cleaned := filepath.Clean(target)
	current := cleaned
	for {
		state, err := attrs(current)
		if err != nil {
			return err
		}
		if state.reparse {
			return fmt.Errorf("reparse point %q", current)
		}
		if current == cleaned {
			if state.isDir != wantDir {
				return fmt.Errorf("%q has unexpected type", current)
			}
		} else if !state.isDir {
			return fmt.Errorf("%q is not a directory", current)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return nil
		}
		current = parent
	}
}

func isASCIIAlpha(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z'
}

func verifyNativeGit(launcher, direct, wantExec string, run func(string, ...string) (string, error)) (string, error) {
	execPath, err := run(launcher, "--exec-path")
	if err != nil {
		return "", fmt.Errorf("native git fixture: launcher --exec-path: %w", err)
	}
	if !sameNativePath(execPath, wantExec) {
		return "", fmt.Errorf("native git fixture: unexpected exec path %q", execPath)
	}
	version, err := run(launcher, "--version")
	if err != nil {
		return "", fmt.Errorf("native git fixture: launcher --version: %w", err)
	}
	directVersion, err := run(direct, "--version")
	if err != nil || version == "" || directVersion != version {
		return "", fmt.Errorf("native git fixture: version mismatch %q != %q (%v)", directVersion, version, err)
	}
	directExec, err := run(direct, "--exec-path")
	if err != nil || !sameNativePath(directExec, execPath) {
		return "", fmt.Errorf("native git fixture: exec path mismatch %q != %q (%v)", directExec, execPath, err)
	}
	return version, nil
}

func sameNativePath(left, right string) bool {
	return strings.EqualFold(filepath.Clean(left), filepath.Clean(right))
}

func TestNativeGitHostedRunnerGating(t *testing.T) {
	for _, tc := range []struct {
		name   string
		goos   string
		goarch string
		env    map[string]string
		hosted bool
	}{
		{name: "hosted windows arm64", goos: "windows", goarch: "arm64", hosted: true,
			env: map[string]string{"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted"}},
		{name: "self-hosted", goos: "windows", goarch: "arm64",
			env: map[string]string{"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "self-hosted"}},
		{name: "missing runner environment", goos: "windows", goarch: "arm64",
			env: map[string]string{"GITHUB_ACTIONS": "true"}},
		{name: "not github actions", goos: "windows", goarch: "arm64",
			env: map[string]string{"RUNNER_ENVIRONMENT": "github-hosted"}},
		{name: "other os", goos: "linux", goarch: "arm64", hosted: false,
			env: map[string]string{"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted"}},
		{name: "other arch", goos: "windows", goarch: "amd64",
			env: map[string]string{"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getenv := func(key string) string { return tc.env[key] }
			if got := nativeGitHosted(tc.goos, tc.goarch, getenv); got != tc.hosted {
				t.Fatalf("nativeGitHosted() = %v, want %v", got, tc.hosted)
			}
		})
	}
}

func TestNativeGitLauncherPaths(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Program Files", "Git")
	for _, tc := range []struct {
		launcher string
		want     bool
	}{
		{filepath.Join(root, "bin", "git.exe"), true},
		{filepath.Join(root, "cmd", "git.exe"), true},
		{strings.ToUpper(filepath.Join(root, "BIN", "GIT.EXE")), true},
		{filepath.Join(root, "clangarm64", "bin", "git.exe"), false},
		{filepath.Join(root, "..", "Other", "bin", "git.exe"), false},
	} {
		if got := nativeGitLauncherAllowed(root, tc.launcher); got != tc.want {
			t.Fatalf("nativeGitLauncherAllowed(%q) = %v, want %v", tc.launcher, got, tc.want)
		}
	}
}

var errNativeGitAttr = errors.New("attribute failure")

func TestNativeGitPathValidation(t *testing.T) {
	programFiles := filepath.Join(t.TempDir(), "Program Files")
	base := filepath.Join(programFiles, "Git")
	binDir := filepath.Join(base, "clangarm64", "bin")
	target := filepath.Join(binDir, "git.exe")
	newAttrs := func() map[string]nativePathAttrs {
		attrs := map[string]nativePathAttrs{}
		for current := filepath.Clean(target); ; {
			attrs[current] = nativePathAttrs{isDir: current != filepath.Clean(target)}
			parent := filepath.Dir(current)
			if parent == current {
				return attrs
			}
			current = parent
		}
	}
	valid := func(attrs map[string]nativePathAttrs) nativeAttrsFunc {
		return func(path string) (nativePathAttrs, error) {
			state, ok := attrs[path]
			if !ok {
				return nativePathAttrs{}, fmt.Errorf("missing attrs for %q", path)
			}
			return state, nil
		}
	}
	if err := checkNativePath(target, false, valid(newAttrs())); err != nil {
		t.Fatalf("valid path rejected: %v", err)
	}
	if err := checkNativePath(binDir, true, valid(newAttrs())); err != nil {
		t.Fatalf("valid directory rejected: %v", err)
	}
	rootAttrs := newAttrs()
	var volumeRoot string
	for current := filepath.Clean(target); ; {
		volumeRoot = current
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	for _, tc := range []struct {
		name string
		run  func(*testing.T) error
	}{
		{name: "redirected program files ancestor", run: func(*testing.T) error {
			attrs := newAttrs()
			state := attrs[programFiles]
			state.reparse = true
			attrs[programFiles] = state
			return checkNativePath(target, false, valid(attrs))
		}},
		{name: "wrong ancestor type", run: func(*testing.T) error {
			attrs := newAttrs()
			state := attrs[programFiles]
			state.isDir = false
			attrs[programFiles] = state
			return checkNativePath(target, false, valid(attrs))
		}},
		{name: "redirected volume root", run: func(*testing.T) error {
			attrs := newAttrs()
			state := attrs[volumeRoot]
			state.reparse = true
			attrs[volumeRoot] = state
			return checkNativePath(target, false, valid(attrs))
		}},
		{name: "leaf type mismatch", run: func(*testing.T) error {
			return checkNativePath(target, true, valid(newAttrs()))
		}},
		{name: "attribute error propagates", run: func(*testing.T) error {
			attrs := valid(newAttrs())
			return checkNativePath(target, false, func(path string) (nativePathAttrs, error) {
				if path == target {
					return nativePathAttrs{}, errNativeGitAttr
				}
				return attrs(path)
			})
		}},
		{name: "relative target", run: func(*testing.T) error {
			return checkNativePath(filepath.Join("relative", "git.exe"), false, valid(rootAttrs))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run(t)
			if err == nil {
				t.Fatal("checkNativePath() accepted invalid path")
			}
			if tc.name == "attribute error propagates" && !errors.Is(err, errNativeGitAttr) {
				t.Fatalf("error = %v, want injected attribute failure", err)
			}
		})
	}
	if runtime.GOOS == "windows" {
		noAttrs := func(path string) (nativePathAttrs, error) {
			t.Fatalf("attrs called for rejected path %q", path)
			return nativePathAttrs{}, nil
		}
		for _, bad := range []string{`\\server\share\git.exe`, `\\?\C:\Windows\git.exe`, `\\.\pipe\git.exe`} {
			if err := checkNativePath(bad, false, noAttrs); err == nil {
				t.Fatalf("checkNativePath(%q) accepted non-local path", bad)
			}
		}
	}
}

func TestNativeGitVerificationFailures(t *testing.T) {
	type response struct {
		out string
		err error
	}
	key := func(path string, args ...string) string { return path + "|" + strings.Join(args, " ") }
	launcher := filepath.Join(t.TempDir(), "launcher.exe")
	direct := filepath.Join(t.TempDir(), "git.exe")
	wantExec := filepath.Join(t.TempDir(), "clangarm64", "libexec", "git-core")
	base := func() map[string]response {
		return map[string]response{
			key(launcher, "--exec-path"): {out: wantExec},
			key(launcher, "--version"):   {out: "git version test"},
			key(direct, "--version"):     {out: "git version test"},
			key(direct, "--exec-path"):   {out: wantExec},
		}
	}
	runFor := func(responses map[string]response) func(string, ...string) (string, error) {
		return func(path string, args ...string) (string, error) {
			result, ok := responses[key(path, args...)]
			if !ok {
				return "", fmt.Errorf("unexpected command %q %q", path, args)
			}
			return result.out, result.err
		}
	}
	if version, err := verifyNativeGit(launcher, direct, wantExec, runFor(base())); err != nil || version != "git version test" {
		t.Fatalf("verifyNativeGit() = %q, %v; want success", version, err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(map[string]response)
	}{
		{name: "launcher exec path error", mutate: func(r map[string]response) {
			r[key(launcher, "--exec-path")] = response{err: errors.New("exec path")}
		}},
		{name: "unexpected exec path", mutate: func(r map[string]response) {
			r[key(launcher, "--exec-path")] = response{out: "other"}
		}},
		{name: "launcher version error", mutate: func(r map[string]response) {
			r[key(launcher, "--version")] = response{err: errors.New("version")}
		}},
		{name: "empty version", mutate: func(r map[string]response) {
			r[key(launcher, "--version")] = response{}
			r[key(direct, "--version")] = response{}
		}},
		{name: "direct version error", mutate: func(r map[string]response) {
			r[key(direct, "--version")] = response{err: errors.New("direct version")}
		}},
		{name: "version mismatch", mutate: func(r map[string]response) {
			r[key(direct, "--version")] = response{out: "git version other"}
		}},
		{name: "direct exec path error", mutate: func(r map[string]response) {
			r[key(direct, "--exec-path")] = response{err: errors.New("direct exec path")}
		}},
		{name: "direct exec path mismatch", mutate: func(r map[string]response) {
			r[key(direct, "--exec-path")] = response{out: "other"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			responses := base()
			tc.mutate(responses)
			if version, err := verifyNativeGit(launcher, direct, wantExec, runFor(responses)); err == nil {
				t.Fatalf("verifyNativeGit() = %q, nil; want failure", version)
			}
		})
	}
}

func TestNativeGitFixtureSelection(t *testing.T) {
	if runtime.GOOS != "windows" || runtime.GOARCH != "arm64" {
		if nativeGitSelected != "" || nativeGitExpected {
			t.Fatalf("native git fixture state on %s/%s: selected=%q expected=%v", runtime.GOOS, runtime.GOARCH, nativeGitSelected, nativeGitExpected)
		}
		return
	}
	if nativeGitSelected == "" {
		if nativeGitExpected {
			t.Fatal("expected native Git fixture was not selected")
		}
		if os.Getenv("GITHUB_ACTIONS") == "true" && os.Getenv("RUNNER_ENVIRONMENT") == "github-hosted" {
			t.Log("hosted runner does not use the expected ProgramFiles/Git launcher")
		}
		return
	}
	if !nativeGitExpected {
		t.Fatalf("selected native Git fixture %q without expected launcher", nativeGitSelected)
	}
	if !sameNativePath(fakeGitReal, nativeGitSelected) {
		t.Fatalf("resolved real git = %q, want %q", fakeGitReal, nativeGitSelected)
	}
	pathGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if !sameNativePath(pathGit, nativeGitSelected) {
		t.Fatalf("PATH git = %q, want %q", pathGit, nativeGitSelected)
	}
	entries := filepath.SplitList(os.Getenv("PATH"))
	if len(entries) == 0 || !sameNativePath(entries[0], nativeGitBinDir) {
		t.Fatalf("PATH first entry = %q, want %q", entries, nativeGitBinDir)
	}
	t.Logf("native git fixture selected %s on %s/%s", pathGit, runtime.GOOS, runtime.GOARCH)
}

func TestNativeGitValidationPrecedesTestRun(t *testing.T) {
	if runtime.GOOS != "windows" || runtime.GOARCH != "arm64" {
		return
	}
	programFiles := t.TempDir()
	root := filepath.Join(programFiles, "Git")
	launcherDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(launcherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(launcherDir, "git.exe"), []byte("not a git executable"), 0o644); err != nil {
		t.Fatal(err)
	}
	expectedMissing := filepath.Join(root, "clangarm64", "libexec", "git-core")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var childCoverageDir string
	if os.Getenv("GOCOVERDIR") != "" {
		childCoverageDir = t.TempDir()
	}
	env := make([]string, 0, len(os.Environ())+5)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(key, "PATH") || strings.EqualFold(key, "ProgramFiles") ||
			strings.EqualFold(key, "GITHUB_ACTIONS") || strings.EqualFold(key, "RUNNER_ENVIRONMENT") ||
			strings.EqualFold(key, "GOCOVERDIR") ||
			strings.EqualFold(key, "OUTFLOW_INTERNAL_PRE_COMMIT") || fixtureEnvKey(key) {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "PATH="+launcherDir, "ProgramFiles="+programFiles, "GITHUB_ACTIONS=true", "RUNNER_ENVIRONMENT=github-hosted")
	if childCoverageDir != "" {
		env = append(env, "GOCOVERDIR="+childCoverageDir)
	}
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^$")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("child exit = %v, want exit status 1; output:\n%s", err, out)
	}
	output := string(out)
	if !strings.Contains(output, "native git fixture:") || !strings.Contains(output, expectedMissing) {
		t.Fatalf("child output = %q, want native fixture validation error for %q", output, expectedMissing)
	}
}
