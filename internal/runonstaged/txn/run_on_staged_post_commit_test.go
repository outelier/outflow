package txn

// Post-commit companion coverage. Every fixture is a disposable repository
// under t.TempDir built with real Git; no live repository, hook, index lock, or
// journal is touched. The fixture reproduces the observable shape left by a
// path-limited commit: HEAD contains the formatted blob while the destination
// index still carries the known unformatted pre-task blob, and the journal is
// the verified temporary-commit handoff. PostCommit itself resolves the export,
// checks the new HEAD, and reconciles only the destination entry.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outelier/core/gitx"
)

const (
	postCommitPath        = "a.txt"
	postCommitUnrelated   = "b.txt"
	postCommitUnformatted = "staged a\n"
	postCommitFormatted   = "formatted a\n"
)

// postCommitFixture is one disposable path-limited-commit handoff.
type postCommitFixture struct {
	Root        string
	Repo        gitx.Repository
	Destination string
	ParentHead  string
	Commit      string
	Tree        string
	Branch      string
	Unformatted string
	Formatted   string
	JournalPath string
	Dir         string
	Journal     Journal
}

// newPostCommitFixture commits a base, stages the known-unformatted blobs, and
// creates a path-limited commit containing only the formatted a.txt blob while
// leaving the destination index at the unformatted pre-task entry.
func newPostCommitFixture(t *testing.T) postCommitFixture {
	t.Helper()
	root, repo := testRepo(t)
	writeTestFile(t, root, postCommitPath, "base a\n")
	writeTestFile(t, root, postCommitUnrelated, "base b\n")
	stage(t, repo, postCommitPath, postCommitUnrelated)
	runGit(t, repo, "commit", "-m", "base")
	return buildPostCommitFixture(t, root, repo)
}

// newLinkedPostCommitFixture builds the same handoff in a linked worktree so
// post-commit exports an absolute index below the common Git directory.
func newLinkedPostCommitFixture(t *testing.T) postCommitFixture {
	t.Helper()
	root, repo := testRepo(t)
	writeTestFile(t, root, postCommitPath, "base a\n")
	writeTestFile(t, root, postCommitUnrelated, "base b\n")
	stage(t, repo, postCommitPath, postCommitUnrelated)
	runGit(t, repo, "commit", "-m", "base")

	linked := filepath.Join(t.TempDir(), "linked")
	runGit(t, repo, "worktree", "add", "-b", "linked-post-commit", linked)
	linkedRepo, err := gitx.Discover(context.Background(), linked)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(linkedRepo.IndexPath) || !strings.Contains(filepath.ToSlash(linkedRepo.GitDir), "/worktrees/") {
		t.Fatalf("linked worktree GitDir/IndexPath = %q/%q, want a linked worktree", linkedRepo.GitDir, linkedRepo.IndexPath)
	}
	return buildPostCommitFixture(t, linked, linkedRepo)
}

