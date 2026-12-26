package txn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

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

func TestReadJournalRejectsInvalidUTF8Bytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.json")
	raw := []byte("{\n  \"schema_version\": 1,\n  \"id\": \"bad-\xff-utf8\"\n}\n")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	before := fileBytes(t, path)

	_, err := readJournal(path)
	if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("readJournal(invalid UTF-8) = %v, want recovery required UTF-8 refusal", err)
	}
	if !bytes.Equal(fileBytes(t, path), before) {
		t.Fatal("readJournal rewrote invalid UTF-8 journal bytes")
	}
}

// newPostCommitInterruptionFixture builds a verified awaiting-post-commit
// handoff with real Git. Every matched path has a distinct original staged blob
// and formatted commit-tree blob; unrelated paths remain staged as supplied.
func newPostCommitInterruptionFixture(t *testing.T, matched, unrelated []string) postCommitFixture {
	t.Helper()
	matched = append([]string(nil), matched...)
	sort.Strings(matched)
	unrelated = append([]string(nil), unrelated...)
	sort.Strings(unrelated)

	root, repo := testRepo(t)
	all := append(append([]string{}, matched...), unrelated...)
	sort.Strings(all)
	for _, path := range all {
		writeTestFile(t, root, path, "base "+path+"\n")
	}
	stage(t, repo, all...)
	runGit(t, repo, "commit", "-m", "base")
	parent := strings.TrimSpace(string(runGit(t, repo, "rev-parse", "--verify", "HEAD")))
	branch := strings.TrimSpace(string(runGit(t, repo, "symbolic-ref", "--quiet", "--short", "HEAD")))
	if branch == "" {
		t.Fatal("fixture HEAD is not on a branch")
	}

	for _, path := range all {
		writeTestFile(t, root, path, "staged "+path+"\n")
	}
	stage(t, repo, all...)
	entries, err := parseIndexEntries(runGit(t, repo, "--literal-pathspecs", "ls-files", "-z", "-s", "--"))
	if err != nil {
		t.Fatalf("parse fixture index entries: %v", err)
	}
	byPath := make(map[string]IndexEntry, len(entries))
	for _, entry := range entries {
		if entry.Stage != "0" || entry.Mode != "100644" {
			t.Fatalf("fixture index entry = %+v, want mode 100644 stage 0", entry)
		}
		if _, duplicate := byPath[entry.Path]; duplicate {
			t.Fatalf("fixture has duplicate index entry for %q", entry.Path)
		}
		byPath[entry.Path] = entry
	}
	originalOIDs := make(map[string]string, len(matched))
	formattedOIDs := make(map[string]string, len(matched))
	indexModes := make(map[string]string, len(matched))
	for _, path := range matched {
		entry, ok := byPath[path]
		if !ok || entry.OID == "" {
			t.Fatalf("fixture has no staged entry for matched path %q", path)
		}
		originalOIDs[path] = entry.OID
		indexModes[path] = entry.Mode
		writeTestFile(t, root, path, "formatted "+path+"\n")
		formatted := strings.TrimSpace(string(runGit(t, repo, "hash-object", "-w", "--", path)))
		if err := validateIndexOID(formatted); err != nil {
			t.Fatalf("formatted object ID for %q: %v", path, err)
		}
		formattedOIDs[path] = formatted
	}

	var treeInput bytes.Buffer
	for _, entry := range entries {
		oid := entry.OID
		if formatted, ok := formattedOIDs[entry.Path]; ok {
			oid = formatted
		}
		fmt.Fprintf(&treeInput, "%s blob %s\t%s\x00", entry.Mode, oid, entry.Path)
	}
	tree := strings.TrimSpace(string(runGitInput(t, repo, treeInput.String(), "mktree", "-z")))
	if err := validateIndexOID(tree); err != nil {
		t.Fatalf("path-limited tree object ID: %v", err)
	}
	commit := strings.TrimSpace(string(runGit(t, repo, "commit-tree", "-p", parent, "-m", "path-limited", tree)))
	if err := validateIndexOID(commit); err != nil {
		t.Fatalf("path-limited commit object ID: %v", err)
	}
	runGit(t, repo, "update-ref", "refs/heads/"+branch, commit, parent)

	data := fileBytes(t, repo.IndexPath)
	runRoot, err := gitPath(t.Context(), repo, ".outflow/run-on-staged")
	if err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(runRoot, "journal.json")
	id := "post-commit-interruption"
	dir := filepath.Join(runRoot, "txn", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.backup"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	temporaryIndex := filepath.Join(repo.GitDir, fmt.Sprintf("next-index-%d.lock", os.Getpid()))
	journal := Journal{
		SchemaVersion:  JournalSchemaVersion,
		ID:             id,
		PID:            os.Getpid(),
		Phase:          PhaseAwaitingPostCommit,
		StartedAt:      time.Now().UTC(),
		Dir:            dir,
		Root:           repo.Root,
		IndexRole:      IndexTemporaryCommit,
		ParentPrepared: true,
		CommitTree:     tree,
		Original: Checkpoint{
			Head:        parent,
			Branch:      branch,
			IndexPath:   temporaryIndex,
			IndexSHA256: sha256Hex(data),
			Worktree:    map[string]string{},
			Merge:       map[string]string{},
			OIDs:        originalOIDs,
			IndexModes:  cloneMap(indexModes),
		},
		Verified: &Checkpoint{
			Head:       commit,
			Branch:     branch,
			IndexPath:  repo.IndexPath,
			Worktree:   map[string]string{},
			Merge:      map[string]string{},
			OIDs:       formattedOIDs,
			IndexModes: cloneMap(indexModes),
		},
		Files: append([]string{}, matched...),
	}
	intended := cloneCheckpoint(*journal.Verified)
	journal.Intended = &intended
	if err := persistJournal(journalPath, journal); err != nil {
		t.Fatal(err)
	}
	f := postCommitFixture{
		Root:        root,
		Repo:        repo,
		Destination: repo.IndexPath,
		ParentHead:  parent,
		Commit:      commit,
		Tree:        tree,
		Branch:      branch,
		JournalPath: journalPath,
		Dir:         dir,
		Journal:     journal,
	}
	if len(matched) != 0 {
		f.Unformatted = originalOIDs[matched[0]]
		f.Formatted = formattedOIDs[matched[0]]
	}
	return f
}

func recordPostCommitPair(t *testing.T, f postCommitFixture, mutate func(*Journal)) {
	t.Helper()
	journal := mustReadJournal(t, f.JournalPath)
	journal.PostCommitIndex = f.Destination
	journal.PostCommitHead = f.Commit
	if mutate != nil {
		mutate(&journal)
	}
	if err := persistJournal(f.JournalPath, journal); err != nil {
		t.Fatal(err)
	}
}

func TestPostCommitVerifiesMatchedTreeEntriesBeforeRecordingHandoff(t *testing.T) {
	f := newPostCommitFixture(t)
	journal := mustReadJournal(t, f.JournalPath)
	if journal.Intended == nil {
		t.Fatal("fixture journal has no intended checkpoint")
	}
	journal.Intended.OIDs[postCommitPath] = f.Unformatted
	if err := persistJournal(f.JournalPath, journal); err != nil {
		t.Fatal(err)
	}
	beforeJournal := fileBytes(t, f.JournalPath)
	beforeIndex := fileBytes(t, f.Destination)
	backupPath := filepath.Join(f.Dir, "index.backup")
	beforeBackup := fileBytes(t, backupPath)

	err := PostCommit(t.Context(), f.Repo, ".git/index", postCommitAllow)
	requirePostCommitError(t, err, "differs from the journal")
	if got := fileBytes(t, f.JournalPath); !bytes.Equal(got, beforeJournal) {
		t.Fatal("mismatched matched-tree entry changed or recorded the handoff journal")
	}
	if got := fileBytes(t, f.Destination); !bytes.Equal(got, beforeIndex) {
		t.Fatal("mismatched matched-tree entry changed the destination index")
	}
	if got := fileBytes(t, backupPath); !bytes.Equal(got, beforeBackup) {
		t.Fatal("mismatched matched-tree entry changed the handoff backup")
	}
	recorded := mustReadJournal(t, f.JournalPath)
	if recorded.PostCommitIndex != "" || recorded.PostCommitHead != "" {
		t.Fatalf("handoff pair was recorded before matched-tree verification: index=%q head=%q", recorded.PostCommitIndex, recorded.PostCommitHead)
	}
	requirePostCommitJournalPresent(t, f)
}

func TestPostCommitReconciliationResumesAfterPartialApply(t *testing.T) {
	f := newPostCommitInterruptionFixture(t, []string{"a.txt", "b.txt"}, []string{"c.txt"})
	recordPostCommitPair(t, f, nil)
	aIntended := f.Journal.Verified.OIDs["a.txt"]
	runGit(t, f.Repo, "update-index", "--add", "--cacheinfo", "100644,"+aIntended+",a.txt")
	beforeA := runGit(t, f.Repo, "--literal-pathspecs", "ls-files", "-z", "-s", "--", "a.txt")
	beforeC := runGit(t, f.Repo, "--literal-pathspecs", "ls-files", "-z", "-s", "--", "c.txt")
	aWorktree := readTestFile(t, f.Root, "a.txt")
	cWorktree := readTestFile(t, f.Root, "c.txt")

	got, err := Recover(t.Context(), f.Repo, false)
	if err != nil || got.State != "committed" {
		t.Fatalf("partial-apply recovery = %+v, %v; want committed", got, err)
	}
	if value := indexContent(t, f.Repo, "a.txt"); value != "formatted a.txt\n" {
		t.Fatalf("already-intended a.txt = %q, want formatted bytes", value)
	}
	if value := indexContent(t, f.Repo, "b.txt"); value != "formatted b.txt\n" {
		t.Fatalf("original b.txt = %q, want formatted bytes", value)
	}
	if value := indexContent(t, f.Repo, "c.txt"); value != "staged c.txt\n" {
		t.Fatalf("unrelated c.txt = %q, want unchanged staged bytes", value)
	}
	if after := runGit(t, f.Repo, "--literal-pathspecs", "ls-files", "-z", "-s", "--", "a.txt"); !bytes.Equal(after, beforeA) {
		t.Fatalf("already-intended a.txt entry changed: %q -> %q", beforeA, after)
	}
	if after := runGit(t, f.Repo, "--literal-pathspecs", "ls-files", "-z", "-s", "--", "c.txt"); !bytes.Equal(after, beforeC) {
		t.Fatalf("unrelated c.txt entry changed: %q -> %q", beforeC, after)
	}
	if got := readTestFile(t, f.Root, "a.txt"); got != aWorktree {
		t.Fatalf("already-intended worktree changed: %q -> %q", aWorktree, got)
	}
	if got := readTestFile(t, f.Root, "c.txt"); got != cWorktree {
		t.Fatalf("unrelated worktree changed: %q -> %q", cWorktree, got)
	}
	requirePostCommitJournalRemoved(t, f)
}

func TestPostCommitReconciliationVerifiesAllEntriesBeforeWriting(t *testing.T) {
	f := newPostCommitInterruptionFixture(t, []string{"a.txt", "b.txt"}, nil)
	recordPostCommitPair(t, f, nil)
	third := strings.TrimSpace(string(runGitInput(t, f.Repo, "third state b\n", "hash-object", "-w", "--stdin")))
	runGit(t, f.Repo, "update-index", "--add", "--cacheinfo", "100644,"+third+",b.txt")
	beforeIndex := fileBytes(t, f.Destination)
	beforeJournal := fileBytes(t, f.JournalPath)
	beforeBackup := fileBytes(t, filepath.Join(f.Dir, "index.backup"))

	got, err := Recover(t.Context(), f.Repo, false)
	if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" {
		t.Fatalf("third-state recovery = %+v, %v; want recovery required", got, err)
	}
	if !strings.Contains(err.Error(), "unexpected destination index entry") {
		t.Fatalf("third-state recovery error = %v, want unexpected destination index entry", err)
	}
	if got := fileBytes(t, f.Destination); !bytes.Equal(got, beforeIndex) {
		t.Fatal("partial update was written before every matched entry was classified")
	}
	if got := fileBytes(t, f.JournalPath); !bytes.Equal(got, beforeJournal) {
		t.Fatal("refusal changed the handoff journal")
	}
	if got := fileBytes(t, filepath.Join(f.Dir, "index.backup")); !bytes.Equal(got, beforeBackup) {
		t.Fatal("refusal changed the handoff backup")
	}
	requirePostCommitJournalPresent(t, f)
}

