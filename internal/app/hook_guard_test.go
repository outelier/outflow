package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
	"github.com/outelier/outflow/internal/config"
	"github.com/outelier/outflow/internal/hooks"
	"github.com/outelier/outflow/internal/runonstaged/txn"
)

// appHookBinary is an absolute path used only to render owned hook wrappers.
// The install path never executes it, so a disposable file is sufficient.
func appHookBinary(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outflow")
	if err := os.WriteFile(path, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func installAppHooks(t *testing.T, repo gitx.Repository, names ...string) {
	t.Helper()
	if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), names, appHookBinary(t), false); err != nil {
		t.Fatal(err)
	}
}

func installAppCleanup(t *testing.T, repo gitx.Repository) {
	t.Helper()
	if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit"}, appHookBinary(t), true); err != nil {
		t.Fatal(err)
	}
}

func writeForeignPostCommit(t *testing.T, repo gitx.Repository) {
	t.Helper()
	dir := filepath.Join(repo.GitDir, "hooks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, hooks.PostCommitHook), []byte("foreign\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// prepareTemporaryCommitIndex creates Git's effective temporary index and the
// owned pre-commit marker. Git writes a real, valid index at the .lock-spelled
// path, so read-only discovery can consume it.
func prepareTemporaryCommitIndex(t *testing.T, repo gitx.Repository) {
	t.Helper()
	path := filepath.Join(repo.GitDir, "next-index-1.lock")
	t.Setenv("OUTFLOW_INTERNAL_PRE_COMMIT", "1")
	t.Setenv("GIT_INDEX_FILE", path)
	cmd := exec.Command("git", "-C", repo.Root, "read-tree", "--empty")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create temporary commit index: %v\n%s", err, output)
	}
}

func writePostCommitJournal(t *testing.T, repo gitx.Repository) {
	t.Helper()
	dir := filepath.Join(repo.GitDir, ".outflow", "run-on-staged")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "journal.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeMissingDiagnosticsPostCommitJournal writes a structurally valid handoff
// journal whose missing PID and start time must be refused without writes.
func writeMissingDiagnosticsPostCommitJournal(t *testing.T, repo gitx.Repository) string {
	t.Helper()
	runDir := filepath.Join(repo.GitDir, ".outflow", "run-on-staged")
	dir := filepath.Join(runDir, "txn", "missing-diagnostics")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	journal := txn.Journal{
		SchemaVersion:  txn.JournalSchemaVersion,
		ID:             "missing-diagnostics",
		Phase:          txn.PhaseAwaitingPostCommit,
		Dir:            dir,
		Root:           repo.Root,
		IndexRole:      txn.IndexTemporaryCommit,
		ParentPrepared: true,
		Files:          []string{},
	}
	encoded, err := json.MarshalIndent(journal, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(runDir, "journal.json")
	if err := os.WriteFile(path, append(encoded, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func recoveryRepository(t *testing.T) (string, gitx.Repository) {
	t.Helper()
	dir := initRepository(t)
	repo, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, repo
}

func TestRunOnStagedRejectsUnownedTemporaryCommitIndex(t *testing.T) {
	dir, repo := recoveryRepository(t)
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\n")
	t.Setenv("GIT_INDEX_FILE", filepath.Join(repo.GitDir, "next-index-1.lock"))
	t.Setenv("OUTFLOW_INTERNAL_PRE_COMMIT", "")

	result := runCLI(t, dir, configPath, "run-on-staged")
	if result.code != cli.ExitRecovery {
		t.Fatalf("exit = %d, want %d (%s)", result.code, cli.ExitRecovery, result.err)
	}
	if !strings.Contains(result.err, "temporary or lock file") {
		t.Fatalf("stderr = %q", result.err)
	}
}

func TestRunOnStagedDryRunSkipsPathLimitedHookCheck(t *testing.T) {
	dir, repo := recoveryRepository(t)
	prepareTemporaryCommitIndex(t, repo)
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\n")

	result := runCLI(t, dir, configPath, "--dry-run", "run-on-staged")
	if result.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	if !strings.Contains(result.out, "files: 0") {
		t.Fatalf("stdout = %q", result.out)
	}
}

func TestPathLimitedHookRegistryContention(t *testing.T) {
	dir, repo := recoveryRepository(t)
	writeRepoFile(t, dir, "a.txt", "base\n")
	runGit(t, dir, "add", "--", "a.txt")
	writeRepoFile(t, dir, "a.txt", "unstaged\n")
	prepareTemporaryCommitIndex(t, repo)
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\n")
	indexPath := repositoryGitPath(t, dir, "index")
	indexBefore, indexPresent, _ := readFileIfExists(t, indexPath)
	tempIndex := filepath.Join(repo.GitDir, "next-index-1.lock")
	tempBefore, tempPresent, _ := readFileIfExists(t, tempIndex)
	worktree := filepath.Join(dir, "a.txt")
	worktreeBefore, worktreePresent, _ := readFileIfExists(t, worktree)
	journal := repositoryGitPath(t, dir, ".outflow/run-on-staged/journal.json")
	journalBefore, journalPresent, _ := readFileIfExists(t, journal)
	lockPath := filepath.Join(repo.GitDir, ".outflow", ".lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	holder := holdTestLock(t, lockPath, "outflow hooks")
	binary := buildSelfBinary(t)
	code, stdout, stderr := runOutflowBinary(t, binary, dir, "--config", configPath, "--json", "run-on-staged")
	assertLockContentionResult(t, code, stdout, stderr, holder.pid, "outflow hooks", lockHeldEnvelope)
	assertUnchanged(t, indexPath, indexBefore, indexPresent)
	assertUnchanged(t, tempIndex, tempBefore, tempPresent)
	assertUnchanged(t, worktree, worktreeBefore, worktreePresent)
	assertUnchanged(t, journal, journalBefore, journalPresent)
}

func TestNativePostCommitContention(t *testing.T) {
	t.Run("initial registry inspection", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		installAppCleanup(t, repo)
		lockPath := filepath.Join(repo.GitDir, ".outflow", ".lock")
		if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
			t.Fatal(err)
		}
		holder := holdTestLock(t, lockPath, "outflow hooks")
		code, out, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitLock || out != "" {
			t.Fatalf("exit = %d stdout = %q stderr = %q", code, out, errOut)
		}
		for _, part := range []string{"pid=" + strconv.Itoa(holder.pid), `command="outflow hooks"`, "started_at=", "hostname="} {
			if !strings.Contains(errOut, part) {
				t.Fatalf("stderr = %q, want holder detail %q", errOut, part)
			}
		}
		if strings.Contains(strings.ToLower(errOut), "recovery required") {
			t.Fatalf("stderr = %q, reported misleading recovery wording", errOut)
		}
	})
	t.Run("transaction lease", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		installAppCleanup(t, repo)
		writePostCommitJournal(t, repo)
		journal := filepath.Join(repo.GitDir, ".outflow", "run-on-staged", "journal.json")
		before := mustRead(t, journal)
		lockPath := repositoryGitPath(t, dir, ".outflow/run-on-staged/.lock")
		if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
			t.Fatal(err)
		}
		holder := holdTestLock(t, lockPath, "outflow run-on-staged")
		code, out, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitLock || out != "" {
			t.Fatalf("exit = %d stdout = %q stderr = %q", code, out, errOut)
		}
		for _, part := range []string{"pid=" + strconv.Itoa(holder.pid), `command="outflow run-on-staged"`, "started_at=", "hostname="} {
			if !strings.Contains(errOut, part) {
				t.Fatalf("stderr = %q, want holder detail %q", errOut, part)
			}
		}
		if strings.Contains(errOut, "preserved transaction data") || strings.Contains(strings.ToLower(errOut), "recovery required") {
			t.Fatalf("stderr = %q, reported misleading recovery wording", errOut)
		}
		if data, err := os.ReadFile(journal); err != nil || !bytes.Equal(data, before) {
			t.Fatalf("journal changed under contention: %q %v", data, err)
		}
	})
	t.Run("cleanup ownership recheck through native dispatch", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		writeRepoFile(t, dir, "a.txt", "base\n")
		runGit(t, dir, "add", "--", "a.txt")
		marker := filepath.Join(t.TempDir(), "configured-post-commit")
		t.Setenv("OUTFLOW_POST_MARKER", marker)
		writeConfig(t, dir, fmt.Sprintf("version: 1\nhooks:\n  post-commit:\n    - %s\n", markerCommand(t)))
		if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit", "post-commit"}, appHookBinary(t), true); err != nil {
			t.Fatal(err)
		}
		writePostCommitJournal(t, repo)
		journal := filepath.Join(repo.GitDir, ".outflow", "run-on-staged", "journal.json")
		journalBefore, journalPresent, _ := readFileIfExists(t, journal)
		indexPath := repo.IndexPath
		indexBefore, indexPresent, _ := readFileIfExists(t, indexPath)
		worktree := filepath.Join(dir, "a.txt")
		worktreeBefore, worktreePresent, _ := readFileIfExists(t, worktree)
		trigger := filepath.Join(t.TempDir(), "git-trigger")
		continuePath := filepath.Join(t.TempDir(), "git-continue")
		installAppFakeGit(t, trigger, continuePath)
		t.Chdir(dir)
		t.Setenv("OUTFLOW_SKIP_HOOKS", "0")
		type outcome struct {
			code   int
			out    string
			errOut string
		}
		done := make(chan outcome, 1)
		go func() {
			var out, errOut bytes.Buffer
			code := New("devel").(*App).runInstalledHook(context.Background(), hooks.PostCommitHook, nil, cli.Streams{
				In:  strings.NewReader(""),
				Out: &out,
				Err: &errOut,
			})
			done <- outcome{code: code, out: out.String(), errOut: errOut.String()}
		}()
		waitForFile(t, trigger)
		lockPath := filepath.Join(repo.GitDir, ".outflow", ".lock")
		holder := holdTestLock(t, lockPath, "outflow hooks")
		if err := os.WriteFile(continuePath, []byte("continue\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		result := <-done
		if result.code != cli.ExitLock || result.out != "" {
			t.Fatalf("exit = %d stdout = %q stderr = %q", result.code, result.out, result.errOut)
		}
		for _, part := range []string{"pid=" + strconv.Itoa(holder.pid), `command="outflow hooks"`, "started_at=", "hostname="} {
			if !strings.Contains(result.errOut, part) {
				t.Fatalf("stderr = %q, want holder detail %q", result.errOut, part)
			}
		}
		if strings.Contains(result.errOut, "preserved transaction data") || strings.Contains(strings.ToLower(result.errOut), "recovery required") {
			t.Fatalf("stderr = %q, reported misleading recovery wording", result.errOut)
		}
		assertUnchanged(t, journal, journalBefore, journalPresent)
		assertUnchanged(t, indexPath, indexBefore, indexPresent)
		assertUnchanged(t, worktree, worktreeBefore, worktreePresent)
		if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("configured post-commit command ran despite cleanup contention: %v", err)
		}
	})
	t.Run("configured post-commit runs after cleanup succeeds", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		marker := filepath.Join(t.TempDir(), "configured-post-commit")
		t.Setenv("OUTFLOW_POST_MARKER", marker)
		writeConfig(t, dir, fmt.Sprintf("version: 1\nhooks:\n  post-commit:\n    - %s\n", markerCommand(t)))
		if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit", "post-commit"}, appHookBinary(t), true); err != nil {
			t.Fatal(err)
		}
		code, _, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitOK {
			t.Fatalf("exit = %d stderr = %q", code, errOut)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("configured post-commit command did not run: %v", err)
		}
	})
	t.Run("cleanup ownership recheck callback sentinels", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		installAppCleanup(t, repo)
		writePostCommitJournal(t, repo)
		lockPath := filepath.Join(repo.GitDir, ".outflow", ".lock")
		if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
			t.Fatal(err)
		}
		holder := holdTestLock(t, lockPath, "outflow hooks")
		app := New("devel").(*App)
		store := hooks.Store{Repo: &repo}
		err := txn.PostCommit(t.Context(), repo, "", func() error {
			return app.verifyPostCommitCleanup(t.Context(), store)
		})
		if !errors.Is(err, lockx.ErrHeld) || errors.Is(err, txn.ErrRecoveryRequired) {
			t.Fatalf("PostCommit error = %v, want direct lock contention without recovery semantics", err)
		}
		if strings.Contains(strings.ToLower(err.Error()), "recovery required") {
			t.Fatalf("PostCommit error = %q, reported misleading recovery wording", err)
		}
		var errOut bytes.Buffer
		code := installedPostCommitFailure(cli.Streams{Err: &errOut}, err)
		if code != cli.ExitLock {
			t.Fatalf("exit = %d, want %d", code, cli.ExitLock)
		}
		for _, part := range []string{"pid=" + strconv.Itoa(holder.pid), `command="outflow hooks"`, "started_at=", "hostname="} {
			if !strings.Contains(errOut.String(), part) {
				t.Fatalf("stderr = %q, want holder detail %q", errOut.String(), part)
			}
		}
	})
}

