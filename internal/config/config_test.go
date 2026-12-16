package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	coreconfig "github.com/outelier/core/config"
)

func TestDocumentedHookNames(t *testing.T) {
	want := []string{
		"applypatch-msg",
		"commit-msg",
		"post-applypatch",
		"post-checkout",
		"post-commit",
		"post-index-change",
		"post-merge",
		"post-rewrite",
		"pre-applypatch",
		"pre-auto-gc",
		"pre-commit",
		"pre-merge-commit",
		"pre-push",
		"pre-rebase",
		"prepare-commit-msg",
		"reference-transaction",
	}
	if got := SupportedHookNames(); !reflect.DeepEqual(got, want) {
		t.Fatalf("SupportedHookNames() = %v, want %v", got, want)
	}

	document := "version: 1\nhooks:\n"
	for _, name := range want {
		if !IsHookName(name) {
			t.Errorf("IsHookName(%q) = false", name)
		}
		document += "  " + name + ": [[tool]]\n"
	}
	value, err := Decode([]byte(document), t.TempDir())
	if err != nil {
		t.Fatalf("Decode rejected documented hooks: %v", err)
	}
	if got := value.HookNames(); !reflect.DeepEqual(got, want) {
		t.Fatalf("HookNames() = %v, want %v", got, want)
	}

	for _, name := range []string{
		"pre-receive",
		"update",
		"post-receive",
		"post-update",
		"push-to-checkout",
		"proc-receive",
		"fsmonitor-watchman",
		"fsmonitor-watchmanv2",
		"p4-changelist",
		"p4-prepare-changelist",
		"p4-post-changelist",
		"p4-pre-submit",
		"sendemail-validate",
		"../pre-commit",
		"PRE-COMMIT",
		"pre_commit",
		"unknown-hook",
	} {
		if IsHookName(name) {
			t.Errorf("IsHookName(%q) = true", name)
		}
		if _, err := Decode([]byte("version: 1\nhooks:\n  "+name+": [[tool]]\n"), t.TempDir()); err == nil {
			t.Errorf("Decode accepted hook name %q", name)
		}
	}
}

func TestSpecDefaultsAndValidation(t *testing.T) {
	got, err := Decode([]byte("version: 1\nrun-on-staged:\n  tasks: []\n"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != 1 || got.RunOnStaged.Concurrency != 4 || len(got.RunOnStaged.Tasks) != 0 {
		t.Fatalf("decoded config = %#v", got)
	}
	if got.Hooks == nil {
		t.Fatal("hooks map is nil")
	}
	if _, err := Decode([]byte("version: 1\nrun-on-staged:\n  concurrency: 0\n  tasks: []\n"), t.TempDir()); err == nil {
		t.Fatal("explicit zero concurrency was accepted")
	}

	valid := Config{
		Version: 1,
		RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
			Name: "check", Include: []string{"**/*.go"},
			Commands: [][]string{{"go", "test", "./..."}},
		}}},
		Hooks: Hooks{"pre-commit": {{"outflow", "run-on-staged"}}},
	}
	if err := valid.Validate(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if got := valid.HookNames(); !reflect.DeepEqual(got, []string{"pre-commit"}) {
		t.Fatalf("HookNames() = %v", got)
	}
}

func TestConfigFallbackAndUnifiedSection(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "out.yaml", "outflow:\n  version: 1\n  run-on-staged:\n    tasks: []\n")
	got, err := Load(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != 1 || got.RunOnStaged.Concurrency != 4 {
		t.Fatalf("fallback config = %#v", got)
	}

	writeFile(t, dir, "outflow.yaml", "version: [bad\n")
	if _, err := Load(dir, ""); err == nil {
		t.Fatal("malformed dedicated config unexpectedly fell back")
	}
}

func TestConfigRejectsUnknownDuplicateAndEnvGitKeys(t *testing.T) {
	cases := []string{
		"version: 1\nunknown: true\n",
		"version: 1\nstaged:\n  tasks: []\n",
		"version: 1\nversion: 1\n",
		"version: 1\nrun-on-staged:\n  tasks: [{name: x, include: [x], commands: [[go]], env: {GIT_INDEX_FILE: x}}]\n",
		"version: 1\nrun-on-staged:\n  tasks: [{name: x, include: [x], commands: [[go]], env: {gIt_home: x}}]\n",
	}
	for _, source := range cases {
		t.Run(strings.Split(source, "\n")[1], func(t *testing.T) {
			if _, err := Decode([]byte(source), t.TempDir()); err == nil {
				t.Fatal("invalid configuration unexpectedly decoded")
			}
		})
	}
}

