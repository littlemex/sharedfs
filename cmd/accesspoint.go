package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3files"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/littlemex/sharedfs/internal/accesspoint"
)

const accessPointCommand = "access-point-controller"

// accessPointController runs the access-point controller, a deployment of its own: it alone has
// AWS credentials (from its service account, or the environment), and no right to change a
// PersistentVolume.
func accessPointController(args []string) int {
	fs := flag.NewFlagSet(accessPointCommand, flag.ExitOnError)
	var fileSystems, probes string
	var leader bool
	fs.StringVar(&fileSystems, "file-systems", "", "Comma-separated IDs of the file systems it may act on. Required.")
	fs.StringVar(&probes, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	fs.BoolVar(&leader, "leader-elect", true, "Enable leader election.")
	opts := zap.Options{}
	opts.BindFlags(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	var allowed []string
	for id := range strings.SplitSeq(fileSystems, ",") {
		if id = strings.TrimSpace(id); id != "" {
			allowed = append(allowed, id)
		}
	}
	if err := runAccessPointController(ctrl.SetupSignalHandler(), allowed, probes, leader); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func runAccessPointController(ctx context.Context, fileSystems []string, probes string, leader bool) error {
	if len(fileSystems) == 0 {
		return fmt.Errorf("--file-systems is required: the controller acts on no other")
	}
	aws, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: probes,
		LeaderElection:         leader,
		LeaderElectionID:       "access-points.sharedfs.io",
	})
	if err != nil {
		return err
	}
	r := &accesspoint.Reconciler{Client: mgr.GetClient(), Live: mgr.GetAPIReader(), FileSystems: fileSystems,
		Drain: 10 * time.Second,
		AWS:   accesspoint.S3Files{Client: s3files.NewFromConfig(aws)}}
	if err := r.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	return mgr.Start(ctx)
}
