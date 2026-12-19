package runonstaged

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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outelier/core/execx"
)

// TestHelperProcess is the real child process used by the scheduler tests. It
// is inert unless RUN_ON_STAGED_EXECUTE_HELPER is set, which only the test fixtures
// set through PlannedTask.Env.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("RUN_ON_STAGED_EXECUTE_HELPER") != "1" {
		return
	}
	args := schedulerHelperArgs(os.Args)
	if len(args) == 0 {
		os.Exit(2)
	}
	switch args[0] {
	case "emit":
		if len(args) < 3 {
			os.Exit(2)
		}
		switch args[1] {
		case "out":
			helperFprintln(os.Stdout, args[2])
		case "err":
			helperFprintln(os.Stderr, args[2])
		case "both":
			helperFprintln(os.Stdout, args[2])
			helperFprintln(os.Stderr, args[2])
		default:
			os.Exit(2)
		}
	case "emit-lines":
		count, err := strconv.Atoi(args[1])
		if err != nil {
			os.Exit(2)
		}
		label := args[2]
		for i := 0; i < count; i++ {
			helperFprintf(os.Stdout, "%s-out-%03d\n", label, i)
			helperFprintf(os.Stderr, "%s-err-%03d\n", label, i)
		}
	case "no-final-newline":
		helperFprint(os.Stdout, args[1])
		helperFprint(os.Stderr, args[1])
	case "mark":
		if err := os.WriteFile(args[1], []byte("started"), 0o600); err != nil {
			os.Exit(1)
		}
		helperFprintln(os.Stdout, args[2])
	case "ready-wait":
		if err := os.WriteFile(args[1], []byte("ready"), 0o600); err != nil {
			os.Exit(1)
		}
		if !schedulerHelperWait(args[2]) {
			helperFprintln(os.Stderr, "barrier timeout")
			os.Exit(1)
		}
	case "ready-wait-end":
		if err := os.WriteFile(args[1], []byte("ready"), 0o600); err != nil {
			os.Exit(1)
		}
		if !schedulerHelperWait(args[2]) {
			helperFprintln(os.Stderr, "barrier timeout")
			os.Exit(1)
		}
		if err := os.WriteFile(args[3], []byte("end"), 0o600); err != nil {
			os.Exit(1)
		}
	case "require-end":
		if err := os.WriteFile(args[3], []byte("started"), 0o600); err != nil {
			os.Exit(1)
		}
		if _, err := os.Stat(args[1]); err != nil {
			_ = os.WriteFile(args[2], []byte("overlap"), 0o600)
		}
		helperFprintln(os.Stdout, "started")
	case "wait-file-fail":
		if !schedulerHelperWait(args[1]) {
			helperFprintln(os.Stderr, "barrier timeout")
			os.Exit(1)
		}
		helperFprintln(os.Stderr, args[2])
		os.Exit(7)
	case "fail":
		if len(args) < 2 {
			os.Exit(2)
		}
		helperFprintln(os.Stderr, args[1])
		os.Exit(7)
	case "require-end-end":
		if len(args) < 5 {
			os.Exit(2)
		}
		if err := os.WriteFile(args[3], []byte("started"), 0o600); err != nil {
			os.Exit(1)
		}
		if _, err := os.Stat(args[1]); err != nil {
			_ = os.WriteFile(args[2], []byte("overlap"), 0o600)
		}
		if err := os.WriteFile(args[4], []byte("end"), 0o600); err != nil {
			os.Exit(1)
		}
		helperFprintln(os.Stdout, "started")
	case "batch-record", "batch-fail":
		if len(args) < 3 {
			os.Exit(2)
		}
		file, err := os.OpenFile(args[1], os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			os.Exit(2)
		}
		if _, err := file.WriteString(args[2] + ":" + strings.Join(args[3:], ",") + "\n"); err != nil {
			_ = file.Close()
			os.Exit(2)
		}
		if err := file.Close(); err != nil {
			os.Exit(2)
		}
		if args[0] == "batch-fail" {
			helperFprintln(os.Stderr, args[2])
			os.Exit(7)
		}
	case "env":
		helperFprintln(os.Stdout, os.Getenv(args[1]))
	default:
		os.Exit(2)
	}
	os.Exit(0)
}

func helperFprint(w io.Writer, args ...any) {
	if _, err := fmt.Fprint(w, args...); err != nil {
		os.Exit(1)
	}
}

func helperFprintln(w io.Writer, args ...any) {
	if _, err := fmt.Fprintln(w, args...); err != nil {
		os.Exit(1)
	}
}

func helperFprintf(w io.Writer, format string, args ...any) {
	if _, err := fmt.Fprintf(w, format, args...); err != nil {
		os.Exit(1)
	}
}

func schedulerHelperArgs(args []string) []string {
	for i, arg := range args {
		if arg == "--" && i+1 < len(args) {
			return args[i+1:]
		}
	}
	return nil
}

func schedulerHelperWait(path string) bool {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return false
}

func schedulerSet(paths ...string) map[string]struct{} {
	if len(paths) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		set[path] = struct{}{}
	}
	return set
}

