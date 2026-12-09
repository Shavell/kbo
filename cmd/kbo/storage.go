package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"filippo.io/age"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/crypt"
	"github.com/Shavell/kbo/internal/store/fs"
	"github.com/Shavell/kbo/internal/store/s3"
)

const storageUsage = `Usage: kbo storage <command> [flags] [arguments]

Reads a backup storage directly, without a cluster.

Commands:
  list                         the backups in the storage
  show <backup>                the parts and volumes of a backup
  verify <backup>              read every chunk of a backup and check its checksums
  keygen                       print a new age identity for an encrypted storage,
                               with its public key as a comment
  download <backup> <part> -o <file>
                               write the verified, decompressed data of one part:
                               "etcd" (the snapshot file), "manifests" (a tar
                               archive) or "volume/<namespace>/<claim>" (a tar
                               archive); "-o -" writes to standard output

Flags of every command:
  --dir <path>                 the storage is a directory (a mounted export or volume)
  --s3-endpoint <url>          the storage is a bucket; credentials are read from
  --s3-bucket <name>           AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and
  --s3-region <name>           AWS_SESSION_TOKEN
  --s3-addressing-style <s>    Auto, Path or VirtualHosted
  --s3-ca-file <file>          PEM certificates to trust for the endpoint
  --prefix <path>              the prefix of the BackupStorage
  --age-identity <file>        age identities of an encrypted storage
                               (the "identity" key of its encryption Secret)
`

// storageFlags are the flags that say where the storage is.
type storageFlags struct {
	dir, endpoint, bucket, region, addressing, caFile, prefix, identity string
	output                                                              string
}

func (f *storageFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.dir, "dir", "", "")
	fs.StringVar(&f.endpoint, "s3-endpoint", "", "")
	fs.StringVar(&f.bucket, "s3-bucket", "", "")
	fs.StringVar(&f.region, "s3-region", "", "")
	fs.StringVar(&f.addressing, "s3-addressing-style", "", "")
	fs.StringVar(&f.caFile, "s3-ca-file", "", "")
	fs.StringVar(&f.prefix, "prefix", "", "")
	fs.StringVar(&f.identity, "age-identity", "", "")
}

// open opens the storage the flags describe, decrypting with the age
// identities when they are given.
func (f *storageFlags) open() (store.Store, error) {
	s, err := f.openRaw()
	if err != nil || f.identity == "" {
		return s, err
	}
	keys, err := readKeys(f.identity, "")
	if err != nil {
		return nil, err
	}
	return crypt.New(s, keys)
}

func (f *storageFlags) openRaw() (store.Store, error) {
	if err := store.ValidatePrefix(f.prefix); err != nil {
		return nil, fmt.Errorf("--prefix: %w", err)
	}
	switch {
	case f.dir != "" && f.endpoint != "":
		return nil, errors.New("give either --dir or --s3-endpoint, not both")
	case f.dir != "":
		return fs.New(path.Join(f.dir, f.prefix))
	case f.endpoint != "":
		cfg := s3.Config{
			Endpoint: f.endpoint, Bucket: f.bucket, Region: f.region, Prefix: f.prefix, AddressingStyle: f.addressing,
			AccessKeyID: os.Getenv("AWS_ACCESS_KEY_ID"), SecretAccessKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
			SessionToken: os.Getenv("AWS_SESSION_TOKEN"),
		}
		if f.caFile != "" {
			bundle, err := os.ReadFile(f.caFile)
			if err != nil {
				return nil, err
			}
			cfg.CABundle = bundle
		}
		return s3.New(cfg)
	}
	return nil, errors.New("say where the storage is: --dir or --s3-endpoint with --s3-bucket")
}