func envTaskConfig(env string) string {
	var b strings.Builder
	b.WriteString("version: 1\nrun-on-staged:\n  tasks:\n    - name: task\n      include: [x]\n      commands: [[tool]]\n")
	for _, line := range strings.Split(strings.TrimRight(env, "\n"), "\n") {
		b.WriteString("      ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func unifiedOutflowConfig(source string) string {
	var b strings.Builder
	b.WriteString("outflow:\n")
	for _, line := range strings.Split(strings.TrimRight(source, "\n"), "\n") {
		b.WriteString("  ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func checkResolvedTaskEnv(t *testing.T, label string, cfg Config, want []map[string]string) {
	t.Helper()
	if len(cfg.RunOnStaged.Tasks) != len(want) {
		t.Fatalf("%s task count = %d, want %d", label, len(cfg.RunOnStaged.Tasks), len(want))
	}
	for i, task := range cfg.RunOnStaged.Tasks {
		got, err := task.Env.Resolve()
		if err != nil {
			t.Fatalf("%s task %d env error = %v", label, i, err)
		}
		if !reflect.DeepEqual(got, want[i]) {
			t.Fatalf("%s task %d env = %v, want %v", label, i, got, want[i])
		}
	}
}

func assertEnvConfigAccepted(t *testing.T, source string, want []map[string]string) {
	t.Helper()
	cfg, err := Decode([]byte(source), t.TempDir())
	if err != nil {
		t.Fatalf("dedicated config rejected: %v", err)
	}
	checkResolvedTaskEnv(t, "dedicated", cfg, want)
	dir := t.TempDir()
	writeFile(t, dir, "outelier.yaml", unifiedOutflowConfig(source))
	cfg, err = Load(dir, "")
	if err != nil {
		t.Fatalf("unified config rejected: %v", err)
	}
	checkResolvedTaskEnv(t, "unified", cfg, want)
}

func assertEnvConfigRejected(t *testing.T, source string, secrets ...string) {
	t.Helper()
	dedicated := func(err error) {
		if err == nil {
			t.Fatal("dedicated config unexpectedly accepted")
		}
		for _, secret := range secrets {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("dedicated error leaked environment value %q: %v", secret, err)
			}
		}
	}
	_, err := Decode([]byte(source), t.TempDir())
	dedicated(err)
	dir := t.TempDir()
	writeFile(t, dir, "outelier.yaml", unifiedOutflowConfig(source))
	_, err = Load(dir, "")
	if err != nil {
		for _, secret := range secrets {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("unified error leaked environment value %q: %v", secret, err)
			}
		}
	} else {
		t.Fatal("unified config unexpectedly accepted")
	}
}

func TestEnvStringValues(t *testing.T) {
	valid := []struct {
		name   string
		source string
		want   []map[string]string
	}{
		{
			name:   "quoted unquoted empty and OUTFLOW names",
			source: envTaskConfig("env:\n  QUOTED: \"quoted value\"\n  SINGLE: 'single value'\n  PLAIN: plain-value\n  EMPTY: \"\"\n  OUTFLOW_SKIP_HOOKS: \"1\"\n  OUTFLOW_INTERNAL_PRE_COMMIT: \"0\""),
			want: []map[string]string{{
				"QUOTED":                      "quoted value",
				"SINGLE":                      "single value",
				"PLAIN":                       "plain-value",
				"EMPTY":                       "",
				"OUTFLOW_SKIP_HOOKS":          "1",
				"OUTFLOW_INTERNAL_PRE_COMMIT": "0",
			}},
		},
		{
			name:   "empty mapping",
			source: envTaskConfig("env: {}"),
			want:   []map[string]string{{}},
		},
		{
			name: "alias to whole env mapping",
			source: "version: 1\nrun-on-staged:\n  tasks:\n" +
				"    - name: first\n      include: [x]\n      commands: [[tool]]\n      env: &shared\n        FOO: bar\n" +
				"    - name: second\n      include: [x]\n      commands: [[tool]]\n      env: *shared\n",
			want: []map[string]string{{"FOO": "bar"}, {"FOO": "bar"}},
		},
		{
			name: "mapping merge",
			source: "version: 1\nrun-on-staged:\n  tasks:\n" +
				"    - name: first\n      include: [x]\n      commands: [[tool]]\n      env: &base\n        FOO: bar\n" +
				"    - name: second\n      include: [x]\n      commands: [[tool]]\n      env:\n        <<: *base\n        BAZ: qux\n",
			want: []map[string]string{{"FOO": "bar"}, {"FOO": "bar", "BAZ": "qux"}},
		},
		{
			name: "task merge carries env mapping",
			source: "version: 1\nrun-on-staged:\n  tasks:\n" +
				"    - &base\n      name: first\n      include: [x]\n      commands: [[tool]]\n      env:\n        FOO: bar\n" +
				"    - <<: *base\n      name: second\n",
			want: []map[string]string{{"FOO": "bar"}, {"FOO": "bar"}},
		},
		{
			name:   "explicit map tag",
			source: envTaskConfig("env: !!map {FOO: bar}"),
			want:   []map[string]string{{"FOO": "bar"}},
		},
		{
			name:   "explicit string value tag",
			source: envTaskConfig("env: {FOO: !!str bar}"),
			want:   []map[string]string{{"FOO": "bar"}},
		},
		{
			name:   "aliases to string scalar values",
			source: envTaskConfig("env:\n  FOO: &value plain-value\n  BAR: *value\n"),
			want:   []map[string]string{{"FOO": "plain-value", "BAR": "plain-value"}},
		},
	}
	for _, tc := range valid {
		t.Run("accepted/"+tc.name, func(t *testing.T) {
			assertEnvConfigAccepted(t, tc.source, tc.want)
		})
	}

	const canary = "s3cr3t-canary"
	invalid := []struct {
		name   string
		source string
	}{
		{name: "integer", source: envTaskConfig("env: {OUTFLOW_CANARY: " + canary + ", FOO: 123}")},
		{name: "float", source: envTaskConfig("env: {OUTFLOW_CANARY: " + canary + ", FOO: 1.5}")},
		{name: "boolean", source: envTaskConfig("env: {OUTFLOW_CANARY: " + canary + ", FOO: true}")},
		{name: "timestamp", source: envTaskConfig("env: {OUTFLOW_CANARY: " + canary + ", FOO: 2020-01-02}")},
		{name: "binary", source: envTaskConfig("env: {OUTFLOW_CANARY: " + canary + ", FOO: !!binary YQ==}")},
		{name: "custom tag", source: envTaskConfig("env: {OUTFLOW_CANARY: " + canary + ", FOO: !custom " + canary + "}")},
		{name: "null empty", source: envTaskConfig("env:\n  OUTFLOW_CANARY: " + canary + "\n  FOO:")},
		{name: "null tilde", source: envTaskConfig("env: {OUTFLOW_CANARY: " + canary + ", FOO: ~}")},
		{name: "null word", source: envTaskConfig("env: {OUTFLOW_CANARY: " + canary + ", FOO: null}")},
		{name: "sequence value", source: envTaskConfig("env: {OUTFLOW_CANARY: " + canary + ", FOO: [a, b]}")},
		{name: "mapping value", source: envTaskConfig("env: {OUTFLOW_CANARY: " + canary + ", FOO: {BAR: baz}}")},
		{name: "null env", source: envTaskConfig("env: null")},
		{name: "tilde null env", source: envTaskConfig("env: ~")},
		{name: "empty env value", source: envTaskConfig("env:")},
		{name: "explicit null tagged env mapping", source: envTaskConfig("env: !!null {OUTFLOW_CANARY: " + canary + "}")},
		{name: "custom tagged env mapping", source: envTaskConfig("env: !custom {OUTFLOW_CANARY: " + canary + "}")},
		{name: "sequence env", source: envTaskConfig("env: [a, b]")},
		{name: "scalar env", source: envTaskConfig("env: value")},
		{
			name: "alias to null env",
			source: "version: 1\nrun-on-staged:\n  tasks:\n" +
				"    - name: first\n      include: [x]\n      commands: [[tool]]\n      env: &none null\n" +
				"    - name: second\n      include: [x]\n      commands: [[tool]]\n      env: *none\n",
		},
		{
			name: "null env in task merge",
			source: "version: 1\nrun-on-staged:\n  tasks:\n" +
				"    - &base\n      name: first\n      include: [x]\n      commands: [[tool]]\n      env: null\n" +
				"    - <<: *base\n      name: second\n",
		},
		{
			name:   "null env entry in mapping merge",
			source: envTaskConfig("env:\n  <<: &base\n    OUTFLOW_CANARY: " + canary + "\n  FOO: null"),
		},
		{name: "reserved GIT key", source: envTaskConfig("env: {GIT_INDEX_FILE: " + canary + "}")},
		{name: "reserved mixed-case GIT key", source: envTaskConfig("env: {gIt_home: " + canary + "}")},
		{name: "malformed dash key", source: envTaskConfig("env: {bad-key: " + canary + "}")},
		{name: "malformed leading digit key", source: envTaskConfig("env: {1START: " + canary + "}")},
		{name: "malformed unicode key", source: envTaskConfig("env: {\"caf\u00e9\": " + canary + "}")},
		{name: "malformed empty key", source: envTaskConfig("env: {\"\": " + canary + "}")},
		{name: "malformed complex key", source: envTaskConfig("env:\n  ? [a, b]\n  : " + canary)},
		{
			name: "mapping-valued entry alias",
			source: "version: 1\nrun-on-staged:\n  tasks:\n" +
				"    - name: first\n      include: [x]\n      commands: [[tool]]\n      env: &shared\n        FOO: " + canary + "\n" +
				"    - name: second\n      include: [x]\n      commands: [[tool]]\n      env:\n        BAR: *shared\n",
		},
		{
			name:   "unknown alias",
			source: envTaskConfig("env: {OUTFLOW_CANARY: " + canary + ", FOO: *missing}"),
		},
		{
			name:   "cyclic mapping entry alias",
			source: envTaskConfig("env: &self\n  OUTFLOW_CANARY: " + canary + "\n  FOO: *self"),
		},
	}
	for _, tc := range invalid {
		t.Run("rejected/"+tc.name, func(t *testing.T) {
			assertEnvConfigRejected(t, tc.source, canary)
		})
	}

}

func TestConfigStrictFields(t *testing.T) {
	invalid := []struct {
		name   string
		source string
	}{
		{name: "root unknown", source: "version: 1\nunknown: true\n"},
		{name: "run-on-staged unknown", source: "version: 1\nrun-on-staged:\n  unknown: true\n  tasks: []\n"},
		{
			name:   "task unknown",
			source: "version: 1\nrun-on-staged:\n  tasks:\n    - name: task\n      include: [x]\n      commands: [[tool]]\n      unknown: true\n",
		},
		{name: "root duplicate", source: "version: 1\nversion: 1\n"},
		{
			name:   "run-on-staged duplicate",
			source: "version: 1\nrun-on-staged:\n  concurrency: 1\n  concurrency: 2\n  tasks: []\n",
		},
		{
			name:   "task duplicate",
			source: "version: 1\nrun-on-staged:\n  tasks:\n    - name: task\n      name: other\n      include: [x]\n      commands: [[tool]]\n",
		},
		{
			name:   "env duplicate",
			source: "version: 1\nrun-on-staged:\n  tasks:\n    - name: task\n      include: [x]\n      env:\n        FOO: a\n        FOO: b\n      commands: [[tool]]\n",
		},
	}
	for _, tc := range invalid {
		t.Run(tc.name+"/dedicated", func(t *testing.T) {
			if _, err := Decode([]byte(tc.source), t.TempDir()); err == nil {
				t.Fatal("dedicated config unexpectedly accepted")
			}
		})
		t.Run(tc.name+"/unified", func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, dir, "outelier.yaml", unifiedOutflowConfig(tc.source))
			if _, err := Load(dir, ""); err == nil {
				t.Fatal("unified config unexpectedly accepted")
			}
		})
	}

	dir := t.TempDir()
	writeFile(t, dir, "outelier.yaml", "outflow:\n  version: 1\n  run-on-staged:\n    tasks: []\noutrelease:\n  unknown: true\n")
	if _, err := Load(dir, ""); err != nil {
		t.Fatalf("unrelated unified section did not fall through: %v", err)
	}
}

