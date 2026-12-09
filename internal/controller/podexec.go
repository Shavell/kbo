package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"
	"k8s.io/streaming/pkg/httpstream"
)

// PodExecutor runs a command in a container of a running pod. It returns
// the command's exit status when the command ran to its end, and an error
// when it could not be started or was cut off (ctx ended, the connection
// broke). The command's standard output and error both go to output.
type PodExecutor interface {
	Exec(ctx context.Context, namespace, pod, container string, command []string, output io.Writer) (exitCode int, err error)
}

// RemoteExecutor runs commands through the pods/exec subresource of the
// API server: over WebSocket, or SPDY where the server or a proxy on the
// way does not upgrade to WebSocket.
type RemoteExecutor struct {
	config *rest.Config
	client rest.Interface
}

// NewRemoteExecutor returns an executor that uses config to reach the API server.
func NewRemoteExecutor(config *rest.Config) (*RemoteExecutor, error) {
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	return &RemoteExecutor{config: config, client: clientset.CoreV1().RESTClient()}, nil
}

// Exec implements PodExecutor.
func (e *RemoteExecutor) Exec(ctx context.Context, namespace, pod, container string, command []string, output io.Writer) (int, error) {
	req := e.client.Post().Resource("pods").Namespace(namespace).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container, Command: command, Stdout: true, Stderr: true,
		}, scheme.ParameterCodec)
	websocket, err := remotecommand.NewWebSocketExecutor(e.config, http.MethodGet, req.URL().String())
	if err != nil {
		return -1, err
	}
	spdy, err := remotecommand.NewSPDYExecutor(e.config, http.MethodPost, req.URL())
	if err != nil {
		return -1, err
	}
	executor, err := remotecommand.NewFallbackExecutor(websocket, spdy, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
	if err != nil {
		return -1, err
	}
	err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: output, Stderr: output})
	var exit utilexec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &exit) && exit.Exited():
		return exit.ExitStatus(), nil
	case ctx.Err() != nil:
		return -1, ctx.Err()
	}
	// A failed request names its URL, and the query of that URL holds the
	// command: the error ends up in the Backup's status and an Event.
	message := err.Error()
	if query := req.URL().RawQuery; query != "" {
		message = strings.ReplaceAll(message, query, "<options>")
	}
	return -1, fmt.Errorf("exec in pod %s/%s: %s", namespace, pod, message)
}

// tailBuffer keeps the last bytes written to it. Writes may come from two
// streams at once.
type tailBuffer struct {
	mu        sync.Mutex
	max       int
	buf       []byte
	truncated bool
}

func newTailBuffer(limit int) *tailBuffer { return &tailBuffer{max: limit} }

// Write implements io.Writer; it never fails.
func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	if len(p) >= t.max {
		t.truncated = t.truncated || len(p) > t.max || len(t.buf) > 0
		t.buf = append(t.buf[:0], p[len(p)-t.max:]...)
		return n, nil
	}
	if over := len(t.buf) + len(p) - t.max; over > 0 {
		t.truncated = true
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

// String returns the kept output as valid UTF-8 without surrounding
// space; "…" in front says that earlier output was dropped.
func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return tail(string(t.buf), t.max, t.truncated)
}

// tail returns at most limit bytes of the end of s (plus the "…"
// marker), valid UTF-8, without surrounding space.
func tail(s string, limit int, truncated bool) string {
	if len(s) > limit {
		s, truncated = s[len(s)-limit:], true
	}
	// A cut may have split a character: drop its continuation bytes.
	for i := 0; i < utf8.UTFMax && i < len(s) && !utf8.RuneStart(s[0]); i++ {
		s = s[1:]
	}
	s = strings.TrimSpace(strings.ToValidUTF8(s, "?"))
	if truncated && s != "" {
		s = "…" + s
	}
	return s
}
