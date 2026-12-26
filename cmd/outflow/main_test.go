package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
	"github.com/outelier/outflow/internal/config"
	"github.com/outelier/outflow/internal/runonstaged/txn"
)

func buildTestBinary(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "outflow")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.CommandContext(context.Background(), "go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, output)
	}
	return binary
}

func TestInstalledHookInvocation(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantName string
		wantArgs []string
		ok       bool
	}{
		{"wrapper", []string{"--", "hooks", "run", "pre-commit", "", "--json", "é"}, "pre-commit", []string{"", "--json", "é"}, true},
		{"post-commit wrapper", []string{"--", "hooks", "run", "post-commit", ""}, "post-commit", []string{""}, true},
		{"typed internal shape is not a hook name", []string{"--", "hooks", "run", "--internal", "post-commit"}, "", nil, false},
		{"manual shape", []string{"hooks", "run", "pre-commit"}, "", nil, false},
		{"unknown name", []string{"--", "hooks", "run", "bogus"}, "", nil, false},
		{"short", []string{"--", "hooks", "run"}, "", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name, args, ok := installedHookInvocation(tc.args)
			if ok != tc.ok || name != tc.wantName || strings.Join(args, "\x00") != strings.Join(tc.wantArgs, "\x00") {
				t.Fatalf("installedHookInvocation(%q) = %q, %q, %v", tc.args, name, args, ok)
			}
		})
	}
}

func TestBinaryPrintsBareVersion(t *testing.T) {
	cmd := exec.Command(buildTestBinary(t), "--version")
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("outflow --version: %v", err)
	}
	if !bytes.Equal(output, []byte("devel\n")) {
		t.Fatalf("version output = %q, want %q", output, "devel\n")
	}
}

func TestOutflowBuiltBinaryWiring(t *testing.T) {
	binary := buildTestBinary(t)
	helper := os.Args[0]

	t.Run("bare json requires a command", func(t *testing.T) {
		code, stdout, stderr := runBinaryWithStdin(t, binary, "", nil, "--json")
		if code != cli.ExitUsage || stdout != usageEnvelope || stderr == "" {
			t.Fatalf("bare json = exit %d stdout %q stderr %q", code, stdout, stderr)
		}
	})
	t.Run("help stays plain text with json", func(t *testing.T) {
		code, stdout, stderr := runBinaryWithStdin(t, binary, "", nil, "--json", "--help")
		const wantPrefix = "Usage: outflow [global flags] <command> [args]\n\nGlobal flags:"
		if code != cli.ExitOK || !strings.HasPrefix(stdout, wantPrefix) || stderr != "" {
			t.Fatalf("help = exit %d stdout %q stderr %q", code, stdout, stderr)
		}
	})
	t.Run("version stays plain text with json", func(t *testing.T) {
		code, stdout, stderr := runBinaryWithStdin(t, binary, "", nil, "--json", "--version")
		if code != cli.ExitOK || stdout != "devel\n" || stderr != "" {
			t.Fatalf("version = exit %d stdout %q stderr %q", code, stdout, stderr)
		}
	})
	t.Run("pre-dispatch parse failure emits usage envelope", func(t *testing.T) {
		code, stdout, stderr := runBinaryWithStdin(t, binary, "", nil, "--json", "--cwd")
		if code != cli.ExitUsage || stdout != usageEnvelope || stderr == "" {
			t.Fatalf("parse failure = exit %d stdout %q stderr %q", code, stdout, stderr)
		}
	})
	t.Run("pre-dispatch invalid cwd emits usage envelope", func(t *testing.T) {
		dir := t.TempDir()
		missing := filepath.Join(dir, "missing")
		code, stdout, stderr := runBinaryWithStdin(t, binary, "", nil, "--json", "--cwd", missing, "hooks", "run", "pre-commit")
		if code != cli.ExitUsage || stdout != usageEnvelope || stderr == "" {
			t.Fatalf("invalid cwd = exit %d stdout %q stderr %q", code, stdout, stderr)
		}
	})
	t.Run("native hook retains its own streams and exit", func(t *testing.T) {
		dir := nativeRepository(t)
		writeNativeConfig(t, dir, map[string][][]string{
			"pre-commit": {nativeHelperCommand(helper, "streams", "native-out\n", "native-err\n", "7")},
		})
		code, stdout, stderr := runBinaryEnv(t, binary, dir, []string{nativeHelperEnv + "=1", "OUTFLOW_SKIP_HOOKS=0"}, nil,
			"--", "hooks", "run", "pre-commit")
		if code != 7 || stdout != "native-out\n" || stderr != "native-err\n" {
			t.Fatalf("native hook = exit %d stdout %q stderr %q", code, stdout, stderr)
		}
	})
	t.Run("dispatched hooks run json child failure is stream-only", func(t *testing.T) {
		dir := nativeRepository(t)
		writeNativeConfig(t, dir, map[string][][]string{
			"pre-commit": {nativeHelperCommand(helper, "streams", "child-out\n", "child-err\n", "7")},
		})
		code, stdout, stderr := runBinaryEnv(t, binary, dir, []string{nativeHelperEnv + "=1"}, nil,
			"--cwd", dir, "--json", "hooks", "run", "pre-commit")
		if code != cli.ExitError || stdout != "" {
			t.Fatalf("hooks run child failure = exit %d stdout %q stderr %q", code, stdout, stderr)
		}
		for _, want := range []struct {
			text  string
			count int
		}{
			{"child-out\n", 1},
			{"child-err\n", 1},
			{"command exited with status 7", 1},
		} {
			if got := strings.Count(stderr, want.text); got != want.count {
				t.Fatalf("stderr = %q: %q count = %d, want %d", stderr, want.text, got, want.count)
			}
		}
	})
	t.Run("dispatched hooks run json invalid hook name is stream-only", func(t *testing.T) {
		dir := nativeRepository(t)
		writeNativeConfig(t, dir, map[string][][]string{"pre-commit": {}})
		code, stdout, stderr := runBinary(t, binary, dir, "--json", "hooks", "run", "bogus")
		if code != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, "invalid hook name") || strings.Contains(stderr, "schema_version") {
			t.Fatalf("invalid hook name = exit %d stdout %q stderr %q", code, stdout, stderr)
		}
	})
	t.Run("dispatched hooks run json invalid configuration is stream-only", func(t *testing.T) {
		dir := nativeRepository(t)
		writeBinaryFile(t, dir, "outflow.yaml", "version: [\n")
		code, stdout, stderr := runBinary(t, binary, dir, "--json", "hooks", "run", "pre-commit")
		if code != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, "configuration error") || strings.Contains(stderr, "schema_version") {
			t.Fatalf("invalid configuration = exit %d stdout %q stderr %q", code, stdout, stderr)
		}
	})
}

func TestBinaryHookRunJSONFailureModes(t *testing.T) {
	binary := buildTestBinary(t)
	t.Run("invalid hook name", func(t *testing.T) {
		dir := t.TempDir()
		gitCommand(t, dir, "init", "--quiet")
		code, stdout, stderr := runBinary(t, binary, dir, "--json", "hooks", "run", "bogus")
		if code != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, "invalid hook name") {
			t.Fatalf("invalid hook name = %d %q %q", code, stdout, stderr)
		}
	})
	t.Run("unconfigured hook", func(t *testing.T) {
		dir := t.TempDir()
		gitCommand(t, dir, "init", "--quiet")
		writeHookConfig(t, dir, "    - [git, --version]\n")
		code, stdout, stderr := runBinary(t, binary, dir, "--json", "hooks", "run", "post-commit")
		if code != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, "hook is not configured") {
			t.Fatalf("unconfigured hook = %d %q %q", code, stdout, stderr)
		}
	})
	t.Run("malformed config", func(t *testing.T) {
		dir := t.TempDir()
		gitCommand(t, dir, "init", "--quiet")
		if err := os.WriteFile(filepath.Join(dir, "outflow.yaml"), []byte("version: [\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := runBinary(t, binary, dir, "--json", "hooks", "run", "pre-commit")
		if code != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, "configuration error") {
			t.Fatalf("malformed config = %d %q %q", code, stdout, stderr)
		}
	})
	t.Run("oversized stdin", func(t *testing.T) {
		dir := t.TempDir()
		gitCommand(t, dir, "init", "--quiet")
		writeHookConfig(t, dir, "    - [git, --version]\n")
		payload := bytes.Repeat([]byte("x"), (16<<20)+1)
		code, stdout, stderr := runBinaryWithStdin(t, binary, "", payload, "--cwd", dir, "--json", "hooks", "run", "pre-commit")
		if code != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, "16 MiB") {
			t.Fatalf("oversized stdin = %d %q %q", code, stdout, stderr)
		}
	})
	t.Run("dry-run stays stream-only after dispatch", func(t *testing.T) {
		dir := t.TempDir()
		gitCommand(t, dir, "init", "--quiet")
		writeHookConfig(t, dir, "    - [git, --version]\n")
		code, stdout, stderr := runBinary(t, binary, dir, "--json", "--dry-run", "hooks", "run", "pre-commit")
		if code != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, "does not support --dry-run") {
			t.Fatalf("dry-run = %d %q %q", code, stdout, stderr)
		}
	})
	t.Run("pre-dispatch parse failure emits fixed envelope", func(t *testing.T) {
		code, stdout, stderr := runBinaryWithStdin(t, binary, "", nil, "--json", "--cwd")
		if code != cli.ExitUsage || stdout != usageEnvelope || stderr == "" {
			t.Fatalf("parse failure = %d %q %q", code, stdout, stderr)
		}
	})
	t.Run("pre-dispatch cwd failure emits fixed envelope", func(t *testing.T) {
		dir := t.TempDir()
		missing := filepath.Join(dir, "missing")
		code, stdout, stderr := runBinaryWithStdin(t, binary, "", nil, "--json", "--cwd", missing, "hooks", "run", "pre-commit")
		if code != cli.ExitUsage || stdout != usageEnvelope || stderr == "" {
			t.Fatalf("cwd failure = %d %q %q", code, stdout, stderr)
		}
	})
}

