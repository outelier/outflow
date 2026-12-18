package txn

// Regression coverage for a standalone-index recovery interrupted after it
// restored and verified the original index and worktree but before it published
// the terminal committed journal. Every fixture is a disposable real-Git
// repository under t.TempDir; durable state is produced by the production
// recovery steps themselves. Refusal cases that only mutate the transaction
// journal share one baseline fixture per index role and restore its exact
// journal bytes between sequential subtests; all other cases keep fresh
// independent fixtures.

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
)

// stopRecoveryAfterOriginalWorktreeRestore drives the production recovery
// steps up to the point immediately after the restored original worktree is
// verified and releases the lease without publishing the terminal journal.
func stopRecoveryAfterOriginalWorktreeRestore(t *testing.T, repo gitx.Repository, tx *Transaction) {
	t.Helper()
	ctx := context.Background()
	journal, err := readJournal(tx.journalPath)
	if err != nil {
		t.Fatal(err)
	}
	tr := &Transaction{Repo: &repo, Root: repo.Root, journalPath: tx.journalPath}
	if err := tr.acquireJournalLease(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	if err := tr.admitJournal(journal); err != nil {
		t.Fatal(err)
	}
	tr.Original = journal.Original
	tr.IndexPath = tr.Original.IndexPath
	paths, err := validateMatched(journal.Files)
	if err != nil {
		t.Fatal(err)
	}
	if journal.Verified == nil {
		t.Fatal("interrupted fixture lacks a verified checkpoint")
	}
	tr.matched = paths
	tr.Verified = *journal.Verified

	compare, err := tr.rollbackComparison(ctx)
	if err != nil {
		t.Fatal(err)
	}
	changes, err := compare(ctx)
	if err != nil || len(changes) == 0 {
		t.Fatalf("initial comparison = %+v, %v; want an index rewrite", changes, err)
	}
	journal.Phase, journal.Intended = PhaseRestoring, &tr.Original
	if err := persistJournal(tr.journalPath, journal); err != nil {
		t.Fatal(err)
	}
	if err := tr.compareAndUpdateIndex(ctx, compare); err != nil {
		t.Fatal(err)
	}
	if err := tr.observeRecoveredIndex(ctx); err != nil {
		t.Fatal(err)
	}
	journal.Verified = &tr.Verified
	if err := persistJournal(tr.journalPath, journal); err != nil {
		t.Fatal(err)
	}
	if err := tr.checkProtected(ctx, tr.Verified); err != nil {
		t.Fatal(err)
	}
	if err := tr.verifyMatchedWorktree(ctx, tr.Verified); err != nil {
		t.Fatal(err)
	}
	if err := tr.restoreOriginalWorktree(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tr.verifyMatchedWorktree(ctx, tr.Original); err != nil {
		t.Fatal(err)
	}
	if err := tr.checkProtected(ctx, tr.Verified); err != nil {
		t.Fatal(err)
	}
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
}

// interruptedOriginalRecoveryFixture returns a durable restoring journal left
// by an interrupted standalone-index recovery whose original index and matched
// worktree are already restored.
func interruptedOriginalRecoveryFixture(t *testing.T, alternate bool, id string) (string, gitx.Repository, *Transaction, string, []byte) {
	t.Helper()
	root, repo, tx, indexPath, defaultBefore := interruptedRestageIndexFixture(t, alternate, id)
	stopRecoveryAfterOriginalWorktreeRestore(t, repo, tx)
	return root, repo, tx, indexPath, defaultBefore
}

// sharedRecoveryBaseline is one real-Git interrupted recovery fixture shared by
// the journal-only refusal cases for a single index role. The parent test owns
// it, so its transaction directory and cleanups live until every subtest using
// it has finished; those subtests run sequentially because they mutate the same
// journal.
type sharedRecoveryBaseline struct {
	root         string
	repo         gitx.Repository
	tx           *Transaction
	indexPath    string
	defaultIndex []byte
	journal      []byte
	backup       []byte
	index        []byte
	worktrees    map[string]string
}

func newSharedRecoveryBaseline(t *testing.T, alternate bool, id string) *sharedRecoveryBaseline {
	t.Helper()
	root, repo, tx, indexPath, _ := interruptedOriginalRecoveryFixture(t, alternate, id)
	return newSharedRecoveryBaselineFrom(t, root, repo, tx, indexPath, "a.txt")
}

func newSharedRecoveryBaselineFrom(t *testing.T, root string, repo gitx.Repository, tx *Transaction, indexPath string, worktrees ...string) *sharedRecoveryBaseline {
	t.Helper()
	contents := make(map[string]string, len(worktrees))
	for _, name := range worktrees {
		contents[name] = readTestFile(t, root, name)
	}
	baseline := &sharedRecoveryBaseline{
		root:         root,
		repo:         repo,
		tx:           tx,
		indexPath:    indexPath,
		defaultIndex: fileBytes(t, repo.IndexPath),
		journal:      fileBytes(t, tx.journalPath),
		backup:       fileBytes(t, tx.backupPath),
		index:        fileBytes(t, indexPath),
		worktrees:    contents,
	}
	if !baseline.matches(t, "baseline creation") {
		t.Fatal("shared recovery baseline is not internally consistent")
	}
	return baseline
}

// matches verifies the exact durable journal, index backup, effective index,
// default repository index, and matched worktree bytes against the baseline.
// It intentionally does not snapshot Git refs, file modes, or the test-owned
// .lock diagnostic metadata: real recovery updates that lock metadata while
// holding the lease, and these baselines cover durable evidence bytes only.
func (b *sharedRecoveryBaseline) matches(t *testing.T, when string) bool {
	t.Helper()
	ok := true
	for _, check := range []struct {
		name string
		path string
		want []byte
	}{
		{"durable journal", b.tx.journalPath, b.journal},
		{"index backup", b.tx.backupPath, b.backup},
		{"effective index", b.indexPath, b.index},
		{"default index", b.repo.IndexPath, b.defaultIndex},
	} {
		got, err := os.ReadFile(check.path)
		if err != nil {
			t.Errorf("%s: read shared baseline %s: %v", when, check.name, err)
			ok = false
			continue
		}
		if !bytes.Equal(got, check.want) {
			t.Errorf("%s: shared baseline %s changed", when, check.name)
			ok = false
		}
	}
	for _, name := range slices.Sorted(maps.Keys(b.worktrees)) {
		got, err := os.ReadFile(filepath.Join(b.root, filepath.FromSlash(name)))
		if err != nil {
			t.Errorf("%s: read shared baseline worktree %s: %v", when, name, err)
			ok = false
			continue
		}
		if want := b.worktrees[name]; string(got) != want {
			t.Errorf("%s: shared baseline worktree %s = %q, want %q", when, name, got, want)
			ok = false
		}
	}
	return ok
}

// restoreJournal writes the exact baseline journal bytes and validates the
// restoration. It is registered as subtest cleanup so a failed case cannot leak
// its journal mutation into the next shared case.
func (b *sharedRecoveryBaseline) restoreJournal(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(b.tx.journalPath, b.journal, 0o600); err != nil {
		t.Errorf("restore shared baseline journal: %v", err)
		return
	}
	got, err := os.ReadFile(b.tx.journalPath)
	if err != nil {
		t.Errorf("validate restored shared baseline journal: %v", err)
		return
	}
	if !bytes.Equal(got, b.journal) {
		t.Errorf("restored shared baseline journal = %d bytes, want exact %d-byte baseline", len(got), len(b.journal))
	}
}

// withSharedReadOnlyBaseline runs one provably read-only case against a
// parent-owned baseline. It verifies the exact durable evidence bytes before
// the case and revalidates them during cleanup, even when the case fails. It
// never resets Git refs, index bytes, worktree bytes, or journal bytes, because
// a shared case must leave all of them untouched for the next case. The
// baseline deliberately excludes Git refs/modes and the .lock diagnostic file,
// which real recovery updates while holding the test-owned journal lease.
func withSharedReadOnlyBaseline(t *testing.T, name string, baseline *sharedRecoveryBaseline, run func()) {
	t.Helper()
	if !baseline.matches(t, "before "+name) {
		t.FailNow()
	}
	t.Cleanup(func() {
		baseline.matches(t, "after "+name+" cleanup")
	})
	run()
}

func assertUnprovenOriginalStateRefusal(t *testing.T, want, root string, repo gitx.Repository, tx *Transaction, indexPath string) {
	t.Helper()
	journalBefore := fileBytes(t, tx.journalPath)
	indexBefore := fileBytes(t, indexPath)
	worktreeBefore := readTestFile(t, root, "a.txt")
	backupBytes, backupErr := os.ReadFile(tx.backupPath)
	backupMissing := errors.Is(backupErr, os.ErrNotExist)
	if backupErr != nil && !backupMissing {
		t.Fatalf("read backup before refusal: %v", backupErr)
	}
	for _, dryRun := range []bool{true, false} {
		got, err := Recover(t.Context(), repo, dryRun)
		if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), want) {
			t.Fatalf("recovery (dry=%t) = %+v, %v; want recovery required containing %q", dryRun, got, err, want)
		}
		if !bytes.Equal(fileBytes(t, tx.journalPath), journalBefore) ||
			!bytes.Equal(fileBytes(t, indexPath), indexBefore) ||
			readTestFile(t, root, "a.txt") != worktreeBefore {
			t.Fatalf("recovery (dry=%t) changed the journal, index, or worktree", dryRun)
		}
		if backupMissing {
			if _, err := os.Lstat(tx.backupPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("recovery (dry=%t) recreated the missing backup: %v", dryRun, err)
			}
		} else if !bytes.Equal(fileBytes(t, tx.backupPath), backupBytes) {
			t.Fatalf("recovery (dry=%t) changed the index backup", dryRun)
		}
	}
}

