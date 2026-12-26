package txn

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
)

func TestRecoverNoopWithoutJournal(t *testing.T) {
	parallelLeaseTest(t)
	_, repo := testRepo(t)
	for _, dry := range []bool{false, true} {
		result, err := Recover(t.Context(), repo, dry)
		if err != nil || result.State != "none" || result.Journal != "" {
			t.Fatalf("Recover(no journal) = %+v, %v", result, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(repo.GitDir, ".outflow")); !os.IsNotExist(err) {
		t.Fatalf("no-op created transaction state: %v", err)
	}
}

// Tests that close a transaction and then reopen its journal lease stay
// sequential: under parallel test load the immediate reopen can transiently
// observe the just-closed lease as held while other tests fork Git subprocesses.
func interruptedRestage(t *testing.T) (string, gitx.Repository, *Transaction) {
	t.Helper()
	return interruptedRestageWithFlags(t, false)
}

func interruptedRestageWithFlags(t *testing.T, preserveFlag bool) (string, gitx.Repository, *Transaction) {
	t.Helper()
	root, repo := seedRepository(t, seedStagedRestage)
	if preserveFlag {
		runGit(t, repo, "update-index", "--assume-unchanged", "b.txt")
	}
	writeTestFile(t, root, "untracked.txt", "keep untracked\n")
	tx, err := Begin(t.Context(), repo, "interrupted-restage")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if err := tx.Prepare(t.Context(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	// The fixture stages the exact worktree contents, so Prepare finds no
	// partially staged paths and StartTasks may follow directly.
	if len(tx.partials) != 0 {
		t.Fatalf("fixture prepared %d partial paths, want none", len(tx.partials))
	}
	if err := tx.StartTasks(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "formatted\n")
	if err := tx.ObserveTasks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Restage(t.Context(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Close(); err != nil {
		t.Fatal(err)
	}
	return root, repo, tx
}

func TestRecoverRestoresIndexAfterInterruptedRestage(t *testing.T) {
	parallelLeaseTest(t)
	root, repo, tx := interruptedRestageWithFlags(t, true)
	unrelated := runGit(t, repo, "ls-files", "-v", "-s", "--", "b.txt")
	got, err := Recover(t.Context(), repo, false)
	if err != nil || got.State != "restored" || got.Journal != tx.journalPath {
		t.Fatalf("Recover(restaging) = %+v, %v", got, err)
	}
	if value := indexContent(t, repo, "a.txt"); value != "staged\n" {
		t.Fatalf("restored a.txt index = %q", value)
	}
	if value := string(fileBytes(t, filepath.Join(root, "a.txt"))); value != "staged\n" {
		t.Fatalf("restored a.txt worktree = %q", value)
	}
	if after := runGit(t, repo, "ls-files", "-v", "-s", "--", "b.txt"); !bytes.Equal(after, unrelated) {
		t.Fatalf("unrelated index entry changed: %q -> %q", unrelated, after)
	}
	if value := string(fileBytes(t, filepath.Join(root, "untracked.txt"))); value != "keep untracked\n" {
		t.Fatalf("untracked content = %q", value)
	}
	if again, err := Recover(t.Context(), repo, false); err != nil || again.State != "none" {
		t.Fatalf("second recovery = %+v, %v", again, err)
	}
}

func TestRecoverRefusesForeignIndexChange(t *testing.T) {
	parallelLeaseTest(t)
	root, repo, tx := interruptedRestage(t)
	writeTestFile(t, root, "b.txt", "foreign\n")
	stage(t, repo, "b.txt")
	index, journal := fileBytes(t, repo.IndexPath), fileBytes(t, tx.journalPath)
	got, err := Recover(t.Context(), repo, false)
	if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" {
		t.Fatalf("foreign-index recovery = %+v, %v", got, err)
	}
	if !bytes.Equal(index, fileBytes(t, repo.IndexPath)) || !bytes.Equal(journal, fileBytes(t, tx.journalPath)) ||
		string(fileBytes(t, filepath.Join(root, "a.txt"))) != "formatted\n" {
		t.Fatal("foreign-index refusal changed the index, journal, or worktree")
	}
}

func TestRecoverDryRunNeverCreatesLease(t *testing.T) {
	parallelLeaseTest(t)
	root, repo, tx := interruptedRestage(t)
	lock := filepath.Join(filepath.Dir(tx.journalPath), ".lock")
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	journal, index := fileBytes(t, tx.journalPath), fileBytes(t, repo.IndexPath)
	got, err := Recover(t.Context(), repo, true)
	if err != nil || got.State != "restored" || got.Journal != tx.journalPath {
		t.Fatalf("dry-run = %+v, %v", got, err)
	}
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatalf("dry run created the lease: %v", err)
	}
	if !bytes.Equal(journal, fileBytes(t, tx.journalPath)) || !bytes.Equal(index, fileBytes(t, repo.IndexPath)) ||
		string(fileBytes(t, filepath.Join(root, "a.txt"))) != "formatted\n" {
		t.Fatal("dry run changed transaction data")
	}
}

func TestRecoverRefusesLiveLease(t *testing.T) {
	parallelLeaseTest(t)
	_, repo, tx := interruptedRestage(t)
	lock := filepath.Join(filepath.Dir(tx.journalPath), ".lock")
	lease, err := lockx.Acquire(lock, "outflow run-on-staged")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()
	if got, err := Recover(t.Context(), repo, true); err != nil || got.State != "restored" {
		t.Fatalf("dry run tried to acquire or probe the live lease: %+v, %v", got, err)
	}
	got, err := Recover(t.Context(), repo, false)
	if !errors.Is(err, lockx.ErrHeld) || errors.Is(err, ErrRecoveryRequired) || got.State != "required" {
		t.Fatalf("live lease = %+v, %v, want direct lock contention", got, err)
	}
	if strings.Contains(strings.ToLower(err.Error()), "recovery required") {
		t.Fatalf("live lease error = %q, reported misleading recovery wording", err)
	}
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("lock removed or changed: %v", err)
	}
}

func TestRecoverCleansUpAfterProvenNoMutation(t *testing.T) {
	parallelLeaseTest(t)
	_, repo := testRepo(t)
	tx, err := Begin(t.Context(), repo, "before-backup")
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(tx.backupPath); err != nil {
		t.Fatal(err)
	}
	if got, err := Recover(t.Context(), repo, false); err != nil || got.State != "restored" {
		t.Fatalf("unmutated prepared transaction = %+v, %v", got, err)
	}
	if _, err := os.Stat(tx.journalPath); !os.IsNotExist(err) {
		t.Fatalf("journal was not removed: %v", err)
	}
}

func committedJournalForRole(t *testing.T, role string) (gitx.Repository, *Transaction) {
	t.Helper()
	parallelLeaseTest(t)
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")
	tx, err := Begin(t.Context(), repo, "committed-role")
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Close(); err != nil {
		t.Fatal(err)
	}
	mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) {
		j.Phase = PhaseCommitted
		j.IndexRole = role
	})
	return repo, tx
}

func TestRecoverCommittedJournalIndexRole(t *testing.T) {
	parallelLeaseTest(t)
	t.Run("invalid_role_preserves_evidence_real_and_dry", func(t *testing.T) {
		repo, tx := committedJournalForRole(t, "unsupported-role")
		journalBefore := fileBytes(t, tx.journalPath)
		backupBefore := fileBytes(t, tx.backupPath)
		for _, dry := range []bool{true, false} {
			got, err := Recover(t.Context(), repo, dry)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" {
				t.Fatalf("committed invalid role (dry=%t) = %+v, %v; want recovery required", dry, got, err)
			}
			if !strings.Contains(err.Error(), "index_role") {
				t.Fatalf("committed invalid role error = %v, want index_role refusal", err)
			}
		}
		if got := fileBytes(t, tx.journalPath); !bytes.Equal(got, journalBefore) {
			t.Fatal("invalid-role refusal changed the journal")
		}
		if got := fileBytes(t, tx.backupPath); !bytes.Equal(got, backupBefore) {
			t.Fatal("invalid-role refusal changed the index backup")
		}
	})

	for _, role := range []string{IndexReal, IndexAlternateStandalone, IndexTemporaryCommit} {
		t.Run("valid_"+role+"_cleans_without_revalidation", func(t *testing.T) {
			repo, tx := committedJournalForRole(t, role)
			if err := os.WriteFile(repo.IndexPath+".lock", []byte("active Git writer\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(repo.IndexPath + ".lock") })
			writeTestFile(t, tx.Root, "a.txt", "foreign worktree\n")
			mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) {
				j.Original.IndexPath = filepath.Join(t.TempDir(), "missing-index")
				j.Original.Head = strings.Repeat("0", 40)
			})
			before := fileBytes(t, tx.journalPath)
			got, err := Recover(t.Context(), repo, true)
			if err != nil || got.State != "committed" || got.Journal != tx.journalPath {
				t.Fatalf("committed dry recovery role %q = %+v, %v", role, got, err)
			}
			if !bytes.Equal(before, fileBytes(t, tx.journalPath)) {
				t.Fatal("committed dry recovery changed the journal")
			}
			got, err = Recover(t.Context(), repo, false)
			if err != nil || got.State != "committed" || got.Journal != tx.journalPath {
				t.Fatalf("committed real recovery role %q = %+v, %v", role, got, err)
			}
			if _, err := os.Lstat(tx.journalPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("committed real recovery kept the journal: %v", err)
			}
			if _, err := os.Lstat(tx.Dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("committed real recovery kept the transaction directory: %v", err)
			}
			if _, err := os.Lstat(repo.IndexPath + ".lock"); err != nil {
				t.Fatalf("committed recovery touched Git's index lock: %v", err)
			}
		})
	}
}