func TestInitWritesCommentedStarterAndRefusesOverwrite(t *testing.T) {
	first := Starter()
	if len(first) == 0 || !bytes.Contains(first, []byte("#")) {
		t.Fatal("starter is not commented")
	}
	if _, err := Decode(first, t.TempDir()); err != nil {
		t.Fatalf("starter does not decode: %v", err)
	}
	tokens := starterCommentTokens(first)
	for _, hook := range SupportedHookNames() {
		if tokens[hook] != 1 {
			t.Errorf("starter comments contain supported hook %q %d times as a full name, want once", hook, tokens[hook])
		}
	}
}

func starterCommentTokens(starter []byte) map[string]int {
	tokens := make(map[string]int)
	for _, line := range bytes.Split(starter, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("#")) {
			continue
		}
		text := strings.TrimSpace(strings.TrimPrefix(string(trimmed), "#"))
		for _, token := range strings.FieldsFunc(text, func(r rune) bool {
			return r == ' ' || r == '\t' || r == ',' || r == '.'
		}) {
			tokens[token]++
		}
	}
	return tokens
}

func TestStarterCommentTokenizationRejectsSubstringMatches(t *testing.T) {
	tokens := starterCommentTokens([]byte("# pre-commit-msg, pre-commit.\n"))
	if tokens["commit-msg"] != 0 {
		t.Fatalf("substring produced commit-msg token: %#v", tokens)
	}
	if tokens["pre-commit"] != 1 || tokens["pre-commit-msg"] != 1 {
		t.Fatalf("full tokens = %#v, want exact names", tokens)
	}
}

func TestLoadReadsAndDecodesOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "outflow.yaml")
	writeFile(t, dir, "outflow.yaml", "version: 1\nrun-on-staged:\n  tasks: []\n")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir, path)
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) || got.Version != 1 {
		t.Fatalf("load changed or misread selected file: %#v", got)
	}
}

func TestLoadAtValidatesAgainstGitRoot(t *testing.T) {
	root := t.TempDir()
	workDir := filepath.Join(root, "nested")
	if err := os.MkdirAll(filepath.Join(workDir, "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "shared"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, workDir, "outflow.yaml", "version: 1\nrun-on-staged:\n  tasks:\n    - name: task\n      include: [\"**/*\"]\n      cwd: shared\n      commands: [[tool]]\n")
	if _, err := LoadAt(workDir, "", root); err == nil {
		t.Fatal("LoadAt accepted a cwd that is only valid relative to the nested workdir")
	}
	if err := os.Remove(filepath.Join(root, "shared")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadAt(workDir, "", root)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Version != 1 || len(loaded.RunOnStaged.Tasks) != 1 {
		t.Fatalf("LoadAt = %#v", loaded)
	}
}

func TestResolveRunOnStagedCwdRejectsGenericInputs(t *testing.T) {
	root := t.TempDir()
	physicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	missing, err := ResolveRunOnStagedCwd(root, "missing")
	if err != nil || missing != filepath.Join(physicalRoot, "missing") {
		t.Fatalf("missing cwd = %q, %v", missing, err)
	}
	for _, cwd := range []string{"../x", "/absolute", `dir\sub`, "C:dir", `C:\dir`, "a:b"} {
		if _, err := ResolveRunOnStagedCwd(root, cwd); !errors.Is(err, ErrInvalidRunOnStagedCwd) {
			t.Fatalf("cwd %q error = %v", cwd, err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveRunOnStagedCwd(root, "file"); !errors.Is(err, ErrInvalidRunOnStagedCwd) {
		t.Fatalf("file cwd error = %v", err)
	}
	for _, cwd := range []string{"file/sub", "file/sub/deeper"} {
		if _, err := ResolveRunOnStagedCwd(root, cwd); !errors.Is(err, ErrInvalidRunOnStagedCwd) {
			t.Fatalf("cwd %q beneath a file error = %v, want ErrInvalidRunOnStagedCwd", cwd, err)
		}
	}
	if nestedMissing, err := ResolveRunOnStagedCwd(root, "missing/sub"); err != nil || nestedMissing != filepath.Join(physicalRoot, "missing", "sub") {
		t.Fatalf("nested missing cwd = %q, %v", nestedMissing, err)
	}
	if _, err := ResolveRunOnStagedCwd(filepath.Join(t.TempDir(), "missing-root"), ""); err == nil || errors.Is(err, ErrInvalidRunOnStagedCwd) {
		t.Fatalf("missing root error = %v, want operational failure", err)
	}
}

func TestResolveRunOnStagedCwdSharedPolicy(t *testing.T) {
	root := t.TempDir()
	physicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	for name, target := range map[string]string{
		"relative-in":  "real",
		"absolute-in":  filepath.Join(root, "real"),
		"file-link":    "file",
		"relative-out": "../" + filepath.Base(outside),
		"absolute-out": outside,
	} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			if name == "relative-in" {
				t.Skipf("symlinks are unavailable: %v", err)
			}
			continue
		}
	}
	resolved, err := ResolveRunOnStagedCwd(root, "relative-in")
	if err != nil || resolved != filepath.Join(physicalRoot, "real") {
		t.Fatalf("relative in-tree alias = %q, %v", resolved, err)
	}
	if _, err := ResolveRunOnStagedCwd(root, "absolute-in"); !errors.Is(err, ErrInvalidRunOnStagedCwd) {
		t.Fatalf("absolute in-tree symlink error = %v, want ErrInvalidRunOnStagedCwd", err)
	}
	for _, cwd := range []string{"relative-out", "absolute-out", "relative-out/missing"} {
		if _, err := ResolveRunOnStagedCwd(root, cwd); !errors.Is(err, ErrInvalidRunOnStagedCwd) {
			t.Fatalf("escaping cwd %q error = %v, want ErrInvalidRunOnStagedCwd", cwd, err)
		}
	}
	missing, err := ResolveRunOnStagedCwd(root, "missing")
	if err != nil || missing != filepath.Join(physicalRoot, "missing") {
		t.Fatalf("missing cwd = %q, %v", missing, err)
	}
	if _, err := ResolveRunOnStagedCwd(root, "file"); err == nil {
		t.Fatal("file cwd was accepted")
	}
	for _, cwd := range []string{"file/sub", "file-link/sub"} {
		if _, err := ResolveRunOnStagedCwd(root, cwd); !errors.Is(err, ErrInvalidRunOnStagedCwd) {
			t.Fatalf("cwd %q beneath a non-directory error = %v, want ErrInvalidRunOnStagedCwd", cwd, err)
		}
	}
	if missingUnderDir, err := ResolveRunOnStagedCwd(root, "real/missing"); err != nil || missingUnderDir != filepath.Join(physicalRoot, "real", "missing") {
		t.Fatalf("missing cwd under directory = %q, %v", missingUnderDir, err)
	}
	if _, err := ResolveRunOnStagedCwd(root, ".."); err == nil {
		t.Fatal("parent cwd was accepted")
	}
	fileRoot := filepath.Join(t.TempDir(), "root-file")
	if err := os.WriteFile(fileRoot, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveRunOnStagedCwd(fileRoot, ""); err == nil || errors.Is(err, ErrInvalidRunOnStagedCwd) {
		t.Fatalf("file root error = %v, want operational failure", err)
	}
	if err := os.Symlink("loop", filepath.Join(root, "loop")); err == nil {
		if _, err := ResolveRunOnStagedCwd(root, "loop"); err == nil || errors.Is(err, ErrInvalidRunOnStagedCwd) {
			t.Fatalf("symlink loop error = %v, want operational failure", err)
		}
		if _, err := ResolveRunOnStagedCwd(root, "loop/sub"); err == nil || errors.Is(err, ErrInvalidRunOnStagedCwd) {
			t.Fatalf("nested symlink loop error = %v, want operational failure", err)
		}
	}
	sentinel := errors.New("symlink evaluation failed")
	saved := evalSymlinks
	calls := 0
	evalSymlinks = func(path string) (string, error) {
		calls++
		if calls == 1 {
			return path, nil
		}
		return "", sentinel
	}
	t.Cleanup(func() { evalSymlinks = saved })
	if _, err := ResolveRunOnStagedCwd(root, ""); !errors.Is(err, sentinel) || errors.Is(err, ErrInvalidRunOnStagedCwd) {
		t.Fatalf("physical evaluation error = %v, want operational failure", err)
	}
	evalSymlinks = saved
}

func TestRootEscapeClassification(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "plain", err: errors.New("io failed"), want: false},
		{name: "nil cause", err: &os.PathError{Op: "statat", Path: "x"}, want: false},
		{name: "other cause", err: &os.PathError{Op: "statat", Path: "x", Err: errors.New("permission denied")}, want: false},
		{name: "wrap other", err: errors.Join(errors.New("context"), &os.PathError{Op: "statat", Path: "x", Err: errors.New("permission denied")}), want: false},
		{name: "escape", err: &os.PathError{Op: "statat", Path: "x", Err: errors.New("path escapes from parent")}, want: true},
		{name: "escape wrapped", err: errors.Join(errors.New("context"), &os.PathError{Op: "statat", Path: "x", Err: errors.New("path escapes from parent")}), want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := isRootEscape(test.err); got != test.want {
				t.Fatalf("isRootEscape(%v) = %v, want %v", test.err, got, test.want)
			}
		})
	}
}

func TestRootEscapeMatchesOpenRootConfinementError(t *testing.T) {
	handle, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = handle.Close() }()
	if _, err := handle.Stat("../escape"); err == nil {
		t.Fatal("OpenRoot accepted a parent escape")
	} else if !isRootEscape(err) {
		t.Fatalf("OpenRoot escape error = %v, want isRootEscape true", err)
	}
	if _, err := handle.Stat("missing"); !errors.Is(err, os.ErrNotExist) || isRootEscape(err) {
		t.Fatalf("OpenRoot missing error = %v, want operational ErrNotExist", err)
	}
}

func TestValidateRunOnStagedPatternsAndDuplicateFiles(t *testing.T) {
	base := func(commands [][]string, include, exclude []string) Config {
		return Config{Version: 1, RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
			Name: "task", Include: include, Exclude: exclude, Commands: commands,
		}}}}
	}
	for _, command := range [][]string{
		{"tool", "{files}", "{files}"},
	} {
		if err := base([][]string{command}, []string{"**/*"}, nil).Validate(t.TempDir()); err == nil {
			t.Fatalf("duplicate placeholder command %q was accepted", command)
		}
	}
	for _, patterns := range [][2][]string{
		{{"["}, nil},
		{
			{"/absolute"}, nil},
		{nil, {""}},
		{nil, {"["}},
		{{"**/*"}, {""}},
		{{"**/*"}, {"["}},
	} {
		if err := base([][]string{{"tool"}}, patterns[0], patterns[1]).Validate(t.TempDir()); err == nil {
			t.Fatalf("invalid patterns %q were accepted", patterns)
		}
	}
	if err := base([][]string{{"tool", "{files}"}}, []string{"**/*.{js,ts}"}, []string{"**/*.generated.*"}).Validate(t.TempDir()); err != nil {
		t.Fatalf("valid patterns were rejected: %v", err)
	}
}

