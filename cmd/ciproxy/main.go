// Command ciproxy is a multi-provider CI router and control plane.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/ciproxy/ciproxy/internal/cli"
)

// version is stamped at build time with -ldflags "-X main.version=...".
var version = "dev"

// exitUsage is the ciproxy exit code for usage errors and unimplemented commands.
const exitUsage = 64

// commands lists the subcommands of DESIGN §1; the ones without a case in run
// are not implemented yet.
var commands = []string{"hub", "worker", "run", "exec", "status", "cancel", "providers", "init"}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return exitUsage
	}
	switch cmd := args[0]; cmd {
	case "-h", "--help", "help":
		usage(stderr)
		return 0
	case "version":
		fmt.Fprintf(stdout, "ciproxy %s\n", version)
		return 0
	case "hub":
		return cli.Hub(args[1:], stdout, stderr)
	case "run":
		return cli.Run(args[1:], stdout, stderr)
	case "cancel":
		return cli.Cancel(args[1:], stdout, stderr)
	case "status":
		return cli.Status(args[1:], stdout, stderr)
	case "providers":
		return cli.Providers(args[1:], stdout, stderr)
	case "init":
		return cli.Init(args[1:], stdout, stderr)
	case "exec":
		return cli.Exec(args[1:], stdout, stderr)
	default:
		for _, c := range commands {
			if c == cmd {
				fmt.Fprintf(stderr, "ciproxy %s: not implemented\n", cmd)
				return exitUsage
			}
		}
		fmt.Fprintf(stderr, "ciproxy: unknown command %q\n", cmd)
		usage(stderr)
		return exitUsage
	}
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: ciproxy <command>")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "commands:")
	for _, c := range commands {
		fmt.Fprintf(w, "  %s\n", c)
	}
	fmt.Fprintln(w, "  version")
}