func TestRecoverUsesRecordedPostCommitExport(t *testing.T) {
	parallelLeaseTest(t)
	for _, alternate := range []bool{false, true} {
		name := "real"
		if alternate {
			name = "alternate"
		}
		t.Run(name, func(t *testing.T) {
			f := newPostCommitFixture(t)
			j := f.Journal
			j.Original.IndexSHA256 = sha256Hex(fileBytes(t, filepath.Join(f.Dir, "index.backup")))
			target := f.Destination
			original := fileBytes(t, target)
			if alternate {
				target = filepath.Join(t.TempDir(), "alternate-index")
				if err := os.WriteFile(target, original, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			j.PostCommitIndex, j.PostCommitHead = target, f.Commit
			if err := persistJournal(f.JournalPath, j); err != nil {
				t.Fatal(err)
			}
			unrelated := runGitIndex(t, f.Repo, target, "ls-files", "-v", "-s", "--", postCommitUnrelated)
			got, err := Recover(t.Context(), f.Repo, false)
			if err != nil || got.State != "committed" {
				t.Fatalf("post-commit recovery = %+v, %v", got, err)
			}
			if value := runGitIndex(t, f.Repo, target, "show", ":"+postCommitPath); string(value) != postCommitFormatted {
				t.Fatalf("exported index entry = %q", value)
			}
			if value := runGitIndex(t, f.Repo, target, "ls-files", "-v", "-s", "--", postCommitUnrelated); !bytes.Equal(value, unrelated) {
				t.Fatalf("unrelated staging changed: %q -> %q", unrelated, value)
			}
			if alternate && !bytes.Equal(fileBytes(t, f.Destination), original) {
				t.Fatal("recovery changed the default index instead of the recorded alternate")
			}
		})
	}
}

func TestRecoverRefusesMissingPostCommitExportWithGuidance(t *testing.T) {
	parallelLeaseTest(t)
	f := newPostCommitFixture(t)
	before := fileBytes(t, f.Destination)
	journal := fileBytes(t, f.JournalPath)
	got, err := Recover(t.Context(), f.Repo, false)
	if got.State != "required" || !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "recorded post-commit index") {
		t.Fatalf("missing export = %+v, %v", got, err)
	}
	if !bytes.Equal(before, fileBytes(t, f.Destination)) || !bytes.Equal(journal, fileBytes(t, f.JournalPath)) {
		t.Fatal("missing export refusal changed destination or journal")
	}
}

func TestRecoverNonContentionLeaseAcquisitionFailure(t *testing.T) {
	_, repo := testRepo(t)
	const contents = "{\"schema_version\":1}\n"
	runRoot := filepath.Join(repo.GitDir, ".outflow", "run-on-staged")
	if err := os.MkdirAll(runRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(runRoot, "journal.json")
	if err := os.WriteFile(journal, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(runRoot, ".lock")
	original := RecoveryLeaseAcquire
	t.Cleanup(func() { RecoveryLeaseAcquire = original })
	calls := 0
	RecoveryLeaseAcquire = func(path, command string) (io.Closer, error) {
		calls++
		if path != lockPath || command != "outflow run-on-staged" {
			t.Errorf("RecoveryLeaseAcquire(%q, %q), want (%q, %q)", path, command, lockPath, "outflow run-on-staged")
		}
		return nil, errors.New("injected non-contention lease acquisition failure")
	}
	got, err := Recover(t.Context(), repo, false)
	if calls != 1 {
		t.Fatalf("lease acquisition calls = %d, want 1", calls)
	}
	if !errors.Is(err, ErrRecoveryRequired) || errors.Is(err, lockx.ErrHeld) {
		t.Fatalf("Recover error = %v, want wrapped ErrRecoveryRequired without lock contention", err)
	}
	if !strings.Contains(err.Error(), "acquire transaction lease") || !strings.Contains(err.Error(), "injected non-contention lease acquisition failure") {
		t.Fatalf("Recover error = %v, want the acquisition-failure diagnostic", err)
	}
	if got.SchemaVersion != JournalSchemaVersion || got.State != "required" || got.Journal != journal || got.Produced {
		t.Fatalf("Recover result = %+v, want an unproduced required result for %q", got, journal)
	}
	if data, err := os.ReadFile(journal); err != nil || string(data) != contents {
		t.Fatalf("acquisition failure changed the journal: %q %v", data, err)
	}
	if _, err := os.Lstat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("acquisition failure created a lock file: %v", err)
	}
}
