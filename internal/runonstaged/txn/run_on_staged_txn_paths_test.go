package txn

// These tests cover the reachable Begin, Prepare, Isolate, Restore, Rollback,
// HEAD, and admission paths that the transaction gate still reported uncovered.
// Every fixture is a disposable Git repository or temporary directory. The
// portable Git fixture is used only to make a single Git command fail or return
// malformed output; all other invocations delegate to the real Git. No journal,
// lock, or live repository state is replaced.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/outelier/core/execx"
)

// fakeGitAt installs the portable Git fixture to fail or answer only the Nth
// matched invocation. The counter is private to the test.
func fakeGitAt(t *testing.T, mode string, matcher fakeGitMatcher, count int, extra map[string]string) {
	t.Helper()
	env := map[string]string{
		fakeGitCountEnv:   strconv.Itoa(count),
		fakeGitCounterEnv: filepath.Join(t.TempDir(), "count"),
	}
	for key, value := range extra {
		env[key] = value
	}
	installFakeGit(t, mode, matcher, env)
}

// TestBeginRejectsResolvedMetadataEscape proves Begin revalidates the paths Git
// actually resolved. A journal path outside the physical Git directory is
// refused after the lease path and transaction path resolve normally, before
// any journal, transaction directory, backup, or index write.
func TestRunOnStagedRestagesPatternCharacterPathLiterally(t *testing.T) {
	ctx := context.Background()
	target, neighbor := "[a].txt", "a.txt"

	t.Run("transaction", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, target, "base target\n")
		writeTestFile(t, root, neighbor, "base neighbor\n")
		stage(t, repo, target, neighbor)
		runGit(t, repo, "commit", "-m", "base")
		writeTestFile(t, root, target, "staged target\n")
		writeTestFile(t, root, neighbor, "staged neighbor\n")
		stage(t, repo, target, neighbor)
		// A pathspec pattern for [a].txt would also match a.txt and sweep this
		// unrelated unstaged edit into the index.
		writeTestFile(t, root, neighbor, "unstaged neighbor\n")
		neighborEntry := runGit(t, repo, "--literal-pathspecs", "ls-files", "-z", "-s", "--", neighbor)

		tx, err := Begin(ctx, repo, "literal-pattern-transaction")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Close() })
		for _, step := range []func() error{
			func() error { return tx.Prepare(ctx, []string{target}) },
			func() error { return tx.StartTasks(ctx) },
			func() error {
				writeTestFile(t, root, target, "formatted target\n")
				return nil
			},
			func() error { return tx.ObserveTasks(ctx) },
			func() error { return tx.Restage(ctx, []string{target}) },
			func() error { return tx.RestoreUnstaged(ctx) },
			func() error { return tx.Verify(ctx, []string{target}) },
			func() error { return tx.Commit(ctx) },
		} {
			if err := step(); err != nil {
				t.Fatal(err)
			}
		}
		if got := indexContent(t, repo, target); got != "formatted target\n" {
			t.Fatalf("intended index content = %q, want formatted target", got)
		}
		if got := indexContent(t, repo, neighbor); got != "staged neighbor\n" {
			t.Fatalf("neighboring index content = %q, want staged neighbor", got)
		}
		if got := runGit(t, repo, "--literal-pathspecs", "ls-files", "-z", "-s", "--", neighbor); !bytes.Equal(got, neighborEntry) {
			t.Fatalf("neighboring staged entry changed: %q -> %q", neighborEntry, got)
		}
		if got := readTestFile(t, root, neighbor); got != "unstaged neighbor\n" {
			t.Fatalf("neighboring worktree = %q, want untouched unstaged bytes", got)
		}
	})

	t.Run("recovery", func(t *testing.T) {
		root, repo := testRepo(t)
		writeTestFile(t, root, target, "base target\n")
		writeTestFile(t, root, neighbor, "base neighbor\n")
		stage(t, repo, target, neighbor)
		runGit(t, repo, "commit", "-m", "base")
		writeTestFile(t, root, target, "staged target\n")
		writeTestFile(t, root, neighbor, "staged neighbor\n")
		stage(t, repo, target, neighbor)
		writeTestFile(t, root, neighbor, "unstaged neighbor\n")
		neighborEntry := runGit(t, repo, "--literal-pathspecs", "ls-files", "-z", "-s", "--", neighbor)

		tx, err := Begin(ctx, repo, "literal-pattern-recovery")
		if err != nil {
			t.Fatal(err)
		}
		for _, step := range []func() error{
			func() error { return tx.Prepare(ctx, []string{target}) },
			func() error { return tx.StartTasks(ctx) },
			func() error {
				writeTestFile(t, root, target, "formatted target\n")
				return nil
			},
			func() error { return tx.ObserveTasks(ctx) },
			func() error { return tx.Restage(ctx, []string{target}) },
		} {
			if err := step(); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Close(); err != nil {
			t.Fatal(err)
		}

		got, err := Recover(ctx, repo, false)
		if err != nil || got.State != "restored" {
			t.Fatalf("pattern-path recovery = %+v, %v; want restored", got, err)
		}
		if got := indexContent(t, repo, target); got != "staged target\n" {
			t.Fatalf("restored target index = %q, want original staged target", got)
		}
		if got := readTestFile(t, root, target); got != "staged target\n" {
			t.Fatalf("restored target worktree = %q, want original staged target", got)
		}
		if got := indexContent(t, repo, neighbor); got != "staged neighbor\n" {
			t.Fatalf("neighboring index content = %q, want unchanged staged neighbor", got)
		}
		if got := runGit(t, repo, "--literal-pathspecs", "ls-files", "-z", "-s", "--", neighbor); !bytes.Equal(got, neighborEntry) {
			t.Fatalf("neighboring staged entry changed during recovery: %q -> %q", neighborEntry, got)
		}
		if got := readTestFile(t, root, neighbor); got != "unstaged neighbor\n" {
			t.Fatalf("neighboring worktree = %q, want untouched unstaged bytes", got)
		}
	})

	t.Run("post_commit_reconciliation", func(t *testing.T) {
		f := newPostCommitInterruptionFixture(t, []string{target}, []string{neighbor})
		recordPostCommitPair(t, f, nil)
		neighborEntry := runGit(t, f.Repo, "--literal-pathspecs", "ls-files", "-z", "-s", "--", neighbor)
		neighborWorktree := readTestFile(t, f.Root, neighbor)

		got, err := Recover(ctx, f.Repo, false)
		if err != nil || got.State != "committed" {
			t.Fatalf("pattern-path post-commit recovery = %+v, %v; want committed", got, err)
		}
		if content := indexContent(t, f.Repo, target); content != "formatted "+target+"\n" {
			t.Fatalf("reconciled target index = %q, want formatted bytes", content)
		}
		if content := indexContent(t, f.Repo, neighbor); content != "staged "+neighbor+"\n" {
			t.Fatalf("neighboring index content = %q, want unchanged staged bytes", content)
		}
		if after := runGit(t, f.Repo, "--literal-pathspecs", "ls-files", "-z", "-s", "--", neighbor); !bytes.Equal(after, neighborEntry) {
			t.Fatalf("neighboring staged entry changed during reconciliation: %q -> %q", neighborEntry, after)
		}
		if got := readTestFile(t, f.Root, neighbor); got != neighborWorktree {
			t.Fatalf("neighboring worktree changed during reconciliation: %q -> %q", neighborWorktree, got)
		}
		requirePostCommitJournalRemoved(t, f)
	})
}

