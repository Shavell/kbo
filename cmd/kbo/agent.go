//go:build linux

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/agent"
	"github.com/Shavell/kbo/internal/agent/etcd"
	"github.com/Shavell/kbo/internal/agent/manifests"
	"github.com/Shavell/kbo/internal/agent/restore"
	"github.com/Shavell/kbo/internal/agent/volume"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/clean"
	"github.com/Shavell/kbo/internal/controller"
	"github.com/Shavell/kbo/internal/gateway"
	"github.com/Shavell/kbo/internal/incremental"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/limit"
	"github.com/Shavell/kbo/internal/version"
)

// runAgent runs the agent named by the first argument and reports its
// result as the container's termination message. It returns the exit status.
func runAgent(ctx context.Context, args []string, log *slog.Logger, stderr io.Writer) int {
	agents := map[string]func(context.Context, *slog.Logger) (agent.Result, error){
		controller.RoleEtcd:             agentEtcd,
		controller.RoleManifests:        agentManifests,
		controller.RoleVolumeBackup:     agentVolumeBackup,
		controller.RoleVolumeRestore:    agentVolumeRestore,
		controller.RoleManifestsRestore: agentManifestsRestore,
	}
	if len(args) != 1 || agents[args[0]] == nil {
		fmt.Fprintln(stderr, "Usage: kbo agent etcd|manifests|volume-backup|volume-restore|manifests-restore")
		return 2
	}
	log = log.With("agent", args[0])
	var err error
	transferLimit, err = bandwidthLimit()
	log.Info("agent starts", "version", version.Version, "bandwidth", transferLimit.Rate())
	var result agent.Result
	if err == nil {
		result, err = agents[args[0]](ctx, log)
	}
	if err != nil {
		log.Error("agent failed", "error", err.Error())
		result = agent.Failure(err)
	}
	if werr := result.Write(); werr != nil {
		log.Error("the result could not be reported", "error", werr.Error())
		return 1
	}
	if !result.OK {
		return 1
	}
	log.Info("agent finished", "skipped", result.Skipped, "message", result.Message, "warnings", result.Warnings)
	return 0
}

// gatewayWait bounds how long an agent waits for its gateway to be ready,
// and gatewayPoll how often it asks.
var gatewayWait, gatewayPoll = 3 * time.Minute, 2 * time.Second

// transferLimit is the agent's share of its run's spec.bandwidth
// (KBO_BANDWIDTH): every gateway client of the agent sends and receives
// object data through it, so that they share the rate. nil: no limit.
var transferLimit *limit.Limiter

// openGateway returns the client for the gateway the agent's environment
// names, and the directory the agent works on, once the gateway is ready:
// a gateway restarts when its storage changes and when kbo is upgraded,
// and an agent started meanwhile would fail on its first request.
func openGateway(ctx context.Context, tokenEnv, prefixEnv string) (*gateway.Client, string, error) {
	url, err := requireEnv(controller.EnvGatewayURL)
	if err != nil {
		return nil, "", err
	}
	token, err := requireEnv(tokenEnv)
	if err != nil {
		return nil, "", err
	}
	prefix, err := requireEnv(prefixEnv)
	if err != nil {
		return nil, "", err
	}
	client, err := gateway.NewClient(url, token, []byte(os.Getenv(controller.EnvGatewayCA)), gateway.WithLimit(transferLimit))
	if err != nil {
		return nil, "", err
	}
	if err := client.WaitReady(ctx, gatewayWait, gatewayPoll); err != nil {
		client.Close()
		return nil, "", err
	}
	return client, prefix, nil
}

// artifactOptions reads the chunk size and the compression level the
// operator may have set.
func artifactOptions() (artifact.Options, error) {
	var opts artifact.Options
	level, err := artifact.LevelOf(os.Getenv(controller.EnvCompression))
	if err != nil {
		return opts, fmt.Errorf("%s: %w", controller.EnvCompression, err)
	}
	opts.Level = level
	if raw := os.Getenv(controller.EnvChunkSize); raw != "" {
		if opts.ChunkSize, err = strconv.ParseInt(raw, 10, 64); err != nil {
			return opts, fmt.Errorf("%s: %w", controller.EnvChunkSize, err)
		}
	}
	return opts, nil
}

// decodeSpec reads the part of a spec the operator passed as JSON.
func decodeSpec(into any) error {
	raw, err := requireEnv(controller.EnvSpec)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(raw), into); err != nil {
		return fmt.Errorf("%s: %w", controller.EnvSpec, err)
	}
	return nil
}

