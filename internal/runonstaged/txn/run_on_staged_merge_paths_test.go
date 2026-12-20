package txn

// Regression coverage for resolving Git's merge metadata in one batched
// `rev-parse --git-path` call. Every fixture is a disposable repository under
// t.TempDir; the portable Git fixture only replaces the batch or an individual
// resolution command, and all other invocations delegate to the real Git.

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
)

var mergeMetadataTestNames = []string{"MERGE_HEAD", "MERGE_MSG", "MERGE_MODE"}

func mergeMetadataBatchCommand() fakeGitMatcher {
	return fakeGitCommand("rev-parse", "--path-format=absolute",
		"--git-path", "MERGE_HEAD", "--git-path", "MERGE_MSG", "--git-path", "MERGE_MODE")
}

// writeMergeMetadataContents writes the supplied merge metadata files and
// returns their exact content hashes.
func writeMergeMetadataContents(t *testing.T, repo gitx.Repository, contents map[string]string) map[string]string {
	t.Helper()
	expected := make(map[string]string, len(mergeMetadataTestNames))
	for _, name := range mergeMetadataTestNames {
		path := filepath.Join(repo.GitDir, name)
		if err := os.WriteFile(path, []byte(contents[name]), 0o644); err != nil {
			t.Fatal(err)
		}
		expected[name] = fileSHA(t, path)
	}
	return expected
}

// writeMergeMetadata writes all three merge metadata files and returns their
// exact content hashes.
func writeMergeMetadata(t *testing.T, repo gitx.Repository) map[string]string {
	t.Helper()
	return writeMergeMetadataContents(t, repo, map[string]string{
		"MERGE_HEAD": strings.Repeat("a", 40) + "\n",
		"MERGE_MSG":  "merge in progress\n",
		"MERGE_MODE": "no-ff\n",
	})
}

func readFakeGitCount(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fake Git counter: %v", err)
	}
	return string(data)
}

func TestParseMergePathsRules(t *testing.T) {
	names := mergeMetadataTestNames
	base := t.TempDir()
	parent := filepath.Join(base, "parent")
	first := filepath.Join(parent, names[0])
	second := filepath.Join(parent, names[1])
	third := filepath.Join(parent, names[2])
	want := []string{filepath.Clean(first), filepath.Clean(second), filepath.Clean(third)}

	t.Run("direct LF", func(t *testing.T) {
		paths, direct, err := parseMergePaths([]byte(first+"\n"+second+"\n"+third+"\n"), names, "linux")
		if err != nil || !direct || !reflect.DeepEqual(paths, want) {
			t.Fatalf("parseMergePaths = %q, %t, %v; want %q, true, nil", paths, direct, err, want)
		}
	})

	t.Run("windows CRLF", func(t *testing.T) {
		paths, direct, err := parseMergePaths([]byte(first+"\r\n"+second+"\r\n"+third+"\r\n"), names, "windows")
		if err != nil || !direct || !reflect.DeepEqual(paths, want) {
			t.Fatalf("parseMergePaths = %q, %t, %v; want %q, true, nil", paths, direct, err, want)
		}
	})

	t.Run("extra LF defers to individual resolution", func(t *testing.T) {
		paths, direct, err := parseMergePaths([]byte(first+"\npart\n"+second+"\n"+third+"\n"), names, "linux")
		if err != nil || direct || paths != nil {
			t.Fatalf("parseMergePaths = %q, %t, %v; want nil, false, nil", paths, direct, err)
		}
	})

	t.Run("missing final LF", func(t *testing.T) {
		_, _, err := parseMergePaths([]byte(first+"\n"+second+"\n"+third), names, "linux")
		if err == nil || !strings.Contains(err.Error(), "missing final newline") {
			t.Fatalf("parseMergePaths error = %v, want a missing-final-newline refusal", err)
		}
	})

	t.Run("empty output", func(t *testing.T) {
		_, _, err := parseMergePaths(nil, names, "linux")
		if err == nil || !strings.Contains(err.Error(), "missing final newline") {
			t.Fatalf("parseMergePaths error = %v, want a missing-final-newline refusal", err)
		}
	})

	t.Run("short output", func(t *testing.T) {
		_, _, err := parseMergePaths([]byte(first+"\n"+second+"\n"), names, "linux")
		if err == nil || !strings.Contains(err.Error(), "malformed rev-parse --git-path output") {
			t.Fatalf("parseMergePaths error = %v, want a malformed-output refusal", err)
		}
	})

	t.Run("non-absolute path", func(t *testing.T) {
		_, _, err := parseMergePaths([]byte("relative\n"+second+"\n"+third+"\n"), names, "linux")
		if err == nil || !strings.Contains(err.Error(), `non-absolute path for "MERGE_HEAD"`) {
			t.Fatalf("parseMergePaths error = %v, want a non-absolute-path refusal", err)
		}
	})

	t.Run("absolute fragment names another record", func(t *testing.T) {
		fragment := filepath.Join(parent, "fragment")
		paths, direct, err := parseMergePaths([]byte(fragment+"\n"+second+"\n"+third+"\n"), names, "linux")
		if err != nil || direct || paths != nil {
			t.Fatalf("parseMergePaths = %q, %t, %v; want nil, false, nil", paths, direct, err)
		}
	})

	t.Run("records span different parents", func(t *testing.T) {
		other := filepath.Join(base, "other", names[1])
		paths, direct, err := parseMergePaths([]byte(first+"\n"+other+"\n"+third+"\n"), names, "linux")
		if err != nil || direct || paths != nil {
			t.Fatalf("parseMergePaths = %q, %t, %v; want nil, false, nil", paths, direct, err)
		}
	})
}