func TestBeginRejectsResolvedMetadataEscape(t *testing.T) {
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "original\n")
	stage(t, repo, "a.txt")
	journal := journalPath(t, repo)
	txnDir := filepath.Join(filepath.Dir(journal), "txn", "escaped-metadata")
	indexBefore := fileSHA(t, repo.IndexPath)

	outside := filepath.Join(t.TempDir(), "outside", "journal.json")
	installFakeGit(t, "bogus-oid",
		fakeGitCommand("rev-parse", "--path-format=absolute", "--git-path", ".outflow/run-on-staged/journal.json"),
		map[string]string{fakeGitOIDEnv: outside},
	)

	tx, err := Begin(context.Background(), repo, "escaped-metadata")
	if tx != nil {
		_ = tx.Close()
		t.Fatal("Begin returned a transaction for an escaped journal path")
	}
	requireRecovery(t, err, "escapes the physical Git directory")
	for _, path := range []string{journal, txnDir} {
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused Begin wrote %s: %v", path, statErr)
		}
	}
	if got := fileSHA(t, repo.IndexPath); got != indexBefore {
		t.Fatalf("refused Begin changed the effective index: %s -> %s", indexBefore, got)
	}
	if got := readTestFile(t, root, "a.txt"); got != "original\n" {
		t.Fatalf("refused Begin changed the worktree: %q", got)
	}
}

