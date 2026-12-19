package txn

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
)

const (
	verifiedAbortIndexEnv     = "GIT_INDEX_FILE"
	verifiedAbortPreCommitEnv = "OUTFLOW_INTERNAL_PRE_COMMIT"
)

// applyVerifiedAbortFinalEnv installs the environment that a completed
// verifiedAbortFixture leaves active for its remaining test body. Both fresh
// fixtures and shared subtests use the same final values.
func applyVerifiedAbortFinalEnv(setenv func(string, string), indexPath string) {
	setenv(verifiedAbortIndexEnv, indexPath)
	setenv(verifiedAbortPreCommitEnv, "")
}

func verifiedAbortFixture(t *testing.T) (gitx.Repository, *Transaction, Journal) {
	t.Helper()
	return verifiedAbortFixtureWithEnv(t, t.Setenv)
}

func prepareVerifiedAbortFixture(t *testing.T, setenv func(string, string)) (string, gitx.Repository, *Transaction, []string, string) {
	t.Helper()
	root, repo := seedRepository(t, seedCommittedBase)
	paths := []string{"a.txt", "b.txt"}
	for _, path := range paths {
		writeTestFile(t, root, path, "original\n")
	}
	stage(t, repo, paths...)
	temp := filepath.Join(repo.GitDir, "next-index-8239.lock")
	if err := os.WriteFile(temp, fileBytes(t, repo.IndexPath), 0o600); err != nil {
		t.Fatal(err)
	}
	setenv(verifiedAbortIndexEnv, temp)
	setenv(verifiedAbortPreCommitEnv, "1")
	tx, err := Begin(t.Context(), repo, "just-aborted")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if err := tx.Prepare(t.Context(), paths); err != nil {
		t.Fatal(err)
	}
	// The fixture stages the exact worktree contents, so Prepare finds no
	// partially staged paths and StartTasks may follow directly.
	if len(tx.partials) != 0 {
		t.Fatalf("fixture prepared %d partial paths, want none", len(tx.partials))
	}
	return root, repo, tx, paths, temp
}

