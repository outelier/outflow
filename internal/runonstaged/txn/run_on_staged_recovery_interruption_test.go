package txn

// Focused interruption and handoff proof coverage for Recover. Every fixture is
// a disposable repository under t.TempDir built with real Git; interrupted
// restaging is simulated by a durable journal plus the real index bytes it left
// behind.

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
)

// interruptedRestageIndexFixture builds an interrupted restaging transaction
// against a disposable real-Git repository. The alternate role passes the
// explicit standalone index on a local repository value instead of changing the
// process environment, and the returned repository keeps its default index.
func interruptedRestageIndexFixture(t *testing.T, alternate bool, id string) (string, gitx.Repository, *Transaction, string, []byte) {
	t.Helper()
	root, repo := seedRepository(t, seedCommittedOriginal)
	defaultBefore := fileBytes(t, repo.IndexPath)
	indexPath := repo.IndexPath
	role := IndexReal
	if alternate {
		indexPath = filepath.Join(t.TempDir(), "alternate-index")
		runGitIndex(t, repo, indexPath, "read-tree", "HEAD")
		writeTestFile(t, root, "a.txt", "staged\n")
		runGitIndex(t, repo, indexPath, "add", "--", "a.txt")
		role = IndexAlternateStandalone
	} else {
		writeTestFile(t, root, "a.txt", "staged\n")
		stage(t, repo, "a.txt")
	}
	if got := EffectiveIndexPath(repo); got != filepath.Clean(repo.IndexPath) {
		t.Fatalf("fixture default repository effective index = %q, want %q", got, filepath.Clean(repo.IndexPath))
	}
	transactionRepo := repo
	transactionRepo.IndexPath = indexPath
	if got := EffectiveIndexPath(transactionRepo); got != filepath.Clean(indexPath) {
		t.Fatalf("fixture transaction effective index = %q, want %q", got, filepath.Clean(indexPath))
	}
	tx, err := Begin(t.Context(), transactionRepo, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if tx.IndexPath != filepath.Clean(indexPath) || tx.IndexRole != role {
		t.Fatalf("fixture transaction index = %q (%s), want %q (%s)", tx.IndexPath, tx.IndexRole, filepath.Clean(indexPath), role)
	}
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
	if alternate && !bytes.Equal(fileBytes(t, repo.IndexPath), defaultBefore) {
		t.Fatal("fixture changed the returned repository's default index")
	}
	journal := mustReadJournal(t, tx.journalPath)
	if journal.IndexRole != role || journal.Original.IndexPath != filepath.Clean(indexPath) {
		t.Fatalf("fixture journal index = %q (%s), want %q (%s)", journal.Original.IndexPath, journal.IndexRole, filepath.Clean(indexPath), role)
	}
	return root, repo, tx, indexPath, defaultBefore
}

func indexOIDAtPath(t *testing.T, repo gitx.Repository, indexPath, path string) string {
	t.Helper()
	copy := repo
	copy.IndexPath = indexPath
	return indexOID(t, copy, path)
}

func indexContentAtPath(t *testing.T, repo gitx.Repository, indexPath, path string) string {
	t.Helper()
	oid := indexOIDAtPath(t, repo, indexPath, path)
	if oid == "" {
		return ""
	}
	return string(runGitIndex(t, repo, indexPath, "cat-file", "-p", oid))
}

func TestRecoverInterruptedRestageVerifiedAndIntendedProofs(t *testing.T) {
	parallelLeaseTest(t)
	for _, alternate := range []bool{false, true} {
		role := IndexReal
		if alternate {
			role = IndexAlternateStandalone
		}
		t.Run(role, func(t *testing.T) {
			// Role groups stay sequential inside the parallel top-level test so
			// their parallel leaves do not queue behind an extra parent barrier.
			t.Run("verified_checkpoint_restores", func(t *testing.T) {
				parallelLeaseTest(t)
				root, repo, tx, indexPath, defaultBefore := interruptedRestageIndexFixture(t, alternate, "interrupted-verified")
				lock := filepath.Join(filepath.Dir(tx.journalPath), ".lock")
				if err := os.Remove(lock); err != nil {
					t.Fatal(err)
				}
				journalBefore := fileBytes(t, tx.journalPath)
				indexBefore := fileBytes(t, indexPath)

				got, err := Recover(t.Context(), repo, true)
				if err != nil || got.State != "restored" || got.Journal != tx.journalPath {
					t.Fatalf("dry recovery = %+v, %v; want restored", got, err)
				}
				if _, err := os.Lstat(lock); !os.IsNotExist(err) {
					t.Fatalf("dry recovery created the lease: %v", err)
				}
				if !bytes.Equal(fileBytes(t, tx.journalPath), journalBefore) ||
					!bytes.Equal(fileBytes(t, indexPath), indexBefore) ||
					readTestFile(t, root, "a.txt") != "formatted\n" {
					t.Fatal("dry recovery changed durable evidence or live state")
				}

				got, err = Recover(t.Context(), repo, false)
				if err != nil || got.State != "restored" || got.Journal != tx.journalPath {
					t.Fatalf("real recovery = %+v, %v; want restored", got, err)
				}
				if readTestFile(t, root, "a.txt") != "staged\n" {
					t.Fatalf("restored worktree = %q, want the original staged content", readTestFile(t, root, "a.txt"))
				}
				if got := indexContentAtPath(t, repo, indexPath, "a.txt"); got != "staged\n" {
					t.Fatalf("restored index content = %q, want the original staged entry", got)
				}
				if _, err := os.Lstat(tx.journalPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("recovery kept the journal: %v", err)
				}
				if alternate && !bytes.Equal(fileBytes(t, repo.IndexPath), defaultBefore) {
					t.Fatal("alternate recovery changed the default index")
				}
			})

			t.Run("intended_without_verified_evidence_refuses", func(t *testing.T) {
				parallelLeaseTest(t)
				root, repo, tx, indexPath, _ := interruptedRestageIndexFixture(t, alternate, "interrupted-intended")
				journal := mustReadJournal(t, tx.journalPath)
				if journal.Intended == nil || journal.Verified == nil {
					t.Fatal("fixture journal is missing checkpoints")
				}
				pre := cloneCheckpoint(journal.Original)
				pre.Worktree = cloneMap(journal.Verified.Worktree)
				pre.Modes = cloneMap(journal.Verified.Modes)
				pre.Perms = cloneMap(journal.Verified.Perms)
				journal.Verified = &pre
				if err := persistJournal(tx.journalPath, journal); err != nil {
					t.Fatal(err)
				}
				intendedOID := journal.Intended.OIDs["a.txt"]
				verifiedOID := journal.Verified.OIDs["a.txt"]
				observedOID := indexOIDAtPath(t, repo, indexPath, "a.txt")
				if intendedOID == verifiedOID || observedOID != intendedOID {
					t.Fatalf("fixture must leave the live index matching intended %q, not verified %q (observed %q)", intendedOID, verifiedOID, observedOID)
				}
				journalBefore := fileBytes(t, tx.journalPath)
				backupBefore := fileBytes(t, tx.backupPath)
				indexBefore := fileBytes(t, indexPath)
				worktreeBefore := readTestFile(t, root, "a.txt")
				for _, dryRun := range []bool{true, false} {
					got, err := Recover(t.Context(), repo, dryRun)
					if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" {
						t.Fatalf("recovery (dry=%t) = %+v, %v; want recovery required", dryRun, got, err)
					}
					if !bytes.Equal(fileBytes(t, tx.journalPath), journalBefore) ||
						!bytes.Equal(fileBytes(t, tx.backupPath), backupBefore) ||
						!bytes.Equal(fileBytes(t, indexPath), indexBefore) ||
						readTestFile(t, root, "a.txt") != worktreeBefore {
						t.Fatalf("recovery (dry=%t) changed journal, backup, index, or worktree", dryRun)
					}
				}
			})
		})
	}
}

