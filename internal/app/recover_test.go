package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/gitx"
	"github.com/outelier/outflow/internal/runonstaged/txn"
)

func TestRecoverCommandDoesNotLoadConfiguration(t *testing.T) {
	root := initRepository(t)
	writeConfig(t, root, "invalid: [\n")
	result := runCLI(t, root, "", "--json", "run-on-staged", "recover")
	if result.code != cli.ExitOK || result.out != "{\"schema_version\":1,\"state\":\"none\",\"journal\":\"\"}\n" || result.err != "" {
		t.Fatalf("recover = %+v", result)
	}
	if _, err := os.Stat(repositoryGitPath(t, root, ".outflow")); !os.IsNotExist(err) {
		t.Fatalf("recovery without a journal created state: %v", err)
	}
}

func TestRecoverCommandRejectsTaskArguments(t *testing.T) {
	for _, args := range [][]string{{"additional"}, {"--scope", "src"}, {"--serial"}} {
		command := append([]string{"run-on-staged", "recover"}, args...)
		result := runCLI(t, t.TempDir(), "", command...)
		if result.code != cli.ExitUsage || !strings.Contains(result.err, "run-on-staged recover does not accept arguments") {
			t.Errorf("%q = %+v", command, result)
		}
	}
}

func TestRecoverCommandRequiresRepository(t *testing.T) {
	if result := runCLI(t, t.TempDir(), "", "run-on-staged", "recover"); result.code != cli.ExitError {
		t.Fatalf("recover outside repository = %+v", result)
	}
}

func TestRecoverQuietSuppressesOnlyHumanOutput(t *testing.T) {
	root := initRepository(t)
	if result := runCLI(t, root, "", "--quiet", "run-on-staged", "recover"); result.code != cli.ExitOK || result.out != "" || result.err != "" {
		t.Fatalf("quiet recover = %+v", result)
	}
	if result := runCLI(t, root, "", "--quiet", "--json", "run-on-staged", "recover"); result.code != cli.ExitOK || !strings.Contains(result.out, `"state":"none"`) {
		t.Fatalf("quiet JSON recovery = %+v", result)
	}
}

func TestRecoverDryRunExplainsLeaseIsNotAcquired(t *testing.T) {
	root := initRepository(t)
	result := runCLI(t, root, "", "run-on-staged", "recover", "--dry-run")
	if result.code != cli.ExitOK || !strings.Contains(result.out, "No transaction") || !strings.Contains(result.out, "does not acquire the lease") {
		t.Fatalf("recover --dry-run = %+v", result)
	}
}