func TestPostCommitReconciliationVerifiesDestinationAndCommitIdentity(t *testing.T) {
	t.Run("recorded_destination_missing", func(t *testing.T) {
		f := newPostCommitInterruptionFixture(t, []string{"a.txt"}, nil)
		recordPostCommitPair(t, f, func(j *Journal) {
			j.PostCommitIndex = filepath.Join(t.TempDir(), "missing-index")
		})
		beforeIndex := fileBytes(t, f.Destination)
		beforeJournal := fileBytes(t, f.JournalPath)
		got, err := Recover(t.Context(), f.Repo, false)
		if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" {
			t.Fatalf("missing destination recovery = %+v, %v; want recovery required", got, err)
		}
		if !bytes.Equal(fileBytes(t, f.Destination), beforeIndex) || !bytes.Equal(fileBytes(t, f.JournalPath), beforeJournal) {
			t.Fatal("missing destination refusal changed the destination or journal")
		}
		requirePostCommitJournalPresent(t, f)
	})

	t.Run("recorded_head_mismatch", func(t *testing.T) {
		f := newPostCommitInterruptionFixture(t, []string{"a.txt"}, nil)
		recordPostCommitPair(t, f, func(j *Journal) { j.PostCommitHead = f.ParentHead })
		beforeIndex := fileBytes(t, f.Destination)
		beforeJournal := fileBytes(t, f.JournalPath)
		got, err := Recover(t.Context(), f.Repo, false)
		if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "HEAD changed after") {
			t.Fatalf("head mismatch recovery = %+v, %v; want recovery required with head mismatch", got, err)
		}
		if !bytes.Equal(fileBytes(t, f.Destination), beforeIndex) || !bytes.Equal(fileBytes(t, f.JournalPath), beforeJournal) {
			t.Fatal("head mismatch refusal changed the destination or journal")
		}
		requirePostCommitJournalPresent(t, f)
	})

	t.Run("commit_tree_mismatch", func(t *testing.T) {
		f := newPostCommitInterruptionFixture(t, []string{"a.txt"}, nil)
		parentTree := strings.TrimSpace(string(runGit(t, f.Repo, "rev-parse", f.ParentHead+"^{tree}")))
		recordPostCommitPair(t, f, func(j *Journal) { j.CommitTree = parentTree })
		beforeIndex := fileBytes(t, f.Destination)
		beforeJournal := fileBytes(t, f.JournalPath)
		got, err := Recover(t.Context(), f.Repo, false)
		if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" ||
			(!strings.Contains(err.Error(), "verified commit entry") && !strings.Contains(err.Error(), "commit tree")) {
			t.Fatalf("tree mismatch recovery = %+v, %v; want recovery required with tree mismatch", got, err)
		}
		if !bytes.Equal(fileBytes(t, f.Destination), beforeIndex) || !bytes.Equal(fileBytes(t, f.JournalPath), beforeJournal) {
			t.Fatal("tree mismatch refusal changed the destination or journal")
		}
		requirePostCommitJournalPresent(t, f)
	})

	t.Run("amended_commit_qualifies", func(t *testing.T) {
		f := newPostCommitInterruptionFixture(t, []string{"a.txt"}, nil)
		amended := strings.TrimSpace(string(runGit(t, f.Repo, "commit-tree", "-m", "amended path-limited", f.Tree)))
		runGit(t, f.Repo, "update-ref", "refs/heads/"+f.Branch, amended, f.Commit)
		recordPostCommitPair(t, f, func(j *Journal) { j.PostCommitHead = amended })
		got, err := Recover(t.Context(), f.Repo, false)
		if err != nil || got.State != "committed" {
			t.Fatalf("amended recovery = %+v, %v; want committed", got, err)
		}
		if value := indexContent(t, f.Repo, "a.txt"); value != "formatted a.txt\n" {
			t.Fatalf("amended destination a.txt = %q, want formatted bytes", value)
		}
		requirePostCommitJournalRemoved(t, f)
	})

	t.Run("amended_commit_unexpected_parents", func(t *testing.T) {
		f := newPostCommitInterruptionFixture(t, []string{"a.txt"}, nil)
		wrong := strings.TrimSpace(string(runGit(t, f.Repo, "commit-tree", "-p", f.Commit, "-m", "wrong parents", f.Tree)))
		runGit(t, f.Repo, "update-ref", "refs/heads/"+f.Branch, wrong, f.Commit)
		recordPostCommitPair(t, f, func(j *Journal) { j.PostCommitHead = wrong })
		beforeIndex := fileBytes(t, f.Destination)
		beforeJournal := fileBytes(t, f.JournalPath)
		got, err := Recover(t.Context(), f.Repo, false)
		if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "unexpected parents") {
			t.Fatalf("unexpected-parent recovery = %+v, %v; want recovery required with unexpected parents", got, err)
		}
		if !bytes.Equal(fileBytes(t, f.Destination), beforeIndex) || !bytes.Equal(fileBytes(t, f.JournalPath), beforeJournal) {
			t.Fatal("unexpected-parent refusal changed the destination or journal")
		}
		requirePostCommitJournalPresent(t, f)
	})
}

