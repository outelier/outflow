package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
	"github.com/outelier/outflow/internal/config"
	"github.com/outelier/outflow/internal/runonstaged"
	"github.com/outelier/outflow/internal/runonstaged/txn"
)

const runOnStagedConfig = `version: 1
run-on-staged:
  concurrency: 4
  tasks:
    - name: format
      include:
        - "**/*.go"
      cwd: src
      env:
        SECRET_TOKEN: s3cr3t
      commands:
        - [tool, --write, "{files}"]
    - name: docs
      include:
        - "**/*.md"
      commands:
        - [tool]
`

func TestRunOnStagedDryRunExactJSONAndNoEnv(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "src/a.go", "package a\n")
	writeRepoFile(t, dir, "notes.txt", "notes\n")
	runGit(t, dir, "add", "--", "src/a.go", "notes.txt")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), runOnStagedConfig)
	before := snapshotRepository(t, dir)

	result := runCLI(t, dir, configPath, "--json", "--dry-run", "run-on-staged")
	if result.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	cwd, err := json.Marshal(filepath.ToSlash(filepath.Join(repositoryRoot(t, dir), "src")))
	if err != nil {
		t.Fatal(err)
	}
	want := "{\"schema_version\":1,\"files\":[\"notes.txt\",\"src/a.go\"],\"tasks\":[{\"name\":\"format\",\"cwd\":" + string(cwd) + ",\"commands\":[[\"tool\",\"--write\",\"a.go\"]]}],\"skipped\":[{\"name\":\"docs\",\"reason\":\"no-files\"}]}\n"
	if result.out != want {
		t.Fatalf("stdout = %q, want %q", result.out, want)
	}
	if strings.Contains(result.out, "s3cr3t") || strings.Contains(result.err, "s3cr3t") {
		t.Fatal("secret environment value was emitted")
	}
	if after := snapshotRepository(t, dir); !bytes.Equal(before, after) {
		t.Fatal("dry-run changed repository state")
	}
	if _, err := os.Stat(repositoryGitPath(t, dir, ".outflow")); !os.IsNotExist(err) {
		t.Fatalf("dry-run created transaction state: %v", err)
	}
	decoder := json.NewDecoder(strings.NewReader(result.out))
	var document any
	if err := decoder.Decode(&document); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if err := decoder.Decode(&document); err != io.EOF {
		t.Fatalf("stdout contains more than one JSON value: %v", err)
	}
	verbose := runCLI(t, dir, configPath, "--json", "--verbose", "--dry-run", "run-on-staged")
	if verbose.code != cli.ExitOK || verbose.out != want || !strings.Contains(verbose.err, "task format:") {
		t.Fatalf("verbose JSON = %d %q %q", verbose.code, verbose.out, verbose.err)
	}
}

func TestRunOnStagedJSONUsesEmptyArrays(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\n")
	result := runCLI(t, dir, configPath, "--json", "--dry-run", "run-on-staged")
	if result.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	if result.out != "{\"schema_version\":1,\"files\":[],\"tasks\":[],\"skipped\":[]}\n" {
		t.Fatalf("stdout = %q", result.out)
	}
}

func TestRunOnStagedResolvesCwdFromGitRootWithNestedCwd(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "web/a.ts", "export {}\n")
	runGit(t, dir, "add", "--", "web/a.ts")
	writeConfigAt(t, filepath.Join(dir, "sub", "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: web\n      include: [\"**/*.ts\"]\n      cwd: web\n      commands: [[tool]]\n")
	result := runCLI(t, filepath.Join(dir, "sub"), "", "--json", "--dry-run", "run-on-staged")
	if result.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	cwd, err := json.Marshal(filepath.ToSlash(filepath.Join(repositoryRoot(t, dir), "web")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.out, "\"cwd\":"+string(cwd)) {
		t.Fatalf("stdout = %q, want cwd %s", result.out, cwd)
	}
}

func TestRunOnStagedArgumentValidation(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\n")
	for _, args := range [][]string{
		{"--dry-run", "run-on-staged", "--scope"},
		{"--dry-run", "run-on-staged", "--scope", ""},
		{"--dry-run", "run-on-staged", "--scope=src"},
		{"--dry-run", "run-on-staged", "--bogus"},
	} {
		result := runCLI(t, dir, configPath, args...)
		if result.code != cli.ExitUsage {
			t.Fatalf("args %q exit = %d, want %d (%s)", args, result.code, cli.ExitUsage, result.err)
		}
	}
	result := runCLI(t, dir, configPath, "--dry-run", "run-on-staged", "--serial", "--serial")
	if result.code != cli.ExitOK {
		t.Fatalf("repeated --serial exit = %d, stderr=%q", result.code, result.err)
	}
}

func TestRunOnStagedExitCodesForInvalidConfigDiscoveryAndPlan(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "src/a.go", "package a\n")
	runGit(t, dir, "add", "--", "src/a.go")
	invalid := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: bad\n      include: [\"**/*\"]\n      commands: [[tool, \"x{files}\"]]\n")
	if result := runCLI(t, dir, invalid, "--dry-run", "run-on-staged"); result.code != cli.ExitUsage {
		t.Fatalf("invalid config exit = %d, want %d (%s)", result.code, cli.ExitUsage, result.err)
	}
	valid := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\n")
	for _, args := range [][]string{
		{"--dry-run", "run-on-staged", "--scope", "["},
		{"--dry-run", "run-on-staged", "--scope", "/absolute"},
	} {
		if result := runCLI(t, dir, valid, args...); result.code != cli.ExitUsage {
			t.Fatalf("args %q exit = %d, want %d (%s)", args, result.code, cli.ExitUsage, result.err)
		}
	}
	empty := initRepository(t)
	invalidInclude := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: bad\n      include: [\"[\"]\n      commands: [[tool]]\n")
	if result := runCLI(t, empty, invalidInclude, "--dry-run", "run-on-staged"); result.code != cli.ExitUsage {
		t.Fatalf("empty-index invalid include exit = %d, want %d (%s)", result.code, cli.ExitUsage, result.err)
	}
	outside := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: out\n      include: [\"**/*.go\"]\n      cwd: src\n      commands: [[tool, \"{files}\"]]\n")
	writeRepoFile(t, dir, "top.go", "package top\n")
	runGit(t, dir, "add", "--", "top.go")
	if result := runCLI(t, dir, outside, "--dry-run", "run-on-staged"); result.code != cli.ExitUsage {
		t.Fatalf("outside cwd exit = %d, want %d (%s)", result.code, cli.ExitUsage, result.err)
	}
	plain := t.TempDir()
	plainConfig := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\n")
	if result := runCLI(t, plain, plainConfig, "--dry-run", "run-on-staged"); result.code != cli.ExitError {
		t.Fatalf("discovery exit = %d, want %d (%s)", result.code, cli.ExitError, result.err)
	}
	corrupt := initRepository(t)
	if err := os.WriteFile(filepath.Join(corrupt, ".git", "index"), []byte("corrupt index"), 0o644); err != nil {
		t.Fatal(err)
	}
	if result := runCLI(t, corrupt, plainConfig, "--dry-run", "run-on-staged"); result.code != cli.ExitError {
		t.Fatalf("run-on-staged discovery exit = %d, want %d (%s)", result.code, cli.ExitError, result.err)
	}
}

// isInvalidFilenameRepresentabilityError recognizes only the filesystem
// refusal to encode raw invalid UTF-8 filename bytes. Windows skips earlier with
// its own explicit UTF-16 representability rationale; every other write error is an
// unrelated setup failure and must fail the test.
func isInvalidFilenameRepresentabilityError(goos string, err error) bool {
	return goos != "windows" && errors.Is(err, syscall.EILSEQ)
}

func TestInvalidFilenameRepresentabilityClassification(t *testing.T) {
	representability := &os.PathError{Op: "open", Path: "bad", Err: syscall.EILSEQ}
	cases := []struct {
		name string
		goos string
		err  error
		want bool
	}{
		{name: "darwin EILSEQ", goos: "darwin", err: representability, want: true},
		{name: "linux wrapped EILSEQ", goos: "linux", err: fmt.Errorf("open staged path: %w", representability), want: true},
		{name: "windows EILSEQ is handled by explicit platform skip", goos: "windows", err: representability, want: false},
		{name: "permission denied", goos: "darwin", err: &os.PathError{Op: "open", Path: "bad", Err: syscall.EACCES}, want: false},
		{name: "wrapped permission denied", goos: "linux", err: fmt.Errorf("setup: %w", &os.PathError{Op: "open", Path: "bad", Err: syscall.EACCES}), want: false},
		{name: "io failure", goos: "darwin", err: &os.PathError{Op: "write", Path: "bad", Err: syscall.EIO}, want: false},
		{name: "permission sentinel", goos: "darwin", err: os.ErrPermission, want: false},
		{name: "unrelated error", goos: "linux", err: errors.New("unrelated setup failure"), want: false},
		{name: "nil error", goos: "darwin", err: nil, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isInvalidFilenameRepresentabilityError(tc.goos, tc.err); got != tc.want {
				t.Fatalf("isInvalidFilenameRepresentabilityError(%q, %v) = %t, want %t", tc.goos, tc.err, got, tc.want)
			}
		})
	}
}