func TestValidateDoesNotMutate(t *testing.T) {
	config := Config{Version: 1, RunOnStaged: RunOnStaged{Concurrency: 4, Tasks: []RunOnStagedTask{{
		Name: "check", Include: []string{"**/*.go"}, Commands: [][]string{{"go"}},
	}}}}
	before := config
	if err := config.Validate(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(config, before) {
		t.Fatalf("Validate mutated config: before %#v after %#v", before, config)
	}
}

func TestValidationRejectsMalformedValues(t *testing.T) {
	base := func() Config {
		return Config{Version: 1, RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
			Name: "task", Include: []string{"**/*"}, Commands: [][]string{{"tool"}},
		}}}}
	}
	checks := []struct {
		name string
		edit func(*Config)
	}{
		{"version", func(c *Config) { c.Version = 2 }},
		{"zero concurrency", func(c *Config) { c.RunOnStaged.Concurrency = 0 }},
		{"empty name", func(c *Config) { c.RunOnStaged.Tasks[0].Name = "" }},
		{"duplicate name", func(c *Config) { c.RunOnStaged.Tasks = append(c.RunOnStaged.Tasks, c.RunOnStaged.Tasks[0]) }},
		{"empty include", func(c *Config) { c.RunOnStaged.Tasks[0].Include = nil }},
		{"missing commands", func(c *Config) { c.RunOnStaged.Tasks[0].Commands = nil }},
		{"empty command", func(c *Config) { c.RunOnStaged.Tasks[0].Commands = [][]string{{}} }},
		{"empty executable", func(c *Config) { c.RunOnStaged.Tasks[0].Commands = [][]string{{""}} }},
		{"unknown hook", func(c *Config) { c.Hooks = Hooks{"fsmonitor-watchmanv2": {{"tool"}}} }},
		{"empty hook command", func(c *Config) { c.Hooks = Hooks{"pre-push": {{}}} }},
	}
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			value := base()
			check.edit(&value)
			if err := value.Validate(t.TempDir()); err == nil {
				t.Fatal("invalid value was accepted")
			}
		})
	}
}

