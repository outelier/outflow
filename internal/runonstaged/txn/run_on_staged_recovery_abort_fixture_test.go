package txn

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
)

type abortEnvCall struct {
	name  string
	value string
}

type abortSnapshot struct {
	repo    gitx.Repository
	tx      *Transaction
	temp    string
	journal Journal
	calls   []abortEnvCall
}

type abortComparison struct {
	envCalls []abortEnvCall
	dirShape map[string]string
	objects  []string
}

func requireAbortEqual(t *testing.T, label string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %+v, want %+v", label, got, want)
	}
}

func buildAbortSnapshot(t *testing.T, fast bool) abortSnapshot {
	t.Helper()
	var calls []abortEnvCall
	setenv := func(name, value string) {
		calls = append(calls, abortEnvCall{name: name, value: value})
		t.Setenv(name, value)
	}
	var (
		repo    gitx.Repository
		tx      *Transaction
		temp    string
		journal Journal
	)
	if fast {
		repo, tx, temp, journal = buildVerifiedFastAbortFixture(t, setenv)
	} else {
		repo, tx, temp, journal = buildVerifiedAbortFixture(t, setenv)
	}
	requireAbortIndexDigests(t, repo, tx, temp, journal)
	finishVerifiedAbortFixture(t, setenv, repo, tx, temp)
	return abortSnapshot{repo: repo, tx: tx, temp: temp, journal: journal, calls: calls}
}

func abortRelativePath(t *testing.T, root, path string) string {
	t.Helper()
	if path == "" {
		return ""
	}
	relative, err := filepath.Rel(root, path)
	if err != nil {
		t.Fatalf("relative path from %q to %q: %v", root, path, err)
	}
	return filepath.ToSlash(relative)
}

func cloneAbortCheckpoint(checkpoint *Checkpoint) *Checkpoint {
	if checkpoint == nil {
		return nil
	}
	cloned := cloneCheckpoint(*checkpoint)
	if checkpoint.Worktree == nil {
		cloned.Worktree = nil
	}
	if checkpoint.Modes == nil {
		cloned.Modes = nil
	}
	if checkpoint.Perms == nil {
		cloned.Perms = nil
	}
	if checkpoint.Merge == nil {
		cloned.Merge = nil
	}
	if checkpoint.OIDs == nil {
		cloned.OIDs = nil
	}
	if checkpoint.IndexModes == nil {
		cloned.IndexModes = nil
	}
	return &cloned
}

func cloneAbortJournal(journal Journal) Journal {
	cloned := journal
	cloned.Original = *cloneAbortCheckpoint(&journal.Original)
	cloned.Files, cloned.Partials = slices.Clone(journal.Files), slices.Clone(journal.Partials)
	cloned.Intended, cloned.Verified = cloneAbortCheckpoint(journal.Intended), cloneAbortCheckpoint(journal.Verified)
	return cloned
}

// normalizeAbortJournal returns a copy with inherently fixture-specific values
// replaced. It never mutates journal, its checkpoint pointers, or its maps.
func normalizeAbortJournal(t *testing.T, journal Journal, root string) Journal {
	t.Helper()
	normalize := func(cp *Checkpoint) *Checkpoint {
		if cp == nil {
			return nil
		}
		copied := *cp
		copied.IndexPath = abortRelativePath(t, root, cp.IndexPath)
		copied.IndexSHA256 = "<INDEX-SHA256>"
		return &copied
	}
	normalized := journal
	normalized.Dir = abortRelativePath(t, root, journal.Dir)
	normalized.Root, normalized.PID, normalized.StartedAt = "<ROOT>", 0, time.Time{}
	normalized.Original = *normalize(&journal.Original)
	normalized.Intended = normalize(journal.Intended)
	normalized.Verified = normalize(journal.Verified)
	return normalized
}

func abortSlashPath(path string, separator rune) string {
	if separator == '/' {
		return path
	}
	return strings.ReplaceAll(path, string(separator), "/")
}