// TestPrepareGitEvidenceFailures covers the worktree snapshot, mode query, and
// matched-entry read failures in Prepare. Preparation has not mutated anything,
// so the deferred cleanup must remove the journal and transaction directory.
func TestPrepareGitEvidenceFailures(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name        string
		install     func(t *testing.T)
		want        string
		recover     bool
		skipWindows string
	}{
		{
			name: "worktree snapshot",
			install: func(t *testing.T) {
				fakeGitAt(t, "fail-at", fakeGitCommand("hash-object"), 1, nil)
			},
			want: "hash worktree path",
		},
		{
			name: "mode query",
			install: func(t *testing.T) {
				installFakeGit(t, "nonboolean", fakeGitCommand("core.filemode"), nil)
			},
			want:    "core.filemode is not a boolean",
			recover: true,
			// Native Windows never queries Git for core.filemode, so Prepare has no
			// mode probe to fail. The Unix rule is asserted through the
			// fileModeRespectedFor seam instead of claiming this path runs here.
			skipWindows: "native Windows does not query core.filemode",
		},
		{
			name: "index object IDs",
			install: func(t *testing.T) {
				fakeGitAt(t, "fail-at", fakeGitCommand("ls-files"), 3, nil)
			},
			want: "injected git failure",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipWindows != "" && runtime.GOOS == "windows" {
				t.Skip(tc.skipWindows)
			}
			root, repo := testRepo(t)
			writeTestFile(t, root, "a.txt", "original\n")
			stage(t, repo, "a.txt")
			journal := journalPath(t, repo)
			indexBefore := fileSHA(t, repo.IndexPath)

			tx, err := Begin(ctx, repo, "prepare-evidence-"+strings.ReplaceAll(tc.name, " ", "-"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Close() })

			tc.install(t)
			err = tx.Prepare(ctx, phaseMatched)
			if tc.recover {
				requireRecovery(t, err, tc.want)
			} else {
				requirePlainFailure(t, err, tc.want)
			}
			if !tx.aborted {
				t.Fatal("failed Prepare did not mark the transaction aborted")
			}
			if _, statErr := os.Lstat(journal); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("aborted preparation left a journal: %v", statErr)
			}
			if _, statErr := os.Lstat(tx.Dir); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("aborted preparation left its transaction directory: %v", statErr)
			}
			if got := fileSHA(t, repo.IndexPath); got != indexBefore {
				t.Fatalf("aborted preparation changed the effective index: %s -> %s", indexBefore, got)
			}
			if got := readTestFile(t, root, "a.txt"); got != "original\n" {
				t.Fatalf("aborted preparation changed the worktree: %q", got)
			}
		})
	}
}

