package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/outelier/core/cli"
	"github.com/outelier/core/gitx"
	"github.com/outelier/core/lockx"
	"github.com/outelier/outflow/internal/config"
	"github.com/outelier/outflow/internal/hooks"
	"github.com/outelier/outflow/internal/testgit"
)

func TestNewIdentifiesOutflow(t *testing.T) {
	a := New("1.2.3")
	if a.Name() != "outflow" || a.Version() != "1.2.3" || a.ConfigStem() != "outflow" {
		t.Fatalf("app identity = %q %q %q", a.Name(), a.Version(), a.ConfigStem())
	}
	if len(a.StarterConfig()) == 0 || !bytes.Contains(a.StarterConfig(), []byte("#")) {
		t.Fatalf("starter is not commented: %q", a.StarterConfig())
	}
}

func TestOutflowAppImplementsUsagePolicy(t *testing.T) {
	policy, ok := New("devel").(cli.UsagePolicy)
	if !ok {
		t.Fatal("New(\"devel\") does not implement cli.UsagePolicy")
	}
	const want = "Usage: outflow [global flags] <command> [args]"
	if got := policy.Usage(); got != want {
		t.Fatalf("Usage() = %q, want %q", got, want)
	}
}

func TestOutflowAppImplementsJSONStreamPolicy(t *testing.T) {
	policy, ok := New("devel").(cli.JSONStreamPolicy)
	if !ok {
		t.Fatal("New(\"devel\") does not implement cli.JSONStreamPolicy")
	}
	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"hooks run", []string{"hooks", "run"}, true},
		{"hooks run with name", []string{"hooks", "run", "pre-commit"}, true},
		{"hooks status", []string{"hooks", "status"}, false},
		{"run-on-staged", []string{"run-on-staged"}, false},
		{"init", []string{"init"}, false},
		{"doctor", []string{"doctor"}, false},
		{"config validate", []string{"config", "validate"}, false},
		{"empty args", nil, false},
		{"hooks only", []string{"hooks"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := policy.JSONStreamOnly(cli.Invocation{Args: tc.args}); got != tc.want {
				t.Fatalf("JSONStreamOnly(%q) = %t, want %t", tc.args, got, tc.want)
			}
		})
	}
}

func TestOutflowConfigDiscoveryStageFailures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		selected string
	}{
		{
			name:     "non-mapping selected section is a resolution failure",
			selected: "outflow: super-secret-token\n",
		},
		{
			name:     "unknown field in selected mapping is a decode failure",
			selected: "outflow:\n  version: 1\n  secret_extra: super-secret-token\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeRepoFile(t, dir, "outelier.yaml", tc.selected)
			writeRepoFile(t, dir, "out.yaml", "outflow:\n  version: 1\n")

			result := runCLI(t, dir, "", "--json", "config", "validate")
			if result.code != cli.ExitUsage {
				t.Fatalf("exit = %d, want %d (stdout=%q stderr=%q)", result.code, cli.ExitUsage, result.out, result.err)
			}
			if result.out != usageEnvelope {
				t.Fatalf("stdout = %q, want %q", result.out, usageEnvelope)
			}
			if result.err != "configuration error\n" {
				t.Fatalf("stderr = %q, want the redacted configuration error", result.err)
			}
			if strings.Contains(result.out+result.err, "super-secret-token") {
				t.Fatal("discovery failure disclosed the configuration value")
			}
		})
	}
}

func TestRunRejectsUnknownProductCommand(t *testing.T) {
	err := New("devel").Run(context.Background(), cli.Invocation{Args: []string{"unknown"}})
	var usage *cli.UsageError
	if !errors.As(err, &usage) {
		t.Fatalf("error = %T %v, want *cli.UsageError", err, err)
	}
}

func TestHooksRejectsMissingArgumentsAndUnknownCommand(t *testing.T) {
	for _, args := range [][]string{{}, {"hooks"}, {"hooks", "unknown"}} {
		err := New("devel").Run(context.Background(), cli.Invocation{Args: args})
		var usage *cli.UsageError
		if !errors.As(err, &usage) {
			t.Fatalf("args %q error = %T %v, want *cli.UsageError", args, err, err)
		}
	}
}

func TestHooksPostCommitRequiresRepository(t *testing.T) {
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	code := cli.Run(context.Background(), []string{"--cwd", dir, "hooks", "install", "post-commit"}, cli.Streams{Out: &out, Err: &errOut}, New("devel"))
	if code != cli.ExitError {
		t.Fatalf("exit = %d, want %d; stderr=%q", code, cli.ExitError, errOut.String())
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q", out.String())
	}
}

func TestHooksStatusDryRunIsUnsupportedBeforeRepositoryLookup(t *testing.T) {
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	code := cli.Run(context.Background(), []string{"--cwd", dir, "--dry-run", "hooks", "status"}, cli.Streams{Out: &out, Err: &errOut}, New("devel"))
	if code != cli.ExitUsage {
		t.Fatalf("exit = %d, want %d; stderr=%q", code, cli.ExitUsage, errOut.String())
	}
}

func TestHooksStatusNoRepositoryIsOperationalFailure(t *testing.T) {
	dir := t.TempDir()
	result := runCLI(t, dir, "", "hooks", "status")
	if result.code != cli.ExitError {
		t.Fatalf("status exit = %d, want %d (%s)", result.code, cli.ExitError, result.err)
	}
}

func TestHooksStatusJSONUsesExactEmptyEnvelope(t *testing.T) {
	dir := initRepository(t)
	var out, errOut bytes.Buffer
	code := cli.Run(context.Background(), []string{"--cwd", dir, "--json", "hooks", "status"}, cli.Streams{Out: &out, Err: &errOut}, New("devel"))
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want %d; stderr=%q", code, cli.ExitOK, errOut.String())
	}
	if out.String() != "{\"schema_version\":1,\"hooks\":[]}\n" {
		t.Fatalf("stdout = %q", out.String())
	}
}

func TestHooksLifecycleJSONIsSortedAndExact(t *testing.T) {
	dir, configPath := configuredRepository(t)
	install := runCLI(t, dir, configPath, "--json", "hooks", "install", "pre-push", "pre-commit")
	if install.code != cli.ExitOK {
		t.Fatalf("install exit = %d, stderr=%q", install.code, install.err)
	}
	if install.out != "{\"schema_version\":1,\"hooks\":[{\"name\":\"pre-commit\",\"state\":\"owned\",\"owned\":true,\"drifted\":false,\"configured\":true,\"internal\":false},{\"name\":\"pre-push\",\"state\":\"owned\",\"owned\":true,\"drifted\":false,\"configured\":true,\"internal\":false}]}\n" {
		t.Fatalf("install JSON = %q", install.out)
	}
	status := runCLI(t, dir, "", "--json", "hooks", "status")
	if status.code != cli.ExitOK || status.out != install.out {
		t.Fatalf("status = %d %q, want %d %q", status.code, status.out, cli.ExitOK, install.out)
	}
	uninstall := runCLI(t, dir, configPath, "--json", "hooks", "uninstall", "pre-push", "pre-commit")
	if uninstall.code != cli.ExitOK {
		t.Fatalf("uninstall exit = %d, stderr=%q", uninstall.code, uninstall.err)
	}
	if uninstall.out != "{\"schema_version\":1,\"hooks\":[{\"name\":\"pre-commit\",\"state\":\"absent\",\"owned\":false,\"drifted\":false,\"configured\":false,\"internal\":false},{\"name\":\"pre-push\",\"state\":\"absent\",\"owned\":false,\"drifted\":false,\"configured\":false,\"internal\":false}]}\n" {
		t.Fatalf("uninstall JSON = %q", uninstall.out)
	}
}

func TestHooksPostCommitUsesOrdinaryCLIPath(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  post-commit: [[tool]]\n")
	install := runCLI(t, dir, configPath, "--json", "hooks", "install", "post-commit")
	if install.code != cli.ExitOK || !strings.Contains(install.out, `"name":"post-commit"`) {
		t.Fatalf("post-commit install = %d %q (%s)", install.code, install.out, install.err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "hooks", "post-commit")); err != nil {
		t.Fatal(err)
	}
	status := runCLI(t, dir, "", "--json", "hooks", "status")
	if status.code != cli.ExitOK || status.out != install.out {
		t.Fatalf("status missed the installed post-commit = %d %q (%s)", status.code, status.out, status.err)
	}

	uninstall := runCLI(t, dir, configPath, "--json", "hooks", "uninstall", "post-commit")
	if uninstall.code != cli.ExitOK || !strings.Contains(uninstall.out, `"state":"absent"`) {
		t.Fatalf("post-commit uninstall = %d %q (%s)", uninstall.code, uninstall.out, uninstall.err)
	}
}

func TestHooksStatusRejectsExtraArguments(t *testing.T) {
	dir := t.TempDir()
	result := runCLI(t, dir, "", "hooks", "status", "--companion", "post-commit")
	if result.code != cli.ExitUsage {
		t.Fatalf("status companion flag exit = %d, want %d (%s)", result.code, cli.ExitUsage, result.err)
	}
}

func TestHooksMutationNoRepositoryIsOperationalFailure(t *testing.T) {
	dir := t.TempDir()
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit: [[tool]]\n")
	for _, args := range [][]string{
		{"--dry-run", "hooks", "install", "pre-commit"},
		{"hooks", "install", "pre-commit"},
	} {
		result := runCLI(t, dir, configPath, args...)
		if result.code != cli.ExitError {
			t.Fatalf("args %q exit = %d, want %d (%s)", args, result.code, cli.ExitError, result.err)
		}
	}
}