func TestBinaryHookRunJSONEmitsNoStdout(t *testing.T) {
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	writeHookConfig(t, dir, "    - [git, --version]\n")
	binary := buildTestBinary(t)
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), binary, "--cwd", dir, "--json", "hooks", "run", "pre-commit")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil || stdout.Len() != 0 || !strings.Contains(stderr.String(), "git version") {
		t.Fatalf("hooks run: %v, stdout = %q, stderr = %q", err, &stdout, &stderr)
	}
	cmd = exec.CommandContext(t.Context(), binary, "--cwd", dir, "hooks", "status", "--json")
	if output, err := cmd.Output(); err != nil || string(output) != "{\"schema_version\":1,\"hooks\":[]}\n" {
		t.Fatalf("hooks status: %v, stdout = %q", err, output)
	}
	writeHookConfig(t, dir, "    - [git, nonexistent-outflow-hook-test-command]\n")
	code, out, diagnostics := runBinary(t, binary, dir, "--json", "hooks", "run", "pre-commit")
	if code != cli.ExitError || out != "" || !strings.Contains(diagnostics, "command exited with status") {
		t.Fatalf("failed hooks run: exit=%d stdout=%q stderr=%q", code, out, diagnostics)
	}
}

func TestBinaryWrapperForwardsCoreFlagSpellingsLiterally(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	gitCommand(t, dir, "config", "core.hooksPath", "fixture-hooks")
	writeHookConfig(t, dir, "    - [git, rev-parse, --sq, --, \"{args}\"]\n")
	binary := buildTestBinary(t)
	if output, err := exec.CommandContext(t.Context(), binary, "--cwd", dir, "hooks", "install", "pre-commit").CombinedOutput(); err != nil {
		t.Fatalf("install fixture hook: %v: %s", err, output)
	}
	t.Setenv("OUTFLOW_SKIP_HOOKS", "0")
	cmd := exec.CommandContext(t.Context(), shell, filepath.Join(dir, "fixture-hooks", "pre-commit"), "--json", "--version", "has a ; semicolon")
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(output), "'--json' '--version' 'has a ; semicolon'") {
		t.Fatalf("wrapper: %v, output = %q", err, output)
	}
}

func gitPathIn(t *testing.T, dir, name string) string {
	t.Helper()
	output, err := exec.CommandContext(t.Context(), "git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-path", name).Output()
	if err != nil {
		t.Fatalf("git rev-parse --git-path %s: %v", name, err)
	}
	return filepath.Clean(strings.TrimRight(string(output), "\r\n"))
}