func TestValidationRejectsCwdEscapeAndReservedEnv(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	value := Config{Version: 1, RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
		Name: "task", Include: []string{"x"}, Commands: [][]string{{"tool"}}, Cwd: "../outside",
	}}}}
	if err := value.Validate(dir); err == nil {
		t.Fatal("parent traversal was accepted")
	}
	value.RunOnStaged.Tasks[0].Cwd = "link"
	if err := value.Validate(dir); err == nil {
		t.Fatal("symlink escape was accepted")
	}
	value.RunOnStaged.Tasks[0].Cwd = ""
	value.RunOnStaged.Tasks[0].Env = testEnv(map[string]string{"GIT_INDEX_FILE": "x"})
	if err := value.Validate(dir); err == nil {
		t.Fatal("reserved environment key was accepted")
	}
}

func TestDecodedHooksAreNonNilAndValidateEveryCommand(t *testing.T) {
	value, err := Decode([]byte("version: 1\nhooks:\n  pre-commit: [[pre]]\n  commit-msg: [[commit]]\n  pre-push: [[push]]\n"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if value.Hooks == nil || len(value.Hooks) != 3 {
		t.Fatalf("decoded hooks = %#v", value.Hooks)
	}
	if got := value.HookNames(); !reflect.DeepEqual(got, []string{"commit-msg", "pre-commit", "pre-push"}) {
		t.Fatalf("HookNames() = %v", got)
	}
	for _, name := range []string{"pre-commit", "commit-msg", "pre-push"} {
		invalid := value
		invalid.Hooks = Hooks{name: {{}}}
		if err := invalid.Validate(t.TempDir()); err == nil {
			t.Fatalf("empty %s command was accepted", name)
		}
	}
}

func TestCwdValidationHandlesExistingMissingAndInvalidPaths(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "existing"), 0o755); err != nil {
		t.Fatal(err)
	}
	base := func(cwd string) Config {
		return Config{Version: 1, RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
			Name: "task", Include: []string{"x"}, Cwd: cwd, Commands: [][]string{{"tool"}},
		}}}}
	}
	for _, cwd := range []string{"", "existing", "missing"} {
		if err := base(cwd).Validate(dir); err != nil {
			t.Fatalf("cwd %q rejected: %v", cwd, err)
		}
	}
	for _, cwd := range []string{"/absolute", `nested\\dir`, `C:\\absolute`, `C:relative`} {
		if err := base(cwd).Validate(dir); err == nil {
			t.Fatalf("invalid cwd %q was accepted", cwd)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := base("file").Validate(dir); err == nil {
		t.Fatal("non-directory cwd was accepted")
	}
	if err := base("file/sub").Validate(dir); !errors.Is(err, ErrInvalidRunOnStagedCwd) {
		t.Fatalf("cwd beneath a file error = %v, want ErrInvalidRunOnStagedCwd", err)
	}
	if err := base("missing").Validate(""); err != nil {
		t.Fatalf("empty work root rejected: %v", err)
	}
	missingRoot := filepath.Join(t.TempDir(), "missing-root")
	if _, err := Decode([]byte("version: 1\nrun-on-staged:\n  tasks:\n    - name: task\n      include: [x]\n      cwd: child\n      commands: [[tool]]\n"), missingRoot); err == nil {
		t.Fatal("missing work root was accepted")
	}
}

func TestEnvKeyValidationRejectsEveryNonNameForm(t *testing.T) {
	for _, key := range []string{"", "1START", "bad-key", "café", "GIT_INDEX_FILE", "gIt_home"} {
		value := Config{Version: 1, RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
			Name: "task", Include: []string{"x"}, Commands: [][]string{{"tool"}},
			Env: testEnv(map[string]string{key: "value"}),
		}}}}
		if err := value.Validate(t.TempDir()); err == nil {
			t.Fatalf("invalid environment key %q was accepted", key)
		}
	}
}