func restagingBeforeIndexWriteFixture(t *testing.T, alternate bool, id string) (string, gitx.Repository, *Transaction, string, []byte) {
	t.Helper()
	root, repo := seedRepository(t, seedCommittedOriginal)
	defaultBefore := fileBytes(t, repo.IndexPath)
	indexPath := repo.IndexPath
	if alternate {
		indexPath = filepath.Join(t.TempDir(), "alternate-index")
		runGitIndex(t, repo, indexPath, "read-tree", "HEAD")
		writeTestFile(t, root, "a.txt", "staged\n")
		runGitIndex(t, repo, indexPath, "add", "--", "a.txt")
		t.Setenv("GIT_INDEX_FILE", indexPath)
	} else {
		writeTestFile(t, root, "a.txt", "staged\n")
		stage(t, repo, "a.txt")
	}
	tx, err := Begin(t.Context(), repo, id)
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
	originalPath := os.Getenv("PATH")
	installFakeGit(t, "fail", fakeGitCommand("add", "-A"), nil)
	if err := tx.Restage(t.Context(), []string{"a.txt"}); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("Restage error = %v, want ErrRecoveryRequired from injected add failure", err)
	}
	t.Setenv("PATH", originalPath)
	if err := tx.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_INDEX_FILE", "")
	return root, repo, tx, indexPath, defaultBefore
}