func beginRecoverFixture(t *testing.T, dir, id string, matched []string) {
	t.Helper()
	repo, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := txn.Begin(context.Background(), repo, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if len(matched) > 0 {
		if err := tx.Prepare(context.Background(), matched); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Close(); err != nil {
		t.Fatal(err)
	}
}

func mutateRecoverJournal(t *testing.T, path string, mutate func(*txn.Journal)) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var journal txn.Journal
	if err := json.Unmarshal(data, &journal); err != nil {
		t.Fatal(err)
	}
	mutate(&journal)
	data, err = json.MarshalIndent(journal, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func snapshotRecoverTree(t *testing.T, root string) []byte {
	t.Helper()
	if _, err := os.Lstat(root); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out.WriteString(relative)
		out.WriteByte(0)
		if entry.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out.Write(data)
		out.WriteByte(0)
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return out.Bytes()
}

func beginRestagedRecoverFixture(t *testing.T, dir, id string) {
	t.Helper()
	ctx := context.Background()
	writeRepoFile(t, dir, "a.txt", "staged\n")
	runGit(t, dir, "add", "--", "a.txt")
	repo, err := gitx.Discover(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := txn.Begin(ctx, repo, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if err := tx.Prepare(ctx, []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.IsolateUnstaged(ctx, []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.StartTasks(ctx); err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, dir, "a.txt", "formatted\n")
	if err := tx.ObserveTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Restage(ctx, []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverStateExitMatrix(t *testing.T) {
	states := []string{"none", "committed", "restored", "required"}
	for _, state := range states {
		for _, dryRun := range []bool{true, false} {
			name := state
			if dryRun {
				name += "_dry"
			}
			t.Run(name, func(t *testing.T) {
				dir := initRepository(t)
				journalPath := repositoryGitPath(t, dir, ".outflow/run-on-staged/journal.json")
				lockPath := filepath.Join(filepath.Dir(journalPath), ".lock")
				indexPath := repositoryGitPath(t, dir, "index")
				worktreePath := filepath.Join(dir, "a.txt")
				txnDir := filepath.Join(filepath.Dir(journalPath), "txn", "matrix-"+state)

				switch state {
				case "committed":
					beginRecoverFixture(t, dir, "matrix-committed", nil)
					mutateRecoverJournal(t, journalPath, func(j *txn.Journal) { j.Phase = txn.PhaseCommitted })
				case "restored":
					beginRestagedRecoverFixture(t, dir, "matrix-restored")
				case "required":
					writeRepoFile(t, dir, "a.txt", "base\n")
					runGit(t, dir, "add", "--", "a.txt")
					beginRecoverFixture(t, dir, "matrix-required", []string{"a.txt"})
					writeRepoFile(t, dir, "a.txt", "foreign\n")
				}
				if _, err := os.Lstat(lockPath); err == nil {
					if err := os.Remove(lockPath); err != nil {
						t.Fatal(err)
					}
				}
				journalBefore, journalPresent, _ := readFileIfExists(t, journalPath)
				indexBefore, indexPresent, _ := readFileIfExists(t, indexPath)
				worktreeBefore, worktreePresent, _ := readFileIfExists(t, worktreePath)
				backupPath := filepath.Join(txnDir, "index.backup")
				backupBefore, backupPresent, _ := readFileIfExists(t, backupPath)
				txnBefore := snapshotRecoverTree(t, txnDir)

				args := []string{"--json"}
				if dryRun {
					args = append(args, "--dry-run")
				}
				args = append(args, "run-on-staged", "recover")
				result := runCLI(t, dir, "", args...)
				if state == "required" {
					if result.code != cli.ExitRecovery || result.out != "" || result.err == "" {
						t.Fatalf("required recovery = code %d out %q err %q", result.code, result.out, result.err)
					}
				} else {
					if result.code != cli.ExitOK {
						t.Fatalf("recovery = code %d out %q err %q", result.code, result.out, result.err)
					}
					var document struct {
						SchemaVersion int    `json:"schema_version"`
						State         string `json:"state"`
						Journal       string `json:"journal"`
					}
					if err := json.Unmarshal([]byte(result.out), &document); err != nil {
						t.Fatalf("recovery JSON = %q: %v", result.out, err)
					}
					wantJournal := ""
					if state != "none" {
						wantJournal = journalPath
					}
					if document.SchemaVersion != 1 || document.State != state || document.Journal != wantJournal {
						t.Fatalf("recovery document = %+v, want state %q journal %q", document, state, wantJournal)
					}
				}
				if dryRun {
					if _, err := os.Lstat(lockPath); !os.IsNotExist(err) {
						t.Fatalf("dry recovery created the lease: %v", err)
					}
					assertUnchanged(t, journalPath, journalBefore, journalPresent)
					assertUnchanged(t, indexPath, indexBefore, indexPresent)
					assertUnchanged(t, worktreePath, worktreeBefore, worktreePresent)
					assertUnchanged(t, backupPath, backupBefore, backupPresent)
					if !bytes.Equal(snapshotRecoverTree(t, txnDir), txnBefore) {
						t.Fatal("dry recovery changed transaction evidence")
					}
					if state == "restored" {
						if got := readRepoFile(t, dir, "a.txt"); got != "formatted\n" {
							t.Fatalf("dry preview changed the matched worktree: %q", got)
						}
						if got := runGitOutput(t, dir, "show", ":a.txt"); got != "formatted\n" {
							t.Fatalf("dry preview changed the matched index: %q", got)
						}
					}
					return
				}
				switch state {
				case "none":
					if _, err := os.Lstat(journalPath); !os.IsNotExist(err) {
						t.Fatalf("empty recovery created a journal: %v", err)
					}
				case "committed":
					if _, err := os.Lstat(journalPath); !os.IsNotExist(err) {
						t.Fatalf("real recovery kept the journal: %v", err)
					}
					if _, err := os.Lstat(txnDir); !os.IsNotExist(err) {
						t.Fatalf("real recovery kept the transaction directory: %v", err)
					}
					assertUnchanged(t, indexPath, indexBefore, indexPresent)
					assertUnchanged(t, worktreePath, worktreeBefore, worktreePresent)
				case "restored":
					if _, err := os.Lstat(journalPath); !os.IsNotExist(err) {
						t.Fatalf("real recovery kept the journal: %v", err)
					}
					if _, err := os.Lstat(txnDir); !os.IsNotExist(err) {
						t.Fatalf("real recovery kept the transaction directory: %v", err)
					}
					if got := readRepoFile(t, dir, "a.txt"); got != "staged\n" {
						t.Fatalf("real recovery did not restore the matched worktree: %q", got)
					}
					if got := runGitOutput(t, dir, "show", ":a.txt"); got != "staged\n" {
						t.Fatalf("real recovery did not restore the matched index: %q", got)
					}
				case "required":
					assertUnchanged(t, journalPath, journalBefore, journalPresent)
					assertUnchanged(t, indexPath, indexBefore, indexPresent)
					assertUnchanged(t, worktreePath, worktreeBefore, worktreePresent)
					assertUnchanged(t, backupPath, backupBefore, backupPresent)
					if !bytes.Equal(snapshotRecoverTree(t, txnDir), txnBefore) {
						t.Fatal("required recovery changed retained transaction evidence")
					}
				}
			})
		}
	}
}

func TestRecoverRealRechecksPreviewEvidence(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "base\n")
	runGit(t, dir, "add", "--", "a.txt")
	beginRecoverFixture(t, dir, "recheck", []string{"a.txt"})
	journalPath := repositoryGitPath(t, dir, ".outflow/run-on-staged/journal.json")
	journalBefore, journalPresent, _ := readFileIfExists(t, journalPath)

	dry := runCLI(t, dir, "", "--json", "--dry-run", "run-on-staged", "recover")
	if dry.code != cli.ExitOK || !strings.Contains(dry.out, `"state":"restored"`) {
		t.Fatalf("dry recovery = code %d out %q err %q", dry.code, dry.out, dry.err)
	}
	writeRepoFile(t, dir, "a.txt", "changed after preview\n")
	real := runCLI(t, dir, "", "--json", "run-on-staged", "recover")
	if real.code != cli.ExitRecovery || real.out != "" || real.err == "" {
		t.Fatalf("real recovery after evidence change = code %d out %q err %q", real.code, real.out, real.err)
	}
	assertUnchanged(t, journalPath, journalBefore, journalPresent)
	if got := readRepoFile(t, dir, "a.txt"); got != "changed after preview\n" {
		t.Fatalf("real recovery applied the preview instead of rechecking: %q", got)
	}
}

func TestRecoverRequiredJSONAtBinaryBoundary(t *testing.T) {
	binary := buildSelfBinary(t)
	for _, dryRun := range []bool{true, false} {
		name := "real"
		if dryRun {
			name = "dry"
		}
		t.Run(name, func(t *testing.T) {
			dir := initRepository(t)
			writeRepoFile(t, dir, "a.txt", "base\n")
			runGit(t, dir, "add", "--", "a.txt")
			id := "binary-required-" + name
			beginRecoverFixture(t, dir, id, []string{"a.txt"})
			writeRepoFile(t, dir, "a.txt", "foreign\n")
			journalPath := repositoryGitPath(t, dir, ".outflow/run-on-staged/journal.json")
			indexPath := repositoryGitPath(t, dir, "index")
			worktreePath := filepath.Join(dir, "a.txt")
			txnDir := filepath.Join(filepath.Dir(journalPath), "txn", id)
			backupPath := filepath.Join(txnDir, "index.backup")
			journalBefore, journalPresent, _ := readFileIfExists(t, journalPath)
			backupBefore, backupPresent, _ := readFileIfExists(t, backupPath)
			txnBefore := snapshotRecoverTree(t, txnDir)
			indexBefore, indexPresent, _ := readFileIfExists(t, indexPath)
			worktreeBefore, worktreePresent, _ := readFileIfExists(t, worktreePath)
			args := []string{"--json"}
			if dryRun {
				args = append(args, "--dry-run")
			}
			args = append(args, "run-on-staged", "recover")
			code, stdout, stderr := runOutflowBinary(t, binary, dir, args...)
			if code != cli.ExitRecovery {
				t.Fatalf("binary required recovery = exit %d stdout %q stderr %q", code, stdout, stderr)
			}
			if stderr == "" {
				t.Fatal("binary required recovery emitted no diagnostic")
			}
			var document struct {
				SchemaVersion int    `json:"schema_version"`
				State         string `json:"state"`
				Journal       string `json:"journal"`
				Error         any    `json:"error"`
			}
			if err := json.Unmarshal([]byte(stdout), &document); err != nil {
				t.Fatalf("binary required recovery JSON = %q: %v", stdout, err)
			}
			if document.SchemaVersion != 1 || document.State != "required" || document.Journal != journalPath || document.Error != nil {
				t.Fatalf("binary required recovery document = %+v, want required state with retained journal", document)
			}
			assertUnchanged(t, journalPath, journalBefore, journalPresent)
			assertUnchanged(t, backupPath, backupBefore, backupPresent)
			assertUnchanged(t, indexPath, indexBefore, indexPresent)
			assertUnchanged(t, worktreePath, worktreeBefore, worktreePresent)
			if !bytes.Equal(snapshotRecoverTree(t, txnDir), txnBefore) {
				t.Fatal("binary required recovery changed retained transaction evidence")
			}
		})
	}
}

func TestStandaloneRecoverIsNotACommand(t *testing.T) {
	result := runCLI(t, initRepository(t), "", "recover")
	if result.code != cli.ExitUsage || result.out != "" {
		t.Fatalf("standalone recover = %+v", result)
	}
}
