package recover

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
	"github.com/outelier/outflow/internal/runonstaged/txn"
	"github.com/outelier/outflow/internal/testgit"
)

const lockHolderTestEnv = "OUTFLOW_TEST_LOCK_HOLDER"

func TestLockHolderHelper(t *testing.T) {
	path := os.Getenv(lockHolderTestEnv + "_PATH")
	if path == "" {
		return
	}
	lease, err := lockx.Acquire(path, os.Getenv(lockHolderTestEnv+"_COMMAND"))
	if err != nil {
		t.Fatal(err)
	}
	if corrupt, ok := os.LookupEnv(lockHolderTestEnv + "_CORRUPT"); ok {
		handle, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			_ = lease.Close()
			t.Fatal(err)
		}
		info, err := handle.Stat()
		if err != nil {
			_ = handle.Close()
			_ = lease.Close()
			t.Fatal(err)
		}
		payload := []byte(corrupt)
		if int64(len(payload)) > info.Size() {
			payload = payload[:info.Size()]
		}
		if _, err := handle.WriteAt(payload, 0); err != nil {
			_ = handle.Close()
			_ = lease.Close()
			t.Fatal(err)
		}
		if err := handle.Close(); err != nil {
			_ = lease.Close()
			t.Fatal(err)
		}
	}
	if _, err := os.Stdout.WriteString("ready\n"); err != nil {
		_ = lease.Close()
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		_ = lease.Close()
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
}

type testLockHolder struct {
	t     *testing.T
	cmd   *exec.Cmd
	stdin io.WriteCloser
	pid   int
}

func holdTestLock(t *testing.T, path, command string, env ...string) *testLockHolder {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockHolderHelper$")
	cmd.Env = append(os.Environ(),
		lockHolderTestEnv+"_PATH="+path,
		lockHolderTestEnv+"_COMMAND="+command,
	)
	cmd.Env = append(cmd.Env, env...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("lock holder readiness = %q, %v", line, err)
	}
	holder := &testLockHolder{t: t, cmd: cmd, stdin: stdin, pid: cmd.Process.Pid}
	t.Cleanup(holder.release)
	return holder
}

func (h *testLockHolder) release() {
	if h.stdin != nil {
		if err := h.stdin.Close(); err != nil {
			h.t.Errorf("close lock holder stdin: %v", err)
		}
		h.stdin = nil
	}
	if h.cmd != nil {
		if err := h.cmd.Wait(); err != nil {
			h.t.Errorf("wait for lock holder: %v", err)
		}
		h.cmd = nil
	}
}