func TestMergeMetadataUsesSingleBatchGitPathCommand(t *testing.T) {
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")
	expected := writeMergeMetadata(t, repo)

	counter := filepath.Join(t.TempDir(), "count")
	installFakeGit(t, "fail-at", mergeMetadataBatchCommand(), map[string]string{
		fakeGitCountEnv:   "2",
		fakeGitCounterEnv: counter,
	})

	tx, err := Begin(ctx, repo, "merge-batch-cost")
	if err != nil {
		t.Fatalf("Begin = %v, want success", err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if got := readFakeGitCount(t, counter); got != "1" {
		t.Fatalf("batched merge metadata invocations = %q, want 1", got)
	}
	if !reflect.DeepEqual(tx.Original.Merge, expected) {
		t.Fatalf("merge checkpoint = %#v, want %#v", tx.Original.Merge, expected)
	}
}

func TestMergeMetadataFallsBackToByteMatchedIndividualPaths(t *testing.T) {
	ctx := context.Background()
	root, repo := testRepo(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")

	targets := filepath.Join(t.TempDir(), "canonical-targets")
	if err := os.MkdirAll(targets, 0o755); err != nil {
		t.Fatal(err)
	}
	expected := make(map[string]string, len(mergeMetadataTestNames))
	for _, name := range mergeMetadataTestNames {
		path := filepath.Join(targets, "renamed-"+name)
		if err := os.WriteFile(path, []byte("canonical "+name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		expected[name] = fileSHA(t, path)
	}
	installFakeGit(t, "path-per-argument", fakeGitPath("MERGE_"), map[string]string{
		fakeGitPathBaseEnv: targets,
	})

	tx, err := Begin(ctx, repo, "merge-canonical-fallback")
	if err != nil {
		t.Fatalf("Begin = %v, want success for byte-matched individual fallback", err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if !reflect.DeepEqual(tx.Original.Merge, expected) {
		t.Fatalf("merge checkpoint = %#v, want %#v", tx.Original.Merge, expected)
	}
}

func TestMergeMetadataHashesAllFilesAndDetectsDrift(t *testing.T) {
	ctx := context.Background()
	for _, drifted := range mergeMetadataTestNames {
		t.Run(drifted, func(t *testing.T) {
			root, repo := testRepo(t)
			writeTestFile(t, root, "a.txt", "a\n")
			stage(t, repo, "a.txt")
			expected := writeMergeMetadata(t, repo)

			tx, err := Begin(ctx, repo, "merge-drift-"+strings.ToLower(drifted))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Close() })
			if !reflect.DeepEqual(tx.Original.Merge, expected) {
				t.Fatalf("merge checkpoint = %#v, want %#v", tx.Original.Merge, expected)
			}

			path := filepath.Join(repo.GitDir, drifted)
			if err := os.WriteFile(path, []byte("changed\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			requireRecovery(t, tx.checkProtected(ctx, tx.Original), "merge metadata changed outside the transaction")
		})
	}
}

// newlineGitDirRepository initializes a disposable repository whose separate
// Git directory name contains a newline. The worktree keeps a Git gitfile so
// commands that discover the repository without GIT_DIR still resolve it.
func newlineGitDirRepository(t *testing.T) (string, gitx.Repository) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "worktree")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(base, "git\ndir")
	runMetadataGit(t, root, "init", "--quiet", "--template=", "--separate-git-dir", gitDir)
	repo, err := gitx.Discover(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(repo.GitDir, "\n") {
		t.Fatalf("GitDir = %q, want a path containing a newline", repo.GitDir)
	}
	return root, repo
}

func TestMergeMetadataResolvesUnixPathsContainingNewlines(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file names cannot contain a newline")
	}
	ctx := context.Background()
	root, repo := newlineGitDirRepository(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")
	expected := writeMergeMetadata(t, repo)

	tx, err := Begin(ctx, repo, "merge-newline-path")
	if err != nil {
		t.Fatalf("Begin = %v, want success for a newline-containing Git directory", err)
	}
	t.Cleanup(func() { _ = tx.Close() })
	if !reflect.DeepEqual(tx.Original.Merge, expected) {
		t.Fatalf("merge checkpoint = %#v, want %#v", tx.Original.Merge, expected)
	}
	if !strings.Contains(tx.journalPath, "\n") {
		t.Fatalf("journal path = %q, want a path containing the Git directory newline", tx.journalPath)
	}
}

func TestMergeMetadataAcceptsCanonicalSymlinkTargets(t *testing.T) {
	requireSymlinks(t)
	ctx := context.Background()
	cases := []struct {
		name   string
		target func(root string, repo gitx.Repository) string
	}{
		{
			name: "changed_basename",
			target: func(_ string, repo gitx.Repository) string {
				return filepath.Join(repo.GitDir, "renamed-head")
			},
		},
		{
			name: "changed_parent",
			target: func(root string, _ gitx.Repository) string {
				return filepath.Join(root, "merge-targets", "MERGE_HEAD")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, repo := testRepo(t)
			writeTestFile(t, root, "a.txt", "a\n")
			stage(t, repo, "a.txt")
			expected := make(map[string]string, len(mergeMetadataTestNames))
			var canonicalHead string
			for _, name := range mergeMetadataTestNames {
				target := filepath.Join(repo.GitDir, name)
				content := "regular " + name + "\n"
				if name == "MERGE_HEAD" {
					target = tc.target(root, repo)
					content = "symlink head\n"
				}
				if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
				if name == "MERGE_HEAD" {
					resolved, err := filepath.EvalSymlinks(target)
					if err != nil {
						t.Fatal(err)
					}
					target = resolved
					canonicalHead = target
					if err := os.Symlink(target, filepath.Join(repo.GitDir, name)); err != nil {
						t.Fatal(err)
					}
				}
				expected[name] = fileSHA(t, target)
			}
			raw := strings.TrimRight(string(runGit(t, repo, "rev-parse", "--path-format=absolute", "--git-path", "MERGE_HEAD")), "\r\n")
			if filepath.Clean(raw) != filepath.Clean(canonicalHead) {
				t.Fatalf("Git canonical MERGE_HEAD = %q, want symlink target %q", raw, canonicalHead)
			}

			tx, err := Begin(ctx, repo, "merge-symlink-"+tc.name)
			if err != nil {
				t.Fatalf("Begin = %v, want success for canonical symlink target", err)
			}
			t.Cleanup(func() { _ = tx.Close() })
			if !reflect.DeepEqual(tx.Original.Merge, expected) {
				t.Fatalf("merge checkpoint = %#v, want %#v", tx.Original.Merge, expected)
			}
		})
	}
}

func TestMergeMetadataRejectsMalformedBatchOutput(t *testing.T) {
	fragments := t.TempDir()
	parents := t.TempDir()
	cases := []struct {
		name    string
		output  string
		wantErr string
	}{
		{
			name:    "empty",
			output:  "",
			wantErr: "malformed rev-parse --git-path output",
		},
		{
			name:    "short",
			output:  "one\ntwo",
			wantErr: "malformed rev-parse --git-path output",
		},
		{
			name:    "relative",
			output:  "one\ntwo\nthree",
			wantErr: "non-absolute path",
		},
		{
			name: "absolute_fragments",
			output: filepath.Join(fragments, "fragment-head") + "\n" +
				filepath.Join(fragments, "fragment-msg") + "\n" +
				filepath.Join(fragments, "fragment-mode"),
			wantErr: "individual resolutions do not match the batch",
		},
		{
			name: "different_parents",
			output: filepath.Join(parents, "left", "MERGE_HEAD") + "\n" +
				filepath.Join(parents, "right", "MERGE_MSG") + "\n" +
				filepath.Join(parents, "left", "MERGE_MODE"),
			wantErr: "individual resolutions do not match the batch",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root, repo := testRepo(t)
			writeTestFile(t, root, "a.txt", "a\n")
			stage(t, repo, "a.txt")
			journal := journalPath(t, repo)
			indexBefore := fileSHA(t, repo.IndexPath)
			installFakeGit(t, "path", mergeMetadataBatchCommand(), map[string]string{
				fakeGitPathOutputEnv: tc.output,
			})

			tx, err := Begin(ctx, repo, "merge-malformed-"+tc.name)
			if tx != nil {
				_ = tx.Close()
				t.Fatal("Begin returned a transaction for malformed batch output")
			}
			requirePlainFailure(t, err, tc.wantErr)
			if _, statErr := os.Lstat(journal); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("refused Begin wrote a journal: %v", statErr)
			}
			if got := fileSHA(t, repo.IndexPath); got != indexBefore {
				t.Fatalf("refused Begin changed the effective index: %s -> %s", indexBefore, got)
			}
		})
	}
}

func TestMergeMetadataRejectsBatchReplyThatDoesNotMatchIndividualPaths(t *testing.T) {
	cases := []struct {
		name  string
		batch func(t *testing.T, repo gitx.Repository) string
	}{
		{
			name: "extra_complete_path",
			batch: func(t *testing.T, repo gitx.Repository) string {
				return rawMergeMetadataPaths(t, repo) + filepath.Join(t.TempDir(), "EXTRA")
			},
		},
		{
			name: "extra_text",
			batch: func(t *testing.T, repo gitx.Repository) string {
				return rawMergeMetadataPaths(t, repo) + "junk"
			},
		},
		{
			name: "extra_crlf_line",
			batch: func(t *testing.T, repo gitx.Repository) string {
				return rawMergeMetadataPaths(t, repo) + "extra\r"
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root, repo := testRepo(t)
			writeTestFile(t, root, "a.txt", "a\n")
			stage(t, repo, "a.txt")
			journal := journalPath(t, repo)
			indexBefore := fileSHA(t, repo.IndexPath)
			installFakeGit(t, "path", mergeMetadataBatchCommand(), map[string]string{
				fakeGitPathOutputEnv: tc.batch(t, repo),
			})

			tx, err := Begin(ctx, repo, "merge-individual-mismatch-"+tc.name)
			if tx != nil {
				_ = tx.Close()
				t.Fatal("Begin returned a transaction for a mismatched batch reply")
			}
			requirePlainFailure(t, err, "individual resolutions do not match the batch")
			if _, statErr := os.Lstat(journal); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("refused Begin wrote a journal: %v", statErr)
			}
			if got := fileSHA(t, repo.IndexPath); got != indexBefore {
				t.Fatalf("refused Begin changed the effective index: %s -> %s", indexBefore, got)
			}
		})
	}
}

// rawMergeMetadataPaths returns the three individually resolved raw Git replies.
func rawMergeMetadataPaths(t *testing.T, repo gitx.Repository) string {
	t.Helper()
	var result strings.Builder
	for _, name := range mergeMetadataTestNames {
		result.Write(runGit(t, repo, "rev-parse", "--path-format=absolute", "--git-path", name))
	}
	return result.String()
}

func TestResolveMergePathsIndividuallyMatchesRawBatchBytes(t *testing.T) {
	ctx := context.Background()
	names := mergeMetadataTestNames
	canonical := filepath.Join(t.TempDir(), "renamed-target")
	matcher := fakeGitCommand("rev-parse", "--path-format=absolute", "--git-path")

	t.Run("matching canonical path bytes", func(t *testing.T) {
		_, repo := testRepo(t)
		installFakeGit(t, "path", matcher, map[string]string{fakeGitPathOutputEnv: canonical})
		batch := []byte(strings.Repeat(canonical+"\n", len(names)))
		paths, err := resolveMergePathsIndividually(ctx, repo, names, batch)
		want := []string{filepath.Clean(canonical), filepath.Clean(canonical), filepath.Clean(canonical)}
		if err != nil || !reflect.DeepEqual(paths, want) {
			t.Fatalf("resolveMergePathsIndividually = %q, %v; want %q, nil", paths, err, want)
		}
	})

	t.Run("rejects fragmented replies without final LF", func(t *testing.T) {
		_, repo := testRepo(t)
		fragment := filepath.Join(t.TempDir(), "fragment")
		installFakeGit(t, "verbatim", matcher, map[string]string{fakeGitPathOutputEnv: fragment})
		batch := []byte(fragment + fragment + fragment)
		_, err := resolveMergePathsIndividually(ctx, repo, names, batch)
		requirePlainFailure(t, err, `path for "MERGE_HEAD" is missing final newline`)
	})

	t.Run("rejects empty individual reply", func(t *testing.T) {
		_, repo := testRepo(t)
		installFakeGit(t, "empty", matcher, nil)
		_, err := resolveMergePathsIndividually(ctx, repo, names, nil)
		requirePlainFailure(t, err, `path for "MERGE_HEAD" is missing final newline`)
	})

	t.Run("rejects CRLF mismatch", func(t *testing.T) {
		_, repo := testRepo(t)
		installFakeGit(t, "path", matcher, map[string]string{fakeGitPathOutputEnv: canonical})
		batch := []byte(strings.Repeat(canonical+"\r\n", len(names)))
		_, err := resolveMergePathsIndividually(ctx, repo, names, batch)
		requirePlainFailure(t, err, "individual resolutions do not match the batch")
	})

	t.Run("individual command failure", func(t *testing.T) {
		_, repo := testRepo(t)
		installFakeGit(t, "fail", matcher, nil)
		_, err := resolveMergePathsIndividually(ctx, repo, names, []byte(canonical+"\n"))
		requirePlainFailure(t, err, "injected git failure")
	})

	t.Run("malformed individual output", func(t *testing.T) {
		_, repo := testRepo(t)
		installFakeGit(t, "path", matcher, map[string]string{fakeGitPathOutputEnv: "relative"})
		_, err := resolveMergePathsIndividually(ctx, repo, names, []byte("relative\n"))
		requirePlainFailure(t, err, `non-absolute path for "MERGE_HEAD"`)
	})
}

func TestMergeMetadataRejectsMalformedIndividualResolution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file names cannot contain a newline")
	}
	ctx := context.Background()
	root, repo := newlineGitDirRepository(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")
	writeMergeMetadata(t, repo)
	journal := journalPath(t, repo)
	installFakeGit(t, "path",
		fakeGitCommand("rev-parse", "--path-format=absolute", "--git-path", "MERGE_MSG"),
		map[string]string{fakeGitPathOutputEnv: "relative"},
	)

	tx, err := Begin(ctx, repo, "merge-individual-malformed")
	if tx != nil {
		_ = tx.Close()
		t.Fatal("Begin returned a transaction for a malformed individual resolution")
	}
	requirePlainFailure(t, err, `non-absolute path for "MERGE_MSG"`)
	if _, statErr := os.Lstat(journal); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("refused Begin wrote a journal: %v", statErr)
	}
}

func TestMergeMetadataFailsWhenIndividualResolutionFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file names cannot contain a newline")
	}
	ctx := context.Background()
	root, repo := newlineGitDirRepository(t)
	writeTestFile(t, root, "a.txt", "a\n")
	stage(t, repo, "a.txt")
	writeMergeMetadata(t, repo)
	journal := journalPath(t, repo)

	counter := filepath.Join(t.TempDir(), "count")
	installFakeGit(t, "fail-at",
		fakeGitCommand("rev-parse", "--path-format=absolute", "--git-path", "MERGE_MSG"),
		map[string]string{
			fakeGitCountEnv:   "1",
			fakeGitCounterEnv: counter,
		})

	tx, err := Begin(ctx, repo, "merge-individual-failure")
	if tx != nil {
		_ = tx.Close()
		t.Fatal("Begin returned a transaction when individual resolution failed")
	}
	requirePlainFailure(t, err, "injected git failure")
	if got := readFakeGitCount(t, counter); got != "1" {
		t.Fatalf("individual MERGE_MSG resolution invocations = %q, want 1", got)
	}
	if _, statErr := os.Lstat(journal); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("refused Begin wrote a journal: %v", statErr)
	}
}