func buildPostCommitFixture(t *testing.T, root string, repo gitx.Repository) postCommitFixture {
	t.Helper()
	ctx := context.Background()
	parent := strings.TrimSpace(string(runGit(t, repo, "rev-parse", "--verify", "HEAD")))
	branch := strings.TrimSpace(string(runGit(t, repo, "symbolic-ref", "--quiet", "--short", "HEAD")))
	if branch == "" {
		t.Fatal("fixture HEAD is not on a branch")
	}

	writeTestFile(t, root, postCommitPath, postCommitUnformatted)
	writeTestFile(t, root, postCommitUnrelated, "staged b\n")
	stage(t, repo, postCommitPath, postCommitUnrelated)
	indexOutput := runGit(t, repo, "--literal-pathspecs", "ls-files", "-z", "-s", "--", postCommitPath, postCommitUnrelated)
	entries, err := parseIndexEntries(indexOutput)
	if err != nil {
		t.Fatalf("parse fixture index entries: %v", err)
	}
	staged := make(map[string]IndexEntry, len(entries))
	for _, entry := range entries {
		if entry.Stage != "0" || entry.Mode != "100644" {
			t.Fatalf("fixture index entry %+v = mode %q stage %q, want mode 100644 stage 0", entry, entry.Mode, entry.Stage)
		}
		if _, duplicate := staged[entry.Path]; duplicate {
			t.Fatalf("fixture has duplicate index entry for %q", entry.Path)
		}
		staged[entry.Path] = entry
	}
	unformattedEntry, ok := staged[postCommitPath]
	if !ok || unformattedEntry.OID == "" {
		t.Fatal("fixture did not stage the unformatted blob")
	}
	unrelated, ok := staged[postCommitUnrelated]
	if !ok || unrelated.OID == "" {
		t.Fatal("fixture did not stage the unrelated blob")
	}
	unformatted := unformattedEntry.OID

	writeTestFile(t, root, postCommitPath, postCommitFormatted)
	formatted := strings.TrimSpace(string(runGit(t, repo, "hash-object", "-w", "--", postCommitPath)))

	// Build the path-limited tree directly from the two known staged entries so
	// the destination index keeps the unformatted entry Git exports to
	// post-commit and no private index is written.
	data, err := os.ReadFile(repo.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	mktreeInput := fmt.Sprintf("100644 blob %s\t%s\x00%s blob %s\t%s\x00",
		formatted, postCommitPath, unrelated.Mode, unrelated.OID, postCommitUnrelated)
	tree := strings.TrimSpace(string(runGitInput(t, repo, mktreeInput, "mktree", "-z")))
	if err := validateIndexOID(tree); err != nil {
		t.Fatalf("fixture mktree tree: %v", err)
	}
	commit := strings.TrimSpace(string(runGit(t, repo, "commit-tree", "-p", parent, "-m", "path-limited", tree)))
	runGit(t, repo, "update-ref", "refs/heads/"+branch, commit, parent)

	runRoot, err := gitPath(ctx, repo, ".outflow/run-on-staged")
	if err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(runRoot, "journal.json")
	id := "post-commit-fixture"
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
			Head:       parent,
			Branch:     branch,
			IndexPath:  temporaryIndex,
			Worktree:   map[string]string{},
			Merge:      map[string]string{},
			OIDs:       map[string]string{postCommitPath: unformatted},
			IndexModes: map[string]string{postCommitPath: "100644"},
		},
		Verified: &Checkpoint{
			Head:       commit,
			Branch:     branch,
			IndexPath:  repo.IndexPath,
			Worktree:   map[string]string{},
			Merge:      map[string]string{},
			OIDs:       map[string]string{postCommitPath: formatted},
			IndexModes: map[string]string{postCommitPath: "100644"},
		},
		Files: []string{postCommitPath},
	}
	intended := cloneCheckpoint(*journal.Verified)
	journal.Intended = &intended
	if err := persistJournal(journalPath, journal); err != nil {
		t.Fatal(err)
	}

	return postCommitFixture{
		Root:        root,
		Repo:        repo,
		Destination: repo.IndexPath,
		ParentHead:  parent,
		Commit:      commit,
		Tree:        tree,
		Branch:      branch,
		Unformatted: unformatted,
		Formatted:   formatted,
		JournalPath: journalPath,
		Dir:         dir,
		Journal:     journal,
	}
}

type postCommitTreeEntry struct {
	mode, objectType, oid string
}

func postCommitTreeEntries(t *testing.T, fixture postCommitFixture) map[string]postCommitTreeEntry {
	t.Helper()
	output := runGit(t, fixture.Repo, "ls-tree", "-z", "--full-tree", fixture.Tree)
	entries := make(map[string]postCommitTreeEntry)
	for _, record := range bytes.Split(output, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		meta, path, ok := bytes.Cut(record, []byte{'\t'})
		if !ok {
			t.Fatalf("malformed ls-tree record %q: missing path", record)
		}
		fields := strings.Fields(string(meta))
		if len(fields) != 3 {
			t.Fatalf("malformed ls-tree record %q: want mode, type, and object ID", record)
		}
		if _, duplicate := entries[string(path)]; duplicate {
			t.Fatalf("duplicate ls-tree entry for %q", path)
		}
		entries[string(path)] = postCommitTreeEntry{mode: fields[0], objectType: fields[1], oid: fields[2]}
	}
	return entries
}