func buildVerifiedAbortFixture(t *testing.T, setenv func(string, string)) (gitx.Repository, *Transaction, string, Journal) {
	t.Helper()
	root, repo, tx, paths, temp := prepareVerifiedAbortFixture(t, setenv)
	if err := tx.StartTasks(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		writeTestFile(t, root, path, "formatted\n")
	}
	for _, step := range []func() error{
		func() error { return tx.ObserveTasks(t.Context()) },
		func() error { return tx.Restage(t.Context(), paths) },
		func() error { return tx.RestoreUnstaged(t.Context()) },
		func() error { return tx.Verify(t.Context(), paths) },
		func() error { return tx.Commit(t.Context()) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	return repo, tx, temp, mustReadJournal(t, tx.journalPath)
}

// buildVerifiedFastAbortFixture builds the same durable verified abort state as
// buildVerifiedAbortFixture without running the intermediate lifecycle steps.
// It retains Begin and Prepare (including the real index backup and original
// private objects), builds the verified checkpoint with real Git and the
// existing transaction helpers, and performs the real awaitPostCommit handoff.
func buildVerifiedFastAbortFixture(t *testing.T, setenv func(string, string)) (gitx.Repository, *Transaction, string, Journal) {
	t.Helper()
	root, repo, tx, paths, temp := prepareVerifiedAbortFixture(t, setenv)
	for _, path := range paths {
		writeTestFile(t, root, path, "formatted\n")
	}
	ctx := t.Context()
	snapshot, err := tx.snapshotWorktree(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.addPaths(ctx, paths); err != nil {
		t.Fatal(err)
	}
	entries, err := tx.matchedIndexEntries(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(paths) {
		t.Fatalf("fast fixture staged %d matched entries, want %d", len(entries), len(paths))
	}
	indexHash, err := hashFile(tx.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	verified := cloneCheckpoint(tx.Original)
	verified.Worktree = snapshot.Worktree
	verified.Modes = snapshot.Modes
	verified.Perms = snapshot.Perms
	verified.IndexSHA256 = indexHash
	verified.OIDs = make(map[string]string, len(entries))
	for path, entry := range entries {
		verified.OIDs[path] = entry.OID
	}
	verified.IndexModes = indexModes(entries)
	tx.Intended = cloneCheckpoint(verified)
	tx.Verified = verified
	if err := tx.awaitPostCommit(ctx); err != nil {
		t.Fatal(err)
	}
	return repo, tx, temp, mustReadJournal(t, tx.journalPath)
}

func finishVerifiedAbortFixture(t *testing.T, setenv func(string, string), repo gitx.Repository, tx *Transaction, temp string) {
	t.Helper()
	applyVerifiedAbortFinalEnv(setenv, repo.IndexPath)
	if err := os.Remove(temp); err != nil {
		t.Fatal(err)
	}
}

func verifiedAbortFixtureWithEnv(t *testing.T, setenv func(string, string)) (gitx.Repository, *Transaction, Journal) {
	t.Helper()
	repo, tx, temp, journal := buildVerifiedAbortFixture(t, setenv)
	finishVerifiedAbortFixture(t, setenv, repo, tx, temp)
	return repo, tx, journal
}

func verifiedFastAbortFixture(t *testing.T) (gitx.Repository, *Transaction, Journal) {
	t.Helper()
	return verifiedFastAbortFixtureWithEnv(t, t.Setenv)
}

func verifiedFastAbortFixtureWithEnv(t *testing.T, setenv func(string, string)) (gitx.Repository, *Transaction, Journal) {
	t.Helper()
	repo, tx, temp, journal := buildVerifiedFastAbortFixture(t, setenv)
	finishVerifiedAbortFixture(t, setenv, repo, tx, temp)
	return repo, tx, journal
}

// newSharedAbortRecoveryBaseline builds the parent-owned real-Git baseline for
// the journal-only abort refusal cases. The fixture's Git environment overrides
// are restored immediately after construction instead of remaining active until
// the parent test ends, so fresh sibling fixtures and other tests keep their
// original environment.
func newSharedAbortRecoveryBaseline(t *testing.T) *sharedRecoveryBaseline {
	t.Helper()
	type savedEnv struct {
		name  string
		value string
		set   bool
	}
	names := []string{verifiedAbortIndexEnv, verifiedAbortPreCommitEnv}
	saved := make([]savedEnv, 0, len(names))
	for _, name := range names {
		value, ok := os.LookupEnv(name)
		saved = append(saved, savedEnv{name: name, value: value, set: ok})
	}
	defer func() {
		for i := len(saved) - 1; i >= 0; i-- {
			entry := saved[i]
			var err error
			if entry.set {
				err = os.Setenv(entry.name, entry.value)
			} else {
				err = os.Unsetenv(entry.name)
			}
			if err != nil {
				t.Errorf("restore %s after shared abort baseline: %v", entry.name, err)
			}
		}
	}()
	repo, tx, _ := verifiedFastAbortFixtureWithEnv(t, func(name, value string) {
		if err := os.Setenv(name, value); err != nil {
			t.Fatalf("set %s for shared abort baseline: %v", name, err)
		}
	})
	return newSharedRecoveryBaselineFrom(t, tx.Root, repo, tx, repo.IndexPath, "a.txt", "b.txt")
}

func runAbortRefusalCase(t *testing.T, name, root string, repo gitx.Repository, tx *Transaction, j Journal, baseline *sharedRecoveryBaseline) {
	t.Helper()
	var obstruction string
	switch name {
	case "git_active":
		obstruction = tx.IndexPath
	case "git_writer_active":
		obstruction = tx.IndexPath + ".lock"
	case "foreign_worktree":
		writeTestFile(t, root, "b.txt", "foreign user edit\n")
	case "bad_handoff":
		j.ParentPrepared = false
	case "missing_verified":
		j.Verified = nil
	case "wrong_index":
		j.Verified.IndexPath = repo.IndexPath
	case "bad_tree":
		j.CommitTree = "invalid"
	case "no_paths":
		j.Files = nil
	case "invalid_paths":
		j.Files = []string{"../a.txt"}
	case "unsorted_paths":
		j.Files = []string{"b.txt", "a.txt"}
	case "corrupt_backup":
		j.Original.IndexSHA256 = strings.Repeat("0", 64)
	case "missing_blob":
		j.Original.Worktree["a.txt"] = strings.Repeat("0", 40)
	case "missing_permission":
		delete(j.Original.Perms, "a.txt")
	case "missing_verified_oid":
		delete(j.Verified.Worktree, "a.txt")
	case "missing_verified_permission":
		delete(j.Verified.Perms, "a.txt")
	case "foreign_mode":
		j.Original.Worktree["a.txt"] = j.Verified.Worktree["a.txt"]
		j.Original.Perms["a.txt"] = "777"
		j.Verified.Perms["a.txt"] = "777"
	case "path_is_directory":
		path := filepath.Join(root, "b.txt")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	case "cannot_hash":
		installFakeGit(t, "fail", fakeGitCommand("hash-object", "--no-filters"), nil)
	}
	if obstruction != "" {
		if err := os.WriteFile(obstruction, []byte("Git owns this"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := persistJournal(tx.journalPath, j); err != nil {
		t.Fatal(err)
	}
	beforeJournal, beforeIndex := fileBytes(t, tx.journalPath), fileBytes(t, repo.IndexPath)
	beforeBackup := fileBytes(t, tx.backupPath)
	for _, dry := range []bool{true, false} {
		got, err := Recover(t.Context(), repo, dry)
		requireRecovery(t, err, "")
		if got.State != "required" || !bytes.Equal(fileBytes(t, tx.journalPath), beforeJournal) ||
			!bytes.Equal(fileBytes(t, repo.IndexPath), beforeIndex) ||
			!bytes.Equal(fileBytes(t, tx.backupPath), beforeBackup) ||
			readTestFile(t, root, "a.txt") != "formatted\n" {
			t.Fatalf("refusal changed recovery evidence, index or matched worktree: %+v", got)
		}
		if baseline != nil && readTestFile(t, root, "b.txt") != baseline.worktrees["b.txt"] {
			t.Fatalf("refusal (dry=%t) changed matched worktree b.txt", dry)
		}
	}
	if obstruction != "" && string(fileBytes(t, obstruction)) != "Git owns this" {
		t.Fatal("recovery changed Git's temporary files")
	}
}

// runSharedAbortRefusalSubtest reapplies the environment that the verified
// abort fixture leaves active for the rest of a fresh subtest: GIT_INDEX_FILE
// is the repository index and OUTFLOW_INTERNAL_PRE_COMMIT is empty. t.Setenv
// restores any ambient values when the subtest completes.
func runSharedAbortRefusalSubtest(t *testing.T, name string, baseline *sharedRecoveryBaseline) {
	t.Helper()
	applyVerifiedAbortFinalEnv(t.Setenv, baseline.repo.IndexPath)
	if !baseline.matches(t, "before "+name) {
		t.FailNow()
	}
	t.Cleanup(func() {
		baseline.restoreJournal(t)
		baseline.matches(t, "after "+name+" cleanup")
	})
	runAbortRefusalCase(t, name, baseline.root, baseline.repo, baseline.tx, mustReadJournal(t, baseline.tx.journalPath), baseline)
}

func TestRecoverAbortedCommitRefusesUnprovenState(t *testing.T) {
	cases := []string{"git_active", "git_writer_active", "foreign_worktree", "bad_handoff", "missing_verified", "wrong_index", "bad_tree", "no_paths", "invalid_paths", "unsorted_paths", "corrupt_backup", "missing_blob", "missing_permission", "missing_verified_oid", "missing_verified_permission", "foreign_mode", "path_is_directory", "cannot_hash"}
	journalOnly := map[string]bool{
		"bad_handoff":                 true,
		"missing_verified":            true,
		"wrong_index":                 true,
		"bad_tree":                    true,
		"no_paths":                    true,
		"invalid_paths":               true,
		"unsorted_paths":              true,
		"corrupt_backup":              true,
		"missing_blob":                true,
		"missing_permission":          true,
		"missing_verified_oid":        true,
		"missing_verified_permission": true,
		"foreign_mode":                true,
	}
	var shared *sharedRecoveryBaseline
	for _, name := range cases {
		if journalOnly[name] {
			if shared == nil {
				shared = newSharedAbortRecoveryBaseline(t)
			}
			baseline := shared
			t.Run(name, func(t *testing.T) {
				runSharedAbortRefusalSubtest(t, name, baseline)
			})
			continue
		}
		t.Run(name, func(t *testing.T) {
			repo, tx, j := verifiedFastAbortFixture(t)
			runAbortRefusalCase(t, name, tx.Root, repo, tx, j, nil)
		})
	}
}

func TestSharedAbortRecoveryBaselineScopesAmbientEnvironment(t *testing.T) {
	const (
		ambientIndex     = "/disposable/ambient-index"
		ambientPreCommit = "ambient-marker"
	)
	t.Setenv("GIT_INDEX_FILE", ambientIndex)
	t.Setenv("OUTFLOW_INTERNAL_PRE_COMMIT", ambientPreCommit)
	baseline := newSharedAbortRecoveryBaseline(t)
	if got := os.Getenv(verifiedAbortIndexEnv); got != ambientIndex {
		t.Fatalf("baseline construction changed ambient GIT_INDEX_FILE = %q, want %q", got, ambientIndex)
	}
	if got := os.Getenv(verifiedAbortPreCommitEnv); got != ambientPreCommit {
		t.Fatalf("baseline construction changed ambient OUTFLOW_INTERNAL_PRE_COMMIT = %q, want %q", got, ambientPreCommit)
	}
	t.Run("shared", func(t *testing.T) {
		runSharedAbortRefusalSubtest(t, "bad_handoff", baseline)
		if got := os.Getenv(verifiedAbortIndexEnv); got != baseline.repo.IndexPath {
			t.Fatalf("shared subtest GIT_INDEX_FILE = %q, want the fixture index %q", got, baseline.repo.IndexPath)
		}
		if got := os.Getenv(verifiedAbortPreCommitEnv); got != "" {
			t.Fatalf("shared subtest OUTFLOW_INTERNAL_PRE_COMMIT = %q, want empty", got)
		}
	})
	if got := os.Getenv(verifiedAbortIndexEnv); got != ambientIndex {
		t.Fatalf("shared subtest did not restore ambient GIT_INDEX_FILE = %q, want %q", got, ambientIndex)
	}
	if got := os.Getenv(verifiedAbortPreCommitEnv); got != ambientPreCommit {
		t.Fatalf("shared subtest did not restore ambient OUTFLOW_INTERNAL_PRE_COMMIT = %q, want %q", got, ambientPreCommit)
	}
}

// runAbortRestoreFailureCase injects one recovery-time fault and proves the
// refusal preserved the journal, index, and matched worktree bytes. The caller
// owns fixture construction and cleanup.
func runAbortRestoreFailureCase(t *testing.T, name string, repo gitx.Repository, tx *Transaction) {
	t.Helper()
	refProbe := fakeGitCommand("rev-parse", "--verify", "HEAD^{commit}")
	wantBytes := "formatted\n"
	switch name {
	case "first_ref_check":
		fakeGitAt(t, "bogus-at", refProbe, 1, map[string]string{fakeGitOIDEnv: strings.Repeat("c", 40)})
	case "second_ref_check":
		fakeGitAt(t, "bogus-at", refProbe, 2, map[string]string{fakeGitOIDEnv: strings.Repeat("c", 40)})
	case "object_removed_before_restore":
		fakeGitAt(t, "fail-at", fakeGitCommand("cat-file", "-e"), 3, nil)
	case "final_worktree_check":
		fakeGitAt(t, "bogus-at", fakeGitCommand("hash-object", "--no-filters", "--", "a.txt"), 2, map[string]string{fakeGitOIDEnv: strings.Repeat("c", 40)})
		wantBytes = "original\n"
	case "final_ref_check":
		fakeGitAt(t, "bogus-at", refProbe, 3, map[string]string{fakeGitOIDEnv: strings.Repeat("c", 40)})
		wantBytes = "original\n"
	case "journal_sync":
		dir := filepath.Dir(tx.journalPath)
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		if probe, err := os.CreateTemp(dir, "write-probe-"); err == nil {
			_ = probe.Close()
			_ = os.Remove(probe.Name())
			t.Skip("the runtime does not enforce directory write permissions")
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		fakeGitAt(t, "chmod-at", refProbe, 3, map[string]string{fakeGitChmodEnv: "0500", fakeGitChmodPathEnv: dir})
		wantBytes = "original\n"
	}
	beforeJournal, beforeIndex := fileBytes(t, tx.journalPath), fileBytes(t, repo.IndexPath)
	got, err := Recover(t.Context(), repo, false)
	requireRecovery(t, err, "")
	if got.State != "required" || !bytes.Equal(fileBytes(t, tx.journalPath), beforeJournal) ||
		!bytes.Equal(fileBytes(t, repo.IndexPath), beforeIndex) || readTestFile(t, tx.Root, "a.txt") != wantBytes {
		t.Fatalf("unexpected state after recovery fault: %+v, %v", got, err)
	}
}

// runSharedAbortRestoreFailureSubtest re-applies the environment the fresh
// verified abort fixture leaves active for the rest of a subtest: GIT_INDEX_FILE
// names the repository index and OUTFLOW_INTERNAL_PRE_COMMIT is empty. t.Setenv
// restores any ambient values when the subtest completes.
func runSharedAbortRestoreFailureSubtest(t *testing.T, name string, baseline *sharedRecoveryBaseline) {
	t.Helper()
	applyVerifiedAbortFinalEnv(t.Setenv, baseline.repo.IndexPath)
	withSharedReadOnlyBaseline(t, name, baseline, func() {
		runAbortRestoreFailureCase(t, name, baseline.repo, baseline.tx)
	})
}

func TestRecoverAbortedCommitRetainsEvidenceOnRestoreFailures(t *testing.T) {
	// The first three ref and object removals fail before restoreOriginalWorktree
	// writes the matched worktree or advances the journal, so they share one
	// verified abort baseline. The final worktree/ref checks and journal sync
	// happen after worktree restoration or alter mtimes and permissions, so each
	// retains a fresh fixture.
	cases := []struct {
		name           string
		sharedReadOnly bool
	}{
		{name: "first_ref_check", sharedReadOnly: true},
		{name: "second_ref_check", sharedReadOnly: true},
		{name: "object_removed_before_restore", sharedReadOnly: true},
		{name: "final_worktree_check"},
		{name: "final_ref_check"},
		{name: "journal_sync"},
	}
	var shared *sharedRecoveryBaseline
	for _, tc := range cases {
		if tc.sharedReadOnly {
			if shared == nil {
				shared = newSharedAbortRecoveryBaseline(t)
			}
			baseline := shared
			t.Run(tc.name, func(t *testing.T) {
				runSharedAbortRestoreFailureSubtest(t, tc.name, baseline)
			})
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			repo, tx, _ := verifiedFastAbortFixture(t)
			runAbortRestoreFailureCase(t, tc.name, repo, tx)
		})
	}
}

func TestRecoverResumesPartlyRestoredAbortedCommit(t *testing.T) {
	repo, tx, _ := verifiedAbortFixture(t)
	writeTestFile(t, tx.Root, "a.txt", "original\n")
	before := fileBytes(t, repo.IndexPath)
	result, err := Recover(t.Context(), repo, false)
	if err != nil || result.State != "restored" || readTestFile(t, tx.Root, "a.txt") != "original\n" ||
		readTestFile(t, tx.Root, "b.txt") != "original\n" || !bytes.Equal(fileBytes(t, repo.IndexPath), before) {
		t.Fatalf("resumed recovery: %+v, %v", result, err)
	}
}