func TestRecoverResumesOriginalStateAfterInterruptedWorktreeRestore(t *testing.T) {
	parallelLeaseTest(t)
	for _, alternate := range []bool{false, true} {
		role := IndexReal
		if alternate {
			role = IndexAlternateStandalone
		}
		for _, dryRun := range []bool{true, false} {
			mode := "real"
			if dryRun {
				mode = "dry"
			}
			t.Run(role+"/"+mode, func(t *testing.T) {
				parallelLeaseTest(t)
				id := "interrupted-original-" + role + "-" + mode
				root, repo, tx, indexPath, defaultBefore := interruptedOriginalRecoveryFixture(t, alternate, id)
				durable := mustReadJournal(t, tx.journalPath)
				if durable.Phase != PhaseRestoring || durable.Verified == nil || durable.Intended == nil {
					t.Fatalf("durable journal = phase %q verified %v intended %v, want restoring with both checkpoints",
						durable.Phase, durable.Verified != nil, durable.Intended != nil)
				}
				if durable.Verified.Worktree["a.txt"] == durable.Original.Worktree["a.txt"] {
					t.Fatal("fixture must leave the verified checkpoint at the task result, not the original worktree")
				}
				if durable.Verified.IndexSHA256 != fileSHA(t, indexPath) ||
					durable.Verified.OIDs["a.txt"] != durable.Original.OIDs["a.txt"] {
					t.Fatal("fixture must persist the recovered original index checkpoint with the task worktree")
				}
				if got := readTestFile(t, root, "a.txt"); got != "staged\n" {
					t.Fatalf("fixture worktree = %q, want the restored original", got)
				}
				if got := indexContentAtPath(t, repo, indexPath, "a.txt"); got != "staged\n" {
					t.Fatalf("fixture index content = %q, want the restored original", got)
				}

				journalBefore := fileBytes(t, tx.journalPath)
				backupBefore := fileBytes(t, tx.backupPath)
				indexBefore := fileBytes(t, indexPath)
				worktreeBefore := readTestFile(t, root, "a.txt")

				got, err := Recover(t.Context(), repo, dryRun)
				if err != nil || got.State != "restored" || got.Journal != tx.journalPath {
					t.Fatalf("recovery (dry=%t) = %+v, %v; want restored", dryRun, got, err)
				}
				if dryRun {
					if !bytes.Equal(fileBytes(t, tx.journalPath), journalBefore) ||
						!bytes.Equal(fileBytes(t, tx.backupPath), backupBefore) ||
						!bytes.Equal(fileBytes(t, indexPath), indexBefore) ||
						readTestFile(t, root, "a.txt") != worktreeBefore {
						t.Fatal("dry recovery changed durable evidence or live state")
					}
				} else {
					if readTestFile(t, root, "a.txt") != "staged\n" {
						t.Fatalf("restored worktree = %q, want the original staged content", readTestFile(t, root, "a.txt"))
					}
					if value := indexContentAtPath(t, repo, indexPath, "a.txt"); value != "staged\n" {
						t.Fatalf("restored index content = %q, want the original staged entry", value)
					}
					if _, err := os.Lstat(tx.journalPath); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("recovery kept the journal: %v", err)
					}
					if _, err := os.Lstat(tx.Dir); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("recovery kept the transaction directory: %v", err)
					}
				}
				if alternate && !bytes.Equal(fileBytes(t, repo.IndexPath), defaultBefore) {
					t.Fatal("alternate recovery changed the default index")
				}
			})
		}
	}
}