// runStorage runs "kbo storage".
func runStorage(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stderr, storageUsage)
		if len(args) == 0 {
			return errUsage
		}
		return nil
	}
	command := args[0]
	if command == "keygen" {
		return storageKeygen(stdout)
	}
	var flags storageFlags
	fset := flag.NewFlagSet("kbo storage "+command, flag.ContinueOnError)
	fset.SetOutput(stderr)
	fset.Usage = func() { fmt.Fprint(stderr, storageUsage) }
	flags.register(fset)
	if command == "download" {
		fset.StringVar(&flags.output, "o", "", "")
	}
	// Flags may come before or after the arguments.
	var positional []string
	rest := args[1:]
	for len(rest) > 0 {
		if err := fset.Parse(rest); err != nil {
			return err
		}
		if fset.NArg() == 0 {
			break
		}
		positional = append(positional, fset.Arg(0))
		rest = fset.Args()[1:]
	}
	usage := func(message string) error {
		fmt.Fprintf(stderr, "kbo storage %s: %s\n\n%s", command, message, storageUsage)
		return errUsage
	}
	wantArgs := map[string]int{"list": 0, "show": 1, "verify": 1, "download": 2}
	want, known := wantArgs[command]
	if !known {
		return usage("unknown command")
	}
	if len(positional) != want {
		return usage(fmt.Sprintf("want %d arguments, got %d", want, len(positional)))
	}
	s, err := flags.open()
	if err != nil {
		return err
	}
	switch command {
	case "list":
		return storageList(ctx, s, stdout)
	case "show":
		return storageShow(ctx, s, positional[0], stdout)
	case "verify":
		return storageVerify(ctx, s, positional[0], stdout)
	default:
		if flags.output == "" {
			return usage("-o <file> is required")
		}
		return storageDownload(ctx, s, positional[0], positional[1], flags.output, stdout, stderr)
	}
}

func storageList(ctx context.Context, s store.Store, stdout io.Writer) error {
	listing, err := s.List(ctx, layout.BackupsDir)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tPHASE\tSTARTED\tSIZE\tKUBERNETES\tNOTE")
	for _, dir := range listing.Prefixes {
		name := path.Base(dir)
		index, err := layout.ReadIndex(ctx, s, name)
		switch {
		case errors.Is(err, store.ErrNotFound):
			fmt.Fprintf(w, "%s\t-\t-\t-\t-\tno index: unfinished or in progress\n", name)
		case err != nil:
			fmt.Fprintf(w, "%s\t-\t-\t-\t-\t%v\n", name, err)
		default:
			st := index.Backup.Status
			kubernetes := "-"
			if st.Cluster != nil {
				kubernetes = st.Cluster.KubernetesVersion
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t\n", name, st.Phase, formatTime(st.StartTime), st.Size, kubernetes)
		}
	}
	return w.Flush()
}

func storageShow(ctx context.Context, s store.Store, backup string, stdout io.Writer) error {
	index, err := layout.ReadIndex(ctx, s, backup)
	if err != nil {
		return err
	}
	st := index.Backup.Status
	fmt.Fprintf(stdout, "Backup:     %s\nPhase:      %s\nStarted:    %s\nCompleted:  %s\nSize:       %s\nWarnings:   %d\n",
		backup, st.Phase, formatTime(st.StartTime), formatTime(st.CompletionTime), st.Size, st.Warnings)
	if st.Cluster != nil {
		fmt.Fprintf(stdout, "Cluster:    %s (Kubernetes %s %s)\n", st.Cluster.UID, st.Cluster.KubernetesVersion, st.Cluster.Distribution)
	}
	if st.Message != "" {
		fmt.Fprintf(stdout, "Message:    %s\n", st.Message)
	}
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "\nPART\tPHASE\tSTORED\tDETAILS")
	if e := st.Etcd; e != nil {
		fmt.Fprintf(w, "etcd\t%s\t%s\t%s\n", e.Phase, layout.HumanSize(e.StoredBytes), strings.TrimSpace(fmt.Sprintf("%s %s %s", e.Datastore, e.Version, e.Message)))
	}
	if m := st.Manifests; m != nil {
		fmt.Fprintf(w, "manifests\t%s\t%s\t%d objects in %d namespaces %s\n", m.Phase, layout.HumanSize(m.StoredBytes), m.Objects, m.Namespaces, m.Message)
	}
	if v := st.Volumes; v != nil {
		for _, item := range v.Items {
			details := strings.TrimSpace(fmt.Sprintf("%d files %s %s", item.Files, item.Method, item.Message))
			fmt.Fprintf(w, "volume/%s/%s\t%s\t%s\t%s\n", item.Namespace, item.Name, item.Phase, layout.HumanSize(item.StoredBytes), details)
		}
	}
	return w.Flush()
}

