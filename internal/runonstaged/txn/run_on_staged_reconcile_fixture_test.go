package txn

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// TestReconcileFixtureMatchesBegin verifies the lower-level fixture used by
// reconcile unit tests reproduces the paths and private-object/reconcile
// behavior of a genuine Begin transaction without admission state.
func TestReconcileFixtureMatchesBegin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const id = "reconcile-fixture-equivalence"

	light, lightRoot := startReconcileTransaction(t, id)
	beginRoot, beginRepo := testRepo(t)
	begin, err := Begin(ctx, beginRepo, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = begin.Close() })

	if light.Lease != nil || light.phase != "" {
		t.Fatalf("light reconcile fixture kept admission state: lease=%v phase=%q", light.Lease, light.phase)
	}
	runOnStagedRoot := filepath.Dir(filepath.Dir(light.Dir))
	for _, path := range []string{
		filepath.Join(runOnStagedRoot, "journal.json"),
		filepath.Join(runOnStagedRoot, ".lock"),
		filepath.Join(light.Dir, "index.backup"),
	} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("light reconcile fixture created admission artifact %q: %v", path, err)
		}
	}

	if light.Root != light.Repo.Root {
		t.Fatalf("light root = %q, want repository root %q", light.Root, light.Repo.Root)
	}
	if begin.Root != begin.Repo.Root {
		t.Fatalf("begin root = %q, want repository root %q", begin.Root, begin.Repo.Root)
	}
	expectedPaths := []struct {
		name     string
		light    string
		begin    string
		relative string
	}{
		{"transaction dir", light.Dir, begin.Dir, filepath.Join(".outflow", "run-on-staged", "txn", id)},
		{"index path", light.IndexPath, begin.IndexPath, "index"},
		{"objects dir", light.objectsDir(), begin.objectsDir(), filepath.Join(".outflow", "run-on-staged", "txn", id, "reconcile", "objects")},
	}
	for _, check := range expectedPaths {
		lightRelative, err := filepath.Rel(light.Repo.GitDir, check.light)
		if err != nil {
			t.Fatal(err)
		}
		beginRelative, err := filepath.Rel(begin.Repo.GitDir, check.begin)
		if err != nil {
			t.Fatal(err)
		}
		if lightRelative != beginRelative || lightRelative != check.relative {
			t.Fatalf("%s: light=%q begin=%q, want %q", check.name, lightRelative, beginRelative, check.relative)
		}
	}
	if info, err := os.Stat(light.Dir); err != nil || !info.IsDir() {
		t.Fatalf("light transaction dir %q is not a directory: %v", light.Dir, err)
	}
	if info, err := os.Stat(begin.Dir); err != nil || !info.IsDir() {
		t.Fatalf("begin transaction dir %q is not a directory: %v", begin.Dir, err)
	}

	prepare := func(t *testing.T, root string, txn *Transaction) {
		t.Helper()
		writeTestFile(t, root, "a.txt", "staged\n")
		stage(t, *txn.Repo, "a.txt")
		writeTestFile(t, root, "a.txt", "staged\nunstaged\n")
	}
	prepare(t, lightRoot, light)
	prepare(t, beginRoot, begin)

	lightSnapshot, err := light.snapshotWorktree(ctx, []string{"a.txt"})
	if err != nil {
		t.Fatal(err)
	}
	beginSnapshot, err := begin.snapshotWorktree(ctx, []string{"a.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(lightSnapshot, beginSnapshot) {
		t.Fatalf("worktree snapshot: light=%#v begin=%#v", lightSnapshot, beginSnapshot)
	}

	lightOID, err := light.rawOID(ctx, "a.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	beginOID, err := begin.rawOID(ctx, "a.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	if lightOID == "" || lightOID != beginOID || lightOID != lightSnapshot.Worktree["a.txt"] {
		t.Fatalf("private raw OID: light=%q begin=%q snapshot=%q", lightOID, beginOID, lightSnapshot.Worktree["a.txt"])
	}
	for _, fixture := range []struct {
		name string
		txn  *Transaction
	}{{"light", light}, {"begin", begin}} {
		objectPath := filepath.Join(fixture.txn.objectsDir(), lightOID[:2], lightOID[2:])
		if info, err := os.Stat(objectPath); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("%s private object %q is not a regular file: %v", fixture.name, objectPath, err)
		}
		repoObjectPath := filepath.Join(fixture.txn.Repo.GitDir, "objects", lightOID[:2], lightOID[2:])
		if _, err := os.Lstat(repoObjectPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s wrote leaked object into repository database %q: %v", fixture.name, repoObjectPath, err)
		}
		var output bytes.Buffer
		if err := fixture.txn.privateGit(ctx, nil, &output, "cat-file", "blob", lightOID); err != nil {
			t.Fatal(err)
		}
		if got := output.String(); got != "staged\nunstaged\n" {
			t.Fatalf("%s private object bytes = %q", fixture.name, got)
		}
	}

	entries := map[string]IndexEntry{"a.txt": {Mode: "100644"}}
	lightPartials, err := light.preparePartials(ctx, []string{"a.txt"}, entries, map[string]string{"a.txt": lightOID})
	if err != nil {
		t.Fatal(err)
	}
	beginPartials, err := begin.preparePartials(ctx, []string{"a.txt"}, entries, map[string]string{"a.txt": beginOID})
	if err != nil {
		t.Fatal(err)
	}
	if len(lightPartials) != 1 || len(beginPartials) != 1 {
		t.Fatalf("partials: light=%#v begin=%#v", lightPartials, beginPartials)
	}
	normalizePartial := func(txn *Transaction, partial PartialRecord) PartialRecord {
		relative := func(path string) string {
			if path == "" {
				return ""
			}
			value, err := filepath.Rel(txn.Dir, path)
			if err != nil {
				t.Fatal(err)
			}
			return value
		}
		partial.BaseFile = relative(partial.BaseFile)
		partial.OriginalFile = relative(partial.OriginalFile)
		partial.TaskFile = relative(partial.TaskFile)
		partial.CandidateFile = relative(partial.CandidateFile)
		return partial
	}
	lightPartial := normalizePartial(light, lightPartials[0])
	beginPartial := normalizePartial(begin, beginPartials[0])
	if lightPartial != beginPartial {
		t.Fatalf("partial record: light=%#v begin=%#v", lightPartial, beginPartial)
	}
	if lightPartial.BaseOID == "" || lightPartial.BaseOID == lightPartial.OriginalOID {
		t.Fatalf("partial OIDs = base %q original %q, want distinct non-empty staged and worktree blobs", lightPartial.BaseOID, lightPartial.OriginalOID)
	}
	if lightPartial.OriginalOID != lightOID {
		t.Fatalf("partial original OID = %q, want %q", lightPartial.OriginalOID, lightOID)
	}
	if want := filepath.Join("reconcile", "base", "a.txt"); lightPartial.BaseFile != want {
		t.Fatalf("partial base file = %q, want %q", lightPartial.BaseFile, want)
	}
	if want := filepath.Join("reconcile", "original", "0000.raw"); lightPartial.OriginalFile != want {
		t.Fatalf("partial original file = %q, want %q", lightPartial.OriginalFile, want)
	}
	if base, err := os.ReadFile(lightPartials[0].BaseFile); err != nil || string(base) != "staged\n" {
		t.Fatalf("partial staged base = %q, %v", base, err)
	}
	for _, fixture := range []struct {
		name string
		txn  *Transaction
	}{{"light", light}, {"begin", begin}} {
		baseObjectPath := filepath.Join(fixture.txn.objectsDir(), lightPartial.BaseOID[:2], lightPartial.BaseOID[2:])
		if info, err := os.Stat(baseObjectPath); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("%s staged base object %q is not a regular file: %v", fixture.name, baseObjectPath, err)
		}
	}
}
