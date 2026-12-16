package hooks

import (
	"fmt"
	"os"
	"testing"

	"github.com/outelier/outflow/internal/testgit"
)

// runOnStagedMarkerEnv names the file the direct Run on Staged helper entry
// writes its scoped marker to. The fixture re-executes this compiled test
// binary so the direct child is a real executable on every platform.
const runOnStagedMarkerEnv = "OUTFLOW_HELPER_RUN_ON_STAGED_MARKER"

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == RunOnStagedCommand {
		if err := recordRunOnStagedMarker(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(97)
		}
		os.Exit(0)
	}
	if err := testgit.IsolateHookEnvironment(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func recordRunOnStagedMarker() error {
	path := os.Getenv(runOnStagedMarkerEnv)
	if path == "" {
		return fmt.Errorf("missing %s", runOnStagedMarkerEnv)
	}
	value, ok := os.LookupEnv("OUTFLOW_INTERNAL_PRE_COMMIT")
	if !ok {
		value = "<unset>"
	}
	return os.WriteFile(path, []byte(value), 0o644)
}
