// Command kbo (Kubernetes Backup Operator) is a Kubernetes backup suite in
// one binary: the controller manager, the storage gateway, the agents that run as Jobs and
// a tool that reads a backup storage directly (docs/design.md §1).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	// The time zone database, for schedules in named time zones: the image
	// has none of its own that the binary could rely on.
	_ "time/tzdata"

	"github.com/Shavell/kbo/internal/controller"
	"github.com/Shavell/kbo/internal/limit"
	"github.com/Shavell/kbo/internal/version"
)

const usage = `Usage: kbo <command> [arguments]

Commands:
  manager    run the controllers
  gateway    run a storage gateway (configured through its environment)
  agent      run one agent: etcd, manifests, volume-backup, volume-restore
             or manifests-restore (configured through its environment)
  storage    list, show, verify or download backups straight from a storage
  mcp        serve kbo's tools to AI assistants over the Model Context Protocol
  version    print the version

Run "kbo <command> -h" for the flags of a command.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	var err error
	switch args[0] {
	case "manager":
		err = runManager(args[1:], stderr)
	case "gateway":
		err = runGateway(ctx, newLogger(stderr))
	case "agent":
		return runAgent(ctx, args[1:], newLogger(stderr), stderr)
	case "storage":
		err = runStorage(ctx, args[1:], stdout, stderr)
	case "mcp":
		err = runMCP(ctx, args[1:], stderr)
	case "version", "--version":
		fmt.Fprintln(stdout, version.String())
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "kbo: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errUsage):
		return 2
	}
	fmt.Fprintf(stderr, "kbo %s: %v\n", args[0], err)
	return 1
}

// errUsage marks an error that was already explained with a usage text.
var errUsage = errors.New("usage")

// newLogger returns the logger of the gateway and the agents: JSON lines.
func newLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// env returns the value of an environment variable, or fallback.
func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

// requireEnv returns the value of an environment variable that must be set.
func requireEnv(name string) (string, error) {
	v := os.Getenv(name)
	if v == "" {
		return "", fmt.Errorf("the environment variable %s is not set", name)
	}
	return v, nil
}

// bandwidthLimit returns the limiter of the bytes per second the operator
// set in KBO_BANDWIDTH; nil, no limit, when it is unset.
func bandwidthLimit() (*limit.Limiter, error) {
	raw := os.Getenv(controller.EnvBandwidth)
	if raw == "" {
		return nil, nil
	}
	rate, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || rate <= 0 {
		return nil, fmt.Errorf("%s=%q: want a positive number of bytes per second", controller.EnvBandwidth, raw)
	}
	return limit.New(rate), nil
}