func TestValidationDiagnosticsDoNotExposeUnsafeValues(t *testing.T) {
	value := Config{
		Version: 1,
		RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
			Name: "task", Include: []string{"x"}, Commands: [][]string{{"tool"}},
			Env: testEnv(map[string]string{"SECRET_ENV_VALUE": "x"}),
		}}},
		Hooks: Hooks{"foreign-secret-hook": {{"tool"}}},
	}
	err := value.Validate(t.TempDir())
	if err == nil || strings.Contains(err.Error(), "foreign-secret-hook") || strings.Contains(err.Error(), "SECRET_ENV_VALUE") {
		t.Fatalf("unsafe validation diagnostic: %v", err)
	}
}

func TestValidateHookCommandPlaceholderBoundary(t *testing.T) {
	allowed := []struct {
		name    string
		command []string
	}{
		{"whole args", []string{"commitlint", "--edit", "{args}"}},
		{"repeated whole args", []string{"tool", "{args}", "{args}"}},
		{"json argv", []string{"tool", "--set", `{"key":"value"}`}},
		{"single braces", []string{"tool", "{}"}},
		{"literal spaced braces", []string{"tool", "{ not an identifier }"}},
		{"plain arguments", []string{"tool", "plain", "-x"}},
	}
	for _, tc := range allowed {
		t.Run("allowed/"+tc.name, func(t *testing.T) {
			if err := ValidateHookCommand(tc.command); err != nil {
				t.Fatalf("ValidateHookCommand(%q) = %v", tc.command, err)
			}
		})
	}

	rejected := []struct {
		name    string
		command []string
	}{
		{"empty", nil},
		{"empty executable", []string{""}},
		{"placeholder executable", []string{"{args}"}},
		{"embedded placeholder executable", []string{"pre{args}"}},
		{"mismatched files", []string{"tool", "{files}"}},
		{"unknown", []string{"tool", "{nope}"}},
		{"embedded", []string{"tool", "pre{args}post"}},
		{"adjacent embedded", []string{"tool", "{args}{args}"}},
	}
	for _, tc := range rejected {
		t.Run("rejected/"+tc.name, func(t *testing.T) {
			if err := ValidateHookCommand(tc.command); err == nil {
				t.Fatalf("ValidateHookCommand(%q) accepted", tc.command)
			}
		})
	}
}

