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
	"github.com/Shavell/kbo/internal/controller"
	"github.com/Shavell/kbo/internal/incremental"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/azure"
	"github.com/Shavell/kbo/internal/store/crypt"
	"github.com/Shavell/kbo/internal/store/fs"
	"github.com/Shavell/kbo/internal/store/gcs"
	"github.com/Shavell/kbo/internal/store/s3"
	"github.com/Shavell/kbo/internal/store/sftp"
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

Flags of every command, for one kind of storage:
  --dir <path>                 a directory (a mounted export or volume)
  --s3-endpoint <url>          an S3-compatible bucket; credentials are read from
  --s3-bucket <name>           AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and
  --s3-region <name>           AWS_SESSION_TOKEN
  --s3-addressing-style <s>    Auto, Path or VirtualHosted
  --s3-ca-file <file>          PEM certificates to trust for the endpoint
  --azure-account <name>       a container of Azure Blob Storage; credentials are
  --azure-container <name>     read from AZURE_STORAGE_KEY (a shared key) or
  --azure-endpoint <url>       AZURE_STORAGE_SAS_TOKEN
  --gcs-bucket <name>          a bucket of Google Cloud Storage
  --gcs-endpoint <url>         another endpoint, such as an emulator
  --gcs-credentials-file <f>   the JSON key of a service account; defaults to
                               GOOGLE_APPLICATION_CREDENTIALS. Without one, requests
                               are not authenticated (for an emulator only)
  --sftp-host <name>           a directory of an SFTP server; the password is read
  --sftp-port <port>           from KBO_SFTP_PASSWORD (default port 22)
  --sftp-path <dir>            the directory of spec.sftp.path
  --sftp-user <name>           the user to log in as
  --sftp-private-key <file>    a private key without a passphrase
  --sftp-known-hosts <file>    the server's host keys (spec.sftp.knownHosts), required
Flags of every command:
  --prefix <path>              the prefix of the BackupStorage
  --age-identity <file>        age identities of an encrypted storage
                               (the "identity" key of its encryption Secret)
  --encrypted-only             with --age-identity: refuse objects that are not
                               encrypted (see spec.encryption.readUnencrypted)