func postCommitObjectContents(t *testing.T, repo gitx.Repository, oids ...string) map[string]string {
	t.Helper()
	unique := make([]string, 0, len(oids))
	seen := make(map[string]struct{}, len(oids))
	for _, oid := range oids {
		if _, ok := seen[oid]; ok {
			continue
		}
		seen[oid] = struct{}{}
		unique = append(unique, oid)
	}
	remaining := runGitInput(t, repo, strings.Join(unique, "\n")+"\n", "cat-file", "--batch")
	contents := make(map[string]string, len(unique))
	for _, want := range unique {
		lineEnd := bytes.IndexByte(remaining, '\n')
		if lineEnd < 0 {
			t.Fatalf("cat-file response for %q is missing a header newline", want)
		}
		header := remaining[:lineEnd]
		remaining = remaining[lineEnd+1:]
		fields := strings.Fields(string(header))
		if len(fields) != 3 || fields[0] != want || fields[1] != "blob" {
			t.Fatalf("cat-file header for %q = %q, want a blob record", want, header)
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 {
			t.Fatalf("cat-file size for %q = %q: %v", want, fields[2], err)
		}
		if size >= len(remaining) || remaining[size] != '\n' {
			t.Fatalf("cat-file contents for %q lack a %d-byte payload and newline", want, size)
		}
		contents[want] = string(remaining[:size])
		remaining = remaining[size+1:]
	}
	if len(remaining) != 0 {
		t.Fatalf("cat-file produced %d unexpected trailing bytes", len(remaining))
	}
	return contents
}

// TestPostCommitFixtureTreeMatchesPrivateIndexTree proves the fixture tree is
// identical to the tree independently produced by the previous private-index
// update-index/write-tree path, while the destination index keeps its staged
// unformatted entry, bytes, backup, branch, and parent semantics. Linked
// worktree coverage remains in TestPostCommitExportResolution; this differential
// tree comparison intentionally exercises only the normal worktree to avoid
// adding another full linked fixture and its Git startup cost.
func TestPostCommitFixtureTreeMatchesPrivateIndexTree(t *testing.T) {
	t.Parallel()
	fixture := newPostCommitFixture(t)

	destination := fileBytes(t, fixture.Destination)
	backupPath := filepath.Join(fixture.Dir, "index.backup")
	if backup := fileBytes(t, backupPath); !bytes.Equal(backup, destination) {
		t.Fatal("destination index differs from the transaction backup")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(backupPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("index backup mode = %#o, want 0600", info.Mode().Perm())
		}
	}

	indexEntriesOutput := runGit(t, fixture.Repo, "--literal-pathspecs", "ls-files", "-z", "-s", "--", postCommitPath, postCommitUnrelated)
	indexEntries, err := parseIndexEntries(indexEntriesOutput)
	if err != nil {
		t.Fatalf("parse destination index entries: %v", err)
	}
	staged := make(map[string]IndexEntry, len(indexEntries))
	for _, entry := range indexEntries {
		if _, duplicate := staged[entry.Path]; duplicate {
			t.Fatalf("duplicate destination index entry for %q", entry.Path)
		}
		staged[entry.Path] = entry
	}
	indexA, ok := staged[postCommitPath]
	if !ok || indexA.Mode != "100644" || indexA.Stage != "0" || indexA.OID != fixture.Unformatted {
		t.Fatalf("destination a.txt entry = %+v, want mode 100644 stage 0 object %q", indexA, fixture.Unformatted)
	}
	indexB, ok := staged[postCommitUnrelated]
	if !ok || indexB.Mode != "100644" || indexB.Stage != "0" || indexB.OID == "" {
		t.Fatalf("destination b.txt entry = %+v, want mode 100644 stage 0 staged object", indexB)
	}
	unrelated := indexB.OID

	privateIndex := filepath.Join(t.TempDir(), "private-index")
	if err := os.WriteFile(privateIndex, destination, 0o600); err != nil {
		t.Fatal(err)
	}
	runGitIndex(t, fixture.Repo, privateIndex, "update-index", "--add", "--cacheinfo", "100644,"+fixture.Formatted+","+postCommitPath)
	wantTree := strings.TrimSpace(string(runGitIndex(t, fixture.Repo, privateIndex, "write-tree")))
	if fixture.Tree != wantTree {
		t.Fatalf("fixture tree = %q, want private-index tree %q", fixture.Tree, wantTree)
	}
	if got := fileBytes(t, fixture.Destination); !bytes.Equal(got, destination) {
		t.Fatal("destination index changed while generating the independent private-index tree")
	}
	if fixture.Journal.CommitTree != fixture.Tree {
		t.Fatalf("journal commit tree = %q, want fixture tree %q", fixture.Journal.CommitTree, fixture.Tree)
	}

	entries := postCommitTreeEntries(t, fixture)
	if got := entries[postCommitPath]; got.mode != "100644" || got.objectType != "blob" || got.oid != fixture.Formatted {
		t.Fatalf("tree a.txt entry = %+v, want mode 100644 blob %s", got, fixture.Formatted)
	}
	if got := entries[postCommitUnrelated]; got.mode != "100644" || got.objectType != "blob" || got.oid != unrelated {
		t.Fatalf("tree b.txt entry = %+v, want mode 100644 blob %s", got, unrelated)
	}
	contents := postCommitObjectContents(t, fixture.Repo, fixture.Unformatted, unrelated, fixture.Formatted)
	if got := contents[fixture.Unformatted]; got != postCommitUnformatted {
		t.Fatalf("destination a.txt = %q, want %q", got, postCommitUnformatted)
	}
	if got := contents[unrelated]; got != "staged b\n" {
		t.Fatalf("shared staged b.txt content = %q, want %q", got, "staged b\n")
	}
	if got := contents[entries[postCommitPath].oid]; got != postCommitFormatted {
		t.Fatalf("tree a.txt content = %q, want %q", got, postCommitFormatted)
	}
	if got := contents[entries[postCommitUnrelated].oid]; got != "staged b\n" {
		t.Fatalf("tree b.txt content = %q, want %q", got, "staged b\n")
	}

	headAndParent := strings.Split(strings.TrimSpace(string(runGit(t, fixture.Repo, "show", "-s", "--format=%H%n%P", "HEAD"))), "\n")
	if len(headAndParent) != 2 || headAndParent[0] != fixture.Commit || headAndParent[1] != fixture.ParentHead {
		t.Fatalf("HEAD and parent = %q, want commit %q and parent %q", headAndParent, fixture.Commit, fixture.ParentHead)
	}
	if branch := strings.TrimSpace(string(runGit(t, fixture.Repo, "symbolic-ref", "--quiet", "--short", "HEAD"))); branch != fixture.Branch {
		t.Fatalf("branch = %q, want %q", branch, fixture.Branch)
	}
}

func TestCompanionRejectsSameTreeOnUnexpectedHistory(t *testing.T) {
	t.Parallel()
	f := newPostCommitFixture(t)
	foreign := strings.TrimSpace(string(runGit(t, f.Repo, "commit-tree", "-p", f.Commit, "-m", "different history", f.Tree)))
	runGit(t, f.Repo, "update-ref", "refs/heads/"+f.Branch, foreign, f.Commit)
	index := fileBytes(t, f.Destination)
	journal := fileBytes(t, f.JournalPath)
	err := PostCommit(t.Context(), f.Repo, f.Destination, postCommitAllow)
	requirePostCommitError(t, err, "parent")
	if !bytes.Equal(index, fileBytes(t, f.Destination)) || !bytes.Equal(journal, fileBytes(t, f.JournalPath)) {
		t.Fatal("unrelated HEAD caused an index or journal write")
	}
}

func postCommitAllow() error { return nil }

func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func requirePostCommitError(t *testing.T, err error, fragments ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("PostCommit succeeded, want ErrRecoveryRequired")
	}
	if !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("error = %v, want ErrRecoveryRequired", err)
	}
	for _, fragment := range fragments {
		if !strings.Contains(err.Error(), fragment) {
			t.Fatalf("error = %q, want it to contain %q", err, fragment)
		}
	}
}