func schedulerHelperCommand(t *testing.T, mode string, args ...string) []string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv := []string{exe, "-test.run=^TestHelperProcess$", "--", mode}
	return append(argv, args...)
}

// schedulerHelperEnv builds the environment for one scheduler helper task.
// Outside coverage it only enables the helper. Under coverage each helper
// task gets its own test-owned GOCOVERDIR that is removed with the test, so
// concurrent helper exits never race on shared coverage metadata and no
// caller-owned path is touched. Caller entries stay last and override the
// base entries exactly as task.Env does.
func schedulerHelperEnv(t *testing.T, env ...string) []string {
	t.Helper()
	entries := []string{"RUN_ON_STAGED_EXECUTE_HELPER=1"}
	if dir := schedulerHelperCoverageDir(t, env); dir != "" {
		entries = append(entries, "GOCOVERDIR="+dir)
	}
	return append(entries, env...)
}

func schedulerHelperCoverageDir(t *testing.T, callerEnv []string) string {
	t.Helper()
	if testing.CoverMode() == "" {
		return ""
	}
	for _, entry := range callerEnv {
		key, _, _ := strings.Cut(entry, "=")
		if key == "GOCOVERDIR" || (runtime.GOOS == "windows" && strings.EqualFold(key, "GOCOVERDIR")) {
			return ""
		}
	}
	return t.TempDir()
}

func schedulerHelperTask(t *testing.T, name string, matched, env []string, mode string, args ...string) PlannedTask {
	t.Helper()
	return PlannedTask{
		Name:     name,
		Env:      schedulerHelperEnv(t, env...),
		Commands: [][]string{schedulerHelperCommand(t, mode, args...)},
		Matched:  schedulerSet(matched...),
	}
}

type schedulerResult struct {
	summaries []TaskSummary
	err       error
}

func schedulerStart(ctx context.Context, tasks []PlannedTask, concurrency int, stdout, stderr *bytes.Buffer) <-chan schedulerResult {
	done := make(chan schedulerResult, 1)
	go func() {
		var out, errOut = stdout, stderr
		if out == nil {
			out = &bytes.Buffer{}
		}
		if errOut == nil {
			errOut = &bytes.Buffer{}
		}
		summaries, err := runTasks(ctx, tasks, concurrency, out, errOut)
		done <- schedulerResult{summaries: summaries, err: err}
	}()
	return done
}

func schedulerAwait(t *testing.T, done <-chan schedulerResult) schedulerResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(15 * time.Second):
		t.Fatal("runTasks did not return")
		return schedulerResult{}
	}
}

func schedulerWaitFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	if !schedulerWaitFileOrTimeout(path, timeout) {
		t.Fatalf("timed out waiting for %s", path)
	}
}