// TestIsolateRejectsPostPublicationDrift proves IsolateUnstaged verifies the
// intended worktree after publishing the staged base. A mismatched observed
// fingerprint is recovery-required and retains the durable isolating phase.
func TestIsolateRejectsPostPublicationDrift(t *testing.T) {
	ctx := context.Background()
	root, _, tx := phasePrepared(t, "isolate-post-publication-drift")
	indexBefore := indexSnapshot(t, tx)
	backupBefore := fileSHA(t, tx.backupPath)
	journalBefore := phaseJournalBytes(t, *tx.Repo)

	fakeGitAt(t, "bogus-at", fakeGitCommand("hash-object"), 2,
		map[string]string{fakeGitOIDEnv: strings.Repeat("f", 40)})

	requireRecovery(t, tx.IsolateUnstaged(ctx, phaseMatched), "content changed")
	phaseRequireEvidence(t, tx, *tx.Repo, PhaseIsolating)
	if got := indexSnapshot(t, tx); got != indexBefore {
		t.Fatalf("isolation drift changed the effective index: %s -> %s", indexBefore, got)
	}
	if got := fileSHA(t, tx.backupPath); got != backupBefore {
		t.Fatalf("isolation drift changed the index backup: %s -> %s", backupBefore, got)
	}
	if got := string(phaseJournalBytes(t, *tx.Repo)); got == string(journalBefore) {
		t.Fatal("isolation drift did not persist the isolating phase before verification")
	}
	if got := readTestFile(t, root, "a.txt"); got != "original\n" {
		t.Fatalf("isolation drift changed the worktree: %q", got)
	}
}

// restagingTransaction returns a running transaction that has completed
// Restage without changing the matched entry, so RestoreUnstaged starts at
// PhaseRestaging.
func restagingTransaction(t *testing.T, id string) (string, *Transaction) {
	t.Helper()
	root, tx := runningTransaction(t, id)
	if err := tx.Restage(context.Background(), phaseMatched); err != nil {
		t.Fatal(err)
	}
	if tx.phase != PhaseRestaging {
		t.Fatalf("phase = %q, want %q", tx.phase, PhaseRestaging)
	}
	return root, tx
}

// TestRestoreUnstagedEvidenceFailures covers the post-preparation worktree
// snapshot error and the exact-content and permission mismatches in
// RestoreUnstaged. Uncertainty retains the journal, backup, and restoring phase.
func TestRestoreUnstagedEvidenceFailures(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		install func(t *testing.T, root string, tx *Transaction)
		want    string
		recover bool
	}{
		{
			name: "worktree snapshot",
			install: func(t *testing.T, root string, tx *Transaction) {
				fakeGitAt(t, "fail-at", fakeGitCommand("hash-object"), 2, nil)
			},
			want: "hash worktree path",
		},
		{
			name: "content mismatch",
			install: func(t *testing.T, root string, tx *Transaction) {
				fakeGitAt(t, "bogus-at", fakeGitCommand("hash-object"), 2,
					map[string]string{fakeGitOIDEnv: strings.Repeat("e", 40)})
			},
			want:    "does not match the prepared postimages",
			recover: true,
		},
		{
			name: "permission mismatch",
			install: func(t *testing.T, root string, tx *Transaction) {
				requireFileMode(t)
				path := filepath.Join(root, "a.txt")
				t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
				fakeGitAt(t, "chmod-at", fakeGitCommand("hash-object"), 1, map[string]string{
					fakeGitChmodEnv:     "600",
					fakeGitChmodPathEnv: path,
				})
			},
			want:    "permissions do not match",
			recover: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, tx := restagingTransaction(t, "restore-evidence-"+strings.ReplaceAll(tc.name, " ", "-"))
			indexBefore := indexSnapshot(t, tx)
			backupBefore := fileSHA(t, tx.backupPath)

			tc.install(t, root, tx)
			err := tx.RestoreUnstaged(ctx)
			if tc.recover {
				requireRecovery(t, err, tc.want)
			} else {
				requirePlainFailure(t, err, tc.want)
			}
			phaseRequireEvidence(t, tx, *tx.Repo, PhaseRestoring)
			if got := indexSnapshot(t, tx); got != indexBefore {
				t.Fatalf("restore failure changed the effective index: %s -> %s", indexBefore, got)
			}
			if got := fileSHA(t, tx.backupPath); got != backupBefore {
				t.Fatalf("restore failure changed the index backup: %s -> %s", backupBefore, got)
			}
			if got := readTestFile(t, root, "a.txt"); got != "original\n" {
				t.Fatalf("restore failure changed the matched content: %q", got)
			}
		})
	}
}

