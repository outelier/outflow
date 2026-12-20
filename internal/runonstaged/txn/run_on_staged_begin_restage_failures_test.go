package txn

// These tests cover real Git-command and metadata failures that Begin and
// Restage still leave uncovered. They reuse the portable re-exec fixture from
// run_on_staged_reconcile_guards_test.go: only the injected command fails, every
// other invocation delegates to the absolute real Git, and all state lives in a
// disposable repository. No hook, lock, or live repository is mutated.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
)

// beginFixture creates a disposable repository with one staged file and
// returns the repository plus the path where Begin would write its journal.
func beginFixture(t *testing.T) (gitx.Repository, string) {
	t.Helper()
	_, repo := seedRepository(t, seedCommittedOriginal)
	return repo, journalPath(t, repo)
}

// TestBeginRejectsGitPathAndMergeMetadataFailures proves Begin fails closed
// when Git cannot resolve the journal path, the transaction directory path, or
// the merge metadata. The two git-path failures happen before the lease is
// acquired; the merge-metadata failure happens after it. In every case Begin
// leaves no journal, transaction directory, backup, or changed index bytes.
func TestBeginRejectsGitPathAndMergeMetadataFailures(t *testing.T) {
	cases := []struct {
		name    string
		matcher fakeGitMatcher
	}{
		{
			name:    "journal_path",
			matcher: fakeGitCommand("rev-parse", "--path-format=absolute", "--git-path", ".outflow/run-on-staged/journal.json"),
		},
		{
			name:    "transaction_directory_path",
			matcher: fakeGitPath(".outflow/run-on-staged/txn/"),
		},
		{
			name:    "merge_metadata_path",
			matcher: fakeGitCommand("rev-parse", "--path-format=absolute", "--git-path", "MERGE_HEAD", "--git-path", "MERGE_MSG", "--git-path", "MERGE_MODE"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, journal := beginFixture(t)
			id := "begin-metadata-" + tc.name
			indexBefore := fileSHA(t, repo.IndexPath)
			installFakeGit(t, "fail", tc.matcher, nil)

			tx, err := Begin(context.Background(), repo, id)
			if tx != nil {
				_ = tx.Close()
				t.Fatalf("Begin returned a transaction on %s failure", tc.name)
			}
			if err == nil {
				t.Fatalf("Begin succeeded, want the %s failure", tc.name)
			}
			if !strings.Contains(err.Error(), "injected git failure") {
				t.Fatalf("Begin error = %q, want the injected Git failure", err)
			}
			if _, statErr := os.Lstat(journal); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("journal exists after a refused Begin: %v", statErr)
			}
			// Git resolved journal at this path before the injected failure, so the
			// transaction directory and backup must be absent below the same parent.
			txnDir := filepath.Join(filepath.Dir(journal), "txn", id)
			if _, statErr := os.Lstat(txnDir); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("transaction directory exists after a refused Begin: %v", statErr)
			}
			if _, statErr := os.Lstat(filepath.Join(txnDir, "index.backup")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("index backup exists after a refused Begin: %v", statErr)
			}
			if got := fileSHA(t, repo.IndexPath); got != indexBefore {
				t.Fatalf("effective index changed: %s -> %s", indexBefore, got)
			}
		})
	}
}

// restageFixture creates a transaction at PhaseRunning whose observed task
// output differs from the staged blob, so Restage must attempt an index write.
func restageFixture(t *testing.T, id string) (gitx.Repository, *Transaction, string) {
	t.Helper()
	ctx := context.Background()
	root, repo := seedRepository(t, seedCommittedOriginal)

	tx, err := Begin(ctx, repo, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if err := tx.Prepare(ctx, phaseMatched); err != nil {
		t.Fatal(err)
	}
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "task output\n")
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if tx.phase != PhaseRunning {
		t.Fatalf("phase = %q, want %q", tx.phase, PhaseRunning)
	}
	return repo, tx, journalPath(t, repo)
}

type restageFailureCase struct {
	name           string
	mode           string
	matcher        fakeGitMatcher
	count          string
	oid            string
	phase          string
	wantErr        string
	recovery       bool
	indexBytes     bool // true when the failed step had already staged bytes
	sharedReadOnly bool // refuses before the PhaseRestaging journal write and Git add
}

// runRestageFailureCase drives one refusal case against a prepared repository
// and transaction. The caller owns fixture construction and cleanup.
func runRestageFailureCase(t *testing.T, tc restageFailureCase, repo gitx.Repository, tx *Transaction, journal string) {
	t.Helper()
	indexBefore := indexSnapshot(t, tx)
	journalBefore := mustReadJournal(t, journal)
	backupBefore := fileSHA(t, tx.backupPath)
	if backupBefore != journalBefore.Original.IndexSHA256 {
		t.Fatalf("backup digest = %s, want original %s", backupBefore, journalBefore.Original.IndexSHA256)
	}
	journalBytesBefore := journalBytesAt(t, journal)

	env := map[string]string{fakeGitCountEnv: tc.count}
	if tc.mode == "fail-at" || tc.mode == "bogus-at" {
		env[fakeGitCounterEnv] = filepath.Join(t.TempDir(), "count")
	}
	if tc.oid != "" {
		env[fakeGitOIDEnv] = tc.oid
	}
	installFakeGit(t, tc.mode, tc.matcher, env)

	err := tx.Restage(context.Background(), phaseMatched)
	if err == nil {
		t.Fatalf("Restage succeeded, want %q", tc.wantErr)
	}
	if tc.recovery && !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("error = %v, want ErrRecoveryRequired", err)
	}
	if !tc.recovery && errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("error = %v, want the underlying Git failure", err)
	}
	if !strings.Contains(err.Error(), tc.wantErr) {
		t.Fatalf("error = %q, want %q", err, tc.wantErr)
	}
	phaseRequireEvidenceAt(t, tx, journal, tc.phase)

	journalAfter := mustReadJournal(t, journal)
	backupAfter := fileSHA(t, tx.backupPath)
	if backupAfter != journalAfter.Original.IndexSHA256 {
		t.Fatalf("backup digest = %s, want original %s", backupAfter, journalAfter.Original.IndexSHA256)
	}
	if backupAfter != backupBefore {
		t.Fatalf("backup bytes changed: %s -> %s", backupBefore, backupAfter)
	}
	if tc.phase == PhaseRunning && string(journalBytesAt(t, journal)) != string(journalBytesBefore) {
		t.Fatal("journal bytes changed while the transaction stayed in PhaseRunning")
	}
	indexAfter := indexSnapshot(t, tx)
	if tc.indexBytes && indexAfter == indexBefore {
		t.Fatal("effective index did not record the successful add before the later failure")
	}
	if !tc.indexBytes && indexAfter != indexBefore {
		t.Fatalf("effective index changed before the successful add: %s -> %s", indexBefore, indexAfter)
	}
}

