package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	iofs "io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Shavell/kbo/internal/controller"
	"github.com/Shavell/kbo/internal/gateway"
	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/azure"
	"github.com/Shavell/kbo/internal/store/crypt"
	"github.com/Shavell/kbo/internal/store/fs"
	"github.com/Shavell/kbo/internal/store/gcs"
	"github.com/Shavell/kbo/internal/store/s3"
	"github.com/Shavell/kbo/internal/store/sftp"
	"github.com/Shavell/kbo/internal/version"
)

// staleTemporaryAge is how old a file or a pending multipart upload left
// by an interrupted upload must be before the gateway removes it at start.
const staleTemporaryAge = 24 * time.Hour

// runGateway serves the gateway protocol on the storage its environment
// describes, until ctx ends.
func runGateway(ctx context.Context, log *slog.Logger) error {
	readOnly, _ := strconv.ParseBool(os.Getenv(controller.EnvReadOnly))
	backend, err := openStore(ctx, readOnly, log)
	if err != nil {
		return err
	}
	keyFile, err := requireEnv(controller.EnvTokenKey)
	if err != nil {
		return err
	}
	key, err := os.ReadFile(keyFile)
	if err != nil {
		return fmt.Errorf("token key: %w", err)
	}
	// The reader key is optional: a gateway Secret of an earlier version
	// has none.
	var readerKey []byte
	if file := os.Getenv(controller.EnvReaderTokenKey); file != "" {
		if readerKey, err = os.ReadFile(file); err != nil && !errors.Is(err, iofs.ErrNotExist) { //nolint:gosec // a path the operator sets
			return fmt.Errorf("reader token key: %w", err)
		}
		if len(readerKey) > 0 && len(readerKey) < gateway.KeySize {
			return fmt.Errorf("reader token key: shorter than %d bytes", gateway.KeySize)
		}
	}
	certFile, err := requireEnv(controller.EnvTLSCert)
	if err != nil {
		return err
	}
	tlsKeyFile, err := requireEnv(controller.EnvTLSKey)
	if err != nil {
		return err
	}

	if backend, err = encrypted(backend); err != nil {
		return err
	}
	bandwidth, err := bandwidthLimit()
	if err != nil {
		return err
	}
	server := &gateway.Server{Store: backend, Key: key, ReaderKey: readerKey, ReadOnly: readOnly, Limit: bandwidth, Log: log}
	go server.RunProbes(ctx)

	httpServer := &http.Server{
		Addr:              env(controller.EnvListen, fmt.Sprintf(":%d", gateway.DefaultPort)),
		Handler:           server,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       2 * time.Minute,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS13},
		// HTTP/1.1 only: every transfer has a connection of its own, and
		// the server offers no protocol it does not need.
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
		ErrorLog:     slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	log.Info("storage gateway starts", "version", version.Version, "listen", httpServer.Addr, "readOnly", readOnly,
		"bandwidth", bandwidth.Rate())

	failed := make(chan error, 1)
	go func() { failed <- httpServer.ListenAndServeTLS(certFile, tlsKeyFile) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	log.Info("storage gateway stops")
	shutdown, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdown); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

// openStore opens the storage the gateway's environment describes.
func openStore(ctx context.Context, readOnly bool, log *slog.Logger) (store.Store, error) {
	prefix := os.Getenv(controller.EnvStorePrefix)
	if err := store.ValidatePrefix(prefix); err != nil {
		return nil, fmt.Errorf("%s: %w", controller.EnvStorePrefix, err)
	}
	switch kind := os.Getenv(controller.EnvStoreType); kind {
	case "s3":
		cfg := s3.Config{
			Endpoint:        os.Getenv(controller.EnvS3Endpoint),
			Bucket:          os.Getenv(controller.EnvS3Bucket),
			Region:          os.Getenv(controller.EnvS3Region),
			Prefix:          prefix,
			AccessKeyID:     os.Getenv(controller.EnvS3AccessKey),
			SecretAccessKey: os.Getenv(controller.EnvS3SecretKey),
			SessionToken:    os.Getenv(controller.EnvS3SessionToken),
			AddressingStyle: os.Getenv(controller.EnvS3Addressing),
		}
		cfg.InsecureSkipTLSVerify, _ = strconv.ParseBool(os.Getenv(controller.EnvS3SkipTLSVerify))
		if caFile := os.Getenv(controller.EnvS3CAFile); caFile != "" {
			bundle, err := os.ReadFile(caFile) //nolint:gosec // a path the operator sets
			if err != nil {
				return nil, fmt.Errorf("S3 CA bundle: %w", err)
			}
			cfg.CABundle = bundle
		}
		bucket, err := s3.New(cfg)
		if err != nil {
			return nil, err
		}
		if !readOnly {
			go func() {
				if n, err := bucket.SweepUploads(ctx, staleTemporaryAge); err != nil {
					log.Warn("aborting interrupted uploads failed", "error", err.Error())
				} else if n > 0 {
					log.Info("aborted interrupted uploads", "uploads", n)
				}
			}()
		}
		return bucket, nil
	case "azure":
		return azure.New(azure.Config{
			Account:    os.Getenv(controller.EnvAzureAccount),
			Container:  os.Getenv(controller.EnvAzureContainer),
			Endpoint:   os.Getenv(controller.EnvAzureEndpoint),
			Prefix:     prefix,
			AccountKey: os.Getenv(controller.EnvAzureKey),
			SASToken:   os.Getenv(controller.EnvAzureSASToken),
		})
	case "gcs":
		credentials, err := requireEnv(controller.EnvGCSCredentials)
		if err != nil {
			return nil, err
		}
		return gcs.New(ctx, gcs.Config{
			Bucket:          os.Getenv(controller.EnvGCSBucket),
			Endpoint:        os.Getenv(controller.EnvGCSEndpoint),
			Prefix:          prefix,
			CredentialsJSON: []byte(credentials),
		})
	case "sftp":
		port, err := strconv.Atoi(env(controller.EnvSFTPPort, "22"))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", controller.EnvSFTPPort, err)
		}
		server, err := sftp.New(sftp.Config{
			Host:       os.Getenv(controller.EnvSFTPHost),
			Port:       port,
			Path:       os.Getenv(controller.EnvSFTPPath),
			Prefix:     prefix,
			User:       os.Getenv(controller.EnvSFTPUser),
			Password:   os.Getenv(controller.EnvSFTPPassword),
			PrivateKey: []byte(os.Getenv(controller.EnvSFTPPrivateKey)),
			KnownHosts: os.Getenv(controller.EnvSFTPKnownHosts),
		})
		if err != nil {
			return nil, err
		}
		if !readOnly {
			go func() {
				if n, err := server.SweepTemporary(ctx, staleTemporaryAge); err != nil {
					log.Warn("removing files of interrupted uploads failed", "error", err.Error())
				} else if n > 0 {
					log.Info("removed files of interrupted uploads", "files", n)
				}
			}()
		}
		return server, nil
	case "fs":
		root, err := requireEnv(controller.EnvFSRoot)
		if err != nil {
			return nil, err
		}
		// The prefix is a validated key: it stays below the root.
		dir := filepath.Join(root, filepath.FromSlash(prefix))
		if !readOnly {
			if err := os.MkdirAll(dir, 0o750); err != nil { //nolint:gosec // dir is below the configured root
				return nil, fmt.Errorf("storage directory: %w", err)
			}
		}
		files, err := fs.New(dir)
		if err != nil {
			return nil, fmt.Errorf("storage directory: %w", err)
		}
		if !readOnly {
			go func() {
				if n, err := files.SweepTemporary(ctx, staleTemporaryAge); err != nil {
					log.Warn("removing files of interrupted uploads failed", "error", err.Error())
				} else if n > 0 {
					log.Info("removed files of interrupted uploads", "files", n)
				}
			}()
		}
		return files, nil
	default:
		return nil, fmt.Errorf("%s=%q: want s3, azure, gcs, sftp or fs", controller.EnvStoreType, kind)
	}
}

