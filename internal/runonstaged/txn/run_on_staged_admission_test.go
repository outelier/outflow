package txn

// Regression coverage for metadata admission. Every fixture is a disposable Git
// repository or temporary directory. The tests only inspect foreign bytes; they
// never modify a redirect target, a stranded transaction, or a Git lock.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
)

func metadataRoots(t *testing.T, repo gitx.Repository) (string, string) {
	t.Helper()
	ctx := context.Background()
	lockPath, err := gitPath(ctx, repo, ".outflow/run-on-staged/.lock")
	if err != nil {
		t.Fatal(err)
	}
	txnPath, err := gitPath(ctx, repo, ".outflow/run-on-staged/txn/probe")
	if err != nil {
		t.Fatal(err)
	}
	runOnStagedRoot := filepath.Dir(lockPath)
	if err := os.MkdirAll(filepath.Dir(runOnStagedRoot), 0o700); err != nil {
		t.Fatal(err)
	}
	return runOnStagedRoot, filepath.Dir(txnPath)
}

func TestBeginRefusesRunOnStagedSymlinkWithoutMutation(t *testing.T) {
	t.Parallel()
	requireSymlinks(t)
	_, repo := testRepo(t)
	runOnStagedRoot, _ := metadataRoots(t, repo)

	target := filepath.Join(t.TempDir(), "redirected")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(target, "foreign.txt")
	if err := os.WriteFile(sentinel, []byte("foreign bytes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, runOnStagedRoot); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(runOnStagedRoot) })

	if _, err := Begin(context.Background(), repo, "redirected-outflow"); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Begin through an outflow symlink = %v, want ErrRecoveryRequired", err)
	}

	info, err := os.Lstat(runOnStagedRoot)
	if err != nil {
		t.Fatalf("outflow symlink was removed: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("outflow symlink was replaced")
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "foreign bytes\n" {
		t.Fatalf("redirect target bytes = %q, %v; want unchanged", got, err)
	}
	if _, err := os.Lstat(filepath.Join(target, "journal.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal was written below the redirect: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(target, "txn")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transaction directory was created below the redirect: %v", err)
	}
}

func TestBeginRefusesTxnSymlinkWithoutMutation(t *testing.T) {
	t.Parallel()
	requireSymlinks(t)
	_, repo := testRepo(t)
	runOnStagedRoot, txnRoot := metadataRoots(t, repo)
	if err := os.MkdirAll(runOnStagedRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(t.TempDir(), "redirected-txn")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(target, "foreign.txt")
	if err := os.WriteFile(sentinel, []byte("foreign txn bytes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, txnRoot); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(txnRoot) })

	if _, err := Begin(context.Background(), repo, "redirected-txn"); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Begin through a txn symlink = %v, want ErrRecoveryRequired", err)
	}

	info, err := os.Lstat(txnRoot)
	if err != nil {
		t.Fatalf("txn symlink was removed: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("txn symlink was replaced")
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "foreign txn bytes\n" {
		t.Fatalf("redirect target bytes = %q, %v; want unchanged", got, err)
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 1 {
		t.Fatalf("redirect target entries = %v, %v; want only the sentinel", entries, err)
	}
	journal, err := gitPath(context.Background(), repo, ".outflow/run-on-staged/journal.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(journal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal was written before admission: %v", err)
	}
}

func TestBeginRefusesStrandedTransactionWithDifferentRunID(t *testing.T) {
	t.Parallel()
	_, repo := testRepo(t)
	runOnStagedRoot, txnRoot := metadataRoots(t, repo)
	stranded := filepath.Join(txnRoot, "previous-run")
	if err := os.MkdirAll(stranded, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(stranded, "index.backup")
	if err := os.WriteFile(sentinel, []byte("stranded bytes\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := Begin(context.Background(), repo, "fresh-run")
	if !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Begin with a stranded entry = %v, want ErrRecoveryRequired", err)
	}
	if !strings.Contains(err.Error(), "previous-run") {
		t.Fatalf("Begin error = %v, want the stranded run id named", err)
	}

	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "stranded bytes\n" {
		t.Fatalf("stranded bytes = %q, %v; want unchanged", got, err)
	}
	if _, err := os.Lstat(filepath.Join(txnRoot, "fresh-run")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fresh transaction directory was created: %v", err)
	}
	journal, err := gitPath(context.Background(), repo, ".outflow/run-on-staged/journal.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(journal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal was written for a stranded transaction: %v", err)
	}
	if _, err := os.Lstat(runOnStagedRoot); err != nil {
		t.Fatalf("physical outflow directory changed: %v", err)
	}
}

type metadataModeInfo struct {
	os.FileInfo
	mode os.FileMode
}

func (info metadataModeInfo) Mode() os.FileMode { return info.mode }

func injectMetadataMode(t *testing.T, path string, mode os.FileMode) func() {
	t.Helper()
	called := false
	restore := replaceSeam(&lstatMetadataFileFn, func(candidate string) (os.FileInfo, error) {
		if candidate != path {
			return nil, fmt.Errorf("admitMetadataFile inspected %q, want %q", candidate, path)
		}
		info, err := os.Lstat(candidate)
		if err != nil {
			return nil, err
		}
		called = true
		return metadataModeInfo{FileInfo: info, mode: mode}, nil
	})
	return func() {
		restore()
		if !called {
			t.Errorf("metadata inspection seam was not called for %q", path)
		}
	}
}

type unsafeTransactionLockFixture struct {
	repo        gitx.Repository
	runRoot     string
	txnRoot     string
	lockPath    string
	indexPath   string
	indexBefore []byte
	safePath    string
	safeBefore  []byte
	safeMode    os.FileMode
}

func newUnsafeTransactionLockFixture(t *testing.T) unsafeTransactionLockFixture {
	t.Helper()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")
	runRoot, txnRoot := metadataRoots(t, repo)
	if err := os.MkdirAll(runRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(txnRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	safePath := filepath.Join(runRoot, "safe-metadata.txt")
	safeBytes := []byte("safe metadata\n")
	if err := os.WriteFile(safePath, safeBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	safeInfo, err := os.Lstat(safePath)
	if err != nil {
		t.Fatal(err)
	}
	indexBefore, err := os.ReadFile(repo.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	return unsafeTransactionLockFixture{
		repo:        repo,
		runRoot:     runRoot,
		txnRoot:     txnRoot,
		lockPath:    filepath.Join(runRoot, ".lock"),
		indexPath:   repo.IndexPath,
		indexBefore: indexBefore,
		safePath:    safePath,
		safeBefore:  safeBytes,
		safeMode:    safeInfo.Mode(),
	}
}

func (f unsafeTransactionLockFixture) requireUnchanged(t *testing.T) {
	t.Helper()
	requireNoPath(t, filepath.Join(f.runRoot, "journal.json"))
	entries, err := os.ReadDir(f.txnRoot)
	if err != nil {
		t.Fatalf("read transaction directory: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("transaction directory entries = %v, want none", entries)
	}
	index, err := os.ReadFile(f.indexPath)
	if err != nil || !bytes.Equal(index, f.indexBefore) {
		t.Fatalf("effective index bytes changed: %q, %v", index, err)
	}
	safe, err := os.ReadFile(f.safePath)
	if err != nil || !bytes.Equal(safe, f.safeBefore) {
		t.Fatalf("safe metadata bytes = %q, %v; want unchanged", safe, err)
	}
	safeInfo, err := os.Lstat(f.safePath)
	if err != nil || safeInfo.Mode() != f.safeMode {
		t.Fatalf("safe metadata mode = %v, %v; want %v", safeInfo, err, f.safeMode)
	}
	runInfo, err := os.Lstat(f.runRoot)
	if err != nil || !runInfo.IsDir() {
		t.Fatalf("metadata root = %v, %v; want unchanged directory", runInfo, err)
	}
}

func requireUnsafeLockRecovery(t *testing.T, err error, cause string) {
	t.Helper()
	if !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Begin error = %v, want ErrRecoveryRequired", err)
	}
	if errors.Is(err, lockx.ErrHeld) {
		t.Fatalf("Begin error = %v, must not map to lock contention exit 4", err)
	}
	if cause != "" && !strings.Contains(err.Error(), cause) {
		t.Fatalf("Begin error = %v, want %q", err, cause)
	}
}

const (
	transactionLockHolderPathEnv    = "OUTFLOW_TEST_TRANSACTION_LOCK_PATH"
	transactionLockHolderCommandEnv = "OUTFLOW_TEST_TRANSACTION_LOCK_COMMAND"
)

func TestTransactionLockHolderHelper(t *testing.T) {
	path := os.Getenv(transactionLockHolderPathEnv)
	if path == "" {
		return
	}
	lease, err := lockx.Acquire(path, os.Getenv(transactionLockHolderCommandEnv))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()
	if _, err := fmt.Fprintln(os.Stdout, "ready"); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func holdTransactionLock(t *testing.T, path, command string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestTransactionLockHolderHelper$")
	cmd.Env = append(os.Environ(), transactionLockHolderPathEnv+"="+path, transactionLockHolderCommandEnv+"="+command)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("lock holder readiness = %q, %v", line, err)
	}
	t.Cleanup(func() {
		if err := stdin.Close(); err != nil {
			t.Errorf("close lock holder stdin: %v", err)
		}
		if err := cmd.Wait(); err != nil {
			t.Errorf("wait for lock holder: %v", err)
		}
	})
}

func TestBeginRefusesUnsafeTransactionLock(t *testing.T) {
	ctx := context.Background()

	t.Run("symlink", func(t *testing.T) {
		f := newUnsafeTransactionLockFixture(t)
		target := filepath.Join(f.runRoot, "lock-target")
		targetBytes := []byte("foreign lock target\n")
		if err := os.WriteFile(target, targetBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		native := true
		if err := os.Symlink(target, f.lockPath); err != nil {
			native = false
			t.Logf("symlink unavailable; using deterministic inspection fault: %v", err)
			if err := os.WriteFile(f.lockPath, targetBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			defer injectMetadataMode(t, f.lockPath, os.ModeSymlink)()
		}
		_, err := Begin(ctx, f.repo, "unsafe-lock-symlink")
		requireUnsafeLockRecovery(t, err, "not a regular file")
		if native {
			info, err := os.Lstat(f.lockPath)
			if err != nil {
				t.Fatalf("lock symlink was removed: %v", err)
			}
			if info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("lock path mode = %v, want symlink retained", info.Mode())
			}
			link, err := os.Readlink(f.lockPath)
			if err != nil || link != target {
				t.Fatalf("lock symlink target = %q, %v; want %q", link, err, target)
			}
		} else {
			got, err := os.ReadFile(f.lockPath)
			if err != nil || !bytes.Equal(got, targetBytes) {
				t.Fatalf("lock target bytes = %q, %v; want unchanged", got, err)
			}
		}
		if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, targetBytes) {
			t.Fatalf("lock target file = %q, %v; want unchanged", got, err)
		}
		f.requireUnchanged(t)
	})

	t.Run("directory", func(t *testing.T) {
		f := newUnsafeTransactionLockFixture(t)
		if err := os.Mkdir(f.lockPath, 0o700); err != nil {
			t.Fatal(err)
		}
		inner := filepath.Join(f.lockPath, "foreign.txt")
		innerBytes := []byte("foreign directory target\n")
		if err := os.WriteFile(inner, innerBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Begin(ctx, f.repo, "unsafe-lock-directory")
		requireUnsafeLockRecovery(t, err, "not a regular file")
		info, err := os.Lstat(f.lockPath)
		if err != nil || !info.IsDir() {
			t.Fatalf("lock directory = %v, %v; want directory retained", info, err)
		}
		if got, err := os.ReadFile(inner); err != nil || !bytes.Equal(got, innerBytes) {
			t.Fatalf("lock directory contents = %q, %v; want unchanged", got, err)
		}
		f.requireUnchanged(t)
	})

	t.Run("non_regular", func(t *testing.T) {
		f := newUnsafeTransactionLockFixture(t)
		fallbackBytes := []byte("foreign non-regular target\n")
		native := false
		if runtime.GOOS != "windows" {
			if output, err := exec.CommandContext(t.Context(), "mkfifo", f.lockPath).CombinedOutput(); err == nil {
				native = true
			} else {
				t.Logf("mkfifo unavailable; using deterministic inspection fault: %v (%s)", err, output)
			}
		} else {
			t.Logf("named pipe files unavailable; using deterministic inspection fault")
		}
		if native {
			info, err := os.Lstat(f.lockPath)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().IsRegular() || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				t.Fatalf("FIFO lock mode = %v, want a non-regular target", info.Mode())
			}
		} else {
			if err := os.WriteFile(f.lockPath, fallbackBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			defer injectMetadataMode(t, f.lockPath, os.ModeNamedPipe)()
		}
		_, err := Begin(ctx, f.repo, "unsafe-lock-nonregular")
		requireUnsafeLockRecovery(t, err, "not a regular file")
		if native {
			info, err := os.Lstat(f.lockPath)
			if err != nil {
				t.Fatalf("non-regular lock target was removed: %v", err)
			}
			if info.Mode().IsRegular() || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				t.Fatalf("lock mode = %v, want non-regular target retained", info.Mode())
			}
		} else {
			got, err := os.ReadFile(f.lockPath)
			if err != nil || !bytes.Equal(got, fallbackBytes) {
				t.Fatalf("lock target bytes = %q, %v; want unchanged", got, err)
			}
		}
		f.requireUnchanged(t)
	})

	t.Run("inspection_error", func(t *testing.T) {
		f := newUnsafeTransactionLockFixture(t)
		lockBytes := []byte("foreign lock target\n")
		if err := os.WriteFile(f.lockPath, lockBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		called := false
		restore := replaceSeam(&lstatMetadataFileFn, func(path string) (os.FileInfo, error) {
			if path != f.lockPath {
				return nil, fmt.Errorf("unexpected metadata inspection %q, want %q", path, f.lockPath)
			}
			called = true
			return nil, errors.New("injected metadata inspection failure")
		})
		defer restore()
		tx, err := Begin(ctx, f.repo, "unsafe-lock-inspection")
		if tx != nil {
			_ = tx.Close()
		}
		requireUnsafeLockRecovery(t, err, "injected metadata inspection failure")
		if !called {
			t.Fatal("metadata inspection seam was not called for the transaction lock")
		}
		if got, err := os.ReadFile(f.lockPath); err != nil || !bytes.Equal(got, lockBytes) {
			t.Fatalf("lock target bytes = %q, %v; want unchanged", got, err)
		}
		f.requireUnchanged(t)
	})

	t.Run("non_contention_acquisition_failure", func(t *testing.T) {
		f := newUnsafeTransactionLockFixture(t)
		lockBytes := []byte("foreign lock target\n")
		if err := os.WriteFile(f.lockPath, lockBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		called := false
		restore := replaceSeam(&acquireTransactionLeaseFn, func(path, command string) (io.Closer, error) {
			called = true
			if path != f.lockPath {
				t.Errorf("acquire seam path = %q, want %q", path, f.lockPath)
			}
			if command != "outflow run-on-staged" {
				t.Errorf("acquire seam command = %q, want %q", command, "outflow run-on-staged")
			}
			return nil, errors.New("injected non-contention lease acquisition failure")
		})
		defer restore()
		tx, err := Begin(ctx, f.repo, "unsafe-lock-acquire")
		if tx != nil {
			_ = tx.Close()
		}
		requireUnsafeLockRecovery(t, err, "injected non-contention lease acquisition failure")
		if !called {
			t.Fatal("acquisition seam was not called for the transaction lock")
		}
		if got, err := os.ReadFile(f.lockPath); err != nil || !bytes.Equal(got, lockBytes) {
			t.Fatalf("lock target bytes = %q, %v; want unchanged", got, err)
		}
		f.requireUnchanged(t)
	})

	t.Run("held_lease", func(t *testing.T) {
		f := newUnsafeTransactionLockFixture(t)
		holdTransactionLock(t, f.lockPath, "outflow run-on-staged")
		lockBefore, err := os.ReadFile(f.lockPath)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(f.lockPath)
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("held lock target = %v, %v; want regular lock file", info, err)
		}
		_, err = Begin(ctx, f.repo, "held-lock")
		if !errors.Is(err, lockx.ErrHeld) {
			t.Fatalf("Begin with held lease = %v, want lockx.ErrHeld", err)
		}
		if errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("held lease error = %v, must map to exit 4, not recovery exit 3", err)
		}
		if got, err := os.ReadFile(f.lockPath); err != nil || !bytes.Equal(got, lockBefore) {
			t.Fatalf("held lock metadata = %q, %v; want unchanged", got, err)
		}
		f.requireUnchanged(t)
	})

	t.Run("windows_junction", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Log("native Windows junction/reparse case is not applicable on this platform")
			return
		}
		f := newUnsafeTransactionLockFixture(t)
		target := filepath.Join(t.TempDir(), "junction-target")
		if err := os.MkdirAll(target, 0o700); err != nil {
			t.Fatal(err)
		}
		sentinel := filepath.Join(target, "foreign.txt")
		sentinelBytes := []byte("foreign junction target\n")
		if err := os.WriteFile(sentinel, sentinelBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		output, err := exec.CommandContext(t.Context(), "cmd", "/c", "mklink", "/J", f.lockPath, target).CombinedOutput()
		native := err == nil
		fallbackBytes := []byte("foreign reparse target\n")
		if !native {
			t.Logf("native junction unavailable; using deterministic inspection fault: %v (%s)", err, output)
			if err := os.WriteFile(f.lockPath, fallbackBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			defer injectMetadataMode(t, f.lockPath, os.ModeIrregular)()
		}
		_, err = Begin(ctx, f.repo, "unsafe-lock-junction")
		requireUnsafeLockRecovery(t, err, "not a regular file")
		if native {
			info, err := os.Lstat(f.lockPath)
			if err != nil {
				t.Fatalf("junction was removed: %v", err)
			}
			if info.Mode().IsRegular() {
				t.Fatalf("junction lock mode = %v, want a reparse target retained", info.Mode())
			}
		} else {
			got, err := os.ReadFile(f.lockPath)
			if err != nil || !bytes.Equal(got, fallbackBytes) {
				t.Fatalf("reparse lock target bytes = %q, %v; want unchanged", got, err)
			}
		}
		if got, err := os.ReadFile(sentinel); err != nil || !bytes.Equal(got, sentinelBytes) {
			t.Fatalf("junction target contents = %q, %v; want unchanged", got, err)
		}
		f.requireUnchanged(t)
	})
}

func TestBeginRefusesNonDirectoryMetadata(t *testing.T) {
	t.Parallel()
	_, repo := testRepo(t)
	runOnStagedRoot, _ := metadataRoots(t, repo)
	if err := os.WriteFile(runOnStagedRoot, []byte("not a directory\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Begin(context.Background(), repo, "blocked-metadata"); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Begin with a non-directory outflow = %v, want ErrRecoveryRequired", err)
	}
	if got, err := os.ReadFile(runOnStagedRoot); err != nil || string(got) != "not a directory\n" {
		t.Fatalf("metadata bytes = %q, %v; want unchanged", got, err)
	}
}

func TestAdmitMetadataLayoutRejectsEscape(t *testing.T) {
	t.Parallel()
	_, repo := testRepo(t)
	if err := admitMetadataLayout(repo, t.TempDir()); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("admitMetadataLayout(escape) = %v, want ErrRecoveryRequired", err)
	}
}

func TestAdmitMetadataLayoutAllowsPhysicalGitDirAlias(t *testing.T) {
	t.Parallel()
	requireSymlinks(t)
	_, repo := testRepo(t)
	alias := filepath.Join(t.TempDir(), "git-alias")
	if err := os.Symlink(repo.GitDir, alias); err != nil {
		t.Fatal(err)
	}
	runOnStagedRoot := filepath.Join(repo.GitDir, ".outflow", "run-on-staged")
	if err := os.MkdirAll(runOnStagedRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	aliased := repo
	aliased.GitDir = alias
	if err := admitMetadataLayout(aliased, runOnStagedRoot, filepath.Join(alias, ".outflow", "run-on-staged")); err != nil {
		t.Fatalf("admitMetadataLayout(physical GitDir alias) = %v, want nil", err)
	}
}

func runMetadataGit(t *testing.T, dir string, argv ...string) {
	t.Helper()
	args := append([]string{"-C", dir}, argv...)
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Env = seedEnvironment()
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", argv, err, output)
	}
}

func requireNoPath(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists, want absent: %v", path, err)
	}
}

func TestTransactionMetadataLocations(t *testing.T) {
	parallelLeaseTest(t)
	ctx := context.Background()

	t.Run("begin_and_recover_use_per_worktree_outflow", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, "a.txt", "a\n")
		stage(t, repo, "a.txt")
		tx, err := Begin(ctx, repo, "metadata-locations")
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Close(); err != nil {
			t.Fatal(err)
		}
		runRoot := filepath.Join(repo.GitDir, ".outflow", "run-on-staged")
		journal := filepath.Join(runRoot, "journal.json")
		dir := filepath.Join(runRoot, "txn", "metadata-locations")
		if tx.journalPath != journal || tx.Dir != dir || tx.backupPath != filepath.Join(dir, "index.backup") {
			t.Fatalf("transaction paths = %q %q %q, want .outflow layout", tx.journalPath, tx.Dir, tx.backupPath)
		}
		if _, err := os.Lstat(filepath.Join(runRoot, ".lock")); err != nil {
			t.Fatalf("transaction lock missing: %v", err)
		}
		requireNoPath(t, filepath.Join(repo.GitDir, "outflow"))

		got, err := Recover(ctx, repo, true)
		if err != nil || got.State != "restored" || got.Journal != journal {
			t.Fatalf("dry recovery = %+v, %v; want restored at %q", got, err, journal)
		}
		if _, err := os.Lstat(journal); err != nil {
			t.Fatalf("dry recovery changed the journal: %v", err)
		}
		got, err = Recover(ctx, repo, false)
		if err != nil || got.State != "restored" || got.Journal != journal {
			t.Fatalf("real recovery = %+v, %v; want restored at %q", got, err, journal)
		}
		requireNoPath(t, journal)
		requireNoPath(t, dir)
	})

	t.Run("linked_worktree_uses_distinct_per_worktree_outflow", func(t *testing.T) {
		mainRoot, mainRepo := testRepo(t)
		writeTestFile(t, mainRoot, "a.txt", "base\n")
		stage(t, mainRepo, "a.txt")
		runGit(t, mainRepo, "commit", "-m", "base")
		linkedRoot := filepath.Join(t.TempDir(), "linked")
		runMetadataGit(t, mainRoot, "worktree", "add", "--quiet", "-b", "linked-branch", linkedRoot)
		linkedRepo, err := gitx.Discover(ctx, linkedRoot)
		if err != nil {
			t.Fatal(err)
		}
		if sameFileOrPath(linkedRepo.GitDir, mainRepo.GitDir) {
			t.Fatalf("linked worktree shares GitDir %q", linkedRepo.GitDir)
		}
		writeTestFile(t, linkedRoot, "a.txt", "linked\n")
		stage(t, linkedRepo, "a.txt")
		writeMergeMetadataContents(t, mainRepo, map[string]string{
			"MERGE_HEAD": "main head\n",
			"MERGE_MSG":  "main msg\n",
			"MERGE_MODE": "main mode\n",
		})
		linkedContents := map[string]string{
			"MERGE_HEAD": "linked head\n",
			"MERGE_MSG":  "linked msg\n",
			"MERGE_MODE": "linked mode\n",
		}
		linkedMerges := writeMergeMetadataContents(t, linkedRepo, linkedContents)
		tx, err := Begin(ctx, linkedRepo, "linked-transaction")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(tx.Original.Merge, linkedMerges) {
			t.Fatalf("linked merge checkpoint = %#v, want linked worktree metadata %#v", tx.Original.Merge, linkedMerges)
		}
		if err := os.WriteFile(filepath.Join(mainRepo.GitDir, "MERGE_MSG"), []byte("main changed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := tx.checkProtected(ctx, tx.Original); err != nil {
			t.Fatalf("main worktree merge drift changed linked protection: %v", err)
		}
		if err := os.WriteFile(filepath.Join(linkedRepo.GitDir, "MERGE_MODE"), []byte("linked changed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		requireRecovery(t, tx.checkProtected(ctx, tx.Original), "merge metadata changed outside the transaction")
		if err := os.WriteFile(filepath.Join(linkedRepo.GitDir, "MERGE_MODE"), []byte(linkedContents["MERGE_MODE"]), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := tx.Close(); err != nil {
			t.Fatal(err)
		}
		runRoot := filepath.Join(linkedRepo.GitDir, ".outflow", "run-on-staged")
		journal := filepath.Join(runRoot, "journal.json")
		if tx.journalPath != journal {
			t.Fatalf("linked journal = %q, want %q", tx.journalPath, journal)
		}
		if _, err := os.Lstat(filepath.Join(runRoot, ".lock")); err != nil {
			t.Fatalf("linked transaction lock missing: %v", err)
		}
		requireNoPath(t, filepath.Join(mainRepo.GitDir, ".outflow", "run-on-staged", "journal.json"))

		got, err := Recover(ctx, linkedRepo, true)
		if err != nil || got.State != "restored" || got.Journal != journal {
			t.Fatalf("linked dry recovery = %+v, %v; want restored at %q", got, err, journal)
		}
		before := fileBytes(t, journal)
		err = PostCommit(ctx, linkedRepo, "", postCommitAllow)
		if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "not a verified path-limited handoff") {
			t.Fatalf("PostCommit linked lookup = %v, want refusal from the linked journal", err)
		}
		if !bytes.Equal(before, fileBytes(t, journal)) {
			t.Fatal("PostCommit lookup changed the linked journal")
		}
		got, err = Recover(ctx, linkedRepo, false)
		if err != nil || got.State != "restored" || got.Journal != journal {
			t.Fatalf("linked real recovery = %+v, %v; want restored at %q", got, err, journal)
		}
		requireNoPath(t, journal)
		requireNoPath(t, filepath.Join(mainRepo.GitDir, ".outflow"))
	})

	t.Run("begin_refuses_existing_journal_and_preserves_it", func(t *testing.T) {
		_, repo := testRepo(t)
		runRoot := filepath.Join(repo.GitDir, ".outflow", "run-on-staged")
		journal := filepath.Join(runRoot, "journal.json")
		if err := os.MkdirAll(runRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		evidence := []byte("existing journal\n")
		if err := os.WriteFile(journal, evidence, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Begin(ctx, repo, "blocked-journal"); !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("Begin with existing journal = %v, want ErrRecoveryRequired", err)
		}
		if got := fileBytes(t, journal); !bytes.Equal(got, evidence) {
			t.Fatalf("journal = %q, want unchanged", got)
		}
	})

	t.Run("begin_and_recover_refuse_stranded_transaction_and_preserve_it", func(t *testing.T) {
		_, repo := testRepo(t)
		txnRoot := filepath.Join(repo.GitDir, ".outflow", "run-on-staged", "txn")
		stranded := filepath.Join(txnRoot, "stranded-run")
		if err := os.MkdirAll(stranded, 0o700); err != nil {
			t.Fatal(err)
		}
		backup := filepath.Join(stranded, "index.backup")
		evidence := []byte("stranded evidence\n")
		if err := os.WriteFile(backup, evidence, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Begin(ctx, repo, "fresh-run"); !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "stranded entries") {
			t.Fatalf("Begin with stranded transaction = %v, want stranded refusal", err)
		}
		for _, dry := range []bool{true, false} {
			got, err := Recover(ctx, repo, dry)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "stranded entries") {
				t.Fatalf("Recover(dry=%t) with stranded transaction = %+v, %v", dry, got, err)
			}
		}
		if got := fileBytes(t, backup); !bytes.Equal(got, evidence) {
			t.Fatalf("stranded backup = %q, want unchanged", got)
		}
	})

	t.Run("empty_txn_directory_is_not_stranded", func(t *testing.T) {
		_, repo := testRepo(t)
		txnRoot := filepath.Join(repo.GitDir, ".outflow", "run-on-staged", "txn")
		if err := os.MkdirAll(txnRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		got, err := Recover(ctx, repo, true)
		if err != nil || got.State != "none" || got.Journal != "" {
			t.Fatalf("Recover with empty txn = %+v, %v; want none", got, err)
		}
		requireNoPath(t, filepath.Join(repo.GitDir, ".outflow", "run-on-staged", ".lock"))
		tx, err := Begin(ctx, repo, "after-empty-txn")
		if err != nil {
			t.Fatalf("Begin after empty txn = %v", err)
		}
		if err := tx.Close(); err != nil {
			t.Fatal(err)
		}
		if got, err := Recover(ctx, repo, false); err != nil || got.State != "restored" {
			t.Fatalf("Recover after Begin = %+v, %v", got, err)
		}
	})

	t.Run("refuses_unsafe_metadata_paths", func(t *testing.T) {
		requireSymlinks(t)
		_, repo := testRepo(t)
		outflowDir := filepath.Join(repo.GitDir, ".outflow")
		if err := os.MkdirAll(outflowDir, 0o700); err != nil {
			t.Fatal(err)
		}
		runRoot := filepath.Join(outflowDir, "run-on-staged")
		target := filepath.Join(t.TempDir(), "redirected")
		if err := os.MkdirAll(target, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, runRoot); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(runRoot) })
		if _, err := Begin(ctx, repo, "redirected-outflow"); !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("Begin through .outflow symlink = %v, want ErrRecoveryRequired", err)
		}
		if _, err := Recover(ctx, repo, true); !errors.Is(err, ErrRecoveryRequired) {
			t.Fatalf("Recover through .outflow symlink = %v, want ErrRecoveryRequired", err)
		}
		info, err := os.Lstat(runRoot)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("outflow symlink was changed: %v, %v", info, err)
		}

		_, repo = testRepo(t)
		journalDir := filepath.Join(repo.GitDir, ".outflow", "run-on-staged", "journal.json")
		if err := os.MkdirAll(journalDir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, dry := range []bool{true, false} {
			got, err := Recover(ctx, repo, dry)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" {
				t.Fatalf("Recover(dry=%t) with non-regular journal = %+v, %v", dry, got, err)
			}
		}
		info, err = os.Lstat(journalDir)
		if err != nil || !info.IsDir() {
			t.Fatalf("non-regular journal was changed: %v, %v", info, err)
		}
	})
}

func TestObserveTasksRefusesInTreeParentRedirect(t *testing.T) {
	t.Parallel()
	requireSymlinks(t)
	ctx := context.Background()
	root, repo := testRepo(t)
	paths := []string{"matched/a.txt"}
	writeTestFile(t, root, paths[0], "original\n")
	writeTestFile(t, root, "foreign/a.txt", "foreign\n")
	stage(t, repo, paths[0])
	tx, err := Begin(ctx, repo, "redirected-worktree")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if err := tx.Prepare(ctx, paths); err != nil {
		t.Fatal(err)
	}
	if err := tx.IsolateUnstaged(ctx, paths); err != nil {
		t.Fatal(err)
	}
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(root, "matched")
	if err := os.Rename(parent, filepath.Join(root, "original")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("foreign", parent); err != nil {
		t.Fatal(err)
	}
	if err := tx.ObserveTasks(ctx); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("ObserveTasks = %v, want refusal of an in-worktree redirect", err)
	}
	if got := readTestFile(t, root, "foreign/a.txt"); got != "foreign\n" {
		t.Fatalf("unmatched path changed: %q", got)
	}
}