func TestDryRunOutputModesInProcess(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks: {}\n")
	var jsonOut, jsonErr bytes.Buffer
	jsonCode := cli.Run(context.Background(), []string{"--cwd", dir, "--config", configPath, "--dry-run", "--json", "hooks", "install"}, cli.Streams{Out: &jsonOut, Err: &jsonErr}, New("devel"))
	if jsonCode != cli.ExitOK || jsonOut.String() != "{\"schema_version\":1,\"action\":\"install\",\"hooks\":[],\"dry_run\":true}\n" {
		t.Fatalf("JSON dry-run = %d out=%q err=%q", jsonCode, jsonOut.String(), jsonErr.String())
	}
	var quietOut, quietErr bytes.Buffer
	quietCode := cli.Run(context.Background(), []string{"--cwd", dir, "--config", configPath, "--quiet", "--dry-run", "hooks", "install"}, cli.Streams{Out: &quietOut, Err: &quietErr}, New("devel"))
	if quietCode != cli.ExitOK || quietOut.Len() != 0 || quietErr.Len() != 0 {
		t.Fatalf("quiet dry-run = %d out=%q err=%q", quietCode, quietOut.String(), quietErr.String())
	}
}

func TestHooksEmptyMutationJSONUsesEmptyArray(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks: {}\n")
	result := runCLI(t, dir, configPath, "--json", "hooks", "install")
	want := "{\"schema_version\":1,\"hooks\":[]}\n"
	if result.code != cli.ExitOK || result.out != want {
		t.Fatalf("empty install = %d %q (%s), want %q", result.code, result.out, result.err, want)
	}
}

func TestRealCLITextAndQuietOutput(t *testing.T) {
	dir, configPath := configuredRepository(t)
	text := runRealCLI(t, dir, configPath, "hooks", "install", "pre-commit")
	if text.code != cli.ExitOK || text.out != "" || text.err != "pre-commit: owned\n" {
		t.Fatalf("text install = %d out=%q err=%q", text.code, text.out, text.err)
	}
	quiet := runRealCLI(t, dir, configPath, "--quiet", "hooks", "status")
	if quiet.code != cli.ExitOK || quiet.out != "" || quiet.err != "" {
		t.Fatalf("quiet status = %d out=%q err=%q", quiet.code, quiet.out, quiet.err)
	}
}

func TestRealCLIDryRunEmptyJSONUsesEmptyArray(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks: {}\n")
	result := runRealCLI(t, dir, configPath, "--dry-run", "--json", "hooks", "install")
	if result.code != cli.ExitOK || result.out != "{\"schema_version\":1,\"action\":\"install\",\"hooks\":[],\"dry_run\":true}\n" {
		t.Fatalf("dry-run empty JSON = %d %q (%s)", result.code, result.out, result.err)
	}
	quiet := runRealCLI(t, dir, configPath, "--quiet", "--dry-run", "hooks", "install")
	if quiet.code != cli.ExitOK || quiet.out != "" || quiet.err != "" {
		t.Fatalf("quiet dry-run = %d out=%q err=%q", quiet.code, quiet.out, quiet.err)
	}
}

