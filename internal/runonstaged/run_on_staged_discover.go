// Package staged discovers staged paths and builds deterministic task plans.
package runonstaged

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"unicode/utf8"

	"github.com/outelier/core/gitx"
)

// Discover returns the staged paths Git reports for added, copied, modified,
// and renamed entries. Git writes verbatim paths with NUL framing, so names
// containing spaces, quotes, or newlines are preserved exactly. Raw path bytes
// that are not valid UTF-8 are an invalid plan before any scope matching,
// lease, journal, or mutation; the invalid bytes are never lossily replaced.
func Discover(ctx context.Context, repo gitx.Repository) ([]string, error) {
	output, err := repo.Run(ctx, "--literal-pathspecs", "diff", "--cached", "--name-only", "-z", "--diff-filter=ACMR")
	if err != nil {
		return nil, err
	}
	if err := validateStagedPathBytes(output); err != nil {
		return nil, err
	}
	return splitPaths(output), nil
}

func validateStagedPathBytes(output []byte) error {
	for _, item := range bytes.Split(output, []byte{0}) {
		if len(item) == 0 {
			continue
		}
		if !utf8.Valid(item) {
			return invalid(errors.New("discovered staged path bytes are not valid UTF-8"))
		}
	}
	return nil
}

func splitPaths(output []byte) []string {
	paths := make([]string, 0, 8)
	seen := make(map[string]struct{}, 8)
	for _, item := range bytes.Split(output, []byte{0}) {
		if len(item) == 0 {
			continue
		}
		path := string(item)
		if _, duplicate := seen[path]; duplicate {
			continue
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}