func requirePostCommitJournalPresent(t *testing.T, fixture postCommitFixture) {
	t.Helper()
	if _, err := os.Lstat(fixture.JournalPath); err != nil {
		t.Fatalf("journal was removed after a refusal: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(fixture.Dir, "index.backup")); err != nil {
		t.Fatalf("transaction backup was removed after a refusal: %v", err)
	}
}

func requirePostCommitJournalRemoved(t *testing.T, fixture postCommitFixture) {
	t.Helper()
	if _, err := os.Lstat(fixture.JournalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal exists after completed reconciliation: %v", err)
	}
	if _, err := os.Lstat(fixture.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transaction directory exists after completed reconciliation: %v", err)
	}
}

// TestPostCommitExportResolution locks in that only the export Git supplies is
// ever used, resolved relative to the worktree root or taken as an absolute
// linked-worktree path. Missing, directory, and lock-shaped exports fail closed
// with guidance before any destination byte changes and without assuming a real
// or alternate index.
func TestPostCommitExportResolution(t *testing.T) {
	t.Parallel()
	t.Run("relative", func(t *testing.T) {
		fixture := newPostCommitFixture(t)
		want := fixture.Repo.IndexPath
		got, err := resolvePostCommitIndex(fixture.Repo, ".git/index")
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("resolved index = %q, want %q", got, want)
		}
		if err := PostCommit(context.Background(), fixture.Repo, ".git/index", postCommitAllow); err != nil {
			t.Fatal(err)
		}
		requirePostCommitJournalRemoved(t, fixture)
		if content := indexContent(t, fixture.Repo, postCommitPath); content != postCommitFormatted {
			t.Fatalf("destination a.txt = %q, want the formatted HEAD bytes", content)
		}
	})

	t.Run("absolute_linked_worktree", func(t *testing.T) {
		fixture := newLinkedPostCommitFixture(t)
		if !filepath.IsAbs(fixture.Destination) {
			t.Fatalf("destination = %q, want an absolute linked-worktree index", fixture.Destination)
		}
		got, err := resolvePostCommitIndex(fixture.Repo, fixture.Destination)
		if err != nil {
			t.Fatal(err)
		}
		if got != filepath.Clean(fixture.Destination) {
			t.Fatalf("resolved index = %q, want %q", got, fixture.Destination)
		}
		if err := PostCommit(context.Background(), fixture.Repo, fixture.Destination, postCommitAllow); err != nil {
			t.Fatal(err)
		}
		requirePostCommitJournalRemoved(t, fixture)
		if content := indexContent(t, fixture.Repo, postCommitPath); content != postCommitFormatted {
			t.Fatalf("linked destination a.txt = %q, want the formatted HEAD bytes", content)
		}
	})

	failures := []struct {
		name     string
		export   func(t *testing.T, fixture postCommitFixture) string
		fragment string
	}{
		{
			name: "missing",
			export: func(t *testing.T, fixture postCommitFixture) string {
				return filepath.Join(fixture.Root, "missing-index")
			},
			fragment: "unreadable",
		},
		{
			name: "unreadable_directory",
			export: func(t *testing.T, fixture postCommitFixture) string {
				path := filepath.Join(fixture.Root, "index-directory")
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
				return path
			},
			fragment: "not a regular file",
		},
		{
			name: "unreadable_lock_shaped",
			export: func(t *testing.T, fixture postCommitFixture) string {
				return filepath.Join(fixture.Root, ".git", "exported-index.lock")
			},
			fragment: "lock path",
		},
	}
	for _, tc := range failures {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newPostCommitFixture(t)
			beforeIndex := fileBytes(t, fixture.Destination)
			beforeJournal := fileBytes(t, fixture.JournalPath)
			export := tc.export(t, fixture)

			err := PostCommit(context.Background(), fixture.Repo, export, postCommitAllow)
			requirePostCommitError(t, err, tc.fragment)

			if got := fileBytes(t, fixture.Destination); !bytes.Equal(got, beforeIndex) {
				t.Fatal("destination index changed while resolving an unusable export")
			}
			if got := fileBytes(t, fixture.JournalPath); !bytes.Equal(got, beforeJournal) {
				t.Fatal("journal changed while resolving an unusable export")
			}
			requirePostCommitJournalPresent(t, fixture)
			if recorded := mustReadJournal(t, fixture.JournalPath).PostCommitIndex; recorded != "" {
				t.Fatalf("recorded PostCommitIndex = %q, want no assumed destination", recorded)
			}
		})
	}
}