// parts returns the artifact directories of a backup that hold data, by
// the names "download" takes.
func parts(index *layout.Index) map[string]string {
	name, st := index.Backup.Name, index.Backup.Status
	out := map[string]string{}
	if st.Etcd != nil && st.Etcd.Phase == kbov1.ComponentCompleted {
		out["etcd"] = layout.EtcdPrefix(name)
	}
	if st.Manifests != nil && st.Manifests.Phase == kbov1.ComponentCompleted {
		out["manifests"] = layout.ManifestsPrefix(name)
	}
	if st.Volumes != nil {
		for _, item := range st.Volumes.Items {
			if item.Phase == kbov1.ComponentCompleted {
				out["volume/"+item.Namespace+"/"+item.Name] = layout.VolumePrefix(name, item.Namespace, item.Name)
			}
		}
	}
	return out
}

func storageVerify(ctx context.Context, s store.Store, backup string, stdout io.Writer) error {
	index, err := layout.ReadIndex(ctx, s, backup)
	if err != nil {
		return err
	}
	all := parts(index)
	names := make([]string, 0, len(all))
	for name := range all {
		names = append(names, name)
	}
	slices.Sort(names)
	failed := 0
	for _, name := range names {
		descriptor, r, err := artifact.Open(ctx, s, all[name])
		var n int64
		if err == nil {
			n, err = io.Copy(io.Discard, r)
			r.Close()
		}
		if err != nil {
			failed++
			fmt.Fprintf(stdout, "FAILED  %s: %v\n", name, err)
			continue
		}
		fmt.Fprintf(stdout, "ok      %s: %d chunks, %s stored, %s of data\n", name, len(descriptor.Chunks), layout.HumanSize(descriptor.StoredBytes), layout.HumanSize(n))
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d parts of backup %s failed verification", failed, len(names), backup)
	}
	fmt.Fprintf(stdout, "Backup %s: all %d parts verified\n", backup, len(names))
	return nil
}

func storageDownload(ctx context.Context, s store.Store, backup, part, output string, stdout, stderr io.Writer) error {
	index, err := layout.ReadIndex(ctx, s, backup)
	if err != nil {
		return err
	}
	prefix, ok := parts(index)[part]
	if !ok {
		return fmt.Errorf("backup %s has no part %q with data; \"kbo storage show %s\" lists its parts", backup, part, backup)
	}
	_, r, err := artifact.Open(ctx, s, prefix)
	if err != nil {
		return err
	}
	defer r.Close()
	if output == "-" {
		_, err := io.Copy(stdout, r)
		return err
	}
	// Under a temporary name until every checksum held: a file with the
	// requested name is always complete and verified.
	temporary := output + ".partial"
	f, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, r)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(temporary)
		return err
	}
	if err := os.Rename(temporary, output); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "wrote %s (%s, verified)\n", output, layout.HumanSize(n))
	return nil
}

// formatTime prints a time of a status, "-" when it is not set.
func formatTime(t *metav1.Time) string {
	if t == nil || t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

// storageKeygen prints a new post-quantum hybrid age identity in the
// format of an age identity file, for the "identity" key of an encryption
// Secret.
func storageKeygen(stdout io.Writer) error {
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "# created: %s\n# public key: %s\n%s\n", time.Now().UTC().Format(time.RFC3339), id.Recipient(), id)
	return nil
}