// TestRecoverRestagingBeforeIndexWriteRestoresPreviousVerifiedState reproduces
// the window after the intended restaging checkpoint is durable but before Git
// writes the live index. The live index still matches the previous verified
// checkpoint, so recovery must restore that state rather than treating the
// intended checkpoint as proof.
func TestRecoverRestagingBeforeIndexWriteRestoresPreviousVerifiedState(t *testing.T) {
	for _, alternate := range []bool{false, true} {
		role := IndexReal
		if alternate {
			role = IndexAlternateStandalone
		}
		t.Run(role, func(t *testing.T) {
			root, repo, tx, indexPath, defaultBefore := restagingBeforeIndexWriteFixture(t, alternate, "before-index-write-"+role)
			journal := mustReadJournal(t, tx.journalPath)
			if journal.Phase != PhaseRestaging || journal.Intended == nil || journal.Verified == nil {
				t.Fatalf("journal = phase %q intended %v verified %v, want restaging with both checkpoints", journal.Phase, journal.Intended != nil, journal.Verified != nil)
			}
			intendedOID := journal.Intended.OIDs["a.txt"]
			verifiedOID := journal.Verified.OIDs["a.txt"]
			observedOID := indexOIDAtPath(t, repo, indexPath, "a.txt")
			if intendedOID == verifiedOID {
				t.Fatalf("intended and verified OIDs are both %q, want distinct checkpoints", intendedOID)
			}
			if observedOID != verifiedOID || observedOID == intendedOID {
				t.Fatalf("live index OID = %q, want previous verified %q, not intended %q", observedOID, verifiedOID, intendedOID)
			}
			if got := readTestFile(t, root, "a.txt"); got != "formatted\n" {
				t.Fatalf("worktree = %q, want the observed task output", got)
			}
			lock := filepath.Join(filepath.Dir(tx.journalPath), ".lock")
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			journalBefore := fileBytes(t, tx.journalPath)
			backupBefore := fileBytes(t, tx.backupPath)
			indexBefore := fileBytes(t, indexPath)

			got, err := Recover(t.Context(), repo, true)
			if err != nil || got.State != "restored" || got.Journal != tx.journalPath {
				t.Fatalf("dry recovery = %+v, %v; want restored", got, err)
			}
			if _, err := os.Lstat(lock); !os.IsNotExist(err) {
				t.Fatalf("dry recovery created the lease: %v", err)
			}
			if !bytes.Equal(fileBytes(t, tx.journalPath), journalBefore) ||
				!bytes.Equal(fileBytes(t, tx.backupPath), backupBefore) ||
				!bytes.Equal(fileBytes(t, indexPath), indexBefore) ||
				readTestFile(t, root, "a.txt") != "formatted\n" {
				t.Fatal("dry recovery changed durable evidence or live state")
			}

			got, err = Recover(t.Context(), repo, false)
			if err != nil || got.State != "restored" || got.Journal != tx.journalPath {
				t.Fatalf("real recovery = %+v, %v; want restored", got, err)
			}
			if readTestFile(t, root, "a.txt") != "staged\n" {
				t.Fatalf("restored worktree = %q, want the previous verified content", readTestFile(t, root, "a.txt"))
			}
			if got := indexContentAtPath(t, repo, indexPath, "a.txt"); got != "staged\n" {
				t.Fatalf("restored index content = %q, want the previous verified entry", got)
			}
			if _, err := os.Lstat(tx.journalPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("recovery kept the journal: %v", err)
			}
			if alternate && !bytes.Equal(fileBytes(t, repo.IndexPath), defaultBefore) {
				t.Fatal("alternate recovery changed the default index")
			}
		})
	}
}

func newSharedInterruptedRestageBaseline(t *testing.T) *sharedRecoveryBaseline {
	t.Helper()
	root, repo, tx := interruptedRestage(t)
	return newSharedRecoveryBaselineFrom(t, root, repo, tx, repo.IndexPath, "a.txt")
}