func abortWalk(t *testing.T, root string) (map[string]string, []string) {
	t.Helper()
	shape := make(map[string]string)
	var files []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		key := abortSlashPath(relative, filepath.Separator)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case entry.IsDir():
			shape[key] = "dir:" + info.Mode().Perm().String()
		case info.Mode().IsRegular():
			shape[key] = "file:" + info.Mode().Perm().String()
			files = append(files, key)
		default:
			shape[key] = "other:" + info.Mode().String()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	return shape, files
}

func requireAbortMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%q exists or cannot be inspected: %v", path, err)
	}
}

func requireAbortIndexDigests(t *testing.T, repo gitx.Repository, tx *Transaction, temp string, journal Journal) {
	t.Helper()
	if journal.Intended == nil || journal.Verified == nil {
		t.Fatalf("index digests: journal intended=%v verified=%v, want both checkpoints", journal.Intended, journal.Verified)
	}
	tempBytes, backupBytes, defaultBytes := fileBytes(t, temp), fileBytes(t, tx.backupPath), fileBytes(t, repo.IndexPath)
	requireAbortEqual(t, "verified index digest", journal.Verified.IndexSHA256, sha256Hex(tempBytes))
	requireAbortEqual(t, "intended index digest", journal.Intended.IndexSHA256, journal.Verified.IndexSHA256)
	requireAbortEqual(t, "original index digest", journal.Original.IndexSHA256, sha256Hex(backupBytes))
	requireAbortEqual(t, "index backup bytes", backupBytes, defaultBytes)
	requireAbortEqual(t, "default index digest", journal.Original.IndexSHA256, sha256Hex(defaultBytes))
}

func abortEntry(t *testing.T, entries []IndexEntry, path string) IndexEntry {
	t.Helper()
	for _, entry := range entries {
		if entry.Path == path {
			return entry
		}
	}
	t.Fatalf("index entries lack %q: %+v", path, entries)
	return IndexEntry{}
}

func requireAbortEnvCalls(t *testing.T, label string, snap abortSnapshot) []abortEnvCall {
	t.Helper()
	want := []abortEnvCall{
		{verifiedAbortIndexEnv, snap.temp},
		{verifiedAbortPreCommitEnv, "1"},
		{verifiedAbortIndexEnv, snap.repo.IndexPath},
		{verifiedAbortPreCommitEnv, ""},
	}
	requireAbortEqual(t, label+": environment calls", snap.calls, want)
	normalized := make([]abortEnvCall, len(snap.calls))
	for index, call := range snap.calls {
		value := call.value
		if filepath.IsAbs(value) {
			value = abortRelativePath(t, snap.repo.Root, value)
		}
		normalized[index] = abortEnvCall{name: call.name, value: value}
	}
	return normalized
}