func TestRunOnStagedRequiresOwnedPathLimitedHooks(t *testing.T) {
	dir, repo := recoveryRepository(t)
	prepareTemporaryCommitIndex(t, repo)
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\n")

	result := runCLI(t, dir, configPath, "run-on-staged")
	if result.code != cli.ExitRecovery {
		t.Fatalf("exit = %d, want %d (%s)", result.code, cli.ExitRecovery, result.err)
	}
	if !strings.Contains(result.err, "owned pre-commit and post-commit") {
		t.Fatalf("stderr = %q", result.err)
	}

	t.Run("held hook-store lease exits lock", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		prepareTemporaryCommitIndex(t, repo)
		lockPath := filepath.Join(repo.GitDir, ".outflow", ".lock")
		if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
			t.Fatal(err)
		}
		holdTestLock(t, lockPath, "outflow hooks")
		configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\n")

		result := runCLI(t, dir, configPath, "run-on-staged")
		if result.code != cli.ExitLock {
			t.Fatalf("exit = %d, want %d (%s)", result.code, cli.ExitLock, result.err)
		}
	})
}

func TestRequirePathLimitedHooksDecisionCoverage(t *testing.T) {
	t.Run("no owned hooks fails", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		if err := requirePathLimitedHooks(t.Context(), repo); err == nil {
			t.Fatal("requirePathLimitedHooks accepted a repository without owned hooks")
		}
	})

	t.Run("owned pre-commit and pre-push without companion fails", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		installAppHooks(t, repo, "pre-commit", "pre-push")
		if err := requirePathLimitedHooks(t.Context(), repo); err == nil || !strings.Contains(err.Error(), "owned pre-commit and post-commit") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("foreign post-commit fails", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		writeForeignPostCommit(t, repo)
		installAppHooks(t, repo, "pre-commit")
		if err := requirePathLimitedHooks(t.Context(), repo); err == nil || !strings.Contains(err.Error(), "owned pre-commit and post-commit") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("owned configured-only post-commit fails", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		installAppHooks(t, repo, "pre-commit", hooks.PostCommitHook)
		if err := requirePathLimitedHooks(t.Context(), repo); err == nil || !strings.Contains(err.Error(), "owned pre-commit and post-commit") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("dual-owned hooks succeed", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		installAppCleanup(t, repo)
		if err := requirePathLimitedHooks(t.Context(), repo); err != nil {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("held registry lease surfaces store error", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		if err := os.MkdirAll(filepath.Join(repo.GitDir, ".outflow"), 0o700); err != nil {
			t.Fatal(err)
		}
		lease, err := lockx.Acquire(filepath.Join(repo.GitDir, ".outflow", ".lock"), "outflow hooks")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lease.Close() }()
		if err := requirePathLimitedHooks(t.Context(), repo); !errors.Is(err, lockx.ErrHeld) {
			t.Fatalf("error = %v, want lockx.ErrHeld", err)
		}
	})

}

func TestVerifyPostCommitCleanupOwnership(t *testing.T) {
	app := New("devel").(*App)

	t.Run("unreadable registry", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		writeBrokenHookRegistry(t, repo)
		store := hooks.Store{Repo: &repo}
		if err := app.verifyPostCommitCleanup(t.Context(), store); err == nil {
			t.Fatal("verify accepted an unreadable registry")
		}
	})

	t.Run("ownership changed after handoff", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		installAppCleanup(t, repo)
		if err := os.Remove(filepath.Join(repo.GitDir, "hooks", hooks.PostCommitHook)); err != nil {
			t.Fatal(err)
		}
		store := hooks.Store{Repo: &repo}
		if err := app.verifyPostCommitCleanup(t.Context(), store); err == nil || !strings.Contains(err.Error(), "ownership changed") {
			t.Fatalf("error = %v, want the ownership-change refusal", err)
		}
	})

	t.Run("configured-only wrapper is not cleanup-authorized", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		installAppHooks(t, repo, hooks.PostCommitHook)
		store := hooks.Store{Repo: &repo}
		if err := app.verifyPostCommitCleanup(t.Context(), store); err == nil || !strings.Contains(err.Error(), "ownership changed") {
			t.Fatalf("error = %v, want the ownership-change refusal", err)
		}
	})

	t.Run("owned internal wrapper", func(t *testing.T) {
		_, repo := recoveryRepository(t)
		installAppCleanup(t, repo)
		store := hooks.Store{Repo: &repo}
		if err := app.verifyPostCommitCleanup(t.Context(), store); err != nil {
			t.Fatalf("error = %v", err)
		}
	})
}

