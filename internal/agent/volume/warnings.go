package volume

import (
	"fmt"
	"log/slog"
	"math"

	"github.com/Shavell/kbo/internal/layout"
)

// warnings collects the problems that do not fail a volume. Every one is
// logged and counted; the first layout.MaxWarnings texts are kept for the
// descriptor, so that a volume with a million unreadable files costs no
// memory.
type warnings struct {
	log   *slog.Logger
	texts []string
	count int
}

// add records a problem with the entry at path, a path relative to the
// volume ("" for the volume's root).
func (w *warnings) add(path, format string, args ...any) {
	problem := fmt.Sprintf(format, args...)
	w.count++
	if len(w.texts) < layout.MaxWarnings {
		w.texts = append(w.texts, displayPath(path)+": "+problem)
	}
	w.log.Warn("problem with an entry of the volume", "path", displayPath(path), "problem", problem)
}

// again logs one more problem of an entry that add has counted already: a
// warning is one per entry.
func (w *warnings) again(path, problem string) {
	w.log.Warn("problem with an entry of the volume", "path", displayPath(path), "problem", problem)
}

// displayPath returns how messages name the entry at path.
func displayPath(path string) string {
	if path == "" {
		return "."
	}
	return path
}

// total returns the count in the type of agent.Result.
func (w *warnings) total() int32 {
	return int32(min(w.count, math.MaxInt32))
}