func requireAbortFixtureState(t *testing.T, label string, snap abortSnapshot) abortComparison {
	t.Helper()
	journal := snap.journal
	if journal.Intended == nil || journal.Verified == nil {
		t.Fatalf("%s: journal intended=%v verified=%v, want both checkpoints", label, journal.Intended, journal.Verified)
	}
	check := func(field string, got, want any) {
		t.Helper()
		requireAbortEqual(t, label+": "+field, got, want)
	}
	paths := []string{"a.txt", "b.txt"}
	wantTemp := filepath.Join(snap.repo.GitDir, "next-index-8239.lock")
	check("relative paths", map[string]string{
		"root":            journal.Root,
		"tx root":         snap.tx.Root,
		"transaction dir": abortRelativePath(t, journal.Root, journal.Dir),
		"journal path":    abortRelativePath(t, journal.Root, snap.tx.journalPath),
		"backup path":     filepath.ToSlash(abortRelativePath(t, snap.tx.Dir, snap.tx.backupPath)),
		"objects dir":     abortRelativePath(t, snap.tx.Dir, snap.tx.objectsDir()),
		"temp index":      abortRelativePath(t, snap.repo.Root, snap.temp),
		"tx index":        abortRelativePath(t, snap.repo.Root, snap.tx.IndexPath),
	}, map[string]string{
		"root":            snap.repo.Root,
		"tx root":         snap.repo.Root,
		"transaction dir": filepath.ToSlash(filepath.Join(".git", ".outflow", "run-on-staged", "txn", journal.ID)),
		"journal path":    ".git/.outflow/run-on-staged/journal.json",
		"backup path":     "index.backup",
		"objects dir":     "reconcile/objects",
		"temp index":      ".git/next-index-8239.lock",
		"tx index":        ".git/next-index-8239.lock",
	})
	check("tx dir", snap.tx.Dir, journal.Dir)
	check("temporary index", snap.temp, wantTemp)
	check("tx index", snap.tx.IndexPath, wantTemp)
	for name, checkpoint := range map[string]Checkpoint{"original": journal.Original, "intended": *journal.Intended, "verified": *journal.Verified} {
		check(name+" index path", checkpoint.IndexPath, wantTemp)
		check(name+" temporary commit index", temporaryCommitPath(snap.repo, checkpoint.IndexPath), true)
		check(name+" index parent", sameFileOrPath(filepath.Dir(checkpoint.IndexPath), snap.repo.GitDir), true)
	}
	requireAbortMissing(t, snap.temp)
	requireAbortMissing(t, snap.tx.IndexPath)
	check("files", journal.Files, []string{"a.txt", "b.txt"})
	check("partial count", len(journal.Partials), 0)
	for _, path := range paths {
		check("worktree "+path, readTestFile(t, snap.tx.Root, path), "formatted\n")
		info, err := os.Lstat(filepath.Join(snap.tx.Root, filepath.FromSlash(path)))
		if err != nil {
			t.Fatal(err)
		}
		check("worktree mode "+path, worktreeMode(info.Mode()), journal.Verified.Modes[path])
		check("worktree permission "+path, encodePerm(info.Mode()), journal.Verified.Perms[path])
	}
	entries := func(indexPath string) []IndexEntry {
		parsed, err := snap.tx.entriesFor(t.Context(), indexPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	defaultEntries := entries(snap.repo.IndexPath)
	backupEntries := entries(snap.tx.backupPath)
	commitEntries := entries(filepath.Join(snap.tx.Dir, "commit-index"))
	check("default entry count", len(defaultEntries), 2)
	check("backup entries", backupEntries, defaultEntries)
	check("commit entry count", len(commitEntries), 2)
	for _, path := range paths {
		originalWant := IndexEntry{Mode: journal.Original.IndexModes[path], OID: journal.Original.OIDs[path], Stage: "0", Path: path}
		verifiedWant := IndexEntry{Mode: journal.Verified.IndexModes[path], OID: journal.Verified.OIDs[path], Stage: "0", Path: path}
		check("default entry "+path, abortEntry(t, defaultEntries, path), originalWant)
		check("commit entry "+path, abortEntry(t, commitEntries, path), verifiedWant)
		check("original blob "+path, string(runGit(t, snap.repo, "cat-file", "-p", originalWant.OID)), "original\n")
		check("verified blob "+path, string(runGit(t, snap.repo, "cat-file", "-p", verifiedWant.OID)), "formatted\n")
	}
	check("commit tree oid", validateIndexOID(journal.CommitTree), nil)
	treeEntries, err := parseIndexEntries(runGit(t, snap.repo, "--no-replace-objects", "--literal-pathspecs", "ls-tree", "-r", "-z", "--full-tree", "--format=%(objectmode) %(objectname) 0%x09%(path)", journal.CommitTree))
	check("tree parse error", err, nil)
	check("tree entries", treeEntries, commitEntries)
	_, objects := abortWalk(t, snap.tx.objectsDir())
	var expectedObjects []string
	for _, path := range paths {
		oid := journal.Original.Worktree[path]
		check("original worktree oid "+path, validateIndexOID(oid), nil)
		relative := filepath.ToSlash(filepath.Join(oid[:2], oid[2:]))
		check("private object presence "+path, slices.Contains(objects, relative), true)
		expectedObjects = append(expectedObjects, relative)
		var content bytes.Buffer
		err := snap.tx.privateGit(t.Context(), nil, &content, "cat-file", "blob", oid)
		check("private object read error "+path, err, nil)
		check("private object content "+path, content.String(), "original\n")
	}
	slices.Sort(expectedObjects)
	expectedObjects = slices.Compact(expectedObjects)
	check("private object inventory", objects, expectedObjects)
	envCalls := requireAbortEnvCalls(t, label, snap)
	check("lease released", snap.tx.Lease == nil, true)
	check("idempotent close error", snap.tx.Close(), nil)
	check("tx phase", snap.tx.phase, PhaseAwaitingPostCommit)
	for _, path := range []string{snap.tx.journalPath, snap.tx.backupPath, filepath.Join(snap.tx.Dir, "commit-index"), snap.tx.objectsDir()} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("%s: durable path %q unavailable: %v", label, path, err)
		}
	}
	// The sibling run-on-staged .lock file stores lease owner diagnostics that
	// lockx rewrites on every acquire/release, so its bytes are intentionally
	// excluded from fixture comparisons. Assert lease behavior explicitly by
	// acquiring the released fixture lease, and successful real recovery later
	// proves recovery can acquire it too.
	lease, err := lockx.Acquire(filepath.Join(filepath.Dir(snap.tx.journalPath), ".lock"), "outflow run-on-staged")
	if err != nil {
		t.Fatalf("%s: fixture did not release its lease: %v", label, err)
	}
	if err := lease.Close(); err != nil {
		t.Fatalf("%s: close acquired lease: %v", label, err)
	}
	shape, _ := abortWalk(t, snap.tx.Dir)
	return abortComparison{envCalls: envCalls, dirShape: shape, objects: objects}
}