func TestBinaryRecoverCommittedJournalIndexRole(t *testing.T) {
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	runRoot := gitPathIn(t, dir, ".outflow/run-on-staged")
	journalPath := filepath.Join(runRoot, "journal.json")
	txnDir := filepath.Join(runRoot, "txn", "committed-invalid-role")
	if err := os.MkdirAll(txnDir, 0o700); err != nil {
		t.Fatal(err)
	}
	backupPath := filepath.Join(txnDir, "index.backup")
	backup := []byte("retained backup evidence\n")
	if err := os.WriteFile(backupPath, backup, 0o600); err != nil {
		t.Fatal(err)
	}
	evidence, err := json.Marshal(map[string]any{
		"schema_version": 1,
		"id":             "committed-invalid-role",
		"pid":            1,
		"started_at":     "2026-12-14T12:00:00Z",
		"phase":          "committed",
		"root":           dir,
		"dir":            txnDir,
		"index_role":     "unsupported-role",
		"files":          []string{},
		"original": map[string]any{
			"head":         "",
			"branch":       "",
			"index_path":   "",
			"index_sha256": "",
			"worktree":     map[string]string{},
			"merge":        map[string]string{},
			"oids":         map[string]string{},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	evidence = append(evidence, '\n')
	if err := os.WriteFile(journalPath, evidence, 0o600); err != nil {
		t.Fatal(err)
	}

	binary := buildTestBinary(t)
	for _, tc := range []struct {
		name    string
		dryRun  bool
		command []string
	}{
		{"dry_run", true, []string{"run-on-staged", "recover", "--dry-run", "--json"}},
		{"real", false, []string{"run-on-staged", "recover", "--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := runBinary(t, binary, dir, tc.command...)
			if code != cli.ExitRecovery {
				t.Fatalf("exit = %d, want %d (%s)", code, cli.ExitRecovery, stderr)
			}
			if !strings.Contains(stderr, "index_role") {
				t.Fatalf("stderr = %q, want index_role refusal", stderr)
			}
			if data, err := os.ReadFile(journalPath); err != nil || !bytes.Equal(data, evidence) {
				t.Fatalf("journal changed: %q %v", data, err)
			}
			if data, err := os.ReadFile(backupPath); err != nil || !bytes.Equal(data, backup) {
				t.Fatalf("backup changed: %q %v", data, err)
			}
			if tc.dryRun {
				if _, err := os.Lstat(filepath.Join(runRoot, ".lock")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("dry run created the lease: %v", err)
				}
			}
		})
	}
}

func TestBinaryRecoverJSONUnsupportedJournalEmitsEnvelope(t *testing.T) {
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	const evidence = `{"schema_version":1,"phase":"unrecognized"}`
	journal := gitPathIn(t, dir, ".outflow/run-on-staged/journal.json")
	if err := os.MkdirAll(filepath.Dir(journal), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, []byte(evidence), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runBinary(t, buildTestBinary(t), dir, "run-on-staged", "recover", "--dry-run", "--json")
	if code != cli.ExitRecovery || stdout != recoveryRequiredEnvelope || !strings.Contains(stderr, "unsupported journal phase") {
		t.Fatalf("recover = exit %d stdout %q stderr %q", code, stdout, stderr)
	}
	if data, err := os.ReadFile(journal); err != nil || string(data) != evidence {
		t.Fatalf("dry run changed journal: %q %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(journal), ".lock")); !os.IsNotExist(err) {
		t.Fatalf("dry run created the lease: %v", err)
	}
}

func TestBinaryRunOnStagedAcceptsInheritedWindowsDriveEntry(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows drive working-directory environment entry")
	}
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	writeBinaryFile(t, dir, "a.txt", "a\n")
	gitCommand(t, dir, "add", "--", "a.txt")
	writeRunOnStagedConfig(t, dir, "[[git, --version]]")
	cmd := exec.CommandContext(t.Context(), buildTestBinary(t), "--cwd", dir, "run-on-staged")
	cmd.Env = append(os.Environ(), `=C:=C:\`)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "[probe] git version") {
		t.Fatalf("run-on-staged with drive entry: %v\n%s", err, out)
	}
}

func TestBinaryRunOnStagedJSONKeepsChildStreamsOnStderr(t *testing.T) {
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	writeBinaryFile(t, dir, "a.txt", "a\n")
	gitCommand(t, dir, "add", "--", "a.txt")
	writeRunOnStagedConfig(t, dir, "[[git, --version]]")
	binary := buildTestBinary(t)
	code, stdout, stderr := runBinary(t, binary, dir, "--json", "run-on-staged")
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "[probe] git version") || strings.Contains(stdout, "git version") {
		t.Fatalf("stdout = %q stderr = %q", stdout, stderr)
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
	decoder := json.NewDecoder(strings.NewReader(stdout))
	if err := decoder.Decode(&document); err != nil {
		t.Fatalf("stdout is not JSON: %v: %q", err, stdout)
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
	assertNoRunOnStagedState(t, dir)
}

func TestBinaryRunOnStagedJSONPreservesSummaryOnTaskFailure(t *testing.T) {
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	writeBinaryFile(t, dir, "a.txt", "a\n")
	gitCommand(t, dir, "add", "--", "a.txt")
	writeRunOnStagedConfig(t, dir, "[[git, rev-parse, --verify, refs/heads/missing]]")
	binary := buildTestBinary(t)
	code, stdout, stderr := runBinary(t, binary, dir, "--json", "run-on-staged")
	if code != 1 {
		t.Fatalf("exit = %d, want 1, stderr = %q", code, stderr)
	}
	if !strings.Contains(stderr, "[probe]") || strings.Contains(stdout, "fatal") {
		t.Fatalf("stdout = %q stderr = %q", stdout, stderr)
	}
	var document struct {
		Files []string `json:"files"`
		Tasks []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			DurationMS *int64 `json:"duration_ms"`
		} `json:"tasks"`
		Restaged   []string `json:"restaged"`
		RolledBack bool     `json:"rolled_back"`
	}
	decoder := json.NewDecoder(strings.NewReader(stdout))
	if err := decoder.Decode(&document); err != nil {
		t.Fatalf("stdout is not JSON: %v: %q", err, stdout)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		t.Fatalf("stdout contains more than one JSON value: %v", err)
	}
	if len(document.Tasks) != 1 || document.Tasks[0].Status != "failed" || document.Tasks[0].DurationMS == nil {
		t.Fatalf("tasks = %#v", document.Tasks)
	}
	if !document.RolledBack || len(document.Restaged) != 0 {
		t.Fatalf("document = %#v", document)
	}
	assertNoRunOnStagedState(t, dir)
}

func TestBinaryRunOnStagedJSONKeepsSummaryWhenPrepareRefuses(t *testing.T) {
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	writeBinaryFile(t, dir, "a.txt", "a\n")
	gitCommand(t, dir, "add", "--", "a.txt")
	if err := os.Remove(filepath.Join(dir, "a.txt")); err != nil {
		t.Fatal(err)
	}
	writeRunOnStagedConfig(t, dir, "[[git, --version]]")
	binary := buildTestBinary(t)
	code, stdout, stderr := runBinary(t, binary, dir, "--json", "run-on-staged")
	if code != 3 {
		t.Fatalf("exit = %d, want 3, stderr = %q", code, stderr)
	}
	if strings.Contains(stderr, "[probe]") || strings.Contains(stdout, "git version") {
		t.Fatalf("task child ran before refusal: stdout = %q stderr = %q", stdout, stderr)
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
	decoder := json.NewDecoder(strings.NewReader(stdout))
	if err := decoder.Decode(&document); err != nil {
		t.Fatalf("stdout is not JSON: %v: %q", err, stdout)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		t.Fatalf("stdout contains more than one JSON value: %v", err)
	}
	if document.SchemaVersion != 1 || len(document.Files) != 1 || document.Files[0] != "a.txt" {
		t.Fatalf("document = %#v", document)
	}
	if document.Tasks == nil || len(document.Tasks) != 0 || document.Restaged == nil || len(document.Restaged) != 0 || document.RolledBack {
		t.Fatalf("document = %#v", document)
	}
	assertNoRunOnStagedState(t, dir)
}

func TestBinaryRunOnStagedPreflightReturnsJSONError(t *testing.T) {
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	writeBinaryFile(t, dir, "a.txt", "a\n")
	gitCommand(t, dir, "add", "--", "a.txt")
	journal := gitPathIn(t, dir, ".outflow/run-on-staged/journal.json")
	if err := os.MkdirAll(filepath.Dir(journal), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, []byte("{\"schema_version\":1}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeRunOnStagedConfig(t, dir, "[[git, --version]]")
	binary := buildTestBinary(t)
	code, stdout, stderr := runBinary(t, binary, dir, "--json", "run-on-staged")
	if code != 3 {
		t.Fatalf("exit = %d, want 3, stderr = %q", code, stderr)
	}
	if stdout != `{"schema_version":1,"error":{"kind":"recovery_required","message":"recovery required"}}`+"\n" {
		t.Fatalf("preflight stdout: %q", stdout)
	}
	if !strings.Contains(stderr, "active journal") || !strings.Contains(stderr, "run outflow run-on-staged recover") {
		t.Fatalf("stderr = %q", stderr)
	}
	if data, err := os.ReadFile(journal); err != nil || string(data) != "{\"schema_version\":1}\n" {
		t.Fatalf("journal changed: %q %v", data, err)
	}
}

func TestBinaryRunOnStagedTextSuccessAndQuiet(t *testing.T) {
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	writeBinaryFile(t, dir, "a.txt", "a\n")
	gitCommand(t, dir, "add", "--", "a.txt")
	writeRunOnStagedConfig(t, dir, "[[git, --version]]")
	binary := buildTestBinary(t)
	code, stdout, stderr := runBinary(t, binary, dir, "run-on-staged")
	if code != 0 || !strings.Contains(stdout, "files: 1\n") || !strings.Contains(stdout, "task probe: passed\n") || !strings.Contains(stdout, "[probe] git version") {
		t.Fatalf("text = %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = runBinary(t, binary, dir, "--quiet", "run-on-staged")
	if code != 0 || strings.Contains(stdout, "files:") || strings.Contains(stdout, "task probe:") || !strings.Contains(stdout, "[probe] git version") {
		t.Fatalf("quiet = %d %q %q", code, stdout, stderr)
	}
}

func TestCoreJSONBoundaryResultPreservationAndStreamOnly(t *testing.T) {
	ctx := context.Background()
	t.Run("preserves a valid result on failure", func(t *testing.T) {
		app := summaryApp{output: "{\"schema_version\":1,\"state\":\"required\"}", err: errors.New("recovery required")}
		var out, errOut bytes.Buffer
		code := cli.Run(ctx, []string{"--json", "run-on-staged"}, cli.Streams{Out: &out, Err: &errOut}, app)
		if code != cli.ExitError || out.String() != "{\"schema_version\":1,\"state\":\"required\"}\n" || !strings.Contains(errOut.String(), "recovery required") {
			t.Fatalf("result on failure = exit %d stdout %q stderr %q", code, out.String(), errOut.String())
		}
	})
	t.Run("success with no value emits null", func(t *testing.T) {
		var out, errOut bytes.Buffer
		code := cli.Run(ctx, []string{"--json", "run-on-staged"}, cli.Streams{Out: &out, Err: &errOut}, summaryApp{})
		if code != cli.ExitOK || out.String() != "null\n" || errOut.Len() != 0 {
			t.Fatalf("no-value success = exit %d stdout %q stderr %q", code, out.String(), errOut.String())
		}
	})
	t.Run("stream-only dispatched failure suppresses the envelope", func(t *testing.T) {
		app := streamPolicyApp{
			summaryApp: summaryApp{err: &cli.UsageError{Err: errors.New("invalid hook name")}},
			streamOnly: func(inv cli.Invocation) bool {
				return len(inv.Args) >= 2 && inv.Args[0] == "hooks" && inv.Args[1] == "run"
			},
		}
		var out, errOut bytes.Buffer
		code := cli.Run(ctx, []string{"--json", "hooks", "run", "bogus"}, cli.Streams{Out: &out, Err: &errOut}, app)
		if code != cli.ExitUsage || out.Len() != 0 || !strings.Contains(errOut.String(), "invalid hook name") {
			t.Fatalf("stream-only failure = exit %d stdout %q stderr %q", code, out.String(), errOut.String())
		}
	})
}

type summaryApp struct {
	output string
	err    error
}

func (summaryApp) Name() string          { return "summary" }
func (summaryApp) Version() string       { return "devel" }
func (summaryApp) ConfigStem() string    { return "summary" }
func (summaryApp) StarterConfig() []byte { return nil }
func (summaryApp) ValidateConfig([]byte, string) error {
	return nil
}
func (summaryApp) Doctor(context.Context, cli.Invocation) (cli.Report, error) {
	return cli.Report{}, nil
}
func (a summaryApp) Run(_ context.Context, inv cli.Invocation) error {
	if a.output != "" {
		_, _ = inv.Streams.Out.Write([]byte(a.output))
	}
	return a.err
}

type streamPolicyApp struct {
	summaryApp
	streamOnly func(cli.Invocation) bool
}

func (a streamPolicyApp) JSONStreamOnly(inv cli.Invocation) bool { return a.streamOnly(inv) }

func writeRunOnStagedConfig(t *testing.T, dir, commands string) {
	t.Helper()
	contents := "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"a.txt\"]\n      commands: " + commands + "\n"
	if err := os.WriteFile(filepath.Join(dir, "outflow.yaml"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeBinaryFile(t *testing.T, dir, name, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertNoRunOnStagedState(t *testing.T, dir string) {
	t.Helper()
	base := gitPathIn(t, dir, ".outflow/run-on-staged")
	if _, err := os.Lstat(filepath.Join(base, "journal.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal remains: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(base, "txn"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("transaction entries remain: %v", entries)
	}
}

func runBinaryWithStdin(t *testing.T, binary, dir string, stdin []byte, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), binary, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	if exitErr, ok := err.(*exec.ExitError); ok {
		code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return code, stdout.String(), stderr.String()
}

func runBinary(t *testing.T, binary, dir string, args ...string) (int, string, string) {
	t.Helper()
	argv := append([]string{"--cwd", dir}, args...)
	cmd := exec.CommandContext(t.Context(), binary, argv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	if exitErr, ok := err.(*exec.ExitError); ok {
		code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return code, stdout.String(), stderr.String()
}

func runBinaryEnv(t *testing.T, binary, dir string, env []string, stdin []byte, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), binary, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	if exitErr, ok := err.(*exec.ExitError); ok {
		code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return code, stdout.String(), stderr.String()
}

func gitCommand(t *testing.T, dir string, args ...string) {
	t.Helper()
	if output, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
}

func writeHookConfig(t *testing.T, dir, commands string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "outflow.yaml"), []byte("version: 1\nhooks:\n  pre-commit:\n"+commands), 0o600); err != nil {
		t.Fatal(err)
	}
}

const (
	nativeHelperEnv     = "OUTFLOW_NATIVE_HELPER"
	nativeSentinelEnv   = "OUTFLOW_NATIVE_SENTINEL"
	nativeSentinelValue = "sentinel-value"
)

var (
	nativeStdout    = []byte{0x00, 'o', 'u', 't', 0xff, '\n'}
	nativeStderr    = []byte{0xfe, 'e', 'r', 'r', 0x00}
	nativeHandshake = []byte{0x00, 'h', 'a', 'n', 'd', 0xff}
)

type nativeRecord struct {
	Args     []string `json:"args"`
	CWD      string   `json:"cwd"`
	Sentinel string   `json:"sentinel"`
}

// TestNativeHookHelper is the re-executed test binary used as a configured
// hook command. It stays inert during ordinary test runs and exits through
// os.Exit so the parent observes the exact status and raw streams.
func TestNativeHookHelper(t *testing.T) {
	if os.Getenv(nativeHelperEnv) != "1" {
		return
	}
	args := nativeHelperArguments(os.Args[1:])
	if len(args) == 0 {
		helperFail(errors.New("missing helper mode"))
	}
	switch args[0] {
	case "record":
		helperFail(nativeRecordCommand(args[1:]))
		os.Exit(47)
	case "marker":
		helperFail(nativeMarkerCommand(args[1:]))
		os.Exit(0)
	case "handshake":
		helperFail(nativeHandshakeCommand(args[1:]))
		os.Exit(0)
	case "count":
		helperFail(nativeCountCommand(args[1:]))
		os.Exit(0)
	case "signal":
		process, err := os.FindProcess(os.Getpid())
		helperFail(err)
		helperFail(process.Kill())
		// Kill does not wait for termination, so block until the delivered
		// SIGKILL ends this helper.
		for {
			time.Sleep(time.Hour)
		}
	case "code":
		code, err := strconv.Atoi(args[1])
		helperFail(err)
		os.Exit(code)
	case "streams":
		code, err := nativeStreamsCommand(args[1:])
		helperFail(err)
		os.Exit(code)
	default:
		helperFail(errors.New("unknown helper mode"))
	}
}

func nativeHelperArguments(raw []string) []string {
	start := 0
	for i, arg := range raw {
		if arg == "-test.run=TestNativeHookHelper" || arg == "--test.run=TestNativeHookHelper" {
			start = i + 1
			break
		}
	}
	rest := raw[start:]
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}
	return rest
}

func nativeRecordCommand(args []string) error {
	if len(args) == 0 {
		return errors.New("record requires an output path")
	}
	path := args[0]
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	record := nativeRecord{Args: args[1:], CWD: cwd, Sentinel: os.Getenv(nativeSentinelEnv)}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(path+".stdin", input, 0o600); err != nil {
		return err
	}
	if _, err := os.Stdout.Write(nativeStdout); err != nil {
		return err
	}
	_, err = os.Stderr.Write(nativeStderr)
	return err
}

func nativeMarkerCommand(args []string) error {
	if len(args) == 0 {
		return errors.New("marker requires a path")
	}
	return os.WriteFile(args[0], []byte("ran\n"), 0o600)
}

// nativeHandshakeCommand reads exactly one byte, then reports readiness while
// the parent's input writer is still open. A dispatcher that waits for EOF
// before starting the child cannot reach this handshake.
func nativeHandshakeCommand(args []string) error {
	var first [1]byte
	if _, err := io.ReadFull(os.Stdin, first[:]); err != nil {
		return err
	}
	_, err := os.Stdout.Write(nativeHandshake)
	return err
}

func nativeCountCommand(args []string) error {
	if len(args) == 0 {
		return errors.New("count requires an output path")
	}
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	return os.WriteFile(args[0], []byte(strconv.Itoa(len(input))), 0o600)
}

func nativeStreamsCommand(args []string) (int, error) {
	if len(args) != 3 {
		return 0, errors.New("streams requires stdout, stderr, and exit code")
	}
	if _, err := io.WriteString(os.Stdout, args[0]); err != nil {
		return 0, err
	}
	if _, err := io.WriteString(os.Stderr, args[1]); err != nil {
		return 0, err
	}
	code, err := strconv.Atoi(args[2])
	return code, err
}

func helperFail(err error) {
	if err == nil {
		return
	}
	_, _ = io.WriteString(os.Stderr, "native helper: "+err.Error()+"\n")
	os.Exit(97)
}

func TestNativeHookPreservesArgvEnvironmentStreamsAndExit(t *testing.T) {
	binary := buildTestBinary(t)
	helper := os.Args[0]

	t.Run("argv environment streams and status", func(t *testing.T) {
		dir := nativeRepository(t)
		argsFile := filepath.Join(t.TempDir(), "record.json")
		marker := filepath.Join(t.TempDir(), "second.marker")
		writeNativeConfig(t, dir, map[string][][]string{
			"pre-commit": {
				nativeHelperCommand(helper, "record", argsFile, "{args}"),
				nativeHelperCommand(helper, "marker", marker),
			},
		})
		hookArgs := []string{"", "--json", "a b; c", "é"}
		stdin := []byte{0x00, 0x01, 0x02, '\n', 0xff}
		code, stdout, stderr := runInstalledHook(t, binary, dir, "pre-commit", stdin, hookArgs...)
		if code != 47 {
			t.Fatalf("exit = %d, want 47 (stderr %q)", code, stderr)
		}
		if !bytes.Equal(stdout, nativeStdout) {
			t.Fatalf("stdout = %q, want %q", stdout, nativeStdout)
		}
		if !bytes.Equal(stderr, nativeStderr) {
			t.Fatalf("stderr = %q, want %q", stderr, nativeStderr)
		}
		var record nativeRecord
		data, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &record); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(record.Args, hookArgs) {
			t.Fatalf("argv = %#v, want %#v", record.Args, hookArgs)
		}
		wantCWD, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		gotCWD, err := filepath.EvalSymlinks(record.CWD)
		if err != nil {
			t.Fatal(err)
		}
		if gotCWD != wantCWD {
			t.Fatalf("cwd = %q, want %q", gotCWD, wantCWD)
		}
		if record.Sentinel != nativeSentinelValue {
			t.Fatalf("inherited sentinel = %q, want %q", record.Sentinel, nativeSentinelValue)
		}
		if input, err := os.ReadFile(argsFile + ".stdin"); err != nil || !bytes.Equal(input, stdin) {
			t.Fatalf("stdin = %q, %v; want %q", input, err, stdin)
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("command after exit 47 ran: %v", err)
		}
	})

	t.Run("launch failure writes stderr only", func(t *testing.T) {
		dir := nativeRepository(t)
		writeNativeConfig(t, dir, map[string][][]string{
			"pre-commit": {{filepath.Join(t.TempDir(), "missing-tool")}},
		})
		code, stdout, stderr := runInstalledHook(t, binary, dir, "pre-commit", nil)
		if code != 1 {
			t.Fatalf("exit = %d, want 1 (stderr %q)", code, stderr)
		}
		if len(stdout) != 0 {
			t.Fatalf("stdout = %q, want empty", stdout)
		}
		if len(stderr) == 0 {
			t.Fatal("stderr is empty; want the launch error")
		}
	})

	t.Run("posix signal maps to the shell status", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX signal status does not exist on Windows")
		}
		dir := nativeRepository(t)
		writeNativeConfig(t, dir, map[string][][]string{
			"pre-commit": {nativeHelperCommand(helper, "signal")},
		})
		code, stdout, stderr := runInstalledHook(t, binary, dir, "pre-commit", nil)
		if code != 128+9 {
			t.Fatalf("exit = %d, want %d (stderr %q)", code, 128+9, stderr)
		}
		if len(stdout) != 0 || len(stderr) != 0 {
			t.Fatalf("stdout = %q, stderr = %q, want empty", stdout, stderr)
		}
	})

	t.Run("windows native exit status is not translated", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("native termination codes only exist on Windows")
		}
		dir := nativeRepository(t)
		const nativeCode = 0xC000013A
		writeNativeConfig(t, dir, map[string][][]string{
			"pre-commit": {nativeHelperCommand(helper, "code", strconv.Itoa(nativeCode))},
		})
		code, _, stderr := runInstalledHook(t, binary, dir, "pre-commit", nil)
		if code != nativeCode {
			t.Fatalf("exit = %d, want %d (stderr %q)", code, nativeCode, stderr)
		}
	})
}

func TestNativeHookDoesNotWaitForEOF(t *testing.T) {
	binary := buildTestBinary(t)
	helper := os.Args[0]
	dir := nativeRepository(t)
	countFile := filepath.Join(t.TempDir(), "count")
	writeNativeConfig(t, dir, map[string][][]string{
		"pre-commit": {
			nativeHelperCommand(helper, "handshake"),
			nativeHelperCommand(helper, "count", countFile),
		},
	})

	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdinRead.Close() }()
	defer func() { _ = stdinWrite.Close() }()
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdoutRead.Close() }()

	var stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), binary, "--", "hooks", "run", "pre-commit")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), nativeHelperEnv+"=1", "OUTFLOW_SKIP_HOOKS=0")
	cmd.Stdin = stdinRead
	cmd.Stdout = stdoutWrite
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = stdinRead.Close()
	_ = stdoutWrite.Close()

	if _, err := stdinWrite.Write([]byte{0x42}); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	handshake := make(chan []byte, 1)
	readFailure := make(chan error, 1)
	go func() {
		buffer := make([]byte, len(nativeHandshake))
		if _, err := io.ReadFull(stdoutRead, buffer); err != nil {
			readFailure <- err
			return
		}
		handshake <- buffer
	}()
	select {
	case got := <-handshake:
		if !bytes.Equal(got, nativeHandshake) {
			_ = cmd.Process.Kill()
			t.Fatalf("handshake = %q, want %q", got, nativeHandshake)
		}
	case err := <-readFailure:
		_ = cmd.Process.Kill()
		t.Fatalf("read handshake: %v (stderr %q)", err, stderr.String())
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		t.FailNow()
	}

	payload := bytes.Repeat([]byte("0123456789abcdef"), (17<<20)/16)
	written := make(chan error, 1)
	go func() {
		_, err := stdinWrite.Write(payload)
		written <- errors.Join(err, stdinWrite.Close())
	}()
	select {
	case err := <-written:
		if err != nil {
			_ = cmd.Process.Kill()
			t.Fatalf("write payload: %v", err)
		}
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		t.FailNow()
	}

	if err := cmd.Wait(); err != nil {
		t.Fatalf("wrapper exit: %v (stderr %q)", err, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
	data, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatal(err)
	}
	count, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	if count != len(payload) {
		t.Fatalf("second command consumed %d bytes, want %d", count, len(payload))
	}
	if len(payload) <= 16<<20 {
		t.Fatalf("payload %d does not exceed 16 MiB", len(payload))
	}
}

func TestNativeDispatchArgvEmptyPreCommitSucceedsSilently(t *testing.T) {
	binary := buildTestBinary(t)
	dir := nativeRepository(t)
	if err := os.WriteFile(filepath.Join(dir, "outflow.yaml"), []byte("version: 1\nhooks:\n  pre-commit: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runInstalledHook(t, binary, dir, "pre-commit", nil, "unused", "--flag")
	if code != cli.ExitOK || len(stdout) != 0 || len(stderr) != 0 {
		t.Fatalf("exit = %d stdout = %q stderr = %q, want a silent successful empty hook", code, stdout, stderr)
	}
}

// TestGitInvokedInstalledWrapperEmptyPreCommitSucceedsSilently runs real Git
// commits through an installed wrapper in a disposable repository. A negative
// control first proves Git invokes the wrapper before the empty hook succeeds.
func TestGitInvokedInstalledWrapperEmptyPreCommitSucceedsSilently(t *testing.T) {
	binary := buildTestBinary(t)
	dir := nativeRepository(t)
	gitCommand(t, dir, "config", "core.hooksPath", "fixture-hooks")
	configPath := filepath.Join(dir, "outflow.yaml")
	if err := os.WriteFile(configPath, []byte("version: 1\nhooks:\n  pre-commit: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(t.Context(), binary, "--cwd", dir, "hooks", "install", "pre-commit").CombinedOutput(); err != nil {
		t.Fatalf("install fixture hook: %v: %s", err, output)
	}
	hookPath := filepath.Join(dir, "fixture-hooks", "pre-commit")
	info, err := os.Stat(hookPath)
	if err != nil {
		t.Fatalf("stat installed hook %s: %v", hookPath, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("installed hook %s is not executable", hookPath)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitCommand(t, dir, "add", "--", "a.txt")
	t.Setenv("OUTFLOW_SKIP_HOOKS", "0")
	if err := os.WriteFile(configPath, []byte("version: 1\nhooks: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	commit := func(message string) (bytes.Buffer, bytes.Buffer, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", "-C", dir,
			"-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "-c", "commit.gpgSign=false",
			"commit", "--quiet", "-m", message)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		return stdout, stderr, err
	}

	negativeOut, negativeErr, err := commit("negative control")
	if err == nil {
		t.Fatalf("unconfigured hook commit succeeded: stdout %q stderr %q", negativeOut.String(), negativeErr.String())
	}
	if !strings.Contains(negativeErr.String(), "not configured") {
		t.Fatalf("negative control stderr = %q, want installed wrapper refusal", negativeErr.String())
	}
	if head := exec.CommandContext(t.Context(), "git", "-C", dir, "rev-parse", "--verify", "HEAD"); head.Run() == nil {
		t.Fatal("negative control created a commit")
	}

	if err := os.WriteFile(configPath, []byte("version: 1\nhooks:\n  pre-commit: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := commit("empty hook")
	if err != nil {
		t.Fatalf("git commit through installed wrapper: %v (stdout %q stderr %q)", err, stdout.String(), stderr.String())
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("stdout = %q stderr = %q, want no wrapper output", stdout.String(), stderr.String())
	}
	gitCommand(t, dir, "rev-parse", "--verify", "HEAD")
}

func TestNativeHookSkipEnvironment(t *testing.T) {
	binary := buildTestBinary(t)
	helper := os.Args[0]
	dir := nativeRepository(t)
	marker := filepath.Join(t.TempDir(), "skip.marker")
	writeNativeConfig(t, dir, map[string][][]string{
		"pre-commit": {nativeHelperCommand(helper, "marker", marker)},
	})
	cmd := exec.CommandContext(t.Context(), binary, "--", "hooks", "run", "pre-commit")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), nativeHelperEnv+"=1", "OUTFLOW_SKIP_HOOKS=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("skip exit: %v (stderr %q)", err, stderr.String())
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("stdout = %q, stderr = %q, want empty", stdout.String(), stderr.String())
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("skipped hook ran: %v", err)
	}
}

func TestWindowsInstalledHookPathWithSpaces(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("real Git for Windows runtime test is only available on Windows")
	}
	base := t.TempDir()
	binary := filepath.Join(base, "Outflow Program Files", "outflow.exe")
	if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
		t.Fatal(err)
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, output)
	}
	repo := filepath.Join(base, "Repo With Spaces")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitCommand(t, repo, "init", "--quiet")
	gitCommand(t, repo, "config", "user.name", "Fixture")
	gitCommand(t, repo, "config", "user.email", "fixture@example.test")
	gitCommand(t, repo, "config", "commit.gpgSign", "false")
	helper := os.Args[0]

	directRecord := filepath.Join(base, "record dir", "wrapper.json")
	if err := os.MkdirAll(filepath.Dir(directRecord), 0o755); err != nil {
		t.Fatal(err)
	}
	writeNativeConfig(t, repo, map[string][][]string{
		"commit-msg": {nativeHelperCommand(helper, "record", directRecord, "{args}")},
	})
	install := exec.CommandContext(t.Context(), binary, "--cwd", repo, "hooks", "install", "commit-msg")
	install.Env = append(os.Environ(), "OUTFLOW_SKIP_HOOKS=0")
	if output, err := install.CombinedOutput(); err != nil {
		t.Fatalf("hooks install: %v\n%s", err, output)
	}

	wrapper := filepath.Join(repo, ".git", "hooks", "commit-msg")
	t.Run("direct bundled shell wrapper argv streams and exit", func(t *testing.T) {
		shell := gitForWindowsShell(t)
		writeNativeConfig(t, repo, map[string][][]string{
			"commit-msg": {nativeHelperCommand(helper, "record", directRecord, "{args}")},
		})
		direct := exec.CommandContext(t.Context(), shell, filepath.ToSlash(wrapper), "has space", "semi;colon")
		direct.Dir = repo
		direct.Env = append(os.Environ(), nativeHelperEnv+"=1", "OUTFLOW_SKIP_HOOKS=0")
		var directOut, directErr bytes.Buffer
		direct.Stdout, direct.Stderr = &directOut, &directErr
		runErr := direct.Run()
		exitCode := 0
		if exit, ok := runErr.(*exec.ExitError); ok {
			exitCode = exit.ExitCode()
		} else if runErr != nil {
			t.Fatalf("direct wrapper: %v (stdout %q stderr %q)", runErr, directOut.Bytes(), directErr.Bytes())
		}
		if exitCode != 47 {
			t.Fatalf("wrapper exit = %d, want 47 (stderr %q)", exitCode, directErr.String())
		}
		if !bytes.Equal(directOut.Bytes(), nativeStdout) {
			t.Fatalf("wrapper stdout = %q, want %q", directOut.Bytes(), nativeStdout)
		}
		if !bytes.Equal(directErr.Bytes(), nativeStderr) {
			t.Fatalf("wrapper stderr = %q, want %q", directErr.Bytes(), nativeStderr)
		}
		var directRecordValue nativeRecord
		if err := json.Unmarshal(mustReadFile(t, directRecord), &directRecordValue); err != nil {
			t.Fatal(err)
		}
		if strings.Join(directRecordValue.Args, "\x00") != "has space\x00semi;colon" {
			t.Fatalf("wrapper argv = %q, want two separate arguments", directRecordValue.Args)
		}
	})

	t.Run("git invoked hook from spaced paths", func(t *testing.T) {
		commitRecord := filepath.Join(base, "git-record.json")
		writeNativeConfig(t, repo, map[string][][]string{
			"commit-msg": {nativeHelperCommand(helper, "record", commitRecord, "{args}")},
		})
		if err := os.WriteFile(filepath.Join(repo, "out.txt"), []byte("base\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitCommand(t, repo, "add", "out.txt")
		commit := exec.CommandContext(t.Context(), "git", "-C", repo, "commit", "-m", "with spaces")
		commit.Env = append(os.Environ(), nativeHelperEnv+"=1", "OUTFLOW_SKIP_HOOKS=0")
		var commitOut, commitErr bytes.Buffer
		commit.Stdout, commit.Stderr = &commitOut, &commitErr
		runErr := commit.Run()
		if runErr == nil {
			t.Fatalf("commit succeeded despite failing hook: stdout %q stderr %q", commitOut.Bytes(), commitErr.Bytes())
		}
		exitCode := 0
		if exit, ok := runErr.(*exec.ExitError); ok {
			exitCode = exit.ExitCode()
		} else {
			t.Fatalf("git commit: %v", runErr)
		}
		if exitCode != 1 {
			t.Fatalf("git commit exit = %d, want 1 for a failing commit-msg hook (stderr %q)", exitCode, commitErr.String())
		}
		if !bytes.Contains(commitErr.Bytes(), nativeStdout) {
			t.Fatalf("git commit stderr = %q, want redirected child stdout %q", commitErr.Bytes(), nativeStdout)
		}
		if !bytes.Contains(commitErr.Bytes(), nativeStderr) {
			t.Fatalf("git commit stderr = %q, want forwarded child stderr %q", commitErr.Bytes(), nativeStderr)
		}
		var commitRecordValue nativeRecord
		if err := json.Unmarshal(mustReadFile(t, commitRecord), &commitRecordValue); err != nil {
			t.Fatal(err)
		}
		if len(commitRecordValue.Args) != 1 {
			t.Fatalf("Git hook argv = %q, want one message path", commitRecordValue.Args)
		}
		messageArg := commitRecordValue.Args[0]
		if filepath.Base(messageArg) != "COMMIT_EDITMSG" {
			t.Fatalf("Git hook message argument = %q, want COMMIT_EDITMSG suffix", messageArg)
		}
		messagePath := messageArg
		if !filepath.IsAbs(messagePath) {
			if commitRecordValue.CWD == "" {
				t.Fatal("Git hook recorded an empty working directory for a relative message path")
			}
			messagePath = filepath.Join(commitRecordValue.CWD, messagePath)
		}
		if !strings.Contains(commitRecordValue.CWD, "Repo With Spaces") || !strings.Contains(filepath.Clean(messagePath), "Repo With Spaces") {
			t.Fatalf("Git hook cwd = %q, resolved message path = %q, want paths under the spaced repository", commitRecordValue.CWD, messagePath)
		}
	})
}

// gitForWindowsShell locates the shell bundled with Git for Windows so the
// wrapper can be executed directly even when sh is absent from the caller's PATH.
func gitForWindowsShell(t *testing.T) string {
	t.Helper()
	var roots []string
	if output, err := exec.CommandContext(t.Context(), "git", "--exec-path").Output(); err == nil {
		execPath := filepath.Clean(filepath.FromSlash(strings.TrimSpace(string(output))))
		if execPath != "" && execPath != "." {
			roots = append(roots, execPath)
		}
	}
	if git, err := exec.LookPath("git"); err == nil {
		if resolved, err := filepath.EvalSymlinks(git); err == nil {
			git = resolved
		}
		roots = append(roots, filepath.Dir(git))
	}
	seen := make(map[string]struct{})
	for _, root := range roots {
		dir := root
		for i := 0; i < 6; i++ {
			for _, rel := range []string{"bin/sh.exe", "usr/bin/sh.exe"} {
				candidate := filepath.Join(dir, filepath.FromSlash(rel))
				if _, ok := seen[candidate]; ok {
					continue
				}
				seen[candidate] = struct{}{}
				if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
					return candidate
				}
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	if shell, err := exec.LookPath("sh"); err == nil {
		return shell
	}
	t.Fatal("could not locate the Git for Windows bundled shell near the git executable")
	return ""
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

var nonLocalHookNames = []string{
	"pre-receive",
	"update",
	"post-receive",
	"post-update",
	"push-to-checkout",
	"proc-receive",
	"fsmonitor-watchman",
	"p4-changelist",
	"p4-prepare-changelist",
	"p4-post-changelist",
	"p4-pre-submit",
}

func TestNativeHookRejectsNonLocalHookNames(t *testing.T) {
	binary := buildTestBinary(t)
	helper := os.Args[0]
	for _, name := range nonLocalHookNames {
		t.Run(name+"/wrapper entry", func(t *testing.T) {
			dir := nativeRepository(t)
			writeNativeConfig(t, dir, map[string][][]string{"pre-commit": {}})
			code, stdout, stderr := runInstalledHook(t, binary, dir, name, nil)
			if code != 2 || len(stdout) != 0 || len(stderr) == 0 {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
			}
		})

		t.Run(name+"/cli install", func(t *testing.T) {
			code, stdout, stderr := runBinary(t, binary, t.TempDir(), "hooks", "install", name)
			if code != 2 || len(stdout) != 0 || len(stderr) == 0 {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
			}
		})

		t.Run(name+"/configuration", func(t *testing.T) {
			dir := nativeRepository(t)
			marker := filepath.Join(t.TempDir(), "rejected.marker")
			writeNativeConfig(t, dir, map[string][][]string{
				name:         {nativeHelperCommand(helper, "marker", marker)},
				"pre-commit": {},
			})
			code, stdout, stderr := runInstalledHook(t, binary, dir, "pre-commit", nil)
			if code != 2 || len(stdout) != 0 || len(stderr) == 0 {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rejected command ran: %v", err)
			}
		})
	}
}

func nativeHelperCommand(helper string, args ...string) []string {
	return append([]string{helper, "-test.run=TestNativeHookHelper", "--"}, args...)
}

func nativeRepository(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	return dir
}

func writeNativeConfig(t *testing.T, dir string, hooks map[string][][]string) {
	t.Helper()
	data, err := json.Marshal(struct {
		Version int                   `json:"version"`
		Hooks   map[string][][]string `json:"hooks"`
	}{Version: 1, Hooks: hooks})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "outflow.yaml"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func runInstalledHook(t *testing.T, binary, dir, name string, stdin []byte, args ...string) (int, []byte, []byte) {
	t.Helper()
	argv := append([]string{"--", "hooks", "run", name}, args...)
	cmd := exec.CommandContext(context.Background(), binary, argv...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), nativeHelperEnv+"=1", nativeSentinelEnv+"="+nativeSentinelValue, "OUTFLOW_SKIP_HOOKS=0")
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if exitErr, ok := err.(*exec.ExitError); ok {
		return exitErr.ExitCode(), stdout.Bytes(), stderr.Bytes()
	}
	if err != nil {
		t.Fatal(err)
	}
	return 0, stdout.Bytes(), stderr.Bytes()
}

const (
	lockHeldEnvelope         = "{\"schema_version\":1,\"error\":{\"kind\":\"lock_held\",\"message\":\"lock held\"}}\n"
	recoveryRequiredEnvelope = "{\"schema_version\":1,\"error\":{\"kind\":\"recovery_required\",\"message\":\"recovery required\"}}\n"
	usageEnvelope            = "{\"schema_version\":1,\"error\":{\"kind\":\"usage\",\"message\":\"invalid command usage\"}}\n"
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

func assertLockContentionResult(t *testing.T, code int, stdout, stderr string, pid int, command, envelope string) {
	t.Helper()
	if code != cli.ExitLock {
		t.Fatalf("exit = %d, want %d (stdout=%q stderr=%q)", code, cli.ExitLock, stdout, stderr)
	}
	if stdout != envelope {
		t.Fatalf("stdout = %q, want %q", stdout, envelope)
	}
	for _, part := range []string{"pid=" + strconv.Itoa(pid), "command=\"" + command + "\"", "started_at=", "hostname="} {
		if !strings.Contains(stderr, part) {
			t.Fatalf("stderr = %q, want holder detail %q", stderr, part)
		}
	}
}

func TestCLIContentionLockJSON(t *testing.T) {
	binary := buildTestBinary(t)
	t.Run("hooks registry lock", func(t *testing.T) {
		dir := t.TempDir()
		gitCommand(t, dir, "init", "--quiet")
		lockPath := gitPathIn(t, dir, ".outflow/.lock")
		if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
			t.Fatal(err)
		}
		holder := holdTestLock(t, lockPath, "outflow hooks")
		code, stdout, stderr := runBinary(t, binary, dir, "--json", "hooks", "status")
		assertLockContentionResult(t, code, stdout, stderr, holder.pid, "outflow hooks", lockHeldEnvelope)
	})
	t.Run("transaction lock", func(t *testing.T) {
		dir := t.TempDir()
		gitCommand(t, dir, "init", "--quiet")
		writeBinaryFile(t, dir, "a.txt", "a\n")
		gitCommand(t, dir, "add", "--", "a.txt")
		writeBinaryFile(t, dir, "a.txt", "unstaged\n")
		writeRunOnStagedConfig(t, dir, "[[git, --version]]")
		indexPath := gitPathIn(t, dir, "index")
		indexBefore, err := os.ReadFile(indexPath)
		if err != nil {
			t.Fatal(err)
		}
		worktree := filepath.Join(dir, "a.txt")
		worktreeBefore, err := os.ReadFile(worktree)
		if err != nil {
			t.Fatal(err)
		}
		journal := gitPathIn(t, dir, ".outflow/run-on-staged/journal.json")
		lockPath := gitPathIn(t, dir, ".outflow/run-on-staged/.lock")
		if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
			t.Fatal(err)
		}
		holder := holdTestLock(t, lockPath, "outflow run-on-staged")
		code, stdout, stderr := runBinary(t, binary, dir, "--json", "run-on-staged")
		assertLockContentionResult(t, code, stdout, stderr, holder.pid, "outflow run-on-staged", lockHeldEnvelope)
		if data, err := os.ReadFile(indexPath); err != nil || !bytes.Equal(data, indexBefore) {
			t.Fatalf("index changed under contention: %q %v", data, err)
		}
		if data, err := os.ReadFile(worktree); err != nil || !bytes.Equal(data, worktreeBefore) {
			t.Fatalf("worktree changed under contention: %q %v", data, err)
		}
		if _, err := os.Lstat(journal); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("journal was created under contention: %v", err)
		}
	})
	t.Run("malformed holder metadata", func(t *testing.T) {
		dir := t.TempDir()
		gitCommand(t, dir, "init", "--quiet")
		lockPath := gitPathIn(t, dir, ".outflow/.lock")
		if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
			t.Fatal(err)
		}
		holdTestLock(t, lockPath, "outflow hooks", lockHolderTestEnv+"_CORRUPT=not-json")
		code, stdout, stderr := runBinary(t, binary, dir, "--json", "hooks", "status")
		if code != cli.ExitLock || stdout != lockHeldEnvelope {
			t.Fatalf("exit = %d stdout = %q stderr = %q", code, stdout, stderr)
		}
		if !strings.Contains(stderr, "lock is held") || strings.Contains(stderr, "pid=") {
			t.Fatalf("stderr = %q, want the held-lock fallback without invented metadata", stderr)
		}
	})
}

func TestRecoveryLockContentionJSON(t *testing.T) {
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	writeBinaryFile(t, dir, "a.txt", "base\n")
	gitCommand(t, dir, "add", "--", "a.txt")
	writeBinaryFile(t, dir, "a.txt", "unstaged\n")
	repo, err := gitx.Discover(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := txn.Begin(t.Context(), repo, "contended")
	if err != nil {
		t.Fatal(err)
	}
	if err := transaction.Close(); err != nil {
		t.Fatal(err)
	}
	indexPath := gitPathIn(t, dir, "index")
	indexBefore, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(dir, "a.txt")
	worktreeBefore, err := os.ReadFile(worktree)
	if err != nil {
		t.Fatal(err)
	}
	journal := gitPathIn(t, dir, ".outflow/run-on-staged/journal.json")
	before, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	lockPath := gitPathIn(t, dir, ".outflow/run-on-staged/.lock")
	holder := holdTestLock(t, lockPath, "outflow run-on-staged")
	binary := buildTestBinary(t)
	code, stdout, stderr := runBinary(t, binary, dir, "--json", "run-on-staged", "recover")
	assertLockContentionResult(t, code, stdout, stderr, holder.pid, "outflow run-on-staged", lockHeldEnvelope)
	if strings.Contains(strings.ToLower(stdout), "recovery required") {
		t.Fatalf("JSON recovery stdout = %q, reported misleading recovery wording", stdout)
	}
	code, stdout, stderr = runBinary(t, binary, dir, "run-on-staged", "recover")
	if code != cli.ExitLock || stdout != "" {
		t.Fatalf("human recovery exit = %d stdout = %q stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "lock is held") || !strings.Contains(stderr, "pid="+strconv.Itoa(holder.pid)) {
		t.Fatalf("human recovery stderr = %q, want holder diagnostics", stderr)
	}
	if strings.Contains(strings.ToLower(stderr), "recovery required") || strings.Contains(stderr, "Transaction ") {
		t.Fatalf("human recovery stderr = %q, reported misleading recovery wording", stderr)
	}
	if data, err := os.ReadFile(indexPath); err != nil || !bytes.Equal(data, indexBefore) {
		t.Fatalf("index changed under contention: %q %v", data, err)
	}
	if data, err := os.ReadFile(worktree); err != nil || !bytes.Equal(data, worktreeBefore) {
		t.Fatalf("worktree changed under contention: %q %v", data, err)
	}
	if data, err := os.ReadFile(journal); err != nil || !bytes.Equal(data, before) {
		t.Fatalf("journal changed under contention: %q %v", data, err)
	}
}

func TestCLIContrastExitCodes(t *testing.T) {
	binary := buildTestBinary(t)
	t.Run("active Git index lock exits recovery", func(t *testing.T) {
		dir := t.TempDir()
		gitCommand(t, dir, "init", "--quiet")
		writeBinaryFile(t, dir, "a.txt", "a\n")
		gitCommand(t, dir, "add", "--", "a.txt")
		writeRunOnStagedConfig(t, dir, "[[git, --version]]")
		if err := os.WriteFile(gitPathIn(t, dir, "index.lock"), []byte("git writer"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := runBinary(t, binary, dir, "--json", "run-on-staged")
		if code != cli.ExitRecovery || stdout != recoveryRequiredEnvelope || !strings.Contains(stderr, "Git index lock") {
			t.Fatalf("exit = %d stdout = %q stderr = %q", code, stdout, stderr)
		}
	})
	t.Run("unsafe journal exits recovery", func(t *testing.T) {
		dir := t.TempDir()
		gitCommand(t, dir, "init", "--quiet")
		writeBinaryFile(t, dir, "a.txt", "a\n")
		gitCommand(t, dir, "add", "--", "a.txt")
		writeRunOnStagedConfig(t, dir, "[[git, --version]]")
		journal := gitPathIn(t, dir, ".outflow/run-on-staged/journal.json")
		if err := os.MkdirAll(filepath.Dir(journal), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(journal, []byte("{\"schema_version\":1}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := runBinary(t, binary, dir, "--json", "run-on-staged")
		if code != cli.ExitRecovery || stdout != recoveryRequiredEnvelope || !strings.Contains(stderr, "active journal") {
			t.Fatalf("exit = %d stdout = %q stderr = %q", code, stdout, stderr)
		}
	})
	t.Run("invalid configuration exits usage", func(t *testing.T) {
		dir := t.TempDir()
		gitCommand(t, dir, "init", "--quiet")
		if err := os.WriteFile(filepath.Join(dir, "outflow.yaml"), []byte("version: 1\nrun-on-staged:\n  tasks:\n    - name: bad\n      include: [\"[\"]\n      commands: [[tool]]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := runBinary(t, binary, dir, "--json", "--dry-run", "run-on-staged")
		if code != cli.ExitUsage || stdout != usageEnvelope || stderr == "" {
			t.Fatalf("exit = %d stdout = %q stderr = %q", code, stdout, stderr)
		}
	})
	t.Run("ordinary hook failure stays stream-only", func(t *testing.T) {
		dir := t.TempDir()
		gitCommand(t, dir, "init", "--quiet")
		writeHookConfig(t, dir, "    - [git, nonexistent-outflow-hook-test-command]\n")
		code, stdout, stderr := runBinary(t, binary, dir, "--json", "hooks", "run", "pre-commit")
		if code != cli.ExitError || stdout != "" || !strings.Contains(stderr, "command exited with status") {
			t.Fatalf("exit = %d stdout = %q stderr = %q", code, stdout, stderr)
		}
	})
}

func TestBinaryInitNestedUnifiedAndDryRun(t *testing.T) {
	binary := buildTestBinary(t)
	dir := t.TempDir()
	gitCommand(t, dir, "init", "--quiet")
	target := filepath.Join("nested", "outelier.yaml")
	absTarget := filepath.Join(dir, target)

	code, stdout, stderr := runBinary(t, binary, dir, "--json", "--dry-run", "--config", target, "init")
	if code != cli.ExitOK || stderr != "" {
		t.Fatalf("dry-run init = %d %q %q", code, stdout, stderr)
	}
	var dryRun struct {
		SchemaVersion int    `json:"schema_version"`
		Path          string `json:"path"`
	}
	if err := json.Unmarshal([]byte(stdout), &dryRun); err != nil {
		t.Fatalf("dry-run init output = %q: %v", stdout, err)
	}
	if dryRun.SchemaVersion != 1 || dryRun.Path != absTarget {
		t.Fatalf("dry-run init = %#v, want path %q", dryRun, absTarget)
	}
	if _, err := os.Stat(filepath.Join(dir, "nested")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run init created nested parents: %v", err)
	}

	code, stdout, stderr = runBinary(t, binary, dir, "--config", target, "init")
	if code != cli.ExitOK || stdout != "" || !strings.Contains(stderr, "created "+absTarget) {
		t.Fatalf("init = %d %q %q", code, stdout, stderr)
	}
	data, err := os.ReadFile(absTarget)
	if err != nil {
		t.Fatal(err)
	}
	if want := wrappedStarter(config.Starter()); string(data) != want {
		t.Fatalf("nested unified starter = %q, want %q", data, want)
	}
	code, stdout, stderr = runBinary(t, binary, dir, "--config", target, "config", "validate")
	if code != cli.ExitOK || stdout != "" || !strings.Contains(stderr, "configuration valid") {
		t.Fatalf("validate nested unified starter = %d %q %q", code, stdout, stderr)
	}

	for _, name := range []string{"outelier.yaml", "out.yaml"} {
		t.Run("existing unified "+name+" is not overwritten", func(t *testing.T) {
			repo := t.TempDir()
			gitCommand(t, repo, "init", "--quiet")
			path := filepath.Join(repo, name)
			original := []byte("other: value\n")
			if err := os.WriteFile(path, original, 0o640); err != nil {
				t.Fatal(err)
			}
			code, stdout, stderr := runBinary(t, binary, repo, "--config", name, "init")
			if code != cli.ExitError || stdout != "" || stderr == "" {
				t.Fatalf("init over existing %s = %d %q %q", name, code, stdout, stderr)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, original) {
				t.Fatalf("existing %s changed: %q, want %q", name, after, original)
			}
		})
	}
}

func wrappedStarter(starter []byte) string {
	var builder strings.Builder
	builder.WriteString("outflow:\n")
	for _, line := range strings.SplitAfter(string(starter), "\n") {
		if len(line) != 0 {
			builder.WriteString("  ")
			builder.WriteString(line)
		}
	}
	return builder.String()
}

func TestBinaryDoctorJSONFailureEnvelope(t *testing.T) {
	binary := buildTestBinary(t)
	const operational = "{\"schema_version\":1,\"error\":{\"kind\":\"operational\",\"message\":\"command failed\"}}\n"
	t.Run("missing config", func(t *testing.T) {
		dir := t.TempDir()
		gitCommand(t, dir, "init", "--quiet")
		code, stdout, stderr := runBinary(t, binary, dir, "--json", "doctor")
		if code != cli.ExitError || stdout != operational {
			t.Fatalf("doctor = %d %q %q", code, stdout, stderr)
		}
		if strings.Contains(stdout, "checks") || !strings.Contains(stderr, "doctor found failing checks") {
			t.Fatalf("doctor stderr = %q", stderr)
		}
	})
	t.Run("hooks path is not a directory", func(t *testing.T) {
		dir := t.TempDir()
		gitCommand(t, dir, "init", "--quiet")
		if err := os.WriteFile(filepath.Join(dir, "hooks-file"), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
		runBinaryConfig := "version: 1\n"
		if err := os.WriteFile(filepath.Join(dir, "outflow.yaml"), []byte(runBinaryConfig), 0o600); err != nil {
			t.Fatal(err)
		}
		gitCommand(t, dir, "config", "core.hooksPath", "hooks-file")
		code, stdout, stderr := runBinary(t, binary, dir, "--json", "doctor")
		if code != cli.ExitError || stdout != operational {
			t.Fatalf("doctor = %d %q %q", code, stdout, stderr)
		}
		if strings.Contains(stdout, "checks") || !strings.Contains(stderr, "doctor found failing checks") {
			t.Fatalf("doctor stderr = %q", stderr)
		}
	})
}

func TestCoreJSONBoundaryFixedErrorEnvelopes(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code int
		want string
	}{
		{"operational", errors.New("boom"), cli.ExitError, `{"schema_version":1,"error":{"kind":"operational","message":"command failed"}}` + "\n"},
		{"usage", &cli.UsageError{Err: errors.New("bad usage")}, cli.ExitUsage, usageEnvelope},
		{"recovery", &cli.RecoveryError{Err: errors.New("recovery required")}, cli.ExitRecovery, recoveryRequiredEnvelope},
		{"lock", errors.Join(lockx.ErrHeld, errors.New("held")), cli.ExitLock, lockHeldEnvelope},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := cli.Run(context.Background(), []string{"--json", "run-on-staged"}, cli.Streams{Out: &out, Err: &errOut}, summaryApp{err: tc.err})
			if code != tc.code || out.String() != tc.want || errOut.Len() == 0 {
				t.Fatalf("envelope = exit %d stdout %q stderr %q, want exit %d stdout %q", code, out.String(), errOut.String(), tc.code, tc.want)
			}
		})
	}
}

func TestBinaryJSONErrorsBeforeResult(t *testing.T) {
	dir := t.TempDir()
	binary := buildTestBinary(t)
	for _, tc := range []struct {
		name string
		args []string
		code int
		want string
	}{
		{"malformed global flag", []string{"--cwd", "--json"}, cli.ExitUsage, ""},
		{"invalid working directory", []string{"--json", "--cwd", filepath.Join(dir, "missing"), "run-on-staged"}, cli.ExitUsage, `{"schema_version":1,"error":{"kind":"usage","message":"invalid command usage"}}` + "\n"},
		{"repository discovery", []string{"run-on-staged", "recover", "--json"}, cli.ExitError, `{"schema_version":1,"error":{"kind":"operational","message":"command failed"}}` + "\n"},
		{"end of global flags", []string{"--", "--json"}, cli.ExitUsage, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runBinary(t, binary, dir, tc.args...)
			if code != tc.code || stdout != tc.want || stderr == "" {
				t.Fatalf("exit=%d stdout=%q stderr=%q; want exit=%d stdout=%q", code, stdout, stderr, tc.code, tc.want)
			}
		})
	}
}