func TestRecoverRefusesUnprovenOriginalStateEvidence(t *testing.T) {
	parallelLeaseTest(t)
	cases := []struct {
		name        string
		mutate      func(t *testing.T, root string, repo gitx.Repository, tx *Transaction, indexPath string)
		want        string
		journalOnly bool
	}{
		{
			name: "worktree_changed",
			mutate: func(t *testing.T, root string, _ gitx.Repository, _ *Transaction, _ string) {
				writeTestFile(t, root, "a.txt", "foreign\n")
			},
			want: "matched worktree content changed",
		},
		{
			name: "index_changed",
			mutate: func(t *testing.T, root string, repo gitx.Repository, _ *Transaction, indexPath string) {
				writeTestFile(t, root, "b.txt", "foreign\n")
				runGitIndex(t, repo, indexPath, "add", "--", "b.txt")
			},
			want: "effective index changed outside the transaction",
		},
		{
			name: "missing_backup",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				if err := os.Remove(tx.backupPath); err != nil {
					t.Fatal(err)
				}
			},
			want: "is missing",
		},
		{
			name: "corrupt_backup",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				if err := os.WriteFile(tx.backupPath, []byte("corrupt backup\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: "does not match the original index",
		},
		{
			name: "missing_original_object",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				journal := mustReadJournal(t, tx.journalPath)
				oid := journal.Original.Worktree["a.txt"]
				if oid == "" {
					t.Fatal("fixture original checkpoint lacks the matched worktree object")
				}
				objectPath := filepath.Join(tx.Dir, "reconcile", "objects", oid[:2], oid[2:])
				if err := os.Remove(objectPath); err != nil {
					t.Fatal(err)
				}
			},
			want: `original snapshot for "a.txt" is unavailable`,
		},
		{
			name: "protected_head_changed",
			mutate: func(t *testing.T, _ string, repo gitx.Repository, tx *Transaction, indexPath string) {
				journal := mustReadJournal(t, tx.journalPath)
				treeIndex := filepath.Join(t.TempDir(), "tree-index")
				if err := os.WriteFile(treeIndex, fileBytes(t, indexPath), 0o600); err != nil {
					t.Fatal(err)
				}
				tree := strings.TrimSpace(string(runGitIndex(t, repo, treeIndex, "write-tree")))
				next := strings.TrimSpace(string(runGit(t, repo, "commit-tree", tree, "-m", "foreign head")))
				runGit(t, repo, "update-ref", "refs/heads/"+journal.Original.Branch, next)
			},
			want: "HEAD changed",
		},
		{
			name: "unrelated_index_changed_with_matching_verified_digest",
			mutate: func(t *testing.T, root string, repo gitx.Repository, tx *Transaction, indexPath string) {
				writeTestFile(t, root, "b.txt", "foreign\n")
				runGitIndex(t, repo, indexPath, "add", "--", "b.txt")
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) {
					j.Verified.IndexSHA256 = sha256Hex(fileBytes(t, indexPath))
				})
			},
			want: `index gained the unrelated entry "b.txt"`,
		},
		{
			name: "missing_verified_permission",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { delete(j.Verified.Perms, "a.txt") })
			},
			want:        `no recorded permission for "a.txt"`,
			journalOnly: true,
		},
		{
			name: "nil_verified_permissions",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { j.Verified.Perms = nil })
			},
			want:        `no recorded permission for "a.txt"`,
			journalOnly: true,
		},
		{
			name: "malformed_verified_permission",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { j.Verified.Perms["a.txt"] = "not-octal" })
			},
			want:        "invalid recorded permission",
			journalOnly: true,
		},
		{
			name: "empty_verified_permission",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { j.Verified.Perms["a.txt"] = "" })
			},
			want:        `no recorded permission for "a.txt"`,
			journalOnly: true,
		},
		{
			name: "deleted_verified_mode",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) {
					j.Verified.Worktree["a.txt"] = ""
					j.Verified.Modes["a.txt"] = "100644"
					j.Verified.Perms["a.txt"] = ""
				})
			},
			want:        `mode for "a.txt" is inconsistent with a deleted path`,
			journalOnly: true,
		},
		{
			name: "deleted_verified_permission",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) {
					j.Verified.Worktree["a.txt"] = ""
					j.Verified.Modes["a.txt"] = ""
					j.Verified.Perms["a.txt"] = "644"
				})
			},
			want:        `permission for "a.txt" is inconsistent with a deleted path`,
			journalOnly: true,
		},
		{
			name: "missing_verified_worktree_entry",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { delete(j.Verified.Worktree, "a.txt") })
			},
			want:        `missing the worktree entry for "a.txt"`,
			journalOnly: true,
		},
		{
			name: "invalid_verified_worktree_entry",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { j.Verified.Worktree["a.txt"] = "not-an-object-id" })
			},
			want:        `worktree entry for "a.txt" is invalid`,
			journalOnly: true,
		},
		{
			name: "missing_verified_mode_entry",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { delete(j.Verified.Modes, "a.txt") })
			},
			want:        `missing the mode entry for "a.txt"`,
			journalOnly: true,
		},
		{
			name: "invalid_verified_mode",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { j.Verified.Modes["a.txt"] = "120000" })
			},
			want:        `mode for "a.txt" is invalid`,
			journalOnly: true,
		},
		{
			name: "missing_verified_index_entry",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { delete(j.Verified.OIDs, "a.txt") })
			},
			want:        `last verified index entry for "a.txt" is not proven`,
			journalOnly: true,
		},
		{
			name: "invalid_verified_index_entry",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { j.Verified.OIDs["a.txt"] = "not-an-object-id" })
			},
			want:        `last verified index entry for "a.txt" is not proven`,
			journalOnly: true,
		},
		{
			name: "empty_verified_index_entry",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { j.Verified.OIDs["a.txt"] = "" })
			},
			want:        `last verified index entry for "a.txt" is not proven`,
			journalOnly: true,
		},
		{
			name: "extra_verified_worktree_entry",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { j.Verified.Worktree["extra.txt"] = "" })
			},
			want:        "contains worktree evidence outside the matched paths",
			journalOnly: true,
		},
		{
			name: "extra_verified_mode_entry",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { j.Verified.Modes["extra.txt"] = "" })
			},
			want:        "contains mode evidence outside the matched paths",
			journalOnly: true,
		},
		{
			name: "extra_verified_permission_entry",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { j.Verified.Perms["extra.txt"] = "644" })
			},
			want:        "contains permission evidence outside the matched paths",
			journalOnly: true,
		},
		{
			name: "extra_verified_index_entry",
			mutate: func(t *testing.T, _ string, _ gitx.Repository, tx *Transaction, _ string) {
				mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) { j.Verified.OIDs["extra.txt"] = "" })
			},
			want:        "contains index evidence outside the matched paths",
			journalOnly: true,
		},
	}
	for _, alternate := range []bool{false, true} {
		role := IndexReal
		if alternate {
			role = IndexAlternateStandalone
		}
		var shared *sharedRecoveryBaseline
		for _, tc := range cases {
			if tc.journalOnly {
				if shared == nil {
					shared = newSharedRecoveryBaseline(t, alternate, "unproven-original-"+role+"-shared-baseline")
				}
				baseline := shared
				caseName := role + "/" + tc.name
				t.Run(caseName, func(t *testing.T) {
					if !baseline.matches(t, "before "+caseName) {
						t.FailNow()
					}
					t.Cleanup(func() {
						baseline.restoreJournal(t)
						baseline.matches(t, "after "+caseName+" cleanup")
					})
					tc.mutate(t, baseline.root, baseline.repo, baseline.tx, baseline.indexPath)
					assertUnprovenOriginalStateRefusal(t, tc.want, baseline.root, baseline.repo, baseline.tx, baseline.indexPath)
				})
				continue
			}
			t.Run(role+"/"+tc.name, func(t *testing.T) {
				parallelLeaseTest(t)
				root, repo, tx, indexPath, _ := interruptedOriginalRecoveryFixture(t, alternate, "unproven-original-"+role+"-"+tc.name)
				tc.mutate(t, root, repo, tx, indexPath)
				assertUnprovenOriginalStateRefusal(t, tc.want, root, repo, tx, indexPath)
			})
		}
	}
}