func TestPostCommitComparisonRequiresCompleteVerifiedEvidence(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(*Journal, postCommitFixture)
		fragment string
	}{
		{
			name: "missing_destination",
			mutate: func(j *Journal, f postCommitFixture) {
				j.PostCommitIndex = ""
				j.PostCommitHead = f.Commit
			},
			fragment: "complete recorded destination/HEAD pair",
		},
		{
			name: "missing_head",
			mutate: func(j *Journal, f postCommitFixture) {
				j.PostCommitIndex = f.Destination
				j.PostCommitHead = ""
			},
			fragment: "complete recorded destination/HEAD pair",
		},
		{
			name: "relative_destination",
			mutate: func(j *Journal, f postCommitFixture) {
				j.PostCommitIndex = ".git/index"
				j.PostCommitHead = f.Commit
			},
			fragment: "unsafe recorded post-commit destination index",
		},
		{
			name: "noncanonical_destination",
			mutate: func(j *Journal, f postCommitFixture) {
				j.PostCommitIndex = f.Destination + "/../index"
				j.PostCommitHead = f.Commit
			},
			fragment: "unsafe recorded post-commit destination index",
		},
		{
			name: "lock_destination",
			mutate: func(j *Journal, f postCommitFixture) {
				j.PostCommitIndex = filepath.Join(f.Repo.GitDir, "index.lock")
				j.PostCommitHead = f.Commit
			},
			fragment: "unsafe recorded post-commit destination index",
		},
		{
			name: "invalid_head",
			mutate: func(j *Journal, f postCommitFixture) {
				j.PostCommitIndex = f.Destination
				j.PostCommitHead = "not-an-object-id"
			},
			fragment: "valid recorded HEAD",
		},
		{
			name: "nil_intended",
			mutate: func(j *Journal, f postCommitFixture) {
				j.PostCommitIndex = f.Destination
				j.PostCommitHead = f.Commit
				j.Intended = nil
			},
			fragment: "intended checkpoint",
		},
		{
			name: "invalid_intended_entry",
			mutate: func(j *Journal, f postCommitFixture) {
				j.PostCommitIndex = f.Destination
				j.PostCommitHead = f.Commit
				j.Intended.OIDs[postCommitPath] = "short"
			},
			fragment: "invalid journal index entry",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPostCommitFixture(t)
			journal := finishJournal(f)
			tc.mutate(&journal, f)
			tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: f.Dir, journalPath: f.JournalPath}
			_, err := tx.postCommitComparison(context.Background(), journal)
			if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), tc.fragment) {
				t.Fatalf("postCommitComparison = %v, want recovery required containing %q", err, tc.fragment)
			}
		})
	}
}

