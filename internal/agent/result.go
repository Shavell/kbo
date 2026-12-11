// Package agent holds what the short-lived worker pods ("agents") share:
// the result they report back to the operator and their common settings.
// The agents themselves live in the sub-packages etcd, manifests, volume
// and restore.
package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"unicode/utf8"
)

// TerminationLogEnv names the environment variable that overrides the file
// an agent writes its Result to. Kubernetes reads that file as the
// container's termination message.
const TerminationLogEnv = "KBO_TERMINATION_LOG"

// DefaultTerminationLog is the file Kubernetes reads by default.
const DefaultTerminationLog = "/dev/termination-log"

// MaxMessageLength bounds Result.Message so the whole Result stays far
// below the 4096 bytes Kubernetes keeps of a termination message.
const MaxMessageLength = 1024

// Result is what an agent reports to the operator when it exits, as JSON in
// the container's termination message. Details that do not fit here are in
// the artifact descriptor or the restore report in the storage.
type Result struct {
	// OK says the agent did its work. With OK false, Message says why.
	OK bool `json:"ok"`
	// Skipped says the agent found nothing it can do on this cluster or
	// volume (for example a datastore it cannot reach by design, or a
	// volume that is not empty and may not be overwritten); Message says
	// why. A skipped agent exits with status 0.
	Skipped bool `json:"skipped,omitempty"`
	// Message explains a failure or a skip.
	Message string `json:"message,omitempty"`
	// Warnings is the number of problems that did not fail the work.
	Warnings int32 `json:"warnings,omitempty"`

	// StoredBytes is the size written to the storage.
	StoredBytes int64 `json:"storedBytes,omitempty"`
	// Bytes is the size of the data before compression (for a volume: of
	// the file contents).
	Bytes int64 `json:"bytes,omitempty"`
	// Files is the number of entries archived or restored.
	Files int64 `json:"files,omitempty"`
	// SkippedFiles is the number of selected entries of a restore of some
	// paths that were left as they were: they exist and may not be
	// overwritten.
	SkippedFiles int64 `json:"skippedFiles,omitempty"`

	// Incremental volume copy: the backup of the parent copy, the depth in
	// the chain (1 for the first incremental copy) and the size of the file
	// contents left to the parent chain.
	Parent     string `json:"parent,omitempty"`
	Depth      int32  `json:"depth,omitempty"`
	BytesSaved int64  `json:"bytesSaved,omitempty"`

	// Datastore snapshot: the kind of datastore, its version and the node.
	Datastore string `json:"datastore,omitempty"`
	Version   string `json:"version,omitempty"`
	Node      string `json:"node,omitempty"`

	// Manifest export: what the archive holds.
	Objects       int32 `json:"objects,omitempty"`
	Namespaces    int32 `json:"namespaces,omitempty"`
	ResourceTypes int32 `json:"resourceTypes,omitempty"`

	// Manifest restore: what happened to the objects.
	Created        int32 `json:"created,omitempty"`
	Updated        int32 `json:"updated,omitempty"`
	SkippedObjects int32 `json:"skippedObjects,omitempty"`
	Failed         int32 `json:"failed,omitempty"`

	// Manifest export of applications: for each entry of
	// spec.applications, the stored objects of its closure per kind.
	Applications []string `json:"applications,omitempty"`
}

// Failure returns the Result of an agent that failed with err.
func Failure(err error) Result {
	return Result{OK: false, Message: truncate(err.Error(), MaxMessageLength)}
}

// Skip returns the Result of an agent that has nothing it can do.
func Skip(reason string) Result {
	return Result{OK: true, Skipped: true, Message: truncate(reason, MaxMessageLength)}
}

// Write stores the Result where Kubernetes picks it up as the termination
// message: the file named by KBO_TERMINATION_LOG, or /dev/termination-log.
func (r Result) Write() error {
	r.Message = truncate(r.Message, MaxMessageLength)
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	path := os.Getenv(TerminationLogEnv)
	if path == "" {
		path = DefaultTerminationLog
	}
	// The kubelet reads the file as another user.
	if err := os.WriteFile(path, data, 0o644); err != nil { //nolint:gosec // see above
		return fmt.Errorf("write result: %w", err)
	}
	return nil
}

// ParseResult reads a Result from a container's termination message.
func ParseResult(message string) (Result, error) {
	var r Result
	if err := json.Unmarshal([]byte(message), &r); err != nil {
		return Result{}, fmt.Errorf("termination message is not an agent result: %w", err)
	}
	return r, nil
}

// Truncate cuts s to at most n bytes without splitting a UTF-8 sequence,
// marking a cut with "…".
func Truncate(s string, n int) string { return truncate(s, n) }

// truncate cuts s to at most n bytes without splitting a UTF-8 sequence.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n - len("…")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
