//go:build windows

package txn

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

type nativeGitFixtureSelection struct {
	direct   string
	binDir   string
	execPath string
	version  string
}

func validateNativeGitFixture(root, launcher string) (nativeGitFixtureSelection, error) {
	if !filepath.IsAbs(root) || !filepath.IsAbs(launcher) {
		return nativeGitFixtureSelection{}, fmt.Errorf("native git fixture: root %q and launcher %q must be absolute", root, launcher)
	}
	execPath := filepath.Join(root, "clangarm64", "libexec", "git-core")
	binDir := filepath.Join(root, "clangarm64", "bin")
	direct := nativeGitDirectPath(root)
	for _, check := range []struct {
		path    string
		wantDir bool
	}{
		{launcher, false},
		{execPath, true},
		{binDir, true},
		{direct, false},
	} {
		if err := checkNativePath(check.path, check.wantDir, windowsNativeAttrs); err != nil {
			return nativeGitFixtureSelection{}, fmt.Errorf("native git fixture: %s: %w", check.path, err)
		}
	}
	version, err := verifyNativeGit(launcher, direct, execPath, nativeGitCommand)
	if err != nil {
		return nativeGitFixtureSelection{}, err
	}
	return nativeGitFixtureSelection{
		direct:   direct,
		binDir:   binDir,
		execPath: execPath,
		version:  version,
	}, nil
}

func configureNativeGitFixture() error {
	if !nativeGitHosted(runtime.GOOS, runtime.GOARCH, os.Getenv) {
		return nil
	}
	root := filepath.Join(os.Getenv("ProgramFiles"), "Git")
	launcher, err := exec.LookPath("git")
	if err != nil {
		fmt.Fprintf(os.Stderr, "native git fixture: hosted windows/arm64 not eligible: root=%q lookpath_error=%v eligible=false\n", root, err)
		return nil
	}
	launcher = filepath.Clean(launcher)
	launcherAllowed := nativeGitLauncherAllowed(root, launcher)
	alreadyDirect := nativeGitAlreadyDirect(root, launcher)
	eligible := launcherAllowed || alreadyDirect
	if !eligible {
		fmt.Fprintf(os.Stderr, "native git fixture: hosted windows/arm64 not eligible: root=%q lookpath=%q launcher_allowed=%t already_direct=%t eligible=%t\n", root, launcher, launcherAllowed, alreadyDirect, eligible)
		return nil
	}
	selection, err := validateNativeGitFixture(root, launcher)
	if err != nil {
		fmt.Fprintf(os.Stderr, "native git fixture: hosted windows/arm64 validation failed: root=%q lookpath=%q launcher_allowed=%t already_direct=%t eligible=%t: %v\n", root, launcher, launcherAllowed, alreadyDirect, eligible, err)
		return err
	}
	nativeGitExpected = true
	nativeGitSelected = selection.direct
	nativeGitBinDir = selection.binDir
	if alreadyDirect {
		nativeGitOriginalPath = os.Getenv("PATH")
		nativeGitPathUnchanged = true
	} else if err := os.Setenv("PATH", selection.binDir+string(os.PathListSeparator)+os.Getenv("PATH")); err != nil {
		return fmt.Errorf("native git fixture: set PATH: %w", err)
	}
	fmt.Fprintf(os.Stderr, "native git fixture: using %s (exec-path %s; %s)\n", selection.direct, selection.execPath, selection.version)
	return nil
}

func TestValidateNativeGitFixtureRejectsMissingExecDirectory(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Git")
	launcher := filepath.Join(root, "bin", "git.exe")
	if err := os.MkdirAll(filepath.Dir(launcher), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launcher, []byte("not a git executable"), 0o644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(root, "clangarm64", "libexec", "git-core")
	_, err := validateNativeGitFixture(root, launcher)
	if err == nil {
		t.Fatal("validateNativeGitFixture() accepted a missing exec directory")
	}
	wantPrefix := "native git fixture: " + missing + ": "
	if !strings.HasPrefix(err.Error(), wantPrefix) {
		t.Fatalf("validateNativeGitFixture() = %v, want prefix %q", err, wantPrefix)
	}
	if strings.Contains(err.Error(), "--exec-path") || strings.Contains(err.Error(), "--version") {
		t.Fatalf("validateNativeGitFixture() ran dummy launcher: %v", err)
	}
}

func TestValidateNativeGitFixtureRejectsMissingDirectExecutable(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Git")
	launcher := filepath.Join(root, "bin", "git.exe")
	if err := os.MkdirAll(filepath.Dir(launcher), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launcher, []byte("not a git executable"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{
		filepath.Join(root, "clangarm64", "libexec", "git-core"),
		filepath.Join(root, "clangarm64", "bin"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	missing := nativeGitDirectPath(root)
	_, err := validateNativeGitFixture(root, launcher)
	if err == nil {
		t.Fatal("validateNativeGitFixture() accepted a missing direct executable")
	}
	wantPrefix := "native git fixture: " + missing + ": "
	if !strings.HasPrefix(err.Error(), wantPrefix) {
		t.Fatalf("validateNativeGitFixture() = %v, want prefix %q", err, wantPrefix)
	}
	if strings.Contains(err.Error(), "--exec-path") || strings.Contains(err.Error(), "--version") {
		t.Fatalf("validateNativeGitFixture() ran dummy launcher: %v", err)
	}
}

func nativeGitCommand(path string, args ...string) (string, error) {
	out, err := exec.Command(path, args...).Output()
	return strings.TrimSpace(string(out)), err
}

func windowsNativeAttrs(path string) (nativePathAttrs, error) {
	ptr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nativePathAttrs{}, err
	}
	attrs, err := syscall.GetFileAttributes(ptr)
	if err != nil {
		return nativePathAttrs{}, err
	}
	return nativePathAttrs{
		isDir:   attrs&syscall.FILE_ATTRIBUTE_DIRECTORY != 0,
		reparse: attrs&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0,
	}, nil
}