func requireAbortFixtureEquivalent(t *testing.T, full, fast abortSnapshot) {
	t.Helper()
	fullBefore, fastBefore := cloneAbortJournal(full.journal), cloneAbortJournal(fast.journal)
	fullComparison := requireAbortFixtureState(t, "full", full)
	fastComparison := requireAbortFixtureState(t, "fast", fast)
	requireAbortEqual(t, "fixture comparison state", fastComparison, fullComparison)
	fullNormalized := normalizeAbortJournal(t, full.journal, full.repo.Root)
	fastNormalized := normalizeAbortJournal(t, fast.journal, fast.repo.Root)
	requireAbortEqual(t, "original full journal after normalization", full.journal, fullBefore)
	requireAbortEqual(t, "original fast journal after normalization", fast.journal, fastBefore)
	requireAbortEqual(t, "normalized journal", fastNormalized, fullNormalized)
}

type abortEvidence struct {
	journal, backup, index []byte
	a, b                   string
}

const abortIndexObstructionBytes = "Git owns this"

func captureAbortEvidence(t *testing.T, snap abortSnapshot) abortEvidence {
	t.Helper()
	return abortEvidence{
		journal: fileBytes(t, snap.tx.journalPath),
		backup:  fileBytes(t, snap.tx.backupPath),
		index:   fileBytes(t, snap.repo.IndexPath),
		a:       readTestFile(t, snap.tx.Root, "a.txt"),
		b:       readTestFile(t, snap.tx.Root, "b.txt"),
	}
}

func createAbortIndexObstruction(t *testing.T, snap abortSnapshot) string {
	t.Helper()
	path := snap.tx.IndexPath + ".lock"
	requireAbortMissing(t, path)
	t.Cleanup(func() {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("remove test-owned index obstruction %q: %v", path, err)
		}
	})
	if err := os.WriteFile(path, []byte(abortIndexObstructionBytes), 0o600); err != nil {
		t.Fatalf("create test-owned index obstruction %q: %v", path, err)
	}
	return path
}