`

// storageFlags are the flags that say where the storage is.
type storageFlags struct {
	dir, endpoint, bucket, region, addressing, caFile, prefix, identity string
	azureAccount, azureContainer, azureEndpoint                         string
	gcsBucket, gcsEndpoint, gcsCredentials                              string
	sftpHost, sftpPath, sftpUser, sftpPrivateKey, sftpKnownHosts        string
	sftpPort                                                            int
	output                                                              string
	encryptedOnly                                                       bool
}

func (f *storageFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.dir, "dir", "", "")
	fs.StringVar(&f.endpoint, "s3-endpoint", "", "")
	fs.StringVar(&f.bucket, "s3-bucket", "", "")
	fs.StringVar(&f.region, "s3-region", "", "")
	fs.StringVar(&f.addressing, "s3-addressing-style", "", "")
	fs.StringVar(&f.caFile, "s3-ca-file", "", "")
	fs.StringVar(&f.azureAccount, "azure-account", "", "")
	fs.StringVar(&f.azureContainer, "azure-container", "", "")
	fs.StringVar(&f.azureEndpoint, "azure-endpoint", "", "")
	fs.StringVar(&f.gcsBucket, "gcs-bucket", "", "")
	fs.StringVar(&f.gcsEndpoint, "gcs-endpoint", "", "")
	fs.StringVar(&f.gcsCredentials, "gcs-credentials-file", os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"), "")
	fs.StringVar(&f.sftpHost, "sftp-host", "", "")
	fs.IntVar(&f.sftpPort, "sftp-port", sftp.DefaultPort, "")
	fs.StringVar(&f.sftpPath, "sftp-path", "", "")
	fs.StringVar(&f.sftpUser, "sftp-user", "", "")
	fs.StringVar(&f.sftpPrivateKey, "sftp-private-key", "", "")
	fs.StringVar(&f.sftpKnownHosts, "sftp-known-hosts", "", "")
	fs.StringVar(&f.prefix, "prefix", "", "")
	fs.StringVar(&f.identity, "age-identity", "", "")
	fs.BoolVar(&f.encryptedOnly, "encrypted-only", false, "")
}

// open opens the storage the flags describe, decrypting with the age
// identities when they are given.
func (f *storageFlags) open(ctx context.Context) (store.Store, error) {
	s, err := f.openRaw(ctx)
	if err != nil || f.identity == "" {
		return s, err
	}
	keys, err := readKeys(f.identity, "")
	if err != nil {
		return nil, err
	}
	c, err := crypt.New(s, keys)
	if err != nil {
		return nil, err
	}
	c.RefusePlaintext = f.encryptedOnly
	return c, nil
}

func (f *storageFlags) openRaw(ctx context.Context) (store.Store, error) {
	if err := store.ValidatePrefix(f.prefix); err != nil {
		return nil, fmt.Errorf("--prefix: %w", err)
	}
	given := 0
	for _, flag := range []string{f.dir, f.endpoint, f.azureAccount, f.gcsBucket, f.sftpHost} {
		if flag != "" {
			given++
		}
	}
	switch {
	case given > 1:
		return nil, errors.New("give one of --dir, --s3-endpoint, --azure-account, --gcs-bucket and --sftp-host")
	case f.azureAccount != "":
		return azure.New(azure.Config{
			Account: f.azureAccount, Container: f.azureContainer, Endpoint: f.azureEndpoint, Prefix: f.prefix,
			AccountKey: os.Getenv(controller.EnvAzureKey), SASToken: os.Getenv(controller.EnvAzureSASToken),
		})
	case f.gcsBucket != "":
		cfg := gcs.Config{Bucket: f.gcsBucket, Endpoint: f.gcsEndpoint, Prefix: f.prefix}
		if f.gcsCredentials != "" {
			key, err := os.ReadFile(f.gcsCredentials)
			if err != nil {
				return nil, fmt.Errorf("--gcs-credentials-file: %w", err)
			}
			cfg.CredentialsJSON = key
		}
		return gcs.New(ctx, cfg)
	case f.sftpHost != "":
		if f.sftpKnownHosts == "" {
			return nil, errors.New("--sftp-known-hosts is required: the host key of the server is always checked")
		}
		known, err := os.ReadFile(f.sftpKnownHosts)
		if err != nil {
			return nil, fmt.Errorf("--sftp-known-hosts: %w", err)
		}
		cfg := sftp.Config{
			Host: f.sftpHost, Port: f.sftpPort, Path: f.sftpPath, Prefix: f.prefix, User: f.sftpUser,
			Password: os.Getenv(controller.EnvSFTPPassword), KnownHosts: string(known),
		}
		if f.sftpPrivateKey != "" {
			if cfg.PrivateKey, err = os.ReadFile(f.sftpPrivateKey); err != nil {
				return nil, fmt.Errorf("--sftp-private-key: %w", err)
			}
		}
		return sftp.New(cfg)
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
	return nil, errors.New("say where the storage is: --dir, --s3-endpoint, --azure-account, --gcs-bucket or --sftp-host")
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
	if flags.encryptedOnly && flags.identity == "" {
		// Without keys nothing is decrypted, and nothing would be refused.
		return usage("--encrypted-only needs --age-identity")
	}
	s, err := flags.open(ctx)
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
		case errors.Is(err, layout.ErrEncrypted):
			fmt.Fprintf(w, "%s\t-\t-\t-\t-\tencrypted: pass --age-identity with the key that encrypted it\n", name)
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

// readIndex reads the index of a backup. One that is encrypted, read
// without --age-identity, says how to read it.
func readIndex(ctx context.Context, s store.Store, backup string) (*layout.Index, error) {
	index, err := layout.ReadIndex(ctx, s, backup)
	if errors.Is(err, layout.ErrEncrypted) {
		return nil, fmt.Errorf("backup %s is encrypted: pass --age-identity <file> with the key that encrypted it", backup)
	}
	return index, err
}

func storageShow(ctx context.Context, s store.Store, backup string, stdout io.Writer) error {
	index, err := readIndex(ctx, s, backup)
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
			copied := string(item.Type)
			if item.Type == kbov1.VolumeCopyIncremental {
				copied = fmt.Sprintf("incremental on %s (depth %d, %s not stored again)", item.Parent, item.Depth, layout.HumanSize(item.BytesSaved))
			}
			details := strings.TrimSpace(fmt.Sprintf("%d files %s %s %s", item.Files, item.Method, copied, item.Message))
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
	index, err := readIndex(ctx, s, backup)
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
		descriptor, n, err := verifyArtifact(ctx, s, all[name])
		if err == nil && descriptor.Volume.Parent() != "" {
			err = verifyChain(ctx, s, backup, descriptor.Volume)
		}
		if err != nil {
			failed++
			fmt.Fprintf(stdout, "FAILED  %s: %v\n", name, err)
			continue
		}
		note := ""
		if parent := descriptor.Volume.Parent(); parent != "" {
			note = fmt.Sprintf("; incremental on %s, the chain of %d copies verified", parent, descriptor.Volume.Depth()+1)
		}
		fmt.Fprintf(stdout, "ok      %s: %d chunks, %s stored, %s of data%s\n", name, len(descriptor.Chunks), layout.HumanSize(descriptor.StoredBytes), layout.HumanSize(n), note)
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d parts of backup %s failed verification", failed, len(names), backup)
	}
	fmt.Fprintf(stdout, "Backup %s: all %d parts verified\n", backup, len(names))
	return nil
}

// verifyArtifact reads the data of an artifact and its side streams (the
// file index and deletion list of a volume copy) and checks every
// checksum. It returns the descriptor and the size of the data.
func verifyArtifact(ctx context.Context, s store.Store, prefix string) (layout.Artifact, int64, error) {
	descriptor, r, err := artifact.Open(ctx, s, prefix)
	if err != nil {
		return descriptor, 0, err
	}
	n, err := io.Copy(io.Discard, r)
	r.Close()
	if err != nil {
		return descriptor, n, err
	}
	var streams []*layout.Stream
	if v := descriptor.Volume; v != nil {
		streams = append(streams, v.Files)
		if v.Incremental != nil {
			streams = append(streams, v.Incremental.Deletions)
		}
	}
	for _, st := range streams {
		if st == nil {
			continue
		}
		rc, err := artifact.OpenStream(ctx, s, prefix, *st)
		if err != nil {
			return descriptor, n, err
		}
		_, err = io.Copy(io.Discard, rc)
		rc.Close()
		if err != nil {
			return descriptor, n, fmt.Errorf("%s: %w", st.Name, err)
		}
	}
	return descriptor, n, nil
}

// verifyChain checks that the chain of an incremental volume copy is
// complete and that the tree it stands for can be read from it, with every
// checksum of every copy.
func verifyChain(ctx context.Context, s store.Store, backup string, v *layout.VolumeDetails) error {
	chain, err := volumeChain(ctx, s, backup, v.Namespace, v.Claim)
	if err != nil {
		return err
	}
	return chain.WriteTar(ctx, io.Discard)
}

// volumeChain finds and checks the chain of the copy of a volume.
func volumeChain(ctx context.Context, s store.Store, backup, namespace, claim string) (*incremental.Chain, error) {
	layers, err := incremental.FindChain(ctx, s, backup, namespace, claim)
	if err != nil {
		return nil, err
	}
	return incremental.ReadChain(ctx, layers)
}

func storageDownload(ctx context.Context, s store.Store, backup, part, output string, stdout, stderr io.Writer) error {
	index, err := readIndex(ctx, s, backup)
	if err != nil {
		return err
	}
	prefix, ok := parts(index)[part]
	if !ok {
		return fmt.Errorf("backup %s has no part %q with data; \"kbo storage show %s\" lists its parts", backup, part, backup)
	}
	var r io.ReadCloser
	if namespace, claim, isVolume := strings.Cut(strings.TrimPrefix(part, "volume/"), "/"); isVolume && strings.HasPrefix(part, "volume/") {
		// A volume is always the whole tree: an incremental copy is merged
		// with its chain into the archive a full copy would be.
		chain, err := volumeChain(ctx, s, backup, namespace, claim)
		if err != nil {
			return fmt.Errorf("%w; download the copies of the chain one by one from the backups it names, or restore the volume with kbo", err)
		}
		if n := len(chain.Layers); n > 1 {
			names := make([]string, n)
			for i, l := range chain.Layers {
				names[i] = l.Backup
			}
			fmt.Fprintf(stderr, "%s of backup %s is incremental: merging the chain %s\n", part, backup, strings.Join(names, " -> "))
		}
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(chain.WriteTar(ctx, pw)) }()
		r = pr
	} else {
		_, r, err = artifact.Open(ctx, s, prefix)
		if err != nil {
			return err
		}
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