func TestRecoverTemporaryCommitBeforeHandoffPreservesEvidence(t *testing.T) {
	parallelLeaseTest(t)
	baseline := newSharedInterruptedRestageBaseline(t)
	phases := []string{
		PhasePrepared,
		PhaseIsolating,
		PhaseRunning,
		PhaseRestaging,
		PhaseRestoring,
		PhaseVerifying,
	}
	for _, phase := range phases {
		for _, dryRun := range []bool{true, false} {
			name := phase
			if dryRun {
				name += "_dry"
			}
			t.Run(name, func(t *testing.T) {
				if !baseline.matches(t, "before "+name) {
					t.FailNow()
				}
				t.Cleanup(func() {
					baseline.restoreJournal(t)
					baseline.matches(t, "after "+name+" cleanup")
				})
				mutateRecoveryGuardJournal(t, baseline.tx.journalPath, func(j *Journal) {
					j.Phase = phase
					j.IndexRole = IndexTemporaryCommit
				})
				journalBefore := fileBytes(t, baseline.tx.journalPath)
				backupBefore := fileBytes(t, baseline.tx.backupPath)
				indexBefore := fileBytes(t, baseline.repo.IndexPath)
				worktreeBefore := readTestFile(t, baseline.root, "a.txt")
				got, err := Recover(t.Context(), baseline.repo, dryRun)
				if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" {
					t.Fatalf("temporary-commit recovery (dry=%t) = %+v, %v; want recovery required", dryRun, got, err)
				}
				if !bytes.Equal(fileBytes(t, baseline.tx.journalPath), journalBefore) ||
					!bytes.Equal(fileBytes(t, baseline.tx.backupPath), backupBefore) ||
					!bytes.Equal(fileBytes(t, baseline.repo.IndexPath), indexBefore) ||
					readTestFile(t, baseline.root, "a.txt") != worktreeBefore {
					t.Fatalf("temporary-commit refusal (dry=%t) changed evidence", dryRun)
				}
			})
		}
	}
}

func TestRecoverRejectsUnsupportedIndexRolesDryAndReal(t *testing.T) {
	parallelLeaseTest(t)
	baseline := newSharedInterruptedRestageBaseline(t)
	for _, role := range []string{"", "parent_prepared", "not-a-role"} {
		for _, dryRun := range []bool{true, false} {
			name := role
			if name == "" {
				name = "empty"
			}
			if dryRun {
				name += "_dry"
			}
			t.Run(name, func(t *testing.T) {
				if !baseline.matches(t, "before "+name) {
					t.FailNow()
				}
				t.Cleanup(func() {
					baseline.restoreJournal(t)
					baseline.matches(t, "after "+name+" cleanup")
				})
				mutateRecoveryGuardJournal(t, baseline.tx.journalPath, func(j *Journal) { j.IndexRole = role })
				journalBefore := fileBytes(t, baseline.tx.journalPath)
				backupBefore := fileBytes(t, baseline.tx.backupPath)
				indexBefore := fileBytes(t, baseline.repo.IndexPath)
				worktreeBefore := readTestFile(t, baseline.root, "a.txt")
				got, err := Recover(t.Context(), baseline.repo, dryRun)
				if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "index_role") {
					t.Fatalf("unsupported role %q (dry=%t) = %+v, %v", role, dryRun, got, err)
				}
				if !bytes.Equal(fileBytes(t, baseline.tx.journalPath), journalBefore) ||
					!bytes.Equal(fileBytes(t, baseline.tx.backupPath), backupBefore) ||
					!bytes.Equal(fileBytes(t, baseline.repo.IndexPath), indexBefore) ||
					readTestFile(t, baseline.root, "a.txt") != worktreeBefore {
					t.Fatalf("unsupported role refusal (dry=%t) changed evidence", dryRun)
				}
			})
		}
	}
}

func TestRecoverAwaitingPostCommitIncompleteProofs(t *testing.T) {
	parallelLeaseTest(t)
	cases := []struct {
		name     string
		mutate   func(*Journal, postCommitFixture)
		fragment string
	}{
		{
			name: "destination_without_head",
			mutate: func(j *Journal, f postCommitFixture) {
				j.PostCommitIndex = f.Destination
				j.PostCommitHead = ""
			},
			fragment: "does not prove an owned post-commit destination and HEAD",
		},
		{
			name: "head_without_destination",
			mutate: func(j *Journal, f postCommitFixture) {
				j.PostCommitIndex = ""
				j.PostCommitHead = f.Commit
			},
			fragment: "no usable recorded post-commit index",
		},
	}
	for _, tc := range cases {
		for _, dryRun := range []bool{true, false} {
			name := tc.name
			if dryRun {
				name += "_dry"
			}
			t.Run(name, func(t *testing.T) {
				f := newPostCommitFixture(t)
				preparePostCommitGuardJournal(t, f, func(j *Journal) { tc.mutate(j, f) })
				journalBefore := fileBytes(t, f.JournalPath)
				destinationBefore := fileBytes(t, f.Destination)
				got, err := Recover(t.Context(), f.Repo, dryRun)
				if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), tc.fragment) {
					t.Fatalf("incomplete post-commit proof (dry=%t) = %+v, %v; want %q", dryRun, got, err, tc.fragment)
				}
				if !bytes.Equal(fileBytes(t, f.JournalPath), journalBefore) ||
					!bytes.Equal(fileBytes(t, f.Destination), destinationBefore) {
					t.Fatalf("incomplete proof refusal (dry=%t) changed evidence", dryRun)
				}
			})
		}
	}
}
