//go:build !linux

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
)

// runAgent refuses: the agents run in the operator's Linux pods only. On
// other systems the binary is the storage tool.
func runAgent(_ context.Context, _ []string, _ *slog.Logger, stderr io.Writer) int {
	fmt.Fprintln(stderr, "kbo agent: the agents run on Linux only")
	return 2
}