// kubeClients returns the clients of an agent that talks to the API server
// with its ServiceAccount.
func kubeClients() (discovery.DiscoveryInterface, dynamic.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, nil, err
	}
	// An agent lists or writes the whole cluster once; the defaults of a
	// long-running client would only slow it down.
	cfg.QPS, cfg.Burst = 50, 100
	cfg.UserAgent = "kbo/" + version.Version
	disco, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	return disco, dyn, nil
}

func agentEtcd(ctx context.Context, log *slog.Logger) (agent.Result, error) {
	gw, prefix, err := openGateway(ctx, controller.EnvGatewayToken, controller.EnvPrefix)
	if err != nil {
		return agent.Result{}, err
	}
	defer gw.Close()
	opts := etcd.Options{
		Distribution: os.Getenv(controller.EnvDistribution),
		Node:         os.Getenv(controller.EnvNodeName),
		Version:      version.Version,
		Log:          log,
	}
	if opts.Artifact, err = artifactOptions(); err != nil {
		return agent.Result{}, err
	}
	switch datastore := os.Getenv(controller.EnvDatastore); datastore {
	case "etcd":
		opts.Etcd = &etcd.Source{
			Endpoints: strings.Split(os.Getenv(controller.EnvEtcdEndpoints), ","),
			CACert:    os.Getenv(controller.EnvEtcdCACert),
			Cert:      os.Getenv(controller.EnvEtcdCert),
			Key:       os.Getenv(controller.EnvEtcdKey),
		}
	case "sqlite":
		opts.SQLite = &etcd.SQLiteSource{
			Path:    os.Getenv(controller.EnvSQLitePath),
			WorkDir: env(controller.EnvWorkDir, os.TempDir()),
		}
	default:
		return agent.Result{}, fmt.Errorf("%s=%q: want etcd or sqlite", controller.EnvDatastore, datastore)
	}
	return etcd.Backup(ctx, gw, prefix, opts)
}

func agentManifests(ctx context.Context, log *slog.Logger) (agent.Result, error) {
	gw, prefix, err := openGateway(ctx, controller.EnvGatewayToken, controller.EnvPrefix)
	if err != nil {
		return agent.Result{}, err
	}
	defer gw.Close()
	opts := manifests.Options{Version: version.Version, Log: log}
	if err := decodeSpec(&opts.Spec); err != nil {
		return agent.Result{}, err
	}
	if raw := os.Getenv(controller.EnvApplications); raw != "" {
		if err := json.Unmarshal([]byte(raw), &opts.Applications); err != nil {
			return agent.Result{}, fmt.Errorf("%s: %w", controller.EnvApplications, err)
		}
	}
	if opts.Artifact, err = artifactOptions(); err != nil {
		return agent.Result{}, err
	}
	disco, dyn, err := kubeClients()
	if err != nil {
		return agent.Result{}, err
	}
	return manifests.Export(ctx, disco, dyn, gw, prefix, opts)
}

func agentVolumeBackup(ctx context.Context, log *slog.Logger) (agent.Result, error) {
	gw, prefix, err := openGateway(ctx, controller.EnvGatewayToken, controller.EnvPrefix)
	if err != nil {
		return agent.Result{}, err
	}
	defer gw.Close()
	opts := volume.BackupOptions{
		Source: controller.VolumeMountPath,
		Details: layout.VolumeDetails{
			Namespace: os.Getenv(controller.EnvNamespace),
			Claim:     os.Getenv(controller.EnvClaim),
			Node:      os.Getenv(controller.EnvNodeName),
			RunAs:     os.Getenv(controller.EnvRunAs),
			Method:    os.Getenv(controller.EnvVolumeMethod),
		},
		Version: version.Version,
		Log:     log,
	}
	// The IDs this process reads the volume with: a restore that takes the
	// workload's identity and finds no pod using the claim runs with them.
	user, group := int64(os.Getuid()), int64(os.Getgid())
	opts.Details.User, opts.Details.Group = &user, &group
	if groups, err := os.Getgroups(); err == nil {
		for _, g := range groups {
			if int64(g) != group {
				opts.Details.Groups = append(opts.Details.Groups, int64(g))
			}
		}
	}
	if opts.Artifact, err = artifactOptions(); err != nil {
		return agent.Result{}, err
	}
	opts.ChangeDetection = os.Getenv(controller.EnvChangeDetection)
	if raw := os.Getenv(controller.EnvSnapshotTime); raw != "" {
		if opts.ContentsAt, err = time.Parse(time.RFC3339, raw); err != nil {
			return agent.Result{}, fmt.Errorf("%s: %w", controller.EnvSnapshotTime, err)
		}
	}
	if parent := os.Getenv(controller.EnvParentBackup); parent != "" {
		// The parent's directory, readable with a token of its own.
		pgw, parentPrefix, err := openGateway(ctx, controller.EnvParentToken, controller.EnvParentPrefix)
		if err != nil {
			return agent.Result{}, err
		}
		defer pgw.Close()
		opts.Parent = &volume.Parent{Backup: parent, Store: pgw, Prefix: parentPrefix}
	}
	result, err := volume.Backup(ctx, gw, prefix, opts)
	result.Node = opts.Details.Node
	return result, err
}

