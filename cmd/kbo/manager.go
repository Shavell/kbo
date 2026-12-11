package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/discovery"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/controller"
	"github.com/Shavell/kbo/internal/version"
)

// runManager runs the controllers until the process is told to stop.
func runManager(args []string, stderr io.Writer) error {
	cfg := &controller.Config{
		Version:          version.Version,
		AgentResources:   controller.DefaultAgentResources(),
		GatewayResources: controller.DefaultGatewayResources(),
	}
	var (
		metricsAddr      string
		probeAddr        string
		leaderElect      bool
		pullPolicy       string
		pullSecrets      string
		agentResources   string
		gatewayResources string
	)
	fs := flag.NewFlagSet("kbo manager", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.Namespace, "namespace", os.Getenv("POD_NAMESPACE"), "namespace the operator runs in (default: $POD_NAMESPACE)")
	fs.StringVar(&cfg.Image, "image", os.Getenv("KBO_IMAGE"), "image of the gateway and agent pods (default: $KBO_IMAGE)")
	fs.StringVar(&pullPolicy, "image-pull-policy", string(corev1.PullIfNotPresent), "image pull policy of the gateway and agent pods")
	fs.StringVar(&pullSecrets, "image-pull-secrets", "", "comma-separated names of image pull secrets of the gateway and agent pods")
	fs.StringVar(&cfg.ManifestsServiceAccount, "manifests-service-account", "kbo-agent-manifests", "ServiceAccount of the manifest agent; it may read every resource")
	fs.StringVar(&cfg.RestoreServiceAccount, "restore-service-account", "kbo-agent-restore", "ServiceAccount of the manifest restore agent; it may write every resource")
	fs.StringVar(&agentResources, "agent-resources", "", "resources of agent containers, as JSON")
	fs.StringVar(&cfg.AgentPriorityClassName, "agent-priority-class-name", "", "PriorityClass of agent pods that a Backup or Restore does not name (default: none)")
	fs.StringVar(&gatewayResources, "gateway-resources", "", "resources of gateway containers, as JSON")
	fs.Int64Var(&cfg.ChunkSize, "chunk-size", 0, "size in bytes of the chunks backups are stored in (default: 1 GiB)")
	fs.StringVar(&metricsAddr, "metrics-bind-address", ":8080", `address of the metrics endpoint ("0" turns it off)`)
	fs.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "address of the /healthz and /readyz endpoints")
	fs.BoolVar(&leaderElect, "leader-elect", true, "elect a leader, so that only one replica acts")
	// controller-runtime registers --kubeconfig on the global flag set only.
	ctrl.RegisterFlags(fs)
	zapOpts := zap.Options{DestWriter: stderr}
	zapOpts.BindFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case cfg.Namespace == "":
		return errors.New("--namespace (or POD_NAMESPACE) is required")
	case cfg.Image == "":
		return errors.New("--image (or KBO_IMAGE) is required")
	}
	cfg.ImagePullPolicy = corev1.PullPolicy(pullPolicy)
	for name := range strings.SplitSeq(pullSecrets, ",") {
		if name = strings.TrimSpace(name); name != "" {
			cfg.ImagePullSecrets = append(cfg.ImagePullSecrets, name)
		}
	}
	if err := decodeResources(agentResources, &cfg.AgentResources); err != nil {
		return fmt.Errorf("--agent-resources: %w", err)
	}
	if err := decodeResources(gatewayResources, &cfg.GatewayResources); err != nil {
		return fmt.Errorf("--gateway-resources: %w", err)
	}

	logger := zap.New(zap.UseFlagOptions(&zapOpts))
	ctrl.SetLogger(logger)
	klog.SetLogger(logger) // client-go logs through klog
	setupLog := ctrl.Log.WithName("setup")

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(kbov1.AddToScheme(scheme))

	restConfig, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	restConfig.UserAgent = "kbo/" + version.Version
	disco, err := discovery.NewDiscoveryClientForConfig(restConfig)
	if err != nil {
		return err
	}
	serverVersion, err := disco.ServerVersion()
	if err != nil {
		return fmt.Errorf("ask the API server for its version: %w", err)
	}

	ownNamespace := map[string]cache.Config{cfg.Namespace: {}}
	managed := labels.SelectorFromSet(labels.Set{kbov1.LabelManagedBy: kbov1.ManagedByValue})
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,

		LeaderElection:          leaderElect,
		LeaderElectionID:        "kbo-manager",
		LeaderElectionNamespace: cfg.Namespace,
		// Safe: the process exits as soon as the manager stops.
		LeaderElectionReleaseOnCancel: true,
		GracefulShutdownTimeout:       ptr.To(30 * time.Second),

		Cache: cache.Options{
			// Reading a kind the operator does not watch fails instead of
			// quietly starting a cluster-wide watch of it.
			ReaderFailOnMissingInformer: true,
			DefaultTransform:            cache.TransformStripManagedFields(),
			ByObject: map[client.Object]cache.ByObject{
				// Jobs everywhere, but only kbo's own.
				&batchv1.Job{}: {Label: managed},
				// What a gateway consists of lives in the operator namespace.
				&appsv1.Deployment{}:            {Namespaces: ownNamespace},
				&corev1.Service{}:               {Namespaces: ownNamespace},
				&corev1.Secret{}:                {Namespaces: ownNamespace},
				&corev1.PersistentVolumeClaim{}: {Namespaces: ownNamespace},
			},
		},
		Client: client.Options{FieldOwner: kbov1.ManagedByValue},
	})
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}

	if err := (&controller.StorageReconciler{
		Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Scheme: mgr.GetScheme(),
		Recorder: mgr.GetEventRecorder("kbo"), Config: cfg,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the BackupStorage controller: %w", err)
	}
	executor, err := controller.NewRemoteExecutor(restConfig)
	if err != nil {
		return fmt.Errorf("set up the hook executor: %w", err)
	}
	if err := (&controller.BackupReconciler{
		Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Scheme: mgr.GetScheme(),
		Recorder: mgr.GetEventRecorder("kbo"), Config: cfg, KubernetesVersion: serverVersion.GitVersion,
		Exec: executor,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the Backup controller: %w", err)
	}
	if err := (&controller.ScheduleReconciler{
		Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
		Recorder: mgr.GetEventRecorder("kbo"), Config: cfg,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the BackupSchedule controller: %w", err)
	}
	if err := (&controller.RestoreReconciler{
		Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Scheme: mgr.GetScheme(),
		Recorder: mgr.GetEventRecorder("kbo"), Config: cfg,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the Restore controller: %w", err)
	}
	metrics.Registry.MustRegister(&controller.MetricsCollector{Reader: mgr.GetClient()})
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}

	setupLog.Info("starting manager", "version", version.Version, "commit", version.Commit,
		"namespace", cfg.Namespace, "image", cfg.Image, "kubernetes", serverVersion.GitVersion)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		return fmt.Errorf("run manager: %w", err)
	}
	return nil
}

// decodeResources overwrites into with the resources given as JSON, when
// there are any.
func decodeResources(raw string, into *corev1.ResourceRequirements) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var resources corev1.ResourceRequirements
	if err := json.Unmarshal([]byte(raw), &resources); err != nil {
		return err
	}
	*into = resources
	return nil
}
