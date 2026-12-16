package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

func printRootUsage(w io.Writer) {
	fmt.Fprint(w, `Usage:  drifting [OPTIONS] COMMAND

A local-first, S3-streamed OpenTelemetry trace, log, and command flight recorder

Options:
  -h, --help      Print usage
  -v, --version   Print version information and quit

Commands:
  configure   Configure ~/.drifting/config.yaml interactively or inspect effective settings
  daemon      Start the background OTLP/HTTP + Litestream collector daemon
  export      Export a run to Chrome Trace / Perfetto JSON
  ls          List local or remote S3 runs
  ping        Check running daemon status and active run count
  run         Run a command wrapped with ephemeral OTLP, stdout/stderr, git diffs, and CPU/RSS capture
  show        Inspect a run's metadata, span tree, logs, events, sub-agents, and artifacts
  tail        Live-stream spans, logs, and events (local or streaming live from S3)
  version     Show the drifting version information

Run 'drifting COMMAND --help' for more information on a command.

To get more help with drifting, check out the docs at https://deneutoy.github.io/drifting/
`)
}

// setSubcommandUsage configures Docker-style --help output on a FlagSet.
func setSubcommandUsage(fs *flag.FlagSet, usageLine, description string) {
	fs.Usage = func() {
		w := fs.Output()
		if w == nil {
			w = os.Stderr
		}
		fmt.Fprintf(w, "\nUsage:  %s\n\n%s\n", usageLine, description)

		type row struct {
			left  string
			right string
		}
		var rows []row
		maxLeft := 0

		fs.VisitAll(func(f *flag.Flag) {
			typeName, desc := flag.UnquoteUsage(f)
			var left string
			if len(f.Name) == 1 {
				left = "  -" + f.Name
			} else {
				left = "      --" + f.Name
			}
			if typeName != "" {
				left += " " + typeName
			}
			if len(left) > maxLeft {
				maxLeft = len(left)
			}

			// Capitalize first letter for consistency with Docker help.
			if desc != "" {
				desc = strings.ToUpper(desc[:1]) + desc[1:]
			}
			if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0" && f.DefValue != "0s" {
				if typeName == "string" {
					desc += fmt.Sprintf(" (default %q)", f.DefValue)
				} else {
					desc += fmt.Sprintf(" (default %s)", f.DefValue)
				}
			}
			rows = append(rows, row{left: left, right: desc})
		})

		if len(rows) > 0 {
			fmt.Fprintln(w, "\nOptions:")
			for _, r := range rows {
				pad := maxLeft - len(r.left) + 3
				fmt.Fprintf(w, "%s%s%s\n", r.left, strings.Repeat(" ", pad), r.right)
			}
		}
	}
}