func TestFinishPostCommitRequiresCompleteRecordedPair(t *testing.T) {
	for _, missing := range []string{"destination", "head"} {
		t.Run(missing, func(t *testing.T) {
			f := newPostCommitFixture(t)
			journal := finishJournal(f)
			if missing == "destination" {
				journal.PostCommitIndex = ""
			} else {
				journal.PostCommitHead = ""
			}
			beforeIndex := fileBytes(t, f.Destination)
			beforeJournal := fileBytes(t, f.JournalPath)
			tx := &Transaction{Repo: &f.Repo, Root: f.Root, Dir: f.Dir, journalPath: f.JournalPath}
			err := tx.finishPostCommit(context.Background(), journal)
			if !errors.Is(err, ErrRecoveryRequired) || !strings.Contains(err.Error(), "complete recorded destination/HEAD pair") {
				t.Fatalf("finishPostCommit = %v, want complete pair refusal", err)
			}
			if !bytes.Equal(fileBytes(t, f.Destination), beforeIndex) || !bytes.Equal(fileBytes(t, f.JournalPath), beforeJournal) {
				t.Fatal("incomplete pair refusal changed the destination or journal")
			}
		})
	}
}

func TestPostCommitReconciliationHandoffPairStates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		apply func(*Journal, postCommitFixture)
	}{
		{
			name:  "destination_without_head",
			apply: func(j *Journal, f postCommitFixture) { j.PostCommitIndex = f.Destination; j.PostCommitHead = "" },
		},
		{
			name:  "head_without_destination",
			apply: func(j *Journal, f postCommitFixture) { j.PostCommitIndex = ""; j.PostCommitHead = f.Commit },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, live := range []bool{true, false} {
				mode := "recover"
				if live {
					mode = "post_commit"
				}
				t.Run(mode, func(t *testing.T) {
					f := newPostCommitInterruptionFixture(t, []string{"a.txt"}, nil)
					recordPostCommitPair(t, f, func(j *Journal) { tc.apply(j, f) })
					beforeIndex := fileBytes(t, f.Destination)
					beforeJournal := fileBytes(t, f.JournalPath)
					var err error
					if live {
						err = PostCommit(t.Context(), f.Repo, f.Destination, postCommitAllow)
					} else {
						var got RecoveryResult
						got, err = Recover(t.Context(), f.Repo, false)
						if got.State != "required" {
							t.Fatalf("incomplete-pair recovery state = %q, want required", got.State)
						}
					}
					if !errors.Is(err, ErrRecoveryRequired) {
						t.Fatalf("incomplete pair error = %v, want ErrRecoveryRequired", err)
					}
					if !bytes.Equal(fileBytes(t, f.Destination), beforeIndex) || !bytes.Equal(fileBytes(t, f.JournalPath), beforeJournal) {
						t.Fatal("incomplete pair refusal changed the destination or journal")
					}
					requirePostCommitJournalPresent(t, f)
				})
			}
		})
	}

	t.Run("neither_successful_commit_fails_abort_proof", func(t *testing.T) {
		f := newPostCommitInterruptionFixture(t, []string{"a.txt"}, nil)
		beforeIndex := fileBytes(t, f.Destination)
		beforeJournal := fileBytes(t, f.JournalPath)
		beforeWorktree := readTestFile(t, f.Root, "a.txt")
		for _, dryRun := range []bool{true, false} {
			got, err := Recover(t.Context(), f.Repo, dryRun)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" {
				t.Fatalf("successful-commit abort proof (dry=%t) = %+v, %v; want recovery required", dryRun, got, err)
			}
			if !bytes.Equal(fileBytes(t, f.Destination), beforeIndex) || !bytes.Equal(fileBytes(t, f.JournalPath), beforeJournal) || readTestFile(t, f.Root, "a.txt") != beforeWorktree {
				t.Fatalf("abort-proof refusal (dry=%t) changed evidence or worktree", dryRun)
			}
		}
		requirePostCommitJournalPresent(t, f)
	})

	t.Run("neither_aborted_commit_restores", func(t *testing.T) {
		repo, tx, _ := verifiedAbortFixture(t)
		got, err := Recover(t.Context(), repo, false)
		if err != nil || got.State != "restored" {
			t.Fatalf("aborted-commit recovery = %+v, %v; want restored", got, err)
		}
		if readTestFile(t, tx.Root, "a.txt") != "original\n" || readTestFile(t, tx.Root, "b.txt") != "original\n" {
			t.Fatal("aborted-commit recovery did not restore the original worktree")
		}
		if _, err := os.Lstat(tx.journalPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("aborted-commit recovery retained the journal: %v", err)
		}
	})
}