func agentVolumeRestore(ctx context.Context, log *slog.Logger) (agent.Result, error) {
	gw, prefix, err := openGateway(ctx, controller.EnvGatewayToken, controller.EnvPrefix)
	if err != nil {
		return agent.Result{}, err
	}
	defer gw.Close()
	overwrite, _ := strconv.ParseBool(os.Getenv(controller.EnvOverwrite))
	var paths []string
	if raw := os.Getenv(controller.EnvPaths); raw != "" {
		if err := json.Unmarshal([]byte(raw), &paths); err != nil {
			return agent.Result{}, fmt.Errorf("%s: %w", controller.EnvPaths, err)
		}
	}
	parents, closeParents, err := chainLayers()
	if err != nil {
		return agent.Result{}, err
	}
	defer closeParents()
	result, err := volume.Restore(ctx, gw, prefix, volume.RestoreOptions{
		Target: controller.VolumeMountPath, Overwrite: overwrite, Log: log,
		Parents: parents, Backup: os.Getenv(controller.EnvBackup),
		Paths: paths, TargetPath: os.Getenv(controller.EnvTargetPath),
	})
	result.Node = os.Getenv(controller.EnvNodeName)
	return result, err
}

// chainLayers opens the parents of an incremental copy that the operator
// passed in KBO_CHAIN, each with the read token for its directory.
func chainLayers() ([]incremental.Layer, func(), error) {
	var layers []incremental.Layer
	var clients []*gateway.Client
	closeAll := func() {
		for _, c := range clients {
			c.Close()
		}
	}
	raw := os.Getenv(controller.EnvChain)
	if raw == "" {
		return nil, closeAll, nil
	}
	var links []controller.ChainLink
	if err := json.Unmarshal([]byte(raw), &links); err != nil {
		return nil, closeAll, fmt.Errorf("%s: %w", controller.EnvChain, err)
	}
	url, err := requireEnv(controller.EnvGatewayURL)
	if err != nil {
		return nil, closeAll, err
	}
	for _, l := range links {
		c, err := gateway.NewClient(url, l.Token, []byte(os.Getenv(controller.EnvGatewayCA)), gateway.WithLimit(transferLimit))
		if err != nil {
			closeAll()
			return nil, func() {}, err
		}
		clients = append(clients, c)
		layers = append(layers, incremental.Layer{Backup: l.Backup, Store: c, Prefix: l.Prefix})
	}
	return layers, closeAll, nil
}

func agentManifestsRestore(ctx context.Context, log *slog.Logger) (agent.Result, error) {
	source, prefix, err := openGateway(ctx, controller.EnvGatewayToken, controller.EnvPrefix)
	if err != nil {
		return agent.Result{}, err
	}
	defer source.Close()
	report, _, err := openGateway(ctx, controller.EnvReportToken, controller.EnvReportPrefix)
	if err != nil {
		return agent.Result{}, err
	}
	defer report.Close()
	name, err := requireEnv(controller.EnvName)
	if err != nil {
		return agent.Result{}, err
	}
	var spec kbov1.RestoreSpec
	if err := decodeSpec(&spec); err != nil {
		return agent.Result{}, err
	}
	disco, dyn, err := kubeClients()
	if err != nil {
		return agent.Result{}, err
	}
	return restore.Run(ctx, disco, dyn, source, prefix, report, restore.Options{
		Restore:           name,
		Backup:            os.Getenv(controller.EnvBackup),
		Spec:              spec,
		Stage:             restore.Stage(os.Getenv(controller.EnvStage)),
		OperatorNamespace: os.Getenv(controller.EnvNamespace),
		Clean:             func(obj map[string]any) map[string]any { return clean.Object(obj, clean.Options{}) },
		Log:               log,
	})
}
