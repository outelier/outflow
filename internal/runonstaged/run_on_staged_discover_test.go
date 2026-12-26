package runonstaged

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/outelier/core/gitx"
	"github.com/outelier/outflow/internal/testgit"
)

func runOnStagedRepository(t *testing.T) (string, gitx.Repository) {
	t.Helper()
	dir := t.TempDir()
	if err := testgit.Init(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	repo, err := gitx.Discover(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, repo
}

func writeFiles(t *testing.T, root string, names ...string) {
	t.Helper()
	for _, name := range names {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("content\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func runGit(t *testing.T, repo gitx.Repository, argv ...string) []byte {
	t.Helper()
	output, err := repo.Run(context.Background(), argv...)
	if err != nil {
		t.Fatalf("git %v: %v", argv, err)
	}
	return output
}

func TestDiscoverNULPreservesSpacesAndBrackets(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	names := []string{
		"dir/a b.go",
		"dir/[a].txt",
		"plain.go",
	}
	writeFiles(t, root, names...)
	runGit(t, repo, "add", "-A")

	files, err := Discover(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"dir/[a].txt", "dir/a b.go", "plain.go"}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("Discover = %q, want %q", files, want)
	}
}

func TestSplitPathsKeepsAdversarialRawNames(t *testing.T) {
	output := []byte("dir/a b.go\x00dir/line\nbreak.go\x00dir/quote\"name.go\x00:!x\x00*.go\x00[a].txt\x00")
	want := []string{
		"*.go",
		":!x",
		"[a].txt",
		"dir/a b.go",
		"dir/line\nbreak.go",
		"dir/quote\"name.go",
	}
	if got := splitPaths(output); !reflect.DeepEqual(got, want) {
		t.Fatalf("splitPaths = %q, want %q", got, want)
	}
}

func TestDiscoverUnixPreservesNewlinesAndQuotes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows filenames cannot contain a double quote")
	}
	root, repo := runOnStagedRepository(t)
	names := []string{"dir/line\nbreak.go", "dir/quote\"name.go"}
	writeFiles(t, root, names...)
	runGit(t, repo, "add", "-A")

	files, err := Discover(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"dir/line\nbreak.go", "dir/quote\"name.go"}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("Discover = %q, want %q", files, want)
	}
}

func TestLiteralPathspecHandlesMagicNames(t *testing.T) {
	root, repo := runOnStagedRepository(t)
	names := []string{"[a].txt", "a.txt"}
	writeFiles(t, root, names...)
	runGit(t, repo, "add", "-A")

	files, err := Discover(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"[a].txt", "a.txt"}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("Discover = %q, want %q", files, want)
	}

	literal := runGit(t, repo, "--literal-pathspecs", "ls-files", "-z", "--", "[a].txt")
	if string(literal) != "[a].txt\x00" {
		t.Fatalf("literal pathspec selected %q", literal)
	}
	globbed := runGit(t, repo, "ls-files", "-z", "--", "[a].txt")
	if string(globbed) != "[a].txt\x00a.txt\x00" {
		t.Fatalf("glob pathspec selected %q", globbed)
	}
}

func TestSplitPathsDeduplicatesAndSorts(t *testing.T) {
	got := splitPaths([]byte("b\x00a\x00b\x00\x00"))
	want := []string{"a", "b"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("splitPaths = %q, want %q", got, want)
	}
	if empty := splitPaths(nil); len(empty) != 0 || empty == nil {
		t.Fatalf("empty output = %#v", empty)
	}
}

// TestDiscoverRejectsInvalidUTF8StagedPath uses a portable Git shim to return
// raw non-UTF-8 staged path bytes on every platform without relying on the
// filesystem's ability to represent such a filename.
func TestDiscoverRejectsInvalidUTF8StagedPath(t *testing.T) {
	_, repo := runOnStagedRepository(t)
	installRunnerFakeGit(t, "invalid-utf8-discovery", []string{"diff", "--cached"}, nil)

	files, err := Discover(context.Background(), repo)
	if !errors.Is(err, ErrInvalidPlan) || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("Discover error = %v, want invalid plan for invalid UTF-8", err)
	}
	if len(files) != 0 {
		t.Fatalf("Discover returned %q for invalid UTF-8 output", files)
	}
	if strings.Contains(err.Error(), "\ufffd") {
		t.Fatalf("Discover error lossily replaced the invalid path: %q", err)
	}
}
