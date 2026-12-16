package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	coreconfig "github.com/outelier/core/config"
	"github.com/outelier/core/pathmatch"
)

type RunOnStaged struct {
	Concurrency int               `yaml:"concurrency"`
	Tasks       []RunOnStagedTask `yaml:"tasks"`
}

type RunOnStagedTask struct {
	Name     string         `yaml:"name"`
	Include  []string       `yaml:"include"`
	Exclude  []string       `yaml:"exclude"`
	Cwd      string         `yaml:"cwd"`
	Env      coreconfig.Env `yaml:"env"`
	Commands [][]string     `yaml:"commands"`
}

// ResolveEnv validates Outflow's task environment and returns its overrides.
func (task RunOnStagedTask) ResolveEnv() (map[string]string, error) {
	env, err := task.Env.Resolve()
	if err != nil {
		return nil, err
	}
	for key := range env {
		if strings.HasPrefix(strings.ToUpper(key), "GIT_") {
			return nil, errors.New("environment key is reserved")
		}
	}
	return env, nil
}

type wireRunOnStaged struct {
	Concurrency *int                  `yaml:"concurrency"`
	Tasks       []wireRunOnStagedTask `yaml:"tasks"`
}

type wireRunOnStagedTask struct {
	Name     string          `yaml:"name"`
	Include  []string        `yaml:"include"`
	Exclude  []string        `yaml:"exclude"`
	Cwd      string          `yaml:"cwd"`
	Env      coreconfig.Node `yaml:"env"`
	Commands [][]string      `yaml:"commands"`
}

var (
	evalSymlinks             = filepath.EvalSymlinks
	ErrInvalidRunOnStagedCwd = errors.New("invalid task cwd")
)

// ResolveRunOnStagedCwd validates a slash-relative task cwd and returns its physical
// directory. Relative in-tree aliases are supported; os.Root fails closed on
// absolute or escaping symlinks, including a missing path beneath one.
func ResolveRunOnStagedCwd(root, cwd string) (string, error) {
	if cwd != "" {
		if strings.HasPrefix(cwd, "/") || strings.ContainsAny(cwd, "\\:\x00") {
			return "", fmt.Errorf("%w: cwd must be a relative, slash-separated path", ErrInvalidRunOnStagedCwd)
		}
		for _, part := range strings.Split(cwd, "/") {
			if part == ".." {
				return "", fmt.Errorf("%w: cwd must not traverse parent directories", ErrInvalidRunOnStagedCwd)
			}
		}
	}
	physicalRoot, err := evalSymlinks(filepath.Clean(root))
	if err != nil {
		return "", err
	}
	relative := "."
	if cwd != "" {
		relative = filepath.FromSlash(cwd)
	}
	resolved := filepath.Join(physicalRoot, relative)
	handle, err := os.OpenRoot(physicalRoot)
	if err != nil {
		return "", err
	}
	defer func() { _ = handle.Close() }()
	info, err := handle.Stat(relative)
	if err != nil {
		if isRootEscape(err) {
			return "", fmt.Errorf("%w: cwd must stay inside the checkout", ErrInvalidRunOnStagedCwd)
		}
		if hasNonDirectoryPrefix(handle, cwd) {
			return "", fmt.Errorf("%w: cwd must name a directory", ErrInvalidRunOnStagedCwd)
		}
		if errors.Is(err, os.ErrNotExist) {
			return resolved, nil
		}
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: cwd must name a directory", ErrInvalidRunOnStagedCwd)
	}
	physical, err := evalSymlinks(resolved)
	if err != nil {
		return "", err
	}
	return physical, nil
}

// ValidateRunOnStagedPatterns applies the same include/exclude validation used at
// planning time, so configuration validation catches bad globs on an empty index.
func ValidateRunOnStagedPatterns(include, exclude []string) error {
	for _, pattern := range include {
		if err := validateRunOnStagedPattern(pattern); err != nil {
			return err
		}
	}
	for _, pattern := range exclude {
		if err := validateRunOnStagedPattern(pattern); err != nil {
			return err
		}
	}
	return nil
}

func validateRunOnStagedPattern(pattern string) error {
	if pattern == "" || strings.HasPrefix(pattern, "/") {
		return errors.New("pattern must be a relative path or glob")
	}
	if _, err := pathmatch.Match(pattern, "x"); err != nil {
		return errors.New("pattern is not a valid glob")
	}
	return nil
}

// ValidateRunOnStagedCommand reports whether a run-on-staged command uses only
// whole-element {files} placeholders and at most one placeholder per command.
func ValidateRunOnStagedCommand(command []string) error {
	if err := validateCommand(command, "{files}", "run-on-staged command"); err != nil {
		return err
	}
	count := 0
	for _, arg := range command[1:] {
		if arg == "{files}" {
			count++
		}
	}
	if count > 1 {
		return errors.New("run-on-staged command must contain at most one {files} placeholder")
	}
	return nil
}

func (value RunOnStaged) validate(workDir string) error {
	if value.Concurrency < 1 {
		return fmt.Errorf("run-on-staged.concurrency must be at least 1")
	}
	seen := make(map[string]struct{}, len(value.Tasks))
	for i, task := range value.Tasks {
		if task.Name == "" {
			return fmt.Errorf("run-on-staged.tasks[%d].name must not be empty", i)
		}
		if _, exists := seen[task.Name]; exists {
			return fmt.Errorf("run-on-staged.tasks[%d].name is duplicated", i)
		}
		seen[task.Name] = struct{}{}
		if len(task.Include) == 0 {
			return fmt.Errorf("run-on-staged.tasks[%d].include must not be empty", i)
		}
		if err := ValidateRunOnStagedPatterns(task.Include, task.Exclude); err != nil {
			return fmt.Errorf("run-on-staged.tasks[%d]: %w", i, err)
		}
		if err := validateRunOnStagedCwd(task.Cwd, workDir); err != nil {
			return fmt.Errorf("run-on-staged.tasks[%d].cwd: %w", i, err)
		}
		if _, err := task.ResolveEnv(); err != nil {
			return fmt.Errorf("run-on-staged.tasks[%d].env: %w", i, err)
		}
		if len(task.Commands) == 0 {
			return fmt.Errorf("run-on-staged.tasks[%d].commands must not be empty", i)
		}
		for j, command := range task.Commands {
			if err := ValidateRunOnStagedCommand(command); err != nil {
				return fmt.Errorf("run-on-staged.tasks[%d].commands[%d]: %w", i, j, err)
			}
		}
	}
	return nil
}

// hasNonDirectoryPrefix reports whether a proper path component of cwd resolves
// to a non-directory. Walking components through os.Root avoids comparing
// platform errno values, where ENOTDIR and a missing path can share a code.
func hasNonDirectoryPrefix(handle *os.Root, cwd string) bool {
	parts := strings.Split(cwd, "/")
	for i := 1; i < len(parts); i++ {
		info, err := handle.Stat(filepath.FromSlash(strings.Join(parts[:i], "/")))
		if err != nil {
			continue
		}
		if !info.IsDir() {
			return true
		}
	}
	return false
}

// Go 1.27's os.Root reports confinement violations with an unexported
// "path escapes from parent" error. Match only that exact PathError cause so
// policy-invalid symlinks become ErrInvalidRunOnStagedCwd; other OS I/O errors
// stay operational.
func isRootEscape(err error) bool {
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		return false
	}
	return pathErr.Err != nil && pathErr.Err.Error() == "path escapes from parent"
}

func validateRunOnStagedCwd(cwd, workDir string) error {
	_, err := ResolveRunOnStagedCwd(workDir, cwd)
	return err
}