func TestValidateRunOnStagedCommandPlaceholderBoundary(t *testing.T) {
	base := func(commands [][]string) Config {
		return Config{Version: 1, RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
			Name: "task", Include: []string{"**/*"}, Commands: commands,
		}}}}
	}
	allowed := []struct {
		name     string
		commands [][]string
	}{
		{"files", [][]string{{"gofmt", "-w", "{files}"}}},
		{"plain", [][]string{{"go", "test", "./..."}}},
		{"json", [][]string{{"tool", "--set", `{"key":"value"}`}}},
	}
	for _, tc := range allowed {
		t.Run("allowed/"+tc.name, func(t *testing.T) {
			if err := base(tc.commands).Validate(t.TempDir()); err != nil {
				t.Fatalf("Validate = %v", err)
			}
		})
	}
	rejected := []struct {
		name     string
		commands [][]string
	}{
		{"args", [][]string{{"tool", "{args}"}}},
		{"unknown", [][]string{{"tool", "{nope}"}}},
		{"embedded", [][]string{{"tool", "pre{files}post"}}},
		{"executable", [][]string{{"{files}"}}},
	}
	for _, tc := range rejected {
		t.Run("rejected/"+tc.name, func(t *testing.T) {
			if err := base(tc.commands).Validate(t.TempDir()); err == nil {
				t.Fatalf("Validate accepted %v", tc.commands)
			}
		})
	}
}

func TestValidateHookCommandBoundaryThroughConfig(t *testing.T) {
	base := func(hooks Hooks) Config {
		return Config{Version: 1, RunOnStaged: RunOnStaged{Concurrency: 1}, Hooks: hooks}
	}
	if err := base(Hooks{"commit-msg": {{"commitlint", "--edit", "{args}"}}}).Validate(t.TempDir()); err != nil {
		t.Fatalf("whole args hook rejected: %v", err)
	}
	for _, hooks := range []Hooks{
		{"pre-commit": {{"tool", "{files}"}}},
		{"pre-commit": {{"tool", "pre{args}"}}},
		{"pre-commit": {{"{args}"}}},
	} {
		if err := base(hooks).Validate(t.TempDir()); err == nil {
			t.Fatalf("Validate accepted hook %v", hooks)
		}
	}
}

func TestPlaceholderGrammar(t *testing.T) {
	stagedConfig := func(commands [][]string) Config {
		return Config{
			Version: 1,
			RunOnStaged: RunOnStaged{Concurrency: 1, Tasks: []RunOnStagedTask{{
				Name: "task", Include: []string{"**/*"}, Commands: commands,
			}}},
			Hooks: Hooks{"pre-commit": {{"tool", "{args}"}}},
		}
	}
	for _, literal := range []string{"{1}", "{a.b}", "{}"} {
		t.Run("literal/"+literal, func(t *testing.T) {
			if err := ValidateHookCommand([]string{"tool", literal}); err != nil {
				t.Fatalf("ValidateHookCommand literal %q = %v", literal, err)
			}
			if err := stagedConfig([][]string{{"tool", literal}}).Validate(t.TempDir()); err != nil {
				t.Fatalf("Run on Staged literal %q = %v", literal, err)
			}
		})
	}
	if err := ValidateHookCommand([]string{"tool", "{foo}"}); err == nil {
		t.Fatal("ValidateHookCommand accepted unsupported placeholder {foo}")
	}
	if err := stagedConfig([][]string{{"tool", "{foo}"}}).Validate(t.TempDir()); err == nil {
		t.Fatal("Run on Staged accepted unsupported placeholder {foo}")
	}
	if err := ValidateHookCommand([]string{"{foo}"}); err == nil {
		t.Fatal("ValidateHookCommand accepted placeholder executable {foo}")
	}
}

func testEnv(values map[string]string) coreconfig.Env {
	return coreconfig.NewEnv(values)
}

func writeFile(t *testing.T, dir, name, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}