func removeAbortIndexObstruction(t *testing.T, path string) {
	t.Helper()
	requireAbortEqual(t, "test-owned obstruction bytes", string(fileBytes(t, path)), abortIndexObstructionBytes)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove test-owned index obstruction %q: %v", path, err)
	}
	requireAbortMissing(t, path)
}

func requireAbortEvidencePreserved(t *testing.T, label string, snap abortSnapshot, before abortEvidence) {
	t.Helper()
	after := captureAbortEvidence(t, snap)
	requireAbortEqual(t, label+": preserved evidence", after, before)
	requireAbortMissing(t, snap.temp)
}

func activateAbortEnv(t *testing.T, label string, snap abortSnapshot) {
	t.Helper()
	t.Setenv(verifiedAbortIndexEnv, snap.repo.IndexPath)
	t.Setenv(verifiedAbortPreCommitEnv, "")
	if os.Getenv(verifiedAbortIndexEnv) != snap.repo.IndexPath || os.Getenv(verifiedAbortPreCommitEnv) != "" {
		t.Fatalf("%s: active fixture environment did not match %q", label, snap.repo.IndexPath)
	}
}

func abortNormalizedError(root string, err error) string {
	if err == nil {
		return ""
	}
	normalized := strings.ReplaceAll(err.Error(), root, "<ROOT>")
	quoted := strconv.Quote(root)
	return strings.ReplaceAll(normalized, quoted[1:len(quoted)-1], "<ROOT>")
}

func abortNormalizedResult(t *testing.T, root string, result RecoveryResult) RecoveryResult {
	t.Helper()
	result.Journal = abortRelativePath(t, root, result.Journal)
	return result
}

func requireAbortRecoveryOutcomes(t *testing.T, full, fast abortSnapshot) {
	t.Helper()
	type outcome struct {
		err    string
		result RecoveryResult
	}
	items := []struct {
		label string
		snap  abortSnapshot
	}{{"full", full}, {"fast", fast}}
	before := make([]abortEvidence, len(items))
	var dry, real [2]outcome
	for index, item := range items {
		before[index] = captureAbortEvidence(t, item.snap)
		activateAbortEnv(t, item.label+" dry", item.snap)
		result, err := Recover(t.Context(), item.snap.repo, true)
		if err != nil || result.State != "restored" {
			t.Fatalf("%s: dry recovery = %+v, %v, want restored", item.label, result, err)
		}
		requireAbortEvidencePreserved(t, item.label+" dry", item.snap, before[index])
		dry[index] = outcome{abortNormalizedError(item.snap.repo.Root, err), abortNormalizedResult(t, item.snap.repo.Root, result)}
	}
	requireAbortEqual(t, "dry recovery outcomes", dry[1], dry[0])
	for index, item := range items {
		original := item.snap.journal
		activateAbortEnv(t, item.label+" real", item.snap)
		result, err := Recover(t.Context(), item.snap.repo, false)
		if err != nil || result.State != "restored" {
			t.Fatalf("%s: real recovery = %+v, %v, want restored", item.label, result, err)
		}
		requireAbortMissing(t, item.snap.tx.journalPath)
		requireAbortMissing(t, item.snap.tx.Dir)
		requireAbortMissing(t, item.snap.temp)
		requireAbortEqual(t, item.label+" default index after recovery", fileBytes(t, item.snap.repo.IndexPath), before[index].index)
		for _, path := range []string{"a.txt", "b.txt"} {
			requireAbortEqual(t, item.label+" restored "+path, readTestFile(t, item.snap.tx.Root, path), "original\n")
			info, err := os.Lstat(filepath.Join(item.snap.tx.Root, filepath.FromSlash(path)))
			requireAbortEqual(t, item.label+" restored stat error "+path, err, nil)
			requireAbortEqual(t, item.label+" restored permission "+path, encodePerm(info.Mode()), original.Original.Perms[path])
		}
		real[index] = outcome{abortNormalizedError(item.snap.repo.Root, err), abortNormalizedResult(t, item.snap.repo.Root, result)}
	}
	requireAbortEqual(t, "real recovery outcomes", real[1], real[0])
}

