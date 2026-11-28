package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/quasarank/quasarank/internal/transport/cli"
)

var (
	version = "dev"
	commit  = "none"
)

func run(ctx context.Context, args []string, deps cli.Deps) int {
	cmd := cli.NewRootCmd(deps)
	if args != nil {
		cmd.SetArgs(args)
	}
	if err := cmd.ExecuteContext(ctx); err != nil {
		var errOut io.Writer = os.Stderr
		if deps.ErrOut != nil {
			errOut = deps.ErrOut
		}
		_, _ = fmt.Fprintf(errOut, "error: %v\n", err)
		return cli.ExitCode(err)
	}
	return 0
}

func main() {
	code := run(context.Background(), nil, cli.Deps{
		Version: version,
		Commit:  commit,
		In:      os.Stdin,
		Out:     os.Stdout,
		ErrOut:  os.Stderr,
	})
	if code != 0 {
		os.Exit(code)
	}
}
