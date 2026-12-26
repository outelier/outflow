package main

import (
	"context"
	"os"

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
	os.Exit(cli.Run(context.Background(), os.Args[1:], cli.Streams{
		In: os.Stdin, Out: os.Stdout, Err: os.Stderr,
	}, app.New(version)))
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