func TestPostCommitTerminalCheckpointBeforeCleanup(t *testing.T) {
	f := newPostCommitFixture(t)
	failed := false
	restore := replaceSeam(&syncDirIfExistsFn, func(dir string) error {
		if !failed {
			failed = true
			return errors.New("injected terminal cleanup interruption")
		}
		return syncDirIfExists(dir)
	})
	defer restore()

	err := PostCommit(t.Context(), f.Repo, ".git/index", postCommitAllow)
	requirePostCommitError(t, err, "clean up completed post-commit reconciliation")
	if !failed {
		t.Fatal("terminal cleanup did not run cleanup seam")
	}
	journal := mustReadJournal(t, f.JournalPath)
	if journal.Phase != PhaseCommitted {
		t.Fatalf("interrupted cleanup journal phase = %q, want %q persisted before deletion", journal.Phase, PhaseCommitted)
	}
	if _, err := os.Lstat(f.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted cleanup retained transaction directory: %v", err)
	}
	if value := indexContent(t, f.Repo, postCommitPath); value != postCommitFormatted {
		t.Fatalf("destination a.txt = %q, want verified formatted bytes", value)
	}
}

func TestPostCommitInterruptedTerminalCleanupResumes(t *testing.T) {
	f := newPostCommitFixture(t)
	failed := false
	restore := replaceSeam(&syncDirIfExistsFn, func(dir string) error {
		if !failed {
			failed = true
			return errors.New("injected terminal cleanup interruption")
		}
		return syncDirIfExists(dir)
	})

	err := PostCommit(t.Context(), f.Repo, ".git/index", postCommitAllow)
	requirePostCommitError(t, err, "clean up completed post-commit reconciliation")
	if !failed {
		t.Fatal("terminal cleanup did not reach the interruption seam")
	}
	restore()
	journal := mustReadJournal(t, f.JournalPath)
	if journal.Phase != PhaseCommitted {
		t.Fatalf("interrupted cleanup journal phase = %q, want %q", journal.Phase, PhaseCommitted)
	}
	if _, err := os.Lstat(f.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted cleanup retained transaction directory: %v", err)
	}

	third := strings.TrimSpace(string(runGitInput(t, f.Repo, "foreign after terminal checkpoint\n", "hash-object", "-w", "--stdin")))
	runGit(t, f.Repo, "update-index", "--add", "--cacheinfo", "100644,"+third+","+postCommitPath)
	writeTestFile(t, f.Root, postCommitPath, "foreign worktree after terminal checkpoint\n")

	got, err := Recover(t.Context(), f.Repo, false)
	if err != nil || got.State != "committed" {
		t.Fatalf("resumed terminal cleanup = %+v, %v; want committed", got, err)
	}
	if _, err := os.Lstat(f.JournalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resumed terminal cleanup kept the journal: %v", err)
	}
	if oid := indexOID(t, f.Repo, postCommitPath); oid != third {
		t.Fatalf("resumed cleanup revalidated or rewrote the index: a.txt OID = %q, want foreign %q", oid, third)
	}
	if value := readTestFile(t, f.Root, postCommitPath); value != "foreign worktree after terminal checkpoint\n" {
		t.Fatalf("resumed cleanup revalidated or rewrote the worktree: %q", value)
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
