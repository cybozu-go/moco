package cmd

import (
	"flag"
	"fmt"
	"net"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/cybozu-go/moco"
	"github.com/cybozu-go/moco/pkg/constants"
	"github.com/spf13/cobra"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

var (
	defaultAgentImage  string
	defaultBackupImage = "ghcr.io/cybozu-go/moco-backup:" + moco.Version
)

var config struct {
	metricsAddr                   string
	probeAddr                     string
	pprofAddr                     string
	leaderElectionID              string
	webhookAddr                   string
	certDir                       string
	grpcCertDir                   string
	agentImage                    string
	backupImage                   string
	fluentBitImage                string
	exporterImage                 string
	pvcSyncAnnotationKeys         []string
	pvcSyncLabelKeys              []string
	interval                      time.Duration
	maxConcurrentReconciles       int
	mySQLConfigMapHistoryLimit    int
	partitionUpdateInterval       time.Duration
	qps                           int
	disableDefaultSecurityContext bool
	watchNamespaces               []string
	zapOpts                       zap.Options
}

func init() {
	info, _ := debug.ReadBuildInfo()
	if info == nil {
		return
	}
	for _, mod := range info.Deps {
		if mod.Path != "github.com/cybozu-go/moco-agent" {
			continue
		}
		if len(mod.Version) > 2 && strings.HasPrefix(mod.Version, "v") {
			defaultAgentImage = "ghcr.io/cybozu-go/moco-agent:" + mod.Version[1:]
			return
		}
	}
	panic("no module info for github.com/cybozu-go/moco-agent")
}

var rootCmd = &cobra.Command{
	Use:     "moco-controller",
	Version: moco.Version,
	Short:   "MOCO controller",
	Long:    `MOCO controller`,

	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		h, p, err := net.SplitHostPort(config.webhookAddr)
		if err != nil {
			return fmt.Errorf("invalid webhook address: %s, %v", config.webhookAddr, err)
		}
		numPort, err := strconv.Atoi(p)
		if err != nil {
			return fmt.Errorf("invalid webhook address: %s, %v", config.webhookAddr, err)
		}
		ns := os.Getenv(constants.PodNamespaceEnvKey)
		if ns == "" {
			return fmt.Errorf("no environment variable %s", constants.PodNamespaceEnvKey)
		}
		return subMain(ns, h, numPort)
	},
}

// Execute adds all child commands to the root command and sets flags appropriately.
// This is called by main.main(). It only needs to happen once to the rootCmd.
func Execute() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}

func init() {
	fs := rootCmd.Flags()
	fs.StringVar(&config.metricsAddr, "metrics-addr", ":8080", "Listen address for metric endpoint")
	fs.StringVar(&config.probeAddr, "health-probe-addr", ":8081", "Listen address for health probes")
	fs.StringVar(&config.pprofAddr, "pprof-addr", "", "Listen address for pprof endpoints. pprof is disabled by default")
	fs.StringVar(&config.leaderElectionID, "leader-election-id", "moco", "ID for leader election by controller-runtime")
	fs.StringVar(&config.webhookAddr, "webhook-addr", ":9443", "Listen address for the webhook endpoint")
	fs.StringVar(&config.certDir, "cert-dir", "", "webhook certificate directory")
	fs.StringVar(&config.grpcCertDir, "grpc-cert-dir", "/grpc-cert", "gRPC certificate directory")
	fs.StringVar(&config.agentImage, "agent-image", defaultAgentImage, "The image of moco-agent sidecar container")
	fs.StringVar(&config.backupImage, "backup-image", defaultBackupImage, "The image of moco-backup container")
	fs.StringVar(&config.fluentBitImage, "fluent-bit-image", moco.FluentBitImage, "The image of fluent-bit sidecar container")
	fs.StringVar(&config.exporterImage, "mysqld-exporter-image", moco.ExporterImage, "The image of mysqld_exporter sidecar container")
	fs.StringSliceVar(&config.pvcSyncAnnotationKeys, "pvc-sync-annotation-keys", []string{}, "The keys of annotations from MySQLCluster's volumeClaimTemplates to be synced to the PVC")
	fs.StringSliceVar(&config.pvcSyncLabelKeys, "pvc-sync-label-keys", []string{}, "The keys of labels from MySQLCluster's volumeClaimTemplates to be synced to the PVC")
	fs.DurationVar(&config.interval, "check-interval", 1*time.Minute, "Interval of cluster maintenance")
	fs.IntVar(&config.maxConcurrentReconciles, "max-concurrent-reconciles", 8, "The maximum number of concurrent reconciles which can be run")
	fs.IntVar(&config.mySQLConfigMapHistoryLimit, "mysql-configmap-history-limit", 10, "The maximum number of MySQLConfigMap's history to be kept")
	fs.DurationVar(&config.partitionUpdateInterval, "partition-update-interval", 0*time.Millisecond, "The minimum update interval for partitions (e.g., 5s, 100ms)")
	fs.BoolVar(&config.disableDefaultSecurityContext, "disable-default-security-context", false, "Disable injecting default runAsUser/runAsGroup on managed containers and fsGroup on managed pods. Enable this on platforms such as OpenShift that assign project-scoped UID/GID/fsGroup ranges.")
	// The default QPS is 20.
	// https://github.com/kubernetes-sigs/controller-runtime/blob/a26de2d610c3cf4b2a02688534aaf5a65749c743/pkg/client/config/config.go#L84-L85
	fs.IntVar(&config.qps, "apiserver-qps-throttle", 20, "The maximum QPS to the API server.")
	fs.StringSliceVar(&config.watchNamespaces, "watch-namespaces", nil, "Namespaces of the MySQLClusters to manage. Empty means all namespaces. The namespace of moco-controller is always watched")

	goflags := flag.NewFlagSet("klog", flag.ExitOnError)
	klog.InitFlags(goflags)

	// The other klog flags configure the output of klog itself, which is unused
	// because the entries from klog are encoded by zap. See pkg/log.
	effective := map[string]bool{"v": true, "vmodule": true, "log_backtrace_at": true}
	var obsolete []string
	goflags.VisitAll(func(f *flag.Flag) {
		if !effective[f.Name] {
			obsolete = append(obsolete, f.Name)
			return
		}
		f.Usage += " (only for klog entries, e.g. from client-go)"
		if f.Name == "v" {
			f.Usage += ". --zap-log-level needs to be raised as well to see them"
		}
	})

	config.zapOpts.BindFlags(goflags)
	fs.AddGoFlagSet(goflags)

	for _, name := range obsolete {
		// MarkDeprecated hides the flag as well.
		if err := fs.MarkDeprecated(name, "this flag has no effect and may be removed in the future"); err != nil {
			panic(err)
		}
	}
}