func TestCompanionRequiresPostCommitIndexExport(t *testing.T) {
	t.Parallel()
	fixture := newPostCommitFixture(t)
	beforeIndex := fileBytes(t, fixture.Destination)
	beforeJournal := fileBytes(t, fixture.JournalPath)

	err := PostCommit(context.Background(), fixture.Repo, "", postCommitAllow)
	requirePostCommitError(t, err, "GIT_INDEX_FILE")

	if got := fileBytes(t, fixture.Destination); !bytes.Equal(got, beforeIndex) {
		t.Fatal("destination index changed without a post-commit export")
	}
	if got := fileBytes(t, fixture.JournalPath); !bytes.Equal(got, beforeJournal) {
		t.Fatal("journal changed without a post-commit export")
	}
	requirePostCommitJournalPresent(t, fixture)
	if recorded := mustReadJournal(t, fixture.JournalPath).PostCommitIndex; recorded != "" {
		t.Fatalf("recorded PostCommitIndex = %q, want no assumed destination", recorded)
	}
}

func TestCompanionRestagesKnownUnformattedPreTaskToVerifiedHead(t *testing.T) {
	t.Parallel()
	fixture := newPostCommitFixture(t)
	unrelatedBefore := indexOID(t, fixture.Repo, postCommitUnrelated)

	if err := PostCommit(context.Background(), fixture.Repo, ".git/index", postCommitAllow); err != nil {
		t.Fatal(err)
	}

	if head := strings.TrimSpace(string(runGit(t, fixture.Repo, "rev-parse", "--verify", "HEAD"))); head != fixture.Commit {
		t.Fatalf("HEAD = %q, want the verified path-limited commit %q", head, fixture.Commit)
	}
	if tree := strings.TrimSpace(string(runGit(t, fixture.Repo, "rev-parse", "--verify", "HEAD^{tree}"))); tree != fixture.Tree {
		t.Fatalf("HEAD tree = %q, want %q", tree, fixture.Tree)
	}
	if oid := indexOID(t, fixture.Repo, postCommitPath); oid != fixture.Formatted {
		t.Fatalf("destination a.txt OID = %q, want the verified HEAD blob %q", oid, fixture.Formatted)
	}
	if content := indexContent(t, fixture.Repo, postCommitPath); content != postCommitFormatted {
		t.Fatalf("destination a.txt = %q, want %q", content, postCommitFormatted)
	}
	if mode := indexMode(t, fixture.Repo, postCommitPath); mode != "100644" {
		t.Fatalf("destination a.txt mode = %q, want 100644", mode)
	}
	if oid := indexOID(t, fixture.Repo, postCommitUnrelated); oid != unrelatedBefore {
		t.Fatalf("unrelated b.txt OID = %q, want %q", oid, unrelatedBefore)
	}
	if content := indexContent(t, fixture.Repo, postCommitUnrelated); content != "staged b\n" {
		t.Fatalf("unrelated b.txt = %q, want its staged bytes", content)
	}
	requirePostCommitJournalRemoved(t, fixture)
	if _, err := os.Lstat(fixture.Destination + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("index lock remains after reconciliation: %v", err)
	}
}

