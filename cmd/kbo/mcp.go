package main

import (
	"cmp"
	"context"
	"crypto/subtle"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/controller"
	"github.com/Shavell/kbo/internal/mcpserver"
	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/version"
)

const mcpUsage = `Usage: kbo mcp [flags]

Serves kbo's tools over the Model Context Protocol, for AI assistants.
By default on standard input and output, for a client that starts the
command; with --listen over streamable HTTP at /mcp, which needs a bearer
token (--token-file or $KBO_MCP_TOKEN).

The tools only read kbo's objects unless --allow-write is given; then they
can also take a backup, start a restore, suspend or resume a schedule and
delete a backup. They act with the identity of the kubeconfig (or, in a
pod, of its ServiceAccount).

With --storage-contents, list_backup_contents also lists the objects and
files inside a backup. It reads them through the storage's gateway with
short-lived read tokens, signed with the reader key from the Secret
kbo-read-access in the operator namespace; that needs get on that Secret
and a network path to the gateways, so in practice the server must run in
the cluster. The reader keys read every backup in full.

Flags:
`

// mcpReadTokenLifetime is how long a read token of list_backup_contents
// is valid: longer than one call may take.
const mcpReadTokenLifetime = 10 * time.Minute

// runMCP runs the MCP server until ctx ends or the client disconnects.
func runMCP(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("kbo mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, mcpUsage); fs.PrintDefaults() }
	kubeconfig := fs.String("kubeconfig", "", "kubeconfig file (default: $KUBECONFIG, ~/.kube/config, or the pod's ServiceAccount)")
	kubeContext := fs.String("context", "", "kubeconfig context (default: the current one)")
	allowWrite := fs.Bool("allow-write", false, "add the tools that create, change or delete objects")
	listen := fs.String("listen", "", "serve streamable HTTP on this address, e.g. :8090, instead of standard input and output")
	tokenFile := fs.String("token-file", "", "file with the bearer token HTTP clients must send (default: $KBO_MCP_TOKEN)")
	namespace := fs.String("namespace", cmp.Or(os.Getenv("POD_NAMESPACE"), "kbo-system"), "the operator namespace, with the gateways and the Secret "+controller.ReadAccessSecret)
	storageContents := fs.Bool("storage-contents", false, "let list_backup_contents read manifest and volume archives through the gateways")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		fs.Usage()
		return errUsage
	}

	c, err := kboClient(*kubeconfig, *kubeContext)
	if err != nil {
		return err
	}
	opts := mcpserver.Options{Client: c, AllowWrite: *allowWrite, Version: version.Version}
	if *storageContents {
		opts.OpenStorage = func(ctx context.Context, storage, prefix string) (store.Store, func(), error) {
			now := time.Now()
			reader, err := controller.OpenReader(ctx, c, *namespace, storage, prefix, "mcp", now, now.Add(mcpReadTokenLifetime))
			if err != nil {
				return nil, nil, err
			}
			return reader, reader.Close, nil
		}
	}
	server := mcpserver.New(opts)
	if *listen == "" {
		return server.Run(ctx, &mcp.StdioTransport{})
	}

	token := os.Getenv("KBO_MCP_TOKEN")
	if *tokenFile != "" {
		data, err := os.ReadFile(*tokenFile)
		if err != nil {
			return fmt.Errorf("token file: %w", err)
		}
		token = strings.TrimSpace(string(data))
	}
	if len(token) < 16 {
		return errors.New("serving over HTTP needs a bearer token of at least 16 characters (--token-file or $KBO_MCP_TOKEN)")
	}
	log := newLogger(stderr)
	mux := http.NewServeMux()
	mux.Handle("/mcp", requireToken(token, mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	httpServer := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 15 * time.Second,
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn)}
	log.Info("MCP server starts", "version", version.Version, "listen", *listen, "allowWrite", *allowWrite)

	failed := make(chan error, 1)
	go func() { failed <- httpServer.ListenAndServe() }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return httpServer.Shutdown(shutdown)
}

// requireToken lets a request through only with the bearer token. The
// scheme is case-insensitive, as RFC 7235 makes every authentication
// scheme; the token is compared in constant time.
func requireToken(token string, next http.Handler) http.Handler {
	want := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, got, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "a valid bearer token is required", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// kboClient returns a client for kbo's kinds from a kubeconfig, or from the
// pod's ServiceAccount when none is found.
func kboClient(kubeconfig, kubeContext string) (client.Client, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		rules.ExplicitPath = kubeconfig
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules,
		&clientcmd.ConfigOverrides{CurrentContext: kubeContext}).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("kubeconfig: %w", err)
	}
	cfg.UserAgent = "kbo-mcp/" + version.Version
	scheme := runtime.NewScheme()
	if err := kbov1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	// Secrets: the read access Secret of list_backup_contents.
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	return client.New(cfg, client.Options{Scheme: scheme})
}