func requireAbortRefusalEquivalent(t *testing.T, full, fast abortSnapshot) {
	t.Helper()
	items := []struct {
		label string
		snap  abortSnapshot
	}{{"full", full}, {"fast", fast}}
	before := make([]abortEvidence, len(items))
	obstructions := make([]string, len(items))
	for index, item := range items {
		obstructions[index] = createAbortIndexObstruction(t, item.snap)
		before[index] = captureAbortEvidence(t, item.snap)
		requireAbortEqual(t, item.label+" obstruction bytes", string(fileBytes(t, obstructions[index])), abortIndexObstructionBytes)
	}
	for _, dryRun := range []bool{true, false} {
		var errors [2]string
		var results [2]RecoveryResult
		mode := map[bool]string{true: "dry", false: "real"}[dryRun]
		for index, item := range items {
			label := item.label + " refusal " + mode
			activateAbortEnv(t, label, item.snap)
			result, err := Recover(t.Context(), item.snap.repo, dryRun)
			requireRecovery(t, err, "cannot prove Git discarded its temporary commit index")
			if !strings.Contains(err.Error(), filepath.Base(obstructions[index])) {
				t.Fatalf("%s: refusal error %v does not name obstruction %q", label, err, filepath.Base(obstructions[index]))
			}
			requireAbortEqual(t, label+" state", result.State, "required")
			requireAbortEvidencePreserved(t, label, item.snap, before[index])
			requireAbortEqual(t, label+" obstruction bytes", string(fileBytes(t, obstructions[index])), abortIndexObstructionBytes)
			errors[index] = abortNormalizedError(item.snap.repo.Root, err)
			results[index] = abortNormalizedResult(t, item.snap.repo.Root, result)
		}
		requireAbortEqual(t, "refusal errors", errors[1], errors[0])
		requireAbortEqual(t, "refusal results", results[1], results[0])
	}
	for index, item := range items {
		label := item.label + " obstruction cleanup"
		removeAbortIndexObstruction(t, obstructions[index])
		requireAbortEvidencePreserved(t, label, item.snap, before[index])
	}
}

func TestAbortFixtureInventoryKeysNormalizeWindowsSeparators(t *testing.T) {
	requireAbortEqual(t, "windows-style key", abortSlashPath(`reconcile\objects\ab\cdef`, '\\'), "reconcile/objects/ab/cdef")
	requireAbortEqual(t, "unix-style key", abortSlashPath("reconcile/objects/ab/cdef", '/'), "reconcile/objects/ab/cdef")
	cloned := cloneAbortJournal(Journal{Original: Checkpoint{Worktree: nil, Modes: map[string]string{}}})
	if cloned.Original.Worktree != nil || cloned.Original.Modes == nil {
		t.Fatalf("cloneAbortJournal masked nil-map differences: worktree=%v modes=%v", cloned.Original.Worktree, cloned.Original.Modes)
	}
}

// TestVerifiedFastAbortFixtureMatchesFullLifecycle is the permanent
// differential regression for the fast aborted-commit fixture. It builds one
// independent full/fast pair, compares all recovery-relevant durable state,
// proves matching refusal under a test-owned lock obstruction, removes only that
// obstruction, and proves matching dry/real recovery outcomes on the same pair.
func TestVerifiedFastAbortFixtureMatchesFullLifecycle(t *testing.T) {
	full, fast := buildAbortSnapshot(t, false), buildAbortSnapshot(t, true)
	requireAbortFixtureEquivalent(t, full, fast)
	requireAbortRefusalEquivalent(t, full, fast)
	requireAbortRecoveryOutcomes(t, full, fast)
}