// TestRollbackEvidenceFailures covers rollback proof read, snapshot, and
// verification failures before and after restoration. Every refusal returns a
// recovery-required error, reports no successful rollback, and retains the
// durable evidence at the last completed phase.
func TestRollbackEvidenceFailures(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name          string
		install       func(t *testing.T, root string, tx *Transaction)
		want          string
		recover       bool
		wantPhase     string
		obstructIndex bool
		worktreeDir   bool
	}{
		{
			name: "pre-restore protected index read",
			install: func(t *testing.T, root string, tx *Transaction) {
				// Replace the effective index with a directory while the pre-restore
				// protected ref probe runs, before the direct index read.
				fakeGitAt(t, "obstruct-at", fakeGitCommand("symbolic-ref", "--quiet", "HEAD"), 1, nil)
			},
			recover:       true,
			wantPhase:     PhasePrepared,
			obstructIndex: true,
		},
		{
			name: "pre-restore merge metadata read",
			install: func(t *testing.T, root string, tx *Transaction) {
				if err := os.Mkdir(filepath.Join(tx.Repo.GitDir, "MERGE_HEAD"), 0o700); err != nil {
					t.Fatal(err)
				}
			},
			recover:   true,
			wantPhase: PhasePrepared,
		},
		{
			name: "post-restore snapshot",
			install: func(t *testing.T, root string, tx *Transaction) {
				fakeGitAt(t, "fail-at", fakeGitCommand("hash-object"), 3, nil)
			},
			want:      "hash worktree path",
			recover:   true,
			wantPhase: PhaseRestoring,
		},
		{
			name: "content mismatch",
			install: func(t *testing.T, root string, tx *Transaction) {
				fakeGitAt(t, "bogus-at", fakeGitCommand("hash-object"), 3,
					map[string]string{fakeGitOIDEnv: strings.Repeat("d", 40)})
			},
			want:      "exact original worktree fingerprint",
			recover:   true,
			wantPhase: PhaseRestoring,
		},
		{
			name: "permission mismatch",
			install: func(t *testing.T, root string, tx *Transaction) {
				requireFileMode(t)
				path := filepath.Join(root, "a.txt")
				t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
				fakeGitAt(t, "chmod-at", fakeGitCommand("hash-object"), 2, map[string]string{
					fakeGitChmodEnv:     "600",
					fakeGitChmodPathEnv: path,
				})
			},
			want:      "exact original worktree permissions",
			recover:   true,
			wantPhase: PhaseRestoring,
		},
		{
			name: "post-restore protected index read",
			install: func(t *testing.T, root string, tx *Transaction) {
				// Replace the effective index with an empty directory while the final
				// protected ref probe runs, after the first protected check and the
				// restore snapshot succeeded but before the final direct index read.
				// That read then fails on every platform; POSIX chmod 000 is not
				// enforced on Windows.
				fakeGitAt(t, "obstruct-at", fakeGitCommand("symbolic-ref", "--quiet", "HEAD"), 2, nil)
			},
			recover:       true,
			wantPhase:     PhaseRestoring,
			obstructIndex: true,
		},
		{
			name: "structural refusal",
			install: func(t *testing.T, root string, tx *Transaction) {
				path := filepath.Join(root, "a.txt")
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			},
			want:        "not a regular file",
			recover:     true,
			wantPhase:   PhasePrepared,
			worktreeDir: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, _, tx := phasePrepared(t, "rollback-evidence-"+strings.ReplaceAll(tc.name, " ", "-"))
			indexBefore := indexSnapshot(t, tx)
			backupBefore := fileSHA(t, tx.backupPath)

			tc.install(t, root, tx)
			err := tx.Rollback(ctx, errors.New("task failed"))
			if tc.recover {
				requireRecovery(t, err, tc.want)
			} else {
				requirePlainFailure(t, err, tc.want)
			}
			phaseRequireEvidence(t, tx, *tx.Repo, tc.wantPhase)
			if tc.obstructIndex {
				if err := os.RemoveAll(tx.IndexPath); err != nil {
					// The obstructing directory replaced the effective index, so drop it
					// before the fixture is removed.
					t.Fatal(err)
				}
			} else if got := indexSnapshot(t, tx); got != indexBefore {
				t.Fatalf("rollback failure changed the effective index: %s -> %s", indexBefore, got)
			}
			if got := fileSHA(t, tx.backupPath); got != backupBefore {
				t.Fatalf("rollback failure changed the index backup: %s -> %s", backupBefore, got)
			}
			if tc.worktreeDir {
				info, err := os.Lstat(filepath.Join(root, "a.txt"))
				if err != nil || !info.IsDir() {
					t.Fatalf("rollback failure changed the obstructing directory = %v, %v", info, err)
				}
			} else if got := readTestFile(t, root, "a.txt"); got != "original\n" {
				t.Fatalf("rollback failure changed the matched content: %q", got)
			}
		})
	}
}

