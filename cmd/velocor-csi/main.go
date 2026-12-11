package main

import (
	"context"
	"encoding/json"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/velocor/velocor/internal/csi"
	"github.com/velocor/velocor/internal/version"
)

// logger is the driver's: text on stderr, as Kubernetes collects it. slog's default too, for
// anything that logs without being given it.
var logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

// fatal logs an error that ends the driver and exits.
func fatal(msg string, args ...any) {
	logger.Error(msg, args...)
	os.Exit(1)
}

func main() {
	slog.SetDefault(logger)
	// `velocor-csi storageprofile <class>...`: run by the Helm chart's hook Job, not a driver.
	if len(os.Args) > 1 && os.Args[1] == "storageprofile" {
		runStorageProfile(os.Args[2:])
		return
	}
	var (
		driverName = flag.String("driver-name", csi.DefaultDriverName, "CSI driver name")
		endpoint   = flag.String("endpoint", "unix:///csi/csi.sock", "CSI gRPC endpoint")
		nodeID     = flag.String("node-id", envOr("NODE_NAME", hostnameOr("velocor-node")), "Kubernetes node ID")
		mode       = flag.String("mode", string(csi.ModeAll), "Driver mode: all | controller | node")
		apiURL     = flag.String("velocor-endpoint", os.Getenv("VELOCOR_ENDPOINT"), "Velocor API base URL (e.g. https://10.0.2.10:8443)")
		token      = flag.String("velocor-token", os.Getenv("VELOCOR_TOKEN"), "Velocor API token (velo_pat_...)")
		insecure   = flag.Bool("velocor-insecure", os.Getenv("VELOCOR_INSECURE") == "true", "Skip TLS verification for Velocor API (lab use only)")
		caCert     = flag.String("velocor-ca-cert", os.Getenv("VELOCOR_CA_CERT"), "PEM CA/server certificate used to verify the Velocor API")
		portals    = flag.String("default-portals", os.Getenv("VELOCOR_DEFAULT_PORTALS"),
			"Velocor portals (names or IDs, comma-separated, either protocol) for StorageClasses without a \"portals\" parameter")
		metadata = flag.Bool("snapshot-metadata", os.Getenv("VELOCOR_SNAPSHOT_METADATA") == "true",
			"Serve the SnapshotMetadata service (changed-block tracking) in the controller; needs the external-snapshot-metadata sidecar")
		identity = flag.String("node-identity", envOr("VELOCOR_NODE_IDENTITY", string(csi.IdentityHost)),
			"Names nodes connect under: host (the host's own hostnqn/hostid/IQN, reported through a ConfigMap) or derived (made up from the node name)")
		namespace = flag.String("namespace", os.Getenv("POD_NAMESPACE"), "The driver's namespace (node identity ConfigMaps)")
		kubelet   = flag.String("kubelet-dir", "/var/lib/kubelet", "The kubelet's root directory (node plugin: staged volumes, whose missing paths it connects); empty: no path repair")
	)
	flag.Parse()

	var client csi.VelocorClient
	if *apiURL != "" {
		if *insecure {
			logger.Warn("TLS verification of the Velocor API is disabled; the API token can be intercepted", "endpoint", *apiURL)
		}
		c, err := csi.NewHTTPClientWithCA(*apiURL, *token, *insecure, *caCert)
		if err != nil {
			fatal("init velocor client", "err", err)
		}
		client = c
	}

	// Optional: CHAP is off unless the chart's chap.enabled sets these.
	creds, err := csi.CredentialsFromEnv()
	if err != nil {
		fatal("init velocor-csi: CHAP credentials", "err", err)
	}
	if creds.User != "" {
		logger.Info("nodes authenticate with CHAP", "user", creds.User, "mutual", creds.MutualUser != "")
	}

	// Real host identities (node.identity=host): the node reports its names before it registers
	// with the kubelet; the controller registers them. Derived names need neither.
	m := csi.DriverMode(*mode)
	idMode := csi.IdentityMode(*identity)
	if idMode != csi.IdentityHost && idMode != csi.IdentityDerived {
		fatal("init velocor-csi: --node-identity wants host or derived", "node_identity", *identity)
	}
	var hostID csi.HostIdentity
	var nodeIDs csi.NodeIdentities
	if m == csi.ModeNode || m == csi.ModeAll {
		// Read in either mode: after a switch to derived, a node keeps the host's names until its
		// volumes detach, and must still be able to connect with them.
		var notes []string
		hostID, notes = csi.ReadHostIdentity("/")
		if idMode == csi.IdentityHost {
			for _, n := range notes {
				logger.Warn("node identity: that protocol uses the derived name", "note", n)
			}
			if m == csi.ModeNode {
				csi.PublishNodeIdentityRetrying(context.Background(), logger, *namespace, *nodeID, hostID)
			}
		}
	}
	if idMode == csi.IdentityHost {
		if m == csi.ModeController {
			ids, err := csi.NewKubeNodeIdentities(*namespace)
			if err != nil {
				fatal("init velocor-csi: node identities (or set --node-identity=derived)", "err", err)
			}
			ids.Logger = logger
			nodeIDs = ids
		}
	}
	logger.Info("nodes connect under their names", "names", idMode)

	drv, err := csi.NewDriver(csi.DriverConfig{
		DriverName: *driverName,
		Endpoint:   *endpoint,
		NodeID:     *nodeID,
		Mode:       m,
		Client:     client,

		DefaultPortals:   *portals,
		SnapshotMetadata: *metadata,
		Credentials:      creds,
		HostIdentity:     hostID,
		NodeIdentities:   nodeIDs,
		KubeletDir:       *kubelet,
		Logger:           logger,
	})
	if err != nil {
		fatal("init velocor-csi", "err", err)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		logger.Info("shutting down velocor-csi")
		drv.Stop()
	}()

	logger.Info("starting velocor-csi", "version", version.Version, "mode", *mode, "endpoint", *endpoint, "node", *nodeID)
	if err := drv.Run(); err != nil {
		fatal("velocor-csi failed", "err", err)
	}
}

func envOr(k, fallback string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return fallback
}

func hostnameOr(fallback string) string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return fallback
}

// runStorageProfile applies the CDI StorageProfile spec in $STORAGEPROFILE_SPEC (JSON) to the
// named StorageClasses' profiles.
func runStorageProfile(classes []string) {
	spec := os.Getenv("STORAGEPROFILE_SPEC")
	if len(classes) == 0 || spec == "" {
		fatal("usage: STORAGEPROFILE_SPEC='{...}' velocor-csi storageprofile <storageclass>...")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := csi.ApplyStorageProfiles(ctx, logger, classes, json.RawMessage(spec)); err != nil {
		fatal("storageprofile", "err", err)
	}
}