func TestHooksStatusStoreFailureIsOperational(t *testing.T) {
	dir := initRepository(t)
	if err := os.MkdirAll(filepath.Join(dir, ".git", ".outflow"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", ".outflow", "hooks.json"), []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := New("devel").Run(context.Background(), cli.Invocation{CWD: dir, Args: []string{"hooks", "status"}})
	if err == nil {
		t.Fatal("status unexpectedly succeeded with an invalid registry")
	}
	t.Logf("status failure: %v", err)
}

func TestRealCLIStatusJSONAndOperationalExit(t *testing.T) {
	dir, configPath := configuredRepository(t)
	install := runRealCLI(t, dir, configPath, "--json", "hooks", "install", "pre-push", "pre-commit")
	if install.code != cli.ExitOK {
		t.Fatalf("real install exit = %d, stderr=%q", install.code, install.err)
	}
	status := runRealCLI(t, dir, "", "--json", "hooks", "status")
	want := "{\"schema_version\":1,\"hooks\":[{\"name\":\"pre-commit\",\"state\":\"owned\",\"owned\":true,\"drifted\":false,\"configured\":true,\"internal\":false},{\"name\":\"pre-push\",\"state\":\"owned\",\"owned\":true,\"drifted\":false,\"configured\":true,\"internal\":false}]}\n"
	if status.code != cli.ExitOK || status.out != want {
		t.Fatalf("real status = %d %q (%s), want %q", status.code, status.out, status.err, want)
	}
	hookPath := filepath.Join(dir, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hookPath, []byte("modified\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	drift := runRealCLI(t, dir, configPath, "hooks", "uninstall", "pre-commit")
	if drift.code != cli.ExitError {
		t.Fatalf("real drift exit = %d, want %d (%s)", drift.code, cli.ExitError, drift.err)
	}
}

func TestRealCLIContentionExit(t *testing.T) {
	dir := initRepository(t)
	repo, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo.GitDir, ".outflow"), 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := lockx.Acquire(filepath.Join(repo.GitDir, ".outflow", ".lock"), "outflow hooks")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()
	result := runRealCLI(t, dir, "", "hooks", "status")
	if result.code != cli.ExitLock {
		t.Fatalf("real contention exit = %d, want %d (%s)", result.code, cli.ExitLock, result.err)
	}
	if !strings.Contains(result.err, "lock is held") || !strings.Contains(result.err, "pid=") {
		t.Fatalf("stderr = %q, want holder diagnostics", result.err)
	}
}

func TestHooksMutationSurfacesExecutableFailure(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  post-commit: [[tool]]\n")
	a := New("devel").(*App)
	a.executable = func() (string, error) { return "", errors.New("executable unavailable") }
	err := a.Run(context.Background(), cli.Invocation{CWD: dir, ConfigPath: configPath, Args: []string{"hooks", "install", "post-commit"}})
	if err == nil || !strings.Contains(err.Error(), "executable unavailable") {
		t.Fatalf("error = %v, want executable failure", err)
	}
}

func TestHooksPostCommitMutationFailuresAreOperational(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  post-commit: [[tool]]\n")
	missing := runCLI(t, dir, configPath, "hooks", "uninstall", "post-commit")
	if missing.code != cli.ExitError {
		t.Fatalf("missing post-commit exit = %d, want %d (%s)", missing.code, cli.ExitError, missing.err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "hooks", "post-commit"), []byte("foreign\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	foreign := runCLI(t, dir, configPath, "hooks", "install", "post-commit")
	if foreign.code != cli.ExitError {
		t.Fatalf("foreign post-commit exit = %d, want %d (%s)", foreign.code, cli.ExitError, foreign.err)
	}
}

func TestWriteStatusesSurfacesStreamFailure(t *testing.T) {
	failure := errors.New("stream failed")
	for _, inv := range []cli.Invocation{
		{JSON: true, Streams: cli.Streams{Out: failingWriter{err: failure}}},
		{Streams: cli.Streams{Err: failingWriter{err: failure}}},
	} {
		if err := writeStatuses(inv, []hooks.Status{{Name: "pre-commit", State: "owned"}}); !errors.Is(err, failure) {
			t.Fatalf("writeStatuses error = %v, want %v", err, failure)
		}
	}
	if err := writeDryRun(cli.Invocation{JSON: true, Streams: cli.Streams{Out: failingWriter{err: failure}}}, "install", nil); !errors.Is(err, failure) {
		t.Fatalf("writeDryRun JSON error = %v, want %v", err, failure)
	}
	if err := writeDryRun(cli.Invocation{Streams: cli.Streams{Out: failingWriter{err: failure}}}, "install", []string{"pre-commit"}); !errors.Is(err, failure) {
		t.Fatalf("writeDryRun text error = %v, want %v", err, failure)
	}
}

func TestHooksStatusFiltersUnrelatedHooksWithoutConfig(t *testing.T) {
	dir, configPath := configuredRepository(t)
	if result := runCLI(t, dir, configPath, "hooks", "install", "pre-commit"); result.code != cli.ExitOK {
		t.Fatalf("install = %d (%s)", result.code, result.err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "hooks", "not-a-git-hook"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	status := runCLI(t, dir, "", "--json", "hooks", "status")
	want := "{\"schema_version\":1,\"hooks\":[{\"name\":\"pre-commit\",\"state\":\"owned\",\"owned\":true,\"drifted\":false,\"configured\":true,\"internal\":false}]}\n"
	if status.code != cli.ExitOK || status.out != want {
		t.Fatalf("status = %d %q (%s), want %q", status.code, status.out, status.err, want)
	}
}

func TestHooksMapsForeignAndDriftToOperationalExit(t *testing.T) {
	dir, configPath := configuredRepository(t)
	hookPath := filepath.Join(dir, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\nforeign\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	foreign := runCLI(t, dir, configPath, "hooks", "install", "pre-commit")
	if foreign.code != cli.ExitError {
		t.Fatalf("foreign exit = %d, want %d (%s)", foreign.code, cli.ExitError, foreign.err)
	}
	if err := os.Remove(hookPath); err != nil {
		t.Fatal(err)
	}
	if result := runCLI(t, dir, configPath, "hooks", "install", "pre-commit"); result.code != cli.ExitOK {
		t.Fatalf("install after foreign removal = %d (%s)", result.code, result.err)
	}
	if err := os.WriteFile(hookPath, []byte("modified\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	drift := runCLI(t, dir, configPath, "hooks", "uninstall", "pre-commit")
	if drift.code != cli.ExitError {
		t.Fatalf("drift exit = %d, want %d (%s)", drift.code, cli.ExitError, drift.err)
	}
}

func TestHooksMapsConfigAndMissingKeyToUsage(t *testing.T) {
	dir := initRepository(t)
	missing := runCLI(t, dir, filepath.Join(dir, "missing.yaml"), "hooks", "install", "pre-commit")
	if missing.code != cli.ExitUsage || strings.Contains(missing.err, "open ") {
		t.Fatalf("missing config = %d %q", missing.code, missing.err)
	}
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-push: [[tool]]\n")
	unknown := runCLI(t, dir, configPath, "hooks", "install", "pre-commit")
	if unknown.code != cli.ExitUsage {
		t.Fatalf("missing configured key = %d, want %d (%s)", unknown.code, cli.ExitUsage, unknown.err)
	}
}

func TestHooksHeldLeaseIsLockForStatusAndDryRunDoesNotProbe(t *testing.T) {
	dir, configPath := configuredRepository(t)
	repo, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo.GitDir, ".outflow"), 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := lockx.Acquire(filepath.Join(repo.GitDir, ".outflow", ".lock"), "outflow hooks")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()
	status := runCLI(t, dir, "", "hooks", "status")
	if status.code != cli.ExitLock {
		t.Fatalf("held status exit = %d, want %d (%s)", status.code, cli.ExitLock, status.err)
	}
	if !strings.Contains(status.err, "pid=") || !strings.Contains(status.err, `command="outflow hooks"`) {
		t.Fatalf("held status stderr = %q, want holder diagnostics", status.err)
	}
	dryRun := runCLI(t, dir, configPath, "--dry-run", "hooks", "install", "pre-commit")
	if dryRun.code != cli.ExitOK {
		t.Fatalf("held dry-run exit = %d, want %d (%s)", dryRun.code, cli.ExitOK, dryRun.err)
	}
}

func TestHooksDryRunJSONSortedHookNames(t *testing.T) {
	dir := initRepository(t)
	configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit:\n    - [outflow, run-on-staged]\n  pre-push: [[tool]]\n  commit-msg: [[tool]]\n")
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{
			name: "explicit install adds cleanup in sorted order",
			args: []string{"--json", "--dry-run", "hooks", "install", "pre-push", "pre-commit", "pre-push"},
			want: "{\"schema_version\":1,\"action\":\"install\",\"hooks\":[\"post-commit\",\"pre-commit\",\"pre-push\"],\"dry_run\":true}\n",
		},
		{
			name: "unnamed install reports sorted configured names",
			args: []string{"--json", "--dry-run", "hooks", "install"},
			want: "{\"schema_version\":1,\"action\":\"install\",\"hooks\":[\"commit-msg\",\"post-commit\",\"pre-commit\",\"pre-push\"],\"dry_run\":true}\n",
		},
		{
			name: "explicit uninstall reports sorted names",
			args: []string{"--json", "--dry-run", "hooks", "uninstall", "pre-push", "pre-commit", "pre-push"},
			want: "{\"schema_version\":1,\"action\":\"uninstall\",\"hooks\":[\"pre-commit\",\"pre-push\"],\"dry_run\":true}\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := runCLI(t, dir, configPath, tc.args...)
			if result.code != cli.ExitOK || result.out != tc.want || result.err != "" {
				t.Fatalf("result = %d %q %q, want %q", result.code, result.out, result.err, tc.want)
			}
		})
	}
	for _, name := range []string{"pre-commit", "pre-push", "post-commit"} {
		if _, err := os.Stat(filepath.Join(dir, ".git", "hooks", name)); !os.IsNotExist(err) {
			t.Fatalf("dry run created hook %s: %v", name, err)
		}
	}
}

func TestHooksInstallDryRunDoesNotWriteAndReportsSortedNames(t *testing.T) {
	dir := initRepository(t)
	configPath := writeStarter(t, dir)
	if err := os.WriteFile(configPath, []byte("version: 1\nhooks:\n  pre-commit: [[tool]]\n  pre-push: [[tool]]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, dir)
	var out, errOut bytes.Buffer
	code := cli.Run(context.Background(), []string{"--cwd", dir, "--config", configPath, "--dry-run", "hooks", "install", "pre-push", "pre-commit", "pre-push"}, cli.Streams{Out: &out, Err: &errOut}, New("devel"))
	if code != cli.ExitOK {
		t.Fatalf("exit = %d, want %d; stderr=%q", code, cli.ExitOK, errOut.String())
	}
	if got := out.String(); got != "dry-run: install hooks: pre-commit, pre-push (does not inspect or claim file ownership)\n" {
		t.Fatalf("stdout = %q", got)
	}
	if after := snapshot(t, dir); !bytes.Equal(before, after) {
		t.Fatal("dry-run mutated repository or configuration")
	}
}

func TestValidateConfigDecodesAlreadyResolvedSection(t *testing.T) {
	if err := New("devel").ValidateConfig([]byte("version: 1\n"), t.TempDir()); err != nil {
		t.Fatal(err)
	}
}

func nestedConfigRepository(t *testing.T) (string, string) {
	t.Helper()
	root := initRepository(t)
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "shared"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := writeConfigAt(t, filepath.Join(root, "sub", "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: task\n      include: [\"**/*\"]\n      cwd: shared\n      commands: [[tool]]\nhooks:\n  pre-commit: [[true]]\n")
	return root, path
}

func TestValidateConfigUsesGitRootInsideRepository(t *testing.T) {
	root, _ := nestedConfigRepository(t)
	section := []byte("version: 1\nrun-on-staged:\n  tasks:\n    - name: task\n      include: [\"**/*\"]\n      cwd: shared\n      commands: [[tool]]\n")
	if err := New("devel").ValidateConfig(section, filepath.Join(root, "sub")); err != nil {
		t.Fatalf("nested config validate = %v", err)
	}
	standalone := t.TempDir()
	if err := New("devel").ValidateConfig([]byte("version: 1\nrun-on-staged:\n  tasks:\n    - name: task\n      include: [\"**/*\"]\n      cwd: shared\n      commands: [[tool]]\n"), standalone); err != nil {
		t.Fatalf("standalone config validate = %v", err)
	}
}

func TestNestedDoctorAndHookCommandsUseGitRootConfig(t *testing.T) {
	root, _ := nestedConfigRepository(t)
	sub := filepath.Join(root, "sub")
	doctor := runCLI(t, sub, "", "--json", "doctor")
	if doctor.code != cli.ExitOK || !strings.Contains(doctor.out, `"name":"config","status":"pass"`) {
		t.Fatalf("nested doctor = %d %q %q", doctor.code, doctor.out, doctor.err)
	}
	dryRun := runCLI(t, sub, "", "--dry-run", "hooks", "install")
	if dryRun.code != cli.ExitOK {
		t.Fatalf("nested hook dry-run = %d %q", dryRun.code, dryRun.err)
	}
	hookRun := runCLI(t, sub, "", "hooks", "run", "pre-commit")
	if hookRun.code != cli.ExitOK {
		t.Fatalf("nested hook run = %d %q", hookRun.code, hookRun.err)
	}
}

func TestDoctorNoRepository(t *testing.T) {
	report, err := New("devel").Doctor(context.Background(), cli.Invocation{CWD: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Checks) != 1 || report.Checks[0].Status != "fail" || report.Checks[0].Name != "git" {
		t.Fatalf("report = %#v", report)
	}
}

func TestDoctorMissingConfig(t *testing.T) {
	dir := initRepository(t)
	report, err := New("devel").Doctor(context.Background(), cli.Invocation{CWD: dir})
	if err != nil {
		t.Fatal(err)
	}
	if check := checkNamed(t, report, "config"); check.Status != "fail" || check.Detail != "configuration unavailable" {
		t.Fatalf("config check = %#v", check)
	}
	if check := checkNamed(t, report, "hooks"); check.Status != "pass" {
		t.Fatalf("hooks check = %#v", check)
	}
}

func TestDoctorHookPortalsAreReadOnly(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*testing.T, string)
		status    string
		detail    string
	}{
		{
			name: "missing hooks directory",
			configure: func(t *testing.T, dir string) {
				runGit(t, dir, "config", "core.hooksPath", "missing-hooks")
			},
			status: "pass",
		},
		{
			name: "regular file as hooks path",
			configure: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "hooks-file"), []byte("fixture"), 0o644); err != nil {
					t.Fatal(err)
				}
				runGit(t, dir, "config", "core.hooksPath", "hooks-file")
			},
			status: "fail",
			detail: "hooks path is not a directory",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := initRepository(t)
			writeStarter(t, dir)
			tc.configure(t, dir)
			before := snapshot(t, dir)

			report, err := New("devel").Doctor(context.Background(), cli.Invocation{CWD: dir})
			if err != nil {
				t.Fatal(err)
			}
			check := checkNamed(t, report, "hooks")
			if check.Status != tc.status || check.Detail != tc.detail {
				t.Fatalf("hooks check = %#v", check)
			}
			if after := snapshot(t, dir); !bytes.Equal(before, after) {
				t.Fatal("doctor mutated fixture")
			}
		})
	}
}

func TestDoctorHookPathStatAndNoOwnershipInference(t *testing.T) {
	t.Run("follows symlink to directory and rejects symlink to file", func(t *testing.T) {
		dir := initRepository(t)
		writeStarter(t, dir)
		if err := os.Mkdir(filepath.Join(dir, "real-hooks"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real-hooks", filepath.Join(dir, "hook-link")); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		runGit(t, dir, "config", "core.hooksPath", "hook-link")
		report, err := New("devel").Doctor(context.Background(), cli.Invocation{CWD: dir})
		if err != nil {
			t.Fatal(err)
		}
		if check := checkNamed(t, report, "hooks"); check.Status != "pass" {
			t.Fatalf("symlinked directory hooks check = %#v", check)
		}

		if err := os.WriteFile(filepath.Join(dir, "hook-target"), []byte("fixture"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("hook-target", filepath.Join(dir, "file-link")); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		runGit(t, dir, "config", "core.hooksPath", "file-link")
		report, err = New("devel").Doctor(context.Background(), cli.Invocation{CWD: dir})
		if err != nil {
			t.Fatal(err)
		}
		if check := checkNamed(t, report, "hooks"); check.Status != "fail" || check.Detail != "hooks path is not a directory" {
			t.Fatalf("symlinked file hooks check = %#v", check)
		}
	})

	t.Run("fails on inaccessible hooks path", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows does not enforce POSIX directory permissions")
		}
		dir := initRepository(t)
		writeStarter(t, dir)
		parent := filepath.Join(dir, "locked")
		if err := os.MkdirAll(filepath.Join(parent, "hooks"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(parent, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
		if _, err := os.Stat(filepath.Join(parent, "hooks")); err == nil {
			t.Skip("process can still stat through a directory without permissions")
		}
		a := New("devel").(*App)
		a.hooksPath = func(context.Context, gitx.Repository) ([]byte, error) {
			return []byte(filepath.Join(parent, "hooks")), nil
		}
		report, err := a.Doctor(context.Background(), cli.Invocation{CWD: dir})
		if err != nil {
			t.Fatal(err)
		}
		if check := checkNamed(t, report, "hooks"); check.Status != "fail" || check.Detail != "hooks path is inaccessible" {
			t.Fatalf("inaccessible hooks check = %#v", check)
		}
	})

	t.Run("fails when hooks path stat returns a non-not-exist error", func(t *testing.T) {
		dir := initRepository(t)
		writeStarter(t, dir)
		invalidPath := filepath.Join(dir, "invalid\x00hooks")
		if _, err := os.Stat(invalidPath); err == nil {
			t.Fatalf("os.Stat(%q) unexpectedly succeeded", invalidPath)
		} else if os.IsNotExist(err) || errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("os.Stat(%q) error = %v, want a non-not-exist error", invalidPath, err)
		}
		a := New("devel").(*App)
		a.hooksPath = func(context.Context, gitx.Repository) ([]byte, error) {
			return []byte(invalidPath), nil
		}
		report, err := a.Doctor(context.Background(), cli.Invocation{CWD: dir})
		if err != nil {
			t.Fatal(err)
		}
		if check := checkNamed(t, report, "hooks"); check.Status != "fail" || check.Detail != "hooks path is inaccessible" {
			t.Fatalf("invalid hooks check = %#v", check)
		}
	})

	t.Run("ignores wrapper ownership and registry validity", func(t *testing.T) {
		dir := initRepository(t)
		writeStarter(t, dir)
		hooksDir := filepath.Join(dir, ".git", "hooks")
		if err := os.MkdirAll(hooksDir, 0o755); err != nil {
			t.Fatal(err)
		}
		foreign := []byte("#!/bin/sh\nforeign\n")
		if err := os.WriteFile(filepath.Join(hooksDir, "pre-commit"), foreign, 0o755); err != nil {
			t.Fatal(err)
		}
		registryDir := filepath.Join(dir, ".git", ".outflow")
		if err := os.MkdirAll(registryDir, 0o700); err != nil {
			t.Fatal(err)
		}
		registryPath := filepath.Join(registryDir, "hooks.json")
		registry := []byte("not json\n")
		if err := os.WriteFile(registryPath, registry, 0o600); err != nil {
			t.Fatal(err)
		}
		result := runCLI(t, dir, "", "--json", "doctor")
		if result.code != cli.ExitOK || !strings.Contains(result.out, `"name":"hooks","status":"pass"`) {
			t.Fatalf("doctor = %d %q %q", result.code, result.out, result.err)
		}
		assertUnchanged(t, filepath.Join(hooksDir, "pre-commit"), foreign, true)
		assertUnchanged(t, registryPath, registry, true)
	})
}

func TestDoctorHookQueryFailureUsesSafeDiagnostic(t *testing.T) {
	dir := initRepository(t)
	writeStarter(t, dir)
	a := New("devel").(*App)
	a.hooksPath = func(context.Context, gitx.Repository) ([]byte, error) {
		return nil, errors.New("secret hook query failure")
	}

	report, err := a.Doctor(context.Background(), cli.Invocation{CWD: dir})
	if err != nil {
		t.Fatal(err)
	}
	check := checkNamed(t, report, "hooks")
	if check.Status != "fail" || check.Detail != "hooks path unavailable" || strings.Contains(check.Detail, "secret") {
		t.Fatalf("hooks check = %#v", check)
	}
}

func TestDoctorIsReadOnlyAndFindsEffectiveHooks(t *testing.T) {
	dir := initRepository(t)
	configPath := writeStarter(t, dir)
	before := snapshot(t, dir)

	report, err := New("devel").Doctor(context.Background(), cli.Invocation{CWD: dir, ConfigPath: configPath})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Checks) != 3 {
		t.Fatalf("checks = %d, want 3", len(report.Checks))
	}
	for _, check := range report.Checks {
		if check.Status != "pass" {
			t.Errorf("%s = %s (%s)", check.Name, check.Status, check.Detail)
		}
		if strings.Contains(check.Detail, "version:") || strings.Contains(check.Detail, "GIT_") {
			t.Errorf("check detail may expose config data: %q", check.Detail)
		}
	}
	if after := snapshot(t, dir); !bytes.Equal(before, after) {
		t.Fatal("doctor mutated repository or configuration")
	}
}

func initRepository(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := testgit.Init(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func configuredRepository(t *testing.T) (string, string) {
	dir := initRepository(t)
	return dir, writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit: [[tool]]\n  pre-push: [[tool]]\n")
}

func writeConfig(t *testing.T, dir, contents string) string {
	t.Helper()
	path := filepath.Join(dir, "outflow.yaml")
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAppSubprocess(t *testing.T) {
	if os.Getenv("OUTFLOW_APP_HELPER") != "1" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv("OUTFLOW_APP_ARGS")), &args); err != nil {
		os.Exit(cli.ExitUsage)
	}
	os.Exit(cli.Run(context.Background(), args, cli.Streams{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}, New("devel")))
}

func runRealCLI(t *testing.T, dir, configPath string, args ...string) struct {
	code int
	out  string
	err  string
} {
	t.Helper()
	argv := []string{"--cwd", dir}
	if configPath != "" {
		argv = append(argv, "--config", configPath)
	}
	argv = append(argv, args...)
	encoded, err := json.Marshal(argv)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestAppSubprocess")
	cmd.Env = append(os.Environ(), "OUTFLOW_APP_HELPER=1", "OUTFLOW_APP_ARGS="+string(encoded))
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err = cmd.Run()
	code := 0
	if exitErr, ok := err.(*exec.ExitError); ok {
		code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return struct {
		code int
		out  string
		err  string
	}{code, out.String(), errOut.String()}
}

func runCLI(t *testing.T, dir, configPath string, args ...string) struct {
	code int
	out  string
	err  string
} {
	t.Helper()
	argv := []string{"--cwd", dir}
	if configPath != "" {
		argv = append(argv, "--config", configPath)
	}
	argv = append(argv, args...)
	var out, errOut bytes.Buffer
	code := cli.Run(context.Background(), argv, cli.Streams{Out: &out, Err: &errOut}, New("devel"))
	return struct {
		code int
		out  string
		err  string
	}{code, out.String(), errOut.String()}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

const (
	lockHeldEnvelope         = "{\"schema_version\":1,\"error\":{\"kind\":\"lock_held\",\"message\":\"lock held\"}}\n"
	recoveryRequiredEnvelope = "{\"schema_version\":1,\"error\":{\"kind\":\"recovery_required\",\"message\":\"recovery required\"}}\n"
	usageEnvelope            = "{\"schema_version\":1,\"error\":{\"kind\":\"usage\",\"message\":\"invalid command usage\"}}\n"
	operationalEnvelope      = "{\"schema_version\":1,\"error\":{\"kind\":\"operational\",\"message\":\"command failed\"}}\n"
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

func runOutflowBinary(t *testing.T, binary, dir string, args ...string) (int, string, string) {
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
	binary := buildSelfBinary(t)
	t.Run("hooks registry lock", func(t *testing.T) {
		dir := initRepository(t)
		repo, err := gitx.Discover(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(repo.GitDir, ".outflow", ".lock")
		if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
			t.Fatal(err)
		}
		holder := holdTestLock(t, lockPath, "outflow hooks")
		code, stdout, stderr := runOutflowBinary(t, binary, dir, "--json", "hooks", "status")
		assertLockContentionResult(t, code, stdout, stderr, holder.pid, "outflow hooks", lockHeldEnvelope)
	})
	t.Run("transaction lock", func(t *testing.T) {
		dir := initRepository(t)
		writeRepoFile(t, dir, "a.txt", "a\n")
		runGit(t, dir, "add", "--", "a.txt")
		writeRepoFile(t, dir, "a.txt", "unstaged\n")
		configPath := writeConfigAt(t, filepath.Join(t.TempDir(), "outflow.yaml"), "version: 1\nrun-on-staged:\n  tasks:\n    - name: probe\n      include: [\"a.txt\"]\n      commands: [[git, --version]]\n")
		indexPath := repositoryGitPath(t, dir, "index")
		indexBefore, indexPresent, _ := readFileIfExists(t, indexPath)
		worktree := filepath.Join(dir, "a.txt")
		worktreeBefore, worktreePresent, _ := readFileIfExists(t, worktree)
		journal := repositoryGitPath(t, dir, ".outflow/run-on-staged/journal.json")
		journalBefore, journalPresent, _ := readFileIfExists(t, journal)
		lockPath := repositoryGitPath(t, dir, ".outflow/run-on-staged/.lock")
		if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
			t.Fatal(err)
		}
		holder := holdTestLock(t, lockPath, "outflow run-on-staged")
		code, stdout, stderr := runOutflowBinary(t, binary, dir, "--config", configPath, "--json", "run-on-staged")
		assertLockContentionResult(t, code, stdout, stderr, holder.pid, "outflow run-on-staged", lockHeldEnvelope)
		assertUnchanged(t, indexPath, indexBefore, indexPresent)
		assertUnchanged(t, worktree, worktreeBefore, worktreePresent)
		assertUnchanged(t, journal, journalBefore, journalPresent)
	})
	t.Run("malformed holder metadata", func(t *testing.T) {
		dir := initRepository(t)
		repo, err := gitx.Discover(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(repo.GitDir, ".outflow", ".lock")
		if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
			t.Fatal(err)
		}
		holdTestLock(t, lockPath, "outflow hooks", lockHolderTestEnv+"_CORRUPT=not-json")
		code, stdout, stderr := runOutflowBinary(t, binary, dir, "--json", "hooks", "status")
		if code != cli.ExitLock || stdout != lockHeldEnvelope {
			t.Fatalf("exit = %d stdout = %q stderr = %q", code, stdout, stderr)
		}
		if !strings.Contains(stderr, "lock is held") || strings.Contains(stderr, "pid=") {
			t.Fatalf("stderr = %q, want the held-lock fallback without invented metadata", stderr)
		}
	})
}

func writeStarter(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "outflow.yaml")
	if err := os.WriteFile(path, config.Starter(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	argv := append([]string{"-C", dir}, args...)
	if output, err := exec.Command("git", argv...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
}

func checkNamed(t *testing.T, report cli.Report, name string) cli.Check {
	t.Helper()
	for _, check := range report.Checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("missing %s check in %#v", name, report)
	return cli.Check{}
}

func snapshot(t *testing.T, dir string) []byte {
	t.Helper()
	var result bytes.Buffer
	for _, path := range []string{
		filepath.Join(dir, "outflow.yaml"),
		filepath.Join(dir, ".git", "HEAD"),
		filepath.Join(dir, ".git", "config"),
		filepath.Join(dir, ".git", "index"),
	} {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			result.WriteString("<missing>\x00")
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		result.Write(data)
		result.WriteByte(0)
	}
	return result.Bytes()
}

func repositoryGitPath(t *testing.T, dir, name string) string {
	t.Helper()
	output, err := exec.CommandContext(t.Context(), "git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-path", name).Output()
	if err != nil {
		t.Fatalf("git rev-parse --git-path %s: %v", name, err)
	}
	return filepath.Clean(strings.TrimRight(string(output), "\r\n"))
}

func TestSnapshotRepositoryResolvesLinkedWorktreeMetadata(t *testing.T) {
	mainRoot := initRepository(t)
	writeRepoFile(t, mainRoot, "tracked.txt", "base\n")
	runGit(t, mainRoot, "add", "--", "tracked.txt")
	runGit(t, mainRoot, "commit", "-m", "base")
	linkedRoot := filepath.Join(t.TempDir(), "linked")
	runGit(t, mainRoot, "worktree", "add", "--quiet", "-b", "snapshot-linked", linkedRoot)

	lockPath := repositoryGitPath(t, linkedRoot, ".outflow/run-on-staged/.lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := lockx.Acquire(lockPath, "outflow run-on-staged")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()

	snapshot := snapshotRepository(t, linkedRoot)
	if !bytes.Contains(snapshot, []byte(`"command":"outflow run-on-staged"`)) {
		t.Fatalf("snapshot missing linked transaction lock metadata: %q", snapshot)
	}
	rel, err := filepath.Rel(linkedRoot, lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(snapshot, []byte(rel)) {
		t.Fatalf("snapshot did not include linked metadata path %q: %q", rel, snapshot)
	}
}

func snapshotRepository(t *testing.T, dir string) []byte {
	t.Helper()
	var result bytes.Buffer
	for _, path := range []string{
		filepath.Join(dir, "outflow.yaml"),
		repositoryGitPath(t, dir, "HEAD"),
		repositoryGitPath(t, dir, "config"),
		repositoryGitPath(t, dir, "index"),
	} {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			result.WriteString("<missing>\x00")
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		result.Write(data)
		result.WriteByte(0)
	}
	outflow := repositoryGitPath(t, dir, ".outflow")
	locks := []string{
		filepath.Clean(repositoryGitPath(t, dir, ".outflow/.lock")),
		filepath.Clean(repositoryGitPath(t, dir, ".outflow/run-on-staged/.lock")),
	}
	for _, tree := range []string{repositoryGitPath(t, dir, "refs"), repositoryGitPath(t, dir, "hooks"), outflow} {
		err := filepath.WalkDir(tree, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				if os.IsNotExist(walkErr) {
					return nil
				}
				return walkErr
			}
			relative, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			result.WriteString(relative)
			result.WriteByte(0)
			if entry.IsDir() {
				return nil
			}
			var data []byte
			isLock := false
			for _, lock := range locks {
				if filepath.Clean(path) == lock {
					isLock = true
					break
				}
			}
			if isLock {
				data = readLockMetadataSnapshot(t, path)
			} else {
				data, err = os.ReadFile(path)
				if err != nil {
					return err
				}
			}
			result.Write(data)
			result.WriteByte(0)
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	return result.Bytes()
}

func writeConfigAt(t *testing.T, path, contents string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func repositoryRoot(t *testing.T, dir string) string {
	t.Helper()
	repository, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return repository.Root
}

func writeRepoFile(t *testing.T, dir, name, contents string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

const cleanupHooksConfig = `version: 1
hooks:
  pre-commit:
    - [outflow, run-on-staged]
  post-commit:
    - [tool]
run-on-staged:
  tasks:
    - name: format
      include: ["*.txt"]
      commands: [[tool]]
`

type hookStatusRow struct {
	Name       string `json:"name"`
	State      string `json:"state"`
	Owned      bool   `json:"owned"`
	Drifted    bool   `json:"drifted"`
	Configured bool   `json:"configured"`
	Internal   bool   `json:"internal"`
}

func decodeHookStatuses(t *testing.T, payload string) []hookStatusRow {
	t.Helper()
	var envelope struct {
		SchemaVersion int             `json:"schema_version"`
		Hooks         []hookStatusRow `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(payload), &envelope); err != nil {
		t.Fatalf("decode status %q: %v", payload, err)
	}
	if envelope.SchemaVersion != 1 {
		t.Fatalf("schema version = %d", envelope.SchemaVersion)
	}
	return envelope.Hooks
}

func hookStatus(t *testing.T, dir, configPath string) []hookStatusRow {
	t.Helper()
	result := runCLI(t, dir, configPath, "--json", "hooks", "status")
	if result.code != cli.ExitOK {
		t.Fatalf("status exit = %d (%s)", result.code, result.err)
	}
	return decodeHookStatuses(t, result.out)
}

func statusFor(rows []hookStatusRow, name string) (hookStatusRow, int) {
	count := 0
	var found hookStatusRow
	for _, row := range rows {
		if row.Name == name {
			found = row
			count++
		}
	}
	return found, count
}

func readFileIfExists(t *testing.T, path string) ([]byte, bool, os.FileInfo) {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return data, true, info
}

func assertUnchanged(t *testing.T, path string, want []byte, wantPresent bool) {
	t.Helper()
	got, present, _ := readFileIfExists(t, path)
	if present != wantPresent {
		t.Fatalf("%s presence = %v, want %v", path, present, wantPresent)
	}
	if wantPresent && !bytes.Equal(got, want) {
		t.Fatalf("%s bytes = %q, want %q", path, got, want)
	}
}

func installPreCommit(t *testing.T, dir, configPath string) {
	t.Helper()
	result := runCLI(t, dir, configPath, "hooks", "install", "pre-commit")
	if result.code != cli.ExitOK {
		t.Fatalf("install pre-commit exit = %d (%s)", result.code, result.err)
	}
}

func TestHookInstallBatchPreservesForeignPostCommit(t *testing.T) {
	t.Run("foreign post-commit", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		hooksDir := filepath.Join(dir, ".git", "hooks")
		if err := os.MkdirAll(hooksDir, 0o755); err != nil {
			t.Fatal(err)
		}
		foreignPath := filepath.Join(hooksDir, "post-commit")
		foreign := []byte("#!/bin/sh\nforeign post-commit\n")
		if err := os.WriteFile(foreignPath, foreign, 0o755); err != nil {
			t.Fatal(err)
		}
		indexPath := filepath.Join(dir, ".git", "index")
		indexBefore, indexPresent, indexInfo := readFileIfExists(t, indexPath)
		registryPath := filepath.Join(dir, ".git", ".outflow", "hooks.json")

		result := runCLI(t, dir, configPath, "hooks", "install", "pre-commit")
		if result.code != cli.ExitError {
			t.Fatalf("install exit = %d, want %d (%s)", result.code, cli.ExitError, result.err)
		}
		assertUnchanged(t, foreignPath, foreign, true)
		assertUnchanged(t, filepath.Join(hooksDir, "pre-commit"), nil, false)
		assertUnchanged(t, registryPath, nil, false)
		indexAfter, indexAfterPresent, indexAfterInfo := readFileIfExists(t, indexPath)
		if indexPresent != indexAfterPresent || !bytes.Equal(indexBefore, indexAfter) {
			t.Fatal("hook install changed the Git index")
		}
		if indexPresent && !os.SameFile(indexInfo, indexAfterInfo) {
			t.Fatal("hook install replaced the Git index")
		}
	})

	t.Run("drifted owned post-commit", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		if result := runCLI(t, dir, configPath, "hooks", "install", "post-commit"); result.code != cli.ExitOK {
			t.Fatalf("install post-commit exit = %d (%s)", result.code, result.err)
		}
		hooksDir := filepath.Join(dir, ".git", "hooks")
		postPath := filepath.Join(hooksDir, "post-commit")
		drifted := []byte("#!/bin/sh\nedited by hand\n")
		if err := os.WriteFile(postPath, drifted, 0o755); err != nil {
			t.Fatal(err)
		}
		registryPath := filepath.Join(dir, ".git", ".outflow", "hooks.json")
		registryBefore, _, _ := readFileIfExists(t, registryPath)

		result := runCLI(t, dir, configPath, "hooks", "install", "pre-commit")
		if result.code != cli.ExitError {
			t.Fatalf("install exit = %d, want %d (%s)", result.code, cli.ExitError, result.err)
		}
		assertUnchanged(t, postPath, drifted, true)
		assertUnchanged(t, filepath.Join(hooksDir, "pre-commit"), nil, false)
		assertUnchanged(t, registryPath, registryBefore, true)
	})

	t.Run("unrelated foreign post-commit without cleanup request", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit: [[tool]]\n")
		hooksDir := filepath.Join(dir, ".git", "hooks")
		if err := os.MkdirAll(hooksDir, 0o755); err != nil {
			t.Fatal(err)
		}
		foreignPath := filepath.Join(hooksDir, "post-commit")
		foreign := []byte("#!/bin/sh\nforeign post-commit\n")
		if err := os.WriteFile(foreignPath, foreign, 0o755); err != nil {
			t.Fatal(err)
		}

		result := runCLI(t, dir, configPath, "hooks", "install", "pre-commit")
		if result.code != cli.ExitOK {
			t.Fatalf("install exit = %d, want %d (%s)", result.code, cli.ExitOK, result.err)
		}
		assertUnchanged(t, foreignPath, foreign, true)
		pre, count := statusFor(hookStatus(t, dir, ""), "pre-commit")
		if count != 1 || !pre.Owned || !pre.Configured || pre.Internal {
			t.Fatalf("pre-commit = %#v", pre)
		}
		var registry hooks.Registry
		if err := json.Unmarshal(mustRead(t, filepath.Join(dir, ".git", ".outflow", "hooks.json")), &registry); err != nil {
			t.Fatal(err)
		}
		if _, recorded := registry.Hooks["post-commit"]; recorded {
			t.Fatalf("unrelated foreign post-commit was recorded: %#v", registry.Hooks)
		}
	})
}

func TestPreCommitDependencyGuards(t *testing.T) {
	setup := func(t *testing.T) (string, string, string, string) {
		t.Helper()
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		installPreCommit(t, dir, configPath)
		return dir, configPath, filepath.Join(dir, ".git", "hooks", "pre-commit"), filepath.Join(dir, ".git", "hooks", "post-commit")
	}

	t.Run("uninstall pre-commit refuses foreign recorded dependency", func(t *testing.T) {
		dir, _, prePath, postPath := setup(t)
		registryPath := filepath.Join(dir, ".git", ".outflow", "hooks.json")
		var registry hooks.Registry
		if err := json.Unmarshal(mustRead(t, registryPath), &registry); err != nil {
			t.Fatal(err)
		}
		record := registry.Hooks["post-commit"]
		record.HooksPath = filepath.Join(dir, "different-hooks")
		registry.Hooks["post-commit"] = record
		encoded, err := json.Marshal(registry)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(registryPath, append(encoded, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		registryBefore := mustRead(t, registryPath)
		preBefore := mustRead(t, prePath)
		postBefore := mustRead(t, postPath)

		result := runCLI(t, dir, "", "hooks", "uninstall", "pre-commit")
		if result.code != cli.ExitError || !strings.Contains(result.err, "foreign") {
			t.Fatalf("uninstall exit = %d, want %d with foreign refusal (%s)", result.code, cli.ExitError, result.err)
		}
		assertUnchanged(t, prePath, preBefore, true)
		assertUnchanged(t, postPath, postBefore, true)
		assertUnchanged(t, registryPath, registryBefore, true)
	})

	t.Run("uninstall pre-commit refuses drifted recorded dependency", func(t *testing.T) {
		dir, _, prePath, postPath := setup(t)
		registryPath := filepath.Join(dir, ".git", ".outflow", "hooks.json")
		drifted := []byte("#!/bin/sh\nedited dependency\n")
		if err := os.WriteFile(postPath, drifted, 0o755); err != nil {
			t.Fatal(err)
		}
		registryBefore := mustRead(t, registryPath)
		preBefore := mustRead(t, prePath)

		result := runCLI(t, dir, "", "hooks", "uninstall", "pre-commit")
		if result.code != cli.ExitError || !strings.Contains(result.err, "drifted") {
			t.Fatalf("uninstall exit = %d, want %d with drifted refusal (%s)", result.code, cli.ExitError, result.err)
		}
		assertUnchanged(t, prePath, preBefore, true)
		assertUnchanged(t, postPath, drifted, true)
		assertUnchanged(t, registryPath, registryBefore, true)
	})
}

func TestPostCommitHookRoles(t *testing.T) {
	t.Run("cleanup then configured commands", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		installPreCommit(t, dir, configPath)

		postPath := filepath.Join(dir, ".git", "hooks", "post-commit")
		wrapperAfterCleanup, present, _ := readFileIfExists(t, postPath)
		if !present {
			t.Fatal("pre-commit install did not add the cleanup wrapper")
		}
		rows := hookStatus(t, dir, "")
		if len(rows) != 2 {
			t.Fatalf("status rows = %#v, want exactly pre-commit and post-commit", rows)
		}
		post, count := statusFor(rows, "post-commit")
		if count != 1 || post.State != "owned" || !post.Owned || post.Configured || !post.Internal {
			t.Fatalf("cleanup post-commit = %#v", post)
		}
		pre, count := statusFor(rows, "pre-commit")
		if count != 1 || !pre.Owned || !pre.Configured || pre.Internal {
			t.Fatalf("pre-commit = %#v", pre)
		}

		registryPath := filepath.Join(dir, ".git", ".outflow", "hooks.json")
		registryBefore := mustRead(t, registryPath)

		if result := runCLI(t, dir, configPath, "hooks", "install", "post-commit"); result.code != cli.ExitOK {
			t.Fatalf("install post-commit exit = %d (%s)", result.code, result.err)
		}
		wrapperAfterInstall, _, _ := readFileIfExists(t, postPath)
		if !bytes.Equal(wrapperAfterCleanup, wrapperAfterInstall) {
			t.Fatal("enabling configured commands rewrote the post-commit wrapper")
		}
		var before, after struct {
			Hooks map[string]struct {
				SHA256      string `json:"sha256"`
				InstalledAt string `json:"installed_at"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(registryBefore, &before); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(mustRead(t, registryPath), &after); err != nil {
			t.Fatal(err)
		}
		if before.Hooks["post-commit"].InstalledAt != after.Hooks["post-commit"].InstalledAt || before.Hooks["post-commit"].SHA256 != after.Hooks["post-commit"].SHA256 {
			t.Fatal("enabling configured commands changed install identity")
		}
		post, _ = statusFor(hookStatus(t, dir, ""), "post-commit")
		if !post.Owned || !post.Configured || !post.Internal {
			t.Fatalf("configured cleanup post-commit = %#v", post)
		}

		if result := runCLI(t, dir, configPath, "hooks", "uninstall", "post-commit"); result.code != cli.ExitOK {
			t.Fatalf("uninstall post-commit exit = %d (%s)", result.code, result.err)
		}
		post, _ = statusFor(hookStatus(t, dir, ""), "post-commit")
		if !post.Owned || post.Configured || !post.Internal {
			t.Fatalf("cleanup-only post-commit = %#v", post)
		}
		assertUnchanged(t, postPath, wrapperAfterCleanup, true)
	})

	t.Run("configured then cleanup", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		if result := runCLI(t, dir, configPath, "hooks", "install", "post-commit"); result.code != cli.ExitOK {
			t.Fatalf("install post-commit exit = %d (%s)", result.code, result.err)
		}
		postPath := filepath.Join(dir, ".git", "hooks", "post-commit")
		before, _, _ := readFileIfExists(t, postPath)
		installPreCommit(t, dir, configPath)

		post, _ := statusFor(hookStatus(t, dir, ""), "post-commit")
		if !post.Owned || !post.Configured || !post.Internal {
			t.Fatalf("post-commit after pre-commit install = %#v", post)
		}
		assertUnchanged(t, postPath, before, true)

		if result := runCLI(t, dir, configPath, "hooks", "uninstall", "pre-commit"); result.code != cli.ExitOK {
			t.Fatalf("uninstall pre-commit exit = %d (%s)", result.code, result.err)
		}
		post, _ = statusFor(hookStatus(t, dir, ""), "post-commit")
		if !post.Owned || !post.Configured || post.Internal {
			t.Fatalf("post-commit after pre-commit uninstall = %#v", post)
		}
		assertUnchanged(t, postPath, before, true)
	})

	t.Run("named combined install retains recorded internal role", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		installPreCommit(t, dir, configPath)
		postPath := filepath.Join(dir, ".git", "hooks", "post-commit")
		before := mustRead(t, postPath)
		writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit: [[tool]]\n  post-commit: [[tool]]\n")

		result := runCLI(t, dir, configPath, "hooks", "install", "pre-commit", "post-commit")
		if result.code != cli.ExitOK {
			t.Fatalf("combined install exit = %d (%s)", result.code, result.err)
		}
		post, count := statusFor(hookStatus(t, dir, ""), "post-commit")
		if count != 1 || !post.Owned || !post.Configured || !post.Internal {
			t.Fatalf("combined install post-commit = %#v, want both roles retained", post)
		}
		assertUnchanged(t, postPath, before, true)
	})

	t.Run("unnamed combined install retains recorded internal role", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		installPreCommit(t, dir, configPath)
		postPath := filepath.Join(dir, ".git", "hooks", "post-commit")
		before := mustRead(t, postPath)
		writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit: [[tool]]\n  post-commit: [[tool]]\n")

		result := runCLI(t, dir, configPath, "hooks", "install")
		if result.code != cli.ExitOK {
			t.Fatalf("unnamed combined install exit = %d (%s)", result.code, result.err)
		}
		post, count := statusFor(hookStatus(t, dir, ""), "post-commit")
		if count != 1 || !post.Owned || !post.Configured || !post.Internal {
			t.Fatalf("unnamed combined install post-commit = %#v, want both roles retained", post)
		}
		assertUnchanged(t, postPath, before, true)
	})

	t.Run("unnamed pre-commit-only install drops recorded internal role", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		installPreCommit(t, dir, configPath)
		postPath := filepath.Join(dir, ".git", "hooks", "post-commit")
		if _, present, _ := readFileIfExists(t, postPath); !present {
			t.Fatal("cleanup wrapper was not installed")
		}
		writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit: [[tool]]\n")

		result := runCLI(t, dir, configPath, "hooks", "install")
		if result.code != cli.ExitOK {
			t.Fatalf("unnamed pre-commit install exit = %d (%s)", result.code, result.err)
		}
		assertUnchanged(t, postPath, nil, false)
		rows := hookStatus(t, dir, "")
		if len(rows) != 1 || rows[0].Name != "pre-commit" || rows[0].Internal {
			t.Fatalf("status after unnamed cleanup removal = %#v", rows)
		}
	})

	t.Run("reinstalling pre-commit without the run-on-staged command drops cleanup", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		installPreCommit(t, dir, configPath)
		if _, present, _ := readFileIfExists(t, filepath.Join(dir, ".git", "hooks", "post-commit")); !present {
			t.Fatal("cleanup wrapper was not installed")
		}

		writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit: [[tool]]\n")
		installPreCommit(t, dir, configPath)
		assertUnchanged(t, filepath.Join(dir, ".git", "hooks", "post-commit"), nil, false)
		rows := hookStatus(t, dir, "")
		if len(rows) != 1 || rows[0].Name != "pre-commit" {
			t.Fatalf("status after cleanup removal = %#v", rows)
		}
	})

	t.Run("plain pre-commit installs no cleanup role", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, "version: 1\nhooks:\n  pre-commit: [[tool]]\n")
		installPreCommit(t, dir, configPath)
		assertUnchanged(t, filepath.Join(dir, ".git", "hooks", "post-commit"), nil, false)
		rows := hookStatus(t, dir, "")
		if len(rows) != 1 || rows[0].Name != "pre-commit" || rows[0].Internal {
			t.Fatalf("plain pre-commit status = %#v", rows)
		}
	})

	t.Run("dry run reports the automatic cleanup target", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		result := runCLI(t, dir, configPath, "--dry-run", "--json", "hooks", "install", "pre-commit")
		if result.code != cli.ExitOK {
			t.Fatalf("dry run exit = %d (%s)", result.code, result.err)
		}
		var payload struct {
			Hooks []string `json:"hooks"`
		}
		if err := json.Unmarshal([]byte(result.out), &payload); err != nil {
			t.Fatal(err)
		}
		if strings.Join(payload.Hooks, ",") != "post-commit,pre-commit" {
			t.Fatalf("dry-run hooks = %#v", payload.Hooks)
		}
		assertUnchanged(t, filepath.Join(dir, ".git", "hooks", "pre-commit"), nil, false)
		assertUnchanged(t, filepath.Join(dir, ".git", "hooks", "post-commit"), nil, false)
	})

	t.Run("repeated and duplicate install is idempotent", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		result := runCLI(t, dir, configPath, "hooks", "install", "post-commit", "pre-commit", "post-commit")
		if result.code != cli.ExitOK {
			t.Fatalf("install exit = %d (%s)", result.code, result.err)
		}
		rows := hookStatus(t, dir, "")
		if len(rows) != 2 {
			t.Fatalf("status rows = %#v", rows)
		}
		_, count := statusFor(rows, "post-commit")
		if count != 1 {
			t.Fatalf("post-commit rows = %d", count)
		}
		if !sort.SliceIsSorted(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name }) {
			t.Fatalf("status rows are not sorted: %#v", rows)
		}
		postPath := filepath.Join(dir, ".git", "hooks", "post-commit")
		before, _, _ := readFileIfExists(t, postPath)
		if result := runCLI(t, dir, configPath, "hooks", "install", "post-commit"); result.code != cli.ExitOK {
			t.Fatalf("repeat install exit = %d (%s)", result.code, result.err)
		}
		assertUnchanged(t, postPath, before, true)
	})

	t.Run("uninstall without usable YAML", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		installPreCommit(t, dir, configPath)
		if err := os.Remove(configPath); err != nil {
			t.Fatal(err)
		}
		if result := runCLI(t, dir, "", "hooks", "uninstall"); result.code != cli.ExitOK {
			t.Fatalf("no-name uninstall without YAML exit = %d (%s)", result.code, result.err)
		}
		rows := hookStatus(t, dir, "")
		if len(rows) != 0 {
			t.Fatalf("status after uninstall = %#v", rows)
		}

		dir = initRepository(t)
		configPath = writeConfig(t, dir, cleanupHooksConfig)
		installPreCommit(t, dir, configPath)
		writeConfig(t, dir, "version: [\ninvalid\n")
		if result := runCLI(t, dir, configPath, "hooks", "uninstall", "post-commit"); result.code != cli.ExitOK {
			t.Fatalf("uninstall post-commit with invalid YAML exit = %d (%s)", result.code, result.err)
		}
	})

	t.Run("no-name uninstall never removes a foreign file", func(t *testing.T) {
		dir := initRepository(t)
		configPath := writeConfig(t, dir, cleanupHooksConfig)
		installPreCommit(t, dir, configPath)
		foreignPath := filepath.Join(dir, ".git", "hooks", "pre-push")
		foreign := []byte("#!/bin/sh\nforeign\n")
		if err := os.WriteFile(foreignPath, foreign, 0o755); err != nil {
			t.Fatal(err)
		}
		if result := runCLI(t, dir, "", "hooks", "uninstall"); result.code != cli.ExitOK {
			t.Fatalf("no-name uninstall exit = %d (%s)", result.code, result.err)
		}
		assertUnchanged(t, foreignPath, foreign, true)
	})
}

func TestPostCommitRoleRecognizesGlobalFlagsBeforeSubcommand(t *testing.T) {
	cases := []struct {
		name    string
		command func(string) string
	}{
		{"json flag", func(string) string { return "[outflow, --json, run-on-staged]" }},
		{"cwd value flag", func(dir string) string {
			return fmt.Sprintf("[outflow, --cwd, %s, run-on-staged]", strconv.Quote(filepath.ToSlash(dir)))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := initRepository(t)
			configPath := writeConfig(t, dir, fmt.Sprintf(`version: 1
hooks:
  pre-commit:
    - %s
  post-commit:
    - [tool]
run-on-staged:
  tasks:
    - name: format
      include: ["*.txt"]
      commands: [[tool]]
`, tc.command(dir)))
			installPreCommit(t, dir, configPath)
			postPath := filepath.Join(dir, ".git", "hooks", "post-commit")
			wrapper, present, _ := readFileIfExists(t, postPath)
			if !present {
				t.Fatal("pre-commit install did not create the post-commit cleanup wrapper")
			}
			post, count := statusFor(hookStatus(t, dir, ""), "post-commit")
			if count != 1 || post.State != "owned" || !post.Owned || post.Configured || !post.Internal {
				t.Fatalf("post-commit after pre-commit install = %#v, want owned internal cleanup only", post)
			}

			installPreCommit(t, dir, configPath)
			post, count = statusFor(hookStatus(t, dir, ""), "post-commit")
			if count != 1 || !post.Owned || post.Configured || !post.Internal {
				t.Fatalf("post-commit after repeated pre-commit install = %#v, want retained internal cleanup only", post)
			}
			assertUnchanged(t, postPath, wrapper, true)

			if result := runCLI(t, dir, configPath, "hooks", "install", "post-commit"); result.code != cli.ExitOK {
				t.Fatalf("install post-commit exit = %d (%s)", result.code, result.err)
			}
			post, count = statusFor(hookStatus(t, dir, ""), "post-commit")
			if count != 1 || !post.Owned || !post.Configured || !post.Internal {
				t.Fatalf("post-commit after explicit install = %#v, want configured and internal roles", post)
			}
		})
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// snapshotTree records modes and regular-file bytes to detect metadata changes.
// The hook lock metadata is read with a bounded read inside bytes 0-4095 so
// the Windows lock byte at offset 4096 is never touched.
func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	result := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		record := info.Mode().String()
		if info.Mode().IsRegular() {
			var data []byte
			if rel == filepath.Join(".git", ".outflow", ".lock") {
				data = readLockMetadataSnapshot(t, path)
			} else {
				data, err = os.ReadFile(path)
				if err != nil {
					return err
				}
			}
			record += ":" + string(data)
		}
		result[rel] = record
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

const lockMetadataSnapshotLimit = 4096

func readLockMetadataSnapshot(t *testing.T, path string) []byte {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() < 0 || info.Size() > lockMetadataSnapshotLimit {
		t.Fatalf("lock metadata size = %d, want 0..%d", info.Size(), lockMetadataSnapshotLimit)
	}
	data := make([]byte, info.Size())
	if _, err := io.ReadFull(file, data); err != nil {
		t.Fatal(err)
	}
	return data
}

func readHookLockOwner(t *testing.T, path string) lockx.Owner {
	t.Helper()
	var owner lockx.Owner
	if err := json.Unmarshal(readLockMetadataSnapshot(t, path), &owner); err != nil {
		t.Fatalf("decode hook lock owner metadata: %v", err)
	}
	return owner
}

func assertHookLockOwner(t *testing.T, owner lockx.Owner) {
	t.Helper()
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	if owner.PID != os.Getpid() {
		t.Fatalf("lock PID = %d, want %d", owner.PID, os.Getpid())
	}
	if owner.Command != "outflow hooks" {
		t.Fatalf("lock command = %q, want %q", owner.Command, "outflow hooks")
	}
	if owner.StartedAt.IsZero() {
		t.Fatal("lock started_at is zero")
	}
	if owner.Hostname != hostname {
		t.Fatalf("lock hostname = %q, want %q", owner.Hostname, hostname)
	}
}

func TestUninstallDryRunDoesNotTouchRegistryMetadata(t *testing.T) {
	t.Run("fresh repository", func(t *testing.T) {
		dir := initRepository(t)
		before := snapshotTree(t, dir)
		result := runCLI(t, dir, "", "--json", "--dry-run", "hooks", "uninstall")
		if result.code != cli.ExitOK {
			t.Fatalf("exit = %d, want 0 (%s)", result.code, result.err)
		}
		want := "{\"schema_version\":1,\"action\":\"uninstall\",\"hooks\":[],\"dry_run\":true}\n"
		if result.out != want {
			t.Fatalf("stdout = %q, want %q", result.out, want)
		}
		if _, err := os.Stat(filepath.Join(dir, ".git", ".outflow")); !os.IsNotExist(err) {
			t.Fatalf("dry run created registry metadata: %v", err)
		}
		if after := snapshotTree(t, dir); !reflect.DeepEqual(before, after) {
			t.Fatalf("dry run changed the repository:\nbefore %#v\nafter  %#v", before, after)
		}
	})

	t.Run("existing live lease", func(t *testing.T) {
		dir := initRepository(t)
		repo, err := gitx.Discover(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		lockDir := filepath.Join(repo.GitDir, ".outflow")
		if err := os.MkdirAll(lockDir, 0o700); err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(lockDir, ".lock")
		lease, err := lockx.Acquire(lockPath, "outflow hooks")
		if err != nil {
			t.Fatal(err)
		}
		closed := false
		defer func() {
			if !closed {
				_ = lease.Close()
			}
		}()
		assertHookLockOwner(t, readHookLockOwner(t, lockPath))
		// Compare metadata and repository state while the lease is still held.
		before := snapshotTree(t, dir)
		result := runCLI(t, dir, "", "--json", "--dry-run", "hooks", "uninstall")
		if result.code != cli.ExitOK {
			t.Fatalf("exit = %d, want 0 (%s)", result.code, result.err)
		}
		after := snapshotTree(t, dir)
		closeErr := lease.Close()
		closed = true
		if closeErr != nil {
			t.Fatal(closeErr)
		}
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("dry run changed a leased repository:\nbefore %#v\nafter  %#v", before, after)
		}
	})

	t.Run("registered names without live ownership", func(t *testing.T) {
		dir, configPath := configuredRepository(t)
		if result := runCLI(t, dir, configPath, "hooks", "install", "pre-commit"); result.code != cli.ExitOK {
			t.Fatalf("install exit = %d (%s)", result.code, result.err)
		}
		if err := os.Remove(filepath.Join(dir, ".git", "hooks", "pre-commit")); err != nil {
			t.Fatal(err)
		}
		result := runCLI(t, dir, "", "--json", "--dry-run", "hooks", "uninstall")
		if result.code != cli.ExitOK {
			t.Fatalf("exit = %d, want 0 (%s)", result.code, result.err)
		}
		want := "{\"schema_version\":1,\"action\":\"uninstall\",\"hooks\":[\"pre-commit\"],\"dry_run\":true}\n"
		if result.out != want {
			t.Fatalf("stdout = %q, want %q", result.out, want)
		}
	})

	t.Run("explicit names do not read the registry", func(t *testing.T) {
		const want = "{\"schema_version\":1,\"action\":\"uninstall\",\"hooks\":[\"pre-commit\"],\"dry_run\":true}\n"

		t.Run("plain repository", func(t *testing.T) {
			dir := initRepository(t)
			result := runCLI(t, dir, "", "--json", "--dry-run", "hooks", "uninstall", "pre-commit")
			if result.code != cli.ExitOK {
				t.Fatalf("exit = %d, want 0 (%s)", result.code, result.err)
			}
			if result.out != want {
				t.Fatalf("stdout = %q, want %q", result.out, want)
			}
		})

		t.Run("malformed registry", func(t *testing.T) {
			dir, repo := recoveryRepository(t)
			writeBrokenHookRegistry(t, repo)
			before := snapshotTree(t, dir)
			result := runCLI(t, dir, "", "--json", "--dry-run", "hooks", "uninstall", "pre-commit")
			if result.code != cli.ExitOK {
				t.Fatalf("exit = %d, want 0 (%s)", result.code, result.err)
			}
			if result.out != want {
				t.Fatalf("stdout = %q, want %q", result.out, want)
			}
			if after := snapshotTree(t, dir); !reflect.DeepEqual(before, after) {
				t.Fatalf("named dry run changed a malformed registry repository:\nbefore %#v\nafter  %#v", before, after)
			}
		})

		t.Run("held lock", func(t *testing.T) {
			dir, repo := recoveryRepository(t)
			lockDir := filepath.Join(repo.GitDir, ".outflow")
			if err := os.MkdirAll(lockDir, 0o700); err != nil {
				t.Fatal(err)
			}
			lockPath := filepath.Join(lockDir, ".lock")
			lease, err := lockx.Acquire(lockPath, "outflow hooks")
			if err != nil {
				t.Fatal(err)
			}
			closed := false
			defer func() {
				if !closed {
					_ = lease.Close()
				}
			}()
			assertHookLockOwner(t, readHookLockOwner(t, lockPath))
			before := snapshotTree(t, dir)
			result := runCLI(t, dir, "", "--json", "--dry-run", "hooks", "uninstall", "pre-commit")
			if result.code != cli.ExitOK {
				t.Fatalf("exit = %d, want 0 (%s)", result.code, result.err)
			}
			if result.out != want {
				t.Fatalf("stdout = %q, want %q", result.out, want)
			}
			after := snapshotTree(t, dir)
			closeErr := lease.Close()
			closed = true
			if closeErr != nil {
				t.Fatal(closeErr)
			}
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("named dry run changed a leased repository:\nbefore %#v\nafter  %#v", before, after)
			}
		})
	})

	t.Run("malformed registry preview fails", func(t *testing.T) {
		dir, repo := recoveryRepository(t)
		writeBrokenHookRegistry(t, repo)
		result := runCLI(t, dir, "", "--dry-run", "hooks", "uninstall")
		if result.code == cli.ExitOK || result.err == "" {
			t.Fatalf("exit = %d, stderr = %q", result.code, result.err)
		}
	})
}

func TestHookCommandsRejectInvalidNames(t *testing.T) {
	dir := initRepository(t)
	for _, action := range []string{"install", "uninstall"} {
		result := runCLI(t, dir, "", "hooks", action, "bogus")
		if result.code != cli.ExitUsage {
			t.Fatalf("%s exit = %d, want %d (%s)", action, result.code, cli.ExitUsage, result.err)
		}
	}
}

func TestUninstallWithoutNamesSurfacesStatusFailure(t *testing.T) {
	dir, repo := recoveryRepository(t)
	if err := os.MkdirAll(filepath.Join(repo.GitDir, ".outflow"), 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := lockx.Acquire(filepath.Join(repo.GitDir, ".outflow", ".lock"), "outflow hooks")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lease.Close() }()

	result := runCLI(t, dir, "", "hooks", "uninstall")
	if result.code != cli.ExitLock || result.err == "" {
		t.Fatalf("exit = %d, stderr = %q", result.code, result.err)
	}
}