// encrypted wraps the store in encryption when the gateway has age keys.
func encrypted(s store.Store) (store.Store, error) {
	identities := os.Getenv(controller.EnvAgeIdentities)
	if identities == "" {
		return s, nil
	}
	keys, err := readKeys(identities, os.Getenv(controller.EnvAgeRecipients))
	if err != nil {
		return nil, err
	}
	c, err := crypt.New(s, keys)
	if err != nil {
		return nil, err
	}
	// Unset (a gateway of an earlier version) reads them, as before.
	if v := os.Getenv(controller.EnvAgeReadPlain); v != "" {
		read, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", controller.EnvAgeReadPlain, err)
		}
		c.RefusePlaintext = !read
	}
	return c, nil
}

// readKeys reads an age identity file and an optional recipients file;
// a recipients file that does not exist counts as empty.
func readKeys(identityFile, recipientsFile string) (crypt.Keys, error) {
	identities, err := os.ReadFile(identityFile) //nolint:gosec // a path the operator or the administrator sets
	if err != nil {
		return crypt.Keys{}, fmt.Errorf("age identity: %w", err)
	}
	var recipients []byte
	if recipientsFile != "" {
		recipients, err = os.ReadFile(recipientsFile) //nolint:gosec // as above
		if err != nil && !errors.Is(err, iofs.ErrNotExist) {
			return crypt.Keys{}, fmt.Errorf("age recipients: %w", err)
		}
	}
	return crypt.ParseKeys(string(identities), string(recipients))
}