func TestRecoverRefusesOriginalStateProofReadFailure(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		name := "real"
		if dryRun {
			name = "dry"
		}
		t.Run(name, func(t *testing.T) {
			root, repo, tx, indexPath, _ := interruptedOriginalRecoveryFixture(t, false, "original-proof-read-failure-"+name)
			journalBefore := fileBytes(t, tx.journalPath)
			indexBefore := fileBytes(t, indexPath)
			worktreeBefore := readTestFile(t, root, "a.txt")
			// The first matched ls-files read validates the backup in
			// rollbackComparison; the second re-reads the live matched entries in the
			// original-state proof. The exact path arguments exclude the unrelated-entry
			// allEntries read, and the counter proves both matched reads occurred.
			counterPath := filepath.Join(t.TempDir(), "matched-ls-files-count")
			installFakeGit(t, "fail-at", fakeGitCommand("ls-files", "-z", "-s", "--", "a.txt"), map[string]string{
				fakeGitCountEnv:   "2",
				fakeGitCounterEnv: counterPath,
			})
			got, err := Recover(t.Context(), repo, dryRun)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" ||
				!strings.Contains(err.Error(), "inspect recovered matched index entries") ||
				!strings.Contains(err.Error(), "injected git failure") {
				t.Fatalf("recovery (dry=%t) = %+v, %v; want the second matched read to fail", dryRun, got, err)
			}
			if count := strings.TrimSpace(string(fileBytes(t, counterPath))); count != "2" {
				t.Fatalf("matched ls-files reads = %q, want exactly the backup read and the original-state proof read", count)
			}
			if !bytes.Equal(fileBytes(t, tx.journalPath), journalBefore) ||
				!bytes.Equal(fileBytes(t, indexPath), indexBefore) ||
				readTestFile(t, root, "a.txt") != worktreeBefore {
				t.Fatalf("recovery (dry=%t) changed the journal, index, or worktree", dryRun)
			}
		})
	}
}

