package txn

// Recovery preview regression coverage: a dry run must never initialize or
// recreate transaction-private storage, even when damaged evidence forces a
// refusal. Every fixture is a disposable repository under t.TempDir driven by
// real Git; no live repository, index lock, or activation state is touched.

import (
	"bytes"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

// recoveryPreviewTree records every directory, file, and mode below root plus
// file bytes so a preview can be compared with the exact durable state before it.
func recoveryPreviewTree(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case entry.IsDir():
			tree[relative] = "dir:" + info.Mode().Perm().String()
		case info.Mode().IsRegular():
			tree[relative] = "file:" + info.Mode().Perm().String() + ":" + string(fileBytes(t, path))
		default:
			tree[relative] = "other:" + info.Mode().String()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// requireRecoveryPreviewUnchanged proves a dry run preserved every entry in the
// transaction directory, the journal bytes, the index, and the matched worktree.
func requireRecoveryPreviewUnchanged(t *testing.T, tx *Transaction, indexPath string, tree map[string]string, index, journal []byte, worktree map[string]string) {
	t.Helper()
	if _, err := os.Lstat(tx.objectsDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry recovery created the private object directory: %v", err)
	}
	if after := recoveryPreviewTree(t, tx.Dir); !maps.Equal(tree, after) {
		t.Fatalf("dry recovery changed transaction storage: before %v, after %v", tree, after)
	}
	if got := fileBytes(t, tx.journalPath); !bytes.Equal(got, journal) {
		t.Fatal("dry recovery changed the journal")
	}
	if got := fileBytes(t, indexPath); !bytes.Equal(got, index) {
		t.Fatal("dry recovery changed the effective index")
	}
	for path, content := range worktree {
		if got := readTestFile(t, tx.Root, path); got != content {
			t.Fatalf("dry recovery changed matched worktree %q to %q", path, got)
		}
	}
}

func TestRecoverDryRunDoesNotCreateMissingPrivateObjectDirectory(t *testing.T) {
	// The alternate-index fixture calls t.Setenv, which cannot run in parallel
	// tests or tests with parallel ancestors, so this test stays sequential.
	for _, alternate := range []bool{false, true} {
		role := IndexReal
		if alternate {
			role = IndexAlternateStandalone
		}
		t.Run(role, func(t *testing.T) {
			root, repo, tx, indexPath, _ := interruptedRestageIndexFixture(t, alternate, "preview-missing-objects-"+role)
			if err := os.RemoveAll(tx.objectsDir()); err != nil {
				t.Fatal(err)
			}
			worktree := map[string]string{"a.txt": readTestFile(t, root, "a.txt")}
			tree := recoveryPreviewTree(t, tx.Dir)
			index := fileBytes(t, indexPath)
			journal := fileBytes(t, tx.journalPath)

			got, err := Recover(t.Context(), repo, true)
			requireRecovery(t, err, `original snapshot for "a.txt" is unavailable`)
			if got.State != "required" {
				t.Fatalf("dry recovery without private objects = %+v, %v; want recovery required", got, err)
			}
			requireRecoveryPreviewUnchanged(t, tx, indexPath, tree, index, journal, worktree)
		})
	}
}

func TestRecoverAbortedCommitDryRunDoesNotCreateMissingPrivateObjectDirectory(t *testing.T) {
	// The fixture calls t.Setenv, which cannot run in parallel tests or tests
	// with parallel ancestors, so this test stays sequential.
	repo, tx, _ := verifiedAbortFixture(t)
	if err := os.RemoveAll(tx.objectsDir()); err != nil {
		t.Fatal(err)
	}
	worktree := map[string]string{
		"a.txt": readTestFile(t, tx.Root, "a.txt"),
		"b.txt": readTestFile(t, tx.Root, "b.txt"),
	}
	tree := recoveryPreviewTree(t, tx.Dir)
	index := fileBytes(t, repo.IndexPath)
	journal := fileBytes(t, tx.journalPath)

	got, err := Recover(t.Context(), repo, true)
	requireRecovery(t, err, `original snapshot for "a.txt" is unavailable`)
	if got.State != "required" {
		t.Fatalf("aborted-commit dry recovery without private objects = %+v, %v; want recovery required", got, err)
	}
	requireRecoveryPreviewUnchanged(t, tx, repo.IndexPath, tree, index, journal, worktree)
}

func TestRecoverPreparedDryRunDoesNotCreateMissingPrivateObjectDirectory(t *testing.T) {
	parallelLeaseTest(t)
	root, repo, tx := prepareRecoveryGuardFixture(t)
	if err := os.RemoveAll(tx.objectsDir()); err != nil {
		t.Fatal(err)
	}
	worktree := map[string]string{"a.txt": readTestFile(t, root, "a.txt")}
	tree := recoveryPreviewTree(t, tx.Dir)
	index := fileBytes(t, repo.IndexPath)
	journal := fileBytes(t, tx.journalPath)

	got, err := Recover(t.Context(), repo, true)
	if err != nil || got.State != "restored" {
		t.Fatalf("prepared dry recovery without private objects = %+v, %v; want restored", got, err)
	}
	requireRecoveryPreviewUnchanged(t, tx, repo.IndexPath, tree, index, journal, worktree)
}