func schedulerWaitFileOrTimeout(path string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func schedulerWriteFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("release"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func schedulerFileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestRunTasksDeclarationOrderStatusesAndPrefixes(t *testing.T) {
	tasks := []PlannedTask{
		schedulerHelperTask(t, "one", nil, nil, "emit", "out", "alpha"),
		schedulerHelperTask(t, "two", nil, nil, "emit", "err", "beta"),
		schedulerHelperTask(t, "three", nil, nil, "emit", "both", "gamma"),
	}
	var stdout, stderr bytes.Buffer
	summaries, err := runTasks(context.Background(), tasks, 1, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	wantNames := []string{"one", "two", "three"}
	if len(summaries) != len(wantNames) {
		t.Fatalf("summaries = %d, want %d", len(summaries), len(wantNames))
	}
	for i, want := range wantNames {
		if summaries[i].Name != want {
			t.Fatalf("summary %d name = %q, want %q", i, summaries[i].Name, want)
		}
		if summaries[i].Status != StatusPassed {
			t.Fatalf("summary %d status = %q, want %q", i, summaries[i].Status, StatusPassed)
		}
		if summaries[i].DurationMS < 0 {
			t.Fatalf("summary %d duration = %d", i, summaries[i].DurationMS)
		}
	}
	if got, want := stdout.String(), "[one] alpha\n[three] gamma\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if got, want := stderr.String(), "[two] beta\n[three] gamma\n"; got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}
}

func TestTaskSummaryJSONFieldNames(t *testing.T) {
	encoded, err := json.Marshal(TaskSummary{Name: "build", Status: StatusPassed, DurationMS: 12})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(encoded), `{"name":"build","status":"passed","duration_ms":12}`; got != want {
		t.Fatalf("json = %s, want %s", got, want)
	}
}

func TestRunTasksPreservesUnterminatedLinesOnBothStreams(t *testing.T) {
	task := schedulerHelperTask(t, "tail", nil, nil, "no-final-newline", "unterminated")
	var stdout, stderr bytes.Buffer
	summaries, err := runTasks(context.Background(), []PlannedTask{task}, 1, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if summaries[0].Status != StatusPassed {
		t.Fatalf("status = %q", summaries[0].Status)
	}
	if got, want := stdout.String(), "[tail] unterminated"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if got, want := stderr.String(), "[tail] unterminated"; got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}
}

func TestRunTasksConcurrentDisjointTasksOverlap(t *testing.T) {
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	readyA := filepath.Join(dir, "ready-a")
	readyB := filepath.Join(dir, "ready-b")
	tasks := []PlannedTask{
		schedulerHelperTask(t, "a", []string{"a.go"}, nil, "ready-wait", readyA, release),
		schedulerHelperTask(t, "b", []string{"b.go"}, nil, "ready-wait", readyB, release),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := schedulerStart(ctx, tasks, 2, nil, nil)
	schedulerWaitFile(t, readyA, 10*time.Second)
	schedulerWaitFile(t, readyB, 10*time.Second)
	schedulerWriteFile(t, release)
	result := schedulerAwait(t, done)
	if result.err != nil {
		t.Fatal(result.err)
	}
	for _, summary := range result.summaries {
		if summary.Status != StatusPassed {
			t.Fatalf("%s status = %q, want %q", summary.Name, summary.Status, StatusPassed)
		}
	}
}

func TestRunTasksOverlappingChainSerializesInDeclarationOrder(t *testing.T) {
	dir := t.TempDir()
	readyA := filepath.Join(dir, "ready-a")
	releaseA := filepath.Join(dir, "release-a")
	endA := filepath.Join(dir, "end-a")
	startedB := filepath.Join(dir, "started-b")
	endB := filepath.Join(dir, "end-b")
	startedC := filepath.Join(dir, "started-c")
	violationB := filepath.Join(dir, "violation-b")
	violationC := filepath.Join(dir, "violation-c")
	tasks := []PlannedTask{
		schedulerHelperTask(t, "a", []string{"pair-a.go"}, nil, "ready-wait-end", readyA, releaseA, endA),
		schedulerHelperTask(t, "b", []string{"pair-a.go", "pair-b.go"}, nil, "require-end-end", endA, violationB, startedB, endB),
		schedulerHelperTask(t, "c", []string{"pair-b.go"}, nil, "require-end", endB, violationC, startedC),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := schedulerStart(ctx, tasks, 3, nil, nil)
	schedulerWaitFile(t, readyA, 10*time.Second)
	if schedulerWaitFileOrTimeout(startedB, 250*time.Millisecond) {
		t.Fatal("task b started while overlapping task a was still running")
	}
	if schedulerWaitFileOrTimeout(startedC, 250*time.Millisecond) {
		t.Fatal("task c started before overlapping task b completed")
	}
	schedulerWriteFile(t, releaseA)
	result := schedulerAwait(t, done)
	if result.err != nil {
		t.Fatal(result.err)
	}
	if schedulerFileExists(violationB) || schedulerFileExists(violationC) {
		t.Fatal("overlapping chain observed a completion-order violation")
	}
	if !schedulerFileExists(startedB) || !schedulerFileExists(startedC) {
		t.Fatal("overlapping chain tasks did not all start")
	}
	for _, summary := range result.summaries {
		if summary.Status != StatusPassed {
			t.Fatalf("%s status = %q, want %q", summary.Name, summary.Status, StatusPassed)
		}
	}
}

func TestRunTasksExecutesCommandsSequentiallyAndStopsAfterFailure(t *testing.T) {
	t.Run("passing commands run in plan order", func(t *testing.T) {
		task := PlannedTask{
			Name: "ordered",
			Env:  schedulerHelperEnv(t),
			Commands: [][]string{
				schedulerHelperCommand(t, "emit", "out", "one"),
				schedulerHelperCommand(t, "emit", "out", "two"),
				schedulerHelperCommand(t, "emit", "out", "three"),
			},
		}
		var stdout, stderr bytes.Buffer
		summaries, err := runTasks(context.Background(), []PlannedTask{task}, 1, &stdout, &stderr)
		if err != nil {
			t.Fatal(err)
		}
		if summaries[0].Status != StatusPassed {
			t.Fatalf("status = %q, want %q", summaries[0].Status, StatusPassed)
		}
		if got, want := stdout.String(), "[ordered] one\n[ordered] two\n[ordered] three\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		if stderr.Len() != 0 {
			t.Fatalf("stderr = %q, want empty", stderr.String())
		}
	})

	t.Run("first failure stops remaining commands", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "must-not-run")
		task := PlannedTask{
			Name: "stop",
			Env:  schedulerHelperEnv(t),
			Commands: [][]string{
				schedulerHelperCommand(t, "emit", "out", "first"),
				schedulerHelperCommand(t, "fail", "boom"),
				schedulerHelperCommand(t, "mark", marker, "after"),
			},
		}
		var stdout, stderr bytes.Buffer
		summaries, err := runTasks(context.Background(), []PlannedTask{task}, 1, &stdout, &stderr)
		var taskErr *TaskError
		if !errors.As(err, &taskErr) || taskErr.Name != "stop" || taskErr.Code != 7 {
			t.Fatalf("error = %v, want TaskError for stop exit 7", err)
		}
		if summaries[0].Status != StatusFailed {
			t.Fatalf("status = %q, want %q", summaries[0].Status, StatusFailed)
		}
		if got, want := stdout.String(), "[stop] first\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		if got, want := stderr.String(), "[stop] boom\n"; got != want {
			t.Fatalf("stderr = %q, want %q", got, want)
		}
		if schedulerFileExists(marker) {
			t.Fatal("scheduler ran a command after the first failed command")
		}
	})
}

func TestRunTaskExecutesExpandedBatchesInPlanOrderAndStopsAtFirstFailure(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "batches.log")
	task := PlannedTask{
		Name: "batches",
		Env:  schedulerHelperEnv(t),
		Commands: [][]string{
			schedulerHelperCommand(t, "batch-record", logPath, "batch-1", "a.go", "b.go"),
			schedulerHelperCommand(t, "batch-record", logPath, "batch-2", "c.go"),
			schedulerHelperCommand(t, "batch-fail", logPath, "batch-3", "d.go"),
			schedulerHelperCommand(t, "batch-record", logPath, "batch-4", "e.go"),
			schedulerHelperCommand(t, "batch-record", logPath, "command-5", "f.go"),
		},
	}
	var stdout, stderr bytes.Buffer
	summaries, err := runTasks(context.Background(), []PlannedTask{task}, 1, &stdout, &stderr)
	var taskErr *TaskError
	if !errors.As(err, &taskErr) || taskErr.Name != "batches" || taskErr.Code != 7 {
		t.Fatalf("error = %v, want TaskError for batches exit 7", err)
	}
	if summaries[0].Status != StatusFailed {
		t.Fatalf("status = %q, want %q", summaries[0].Status, StatusFailed)
	}
	if got, want := stderr.String(), "[batches] batch-3\n"; got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), "batch-1:a.go,b.go\nbatch-2:c.go\nbatch-3:d.go\n"; got != want {
		t.Fatalf("batch execution log = %q, want %q", got, want)
	}
}

