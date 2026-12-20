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
)

func configureNativeGitFixture() error {
	if !nativeGitHosted(runtime.GOOS, runtime.GOARCH, os.Getenv) {
		return nil
	}
	root := filepath.Join(os.Getenv("ProgramFiles"), "Git")
	launcher, err := exec.LookPath("git")
	if err != nil {
		return nil
	}
	launcher = filepath.Clean(launcher)
	if !nativeGitLauncherAllowed(root, launcher) {
		return nil
	}
	nativeGitExpected = true
	execPath := filepath.Join(root, "clangarm64", "libexec", "git-core")
	binDir := filepath.Join(root, "clangarm64", "bin")
	direct := filepath.Join(binDir, "git.exe")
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
			return fmt.Errorf("native git fixture: %s: %w", check.path, err)
		}
	}
	version, err := verifyNativeGit(launcher, direct, execPath, nativeGitCommand)
	if err != nil {
		return err
	}
	if err := os.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH")); err != nil {
		return fmt.Errorf("native git fixture: set PATH: %w", err)
	}
	nativeGitSelected = direct
	nativeGitBinDir = binDir
	fmt.Fprintf(os.Stderr, "native git fixture: using %s (exec-path %s; %s)\n", direct, execPath, version)
	return nil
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
