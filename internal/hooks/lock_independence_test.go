package hooks

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/outelier/core/lockx"
	"github.com/outelier/outflow/internal/runonstaged/txn"
)

// TestAdvisoryLockIndependence guards the spec's separate lock hierarchy: the
// shared hook-registry lease at <git-common-dir>/.outflow/.lock and the
// per-worktree Run on Staged lease at <git-path .outflow/run-on-staged>/.lock
// protect different stores and must not exclude each other.
func TestAdvisoryLockIndependence(t *testing.T) {
	t.Run("registry lock held allows run on staged", func(t *testing.T) {
		repo, linked := linkedWorktreeFixture(t)
		ctx := t.Context()
		stageRunOnStagedChange(t, linked.Root, "linked staged\n")

		registryDir := filepath.Join(repo.GitDir, ".outflow")
		registryLockPath := filepath.Join(registryDir, ".lock")
		lease, err := acquireRegistryLease(registryDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lease.Close() })
		if info, err := os.Lstat(registryLockPath); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("registry lock %s = %v, %v; want regular file", registryLockPath, info, err)
		}
		if _, err := (Store{Repo: &linked}).Status(ctx); !errors.Is(err, lockx.ErrHeld) {
			t.Fatalf("Status while registry lock held = %v, want lockx.ErrHeld", err)
		}

		tx, err := txn.Begin(ctx, linked, "registry-lock-held")
		if err != nil {
			t.Fatalf("Begin while registry lock held = %v", err)
		}
		t.Cleanup(func() { _ = tx.Close() })
		runRoot := filepath.Join(linked.GitDir, ".outflow", "run-on-staged")
		if _, err := os.Lstat(filepath.Join(runRoot, "journal.json")); err != nil {
			t.Fatalf("run on staged journal: %v", err)
		}
		if info, err := os.Lstat(filepath.Join(runRoot, ".lock")); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("run on staged lock = %v, %v; want regular file", info, err)
		}
		if _, err := os.Lstat(filepath.Join(repo.GitDir, ".outflow", "run-on-staged")); !os.IsNotExist(err) {
			t.Fatalf("common worktree run on staged metadata = %v, want absent", err)
		}
	})

	t.Run("run on staged lock held allows registry operations", func(t *testing.T) {
		repo, linked := linkedWorktreeFixture(t)
		ctx := t.Context()
		runDir := filepath.Join(linked.GitDir, ".outflow", "run-on-staged")
		if err := os.MkdirAll(runDir, 0o755); err != nil {
			t.Fatal(err)
		}
		runLockPath := filepath.Join(runDir, ".lock")
		lease, err := lockx.Acquire(runLockPath, "outflow run-on-staged")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lease.Close() })
		if tx, err := txn.Begin(ctx, linked, "run-lock-held"); !errors.Is(err, lockx.ErrHeld) {
			if tx != nil {
				_ = tx.Close()
			}
			t.Fatalf("Begin while run on staged lock held = %v, want lockx.ErrHeld", err)
		}

		statuses, err := (Store{Repo: &linked}).Install(ctx, []string{"pre-commit"}, testBinary(t), false)
		if err != nil {
			t.Fatalf("Install while run on staged lock held = %v", err)
		}
		if len(statuses) != 1 || statuses[0].Name != "pre-commit" || !statuses[0].Owned {
			t.Fatalf("install statuses = %#v, want owned pre-commit", statuses)
		}
		commonDir := filepath.Join(repo.GitDir, ".outflow")
		if _, err := os.Stat(filepath.Join(commonDir, "hooks.json")); err != nil {
			t.Fatalf("common hook registry: %v", err)
		}
		if info, err := os.Lstat(filepath.Join(commonDir, ".lock")); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("common registry lock = %v, %v; want regular file", info, err)
		}
		if _, err := os.Lstat(filepath.Join(repo.GitDir, "hooks", "pre-commit")); err != nil {
			t.Fatalf("installed common hook wrapper: %v", err)
		}
	})
}

func stageRunOnStagedChange(t *testing.T, root, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "tracked"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runGit(root, "add", "tracked"); err != nil {
		t.Fatalf("stage tracked change: %v", err)
	}
}