func TestRunTasksSerializesIntersectingTasks(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	release := filepath.Join(dir, "release")
	end := filepath.Join(dir, "end")
	started := filepath.Join(dir, "started")
	violation := filepath.Join(dir, "violation")
	tasks := []PlannedTask{
		schedulerHelperTask(t, "a", []string{"shared.go"}, nil, "ready-wait-end", ready, release, end),
		schedulerHelperTask(t, "b", []string{"shared.go"}, nil, "require-end", end, violation, started),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := schedulerStart(ctx, tasks, 2, nil, nil)
	schedulerWaitFile(t, ready, 10*time.Second)
	early := schedulerWaitFileOrTimeout(started, 250*time.Millisecond)
	schedulerWriteFile(t, release)
	result := schedulerAwait(t, done)
	if result.err != nil {
		t.Fatal(result.err)
	}
	if early {
		t.Fatal("intersecting task started while its earlier blocker was still running")
	}
	if schedulerFileExists(violation) {
		t.Fatal("intersecting task observed no completion marker from its blocker")
	}
	if !schedulerFileExists(started) {
		t.Fatal("second intersecting task never started")
	}
	for _, summary := range result.summaries {
		if summary.Status != StatusPassed {
			t.Fatalf("%s status = %q, want %q", summary.Name, summary.Status, StatusPassed)
		}
	}
}

func TestRunTasksConcurrencyOneRunsSerially(t *testing.T) {
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	readyA := filepath.Join(dir, "ready-a")
	readyB := filepath.Join(dir, "ready-b")
	tasks := []PlannedTask{
		schedulerHelperTask(t, "a", []string{"a.go"}, nil, "ready-wait", readyA, release),
		schedulerHelperTask(t, "b", []string{"b.go"}, nil, "ready-wait", readyB, release),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := schedulerStart(ctx, tasks, 1, nil, nil)
	schedulerWaitFile(t, readyA, 10*time.Second)
	if schedulerWaitFileOrTimeout(readyB, 200*time.Millisecond) {
		t.Fatal("second task started while concurrency was one")
	}
	schedulerWriteFile(t, release)
	result := schedulerAwait(t, done)
	if result.err != nil {
		t.Fatal(result.err)
	}
	if !schedulerFileExists(readyB) {
		t.Fatal("serialized second task never ran")
	}
	for _, summary := range result.summaries {
		if summary.Status != StatusPassed {
			t.Fatalf("%s status = %q, want %q", summary.Name, summary.Status, StatusPassed)
		}
	}
}

func TestRunTasksFailureCancelsRunningAndPending(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	never := filepath.Join(dir, "never")
	startedC := filepath.Join(dir, "started-c")
	tasks := []PlannedTask{
		schedulerHelperTask(t, "a", []string{"a.go"}, nil, "ready-wait", ready, never),
		schedulerHelperTask(t, "b", []string{"b.go"}, []string{"SCHED_SECRET=topsecret"}, "wait-file-fail", ready, "boom"),
		schedulerHelperTask(t, "c", []string{"c.go"}, nil, "mark", startedC, "never"),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var stdout, stderr bytes.Buffer
	done := schedulerStart(ctx, tasks, 2, &stdout, &stderr)
	result := schedulerAwait(t, done)

	var taskErr *TaskError
	if !errors.As(result.err, &taskErr) {
		t.Fatalf("error = %T %v, want *TaskError", result.err, result.err)
	}
	if taskErr.Name != "b" || taskErr.Code != 7 {
		t.Fatalf("task error = %#v", taskErr)
	}
	if strings.Contains(result.err.Error(), "boom") {
		t.Fatalf("orchestration error duplicated child stderr: %q", result.err)
	}
	if strings.Contains(result.err.Error(), "topsecret") {
		t.Fatalf("orchestration error exposed task environment: %q", result.err)
	}
	if got := strings.Count(stderr.String(), "boom"); got != 1 {
		t.Fatalf("child stderr occurrences = %d, want 1: %q", got, stderr.String())
	}
	if got, want := stderr.String(), "[b] boom\n"; got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", stdout.String())
	}
	if schedulerFileExists(startedC) {
		t.Fatal("scheduler launched a pending task after failure was known")
	}
	wantStatuses := []string{StatusCanceled, StatusFailed, StatusCanceled}
	for i, want := range wantStatuses {
		if result.summaries[i].Status != want {
			t.Fatalf("%s status = %q, want %q", result.summaries[i].Name, result.summaries[i].Status, want)
		}
	}
	if result.summaries[2].DurationMS != 0 {
		t.Fatalf("never-started duration = %d, want 0", result.summaries[2].DurationMS)
	}
}

func TestRunTasksParentCancellationCancelsAll(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	release := filepath.Join(dir, "release")
	tasks := []PlannedTask{
		schedulerHelperTask(t, "a", []string{"a.go"}, nil, "ready-wait", ready, release),
		schedulerHelperTask(t, "b", []string{"b.go"}, nil, "emit", "out", "b"),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := schedulerStart(ctx, tasks, 1, nil, nil)
	schedulerWaitFile(t, ready, 10*time.Second)
	cancel()
	result := schedulerAwait(t, done)
	if !errors.Is(result.err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", result.err)
	}
	for _, summary := range result.summaries {
		if summary.Status != StatusCanceled {
			t.Fatalf("%s status = %q, want %q", summary.Name, summary.Status, StatusCanceled)
		}
	}
}

func TestRunTasksUsesTaskEnvironment(t *testing.T) {
	task := schedulerHelperTask(t, "env-task", nil, []string{"SCHED_ENV=value"}, "env", "SCHED_ENV")
	var stdout, stderr bytes.Buffer
	summaries, err := runTasks(context.Background(), []PlannedTask{task}, 1, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if summaries[0].Status != StatusPassed {
		t.Fatalf("status = %q", summaries[0].Status)
	}
	if got, want := stdout.String(), "[env-task] value\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

func TestRunTasksIsolatesHelperCoverageDirectories(t *testing.T) {
	inherited := os.Getenv("GOCOVERDIR")
	var dirs []string
	t.Run("isolated", func(t *testing.T) {
		tasks := []PlannedTask{
			schedulerHelperTask(t, "a", nil, nil, "env", "GOCOVERDIR"),
			schedulerHelperTask(t, "b", nil, nil, "env", "GOCOVERDIR"),
		}
		var stdout, stderr bytes.Buffer
		summaries, err := runTasks(context.Background(), tasks, 2, &stdout, &stderr)
		if err != nil {
			t.Fatal(err)
		}
		if stderr.Len() != 0 {
			t.Fatalf("stderr = %q, want empty", stderr.String())
		}
		for _, summary := range summaries {
			if summary.Status != StatusPassed {
				t.Fatalf("%s status = %q, want %q", summary.Name, summary.Status, StatusPassed)
			}
		}
		if got := os.Getenv("GOCOVERDIR"); got != inherited {
			t.Fatalf("process GOCOVERDIR = %q, want %q unchanged", got, inherited)
		}
		values := make(map[string]string, 2)
		for _, line := range strings.Split(stdout.String(), "\n") {
			if line == "" {
				continue
			}
			name, dir, ok := strings.Cut(strings.TrimPrefix(line, "["), "] ")
			if !ok {
				t.Fatalf("unexpected helper output %q", line)
			}
			values[name] = dir
		}
		if len(values) != 2 {
			t.Fatalf("helper coverage outputs = %v, want two", values)
		}
		if testing.CoverMode() == "" {
			for _, name := range []string{"a", "b"} {
				if values[name] != inherited {
					t.Fatalf("%s helper GOCOVERDIR = %q, want inherited %q without coverage", name, values[name], inherited)
				}
			}
			return
		}
		base := os.Getenv("GOTMPDIR")
		if base == "" {
			base = os.TempDir()
		}
		seen := make(map[string]string, 2)
		for _, name := range []string{"a", "b"} {
			dir := values[name]
			if dir == "" {
				t.Fatalf("%s helper GOCOVERDIR is empty", name)
			}
			if dir == inherited {
				t.Fatalf("%s helper inherited shared GOCOVERDIR %q", name, dir)
			}
			if other, duplicate := seen[dir]; duplicate {
				t.Fatalf("%s and %s helpers share GOCOVERDIR %q", name, other, dir)
			}
			seen[dir] = name
			info, err := os.Stat(dir)
			if err != nil {
				t.Fatalf("%s helper GOCOVERDIR %q: %v", name, dir, err)
			}
			if !info.IsDir() {
				t.Fatalf("%s helper GOCOVERDIR %q is not a directory", name, dir)
			}
			rel, err := filepath.Rel(base, dir)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				t.Fatalf("%s helper GOCOVERDIR %q is outside test temp root %q", name, dir, base)
			}
			dirs = append(dirs, dir)
		}
	})
	for _, dir := range dirs {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("helper GOCOVERDIR %q was not cleaned up: %v", dir, err)
		}
	}
}

func TestRunTasksSchedulerHelperHonorsCallerCoverageEnvironment(t *testing.T) {
	parent := t.TempDir()
	caller := filepath.Join(parent, "caller-gocoverdir")
	if err := os.Mkdir(caller, 0o755); err != nil {
		t.Fatal(err)
	}
	inherited, hadInherited := os.LookupEnv("GOCOVERDIR")
	task := schedulerHelperTask(t, "caller", nil, []string{"GOCOVERDIR=" + caller}, "env", "GOCOVERDIR")
	if got, want := task.Env, []string{"RUN_ON_STAGED_EXECUTE_HELPER=1", "GOCOVERDIR=" + caller}; strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("task Env = %q, want %q", got, want)
	}
	var stdout, stderr bytes.Buffer
	summaries, err := runTasks(context.Background(), []PlannedTask{task}, 1, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if summaries[0].Status != StatusPassed {
		t.Fatalf("status = %q, want %q", summaries[0].Status, StatusPassed)
	}
	if got, want := stdout.String(), "[caller] "+caller+"\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
	gotInherited, gotHadInherited := os.LookupEnv("GOCOVERDIR")
	if gotInherited != inherited || gotHadInherited != hadInherited {
		t.Fatalf("process GOCOVERDIR = %q (set %t), want %q (set %t)", gotInherited, gotHadInherited, inherited, hadInherited)
	}
	after, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 || after[0].Name() != "caller-gocoverdir" {
		t.Fatalf("caller parent entries = %v, want only caller-gocoverdir", after)
	}
}

func TestRunTasksSchedulerHelperCoverageFollowsCoverMode(t *testing.T) {
	task := schedulerHelperTask(t, "plain", nil, []string{"SCHED_ENV=value"}, "env", "SCHED_ENV")
	var coverageEntries []string
	for _, entry := range task.Env {
		if strings.HasPrefix(entry, "GOCOVERDIR=") {
			coverageEntries = append(coverageEntries, entry)
		}
	}
	if testing.CoverMode() == "" {
		if len(coverageEntries) != 0 {
			t.Fatalf("task Env unexpectedly contains %q without coverage", coverageEntries)
		}
	} else {
		if len(coverageEntries) != 1 {
			t.Fatalf("task Env coverage entries = %q, want one under coverage", coverageEntries)
		}
		dir := strings.TrimPrefix(coverageEntries[0], "GOCOVERDIR=")
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("helper GOCOVERDIR %q: %v", dir, err)
		}
		if !info.IsDir() {
			t.Fatalf("helper GOCOVERDIR %q is not a directory", dir)
		}
	}
	var stdout, stderr bytes.Buffer
	summaries, err := runTasks(context.Background(), []PlannedTask{task}, 1, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if summaries[0].Status != StatusPassed {
		t.Fatalf("status = %q, want %q", summaries[0].Status, StatusPassed)
	}
	if got, want := stdout.String(), "[plain] value\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
}

func TestRunTasksSchedulerHelpersDoNotMutateProcessEnvironmentInParallel(t *testing.T) {
	t.Parallel()
	before, hadBefore := os.LookupEnv("GOCOVERDIR")
	tasks := []PlannedTask{
		schedulerHelperTask(t, "a", nil, nil, "emit", "out", "a"),
		schedulerHelperTask(t, "b", nil, nil, "emit", "out", "b"),
	}
	seen := make(map[string]int, 2)
	for i, task := range tasks {
		var dir string
		for _, entry := range task.Env {
			if strings.HasPrefix(entry, "GOCOVERDIR=") {
				if dir != "" {
					t.Fatalf("task %d has duplicate GOCOVERDIR entries: %q", i, task.Env)
				}
				dir = strings.TrimPrefix(entry, "GOCOVERDIR=")
			}
		}
		if testing.CoverMode() == "" {
			if dir != "" {
				t.Fatalf("task %d unexpectedly has GOCOVERDIR %q without coverage", i, dir)
			}
			continue
		}
		if dir == "" {
			t.Fatalf("task %d is missing GOCOVERDIR under coverage", i)
		}
		if before != "" && dir == before {
			t.Fatalf("task %d inherited shared GOCOVERDIR %q", i, dir)
		}
		if other, duplicate := seen[dir]; duplicate {
			t.Fatalf("tasks %d and %d share GOCOVERDIR %q", other, i, dir)
		}
		seen[dir] = i
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("task %d GOCOVERDIR %q: %v", i, dir, err)
		}
		if !info.IsDir() {
			t.Fatalf("task %d GOCOVERDIR %q is not a directory", i, dir)
		}
	}
	var stdout, stderr bytes.Buffer
	summaries, err := runTasks(context.Background(), tasks, 2, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	for _, summary := range summaries {
		if summary.Status != StatusPassed {
			t.Fatalf("%s status = %q, want %q", summary.Name, summary.Status, StatusPassed)
		}
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
	after, hadAfter := os.LookupEnv("GOCOVERDIR")
	if before != after || hadBefore != hadAfter {
		t.Fatalf("process GOCOVERDIR = %q (set %t), want %q (set %t)", after, hadAfter, before, hadBefore)
	}
}

func TestRunTasksSameWriterPrefixesEveryLineAtomically(t *testing.T) {
	tasks := []PlannedTask{
		schedulerHelperTask(t, "a", []string{"a.go"}, nil, "emit-lines", "100", "a"),
		schedulerHelperTask(t, "b", []string{"b.go"}, nil, "emit-lines", "100", "b"),
	}
	var shared bytes.Buffer
	result, err := runTasks(context.Background(), tasks, 2, &shared, &shared)
	if err != nil {
		t.Fatal(err)
	}
	for _, summary := range result {
		if summary.Status != StatusPassed {
			t.Fatalf("%s status = %q", summary.Name, summary.Status)
		}
	}
	lines := strings.Split(shared.String(), "\n")
	count := 0
	for _, line := range lines {
		if line == "" {
			continue
		}
		count++
		name := ""
		switch {
		case strings.HasPrefix(line, "[a] "):
			name = "a"
		case strings.HasPrefix(line, "[b] "):
			name = "b"
		default:
			t.Fatalf("line lacks a task prefix: %q", line)
		}
		rest := strings.TrimPrefix(line, "["+name+"] ")
		parts := strings.SplitN(rest, "-", 3)
		if len(parts) != 3 || parts[0] != name || (parts[1] != "out" && parts[1] != "err") {
			t.Fatalf("garbled line %q", line)
		}
		if len(parts[2]) != 3 {
			t.Fatalf("garbled index in line %q", line)
		}
		if _, err := strconv.Atoi(parts[2]); err != nil {
			t.Fatalf("garbled index in line %q", line)
		}
	}
	if count != 400 {
		t.Fatalf("line count = %d, want 400", count)
	}
}

func TestRunTasksNonPositiveConcurrencyRunsSerially(t *testing.T) {
	tasks := []PlannedTask{
		schedulerHelperTask(t, "a", nil, nil, "emit", "out", "a"),
		schedulerHelperTask(t, "b", nil, nil, "emit", "out", "b"),
	}
	var stdout, stderr bytes.Buffer
	summaries, err := runTasks(context.Background(), tasks, 0, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	for _, summary := range summaries {
		if summary.Status != StatusPassed {
			t.Fatalf("%s status = %q", summary.Name, summary.Status)
		}
	}
	if got, want := stdout.String(), "[a] a\n[b] b\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

func TestRunTasksEmptyPlanReturnsEmptySlice(t *testing.T) {
	summaries, err := runTasks(context.Background(), nil, 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if summaries == nil || len(summaries) != 0 {
		t.Fatalf("summaries = %#v, want non-nil empty slice", summaries)
	}
}

func TestTaskErrorFormattingIsSafe(t *testing.T) {
	cause := errors.New("command missing from PATH=/secret/bin")
	taskErr := &TaskError{Name: "t", Command: "tool", cause: cause}
	if got, want := taskErr.Error(), `task "t" failed: tool could not run`; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
	if strings.Contains(taskErr.Error(), "PATH") || strings.Contains(taskErr.Error(), "command missing") {
		t.Fatalf("error exposed raw exec text: %q", taskErr.Error())
	}
	if !errors.Is(taskErr, cause) {
		t.Fatal("TaskError does not unwrap its cause")
	}
	if got, want := (&TaskError{Name: "t", Command: "tool"}).Error(), `task "t" failed`; got != want {
		t.Fatalf("empty error = %q, want %q", got, want)
	}
	if got, want := (&TaskError{Name: "t", Command: "tool", Code: 4}).Error(), `task "t" failed: tool exited with status 4`; got != want {
		t.Fatalf("exit error = %q, want %q", got, want)
	}
}

func TestTaskFailureFormattingOmitsChildStderr(t *testing.T) {
	exit := &taskFailure{command: "tool", cause: &execx.ExitError{Code: 7, Stderr: "secret"}}
	if got, want := exit.Error(), "tool exited with status 7"; got != want {
		t.Fatalf("exit formatting = %q, want %q", got, want)
	}
	if strings.Contains(exit.Error(), "secret") {
		t.Fatalf("exit formatting leaked stderr: %q", exit.Error())
	}
	if got, want := (&taskFailure{cause: errors.New("missing")}).Error(), "command could not run"; got != want {
		t.Fatalf("bare formatting = %q, want %q", got, want)
	}
	if got, want := (&taskFailure{command: "tool", cause: errors.New("missing")}).Error(), "tool could not run"; got != want {
		t.Fatalf("named formatting = %q, want %q", got, want)
	}
}

func TestCommandNameHandlesEmptyArgv(t *testing.T) {
	if got := commandName(nil); got != "" {
		t.Fatalf("commandName(nil) = %q", got)
	}
	if got := commandName([]string{"tool", "arg"}); got != "tool" {
		t.Fatalf("commandName = %q", got)
	}
}

func TestRunTaskHonorsPreCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	mu := &sync.Mutex{}
	err := runTask(ctx, PlannedTask{Commands: [][]string{{"tool"}}}, newLineWriter(mu, io.Discard, "t"), newLineWriter(mu, io.Discard, "t"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if got := taskStatus(err); got != StatusCanceled {
		t.Fatalf("status = %q, want %q", got, StatusCanceled)
	}
}

type schedulerErrorWriter struct{ err error }

func (w schedulerErrorWriter) Write([]byte) (int, error) { return 0, w.err }

type schedulerShortWriter struct{}

func (schedulerShortWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }

type schedulerFailSecondWriter struct {
	err    error
	writes int
}

func (w *schedulerFailSecondWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > 1 {
		return 0, w.err
	}
	return len(p), nil
}

func TestRunTasksReportsFlushFailure(t *testing.T) {
	boom := errors.New("flush failed")
	for _, tt := range []struct {
		name string
		out  io.Writer
		err  io.Writer
	}{
		{"stdout", schedulerErrorWriter{err: boom}, io.Discard},
		{"stderr", io.Discard, schedulerErrorWriter{err: boom}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			task := schedulerHelperTask(t, "tail", nil, nil, "no-final-newline", "tail")
			summaries, err := runTasks(context.Background(), []PlannedTask{task}, 1, tt.out, tt.err)
			var taskErr *TaskError
			if !errors.As(err, &taskErr) {
				t.Fatalf("error = %T %v, want *TaskError", err, err)
			}
			if summaries[0].Status != StatusFailed {
				t.Fatalf("status = %q, want %q", summaries[0].Status, StatusFailed)
			}
		})
	}
}

func TestLineWriterPropagatesWriteFailures(t *testing.T) {
	mu := &sync.Mutex{}
	boom := errors.New("write failed")
	failing := newLineWriter(mu, schedulerErrorWriter{err: boom}, "t")
	if _, err := failing.Write([]byte("line\n")); !errors.Is(err, boom) {
		t.Fatalf("line write error = %v, want boom", err)
	}
	tail := newLineWriter(mu, schedulerErrorWriter{err: boom}, "t")
	if _, err := tail.Write([]byte("tail")); err != nil {
		t.Fatalf("buffered write error = %v", err)
	}
	if err := tail.Flush(); !errors.Is(err, boom) {
		t.Fatalf("flush error = %v, want boom", err)
	}
	short := newLineWriter(mu, schedulerShortWriter{}, "t")
	if _, err := short.Write([]byte("line\n")); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write error = %v, want io.ErrShortWrite", err)
	}
	partial := newLineWriter(mu, schedulerErrorWriter{err: boom}, "t")
	if _, err := partial.Write(bytes.Repeat([]byte("x"), maxBufferedLine)); !errors.Is(err, boom) {
		t.Fatalf("partial flush error = %v, want boom", err)
	}
	chunk := newLineWriter(mu, &schedulerFailSecondWriter{err: boom}, "t")
	if _, err := chunk.Write([]byte("line\n")); !errors.Is(err, boom) {
		t.Fatalf("chunk write error = %v, want boom", err)
	}
}

func TestRunTasksTaskWithoutCommandsIsNoOp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	tasks := []PlannedTask{{Name: "empty", Matched: schedulerSet("a.txt")}}
	summaries, err := runTasks(context.Background(), tasks, 1, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0].Status != StatusPassed || summaries[0].DurationMS < 0 {
		t.Fatalf("summaries = %#v, want one passed task", summaries)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("output = %q / %q, want empty", stdout.String(), stderr.String())
	}
}

func TestRunControlFirstFailureWins(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	control := &runControl{cancel: cancel}
	first := &TaskError{Name: "a"}
	control.fail(first)
	control.fail(&TaskError{Name: "b"})
	if !control.isStopped() {
		t.Fatal("control did not latch stopped")
	}
	if control.err() != first {
		t.Fatalf("first error = %v, want the first failure", control.err())
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("failure did not cancel the shared context")
	}
}

func TestLineWriterBoundsUnterminatedOutput(t *testing.T) {
	var out bytes.Buffer
	writer := newLineWriter(&sync.Mutex{}, &out, "t")
	payload := bytes.Repeat([]byte("x"), maxBufferedLine*3+7)
	n, err := writer.Write(payload)
	if err != nil || n != len(payload) {
		t.Fatalf("Write = %d, %v; want %d, nil", n, err, len(payload))
	}
	if out.Len() == 0 {
		t.Fatal("expected oversized unterminated output to stream before Flush")
	}
	if len(writer.buf) > maxBufferedLine {
		t.Fatalf("buffered %d bytes, want at most %d", len(writer.buf), maxBufferedLine)
	}
	if err := writer.Flush(); err != nil {
		t.Fatal(err)
	}
	want := append([]byte("[t] "), payload...)
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("content length = %d, want %d", out.Len(), len(want))
	}
}