func writeBrokenHookRegistry(t *testing.T, repo gitx.Repository) {
	t.Helper()
	dir := filepath.Join(repo.GitDir, ".outflow")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hooks.json"), []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func runNativePostCommitHook(t *testing.T, dir string) (int, string, string) {
	t.Helper()
	t.Chdir(dir)
	t.Setenv("OUTFLOW_SKIP_HOOKS", "0")
	var out, errOut bytes.Buffer
	code := New("devel").(*App).runInstalledHook(t.Context(), hooks.PostCommitHook, nil, cli.Streams{
		In:  strings.NewReader(""),
		Out: &out,
		Err: &errOut,
	})
	return code, out.String(), errOut.String()
}

func runCustomNativePostCommitHook(t *testing.T, dir string, configure func(*App)) (int, string, string) {
	t.Helper()
	t.Chdir(dir)
	t.Setenv("OUTFLOW_SKIP_HOOKS", "0")
	a := New("devel").(*App)
	if configure != nil {
		configure(a)
	}
	var out, errOut bytes.Buffer
	code := a.runInstalledHook(t.Context(), hooks.PostCommitHook, nil, cli.Streams{
		In:  strings.NewReader(""),
		Out: &out,
		Err: &errOut,
	})
	return code, out.String(), errOut.String()
}