func TestRunOnStagedRejectsInvalidUTF8StagedPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows UTF-16 filenames cannot represent raw invalid UTF-8 staged filename bytes")
	}
	for _, dryRun := range []bool{true, false} {
		name := "real"
		if dryRun {
			name = "dry"
		}
		t.Run(name, func(t *testing.T) {
			dir := initRepository(t)
			invalid := string([]byte{'b', 'a', 'd', 0xff, '.', 't', 'x', 't'})
			invalidPath := filepath.Join(dir, invalid)
			if err := os.MkdirAll(filepath.Dir(invalidPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(invalidPath, []byte("invalid base\n"), 0o644); err != nil {
				if isInvalidFilenameRepresentabilityError(runtime.GOOS, err) {
					t.Skipf("filesystem cannot represent raw invalid UTF-8 staged filename bytes: %v", err)
				}
				t.Fatalf("create raw invalid UTF-8 staged filename: %v", err)
			}
			writeRepoFile(t, dir, "valid.txt", "valid base\n")
			runGit(t, dir, "add", "--", invalid, "valid.txt")
			configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"**/*\"]\n      commands: [[git, status]]\n")
			indexPath := repositoryGitPath(t, dir, "index")
			validPath := filepath.Join(dir, "valid.txt")
			indexBefore, indexPresent, _ := readFileIfExists(t, indexPath)
			invalidBefore, invalidPresent, _ := readFileIfExists(t, invalidPath)
			validBefore, validPresent, _ := readFileIfExists(t, validPath)
			runRoot := repositoryGitPath(t, dir, ".outflow/run-on-staged")
			args := []string{"--json"}
			if dryRun {
				args = append(args, "--dry-run")
			}
			args = append(args, "run-on-staged")

			result := runCLI(t, dir, configPath, args...)
			if result.code != cli.ExitUsage {
				t.Fatalf("exit = %d, want %d (stdout=%q stderr=%q)", result.code, cli.ExitUsage, result.out, result.err)
			}
			if strings.Contains(result.out+result.err, "\ufffd") {
				t.Fatalf("diagnostic or output lossily replaced the invalid staged path: stdout=%q stderr=%q", result.out, result.err)
			}
			assertUnchanged(t, indexPath, indexBefore, indexPresent)
			assertUnchanged(t, invalidPath, invalidBefore, invalidPresent)
			assertUnchanged(t, validPath, validBefore, validPresent)
			for _, evidence := range []string{
				filepath.Join(runRoot, ".lock"),
				filepath.Join(runRoot, "journal.json"),
				filepath.Join(runRoot, "txn"),
			} {
				if _, err := os.Lstat(evidence); !os.IsNotExist(err) {
					t.Fatalf("invalid UTF-8 discovery created transaction evidence %q: %v", evidence, err)
				}
			}
		})
	}
}

func TestRunOnStagedEmptyPlanRunsWithoutState(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\n")
	result := runCLI(t, dir, configPath, "run-on-staged")
	if result.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	if result.out != "files: 0\n" {
		t.Fatalf("stdout = %q", result.out)
	}
	if _, err := os.Stat(repositoryGitPath(t, dir, ".outflow")); !os.IsNotExist(err) {
		t.Fatalf("empty real run created transaction state: %v", err)
	}
}

func TestRunOnStagedRealRunTextQuietAndVerbose(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "a\n")
	runGit(t, dir, "add", "--", "a.txt")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"a.txt\"]\n      commands: [[git, --version]]\n")

	text := runCLI(t, dir, configPath, "run-on-staged")
	if text.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", text.code, text.err)
	}
	if !strings.Contains(text.out, "[probe] git version") || !strings.Contains(text.out, "files: 1\n") || !strings.Contains(text.out, "task probe: passed\n") {
		t.Fatalf("stdout = %q", text.out)
	}

	quiet := runCLI(t, dir, configPath, "--quiet", "run-on-staged")
	if quiet.code != cli.ExitOK {
		t.Fatalf("quiet exit = %d, stderr=%q", quiet.code, quiet.err)
	}
	if strings.Contains(quiet.out, "files:") || strings.Contains(quiet.out, "task probe:") {
		t.Fatalf("quiet stdout = %q", quiet.out)
	}

	verbose := runCLI(t, dir, configPath, "--verbose", "run-on-staged")
	if verbose.code != cli.ExitOK {
		t.Fatalf("verbose exit = %d, stderr=%q", verbose.code, verbose.err)
	}
	if !strings.Contains(verbose.err, "task probe: passed (") || !strings.Contains(verbose.out, "files: 1\n") {
		t.Fatalf("verbose stdout = %q stderr = %q", verbose.out, verbose.err)
	}
}

func TestRunOnStagedRealRunJSONSuccess(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "a\n")
	runGit(t, dir, "add", "--", "a.txt")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"a.txt\"]\n      commands: [[git, --version]]\n")
	result := runCLI(t, dir, configPath, "--json", "run-on-staged")
	if result.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	var document struct {
		SchemaVersion int      `json:"schema_version"`
		Files         []string `json:"files"`
		Tasks         []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			DurationMS *int64 `json:"duration_ms"`
		} `json:"tasks"`
		Restaged   []string `json:"restaged"`
		RolledBack bool     `json:"rolled_back"`
	}
	decoder := json.NewDecoder(strings.NewReader(result.out))
	if err := decoder.Decode(&document); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		t.Fatalf("stdout contains more than one JSON value: %v", err)
	}
	if document.SchemaVersion != 1 || len(document.Files) != 1 || document.Files[0] != "a.txt" {
		t.Fatalf("document = %#v", document)
	}
	if len(document.Tasks) != 1 || document.Tasks[0].Name != "probe" || document.Tasks[0].Status != "passed" || document.Tasks[0].DurationMS == nil {
		t.Fatalf("tasks = %#v", document.Tasks)
	}

	if document.Restaged == nil || len(document.Restaged) != 0 || document.RolledBack {
		t.Fatalf("document = %#v", document)
	}
	if strings.Contains(result.out, "git version") || !strings.Contains(result.err, "[probe] git version") {
		t.Fatalf("stdout = %q stderr = %q", result.out, result.err)
	}

	verbose := runCLI(t, dir, configPath, "--json", "--verbose", "run-on-staged")
	if verbose.code != cli.ExitOK {
		t.Fatalf("verbose exit = %d, stderr=%q", verbose.code, verbose.err)
	}
	if !strings.Contains(verbose.err, "task probe: passed (") {
		t.Fatalf("verbose stderr = %q", verbose.err)
	}
	verboseDecoder := json.NewDecoder(strings.NewReader(verbose.out))
	if err := verboseDecoder.Decode(&document); err != nil {
		t.Fatalf("verbose stdout is not JSON: %v", err)
	}
	if err := verboseDecoder.Decode(&extra); err != io.EOF {
		t.Fatalf("verbose stdout contains more than one JSON value: %v", err)
	}
	if document.SchemaVersion != 1 || len(document.Tasks) != 1 || document.Tasks[0].Name != "probe" {
		t.Fatalf("verbose document = %#v", document)
	}
}