func TestCompanionNoWriteWhenDestinationAlreadyFormatted(t *testing.T) {
	t.Parallel()
	fixture := newPostCommitFixture(t)
	runGit(t, fixture.Repo, "update-index", "--add", "--cacheinfo", "100644,"+fixture.Formatted+","+postCommitPath)
	beforeIndex := fileBytes(t, fixture.Destination)

	if err := PostCommit(context.Background(), fixture.Repo, ".git/index", postCommitAllow); err != nil {
		t.Fatal(err)
	}

	if got := fileBytes(t, fixture.Destination); !bytes.Equal(got, beforeIndex) {
		t.Fatal("destination index changed when it already equalled the verified HEAD entry")
	}
	if oid := indexOID(t, fixture.Repo, postCommitPath); oid != fixture.Formatted {
		t.Fatalf("destination a.txt OID = %q, want %q", oid, fixture.Formatted)
	}
	requirePostCommitJournalRemoved(t, fixture)
}

func TestCompanionRefusesUnexpectedDestinationEntry(t *testing.T) {
	t.Parallel()
	t.Run("oid", func(t *testing.T) {
		fixture := newPostCommitFixture(t)
		writeTestFile(t, fixture.Root, "unexpected.txt", "unexpected\n")
		unexpected := strings.TrimSpace(string(runGit(t, fixture.Repo, "hash-object", "-w", "--", "unexpected.txt")))
		runGit(t, fixture.Repo, "update-index", "--add", "--cacheinfo", "100644,"+unexpected+","+postCommitPath)
		beforeIndex := fileBytes(t, fixture.Destination)

		err := PostCommit(context.Background(), fixture.Repo, ".git/index", postCommitAllow)
		requirePostCommitError(t, err, "unexpected destination index entry")

		if got := fileBytes(t, fixture.Destination); !bytes.Equal(got, beforeIndex) {
			t.Fatal("destination index changed after refusing an unexpected object ID")
		}
		if oid := indexOID(t, fixture.Repo, postCommitPath); oid != unexpected {
			t.Fatalf("destination a.txt OID = %q, want the refused %q", oid, unexpected)
		}
		requirePostCommitJournalPresent(t, fixture)
	})

	t.Run("mode", func(t *testing.T) {
		requireFileMode(t)
		fixture := newPostCommitFixture(t)
		runGit(t, fixture.Repo, "update-index", "--add", "--cacheinfo", "100755,"+fixture.Unformatted+","+postCommitPath)
		beforeIndex := fileBytes(t, fixture.Destination)

		err := PostCommit(context.Background(), fixture.Repo, ".git/index", postCommitAllow)
		requirePostCommitError(t, err, "unexpected destination index entry")

		if got := fileBytes(t, fixture.Destination); !bytes.Equal(got, beforeIndex) {
			t.Fatal("destination index changed after refusing an unexpected mode")
		}
		if mode := indexMode(t, fixture.Repo, postCommitPath); mode != "100755" {
			t.Fatalf("destination a.txt mode = %q, want the refused 100755", mode)
		}
		requirePostCommitJournalPresent(t, fixture)
	})
}