// TestRollbackLeaseCloseFailure proves a lease-close failure after restoration
// and cleanup stays operational while marking restoration as proven.
func TestRollbackLeaseCloseFailure(t *testing.T) {
	ctx := context.Background()
	root, _, tx := phasePrepared(t, "rollback-lease-close-failure")
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "task output\n")
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	realLease := tx.Lease
	tx.Lease = &closeFailureLease{Closer: realLease, err: errors.New("injected lease clear failure")}

	err := tx.Rollback(ctx, errors.New("task failed"))
	requirePlainFailure(t, err, "injected lease clear failure")
	var restored interface{ RollbackRestored() bool }
	if !errors.As(err, &restored) || !restored.RollbackRestored() {
		t.Fatalf("Rollback error = %v, want restoration-proven marker", err)
	}
	if !tx.finished {
		t.Fatal("Rollback did not mark a proven restoration finished")
	}
	if tx.Lease != nil {
		t.Fatal("Rollback retained a lease after Close reported failure")
	}
	if got := readTestFile(t, root, "a.txt"); got != "original\n" {
		t.Fatalf("rollback worktree = %q, want the exact original", got)
	}
	for _, path := range []string{journalPath(t, *tx.Repo), tx.backupPath, tx.Dir} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("rollback cleanup left %s: %v", path, err)
		}
	}
}

type closeFailureLease struct {
	io.Closer
	err error
}

func (l *closeFailureLease) Close() error {
	if err := l.Closer.Close(); err != nil {
		return err
	}
	return l.err
}

// TestHeadRefLookupClassification covers every outcome of the show-ref probe
// classifier. A missing ref is the only unborn outcome; cancellation and every
// other failure surface instead of being guessed away.
func TestHeadRefLookupClassification(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		err     error
		unborn  bool
		wantErr bool
	}{
		{name: "canceled", err: context.Canceled, wantErr: true},
		{name: "deadline", err: context.DeadlineExceeded, wantErr: true},
		{name: "missing ref", err: &execx.ExitError{Code: 2}, unborn: true},
		{name: "lookup error", err: &execx.ExitError{Code: 1}, wantErr: true},
		{name: "other exit", err: &execx.ExitError{Code: 128}, wantErr: true},
		{name: "non exit", err: errors.New("git unavailable"), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			unborn, err := classifyHeadRefLookup(tc.err)
			if unborn != tc.unborn {
				t.Fatalf("classifyHeadRefLookup(%v) unborn = %t, want %t", tc.err, unborn, tc.unborn)
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("classifyHeadRefLookup(%v) = nil error, want a failure", tc.err)
				}
				if !errors.Is(err, tc.err) {
					t.Fatalf("classifyHeadRefLookup(%v) error = %v, want the cause preserved", tc.err, err)
				}
			} else if err != nil {
				t.Fatalf("classifyHeadRefLookup(%v) = %v, want nil", tc.err, err)
			}
		})
	}
}

// TestDetachedHeadClassification covers the symbolic-ref classifier: only exit 1
// is a detached HEAD, and any non-exit error must not be mistaken for one.
func TestDetachedHeadClassification(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		err      error
		detached bool
	}{
		{name: "exit one", err: &execx.ExitError{Code: 1}, detached: true},
		{name: "other exit", err: &execx.ExitError{Code: 128}},
		{name: "non exit", err: context.Canceled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDetachedHead(tc.err); got != tc.detached {
				t.Fatalf("isDetachedHead(%v) = %t, want %t", tc.err, got, tc.detached)
			}
		})
	}
}

