package txn

// Regression coverage for unrelated unmerged effective-index entries. Discovery
// omits unmerged-only paths, but an unchanged unrelated conflict still has one
// record for each stage; the preservation guard must compare every stage instead
// of refusing the conflict itself. Every fixture is a disposable real-Git
// repository under t.TempDir.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
)

// runGitIndexInput runs one Git command against an explicit effective index
// with stdin, matching runGitInput's environment for alternate-index fixtures.
func runGitIndexInput(t *testing.T, repo gitx.Repository, indexPath, input string, argv ...string) {
	t.Helper()
	copy := repo
	copy.IndexPath = indexPath
	runGitInput(t, copy, input, argv...)
}

// indexEntriesAt returns the parsed index records for one path without
// collapsing higher stages.
func indexEntriesAt(t *testing.T, repo gitx.Repository, indexPath, path string) []IndexEntry {
	t.Helper()
	copy := repo
	copy.IndexPath = indexPath
	output := runGit(t, copy, "--literal-pathspecs", "ls-files", "-z", "-s", "--", path)
	entries, err := parseIndexEntries(output)
	if err != nil {
		t.Fatalf("parse index entries for %q: %v", path, err)
	}
	return entries
}

// stagedUnmergedFixture creates a disposable repository where a.txt is an
// independently staged regular matched file and conflict.txt is an unrelated
// conflict left unmerged at stages 1, 2, and 3. For an alternate index it builds
// a separate index carrying those same conflict stages instead of changing the
// real index or the process environment. The returned repository keeps its
// default index; the returned index path is the explicit effective index for
// the transaction.
func stagedUnmergedFixture(t *testing.T, alternate bool) (string, gitx.Repository, string) {
	t.Helper()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "original\n")
	writeTestFile(t, root, "conflict.txt", "base\n")
	stage(t, repo, "a.txt", "conflict.txt")
	runGit(t, repo, "commit", "-m", "base")
	runGit(t, repo, "checkout", "-b", "other")
	writeTestFile(t, root, "conflict.txt", "other\n")
	// conflict.txt is the only modified tracked path, so -a stages exactly it.
	runGit(t, repo, "commit", "-a", "-m", "other")
	// The fixture has only its initial branch before creating other, so - returns to it.
	runGit(t, repo, "checkout", "-")
	writeTestFile(t, root, "conflict.txt", "current\n")
	runGit(t, repo, "commit", "-a", "-m", "current")
	if _, err := repo.Run(context.Background(), "merge", "other"); err == nil {
		t.Fatal("merge did not leave the fixture unmerged")
	}
	if !alternate {
		// Callers read and assert the three conflict stages from the effective index.
		writeTestFile(t, root, "a.txt", "matched\n")
		stage(t, repo, "a.txt")
		return root, repo, repo.IndexPath
	}
	conflict := indexEntriesAt(t, repo, repo.IndexPath, "conflict.txt")
	if len(conflict) != 3 {
		t.Fatalf("merge left %d conflict entries, want 3: %+v", len(conflict), conflict)
	}
	alternateIndex := filepath.Join(repo.GitDir, "alt-index")
	var input strings.Builder
	// A mode-0 line removes any stage-0 entry first; its object ID only needs to
	// be well formed, so reuse the stage-1 object already read from the conflict.
	fmt.Fprintf(&input, "0 %s\tconflict.txt\n", conflict[0].OID)
	for _, entry := range conflict {
		fmt.Fprintf(&input, "%s %s %s\tconflict.txt\n", entry.Mode, entry.OID, entry.Stage)
	}
	runGitIndexInput(t, repo, alternateIndex, input.String(), "update-index", "--index-info")
	writeTestFile(t, root, "a.txt", "matched\n")
	runGitIndex(t, repo, alternateIndex, "add", "--", "a.txt")
	return root, repo, alternateIndex
}