func TestRecoveryLockContentionJSON(t *testing.T) {
	root := t.TempDir()
	if err := testgit.Init(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	repo, err := gitx.Discover(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(root, "a.txt")
	if err := os.WriteFile(worktree, []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Run(t.Context(), "add", "--", "a.txt"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(worktree, []byte("unstaged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	transaction, err := txn.Begin(t.Context(), repo, "contended")
	if err != nil {
		t.Fatal(err)
	}
	if err := transaction.Close(); err != nil {
		t.Fatal(err)
	}
	indexPath := repo.IndexPath
	indexBefore, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	worktreeBefore, err := os.ReadFile(worktree)
	if err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(repo.GitDir, ".outflow", "run-on-staged", "journal.json")
	journalBefore, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(repo.GitDir, ".outflow", "run-on-staged", ".lock")
	holder := holdTestLock(t, lockPath, "outflow run-on-staged")

	t.Run("json omits a recovery result", func(t *testing.T) {
		var output bytes.Buffer
		err := JSON(t.Context(), repo, false, &output)
		if !errors.Is(err, lockx.ErrHeld) {
			t.Fatalf("JSON error = %v, want lockx.ErrHeld", err)
		}
		if output.Len() != 0 {
			t.Fatalf("JSON output = %q, want no recovery-state result", output.String())
		}
		for _, part := range []string{"pid=" + strconv.Itoa(holder.pid), `command="outflow run-on-staged"`, "started_at=", "hostname="} {
			if !strings.Contains(err.Error(), part) {
				t.Fatalf("error = %q, want holder detail %q", err, part)
			}
		}
		if strings.Contains(strings.ToLower(err.Error()), "recovery required") {
			t.Fatalf("error = %q, reported misleading recovery wording", err)
		}
	})
	t.Run("human omits a recovery result", func(t *testing.T) {
		var output bytes.Buffer
		err := Recover(t.Context(), repo, false, &output)
		if !errors.Is(err, lockx.ErrHeld) {
			t.Fatalf("Recover error = %v, want lockx.ErrHeld", err)
		}
		if output.Len() != 0 {
			t.Fatalf("human output = %q, want no recovery-state result", output.String())
		}
		if strings.Contains(strings.ToLower(err.Error()), "recovery required") {
			t.Fatalf("error = %q, reported misleading recovery wording", err)
		}
	})
	t.Run("index worktree and journal are preserved", func(t *testing.T) {
		if data, err := os.ReadFile(indexPath); err != nil || !bytes.Equal(data, indexBefore) {
			t.Fatalf("index changed under contention: %q %v", data, err)
		}
		if data, err := os.ReadFile(worktree); err != nil || !bytes.Equal(data, worktreeBefore) {
			t.Fatalf("worktree changed under contention: %q %v", data, err)
		}
		if data, err := os.ReadFile(journal); err != nil || !bytes.Equal(data, journalBefore) {
			t.Fatalf("journal changed under contention: %q %v", data, err)
		}
	})
	t.Run("malformed holder metadata still reports contention", func(t *testing.T) {
		root := t.TempDir()
		if err := testgit.Init(t.Context(), root); err != nil {
			t.Fatal(err)
		}
		repo, err := gitx.Discover(t.Context(), root)
		if err != nil {
			t.Fatal(err)
		}
		transaction, err := txn.Begin(t.Context(), repo, "malformed")
		if err != nil {
			t.Fatal(err)
		}
		if err := transaction.Close(); err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(repo.GitDir, ".outflow", "run-on-staged", ".lock")
		holdTestLock(t, lockPath, "outflow run-on-staged", lockHolderTestEnv+"_CORRUPT=not-json")
		var output bytes.Buffer
		err = JSON(t.Context(), repo, false, &output)
		if !errors.Is(err, lockx.ErrHeld) || output.Len() != 0 {
			t.Fatalf("JSON error = %v output = %q, want lock contention without metadata", err, output.String())
		}
		if !strings.Contains(err.Error(), "lock is held") || strings.Contains(err.Error(), "pid=") {
			t.Fatalf("error = %q, want fallback diagnostics only", err)
		}
		if strings.Contains(strings.ToLower(err.Error()), "recovery required") {
			t.Fatalf("error = %q, reported misleading recovery wording", err)
		}
	})
}

func TestRecoverExplainsVerifiedOutcome(t *testing.T) {
	for _, phase := range []string{txn.PhasePrepared, txn.PhaseCommitted, "unknown"} {
		t.Run(phase, func(t *testing.T) {
			root := t.TempDir()
			if err := testgit.Init(t.Context(), root); err != nil {
				t.Fatal(err)
			}
			repo, err := gitx.Discover(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			transaction, err := txn.Begin(t.Context(), repo, "report")
			if err != nil {
				t.Fatal(err)
			}
			if err := transaction.Close(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(repo.GitDir, ".outflow", "run-on-staged", "journal.json")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var journal txn.Journal
			if err := json.Unmarshal(data, &journal); err != nil {
				t.Fatal(err)
			}
			journal.Phase = phase
			data, err = json.Marshal(journal)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			err = Recover(t.Context(), repo, false, &output)
			want := map[string]string{txn.PhasePrepared: "Transaction restored.", txn.PhaseCommitted: "Transaction finalized.", "unknown": "Recovery required"}
			if (err != nil) != (phase == "unknown") || !strings.Contains(output.String(), want[phase]) {
				t.Fatalf("recover %q = %q, %v", phase, output.String(), err)
			}
		})
	}
}