func TestSkipHooksNativePostCommitBypassAndManualRun(t *testing.T) {
	t.Run("native post-commit bypasses cleanup and configured commands", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		marker := filepath.Join(t.TempDir(), "configured-post-commit")
		writeConfig(t, dir, fmt.Sprintf("version: 1\nhooks:\n  post-commit:\n    - %s\n", pathLimitedHelperCommand(t, "marker", marker)))
		if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit", hooks.PostCommitHook}, appHookBinary(t), true); err != nil {
			t.Fatal(err)
		}
		writePostCommitJournal(t, repo)
		journal := filepath.Join(repo.GitDir, ".outflow", "run-on-staged", "journal.json")
		before := mustRead(t, journal)

		t.Chdir(dir)
		t.Setenv("OUTFLOW_SKIP_HOOKS", "1")
		var out, errOut bytes.Buffer
		code := New("devel").(*App).runInstalledHook(t.Context(), hooks.PostCommitHook, nil, cli.Streams{Out: &out, Err: &errOut})
		if code != cli.ExitOK || out.Len() != 0 || errOut.Len() != 0 {
			t.Fatalf("exit = %d stdout = %q stderr = %q, want a silent successful bypass", code, out.String(), errOut.String())
		}
		assertUnchanged(t, journal, before, true)
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("configured post-commit ran despite skip: %v", err)
		}
	})

	t.Run("manual post-commit ignores skip and never cleans up", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		marker := filepath.Join(t.TempDir(), "configured-post-commit")
		configPath := writeConfig(t, dir, fmt.Sprintf("version: 1\nhooks:\n  post-commit:\n    - %s\n", pathLimitedHelperCommand(t, "marker", marker)))
		writePostCommitJournal(t, repo)
		journal := filepath.Join(repo.GitDir, ".outflow", "run-on-staged", "journal.json")
		before := mustRead(t, journal)

		t.Setenv("OUTFLOW_SKIP_HOOKS", "1")
		code, out, errOut := runHookCLI(t, New("devel").(*App), dir, configPath, nil, "hooks", "run", "post-commit")
		if code != cli.ExitOK || out != "" {
			t.Fatalf("exit = %d stdout = %q stderr = %q", code, out, errOut)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("configured post-commit did not run: %v", err)
		}
		assertUnchanged(t, journal, before, true)
	})
}

