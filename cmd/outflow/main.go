package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"slices"

	"github.com/outelier/core/cli"
	"github.com/outelier/outflow/internal/app"
	"github.com/outelier/outflow/internal/config"
)

var version = "devel"

func main() {
	if name, args, ok := installedHookInvocation(os.Args[1:]); ok {
		os.Exit(app.RunInstalledHook(context.Background(), name, args, cli.Streams{
			In:  os.Stdin,
			Out: os.Stdout,
			Err: os.Stderr,
		}))
	}
	os.Exit(runCommand(context.Background(), os.Args[1:], cli.Streams{
		In: os.Stdin, Out: os.Stdout, Err: os.Stderr,
	}, app.New(version)))
}

func runCommand(ctx context.Context, args []string, streams cli.Streams, app cli.App) int {
	product := &commandOutput{App: app, stdout: streams.Out}
	streams.Out = product
	// Only detect the output flag here. Core still owns all parsing and dispatch.
	global := args
	if end := slices.Index(args, "--"); end >= 0 {
		global = args[:end]
	}
	if !slices.Contains(global, "--json") {
		return cli.Run(ctx, args, streams, product)
	}
	stdout := product.stdout
	var result bytes.Buffer
	product.stdout = &result
	code := cli.Run(ctx, args, streams, product)
	if result.Len() != 0 {
		_, _ = stdout.Write(result.Bytes())
	} else if code != cli.ExitOK && !product.hookStream {
		writeJSONError(stdout, code)
	}
	return code
}

func writeJSONError(out io.Writer, code int) {
	envelope := "{\"schema_version\":1,\"error\":{\"kind\":\"operational\",\"message\":\"command failed\"}}\n"
	switch code {
	case cli.ExitUsage:
		envelope = "{\"schema_version\":1,\"error\":{\"kind\":\"usage\",\"message\":\"invalid command usage\"}}\n"
	case cli.ExitRecovery:
		envelope = "{\"schema_version\":1,\"error\":{\"kind\":\"recovery_required\",\"message\":\"recovery required\"}}\n"
	case cli.ExitLock:
		envelope = "{\"schema_version\":1,\"error\":{\"kind\":\"lock_held\",\"message\":\"lock held\"}}\n"
	}
	_, _ = io.WriteString(out, envelope)
}

// installedHookInvocation recognizes only the exact wrapper prefix. There is no
// separate internal shape: the one post-commit wrapper owns both roles, and
// malformed names keep their existing usage error through cli.Run.
func installedHookInvocation(args []string) (string, []string, bool) {
	if len(args) < 4 || args[0] != "--" || args[1] != "hooks" || args[2] != "run" {
		return "", nil, false
	}
	if !config.IsHookName(args[3]) {
		return "", nil, false
	}
	return args[3], args[4:], true
}

// Core supplies a default JSON null for a successful command with no result.
// Dispatch is a stream-only command; suppress that envelope without re-parsing flags.
type commandOutput struct {
	cli.App
	stdout     io.Writer
	streamed   bool
	hookStream bool
}

func (c *commandOutput) Run(ctx context.Context, inv cli.Invocation) error {
	if inv.JSON && len(inv.Args) > 0 && inv.Args[0] == "run-on-staged" {
		c.streamed = true
		var output bytes.Buffer
		inv.Streams.Out = &output
		err := c.App.Run(ctx, inv)
		if output.Len() == 0 {
			return err
		}
		if _, writeErr := c.stdout.Write(output.Bytes()); writeErr != nil {
			return writeErr
		}
		return err
	}
	c.hookStream = inv.JSON && len(inv.Args) >= 2 && inv.Args[0] == "hooks" && inv.Args[1] == "run"
	c.streamed = c.hookStream
	return c.App.Run(ctx, inv)
}

func (c *commandOutput) Write(data []byte) (int, error) {
	if c.streamed {
		return len(data), nil
	}
	return c.stdout.Write(data)
}