// TestHeadIsUnbornBranches covers the symbolic-ref cancellation, an empty
// symbolic output, and a non-context symbolic-ref failure.
func TestHeadIsUnbornBranches(t *testing.T) {
	ctx := context.Background()

	t.Run("canceled context", func(t *testing.T) {
		_, _, tx := phasePrepared(t, "unborn-canceled")
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := tx.headIsUnborn(canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("headIsUnborn(canceled) = %v, want context.Canceled", err)
		}
	})

	t.Run("empty symbolic ref", func(t *testing.T) {
		_, _, tx := phasePrepared(t, "unborn-empty-symbolic")
		installFakeGit(t, "empty", fakeGitCommand("symbolic-ref", "--quiet", "HEAD"), nil)
		unborn, err := tx.headIsUnborn(ctx)
		if err != nil || unborn {
			t.Fatalf("headIsUnborn(empty symbolic) = %t, %v; want false, nil", unborn, err)
		}
	})

	t.Run("detached symbolic ref", func(t *testing.T) {
		_, _, tx := phasePrepared(t, "unborn-symbolic-failure")
		installFakeGit(t, "fail", fakeGitCommand("symbolic-ref", "--quiet", "HEAD"), nil)
		unborn, err := tx.headIsUnborn(ctx)
		if err != nil || unborn {
			t.Fatalf("headIsUnborn(detached symbolic) = %t, %v; want false, nil", unborn, err)
		}
	})

	t.Run("broken symbolic ref", func(t *testing.T) {
		_, repo, tx := phasePrepared(t, "unborn-broken-symbolic")
		writeRefFile(t, filepath.Join(repo.GitDir, "HEAD"), "not a symbolic ref\n")
		unborn, err := tx.headIsUnborn(ctx)
		if err == nil || unborn {
			t.Fatalf("headIsUnborn(broken symbolic) = %t, %v; want an error", unborn, err)
		}
		if !strings.Contains(err.Error(), "inspect symbolic HEAD") {
			t.Fatalf("error = %q, want the symbolic HEAD cause", err)
		}
	})
}

// TestBeginSurfacesBrokenHeadRefLookup proves a corrupt symbolic target that
// makes `show-ref --exists` report a lookup error is surfaced from Begin with
// its Git cause instead of being treated as unborn.
func TestBeginSurfacesBrokenHeadRefLookup(t *testing.T) {
	t.Parallel()
	root, repo := committedRepository(t)
	writeRefFile(t, currentBranchRefPath(t, repo), "corrupt ref contents\n")
	journal := journalPath(t, repo)
	indexBefore := fileSHA(t, repo.IndexPath)

	tx, err := Begin(context.Background(), repo, "broken-head-ref-lookup")
	if tx != nil {
		_ = tx.Close()
		t.Fatal("Begin returned a transaction for a broken HEAD ref lookup")
	}
	requirePlainFailure(t, err, "inspect symbolic HEAD")
	var exitErr *execx.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("error = %T %v, want the underlying *execx.ExitError", err, err)
	}
	if _, statErr := os.Lstat(journal); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("refused Begin wrote a journal: %v", statErr)
	}
	if got := fileSHA(t, repo.IndexPath); got != indexBefore {
		t.Fatalf("refused Begin changed the effective index: %s -> %s", indexBefore, got)
	}
	if got := readTestFile(t, root, "a.txt"); got != "original\n" {
		t.Fatalf("refused Begin changed the worktree: %q", got)
	}
}

// TestMetadataRelativePathRejectsRelativeGitPath covers the lexical relative
// failure: a relative Git-resolved path cannot be mapped under an absolute
// physical anchor, so the second local-component operand is never evaluated.
func TestMetadataRelativePathRejectsRelativeGitPath(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	_, err := metadataRelativePath(base, base, filepath.Join("relative", "path"))
	requireRecovery(t, err, "escapes the physical Git directory")
}