// TestRestageRejectsPostJournalGitFailures covers the worktree snapshots, the
// Git add, unrelated-index read, restaged-entry read, missing restaged entry,
// and protected metadata checks. Every case asserts the exact refusal text, the
// durable journal phase, the retained backup bytes, and the effective-index
// bytes. Cases that refuse before the PhaseRestaging journal write and index
// add are provably read-only, so they share one prepared repository; every case
// that writes the journal, stages bytes, or changes the effective index keeps
// its own fixture.
func TestRestageRejectsPostJournalGitFailures(t *testing.T) {
	cases := []restageFailureCase{
		{
			name:           "restage_snapshot_fails",
			mode:           "fail-at",
			matcher:        fakeGitCommand("hash-object"),
			count:          "2",
			phase:          PhaseRunning,
			wantErr:        "hash worktree path",
			sharedReadOnly: true,
		},
		{
			name:           "second_worktree_check_fails",
			mode:           "fail-at",
			matcher:        fakeGitCommand("hash-object"),
			count:          "3",
			phase:          PhaseRunning,
			wantErr:        "hash worktree path",
			sharedReadOnly: true,
		},
		{
			name:           "expected_staged_oid_fails",
			mode:           "fail-at",
			matcher:        fakeGitCommand("hash-object"),
			count:          "4",
			phase:          PhaseRunning,
			wantErr:        "injected git failure",
			sharedReadOnly: true,
		},
		{
			name:     "add_fails_after_restaging_journal",
			mode:     "fail",
			matcher:  fakeGitCommand("add", "-A"),
			phase:    PhaseRestaging,
			wantErr:  "restage matched paths: command exited with status 1: injected git failure",
			recovery: true,
		},
		{
			name:       "unrelated_index_read_fails",
			mode:       "fail-at",
			matcher:    fakeGitCommand("ls-files"),
			count:      "2",
			phase:      PhaseRestaging,
			wantErr:    "injected git failure",
			indexBytes: true, // the add already succeeded before the second ls-files read
		},
		{
			name:       "restaged_entry_read_fails",
			mode:       "fail-at",
			matcher:    fakeGitCommand("ls-files"),
			count:      "3",
			phase:      PhaseRestaging,
			wantErr:    "injected git failure",
			indexBytes: true,
		},
		{
			// The shim reply is a lone newline, which is now a malformed record rather
			// than a silently skipped entry.
			name:       "restaged_entry_malformed",
			mode:       "bogus-at",
			matcher:    fakeGitCommand("ls-files"),
			count:      "3",
			phase:      PhaseRestaging,
			wantErr:    "malformed ls-files record",
			recovery:   true,
			indexBytes: true,
		},
		{
			// An empty but well-formed ls-files reply has no record for the restaged
			// path, so the observed entry cannot equal the intended one.
			name:       "restaged_entry_missing",
			mode:       "empty",
			matcher:    fakeGitCommand("ls-files"),
			phase:      PhaseRestaging,
			wantErr:    "restaged entry",
			recovery:   true,
			indexBytes: true,
		},
		{
			name:           "branch_changed_after_candidates",
			mode:           "bogus-at",
			matcher:        fakeGitCommand("symbolic-ref"),
			count:          "2",
			oid:            "refs/heads/intruder",
			phase:          PhaseRunning,
			wantErr:        "branch changed",
			recovery:       true,
			sharedReadOnly: true,
		},
	}
	var shared *sharedRecoveryBaseline
	var sharedJournal string
	for _, tc := range cases {
		if tc.sharedReadOnly {
			if tc.indexBytes {
				t.Fatalf("%s: shared read-only case must not stage index bytes", tc.name)
			}
			if shared == nil {
				repo, tx, journal := restageFixture(t, "restage-failure-readonly-shared")
				shared = newSharedRecoveryBaselineFrom(t, tx.Root, repo, tx, tx.IndexPath, "a.txt")
				sharedJournal = journal
			}
			baseline := shared
			t.Run(tc.name, func(t *testing.T) {
				withSharedReadOnlyBaseline(t, tc.name, baseline, func() {
					runRestageFailureCase(t, tc, baseline.repo, baseline.tx, sharedJournal)
				})
			})
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			repo, tx, journal := restageFixture(t, "restage-failure-"+tc.name)
			runRestageFailureCase(t, tc, repo, tx, journal)
		})
	}
}