func TestRunOnStagedRealRunTaskFailureIsExitOne(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "a\n")
	runGit(t, dir, "add", "--", "a.txt")
	before, err := os.ReadFile(filepath.Join(dir, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"a.txt\"]\n      commands: [[git, rev-parse, --verify, refs/heads/missing]]\n")
	result := runCLI(t, dir, configPath, "--json", "run-on-staged")
	if result.code != cli.ExitError {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	if !strings.Contains(result.err, `task "probe" failed`) {
		t.Fatalf("stderr = %q", result.err)
	}
	var document struct {
		SchemaVersion int      `json:"schema_version"`
		Files         []string `json:"files"`
		Tasks         []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"tasks"`
		Restaged   []string `json:"restaged"`
		RolledBack bool     `json:"rolled_back"`
	}
	if err := json.Unmarshal([]byte(result.out), &document); err != nil {
		t.Fatalf("task failure summary = %q: %v", result.out, err)
	}
	if document.SchemaVersion != 1 || len(document.Files) != 1 || document.Files[0] != "a.txt" ||
		len(document.Tasks) != 1 || document.Tasks[0].Name != "probe" || document.Tasks[0].Status != "failed" ||
		document.Restaged == nil || len(document.Restaged) != 0 || !document.RolledBack {
		t.Fatalf("task failure summary = %#v", document)
	}
	after, err := os.ReadFile(filepath.Join(dir, ".git", "index"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("rollback changed the index: %v", err)
	}
	if _, err := os.Stat(repositoryGitPath(t, dir, ".outflow/run-on-staged/journal.json")); !os.IsNotExist(err) {
		t.Fatalf("rollback left a journal: %v", err)
	}
}

func TestRunOnStagedRollbackProofFailureExitThree(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "base\n")
	runGit(t, dir, "add", "--", "a.txt")
	indexBefore, err := os.ReadFile(repositoryGitPath(t, dir, "index"))
	if err != nil {
		t.Fatal(err)
	}
	journal := repositoryGitPath(t, dir, ".outflow/run-on-staged/journal.json")
	configPath := rollbackOutcomeConfig(t)

	result := runOnStagedWithBarrier(t, dir, configPath, []string{"hash-object", "--no-filters", "--", "a.txt"}, 6, func() error {
		phase, err := onStagedJournalPhase(journal)
		if err != nil {
			return err
		}
		if phase != txn.PhaseRunning {
			return fmt.Errorf("journal phase at rollback proof barrier = %q, want %q", phase, txn.PhaseRunning)
		}
		if got := readRepoFile(t, dir, "a.txt"); got != "formatted\n" {
			return fmt.Errorf("worktree at rollback proof barrier = %q, want task output", got)
		}
		return os.WriteFile(filepath.Join(dir, "a.txt"), []byte("drifted\n"), 0o644)
	})
	if result.code != cli.ExitRecovery {
		t.Fatalf("exit = %d, want %d (stdout=%q stderr=%q)", result.code, cli.ExitRecovery, result.out, result.err)
	}
	if result.out != recoveryRequiredEnvelope {
		t.Fatalf("stdout = %q, want %q", result.out, recoveryRequiredEnvelope)
	}
	if strings.Contains(result.out, "rolled_back") {
		t.Fatalf("stdout = %q, reported a rollback summary", result.out)
	}
	if !strings.Contains(result.err, "transaction recovery required") || !strings.Contains(result.err, "content changed") {
		t.Fatalf("stderr = %q, want proof-failure diagnostic", result.err)
	}
	indexAfter, err := os.ReadFile(repositoryGitPath(t, dir, "index"))
	if err != nil || !bytes.Equal(indexBefore, indexAfter) {
		t.Fatalf("proof failure changed the effective index: %v", err)
	}
	if got := readRepoFile(t, dir, "a.txt"); got != "drifted\n" {
		t.Fatalf("worktree = %q, want unrolled proof-failure state", got)
	}
	if phase, err := onStagedJournalPhase(journal); err != nil || phase != txn.PhaseRunning {
		t.Fatalf("journal phase = %q, %v; want %q", phase, err, txn.PhaseRunning)
	}
	backups, err := filepath.Glob(filepath.Join(repositoryGitPath(t, dir, ".outflow/run-on-staged/txn"), "*", "index.backup"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("retained index backups = %q, %v; want one", backups, err)
	}
}

func TestRunOnStagedRestoringPersistFailureExitOne(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "base\n")
	runGit(t, dir, "add", "--", "a.txt")
	indexBefore, err := os.ReadFile(repositoryGitPath(t, dir, "index"))
	if err != nil {
		t.Fatal(err)
	}
	journal := repositoryGitPath(t, dir, ".outflow/run-on-staged/journal.json")
	configPath := rollbackOutcomeConfig(t)

	result := runOnStagedWithBarrier(t, dir, configPath, []string{"hash-object", "--no-filters", "--", "a.txt"}, 6, func() error {
		phase, err := onStagedJournalPhase(journal)
		if err != nil {
			return err
		}
		if phase != txn.PhaseRunning {
			return fmt.Errorf("journal phase at persist barrier = %q, want %q", phase, txn.PhaseRunning)
		}
		if got := readRepoFile(t, dir, "a.txt"); got != "formatted\n" {
			return fmt.Errorf("worktree at persist barrier = %q, want task output", got)
		}
		if runtime.GOOS == "windows" {
			if err := os.Chmod(journal, 0o444); err != nil {
				return err
			}
			t.Cleanup(func() { _ = os.Chmod(journal, 0o600) })
			return nil
		}
		journalDir := filepath.Dir(journal)
		if err := os.Chmod(journalDir, 0o555); err != nil {
			return err
		}
		t.Cleanup(func() { _ = os.Chmod(journalDir, 0o755) })
		return nil
	})
	if result.code != cli.ExitError {
		t.Fatalf("exit = %d, want %d (stdout=%q stderr=%q)", result.code, cli.ExitError, result.out, result.err)
	}
	if result.out != operationalEnvelope {
		t.Fatalf("stdout = %q, want %q", result.out, operationalEnvelope)
	}
	if result.err == "" || strings.Contains(result.err, "transaction recovery required") {
		t.Fatalf("stderr = %q, want an operational persistence diagnostic", result.err)
	}
	indexAfter, err := os.ReadFile(repositoryGitPath(t, dir, "index"))
	if err != nil || !bytes.Equal(indexBefore, indexAfter) {
		t.Fatalf("persist failure changed the effective index: %v", err)
	}
	if got := readRepoFile(t, dir, "a.txt"); got != "formatted\n" {
		t.Fatalf("worktree = %q, want no restoration writes", got)
	}
	if phase, err := onStagedJournalPhase(journal); err != nil || phase != txn.PhaseRunning {
		t.Fatalf("journal phase = %q, %v; want %q", phase, err, txn.PhaseRunning)
	}
	backups, err := filepath.Glob(filepath.Join(repositoryGitPath(t, dir, ".outflow/run-on-staged/txn"), "*", "index.backup"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("retained index backups = %q, %v; want one", backups, err)
	}
}

func TestRunOnStagedRollbackCleanupFailureExitOne(t *testing.T) {
	t.Run("cleanup", func(t *testing.T) {
		dir := initRepository(t)
		writeRepoFile(t, dir, "a.txt", "base\n")
		runGit(t, dir, "add", "--", "a.txt")
		indexBefore, err := os.ReadFile(repositoryGitPath(t, dir, "index"))
		if err != nil {
			t.Fatal(err)
		}
		journal := repositoryGitPath(t, dir, ".outflow/run-on-staged/journal.json")
		configPath := rollbackOutcomeConfig(t)

		result := runOnStagedWithBarrier(t, dir, configPath, []string{"hash-object", "--no-filters", "--", "a.txt"}, 7, func() error {
			phase, err := onStagedJournalPhase(journal)
			if err != nil {
				return err
			}
			if phase != txn.PhaseRestoring {
				return fmt.Errorf("journal phase at cleanup barrier = %q, want %q", phase, txn.PhaseRestoring)
			}
			if got := readRepoFile(t, dir, "a.txt"); got != "base\n" {
				return fmt.Errorf("worktree at cleanup barrier = %q, want restored bytes", got)
			}
			if err := os.Remove(journal); err != nil {
				return err
			}
			if err := os.Mkdir(journal, 0o700); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(journal, "keep"), []byte("keep\n"), 0o600)
		})
		if result.code != cli.ExitError {
			t.Fatalf("exit = %d, want %d (stdout=%q stderr=%q)", result.code, cli.ExitError, result.out, result.err)
		}
		assertRollbackOutcomeSummary(t, result.out)
		if result.err == "" || strings.Contains(result.err, "transaction recovery required") {
			t.Fatalf("stderr = %q, want an operational cleanup diagnostic", result.err)
		}
		indexAfter, err := os.ReadFile(repositoryGitPath(t, dir, "index"))
		if err != nil || !bytes.Equal(indexBefore, indexAfter) {
			t.Fatalf("cleanup failure changed the effective index: %v", err)
		}
		if got := readRepoFile(t, dir, "a.txt"); got != "base\n" {
			t.Fatalf("worktree = %q, want proven restoration bytes despite rolled_back false", got)
		}
		backups, err := filepath.Glob(filepath.Join(repositoryGitPath(t, dir, ".outflow/run-on-staged/txn"), "*", "index.backup"))
		if err != nil || len(backups) != 0 {
			t.Fatalf("transaction directory evidence = %q, %v; want cleanup to have removed it", backups, err)
		}
		info, err := os.Lstat(journal)
		if err != nil || !info.IsDir() {
			t.Fatalf("journal obstruction = %v, %v; want the injected directory", info, err)
		}
	})

	t.Run("lease close metadata clear", func(t *testing.T) {
		dir := initRepository(t)
		writeRepoFile(t, dir, "a.txt", "base\n")
		runGit(t, dir, "add", "--", "a.txt")
		indexBefore, err := os.ReadFile(repositoryGitPath(t, dir, "index"))
		if err != nil {
			t.Fatal(err)
		}
		journal := repositoryGitPath(t, dir, ".outflow/run-on-staged/journal.json")
		lockPath := repositoryGitPath(t, dir, ".outflow/run-on-staged/.lock")
		configPath := rollbackOutcomeConfig(t)

		original := txn.TransactionLeaseAcquire
		t.Cleanup(func() { txn.TransactionLeaseAcquire = original })
		acquired, closed := false, false
		txn.TransactionLeaseAcquire = func(path, command string) (io.Closer, error) {
			if path != lockPath || command != "outflow run-on-staged" {
				t.Errorf("TransactionLeaseAcquire(%q, %q), want (%q, %q)", path, command, lockPath, "outflow run-on-staged")
			}
			lease, err := lockx.Acquire(path, command)
			if err != nil {
				return nil, err
			}
			acquired = true
			return &closeErrorLease{
				Closer: lease,
				closed: &closed,
				err:    errors.New("injected Core Close metadata-clear failure"),
			}, nil
		}

		result := runCLI(t, dir, configPath, "--json", "run-on-staged")
		if result.code != cli.ExitError {
			t.Fatalf("exit = %d, want %d (stdout=%q stderr=%q)", result.code, cli.ExitError, result.out, result.err)
		}
		assertRollbackOutcomeSummary(t, result.out)
		if !strings.Contains(result.err, "injected Core Close metadata-clear failure") {
			t.Fatalf("stderr = %q, want the injected Close diagnostic", result.err)
		}
		if !acquired || !closed {
			t.Fatalf("lease seam acquired=%t closed=%t, want both true", acquired, closed)
		}
		indexAfter, err := os.ReadFile(repositoryGitPath(t, dir, "index"))
		if err != nil || !bytes.Equal(indexBefore, indexAfter) {
			t.Fatalf("lease close failure changed the effective index: %v", err)
		}
		if got := readRepoFile(t, dir, "a.txt"); got != "base\n" {
			t.Fatalf("worktree = %q, want proven restoration bytes despite rolled_back false", got)
		}
		if _, err := os.Lstat(journal); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("lease close failure left a journal: %v", err)
		}
		backups, err := filepath.Glob(filepath.Join(repositoryGitPath(t, dir, ".outflow/run-on-staged/txn"), "*", "index.backup"))
		if err != nil || len(backups) != 0 {
			t.Fatalf("transaction directory evidence = %q, %v; want cleanup to have removed it", backups, err)
		}
		info, err := os.Lstat(lockPath)
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("lock file = %v, %v; want the cleared regular file", info, err)
		}
		metadata, err := os.ReadFile(lockPath)
		if err != nil || len(metadata) != 0 {
			t.Fatalf("lock metadata = %q, %v; want cleared after lease release", metadata, err)
		}
	})
}

func TestRunOnStagedUnsafeLockExitThree(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "a\n")
	runGit(t, dir, "add", "--", "a.txt")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"a.txt\"]\n      commands: [[git, --version]]\n")
	lockPath := repositoryGitPath(t, dir, ".outflow/run-on-staged/.lock")
	runRoot := filepath.Dir(lockPath)
	if err := os.MkdirAll(runRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	safePath := filepath.Join(runRoot, "safe-metadata.txt")
	if err := os.WriteFile(safePath, []byte("safe metadata\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(lockPath, "foreign.txt")
	targetBefore := []byte("foreign lock target\n")
	if err := os.WriteFile(target, targetBefore, 0o600); err != nil {
		t.Fatal(err)
	}
	indexPath := repositoryGitPath(t, dir, "index")
	indexBefore, indexPresent, _ := readFileIfExists(t, indexPath)
	safeBefore, safePresent, _ := readFileIfExists(t, safePath)

	result := runCLI(t, dir, configPath, "--json", "run-on-staged")
	if result.code != cli.ExitRecovery {
		t.Fatalf("exit = %d, want %d (stdout=%q stderr=%q)", result.code, cli.ExitRecovery, result.out, result.err)
	}
	if result.out != recoveryRequiredEnvelope {
		t.Fatalf("stdout = %q, want %q", result.out, recoveryRequiredEnvelope)
	}
	if !strings.Contains(result.err, "transaction recovery required") {
		t.Fatalf("stderr = %q, want recovery refusal diagnostic", result.err)
	}
	info, err := os.Lstat(lockPath)
	if err != nil || !info.IsDir() {
		t.Fatalf("unsafe lock target = %v, %v; want directory retained", info, err)
	}
	if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, targetBefore) {
		t.Fatalf("unsafe lock target contents = %q, %v; want unchanged", got, err)
	}
	assertUnchanged(t, indexPath, indexBefore, indexPresent)
	assertUnchanged(t, safePath, safeBefore, safePresent)
	requireNoPath := func(path string) {
		t.Helper()
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s exists, want absent: %v", path, err)
		}
	}
	requireNoPath(filepath.Join(runRoot, "journal.json"))
	txnRoot := filepath.Join(runRoot, "txn")
	if entries, err := os.ReadDir(txnRoot); err == nil {
		if len(entries) != 0 {
			t.Fatalf("transaction directory entries = %v, want none", entries)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read transaction directory: %v", err)
	}
}

func TestRunOnStagedHeldTransactionLockIsExitFour(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "base\n")
	runGit(t, dir, "add", "--", "a.txt")
	writeRepoFile(t, dir, "a.txt", "unstaged\n")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"a.txt\"]\n      commands: [[git, --version]]\n")
	lockPath := repositoryGitPath(t, dir, ".outflow/run-on-staged/.lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	holder := holdTestLock(t, lockPath, "outflow run-on-staged")
	lockBefore, lockPresent, _ := readFileIfExists(t, lockPath)
	indexPath := repositoryGitPath(t, dir, "index")
	indexBefore, indexPresent, _ := readFileIfExists(t, indexPath)
	worktree := filepath.Join(dir, "a.txt")
	worktreeBefore, worktreePresent, _ := readFileIfExists(t, worktree)

	result := runCLI(t, dir, configPath, "--json", "run-on-staged")
	assertLockContentionResult(t, result.code, result.out, result.err, holder.pid, "outflow run-on-staged", lockHeldEnvelope)
	if strings.Contains(strings.ToLower(result.err), "recovery required") {
		t.Fatalf("stderr = %q, reported misleading recovery wording", result.err)
	}
	assertUnchanged(t, lockPath, lockBefore, lockPresent)
	assertUnchanged(t, indexPath, indexBefore, indexPresent)
	assertUnchanged(t, worktree, worktreeBefore, worktreePresent)
	journal := repositoryGitPath(t, dir, ".outflow/run-on-staged/journal.json")
	if _, err := os.Lstat(journal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("held lock wrote a journal: %v", err)
	}
	txnRoot := repositoryGitPath(t, dir, ".outflow/run-on-staged/txn")
	if entries, err := os.ReadDir(txnRoot); err == nil {
		if len(entries) != 0 {
			t.Fatalf("transaction directory entries = %v, want none", entries)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read transaction directory: %v", err)
	}
}

func TestRunOnStagedRealRunRecoveryIsExitThree(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "a\n")
	runGit(t, dir, "add", "--", "a.txt")
	journal := repositoryGitPath(t, dir, ".outflow/run-on-staged/journal.json")
	writeConfigAt(t, journal, "{\"schema_version\":1}\n")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"a.txt\"]\n      commands: [[git, --version]]\n")
	result := runCLI(t, dir, configPath, "--json", "run-on-staged")
	if result.code != cli.ExitRecovery {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	if result.out != recoveryRequiredEnvelope {
		t.Fatalf("preflight stdout = %q, want %q", result.out, recoveryRequiredEnvelope)
	}
	if !strings.Contains(result.err, "active journal") {
		t.Fatalf("stderr = %q", result.err)
	}
	if data, err := os.ReadFile(journal); err != nil || string(data) != "{\"schema_version\":1}\n" {
		t.Fatalf("journal changed: %q %v", data, err)
	}
}

func TestRunOnStagedUnsupportedMatchedObjectObservationExitsThree(t *testing.T) {
	checkEvidence := func(t *testing.T, dir string, indexBefore []byte) {
		t.Helper()
		indexAfter, err := os.ReadFile(repositoryGitPath(t, dir, "index"))
		if err != nil || !bytes.Equal(indexBefore, indexAfter) {
			t.Fatalf("observation failure changed the effective index: %v", err)
		}
		journal := repositoryGitPath(t, dir, ".outflow/run-on-staged/journal.json")
		if _, err := os.Stat(journal); err != nil {
			t.Fatalf("journal was not retained: %v", err)
		}
		backups, err := filepath.Glob(repositoryGitPath(t, dir, ".outflow/run-on-staged/txn/*/index.backup"))
		if err != nil || len(backups) != 1 {
			t.Fatalf("index backup was not retained: %v, %v", backups, err)
		}
	}

	t.Run("directory", func(t *testing.T) {
		dir := initRepository(t)
		writeRepoFile(t, dir, "a.txt", "base\n")
		runGit(t, dir, "add", "--", "a.txt")
		indexBefore, err := os.ReadFile(repositoryGitPath(t, dir, "index"))
		if err != nil {
			t.Fatal(err)
		}
		configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: replace\n      include: [\"a.txt\"]\n      commands: ["+pathLimitedHelperCommand(t, "replace-dir", "{files}")+"]\n")
		result := runCLI(t, dir, configPath, "run-on-staged")
		if result.code != cli.ExitRecovery {
			t.Fatalf("exit = %d, want %d (stderr=%q)", result.code, cli.ExitRecovery, result.err)
		}
		info, err := os.Lstat(filepath.Join(dir, "a.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() {
			t.Fatalf("matched path mode = %v, want directory retained", info.Mode())
		}
		if data, err := os.ReadFile(filepath.Join(dir, "a.txt", "child.txt")); err != nil || string(data) != "child\n" {
			t.Fatalf("child content = %q, %v; want untouched directory contents", data, err)
		}
		checkEvidence(t, dir, indexBefore)
	})

	t.Run("symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks require privileges on Windows")
		}
		dir := initRepository(t)
		writeRepoFile(t, dir, "a.txt", "base\n")
		runGit(t, dir, "add", "--", "a.txt")
		writeRepoFile(t, dir, "victim.txt", "victim\n")
		indexBefore, err := os.ReadFile(repositoryGitPath(t, dir, "index"))
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, "victim.txt")
		configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: replace\n      include: [\"a.txt\"]\n      commands: ["+pathLimitedHelperCommand(t, "replace-symlink", target, "{files}")+"]\n")
		result := runCLI(t, dir, configPath, "run-on-staged")
		if result.code != cli.ExitRecovery {
			t.Fatalf("exit = %d, want %d (stderr=%q)", result.code, cli.ExitRecovery, result.err)
		}
		info, err := os.Lstat(filepath.Join(dir, "a.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("matched path mode = %v, want symlink retained", info.Mode())
		}
		if got, err := os.Readlink(filepath.Join(dir, "a.txt")); err != nil || got != target {
			t.Fatalf("symlink target = %q, %v; want %q", got, err, target)
		}
		if got := readRepoFile(t, dir, "victim.txt"); got != "victim\n" {
			t.Fatalf("symlink target was modified to %q", got)
		}
		checkEvidence(t, dir, indexBefore)
	})
}

func TestRunOnStagedRealRunInvalidPlanIsExitTwo(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "a\n")
	runGit(t, dir, "add", "--", "a.txt")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: bad\n      include: [\"[\"]\n      commands: [[tool]]\n")
	if result := runCLI(t, dir, configPath, "run-on-staged"); result.code != cli.ExitUsage {
		t.Fatalf("exit = %d, want %d (%s)", result.code, cli.ExitUsage, result.err)
	}
}

func TestRecoveryLockContentionJSON(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "base\n")
	runGit(t, dir, "add", "--", "a.txt")
	writeRepoFile(t, dir, "a.txt", "unstaged\n")
	repo, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := txn.Begin(context.Background(), repo, "contended")
	if err != nil {
		t.Fatal(err)
	}
	if err := transaction.Close(); err != nil {
		t.Fatal(err)
	}
	indexPath := repositoryGitPath(t, dir, "index")
	indexBefore, indexPresent, _ := readFileIfExists(t, indexPath)
	worktree := filepath.Join(dir, "a.txt")
	worktreeBefore, worktreePresent, _ := readFileIfExists(t, worktree)
	journal := repositoryGitPath(t, dir, ".outflow/run-on-staged/journal.json")
	journalBefore, journalPresent, _ := readFileIfExists(t, journal)
	lockPath := repositoryGitPath(t, dir, ".outflow/run-on-staged/.lock")
	holder := holdTestLock(t, lockPath, "outflow run-on-staged")
	binary := buildSelfBinary(t)
	code, stdout, stderr := runOutflowBinary(t, binary, dir, "--json", "run-on-staged", "recover")
	assertLockContentionResult(t, code, stdout, stderr, holder.pid, "outflow run-on-staged", lockHeldEnvelope)
	if strings.Contains(strings.ToLower(stdout), "recovery required") {
		t.Fatalf("JSON recovery stdout = %q, reported misleading recovery wording", stdout)
	}
	code, stdout, stderr = runOutflowBinary(t, binary, dir, "run-on-staged", "recover")
	if code != cli.ExitLock || stdout != "" {
		t.Fatalf("human recovery exit = %d stdout = %q stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "lock is held") || !strings.Contains(stderr, "pid=") {
		t.Fatalf("human recovery stderr = %q, want holder diagnostics", stderr)
	}
	if strings.Contains(strings.ToLower(stderr), "recovery required") || strings.Contains(stderr, "Transaction ") {
		t.Fatalf("human recovery stderr = %q, reported misleading recovery wording", stderr)
	}
	assertUnchanged(t, indexPath, indexBefore, indexPresent)
	assertUnchanged(t, worktree, worktreeBefore, worktreePresent)
	assertUnchanged(t, journal, journalBefore, journalPresent)
}

func TestRunOnStagedRealRunUsesEffectiveAlternateIndex(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "default.txt", "default\n")
	runGit(t, dir, "add", "--", "default.txt")
	defaultIndex := filepath.Join(dir, ".git", "index")
	before, err := os.ReadFile(defaultIndex)
	if err != nil {
		t.Fatal(err)
	}
	alternate := filepath.Join(t.TempDir(), "alternate-index")
	t.Setenv("GIT_INDEX_FILE", alternate)
	runGit(t, dir, "read-tree", "--empty")
	writeRepoFile(t, dir, "alt.txt", "alt\n")
	runGit(t, dir, "add", "--", "alt.txt")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"**/*.txt\"]\n      commands: [[git, --version]]\n")
	result := runCLI(t, dir, configPath, "--json", "run-on-staged")
	if result.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", result.code, result.err)
	}
	if !strings.Contains(result.out, `"files":["alt.txt"]`) {
		t.Fatalf("stdout = %q", result.out)
	}
	after, err := os.ReadFile(defaultIndex)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("default index changed: %v", err)
	}
}

func TestRunOnStagedRelativeAlternateIndexMatchesDryRunFromNestedCwd(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "default.txt", "default\n")
	runGit(t, dir, "add", "--", "default.txt")
	defaultIndex := filepath.Join(dir, ".git", "index")
	before, err := os.ReadFile(defaultIndex)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_INDEX_FILE", "alt-index")
	runGit(t, dir, "read-tree", "--empty")
	writeRepoFile(t, dir, "alt.txt", "alt\n")
	runGit(t, dir, "add", "--", "alt.txt")
	alternate := filepath.Join(dir, "alt-index")
	alternateBefore, err := os.ReadFile(alternate)
	if err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(dir, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"**/*.txt\"]\n      commands: [[git, --version]]\n")
	dry := runCLI(t, nested, configPath, "--json", "--dry-run", "run-on-staged")
	if dry.code != cli.ExitOK {
		t.Fatalf("dry exit = %d, stderr=%q", dry.code, dry.err)
	}
	if alternateAfter, err := os.ReadFile(alternate); err != nil || !bytes.Equal(alternateBefore, alternateAfter) {
		t.Fatalf("dry-run changed the effective index: %v", err)
	}
	if _, err := os.Stat(repositoryGitPath(t, dir, ".outflow")); !os.IsNotExist(err) {
		t.Fatalf("dry-run created transaction state: %v", err)
	}
	real := runCLI(t, nested, configPath, "--json", "run-on-staged")
	if real.code != cli.ExitOK {
		t.Fatalf("real exit = %d, stderr=%q", real.code, real.err)
	}
	if !strings.Contains(dry.out, `"files":["alt.txt"]`) {
		t.Fatalf("dry plan = %q", dry.out)
	}
	if !strings.Contains(real.out, `"files":["alt.txt"]`) {
		t.Fatalf("real summary = %q", real.out)
	}
	after, err := os.ReadFile(defaultIndex)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("default index changed: %v", err)
	}
	if _, err := os.Stat(repositoryGitPath(t, dir, ".outflow/run-on-staged/journal.json")); !os.IsNotExist(err) {
		t.Fatalf("transaction state remains: %v", err)
	}
}

func TestRunOnStagedMissingCwd(t *testing.T) {
	missingCwdFixture := func(t *testing.T) (string, string, string, string, string) {
		t.Helper()
		dir := initRepository(t)
		writeRepoFile(t, dir, "a.txt", "base\n")
		runGit(t, dir, "add", "--", "a.txt")
		workdir := filepath.Join(dir, "workdir")
		if err := os.MkdirAll(workdir, 0o755); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(t.TempDir(), "task-started")
		configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), fmt.Sprintf(`version: 1
run-on-staged:
  tasks:
    - name: probe
      include: ["a.txt"]
      cwd: workdir
      commands: [%s]
`, pathLimitedHelperCommand(t, "marker", marker)))
		return dir, configPath, workdir, marker, repositoryGitPath(t, dir, "MERGE_MODE")
	}
	backups := func(t *testing.T, runRoot string) []string {
		t.Helper()
		matches, err := filepath.Glob(filepath.Join(runRoot, "txn", "*", "index.backup"))
		if err != nil {
			t.Fatal(err)
		}
		return matches
	}
	assertMarkerAbsent := func(t *testing.T, marker string) {
		t.Helper()
		if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("task started with missing cwd: %v", err)
		}
	}

	t.Run("initial plan exits two before transaction state or commands", func(t *testing.T) {
		dir, configPath, workdir, marker, _ := missingCwdFixture(t)
		if err := os.RemoveAll(workdir); err != nil {
			t.Fatal(err)
		}
		runRoot := repositoryGitPath(t, dir, ".outflow/run-on-staged")
		journal := filepath.Join(runRoot, "journal.json")
		before := snapshotRepository(t, dir)
		for _, args := range [][]string{{"--dry-run", "run-on-staged"}, {"run-on-staged"}} {
			result := runCLI(t, dir, configPath, args...)
			if result.code != cli.ExitUsage {
				t.Fatalf("args %q exit = %d, want %d (%s)", args, result.code, cli.ExitUsage, result.err)
			}
			assertMarkerAbsent(t, marker)
			if _, err := os.Lstat(journal); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("args %q created a journal: %v", args, err)
			}
			if found := backups(t, runRoot); len(found) != 0 {
				t.Fatalf("args %q created backups: %q", args, found)
			}
		}
		if after := snapshotRepository(t, dir); !bytes.Equal(before, after) {
			t.Fatal("initial missing-cwd plan changed repository state")
		}
	})

	t.Run("cwd removed before under-lock replan", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			unsafe bool
			want   int
		}{
			{name: "verified cleanup", want: cli.ExitUsage},
			{name: "unproven cleanup", unsafe: true, want: cli.ExitRecovery},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir, configPath, workdir, marker, mergeMode := missingCwdFixture(t)
				runRoot := repositoryGitPath(t, dir, ".outflow/run-on-staged")
				journal := filepath.Join(runRoot, "journal.json")
				trigger := filepath.Join(t.TempDir(), "git-trigger")
				continuePath := filepath.Join(t.TempDir(), "git-continue")
				installAppFakeGitMatcher(t, []string{"diff", "--cached", "--name-only", "-z", "--diff-filter=ACMR"}, 2, trigger, continuePath)
				type result struct {
					code int
					out  string
					err  string
				}
				done := make(chan result, 1)
				go func() {
					r := runCLI(t, dir, configPath, "run-on-staged")
					done <- result{r.code, r.out, r.err}
				}()
				waitForFile(t, trigger)
				if _, err := os.Stat(journal); err != nil {
					t.Fatalf("journal missing at replan barrier: %v", err)
				}
				if found := backups(t, runRoot); len(found) != 1 {
					t.Fatalf("backups at replan barrier = %q", found)
				}
				if err := os.RemoveAll(workdir); err != nil {
					t.Fatal(err)
				}
				if tc.unsafe {
					if err := os.WriteFile(mergeMode, []byte("merge\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(continuePath, []byte("continue\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				var got result
				select {
				case got = <-done:
				case <-time.After(30 * time.Second):
					t.Fatal("run-on-staged did not return after replan barrier")
				}
				if got.code != tc.want {
					t.Fatalf("exit = %d, want %d (stderr=%q)", got.code, tc.want, got.err)
				}
				assertMarkerAbsent(t, marker)
				if tc.unsafe {
					if _, err := os.Stat(journal); err != nil {
						t.Fatalf("unproven cleanup removed journal: %v", err)
					}
					if found := backups(t, runRoot); len(found) != 1 {
						t.Fatalf("unproven cleanup backups = %q", found)
					}
				} else {
					if _, err := os.Stat(journal); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("verified cleanup retained journal: %v", err)
					}
					if found := backups(t, runRoot); len(found) != 0 {
						t.Fatalf("verified cleanup retained backups: %q", found)
					}
				}
			})
		}
	})

	t.Run("cwd removed after under-lock replan fails at process startup", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			unsafe bool
			want   int
		}{
			{name: "verified rollback", want: cli.ExitError},
			{name: "unsafe rollback", unsafe: true, want: cli.ExitRecovery},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir, configPath, workdir, marker, mergeMode := missingCwdFixture(t)
				runRoot := repositoryGitPath(t, dir, ".outflow/run-on-staged")
				journal := filepath.Join(runRoot, "journal.json")
				trigger := filepath.Join(t.TempDir(), "git-trigger")
				continuePath := filepath.Join(t.TempDir(), "git-continue")
				installAppFakeGitMatcher(t, []string{"hash-object", "--no-filters", "--", "a.txt"}, 4, trigger, continuePath)
				type result struct {
					code int
					out  string
					err  string
				}
				done := make(chan result, 1)
				go func() {
					r := runCLI(t, dir, configPath, "run-on-staged")
					done <- result{r.code, r.out, r.err}
				}()
				waitForFile(t, trigger)
				if err := os.RemoveAll(workdir); err != nil {
					t.Fatal(err)
				}
				if tc.unsafe {
					if err := os.WriteFile(mergeMode, []byte("merge\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(continuePath, []byte("continue\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				var got result
				select {
				case got = <-done:
				case <-time.After(30 * time.Second):
					t.Fatal("run-on-staged did not return after startup barrier")
				}
				if got.code != tc.want {
					t.Fatalf("exit = %d, want %d (stderr=%q)", got.code, tc.want, got.err)
				}
				assertMarkerAbsent(t, marker)
				if tc.unsafe {
					if _, err := os.Stat(journal); err != nil {
						t.Fatalf("unsafe rollback removed journal: %v", err)
					}
					if found := backups(t, runRoot); len(found) != 1 {
						t.Fatalf("unsafe rollback backups = %q", found)
					}
				} else {
					if _, err := os.Stat(journal); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("verified rollback retained journal: %v", err)
					}
					if found := backups(t, runRoot); len(found) != 0 {
						t.Fatalf("verified rollback retained backups: %q", found)
					}
					if data, err := os.ReadFile(filepath.Join(dir, "a.txt")); err != nil || string(data) != "base\n" {
						t.Fatalf("matched worktree after rollback = %q, %v", data, err)
					}
				}
			})
		}
	})
}

func TestRunOnStagedUnsafeSymlinkCwdIsExitTwo(t *testing.T) {
	t.Run("configuration validation", func(t *testing.T) {
		dir := initRepository(t)
		writeRepoFile(t, dir, "a.txt", "base\n")
		runGit(t, dir, "add", "--", "a.txt")
		outside := t.TempDir()
		relativeTarget := filepath.Join("..", filepath.Base(outside))
		links := []struct{ name, target string }{
			{name: "link", target: outside},
			{name: "relative-link", target: relativeTarget},
		}
		journal := repositoryGitPath(t, dir, ".outflow/run-on-staged/journal.json")
		for _, link := range links {
			if err := os.Symlink(link.target, filepath.Join(dir, link.name)); err != nil {
				if link.name == "link" {
					t.Skipf("symlinks are unavailable: %v", err)
				}
				t.Fatalf("relative symlink unavailable: %v", err)
			}
			configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"a.txt\"]\n      cwd: "+link.name+"\n      commands: [[tool]]\n")
			for _, args := range [][]string{{"--dry-run", "run-on-staged"}, {"run-on-staged"}} {
				result := runCLI(t, dir, configPath, args...)
				if result.code != cli.ExitUsage {
					t.Fatalf("cwd %q args %q exit = %d, want %d (%s)", link.name, args, result.code, cli.ExitUsage, result.err)
				}
				if _, err := os.Stat(journal); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("cwd %q args %q created transaction state: %v", link.name, args, err)
				}
			}
		}
	})

	t.Run("under-lease replan", func(t *testing.T) {
		dir := initRepository(t)
		writeRepoFile(t, dir, "a.txt", "base\n")
		runGit(t, dir, "add", "--", "a.txt")
		workdir := filepath.Join(dir, "workdir")
		if err := os.MkdirAll(workdir, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := t.TempDir()
		relativeTarget := filepath.Join("..", filepath.Base(outside))
		probe := filepath.Join(dir, "probe-link")
		if err := os.Symlink(relativeTarget, probe); err != nil {
			t.Skipf("symlinks are unavailable: %v", err)
		}
		if err := os.Remove(probe); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(t.TempDir(), "task-started")
		configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), fmt.Sprintf(`version: 1
run-on-staged:
  tasks:
    - name: probe
      include: ["a.txt"]
      cwd: workdir
      commands: [%s]
`, pathLimitedHelperCommand(t, "marker", marker)))
		runRoot := repositoryGitPath(t, dir, ".outflow/run-on-staged")
		journal := filepath.Join(runRoot, "journal.json")
		trigger := filepath.Join(t.TempDir(), "git-trigger")
		continuePath := filepath.Join(t.TempDir(), "git-continue")
		installAppFakeGitMatcher(t, []string{"diff", "--cached", "--name-only", "-z", "--diff-filter=ACMR"}, 2, trigger, continuePath)
		type result struct {
			code int
			out  string
			err  string
		}
		done := make(chan result, 1)
		go func() {
			r := runCLI(t, dir, configPath, "run-on-staged")
			done <- result{r.code, r.out, r.err}
		}()
		waitForFile(t, trigger)
		if _, err := os.Stat(journal); err != nil {
			t.Fatalf("journal missing at replan barrier: %v", err)
		}
		if err := os.RemoveAll(workdir); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(relativeTarget, workdir); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(continuePath, []byte("continue\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var got result
		select {
		case got = <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("run-on-staged did not return after replan barrier")
		}
		if got.code != cli.ExitUsage {
			t.Fatalf("exit = %d, want %d (stderr=%q)", got.code, cli.ExitUsage, got.err)
		}
		if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("task started with unsafe symlink cwd: %v", err)
		}
		if _, err := os.Stat(journal); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("verified cleanup retained journal: %v", err)
		}
		matches, err := filepath.Glob(filepath.Join(runRoot, "txn", "*", "index.backup"))
		if err != nil {
			t.Fatal(err)
		}
		if len(matches) != 0 {
			t.Fatalf("verified cleanup retained backups: %q", matches)
		}
	})
}

func TestRunOnStagedPlanOperationalFailureIsExitOne(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "loop/a.go", "package a\n")
	runGit(t, dir, "add", "--", "loop/a.go")
	if err := os.RemoveAll(filepath.Join(dir, "loop")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("loop", filepath.Join(dir, "loop")); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: loop\n      include: [\"loop/**\"]\n      commands: [[tool, \"{files}\"]]\n")
	result := runCLI(t, dir, configPath, "--dry-run", "run-on-staged")
	if result.code != cli.ExitError {
		t.Fatalf("exit = %d, want %d (%s)", result.code, cli.ExitError, result.err)
	}
}

func TestRunOnStagedTextQuietAndVerboseOutput(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "src/a.go", "package a\n")
	runGit(t, dir, "add", "--", "src/a.go")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), runOnStagedConfig)

	text := runCLI(t, dir, configPath, "--dry-run", "run-on-staged")
	if text.code != cli.ExitOK {
		t.Fatalf("exit = %d, stderr=%q", text.code, text.err)
	}
	if !strings.Contains(text.out, "files: 1\n") || !strings.Contains(text.out, "task format (") || !strings.Contains(text.out, "skipped docs: no-files\n") {
		t.Fatalf("stdout = %q", text.out)
	}
	quiet := runCLI(t, dir, configPath, "--quiet", "--dry-run", "run-on-staged")
	if quiet.code != cli.ExitOK || quiet.out != "" {
		t.Fatalf("quiet = %d %q", quiet.code, quiet.out)
	}
	verbose := runCLI(t, dir, configPath, "--verbose", "--dry-run", "run-on-staged")
	if verbose.code != cli.ExitOK {
		t.Fatalf("verbose exit = %d, stderr=%q", verbose.code, verbose.err)
	}
	if !strings.Contains(verbose.err, "task format:") || !strings.Contains(verbose.err, "skipped docs: no-files") {
		t.Fatalf("stderr = %q", verbose.err)
	}
	if strings.Contains(verbose.err, "s3cr3t") || strings.Contains(verbose.out, "s3cr3t") {
		t.Fatal("verbose output leaked the secret environment value")
	}
}

func TestRunOnStagedSummaryWriter(t *testing.T) {
	summary := runonstaged.Summary{
		Files:      []string{"a.txt"},
		Tasks:      []runonstaged.TaskSummary{{Name: "task", Status: runonstaged.StatusPassed}},
		Restaged:   []string{"a.txt"},
		RolledBack: true,
	}
	var out, errOut bytes.Buffer
	if err := writeRunOnStagedSummary(cli.Invocation{JSON: true, Streams: cli.Streams{Out: &out}}, summary); err != nil {
		t.Fatal(err)
	}
	want := `{"schema_version":1,"files":["a.txt"],"tasks":[{"name":"task","status":"passed","duration_ms":0}],"restaged":["a.txt"],"rolled_back":true}` + "\n"
	if out.String() != want {
		t.Fatalf("json = %q, want %q", out.String(), want)
	}
	out.Reset()
	if err := writeRunOnStagedSummary(cli.Invocation{Streams: cli.Streams{Out: &out}}, summary); err != nil {
		t.Fatal(err)
	}
	if out.String() != "files: 1\ntask task: passed\nrestaged: a.txt\nrolled back\n" {
		t.Fatalf("text = %q", out.String())
	}
	out.Reset()
	if err := writeRunOnStagedSummary(cli.Invocation{Quiet: true, Streams: cli.Streams{Out: &out}}, summary); err != nil || out.Len() != 0 {
		t.Fatalf("quiet = %q %v", out.String(), err)
	}
	if err := writeRunOnStagedSummary(cli.Invocation{Verbose: true, Streams: cli.Streams{Out: io.Discard, Err: &errOut}}, summary); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errOut.String(), "task task: passed (0ms)") {
		t.Fatalf("verbose = %q", errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if err := writeRunOnStagedSummary(cli.Invocation{JSON: true, Verbose: true, Streams: cli.Streams{Out: &out, Err: &errOut}}, summary); err != nil {
		t.Fatal(err)
	}
	if out.String() != want || !strings.Contains(errOut.String(), "task task: passed (0ms)") {
		t.Fatalf("verbose json = %q, stderr = %q", out.String(), errOut.String())
	}
	var empty bytes.Buffer
	if err := writeRunOnStagedSummary(cli.Invocation{JSON: true, Streams: cli.Streams{Out: &empty}}, runonstaged.Summary{}); err != nil {
		t.Fatal(err)
	}
	if empty.String() != "{\"schema_version\":1,\"files\":[],\"tasks\":[],\"restaged\":[],\"rolled_back\":false}\n" {
		t.Fatalf("empty json = %q", empty.String())
	}
	sentinel := errors.New("write failed")
	if err := writeRunOnStagedSummary(cli.Invocation{JSON: true, Streams: cli.Streams{Out: failingWriter{err: sentinel}}}, summary); !errors.Is(err, sentinel) {
		t.Fatalf("json error = %v", err)
	}
	if err := writeRunOnStagedSummary(cli.Invocation{Streams: cli.Streams{Out: failingWriter{err: sentinel}}}, summary); !errors.Is(err, sentinel) {
		t.Fatalf("text error = %v", err)
	}
	if err := writeRunOnStagedSummary(cli.Invocation{Verbose: true, Streams: cli.Streams{Out: io.Discard, Err: failingWriter{err: sentinel}}}, summary); !errors.Is(err, sentinel) {
		t.Fatalf("verbose error = %v", err)
	}
	if err := writeRunOnStagedSummary(cli.Invocation{JSON: true, Verbose: true, Streams: cli.Streams{Out: io.Discard, Err: failingWriter{err: sentinel}}}, summary); !errors.Is(err, sentinel) {
		t.Fatalf("verbose json error = %v", err)
	}
}

func TestRunOnStagedExecuteSurfacesSummaryWriteFailure(t *testing.T) {
	dir := initRepository(t)
	writeRepoFile(t, dir, "a.txt", "a\n")
	runGit(t, dir, "add", "--", "a.txt")
	configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"a.txt\"]\n      commands: [[git, --version]]\n")
	repository, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := config.LoadAt(dir, configPath, repository.Root)
	if err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("summary write failed")
	err = runOnStagedExecute(context.Background(), cli.Invocation{
		JSON:    true,
		Streams: cli.Streams{Out: failingWriter{err: sentinel}, Err: io.Discard},
	}, repository, loaded, runOnStagedOptions{})
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want summary write failure", err)
	}
}

func TestRunOnStagedRunErrorMapping(t *testing.T) {
	invalid := runOnStagedRunError(runonstaged.ErrInvalidPlan)
	var usage *cli.UsageError
	if !errors.As(invalid, &usage) {
		t.Fatalf("invalid plan error = %v", invalid)
	}
	recovery := runOnStagedRunError(txn.ErrRecoveryRequired)
	var recovered *cli.RecoveryError
	if !errors.As(recovery, &recovered) {
		t.Fatalf("recovery error = %v", recovery)
	}
	combined := runOnStagedRunError(fmt.Errorf("%w: %w", txn.ErrRecoveryRequired, &lockx.HeldError{}))
	if !errors.Is(combined, lockx.ErrHeld) || !errors.Is(combined, txn.ErrRecoveryRequired) {
		t.Fatalf("combined error = %v, want both sentinels preserved", combined)
	}
	if errors.As(combined, &recovered) {
		t.Fatalf("combined error = %v, want ErrHeld propagated before recovery wrapping", combined)
	}
	held := runOnStagedRunError(&lockx.HeldError{})
	if !errors.Is(held, lockx.ErrHeld) || errors.As(held, &recovered) {
		t.Fatalf("held error = %v, want direct lock contention", held)
	}
	operational := errors.New("operational")
	if got := runOnStagedRunError(operational); got != operational {
		t.Fatalf("operational = %v", got)
	}
}

func TestRunOnStagedPlanWriterSurfacesStreamFailures(t *testing.T) {
	sentinel := errors.New("write failed")
	plan := runOnStagedTestPlan()
	if err := writeRunOnStagedPlan(cli.Invocation{JSON: true, Streams: cli.Streams{Out: failingWriter{err: sentinel}}}, plan); !errors.Is(err, sentinel) {
		t.Fatalf("json error = %v", err)
	}
	if err := writeRunOnStagedPlan(cli.Invocation{Streams: cli.Streams{Out: failingWriter{err: sentinel}}}, plan); !errors.Is(err, sentinel) {
		t.Fatalf("text error = %v", err)
	}
	if err := writeRunOnStagedPlan(cli.Invocation{Verbose: true, Streams: cli.Streams{Out: failingWriter{err: sentinel}, Err: failingWriter{err: sentinel}}}, plan); !errors.Is(err, sentinel) {
		t.Fatalf("verbose error = %v", err)
	}
	if err := writeRunOnStagedPlan(cli.Invocation{Quiet: true, Streams: cli.Streams{Out: failingWriter{err: sentinel}}}, plan); err != nil {
		t.Fatalf("quiet error = %v", err)
	}
	if err := writeRunOnStagedPlan(cli.Invocation{Verbose: true, Streams: cli.Streams{Out: io.Discard, Err: io.Discard}}, plan); err != nil {
		t.Fatalf("verbose plan error = %v", err)
	}
	skippedOnly := runonstaged.Plan{Skipped: []runonstaged.Skipped{{Name: "docs", Reason: "no-files"}}}
	if err := writeRunOnStagedPlan(cli.Invocation{Verbose: true, Streams: cli.Streams{Out: io.Discard, Err: &sequenceWriter{err: sentinel}}}, skippedOnly); !errors.Is(err, sentinel) {
		t.Fatalf("verbose skipped error = %v", err)
	}
	if err := writeRunOnStagedPlan(cli.Invocation{Streams: cli.Streams{Out: &sequenceWriter{remaining: 1, err: sentinel}}}, plan); !errors.Is(err, sentinel) {
		t.Fatalf("text task error = %v", err)
	}
	if err := writeRunOnStagedPlan(cli.Invocation{Streams: cli.Streams{Out: &sequenceWriter{remaining: 2, err: sentinel}}}, plan); !errors.Is(err, sentinel) {
		t.Fatalf("text skipped error = %v", err)
	}
}

type sequenceWriter struct {
	remaining int
	err       error
}

func (w *sequenceWriter) Write(data []byte) (int, error) {
	if w.remaining <= 0 {
		return 0, w.err
	}
	w.remaining--
	return len(data), nil
}

func rollbackOutcomeConfig(t *testing.T) string {
	t.Helper()
	return writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), fmt.Sprintf(`version: 1
run-on-staged:
  tasks:
    - name: probe
      include: ["a.txt"]
      commands:
        - %s
        - %s
`, pathLimitedHelperCommand(t, "format", "{files}"), pathLimitedHelperCommand(t, "reject")))
}

type barrierCLIResult struct {
	code int
	out  string
	err  string
}

func runOnStagedWithBarrier(t *testing.T, dir, configPath string, tokens []string, at int, during func() error) barrierCLIResult {
	t.Helper()
	trigger := filepath.Join(t.TempDir(), "git-trigger")
	continuePath := filepath.Join(t.TempDir(), "git-continue")
	installAppFakeGitMatcher(t, tokens, at, trigger, continuePath)
	done := make(chan barrierCLIResult, 1)
	go func() {
		r := runCLI(t, dir, configPath, "--json", "run-on-staged")
		done <- barrierCLIResult{r.code, r.out, r.err}
	}()
	waitForFile(t, trigger)
	release := func() error {
		return os.WriteFile(continuePath, []byte("continue\n"), 0o600)
	}
	if err := during(); err != nil {
		_ = release()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
		}
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		return result
	case <-time.After(30 * time.Second):
		t.Fatal("run-on-staged did not return after the Git barrier")
	}
	return barrierCLIResult{}
}

func onStagedJournalPhase(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var journal txn.Journal
	if err := json.Unmarshal(data, &journal); err != nil {
		return "", err
	}
	return journal.Phase, nil
}

func assertRollbackOutcomeSummary(t *testing.T, out string) {
	t.Helper()
	if out == recoveryRequiredEnvelope || out == operationalEnvelope {
		t.Fatalf("stdout = %q, want the run summary, not a fixed error envelope", out)
	}
	var document struct {
		SchemaVersion int      `json:"schema_version"`
		Files         []string `json:"files"`
		Tasks         []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			DurationMS *int64 `json:"duration_ms"`
		} `json:"tasks"`
		Restaged   []string `json:"restaged"`
		RolledBack bool     `json:"rolled_back"`
	}
	decoder := json.NewDecoder(strings.NewReader(out))
	if err := decoder.Decode(&document); err != nil {
		t.Fatalf("stdout is not a rollback summary: %q: %v", out, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		t.Fatalf("stdout contains more than one JSON value: %v", err)
	}
	if document.SchemaVersion != 1 || len(document.Files) != 1 || document.Files[0] != "a.txt" {
		t.Fatalf("summary document = %+v, want schema 1 and files [a.txt]", document)
	}
	if len(document.Tasks) != 1 || document.Tasks[0].Name != "probe" || document.Tasks[0].Status != "failed" || document.Tasks[0].DurationMS == nil {
		t.Fatalf("summary tasks = %+v, want one failed probe with duration", document.Tasks)
	}
	if document.Restaged == nil || len(document.Restaged) != 0 || document.RolledBack {
		t.Fatalf("summary rollback fields = restaged %v rolled_back %t, want empty restaged and false", document.Restaged, document.RolledBack)
	}
}

type closeErrorLease struct {
	io.Closer
	closed *bool
	err    error
}

func (l *closeErrorLease) Close() error {
	if err := l.Closer.Close(); err != nil {
		return err
	}
	if l.closed != nil {
		*l.closed = true
	}
	return l.err
}

func runOnStagedTestPlan() runonstaged.Plan {
	return runonstaged.Plan{
		Files:   []string{"a.go"},
		Tasks:   []runonstaged.PlannedTask{{Name: "task", Cwd: "/root", Matched: map[string]struct{}{"a.go": {}}, Commands: [][]string{{"tool"}}}},
		Skipped: []runonstaged.Skipped{{Name: "docs", Reason: "no-files"}},
	}
}
