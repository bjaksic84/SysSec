// Command glas is the Glas web server and admin tool in one binary.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/bjaksic84/glas/internal/config"
	"github.com/bjaksic84/glas/internal/version"
)

const usage = `Usage: glas <command>

Commands:
  serve         run the web server: the app on GLAS_ADDR, /livez, /readyz and
                /metrics on GLAS_OPS_ADDR; drains on SIGTERM
  migrate       apply the database migrations (glas migrate [up|status])
  admin         manage users (create-user, reset-password; glas admin for help)
  version       print the version, commit, build date and accent colour
  healthcheck   check /livez on the ops port; exit 0 when healthy, 1 otherwise
  help          print this message

Configuration comes from GLAS_* environment variables; see .env.example.
`

// Exit codes. A configuration problem exits 1, as spec section 9 requires.
const (
	exitOK    = 0
	exitFail  = 1
	exitUsage = 2
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, os.LookupEnv))
}

func run(args []string, stdout, stderr io.Writer, lookup config.LookupFunc) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return exitOK
	case "migrate":
		return runMigrate(rest, stdout, stderr, lookup)
	case "admin":
		return runAdmin(rest, os.Stdin, stdout, stderr, lookup)
	case "serve", "version", "healthcheck":
		if len(rest) > 0 {
			fmt.Fprintf(stderr, "glas %s takes no arguments\n\n%s", cmd, usage)
			if cmd == "healthcheck" {
				return exitFail // Docker reserves exit code 2 for HEALTHCHECK
			}
			return exitUsage
		}
	default:
		fmt.Fprintf(stderr, "glas: unknown command %q\n\n%s", cmd, usage)
		return exitUsage
	}

	switch cmd {
	case "serve":
		return runServe(stdout, stderr, lookup)
	case "version":
		printVersion(stdout, version.Get())
		return exitOK
	default:
		return runHealthcheck(stderr, lookup)
	}
}

func printVersion(w io.Writer, v version.Info) {
	fmt.Fprintf(w, "glas %s\n", v.Version)
	fmt.Fprintf(w, "  commit  %s\n", v.Commit)
	fmt.Fprintf(w, "  built   %s\n", v.BuildDate)
	fmt.Fprintf(w, "  go      %s\n", v.GoVersion)
	fmt.Fprintf(w, "  accent  %s\n", v.Accent)
}