func TestRecoverResumesOriginalStateWithDeletedVerifiedWorktree(t *testing.T) {
	parallelLeaseTest(t)
	for _, alternate := range []bool{false, true} {
		role := IndexReal
		if alternate {
			role = IndexAlternateStandalone
		}
		t.Run(role, func(t *testing.T) {
			root, repo, tx, indexPath, _ := interruptedOriginalRecoveryFixture(t, alternate, "deleted-verified-worktree-"+role)
			mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) {
				j.Verified.Worktree["a.txt"] = ""
				j.Verified.Modes["a.txt"] = ""
				j.Verified.Perms["a.txt"] = ""
			})
			journalBefore := fileBytes(t, tx.journalPath)
			indexBefore := fileBytes(t, indexPath)
			got, err := Recover(t.Context(), repo, true)
			if err != nil || got.State != "restored" {
				t.Fatalf("dry recovery = %+v, %v; want restored", got, err)
			}
			if !bytes.Equal(fileBytes(t, tx.journalPath), journalBefore) ||
				!bytes.Equal(fileBytes(t, indexPath), indexBefore) ||
				readTestFile(t, root, "a.txt") != "staged\n" {
				t.Fatal("dry recovery changed durable evidence or live state")
			}
		})
	}
}

func TestRecoverRefusesOriginalWorktreeWhenEffectiveIndexIsNotOriginal(t *testing.T) {
	parallelLeaseTest(t)
	for _, alternate := range []bool{false, true} {
		role := IndexReal
		if alternate {
			role = IndexAlternateStandalone
		}
		t.Run(role, func(t *testing.T) {
			root, repo, tx, indexPath, _ := interruptedRestageIndexFixture(t, alternate, "original-worktree-task-index-"+role)
			writeTestFile(t, root, "a.txt", "staged\n")
			journalBefore := fileBytes(t, tx.journalPath)
			indexBefore := fileBytes(t, indexPath)
			for _, dryRun := range []bool{true, false} {
				got, err := Recover(t.Context(), repo, dryRun)
				if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" ||
					!strings.Contains(err.Error(), "recovered index does not match the original staged entries") {
					t.Fatalf("recovery (dry=%t) = %+v, %v; want the recovered index mismatch", dryRun, got, err)
				}
				if !bytes.Equal(fileBytes(t, tx.journalPath), journalBefore) ||
					!bytes.Equal(fileBytes(t, indexPath), indexBefore) ||
					readTestFile(t, root, "a.txt") != "staged\n" {
					t.Fatalf("recovery (dry=%t) changed the journal, index, or worktree", dryRun)
				}
			}
		})
	}
}