// beginUnmergedTransaction starts a transaction against the explicit effective
// index on a local repository value without changing the process environment,
// then proves the transaction and prepared journal use that index for the
// expected standalone role.
func beginUnmergedTransaction(t *testing.T, repo gitx.Repository, indexPath, id string, alternate bool) *Transaction {
	t.Helper()
	role := IndexReal
	if alternate {
		role = IndexAlternateStandalone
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
	journal := mustReadJournal(t, tx.journalPath)
	if journal.IndexRole != role || journal.Original.IndexPath != filepath.Clean(indexPath) {
		t.Fatalf("fixture journal index = %q (%s), want %q (%s)", journal.Original.IndexPath, journal.IndexRole, filepath.Clean(indexPath), role)
	}
	return tx
}

// preparedUnmergedTransaction returns a prepared transaction over the
// three-stage conflict fixture.
func preparedUnmergedTransaction(t *testing.T, alternate bool) (gitx.Repository, *Transaction, string) {
	t.Helper()
	_, repo, indexPath := stagedUnmergedFixture(t, alternate)
	tx := beginUnmergedTransaction(t, repo, indexPath, "unmerged-index", alternate)
	if err := tx.Prepare(t.Context(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	return repo, tx, indexPath
}

// preparedSoleStageTransaction returns a prepared transaction whose unrelated
// conflict.txt has only stage 1 in the effective index, so a later stage can be
// added or a changed stage exercised.
func preparedSoleStageTransaction(t *testing.T, alternate bool) (gitx.Repository, *Transaction, string) {
	t.Helper()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "original\n")
	writeTestFile(t, root, "conflict.txt", "base\n")
	stage(t, repo, "a.txt", "conflict.txt")
	runGit(t, repo, "commit", "-m", "base")
	oid := strings.TrimSpace(string(runGit(t, repo, "rev-parse", ":conflict.txt")))
	input := fmt.Sprintf("0 %s\tconflict.txt\n100644 %s 1\tconflict.txt\n", oid, oid)
	indexPath := repo.IndexPath
	if alternate {
		indexPath = filepath.Join(repo.GitDir, "alt-index")
	}
	runGitIndexInput(t, repo, indexPath, input, "update-index", "--index-info")
	writeTestFile(t, root, "a.txt", "matched\n")
	runGitIndex(t, repo, indexPath, "add", "--", "a.txt")
	tx := beginUnmergedTransaction(t, repo, indexPath, "unmerged-sole-stage", alternate)
	if err := tx.Prepare(t.Context(), []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	return repo, tx, indexPath
}

// TestUnrelatedUnmergedIndexIsPreserved proves a real-Git staged matched file
// commits transactionally while an unchanged unrelated conflict keeps all three
// stages across restaging and finalization for both standalone index roles.
func TestUnrelatedUnmergedIndexIsPreserved(t *testing.T) {
	parallelLeaseTest(t)
	ctx := context.Background()
	for _, alternate := range []bool{false, true} {
		role := IndexReal
		if alternate {
			role = IndexAlternateStandalone
		}
		t.Run(role, func(t *testing.T) {
			parallelLeaseTest(t)
			root, repo, indexPath := stagedUnmergedFixture(t, alternate)
			defaultIndex := repo.IndexPath
			defaultBefore := fileBytes(t, defaultIndex)
			discovered := runGitIndex(t, repo, indexPath, "--literal-pathspecs", "diff", "--cached", "--name-only", "-z", "--diff-filter=ACMR")
			if string(discovered) != "a.txt\x00" {
				t.Fatalf("ACMR discovery = %q, want only the independently staged matched file", discovered)
			}
			before := indexEntriesAt(t, repo, indexPath, "conflict.txt")
			if len(before) != 3 {
				t.Fatalf("conflict stages before transaction = %+v, want 3", before)
			}

			tx := beginUnmergedTransaction(t, repo, indexPath, "unmerged-preserved", alternate)
			if err := tx.Prepare(ctx, []string{"a.txt"}); err != nil {
				t.Fatal(err)
			}
			if err := tx.StartTasks(ctx); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, root, "a.txt", "task output\n")
			if err := tx.ObserveTasks(ctx); err != nil {
				t.Fatal(err)
			}
			if err := tx.Restage(ctx, []string{"a.txt"}); err != nil {
				t.Fatalf("Restage() = %v, want unchanged unrelated unmerged stages preserved", err)
			}
			if after := indexEntriesAt(t, repo, indexPath, "conflict.txt"); !reflect.DeepEqual(after, before) {
				t.Fatalf("conflict stages after restage = %+v, want %+v", after, before)
			}

			completeTransaction(t, tx, []string{"a.txt"})
			if after := indexEntriesAt(t, repo, indexPath, "conflict.txt"); !reflect.DeepEqual(after, before) {
				t.Fatalf("conflict stages after finalization = %+v, want %+v", after, before)
			}
			if got := indexContentAtPath(t, repo, indexPath, "a.txt"); got != "task output\n" {
				t.Fatalf("final matched index content = %q, want the task output", got)
			}
			if alternate && !bytes.Equal(fileBytes(t, defaultIndex), defaultBefore) {
				t.Fatal("alternate transaction changed the default index")
			}
		})
	}
}

// TestVerifyUnrelatedUnmergedIndexRefusals proves the preservation guard checks
// each stage's path, mode, and object identity: changing a stage's object or
// mode and removing a stage must all be refused, while a sole-stage baseline
// allows the gained-stage refusal to be exercised.
func TestVerifyUnrelatedUnmergedIndexRefusals(t *testing.T) {
	parallelLeaseTest(t)
	ctx := context.Background()
	for _, alternate := range []bool{false, true} {
		role := IndexReal
		if alternate {
			role = IndexAlternateStandalone
		}
		t.Run(role, func(t *testing.T) {
			t.Run("changed stage object", func(t *testing.T) {
				parallelLeaseTest(t)
				repo, tx, indexPath := preparedUnmergedTransaction(t, alternate)
				before := indexEntriesAt(t, repo, indexPath, "conflict.txt")
				if len(before) != 3 {
					t.Fatalf("conflict stages = %+v, want 3", before)
				}
				stage1, stage2 := before[0], before[1]
				if stage1.Stage != "1" || stage2.Stage != "2" || stage1.OID == stage2.OID {
					t.Fatalf("fixture stages = %+v, want distinct stage 1 and stage 2 objects", before)
				}
				runGitIndexInput(t, repo, indexPath, fmt.Sprintf("%s %s 1\tconflict.txt\n", stage1.Mode, stage2.OID), "update-index", "--index-info")
				mutated := indexEntriesAt(t, repo, indexPath, "conflict.txt")
				if len(mutated) != 3 || mutated[0].Stage != "1" || mutated[0].OID != stage2.OID || mutated[1] != before[1] || mutated[2] != before[2] {
					t.Fatalf("changed stage object fixture = %+v, want stage 1 object %s", mutated, stage2.OID)
				}
				requireRecovery(t, tx.verifyUnrelatedIndex(ctx), `index entry "conflict.txt" changed outside the matched set`)
			})

			t.Run("changed stage mode", func(t *testing.T) {
				parallelLeaseTest(t)
				repo, tx, indexPath := preparedUnmergedTransaction(t, alternate)
				before := indexEntriesAt(t, repo, indexPath, "conflict.txt")
				if len(before) != 3 || before[0].Stage != "1" {
					t.Fatalf("conflict stages = %+v, want 3", before)
				}
				runGitIndexInput(t, repo, indexPath, fmt.Sprintf("100755 %s 1\tconflict.txt\n", before[0].OID), "update-index", "--index-info")
				mutated := indexEntriesAt(t, repo, indexPath, "conflict.txt")
				if len(mutated) != 3 || mutated[0].Mode != "100755" || mutated[0].Stage != "1" || mutated[0].OID != before[0].OID || mutated[1] != before[1] || mutated[2] != before[2] {
					t.Fatalf("changed stage mode fixture = %+v, want stage 1 mode 100755", mutated)
				}
				requireRecovery(t, tx.verifyUnrelatedIndex(ctx), `index entry "conflict.txt" changed outside the matched set`)
			})

			t.Run("removed stage", func(t *testing.T) {
				parallelLeaseTest(t)
				repo, tx, indexPath := preparedUnmergedTransaction(t, alternate)
				before := indexEntriesAt(t, repo, indexPath, "conflict.txt")
				if len(before) != 3 {
					t.Fatalf("conflict stages = %+v, want 3", before)
				}
				runGitIndex(t, repo, indexPath, "update-index", "--force-remove", "--", "conflict.txt")
				var input strings.Builder
				for _, entry := range before {
					if entry.Stage == "2" {
						continue
					}
					fmt.Fprintf(&input, "%s %s %s\tconflict.txt\n", entry.Mode, entry.OID, entry.Stage)
				}
				runGitIndexInput(t, repo, indexPath, input.String(), "update-index", "--index-info")
				mutated := indexEntriesAt(t, repo, indexPath, "conflict.txt")
				if len(mutated) != 2 || mutated[0] != before[0] || mutated[1] != before[2] {
					t.Fatalf("removed stage fixture = %+v, want stages 1 and 3 unchanged", mutated)
				}
				requireRecovery(t, tx.verifyUnrelatedIndex(ctx), `index entry "conflict.txt" changed outside the matched set`)
			})

			t.Run("added stage", func(t *testing.T) {
				parallelLeaseTest(t)
				repo, tx, indexPath := preparedSoleStageTransaction(t, alternate)
				before := indexEntriesAt(t, repo, indexPath, "conflict.txt")
				if len(before) != 1 || before[0].Stage != "1" {
					t.Fatalf("sole-stage fixture = %+v, want one stage 1 entry", before)
				}
				runGitIndexInput(t, repo, indexPath, fmt.Sprintf("%s %s 2\tconflict.txt\n", before[0].Mode, before[0].OID), "update-index", "--index-info")
				mutated := indexEntriesAt(t, repo, indexPath, "conflict.txt")
				wantStage2 := IndexEntry{Mode: before[0].Mode, OID: before[0].OID, Stage: "2", Path: "conflict.txt"}
				if len(mutated) != 2 || mutated[0] != before[0] || mutated[1] != wantStage2 {
					t.Fatalf("added stage fixture = %+v, want stages 1 and 2", mutated)
				}
				requireRecovery(t, tx.verifyUnrelatedIndex(ctx), `gained the unrelated entry "conflict.txt"`)
			})
		})
	}
}

// interruptedUnmergedRestage drives a disposable unmerged-conflict repository to
// a closed interrupted-restage journal so Recover can be exercised against an
// unchanged unrelated conflict for both standalone index roles.
func interruptedUnmergedRestage(t *testing.T, alternate bool) (string, gitx.Repository, *Transaction, string, []byte) {
	t.Helper()
	ctx := context.Background()
	root, repo, indexPath := stagedUnmergedFixture(t, alternate)
	defaultIndex := repo.IndexPath
	defaultBefore := fileBytes(t, defaultIndex)
	tx := beginUnmergedTransaction(t, repo, indexPath, "recover-unmerged", alternate)
	if err := tx.Prepare(ctx, []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.IsolateUnstaged(ctx, []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a.txt", "formatted\n")
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Restage(ctx, []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Close(); err != nil {
		t.Fatal(err)
	}
	return root, repo, tx, indexPath, defaultBefore
}

// TestRecoverPreservesUnrelatedUnmergedIndex proves dry and real recovery both
// restore the matched entry while preserving every unrelated conflict stage.
func TestRecoverPreservesUnrelatedUnmergedIndex(t *testing.T) {
	parallelLeaseTest(t)
	for _, alternate := range []bool{false, true} {
		role := IndexReal
		if alternate {
			role = IndexAlternateStandalone
		}
		t.Run(role, func(t *testing.T) {
			parallelLeaseTest(t)
			root, repo, tx, indexPath, defaultBefore := interruptedUnmergedRestage(t, alternate)
			before := indexEntriesAt(t, repo, indexPath, "conflict.txt")
			if len(before) != 3 {
				t.Fatalf("conflict stages before recovery = %+v, want 3", before)
			}
			journalBefore := fileBytes(t, tx.journalPath)
			indexBefore := fileBytes(t, indexPath)

			got, err := Recover(t.Context(), repo, true)
			if err != nil || got.State != "restored" || got.Journal != tx.journalPath {
				t.Fatalf("dry recovery = %+v, %v; want restored", got, err)
			}
			if !bytes.Equal(fileBytes(t, tx.journalPath), journalBefore) ||
				!bytes.Equal(fileBytes(t, indexPath), indexBefore) ||
				readTestFile(t, root, "a.txt") != "formatted\n" {
				t.Fatal("dry recovery changed journal, index, or worktree")
			}
			if after := indexEntriesAt(t, repo, indexPath, "conflict.txt"); !reflect.DeepEqual(after, before) {
				t.Fatalf("dry recovery changed conflict stages: %+v -> %+v", before, after)
			}
			if alternate && !bytes.Equal(fileBytes(t, repo.IndexPath), defaultBefore) {
				t.Fatal("dry alternate recovery changed the default index")
			}

			got, err = Recover(t.Context(), repo, false)
			if err != nil || got.State != "restored" || got.Journal != tx.journalPath {
				t.Fatalf("real recovery = %+v, %v; want restored", got, err)
			}
			if got := indexContentAtPath(t, repo, indexPath, "a.txt"); got != "matched\n" {
				t.Fatalf("restored matched index content = %q, want the original staged content", got)
			}
			if got := readTestFile(t, root, "a.txt"); got != "matched\n" {
				t.Fatalf("restored matched worktree = %q, want the original staged content", got)
			}
			if after := indexEntriesAt(t, repo, indexPath, "conflict.txt"); !reflect.DeepEqual(after, before) {
				t.Fatalf("recovery changed conflict stages: %+v -> %+v", before, after)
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

// TestRecoverRefusesChangedUnrelatedUnmergedStage proves the recovery safety
// proof still refuses a changed unrelated conflict stage and preserves the
// journal, backup, effective index, and matched worktree for dry and real runs.
func TestRecoverRefusesChangedUnrelatedUnmergedStage(t *testing.T) {
	parallelLeaseTest(t)
	for _, alternate := range []bool{false, true} {
		role := IndexReal
		if alternate {
			role = IndexAlternateStandalone
		}
		t.Run(role, func(t *testing.T) {
			parallelLeaseTest(t)
			root, repo, tx, indexPath, defaultBefore := interruptedUnmergedRestage(t, alternate)
			before := indexEntriesAt(t, repo, indexPath, "conflict.txt")
			if len(before) != 3 {
				t.Fatalf("conflict stages = %+v, want 3", before)
			}
			runGitIndexInput(t, repo, indexPath, fmt.Sprintf("100755 %s 1\tconflict.txt\n", before[0].OID), "update-index", "--index-info")
			mutated := indexEntriesAt(t, repo, indexPath, "conflict.txt")
			if len(mutated) != 3 || mutated[0].Mode != "100755" || mutated[0].Stage != "1" || mutated[0].OID != before[0].OID || mutated[1] != before[1] || mutated[2] != before[2] {
				t.Fatalf("recovery refusal fixture = %+v, want stage 1 mode 100755", mutated)
			}
			journalBefore := fileBytes(t, tx.journalPath)
			backupBefore := fileBytes(t, tx.backupPath)
			indexBefore := fileBytes(t, indexPath)
			for _, dryRun := range []bool{true, false} {
				got, err := Recover(t.Context(), repo, dryRun)
				if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" {
					t.Fatalf("recovery (dry=%t) = %+v, %v; want recovery required", dryRun, got, err)
				}
				if !bytes.Equal(fileBytes(t, tx.journalPath), journalBefore) ||
					!bytes.Equal(fileBytes(t, tx.backupPath), backupBefore) ||
					!bytes.Equal(fileBytes(t, indexPath), indexBefore) ||
					readTestFile(t, root, "a.txt") != "formatted\n" {
					t.Fatalf("recovery refusal (dry=%t) changed journal, backup, index, or worktree", dryRun)
				}
				if alternate && !bytes.Equal(fileBytes(t, repo.IndexPath), defaultBefore) {
					t.Fatalf("alternate recovery refusal (dry=%t) changed the default index", dryRun)
				}
			}
		})
	}
}