func configuredPostCommitRepository(t *testing.T, dir string) gitx.Repository {
	t.Helper()
	repo, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OUTFLOW_POST_MARKER", filepath.Join(t.TempDir(), "configured-post-commit"))
	writeConfig(t, dir, fmt.Sprintf("version: 1\nhooks:\n  post-commit:\n    - %s\n", markerCommand(t)))
	installAppHooks(t, repo, hooks.PostCommitHook)
	return repo
}

// writeValidPostCommitHandoff builds a verified path-limited commit whose
// destination index still holds the known unformatted pre-task entry.
func writeValidPostCommitHandoff(t *testing.T, dir string, repo gitx.Repository) {
	t.Helper()
	writeRepoFile(t, dir, "a.txt", "base\n")
	runGit(t, dir, "add", "--", "a.txt")
	runGit(t, dir, "commit", "-m", "base")
	parent := strings.TrimSpace(runGitOutput(t, dir, "rev-parse", "--verify", "HEAD"))
	branch := strings.TrimSpace(runGitOutput(t, dir, "symbolic-ref", "--quiet", "--short", "HEAD"))
	if branch == "" {
		t.Fatal("fixture HEAD is not on a branch")
	}

	writeRepoFile(t, dir, "a.txt", "staged a\n")
	runGit(t, dir, "add", "--", "a.txt")
	staged := strings.Fields(runGitOutput(t, dir, "ls-files", "-s", "--", "a.txt"))
	if len(staged) < 2 {
		t.Fatalf("ls-files a.txt = %q", staged)
	}
	unformatted := staged[1]

	writeRepoFile(t, dir, "a.txt", "formatted a\n")
	formatted := strings.TrimSpace(runGitOutput(t, dir, "hash-object", "-w", "--", "a.txt"))

	data := mustRead(t, repo.IndexPath)
	tempIndex := filepath.Join(t.TempDir(), "commit-index")
	if err := os.WriteFile(tempIndex, data, 0o600); err != nil {
		t.Fatal(err)
	}
	runTempIndex := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+tempIndex)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
		return string(output)
	}
	runTempIndex("update-index", "--add", "--cacheinfo", "100644,"+formatted+",a.txt")
	tree := strings.TrimSpace(runTempIndex("write-tree"))
	commit := strings.TrimSpace(runGitOutput(t, dir, "commit-tree", "-p", parent, "-m", "path-limited", tree))
	runGit(t, dir, "update-ref", "refs/heads/"+branch, commit, parent)

	runRoot := repositoryGitPath(t, dir, ".outflow/run-on-staged")
	const id = "post-commit-regression"
	txnDir := filepath.Join(runRoot, "txn", id)
	if err := os.MkdirAll(txnDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(txnDir, "index.backup"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	temporaryIndex := filepath.Join(repo.GitDir, fmt.Sprintf("next-index-%d.lock", os.Getpid()))
	journal := txn.Journal{
		SchemaVersion:  txn.JournalSchemaVersion,
		ID:             id,
		PID:            os.Getpid(),
		Phase:          txn.PhaseAwaitingPostCommit,
		StartedAt:      time.Now().UTC(),
		Dir:            txnDir,
		Root:           repo.Root,
		IndexRole:      txn.IndexTemporaryCommit,
		ParentPrepared: true,
		CommitTree:     tree,
		Original: txn.Checkpoint{
			Head:       parent,
			Branch:     branch,
			IndexPath:  temporaryIndex,
			Worktree:   map[string]string{},
			Merge:      map[string]string{},
			OIDs:       map[string]string{"a.txt": unformatted},
			IndexModes: map[string]string{"a.txt": "100644"},
		},
		Verified: &txn.Checkpoint{
			Head:       commit,
			Branch:     branch,
			IndexPath:  repo.IndexPath,
			Worktree:   map[string]string{},
			Merge:      map[string]string{},
			OIDs:       map[string]string{"a.txt": formatted},
			IndexModes: map[string]string{"a.txt": "100644"},
		},
		Files: []string{"a.txt"},
	}
	intended := *journal.Verified
	journal.Intended = &intended
	encoded, err := json.MarshalIndent(journal, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runRoot, "journal.json"), append(encoded, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestInProcessNativePostCommitBothRolesCleansHandoffBeforeConfigFailure(t *testing.T) {
	cases := []struct {
		name    string
		config  string
		wantErr string
	}{
		{"invalid configuration", "not: [valid\n", "configuration error"},
		{"post-commit absent", "version: 1\nhooks: {}\n", "not configured"},
		{"missing configuration file", "", "configuration error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, repo := recoveryRepository(t)
			marker := filepath.Join(t.TempDir(), "configured-post-commit")
			t.Setenv("OUTFLOW_POST_MARKER", marker)
			writeValidPostCommitHandoff(t, dir, repo)
			store := hooks.Store{Repo: &repo}
			if _, err := store.Install(t.Context(), []string{"pre-commit", hooks.PostCommitHook}, appHookBinary(t), true); err != nil {
				t.Fatal(err)
			}
			status, err := store.Inspect(t.Context(), hooks.PostCommitHook)
			if err != nil || !status.Owned || !status.Configured || !status.Internal {
				t.Fatalf("post-commit status = %#v, error = %v, want owned configured internal wrapper", status, err)
			}
			if tc.config == "" {
				if _, err := os.Lstat(filepath.Join(dir, "outflow.yaml")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("missing-configuration case unexpectedly has outflow.yaml: %v", err)
				}
			} else {
				writeConfig(t, dir, tc.config)
			}
			t.Setenv("GIT_INDEX_FILE", repo.IndexPath)

			code, out, errOut := runNativePostCommitHook(t, dir)
			if code != cli.ExitUsage || out != "" || !strings.Contains(errOut, tc.wantErr) {
				t.Fatalf("exit = %d stdout = %q stderr = %q, want exit %d with %q", code, out, errOut, cli.ExitUsage, tc.wantErr)
			}
			runRoot := repositoryGitPath(t, dir, ".outflow/run-on-staged")
			if _, err := os.Lstat(filepath.Join(runRoot, "journal.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("journal remains after cleanup: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(runRoot, "txn", "post-commit-regression")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("transaction directory remains after cleanup: %v", err)
			}
			if got := runGitOutput(t, dir, "show", ":a.txt"); got != "formatted a\n" {
				t.Fatalf("destination index a.txt = %q, want cleanup reconciliation", got)
			}
			if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("configured post-commit command ran despite config failure: %v", err)
			}
		})
	}
}

func TestNativePostCommitGuards(t *testing.T) {
	t.Run("unowned hook refuses cleanup", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		writePostCommitJournal(t, repo)
		journal := filepath.Join(repo.GitDir, ".outflow", "run-on-staged", "journal.json")
		before := mustRead(t, journal)

		code, out, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitError {
			t.Fatalf("exit = %d, want %d (%s)", code, cli.ExitError, errOut)
		}
		if !strings.Contains(errOut, "not owned by outflow") {
			t.Fatalf("stderr = %q", errOut)
		}
		if out != "" {
			t.Fatalf("stdout = %q", out)
		}
		assertUnchanged(t, journal, before, true)
	})

	t.Run("configured-only post-commit does not reconcile", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		marker := filepath.Join(t.TempDir(), "configured-post-commit")
		t.Setenv("OUTFLOW_POST_MARKER", marker)
		writeConfig(t, dir, fmt.Sprintf("version: 1\nhooks:\n  post-commit:\n    - %s\n", markerCommand(t)))
		if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), []string{"post-commit"}, appHookBinary(t), false); err != nil {
			t.Fatal(err)
		}
		writePostCommitJournal(t, repo)
		journal := filepath.Join(repo.GitDir, ".outflow", "run-on-staged", "journal.json")
		before := mustRead(t, journal)

		code, _, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitOK {
			t.Fatalf("exit = %d, want 0 (%s)", code, errOut)
		}
		assertUnchanged(t, journal, before, true)
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("configured command did not run: %v", err)
		}
	})

	t.Run("owned cleanup refuses an unsafe journal with recovery", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit"}, appHookBinary(t), true); err != nil {
			t.Fatal(err)
		}
		writePostCommitJournal(t, repo)
		journal := filepath.Join(repo.GitDir, ".outflow", "run-on-staged", "journal.json")
		before := mustRead(t, journal)

		code, _, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitRecovery {
			t.Fatalf("exit = %d, want %d (%s)", code, cli.ExitRecovery, errOut)
		}
		assertUnchanged(t, journal, before, true)
	})

	t.Run("owned cleanup refuses journal lacking transaction diagnostics", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit"}, appHookBinary(t), true); err != nil {
			t.Fatal(err)
		}
		journal := writeMissingDiagnosticsPostCommitJournal(t, repo)
		before := mustRead(t, journal)

		code, out, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitRecovery || out != "" {
			t.Fatalf("exit = %d stdout = %q stderr = %q", code, out, errOut)
		}
		if !strings.Contains(errOut, "lacks transaction diagnostics") {
			t.Fatalf("stderr = %q, want transaction diagnostics refusal", errOut)
		}
		assertUnchanged(t, journal, before, true)
	})

	t.Run("cleanup failure without a stderr stream", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit"}, appHookBinary(t), true); err != nil {
			t.Fatal(err)
		}
		writePostCommitJournal(t, repo)
		t.Chdir(dir)
		t.Setenv("OUTFLOW_SKIP_HOOKS", "0")
		code := New("devel").(*App).runInstalledHook(t.Context(), hooks.PostCommitHook, nil, cli.Streams{})
		if code != cli.ExitRecovery {
			t.Fatalf("exit = %d, want %d", code, cli.ExitRecovery)
		}
	})

	t.Run("internal-only post-commit is quiet without a handoff", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		if _, err := (hooks.Store{Repo: &repo}).Install(t.Context(), []string{"pre-commit"}, appHookBinary(t), true); err != nil {
			t.Fatal(err)
		}
		code, out, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitOK || out != "" || errOut != "" {
			t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, out, errOut)
		}
	})

	t.Run("inspection failure is operational", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		writeBrokenHookRegistry(t, repo)
		code, _, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitError || errOut == "" {
			t.Fatalf("exit = %d, stderr = %q", code, errOut)
		}
	})

	t.Run("held registry lease is lock", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		if err := os.MkdirAll(filepath.Join(repo.GitDir, ".outflow"), 0o700); err != nil {
			t.Fatal(err)
		}
		lease, err := lockx.Acquire(filepath.Join(repo.GitDir, ".outflow", ".lock"), "outflow hooks")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lease.Close() }()
		code, out, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitLock {
			t.Fatalf("exit = %d, want %d (%s)", code, cli.ExitLock, errOut)
		}
		if out != "" || !strings.Contains(errOut, "pid=") || !strings.Contains(errOut, `command="outflow hooks"`) {
			t.Fatalf("stdout = %q stderr = %q, want native diagnostics only", out, errOut)
		}
	})

	t.Run("unloadable configuration is usage", func(t *testing.T) {
		dir, _ := recoveryRepository(t)
		configuredPostCommitRepository(t, dir)
		writeConfig(t, dir, "not: [valid\n")
		code, _, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitUsage || !strings.Contains(errOut, "configuration error") {
			t.Fatalf("exit = %d, stderr = %q", code, errOut)
		}
	})

	t.Run("missing configured hook is usage", func(t *testing.T) {
		dir, _ := recoveryRepository(t)
		configuredPostCommitRepository(t, dir)
		writeConfig(t, dir, "version: 1\nhooks: {}\n")
		code, _, errOut := runNativePostCommitHook(t, dir)
		if code != cli.ExitUsage || !strings.Contains(errOut, "not configured") {
			t.Fatalf("exit = %d, stderr = %q", code, errOut)
		}
	})

	t.Run("self binary failure is operational", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		writeConfig(t, dir, "version: 1\nhooks:\n  post-commit:\n    - [outflow, run-on-staged]\n")
		installAppHooks(t, repo, hooks.PostCommitHook)
		failure := errors.New("executable unavailable")
		code, _, errOut := runCustomNativePostCommitHook(t, dir, func(a *App) {
			a.executable = func() (string, error) { return "", failure }
		})
		if code != cli.ExitError || !strings.Contains(errOut, "requires the running binary") {
			t.Fatalf("exit = %d, stderr = %q", code, errOut)
		}
	})

	t.Run("nil native dispatcher uses the shared dispatcher", func(t *testing.T) {
		dir, _ := recoveryRepository(t)
		configuredPostCommitRepository(t, dir)
		code, _, errOut := runCustomNativePostCommitHook(t, dir, func(a *App) { a.nativeDispatch = nil })
		if code != cli.ExitOK {
			t.Fatalf("exit = %d, stderr = %q", code, errOut)
		}
		if _, err := os.Stat(os.Getenv("OUTFLOW_POST_MARKER")); err != nil {
			t.Fatalf("configured command did not run: %v", err)
		}
	})

	t.Run("dispatch usage error is usage", func(t *testing.T) {
		dir, _ := recoveryRepository(t)
		configuredPostCommitRepository(t, dir)
		code, _, errOut := runCustomNativePostCommitHook(t, dir, func(a *App) {
			a.nativeDispatch = func(context.Context, config.Config, string, []string, string, cli.Streams) (int, error) {
				return 0, &cli.UsageError{Err: errors.New("bad protocol")}
			}
		})
		if code != cli.ExitUsage || !strings.Contains(errOut, "bad protocol") {
			t.Fatalf("exit = %d, stderr = %q", code, errOut)
		}
	})

	t.Run("dispatch operational error is failure", func(t *testing.T) {
		dir, _ := recoveryRepository(t)
		configuredPostCommitRepository(t, dir)
		code, _, errOut := runCustomNativePostCommitHook(t, dir, func(a *App) {
			a.nativeDispatch = func(context.Context, config.Config, string, []string, string, cli.Streams) (int, error) {
				return 0, errors.New("launch failed")
			}
		})
		if code != cli.ExitError || !strings.Contains(errOut, "launch failed") {
			t.Fatalf("exit = %d, stderr = %q", code, errOut)
		}
	})
}
