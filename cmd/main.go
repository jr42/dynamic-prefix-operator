/*
Copyright 2026 jr42.
Copyright 2026 PKizzle.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Command manager runs the dynamic-prefix operator: it acquires delegated IPv6
// prefixes and keeps load-balancer pools, Services and BGP advertisements in
// step with them.
package main

import (
	"crypto/tls"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	dynamicprefixiov1alpha1 "github.com/jr42/dynamic-prefix-operator/api/v1alpha1"
	"github.com/jr42/dynamic-prefix-operator/internal/controller"
	"github.com/jr42/dynamic-prefix-operator/internal/prefix"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

const leaderElectionID = "2949475c.dynamic-prefix.io"

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(dynamicprefixiov1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func defaultZapOptions() zap.Options {
	return zap.Options{
		Development: false,
	}
}

// validateLeaderElectionTimings rejects timings that let two replicas lead at once.
// A cut-off leader stops one retry period plus the renew deadline after its last
// renewal, which has to come before the lease expires. client-go checks the
// remaining rules when the manager starts, but not this one.
func validateLeaderElectionTimings(leaseDuration, renewDeadline, retryPeriod time.Duration) error {
	if retryPeriod+renewDeadline >= leaseDuration {
		return fmt.Errorf("retry period (%s) plus renew deadline (%s) must be shorter than the lease duration (%s)",
			retryPeriod, renewDeadline, leaseDuration)
	}
	return nil
}

func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var leaseDuration, renewDeadline, retryPeriod time.Duration
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var serviceCacheLabelSelector string
	var externalDNSTargetAnnotationKeys string
	var kubevipConfigMap string
	var prefixListNamespaces string
	var crowdsecLAPI controller.CrowdSecLAPIConfig
	var crowdsecDynamicPrefixes, crowdsecLAPIService string
	var crowdsecMaxMarkers int
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.DurationVar(&leaseDuration, "leader-elect-lease-duration", 15*time.Second,
		"How long standby replicas wait after the last observed renewal before they take over the lease. "+
			"Must be longer than the retry period plus the renew deadline.")
	flag.DurationVar(&renewDeadline, "leader-elect-renew-deadline", 10*time.Second,
		"How long the leader keeps trying to renew the lease before it gives up and exits.")
	flag.DurationVar(&retryPeriod, "leader-elect-retry-period", 2*time.Second,
		"How long to wait between lease renewals, and between attempts to acquire the lease. "+
			"The leader writes the Lease once per period.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.StringVar(&serviceCacheLabelSelector, "service-cache-label-selector", "",
		"Optional Kubernetes label selector limiting the Service informer cache, for example dynamic-prefix.io/name")
	flag.StringVar(&externalDNSTargetAnnotationKeys, "external-dns-target-annotation-keys",
		strings.Join(controller.DefaultExternalDNSTargetAnnotationKeys, ","),
		"Comma-separated annotation keys to publish the external-dns target under, in precedence order. "+
			"external-dns v0.22 changed its default prefix from external-dns.alpha.kubernetes.io/ to "+
			"external-dns.kubernetes.io/ with no fallback, so the correct key depends on the external-dns "+
			"being run; the default writes both, which every version tolerates. Setting a single key makes "+
			"the operator release the other from Services that still carry it.")
	flag.StringVar(&kubevipConfigMap, "kubevip-configmap", "",
		"Manage the kube-vip cloud provider's pool ConfigMap, given as namespace/name, for example kube-system/kubevip. "+
			"Empty disables the kube-vip backend, and the operator then needs no access to ConfigMaps at all.")
	flag.StringVar(&prefixListNamespaces, "prefix-list-namespaces", "",
		"Comma-separated namespaces whose annotated ConfigMaps get the prefixes as a list, one CIDR per line. "+
			"Empty disables the prefix list backend.")
	flag.StringVar(&crowdsecLAPI.URL, "crowdsec-lapi-url", "",
		"CrowdSec Local API base URL. Setting it enables the CrowdSec allow markers for --crowdsec-dynamic-prefixes.")
	flag.StringVar(&crowdsecDynamicPrefixes, "crowdsec-dynamic-prefixes", "",
		"Comma-separated DynamicPrefix names whose current and draining prefixes get a CrowdSec allow marker.")
	flag.StringVar(&crowdsecLAPI.CertFile, "crowdsec-cert-file", "",
		"TLS client certificate to log in to LAPI with. Re-read on every new connection.")
	flag.StringVar(&crowdsecLAPI.KeyFile, "crowdsec-key-file", "", "Private key of --crowdsec-cert-file.")
	flag.StringVar(&crowdsecLAPI.CAFile, "crowdsec-ca-file", "",
		"CA bundle that verifies LAPI's server certificate. Empty uses the system roots.")
	flag.StringVar(&crowdsecLAPI.MachineID, "crowdsec-machine-id", "",
		"Machine ID for password login, the alternative to a client certificate.")
	flag.StringVar(&crowdsecLAPI.PasswordFile, "crowdsec-password-file", "",
		"File holding the password of --crowdsec-machine-id.")
	flag.StringVar(&crowdsecLAPIService, "crowdsec-lapi-service", "",
		"LAPI Service as namespace/name. Optional: syncs wait for a ready endpoint and re-run when its endpoints change.")
	flag.IntVar(&crowdsecMaxMarkers, "crowdsec-max-markers", controller.DefaultCrowdSecMaxMarkers,
		"CrowdSec markers kept per DynamicPrefix; beyond it the oldest draining prefixes lose theirs.")
	opts := defaultZapOptions()
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	if enableLeaderElection {
		if err := validateLeaderElectionTimings(leaseDuration, renewDeadline, retryPeriod); err != nil {
			setupLog.Error(err, "invalid leader election timings")
			os.Exit(1)
		}
	}

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.22.4/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.22.4/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	kubevipRef, prefixListNS, err := parseConfigMapBackends(kubevipConfigMap, prefixListNamespaces)
	if err != nil {
		setupLog.Error(err, "invalid ConfigMap backend configuration",
			"kubevipConfigMap", kubevipConfigMap, "prefixListNamespaces", prefixListNamespaces)
		os.Exit(1)
	}

	crowdsecServiceRef, err := parseKubevipConfigMapRef(crowdsecLAPIService)
	if err != nil {
		setupLog.Error(err, "invalid CrowdSec LAPI Service reference", "value", crowdsecLAPIService)
		os.Exit(1)
	}

	cacheOptions, err := newCacheOptions(serviceCacheLabelSelector, kubevipRef, prefixListNS, crowdsecServiceRef)
	if err != nil {
		setupLog.Error(err, "invalid service cache label selector", "selector", serviceCacheLabelSelector)
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Cache:                  cacheOptions,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       leaderElectionID,
		LeaseDuration:          &leaseDuration,
		RenewDeadline:          &renewDeadline,
		RetryPeriod:            &retryPeriod,
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}
	// Emits to events.k8s.io/v1 via the recorder the manager already wires to
	// the API server; GetEventRecorderFor's core/v1 recorder is deprecated.
	eventRecorder := mgr.GetEventRecorder("dynamic-prefix-operator")

	if err := mgr.Add(controller.NewLeaderElectionStatusLogger(
		setupLog.WithName("leader-election"),
		enableLeaderElection,
		leaderElectionID,
		mgr.Elected(),
	)); err != nil {
		setupLog.Error(err, "unable to add leader election status logger")
		os.Exit(1)
	}

	// Create the receiver factory for prefix acquisition. Dropped Router
	// Advertisements are counted centrally, which is what makes a link with
	// something on it that should not be advertising visible.
	receiverFactory := prefix.NewReceiverFactory(
		prefix.WithRARejectionObserver(controller.RecordRARejection),
		prefix.WithRAHopLimitObserver(controller.RecordRAHopLimitCheck),
	)

	// Discover available Cilium API versions
	restConfig := ctrl.GetConfigOrDie()
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		setupLog.Error(err, "unable to create kubernetes clientset")
		os.Exit(1)
	}

	discoveryClient := clientset.Discovery()
	poolBackendGVKs, err := controller.DiscoverPoolBackendGVKs(discoveryClient)
	if err != nil {
		setupLog.Info("Pool backend APIs not available at startup, will poll in background", "reason", err.Error())
	}

	ciliumVersions, err := controller.DiscoverCiliumVersions(discoveryClient)
	if err != nil {
		setupLog.Info("Cilium BGP API not available at startup, will poll in background", "reason", err.Error())
	}

	// Set up DynamicPrefix controller with receiver factory
	dynamicPrefixReconciler := controller.NewDynamicPrefixReconciler(
		mgr.GetClient(),
		mgr.GetScheme(),
	)
	dynamicPrefixReconciler.ReceiverFactory = receiverFactory
	dynamicPrefixReconciler.Recorder = eventRecorder
	if err := dynamicPrefixReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "DynamicPrefix")
		os.Exit(1)
	}

	// Set up ServiceSync controller for HA mode Service management
	targetAnnotationKeys, err := parseAnnotationKeyList(externalDNSTargetAnnotationKeys)
	if err != nil {
		setupLog.Error(err, "invalid external-dns target annotation keys",
			"value", externalDNSTargetAnnotationKeys)
		os.Exit(1)
	}
	setupLog.Info("publishing external-dns targets", "annotationKeys", targetAnnotationKeys)
	if err := (&controller.ServiceSyncReconciler{
		Client:                          mgr.GetClient(),
		Scheme:                          mgr.GetScheme(),
		Recorder:                        eventRecorder,
		ExternalDNSTargetAnnotationKeys: targetAnnotationKeys,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ServiceSync")
		os.Exit(1)
	}

	// setupPoolSyncController registers PoolSync for all discovered pool backends.
	setupPoolSyncController := func(gvks []schema.GroupVersionKind) error {
		if err := (&controller.PoolSyncReconciler{
			Client:               mgr.GetClient(),
			Scheme:               mgr.GetScheme(),
			Recorder:             eventRecorder,
			BackendGVKs:          gvks,
			PrefixListNamespaces: prefixListNS,
			KubevipNamespace:     refNamespace(kubevipRef),
		}).SetupWithManager(mgr); err != nil {
			return fmt.Errorf("unable to create PoolSync controller: %w", err)
		}
		return nil
	}

	// setupBGPSyncController registers the Cilium-specific BGPSync controller.
	setupBGPSyncController := func(versions *controller.CiliumVersions) error {
		if err := (&controller.BGPSyncReconciler{
			Client:         mgr.GetClient(),
			Scheme:         mgr.GetScheme(),
			CiliumVersions: versions,
		}).SetupWithManager(mgr); err != nil {
			return fmt.Errorf("unable to create BGPSync controller: %w", err)
		}

		return nil
	}

	// The kube-vip ConfigMap is not discovered -- ConfigMaps always exist, so
	// there is nothing to detect -- and naming it is what enables the backend.
	// It also means the pool controller can start with no CRD backend present.
	if kubevipRef != nil {
		poolBackendGVKs = append(poolBackendGVKs, controller.KubevipConfigMapGVK)
	}

	// Set up pool backends immediately or defer to background poller. The
	// prefix list backend, like kube-vip's, needs no discovery.
	if hasPoolBackends(poolBackendGVKs, prefixListNS) {
		if err := setupPoolSyncController(poolBackendGVKs); err != nil {
			setupLog.Error(err, "unable to set up PoolSync controller")
			os.Exit(1)
		}
	} else {
		if err := mgr.Add(&controller.PoolBackendControllerStarter{
			Discovery:        discoveryClient,
			SetupControllers: setupPoolSyncController,
		}); err != nil {
			setupLog.Error(err, "unable to add pool backend controller starter")
			os.Exit(1)
		}
	}

	// Set up Cilium BGP controller immediately or defer to background poller.
	if ciliumVersions != nil {
		if err := setupBGPSyncController(ciliumVersions); err != nil {
			setupLog.Error(err, "unable to set up BGPSync controller")
			os.Exit(1)
		}
	} else {
		if err := mgr.Add(&controller.CiliumControllerStarter{
			Discovery:        discoveryClient,
			SetupControllers: setupBGPSyncController,
		}); err != nil {
			setupLog.Error(err, "unable to add Cilium BGP controller starter")
			os.Exit(1)
		}
	}
	if err := setupCrowdSecMarkers(mgr, eventRecorder, crowdsecLAPI, crowdsecDynamicPrefixes,
		crowdsecServiceRef, crowdsecMaxMarkers); err != nil {
		setupLog.Error(err, "unable to set up CrowdSec markers")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	if enableLeaderElection {
		setupLog.Info("starting manager; only the elected replica will run controllers", "leaderElectionID", leaderElectionID)
	} else {
		setupLog.Info("starting manager without leader election; this replica will run controllers immediately")
	}
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// parseAnnotationKeyList turns the comma-separated flag value into keys, rejecting
// an empty list rather than silently falling back to a default: an operator started
// with an explicit but unusable value should fail loudly at startup, not publish DNS
// targets somewhere the administrator did not ask for.
//
// Each key is validated here, for the same reason. An unusable key is otherwise only
// rejected later, by the API server, once a prefix rotation makes the operator write it
// -- and a write that fails leaves the previous target in place, so the symptom is a
// stale address on a name that used to resolve, hours after the misconfiguration. The
// most likely source of one is a deployment that passes the flag value with its quotes
// still attached, which yields keys like `"external-dns.alpha.kubernetes.io/target`.
func parseAnnotationKeyList(raw string) ([]string, error) {
	var keys []string
	for _, part := range strings.Split(raw, ",") {
		if key := strings.TrimSpace(part); key != "" {
			if errs := validation.IsQualifiedName(key); len(errs) > 0 {
				return nil, fmt.Errorf("%q is not a usable annotation key: %s", key, strings.Join(errs, "; "))
			}
			if !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("no annotation keys given")
	}
	return keys, nil
}

// parseKubevipConfigMapRef parses the --kubevip-configmap value. Empty disables
// the kube-vip backend and yields nil.
func parseKubevipConfigMapRef(raw string) (*types.NamespacedName, error) {
	if raw == "" {
		return nil, nil
	}
	namespace, name, found := strings.Cut(raw, "/")
	if !found || namespace == "" || name == "" {
		return nil, fmt.Errorf("expected namespace/name")
	}
	return &types.NamespacedName{Namespace: namespace, Name: name}, nil
}

// refNamespace returns the reference's namespace, or "" when there is none.
func refNamespace(ref *types.NamespacedName) string {
	if ref == nil {
		return ""
	}
	return ref.Namespace
}

// parseConfigMapBackends parses the --kubevip-configmap and
// --prefix-list-namespaces values.
func parseConfigMapBackends(kubevipConfigMap, prefixListNamespaces string) (*types.NamespacedName, []string, error) {
	kubevipRef, err := parseKubevipConfigMapRef(kubevipConfigMap)
	if err != nil {
		return nil, nil, fmt.Errorf("--kubevip-configmap: %w", err)
	}
	namespaces, err := parsePrefixListNamespaces(prefixListNamespaces, kubevipRef)
	if err != nil {
		return nil, nil, fmt.Errorf("--prefix-list-namespaces: %w", err)
	}
	return kubevipRef, namespaces, nil
}

// hasPoolBackends reports whether the pool controller can start without
// waiting for discovery.
func hasPoolBackends(gvks []schema.GroupVersionKind, prefixListNamespaces []string) bool {
	return len(gvks) > 0 || len(prefixListNamespaces) > 0
}

// parsePrefixListNamespaces parses the --prefix-list-namespaces value. The
// kube-vip ConfigMap may not sit in one of them: both backends manage
// ConfigMaps, and each claims its own by namespace.
func parsePrefixListNamespaces(raw string, kubevipRef *types.NamespacedName) ([]string, error) {
	var namespaces []string
	for _, part := range strings.Split(raw, ",") {
		namespace := strings.TrimSpace(part)
		if namespace == "" || slices.Contains(namespaces, namespace) {
			continue
		}
		if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
			return nil, fmt.Errorf("%q is not a namespace name: %s", namespace, strings.Join(errs, "; "))
		}
		if kubevipRef != nil && kubevipRef.Namespace == namespace {
			return nil, fmt.Errorf("namespace %s also holds the kube-vip ConfigMap; "+
				"keep the prefix list ConfigMaps in another namespace", namespace)
		}
		namespaces = append(namespaces, namespace)
	}
	return namespaces, nil
}

// setupCrowdSecMarkers registers the CrowdSec marker controller when a LAPI
// URL is configured.
func setupCrowdSecMarkers(
	mgr ctrl.Manager, recorder events.EventRecorder, cfg controller.CrowdSecLAPIConfig,
	dynamicPrefixes string, lapiService *types.NamespacedName, maxMarkers int,
) error {
	if cfg.URL == "" {
		return nil
	}
	var names []string
	for _, n := range strings.Split(dynamicPrefixes, ",") {
		if n = strings.TrimSpace(n); n != "" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return fmt.Errorf("--crowdsec-dynamic-prefixes names no DynamicPrefix")
	}
	if maxMarkers < 1 {
		return fmt.Errorf("--crowdsec-max-markers must be at least 1")
	}
	lapi, err := controller.NewCrowdSecLAPI(cfg)
	if err != nil {
		return err
	}
	if strings.HasPrefix(cfg.URL, "http://") {
		setupLog.Info("WARNING: the CrowdSec LAPI URL is plain http; the machine password and token " +
			"cross the network unencrypted. Use https with a client certificate.")
	}
	setupLog.Info("keeping CrowdSec allow markers", "dynamicPrefixes", names, "maxMarkers", maxMarkers,
		"clientCertificate", cfg.CertFile != "")
	return (&controller.CrowdSecMarkerReconciler{
		Client:          mgr.GetClient(),
		Recorder:        recorder,
		LAPI:            lapi,
		DynamicPrefixes: names,
		MaxMarkers:      maxMarkers,
		LAPIService:     lapiService,
	}).SetupWithManager(mgr)
}

// newCacheOptions scopes the Service informer to the label selector, when one
// is given, the ConfigMap informer to the kube-vip pool ConfigMap and the
// prefix list namespaces, when those backends are enabled, and the EndpointSlice informer to the CrowdSec
// LAPI Service, when one is named.
func newCacheOptions(
	serviceSelector string, kubevipRef *types.NamespacedName, prefixListNamespaces []string,
	crowdsecServiceRef *types.NamespacedName,
) (cache.Options, error) {
	cacheOptions := cache.Options{}
	if serviceSelector != "" {
		selector, err := labels.Parse(serviceSelector)
		if err != nil {
			return cache.Options{}, err
		}

		cacheOptions.ByObject = map[client.Object]cache.ByObject{
			&corev1.Service{}: {Label: selector},
		}
		setupLog.Info("restricting Service informer cache", "selector", serviceSelector)
	}

	configMapNamespaces := map[string]cache.Config{}
	if kubevipRef != nil {
		// Scope the informer to the one ConfigMap named. Every cluster has
		// ConfigMaps, many of them large, and caching all of them to watch one
		// pool would cost more memory than the rest of the operator.
		configMapNamespaces[kubevipRef.Namespace] = cache.Config{
			FieldSelector: fields.OneTermEqualSelector("metadata.name", kubevipRef.Name),
		}
		setupLog.Info("managing the kube-vip pool ConfigMap",
			"namespace", kubevipRef.Namespace, "name", kubevipRef.Name)
	}
	if len(prefixListNamespaces) > 0 {
		// Whole namespaces: the ConfigMaps are chosen by annotation, which no
		// selector can express. The Role is limited to the same namespaces.
		for _, namespace := range prefixListNamespaces {
			configMapNamespaces[namespace] = cache.Config{}
		}
		setupLog.Info("managing prefix list ConfigMaps", "namespaces", prefixListNamespaces)
	}
	if len(configMapNamespaces) > 0 {
		if cacheOptions.ByObject == nil {
			cacheOptions.ByObject = map[client.Object]cache.ByObject{}
		}
		cacheOptions.ByObject[&corev1.ConfigMap{}] = cache.ByObject{Namespaces: configMapNamespaces}
	}

	if crowdsecServiceRef != nil {
		// Only the LAPI Service's slices: that is all a namespaced Role grants.
		if cacheOptions.ByObject == nil {
			cacheOptions.ByObject = map[client.Object]cache.ByObject{}
		}
		cacheOptions.ByObject[&discoveryv1.EndpointSlice{}] = cache.ByObject{
			Namespaces: map[string]cache.Config{
				crowdsecServiceRef.Namespace: {
					LabelSelector: labels.SelectorFromSet(labels.Set{
						discoveryv1.LabelServiceName: crowdsecServiceRef.Name,
					}),
				},
			},
		}
	}
	return cacheOptions, nil
}