func TestCompanionPreservesUnrelatedStagingAndNeverWritesIndexLock(t *testing.T) {
	t.Parallel()
	t.Run("unrelated_flags", func(t *testing.T) {
		fixture := newPostCommitFixture(t)
		runGit(t, fixture.Repo, "update-index", "--assume-unchanged", "--", postCommitUnrelated)
		runGit(t, fixture.Repo, "update-index", "--skip-worktree", "--", postCommitUnrelated)
		unrelatedBefore := runGit(t, fixture.Repo, "--literal-pathspecs", "ls-files", "-v", "-s", "-z", "--", postCommitUnrelated)

		if err := PostCommit(context.Background(), fixture.Repo, ".git/index", postCommitAllow); err != nil {
			t.Fatal(err)
		}

		unrelatedAfter := runGit(t, fixture.Repo, "--literal-pathspecs", "ls-files", "-v", "-s", "-z", "--", postCommitUnrelated)
		if !bytes.Equal(unrelatedAfter, unrelatedBefore) {
			t.Fatalf("unrelated staging/flags changed: %q -> %q", unrelatedBefore, unrelatedAfter)
		}
		if oid := indexOID(t, fixture.Repo, postCommitPath); oid != fixture.Formatted {
			t.Fatalf("destination a.txt OID = %q, want %q", oid, fixture.Formatted)
		}
		requirePostCommitJournalRemoved(t, fixture)
	})

	t.Run("active_index_lock", func(t *testing.T) {
		fixture := newPostCommitFixture(t)
		lockPath := fixture.Destination + ".lock"
		lockBytes := []byte("held by another Git process\n")
		if err := os.WriteFile(lockPath, lockBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		beforeIndex := fileBytes(t, fixture.Destination)

		err := PostCommit(context.Background(), fixture.Repo, ".git/index", postCommitAllow)
		requirePostCommitError(t, err)

		if got := fileBytes(t, fixture.Destination); !bytes.Equal(got, beforeIndex) {
			t.Fatal("destination index changed while a Git index lock was active")
		}
		if got := fileBytes(t, lockPath); !bytes.Equal(got, lockBytes) {
			t.Fatal("active Git index lock was modified or removed")
		}
		if oid := indexOID(t, fixture.Repo, postCommitPath); oid != fixture.Unformatted {
			t.Fatalf("destination a.txt OID = %q, want the still-unformatted %q", oid, fixture.Unformatted)
		}
		requirePostCommitJournalPresent(t, fixture)
	})
}

// TestAwaitingPostCommitJournalBlocksFreshTransaction proves a verified
// handoff cannot be replaced by starting another transaction; the journal and
// destination stay byte-identical until the companion or recovery reconciles it.
func TestAwaitingPostCommitJournalBlocksFreshTransaction(t *testing.T) {
	t.Parallel()
	fixture := newPostCommitFixture(t)
	beforeJournal := fileBytes(t, fixture.JournalPath)
	beforeIndex := fileBytes(t, fixture.Destination)

	_, err := Begin(context.Background(), fixture.Repo, "fresh-after-post-commit")
	requirePostCommitError(t, err, "active journal")

	if got := fileBytes(t, fixture.JournalPath); !bytes.Equal(got, beforeJournal) {
		t.Fatal("fresh transaction changed the awaiting-post-commit journal")
	}
	if got := fileBytes(t, fixture.Destination); !bytes.Equal(got, beforeIndex) {
		t.Fatal("fresh transaction changed the awaiting-post-commit destination index")
	}
}
