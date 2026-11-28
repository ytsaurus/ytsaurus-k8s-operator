package controllers_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/version"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"go.ytsaurus.tech/yt/go/mapreduce"
	ytspec "go.ytsaurus.tech/yt/go/mapreduce/spec"
	"go.ytsaurus.tech/yt/go/schema"
	"go.ytsaurus.tech/yt/go/ypath"
	"go.ytsaurus.tech/yt/go/yson"
	"go.ytsaurus.tech/yt/go/yt"
	"go.ytsaurus.tech/yt/go/yt/ythttp"
	"go.ytsaurus.tech/yt/go/yt/ytrpc"
	"go.ytsaurus.tech/yt/go/yterrors"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/components"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/testutil"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ypatch"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
)

const (
	pollInterval     = time.Millisecond * 250
	reactionTimeout  = time.Second * 150
	bootstrapTimeout = time.Minute * 20
	upgradeTimeout   = time.Minute * 20

	consistencyTimeout = time.Second * 10

	chytBootstrapTimeout = time.Minute * 5

	operationCPULimit    = 1
	operationMemoryLimit = 256 << 20

	operationPollInterval = time.Millisecond * 250
	operationTimeout      = time.Second * 120
	lightRequestTimeout   = time.Minute * 2
	httpRequestTimeout    = time.Minute * 5

	queryRequestTimeout = time.Minute * 10
	queryPollInterval   = time.Second * 10
)

func getYtClient(httpClient *http.Client, proxyAddress string) yt.Client {
	ytClient, err := ythttp.NewClient(&yt.Config{
		Proxy:                 proxyAddress,
		Token:                 testutil.AdminToken,
		LightRequestTimeout:   ptr.To(lightRequestTimeout),
		CompressionCodec:      yt.ClientCodecNone,
		DisableProxyDiscovery: true,
		Logger:                ytLogger,
		HTTPClient:            httpClient,
	})
	Expect(err).Should(Succeed())
	return ytClient
}

func getYtRPCClient(httpClient *http.Client, proxyAddress, rpcProxyAddress string) yt.Client {
	ytClient, err := ytrpc.NewClient(&yt.Config{
		Proxy:                 proxyAddress,
		RPCProxy:              rpcProxyAddress,
		Token:                 testutil.AdminToken,
		DisableProxyDiscovery: true,
		Logger:                ytLogger,
		HTTPClient:            httpClient,
	})
	Expect(err).Should(Succeed())
	return ytClient
}

func getHTTPProxyAddress(ctx context.Context, g *ytconfig.Generator, namespace, portName string) (string, error) {
	proxy := os.Getenv("E2E_YT_HTTP_PROXY")
	if proxy != "" {
		return proxy, nil
	}
	// This one is used in real code in YtsaurusClient.
	proxy = os.Getenv("YTOP_PROXY")
	if proxy != "" {
		return proxy, nil
	}

	if os.Getenv("E2E_YT_PROXY") != "" {
		panic("E2E_YT_PROXY is deprecated, use E2E_YT_HTTP_PROXY")
	}

	serviceName := g.GetHTTPProxiesServiceName(consts.DefaultHTTPProxyRole)

	return getServiceAddress(ctx, namespace, serviceName, portName)
}

func getRPCProxyAddress(ctx context.Context, g *ytconfig.Generator, namespace string) (string, error) {
	proxy := os.Getenv("E2E_YT_RPC_PROXY")
	if proxy != "" {
		return proxy, nil
	}

	serviceName := g.GetRPCProxiesServiceName(consts.DefaultName)

	portName := consts.YTRPCPortName
	if g.GetClusterFeatures().RPCProxyHavePublicAddress {
		portName = consts.YTPublicRPCPortName
	}

	return getServiceAddress(ctx, namespace, serviceName, portName)
}

func getMasterPod(name, namespace string) corev1.Pod {
	msPod := corev1.Pod{}
	err := k8sClient.Get(specCtx, client.ObjectKey{Name: name, Namespace: namespace}, &msPod)
	Expect(err).Should(Succeed())
	return msPod
}

func runImpossibleUpdateAndRollback(ytsaurus *ytv1.Ytsaurus, ytClient yt.Client) {
	By("Run cluster impossible update")
	Expect(ytsaurus.Spec.CoreImage).To(Equal(testutil.CurrImages.Core))
	ytsaurus.Spec.CoreImage = testutil.NextImages.Core
	UpdateObject(specCtx, ytsaurus)

	EventuallyYtsaurus(specCtx, ytsaurus, reactionTimeout).Should(HaveClusterStateUpdateBlocked())

	By("Set previous core image")
	ytsaurus.Spec.CoreImage = testutil.CurrImages.Core
	UpdateObject(specCtx, ytsaurus)

	By("Wait for cluster back to preparing state")
	EventuallyYtsaurus(specCtx, ytsaurus, upgradeTimeout).Should(HaveClusterStatePreparing())

	By("Check that cluster alive after update")
	res := make([]string, 0)
	Expect(ytClient.ListNode(specCtx, ypath.Path("/"), &res, nil)).Should(Succeed())
}

func checkMasterCellChunkServer(ctx context.Context, ytClient yt.Client, cellTag uint16) {
	filePath := ypath.Path(fmt.Sprintf("//tmp/file-at-cell-%d", cellTag))
	fileID, err := ytClient.CreateNode(ctx, filePath, yt.NodeFile, &yt.CreateNodeOptions{
		Attributes: map[string]any{
			"external":          true,
			"external_cell_tag": cellTag,
		},
	})
	Expect(err).To(Succeed())
	log.Info("File", "filePath", filePath, "cellTag", cellTag, "fileID", fileID)

	// FIXME: Cluster shouldn't be Running if it have not enough data nodes to operate.
	Eventually(func() error {
		wc, err := ytClient.WriteFile(ctx, filePath, nil)
		if err == nil {
			Expect(wc.Write([]byte("test"))).To(Equal(4))
			err = wc.Close()
		}
		return err
	}, upgradeTimeout, pollInterval).To(Succeed())

	var chunkIds []string
	Expect(ytClient.GetNode(ctx, filePath.Attr("chunk_ids"), &chunkIds, nil)).To(Succeed())
	Expect(chunkIds).To(HaveLen(1))
	log.Info("File", "filePath", filePath, "chunkId", chunkIds[0])
	Expect(chunkIds[0]).To(MatchRegexp(fmt.Sprintf("^[^-]+-[^-]+-%x[^-]{4}-[^-]+$", cellTag)))

	Expect(ytClient.RemoveNode(ctx, filePath, nil)).To(Succeed())
}

type testRow struct {
	A string `yson:"a"`
}

var _ = Describe("Basic e2e test for Ytsaurus controller", Label("e2e"), func() {
	// NOTE: All context variables must be initialized BeforeEach, to prevent crosstalk.
	var namespace string
	var stopEventsLogger func()
	var imagePullSecrets []corev1.LocalObjectReference
	var objects []client.Object
	var namespaceWatcher *NamespaceWatcher
	var ytBuilder *testutil.YtsaurusBuilder
	var ytsaurus *ytv1.Ytsaurus
	var generator *ytconfig.Generator
	var certBuilder *testutil.CertBuilder
	var caBundleCertificates []byte
	var httpClient *http.Client
	var ytProxyAddress string
	var ytClient yt.Client
	var ytProxyAddressHTTPS string
	var ytClientHTTPS yt.Client
	var ytRPCProxyAddress string
	var ytRPCClient yt.Client
	var ytRPCTLSClient yt.Client
	var remoteComponentNames map[consts.ComponentType][]string

	// NOTE: execution order for each test spec:
	// - BeforeEach               (init, configuration)
	// - JustBeforeEach           (creation, validation)
	// - It                       (test itself)
	// - JustAfterEach            (diagnosis, validation)
	// - AfterEach, DeferCleanup  (cleanup)
	//
	// See:
	// https://onsi.github.io/ginkgo/#separating-creation-and-configuration-justbeforeeach
	// https://onsi.github.io/ginkgo/#spec-cleanup-aftereach-and-defercleanup
	// https://onsi.github.io/ginkgo/#separating-diagnostics-collection-and-teardown-justaftereach
	// NOTE: cross-node operations must use specCtx, in-node operations should use node ctx.

	withHTTPSProxy := func(httpsOnly bool) {
		By("Adding HTTPS proxy TLS certificates")
		httpProxyCert := certBuilder.BuildCertificate(ytsaurus.Name+"-http-proxy", []string{
			generator.GetHTTPProxiesAddress(consts.DefaultHTTPProxyRole),
			generator.GetHTTPProxiesServiceAddress(consts.DefaultHTTPProxyRole),
			generator.GetComponentLabeller(consts.HttpProxyType, consts.DefaultHTTPProxyRole).GetInstanceAddressWildcard(),
		})
		objects = append(objects, httpProxyCert)

		if httpsOnly {
			By("Adding HTTPS-only proxies")
		} else {
			By("Adding HTTP/HTTPS proxies")
		}
		ytBuilder.WithHTTPSProxies(httpProxyCert.Name, httpsOnly)
	}

	withRPCTLSProxy := func() {
		hostNames := []string{generator.GetComponentLabeller(consts.RpcProxyType, "").GetInstanceAddressWildcard()}
		if !ytsaurus.Spec.ClusterFeatures.RPCProxyHavePublicAddress {
			By("Adding interconnect FQDN into RPC proxy TLS certificates")
			hostNames = append(hostNames, ytsaurus.Name)
		}

		By("Adding RPC proxy TLS certificates")
		rpcProxyCert := certBuilder.BuildCertificate(ytsaurus.Name+"-rpc-proxy", hostNames)
		objects = append(objects, rpcProxyCert)

		ytBuilder.WithRPCProxyTLS = true
		ytsaurus.Spec.RPCProxies[0].Transport = ytv1.RPCTransportSpec{
			TLSSecret: &corev1.LocalObjectReference{
				Name: rpcProxyCert.Name,
			},
		}
	}

	BeforeEach(func(ctx context.Context) {

		By("Printing ytsaurus versions and images", func() {
			log.Info("Versions",
				"PAST", testutil.YtsaurusPastVersion,
				"PREV", testutil.YtsaurusPrevVersion,
				"CURR", testutil.YtsaurusCurrVersion,
				"NEXT", testutil.YtsaurusNextVersion,
				"LATE", testutil.YtsaurusLateVersion,
			)
			for name, images := range testutil.Images {
				log.Info("Images", "name", name, "version", images.YtsaurusVersion, "image", images.Core)
			}
		})

		By("Logging nodes state", func() {
			logNodesState(ctx)
		})

		By("Creating namespace")
		currentSpec := CurrentSpecReport()
		namespaceObject := corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-e2e-",
				Labels: map[string]string{
					"app.kubernetes.io/component": "test",
					"app.kubernetes.io/part-of":   "ytsaurus-dev",
				},
				Annotations: map[string]string{
					"ytsaurus.tech/test-labels": strings.Join(currentSpec.Labels(), " "),
					"kubernetes.io/description": currentSpec.LeafNodeText,
				},
			},
		}
		Expect(k8sClient.Create(ctx, &namespaceObject)).Should(Succeed())

		namespace = namespaceObject.Name // Fetch unique namespace name
		log.Info("Namespace created", "namespace", namespace)
		DeferCleanup(AttachProgressReporter(func() string {
			return fmt.Sprintf("namespace: %s", namespace)
		}))

		By("Logging all events in namespace")
		stopEventsLogger = LogObjectEvents(specCtx, namespace)

		By("Logging some other objects in namespace")
		namespaceWatcher = NewNamespaceWatcher(specCtx, namespace)
		namespaceWatcher.Start()
		DeferCleanup(namespaceWatcher.Stop)

		ytBuilder = &testutil.YtsaurusBuilder{
			Images:    testutil.CurrImages,
			Namespace: namespace,
		}
		if debug, err := strconv.ParseBool(os.Getenv("E2E_DEBUG_LOGS")); err == nil && debug {
			By("Enabling debug logs")
			ytBuilder.DebugLogs = true
		}

		switch os.Getenv("E2E_CGROUP_V1") {
		case "":
			// TODO(khlebnikov): Use v1.31 metric "kubelet_cgroup_version".
			if cgroup, err := os.ReadFile("/proc/self/cgroup"); err == nil && strings.HasPrefix(string(cgroup), "0::") {
				break
			}
			fallthrough
		case "1":
			By("Using cgroup v1")
			ytBuilder.CgroupV1 = true
		}

		By("Creating minimal Ytsaurus spec")
		ytBuilder.CreateMinimal()
		ytBuilder.WithAdminUser()
		ytsaurus = ytBuilder.Ytsaurus

		By("Enabling image heater")
		ytsaurus.Spec.ClusterFeatures.EnableImageHeater = true

		imagePullSecrets = nil
		objects = []client.Object{ytsaurus, ytBuilder.YtsaurusAdminSecret}

		By("Tracking Ytsaurus updates")
		DeferCleanup(TrackObjectUpdates(specCtx, ytsaurus, &ytv1.YtsaurusList{}, NewYtsaurusStatusTracker()))

		generator = ytconfig.NewGenerator(ytsaurus, "cluster.local")
		remoteComponentNames = make(map[consts.ComponentType][]string)

		certBuilder = &testutil.CertBuilder{
			Namespace:   namespace,
			IPAddresses: getNodesAddresses(ctx),
		}
	})

	// NOTE: AfterEach are executed in reverse order.
	AfterEach(func(ctx context.Context) {
		if stopEventsLogger != nil {
			By("Stopping namespace events logger")
			stopEventsLogger()
		}
	})

	AfterEach(func(ctx context.Context) {
		if ShouldPreserveArtifacts() {
			log.Info("Preserving artifacts", "namespace", namespace)
			return
		}

		By("Deleting resource objects")
		for _, object := range objects {
			By(fmt.Sprintf("Deleting %v %v", GetObjectGVK(object), object.GetName()))
			if err := k8sClient.Delete(ctx, object); err != nil {
				log.Error(err, "Cannot delete", "object", object.GetName())
			}
		}

		By("Deleting namespace", func() {
			var ns corev1.Namespace
			ns.SetName(namespace)
			Expect(k8sClient.Delete(ctx, &ns)).Should(Succeed())
			stop := AttachProgressReporter(func() string {
				return fmt.Sprintf("namespace: %+v", &ns)
			})
			defer stop()
			Eventually(ctx, func(ctx context.Context) error {
				return k8sClient.Get(ctx, client.ObjectKeyFromObject(&ns), &ns)
			}, reactionTimeout, pollInterval).To(MatchError(apierrors.IsNotFound, "IsNotFound"))
		})
	})

	JustBeforeEach(func(ctx context.Context) {
		By("Creating HTTP(s) client")
		httpTransport := &http.Transport{
			TLSHandshakeTimeout: 15 * time.Second,
			DisableCompression:  true,
			MaxConnsPerHost:     10,
			MaxIdleConns:        10,
			MaxIdleConnsPerHost: 1,
			IdleConnTimeout:     60 * time.Second,
		}
		httpClient = &http.Client{
			Transport: httpTransport,
			Timeout:   httpRequestTimeout,
		}

		if ytBuilder.WithHTTPSProxy {
			By("Fetching CA bundle certificates")
			// NOTE: CA bundle instead of full CA root bundle for more strict TLS verification.
			Eventually(func() (err error) {
				caBundleCertificates, err = readFileObject(ctx, namespace, ytv1.FileObjectReference{
					Name: testutil.TestCABundleName,
					Key:  consts.CABundleFileName,
				})
				return err
			}, bootstrapTimeout, pollInterval).Should(Succeed())
			Expect(caBundleCertificates).ToNot(BeEmpty())
			rootCAs := x509.NewCertPool()
			Expect(rootCAs.AppendCertsFromPEM(caBundleCertificates)).To(BeTrueBecause("CA bundle certificates should be parsed successfully"))
			httpTransport.TLSClientConfig = &tls.Config{
				RootCAs: rootCAs,
			}
		}
	})

	JustBeforeEach(func(ctx context.Context) {
		// NOTE: Testcase should skip optional cases at "BeforeEach" stage.
		Expect(ytsaurus.Spec.CoreImage).ToNot(BeEmpty(), "ytsaurus core image is not specified")
		Expect(ytsaurus.Spec.CoreImage).To(Equal(ytBuilder.Images.Core), "ytsaurus core image should match yt builder images")

		if imagePullSecret := os.Getenv("E2E_IMAGE_PULL_SECRET"); imagePullSecret != "" {
			By("Creating image pull secret")
			data, err := os.ReadFile(imagePullSecret)
			Expect(err).To(Succeed())
			secret := corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "image-pull-secret"},
				Type:       corev1.SecretTypeDockerConfigJson,
				Data:       map[string][]byte{corev1.DockerConfigJsonKey: data},
			}
			Expect(k8sClient.Create(ctx, &secret)).Should(Succeed())
			imagePullSecrets = []corev1.LocalObjectReference{{Name: secret.Name}}
			ytsaurus.Spec.ImagePullSecrets = imagePullSecrets
		}

		By("Creating resource objects")
		for _, object := range objects {
			By(fmt.Sprintf("Creating %v %v", GetObjectGVK(object), object.GetName()))
			object.SetNamespace(namespace)
			Expect(k8sClient.Create(ctx, object)).Should(Succeed())
		}

		DeferCleanup(AttachProgressReporter(func() string {
			report := &strings.Builder{}
			fmt.Fprintf(report, "state: %v", ytsaurus.Status.State)
			if updateState := ytsaurus.Status.UpdateStatus.State; updateState != ytv1.UpdateStateUndefined {
				fmt.Fprintf(report, " update: %v", updateState)
			}
			falseConditions := make(map[string]string)
			for _, condition := range ytsaurus.Status.Conditions {
				if condition.Status == metav1.ConditionFalse {
					falseConditions[condition.Type] = condition.Reason
				}
			}
			fmt.Fprintf(report, " ytsaurus false conditions: %v", falseConditions)
			return report.String()
		}))

		By("Starting cluster health reporter")
		DeferCleanup(AttachProgressReporterWithContext(specCtx, func(ctx context.Context) string {
			proxyPort := consts.HTTPPortName
			if ytBuilder.WithHTTPSOnlyProxy {
				proxyPort = consts.HTTPSPortName
			}
			proxyAddress, err := getHTTPProxyAddress(ctx, generator, namespace, proxyPort)
			if err != nil {
				return fmt.Sprintf("cannot find proxy address: %v", err)
			}
			ytClient := getYtClient(httpClient, proxyPort+"://"+proxyAddress)
			// NOTE: WhoAmI right now does not retry.
			if _, err := ytClient.WhoAmI(ctx, nil); err != nil {
				return fmt.Sprintf("ytsaurus api error: %v", err)
			}
			var clusterHealth ClusterHealthReport
			clusterHealth.Collect(ctx, ytClient)
			return clusterHealth.String()
		}))

		DeferCleanup(AttachProgressReporterWithContext(specCtx, func(ctx context.Context) string {
			pending, failed := fetchStuckPods(specCtx, namespace)
			if len(pending) != 0 {
				logNodesState(specCtx)
			}
			if len(pending)+len(failed) != 0 {
				return fmt.Sprintf("Pods pending: %v, failed: %v", pending, failed)
			}
			return ""
		}))

		log.Info("Ytsaurus",
			"namespace", ytsaurus.Namespace,
			"name", ytsaurus.Name,
			"hostNetwork", ytsaurus.Spec.HostNetwork,
			"cellTag", ytsaurus.Spec.PrimaryMasters.CellTag,
			"coreImage", ytsaurus.Spec.CoreImage)

		By("Checking that Ytsaurus state is equal to `Running`", func() {
			EventuallyYtsaurus(ctx, ytsaurus, bootstrapTimeout).Should(HaveClusterStateRunning())
		})

		By("Checking Ytsaurus status conditions")
		Expect(ytsaurus).To(HaveStatusConditionTrue(consts.ConditionOperatorVersion))
		Expect(ytsaurus).To(HaveStatusConditionTrue(consts.ConditionImageHeaterReady))
	})

	JustBeforeEach(func(ctx context.Context) {
		By("Logging nodes state", func() {
			logNodesState(ctx)
		})

		var err error

		if !ytBuilder.WithHTTPSOnlyProxy {
			By("Creating YTsaurus HTTP client")
			ytProxyAddress, err = getHTTPProxyAddress(ctx, generator, namespace, consts.HTTPPortName)
			Expect(err).ToNot(HaveOccurred())
			ytProxyAddress = "http://" + ytProxyAddress

			ytClient = getYtClient(httpClient, ytProxyAddress)

			By("Checking YTsaurus HTTP client", func() {
				// NOTE: NodeExists retries - see ReadRetryParams.
				Expect(ytClient.NodeExists(ctx, ypath.Path("/"), nil)).To(BeTrueBecause("root node should exist via HTTP client"))
				// NOTE: WhoAmI right now does not retry.
				Eventually(ctx, func(ctx context.Context) (*yt.WhoAmIResult, error) {
					return ytClient.WhoAmI(ctx, nil)
				}).To(HaveField("Login", testutil.AdminLogin))
			})
		}

		if ytBuilder.WithHTTPSProxy {
			By("Creating YTsaurus HTTPS client")
			ytProxyAddressHTTPS, err = getHTTPProxyAddress(ctx, generator, namespace, consts.HTTPSPortName)
			Expect(err).ToNot(HaveOccurred())
			ytProxyAddressHTTPS = "https://" + ytProxyAddressHTTPS

			ytClientHTTPS = getYtClient(httpClient, ytProxyAddressHTTPS)

			By("Checking YTsaurus HTTPS client", func() {
				// NOTE: NodeExists retries - see ReadRetryParams.
				Expect(ytClientHTTPS.NodeExists(ctx, ypath.Path("/"), nil)).To(BeTrueBecause("root node should exist via HTTPS client"))
				// NOTE: WhoAmI right now does not retry.
				Eventually(ctx, func(ctx context.Context) (*yt.WhoAmIResult, error) {
					return ytClientHTTPS.WhoAmI(ctx, nil)
				}).To(HaveField("Login", testutil.AdminLogin))
			})

			if ytBuilder.WithHTTPSOnlyProxy {
				ytProxyAddress = ytProxyAddressHTTPS
				ytClient = ytClientHTTPS
			}
		}

		DeferCleanup(AttachProgressReporter(func() string {
			return fmt.Sprintf("YT_PROXY=%s YT_TOKEN=%s", ytProxyAddress, testutil.AdminToken)
		}))

		log.Info("Ytsaurus access",
			"YT_PROXY", ytProxyAddress,
			"YT_PROXY HTTPS", ytProxyAddressHTTPS,
			"YT_TOKEN", testutil.AdminToken,
			"login", testutil.AdminLogin,
			"password", testutil.AdminPassword,
		)

		checkClusterHealth(ctx, ytClient)

		createTestUser(ytClient)
	})

	JustBeforeEach(func(ctx context.Context) {
		if !ytBuilder.WithRPCProxy {
			return
		}

		var err error

		// TODO(khlebnikov): Generalize for all components in cluster health report.
		By("Checking RPC proxies are registered")
		var rpcProxies []string
		Expect(ytClient.ListNode(ctx, ypath.Path("//sys/rpc_proxies"), &rpcProxies, nil)).Should(Succeed())
		Expect(rpcProxies).Should(HaveLen(int(ytsaurus.Spec.RPCProxies[0].InstanceCount)))

		By("Checking YT RPC Proxy discovery")
		proxies := discoverProxies(ctx, httpClient, ytProxyAddress, nil)
		Expect(proxies).ToNot(BeEmpty())
		Expect(proxies).To(HaveEach(HaveSuffix(fmt.Sprintf(":%v", consts.RPCProxyPublicRPCPort))))

		By("Creating ytsaurus RPC client")
		ytRPCProxyAddress, err = getRPCProxyAddress(ctx, generator, namespace)
		Expect(err).ToNot(HaveOccurred())
		ytRPCClient = getYtRPCClient(httpClient, ytProxyAddress, ytRPCProxyAddress)

		By("Checking RPC proxy is working")
		Expect(ytRPCClient.NodeExists(ctx, ypath.Path("/"), nil)).To(BeTrueBecause("root node should exist via RPC client"))
	})

	JustBeforeEach(func(ctx context.Context) {
		if !ytBuilder.WithRPCProxyTLS {
			return
		}

		var err error

		By("Checking YT RPC TLS Client")
		ytRPCTLSClient, err = ytrpc.NewClient(&yt.Config{
			Proxy:                    ytProxyAddressHTTPS,
			RPCProxy:                 ytRPCProxyAddress,
			CertificateAuthorityData: caBundleCertificates,
			Token:                    testutil.AdminToken,
			DisableProxyDiscovery:    true,
			Logger:                   ytLogger,
			HTTPClient:               httpClient,
		})
		Expect(err).Should(Succeed())
		// Expect(ytTLSRPCClient.WhoAmI(ctx, nil)).To(HaveField("Login", consts.DefaultAdminLogin))

		// TODO(khlebnikov): Add API to verify TLS connectivity.

		_, err = ytRPCTLSClient.NodeExists(ctx, ypath.Path("/"), nil)
		Expect(err).Should(Succeed())
	})

	JustBeforeEach(func(ctx context.Context) {
		if len(ytsaurus.Spec.ExecNodes) == 0 {
			return
		}

		// NOTE: There is no reliable readiness signal for compute stack except active checks.
		op := NewVanillaOperation(ytClient)

		By("Waiting scheduler is ready to start operation", func() {
			Eventually(ctx, op.Start, bootstrapTimeout, pollInterval).Should(Succeed())
		})

		By("Waiting scheduler could provide operation status", func() {
			op.WaitStatus(ctx)
		})

		By("Waiting operation finish", func() {
			op.WaitFinish(ctx)
		})
	})

	JustBeforeEach(func(ctx context.Context) {
		if len(ytsaurus.Spec.ExecNodes) == 0 || len(ytsaurus.Spec.DataNodes) == 0 {
			log.Info("Skipping testing map operations without exec or data nodes")
			return
		}

		By("Checking map operation")
		op := NewMapTestOperation(ytClient)
		By("Waiting operation completion", func() {
			op.Run(ctx)
		})
	})

	JustBeforeEach(func(ctx context.Context) {
		By("Checking cluster components")
		clusterComponents, err := ListClusterComponents(ctx, ytClient)
		Expect(err).To(Succeed())

		componentGroups := func(componentType consts.ComponentType) []string {
			names, err := generator.GetComponentNames(componentType)
			Expect(err).To(Succeed())
			return append(names, remoteComponentNames[componentType]...)
		}

		instances := map[consts.ComponentType]int{}
		for _, component := range clusterComponents {
			var busService BusService
			Eventually(func(ctx context.Context) error {
				var err error
				busService, err = component.GetBusService(ctx)
				return err
			}, bootstrapTimeout, pollInterval, ctx).Should(Succeed())

			log.Info("Cluster component instance",
				"type", component.Type,
				"address", component.Address,
				"name", busService.Name,
				"version", busService.Version,
				"start_time", busService.StartTime,
				"build_time", busService.BuildTime,
			)
			Expect(componentGroups(component.Type)).ToNot(BeEmpty(), "component %q", component.Type)
			instances[component.Type] += 1
		}

		for _, componentType := range consts.LocalComponentTypes {
			if consts.ComponentCypressPath(componentType) == "" {
				continue
			}
			groups := componentGroups(componentType)
			log.Info("Cluster component", "type", componentType, "groups", len(groups), "instances", instances[componentType])
			if len(groups) == 0 {
				Expect(instances[componentType]).To(BeZero(), "component %q", componentType)
			} else {
				Expect(instances[componentType]).To(BeNumerically(">=", len(groups)), "component %q", componentType)
			}
		}
	})

	JustBeforeEach(func(ctx context.Context) {
		chyt := ytBuilder.Chyt
		if chyt == nil {
			return
		}

		By("Checking CHYT status")
		Eventually(ctx, func(ctx context.Context) (*ytv1.Chyt, error) {
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(chyt), chyt)
			return chyt, err
		}, bootstrapTimeout, pollInterval).Should(
			HaveField("Status.ReleaseStatus", ytv1.ChytReleaseStatusFinished),
			"CHYT status: %+v", &chyt.Status,
		)

		By("Checking CHYT readiness")
		// FIXME(khlebnikov): There is no reliable readiness signal.
		Eventually(ctx, queryClickHouse, chytBootstrapTimeout, pollInterval).WithArguments(
			httpClient, ytProxyAddress, "SELECT 1",
		).MustPassRepeatedly(3).Should(Equal("1\n"))
	})

	JustBeforeEach(func(ctx context.Context) {
		if ytsaurus.Spec.QueryTrackers == nil {
			return
		}

		By("Waiting for query tracker discovery")
		Eventually(ctx, func(ctx context.Context) error {
			_, err := ytClient.ListQueries(ctx, &yt.ListQueriesOptions{Limit: ptr.To(int64(1))})
			return err
		}, reactionTimeout, pollInterval).Should(Succeed())
	})

	JustBeforeEach(func(ctx context.Context) {
		if ytBuilder.Chyt == nil || ytsaurus.Spec.QueryTrackers == nil {
			return
		}

		By("Checking CHYT via query tracker")
		Expect(makeQuery(ctx, ytClient, yt.QueryEngineCHYT, "SELECT 1")).To(HaveLen(1))

		By("Creating table")
		Expect(makeQuery(ctx, ytClient, yt.QueryEngineCHYT,
			"CREATE TABLE `//tmp/chqt_test` ENGINE = YtTable() AS SELECT 1",
		)).To(BeNil())
	})

	JustBeforeEach(func(ctx context.Context) {
		if ytsaurus.Spec.YQLAgents == nil || ytsaurus.Spec.QueryTrackers == nil {
			return
		}

		noCache := `PRAGMA yt.QueryCacheMode='disable';`
		disableDQ := `PRAGMA DqEngine = 'disable';`
		forceDQ := `PRAGMA DqEngine = 'force';`
		requestSafe := `SELECT Digest::Md5Hex('test\n') || '  -' AS Data`
		requestUnsafe := `PROCESS (SELECT 'test' AS Data) USING Streaming::Process(TableRows(), 'md5sum')`
		beCorrect := HaveExactElements(HaveKeyWithValue("Data", "d8e8fca2dc0f896fd7cb4cb0031ba249  -"))

		By("Checking YQL Agent via query tracker")
		Expect(makeQuery(ctx, ytClient, yt.QueryEngineYQL, noCache+disableDQ+requestSafe)).To(beCorrect)

		if ytsaurus.Spec.YQLAgents.DQEngine != nil {
			By("Checking YQL DQ via query tracker")
			Expect(makeQuery(ctx, ytClient, yt.QueryEngineYQL, noCache+forceDQ+requestSafe)).To(beCorrect)
		}

		By("Checking YQL MR via query tracker")
		Expect(makeQuery(ctx, ytClient, yt.QueryEngineYQL, noCache+disableDQ+requestUnsafe)).To(beCorrect)

		// FIXME(khlebnikov): CA Root Bundle handing is broken inside YQL DQ: https://github.com/ydb-platform/ydb/pull/30703
		if !ytBuilder.WithHTTPSProxy {
			By("Creating table")
			Expect(makeQuery(ctx, ytClient, yt.QueryEngineYQL,
				"INSERT INTO `//tmp/yql_test` SELECT 1",
			)).To(BeNil())
		}
	})

	JustAfterEach(func(ctx context.Context) {
		if ShouldSkipCheckup() {
			log.Info("Skipping checkup", "namespace", namespace)
			return
		}

		if len(ytsaurus.Spec.ExecNodes) != 0 && ytClient != nil {
			By("Running vanilla operation")
			op := NewVanillaOperation(ytClient)

			By("Waiting scheduler is ready to start operation", func() {
				Eventually(ctx, op.Start, bootstrapTimeout, pollInterval).Should(Succeed())
			})

			By("Waiting scheduler could provide operation status", func() {
				op.WaitStatus(ctx)
			})

			// FIXME(khlebnikov): In some cases cluster is broken and cannot run operations.
			By("Aborting operation", func() {
				Expect(op.Abort(ctx)).To(Succeed())
			})
		}
	})

	Context("Update scenarios", Label("update"), func() {
		var podsBeforeUpdate map[string]corev1.Pod

		BeforeEach(func() {
			By("Adding base components")
			ytBuilder.WithBaseComponents()
		})

		JustBeforeEach(func(ctx context.Context) {
			By("Getting pods before actions")
			podsBeforeUpdate = getComponentPods(ctx, namespace)
		})

		DescribeTableSubtree("Updating Ytsaurus image", Label("basic"),
			func(oldEpoch, newEpoch string) {
				newVersion := testutil.Images[newEpoch].YtsaurusVersion.String()
				if oldEpoch == "" || newEpoch == "" || newVersion == "" {
					return
				}
				oldImage := testutil.Images[oldEpoch].Core
				newImage := testutil.Images[newEpoch].Core

				BeforeEach(func() {
					if oldImage == "" || newImage == "" {
						Skip("Ytsaurus old or new image is not specified")
					}

					ytBuilder.WithNamedDataNodes(ptr.To("dn-t"))

					By("Setting old core image for testing upgrade")
					ytBuilder.Images = testutil.Images[oldEpoch]
					ytsaurus.Spec.CoreImage = oldImage
					By("Setting ClassEverything for the update plan")
					ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassEverything}}
				})

				It("Triggers cluster update", Label(newVersion), func(ctx context.Context) {
					By("Checking jobs")
					completedJobs := namespaceWatcher.GetCompletedInitJobs()
					// NOTE: One init job could be created several times until it appear in object cache.
					Expect(completedJobs).Should(HaveEach(BeElementOf([]InitJob{
						{"yt-master-init-job-default", "CellsInitialization"},
						{"yt-master-init-job-default", "ClusterInitialization"},
						{"yt-client-init-job-user", "InitJob"},
						{"yt-scheduler-init-job-user", "InitJob"},
						{"yt-scheduler-init-job-op-archive", "InitOperationsArchive"},
					})))

					checkPodLabels(ctx, namespace)

					log.Info("Update core image", "before", ytsaurus.Spec.CoreImage, "after", newImage)
					ytsaurus.Spec.CoreImage = newImage
					UpdateObject(ctx, ytsaurus)

					EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveObservedGeneration())

					By("Waiting cluster update completes")
					EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateRunning())
					waitForTabletCellMapAfterUpgrade(ctx, ytClient)
					checkClusterHealth(ctx, ytClient)
					checkChunkLocations(ytClient)

					podsAfterFullUpdate := getComponentPods(ctx, namespace)
					pods := getChangedPods(podsBeforeUpdate, podsAfterFullUpdate)
					Expect(pods.Heated).ToNot(BeEmpty(), "heated")
					Expect(pods.Created).To(BeEmpty(), "created")
					Expect(pods.Deleted).To(BeEmpty(), "deleted")
					Expect(pods.Updated).ToNot(BeEmpty(), "updated")
					Expect(pods.Unchanged).To(BeEmpty(), "unchanged")

					CurrentlyObject(ctx, ytsaurus).Should(HaveObservedGeneration())
				})
			},
			Entry("When update Ytsaurus PAST -> PREV", Label("PREV"), testutil.YtsaurusPastVersion, testutil.YtsaurusPrevVersion),
			Entry("When update Ytsaurus PREV -> CURR", Label("CURR"), testutil.YtsaurusPrevVersion, testutil.YtsaurusCurrVersion),
			Entry("When update Ytsaurus CURR -> NEXT", Label("NEXT"), testutil.YtsaurusCurrVersion, testutil.YtsaurusNextVersion),
			Entry("When update Ytsaurus NEXT -> LATE", Label("LATE"), testutil.YtsaurusNextVersion, testutil.YtsaurusLateVersion),
		)

		DescribeTableSubtree("Updating multicell Ytsaurus image", Label("multicell"),
			func(oldEpoch, newEpoch string) {
				newVersion := testutil.Images[newEpoch].YtsaurusVersion.String()
				if oldEpoch == "" || newEpoch == "" || newVersion == "" {
					return
				}
				oldImage := testutil.Images[oldEpoch]
				newImage := testutil.Images[newEpoch]

				BeforeEach(func() {
					if oldImage.Core == "" || newImage.Core == "" {
						Skip("Ytsaurus old or new image is not specified")
					}

					brokenVersions, err := version.ParseConstraints("~24.2")
					Expect(err).To(Succeed())
					if brokenVersions.Check(&oldImage.YtsaurusVersion) || brokenVersions.Check(&newImage.YtsaurusVersion) {
						Skip("YTsaurus old/new version does not support multicell")
					}

					By("Setting 3 master replicas")
					ytsaurus.Spec.PrimaryMasters.InstanceCount = 3

					By("Adding secondary master cell")
					ytBuilder.WithSecondaryMaster()

					By("Setting old core image for testing upgrade")
					ytBuilder.Images = testutil.Images[oldEpoch]
					ytsaurus.Spec.CoreImage = oldImage.Core

					By("Update plan: class Everything")
					ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{
						Class: consts.ComponentClassEverything,
					}}
				})

				It("Triggers cluster update", Label(newVersion), func(ctx context.Context) {
					By("Checking chunk server for secondary master cells")
					checkMasterCellChunkServer(ctx, ytClient, ytsaurus.Spec.SecondaryMasters[0].CellTag)

					log.Info("Update core image", "before", ytsaurus.Spec.CoreImage, "after", newImage.Core)
					ytsaurus.Spec.CoreImage = newImage.Core
					UpdateObject(ctx, ytsaurus)

					EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveObservedGeneration())

					By("Waiting cluster update completes")
					EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateRunning())
					waitForTabletCellMapAfterUpgrade(ctx, ytClient)
					checkClusterHealth(ctx, ytClient)
					checkChunkLocations(ytClient)

					podsAfterFullUpdate := getComponentPods(ctx, namespace)
					pods := getChangedPods(podsBeforeUpdate, podsAfterFullUpdate)
					Expect(pods.Heated).ToNot(BeEmpty(), "heated")
					Expect(pods.Created).To(BeEmpty(), "created")
					Expect(pods.Deleted).To(BeEmpty(), "deleted")
					Expect(pods.Updated).ToNot(BeEmpty(), "updated")
					Expect(pods.Unchanged).To(BeEmpty(), "unchanged")

					CurrentlyObject(ctx, ytsaurus).Should(HaveObservedGeneration())

					By("Checking chunk server for secondary master cells")
					checkMasterCellChunkServer(ctx, ytClient, ytsaurus.Spec.SecondaryMasters[0].CellTag)
				})
			},
			Entry("When update Ytsaurus PAST -> PREV", Label("PREV"), testutil.YtsaurusPastVersion, testutil.YtsaurusPrevVersion),
			Entry("When update Ytsaurus PREV -> CURR", Label("CURR"), testutil.YtsaurusPrevVersion, testutil.YtsaurusCurrVersion),
			Entry("When update Ytsaurus CURR -> NEXT", Label("NEXT"), testutil.YtsaurusCurrVersion, testutil.YtsaurusNextVersion),
			Entry("When update Ytsaurus NEXT -> LATE", Label("LATE"), testutil.YtsaurusNextVersion, testutil.YtsaurusLateVersion),
		)

		Context("Test update plan selector", Label("plan", "selector"), func() {

			It("Should be updated according to class=ComponentClassEverything", func(ctx context.Context) {

				By("Run cluster update with class=Nothing")
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassNothing}}
				updateSpecToTriggerAllComponentUpdate(ytsaurus)
				UpdateObject(ctx, ytsaurus)

				By("Ensure cluster doesn't start updating")
				ConsistentlyYtsaurus(ctx, ytsaurus, consistencyTimeout).Should(HaveClusterStates(
					ytv1.ClusterStateRunning, ytv1.ClusterStatePreparing, ytv1.ClusterStateUpdateBlocked,
				))

				By("Ensure cluster generation is observed")
				EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveObservedGeneration())
				Expect(ytsaurus).Should(HaveClusterStateUpdateBlocked())
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponents).To(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponentsSummary).To(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.BlockedComponentsSummary).ToNot(BeEmpty())

				By("Verifying that pods were not recreated")
				podsAfterBlockedUpdate := getComponentPods(ctx, namespace)
				Expect(podsBeforeUpdate).To(
					Equal(podsAfterBlockedUpdate),
					"pods shouldn't be recreated when update is blocked",
				)

				By("Update cluster update with class=Everything")
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassEverything}}
				UpdateObject(ctx, ytsaurus)

				EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveObservedGeneration())
				Expect(ytsaurus).Should(HaveClusterUpdatingComponents(
					consts.ControllerAgentType,
					consts.DataNodeType,
					consts.DiscoveryType,
					consts.ExecNodeType,
					consts.HttpProxyType,
					consts.MasterType,
					consts.MasterCacheType,
					consts.SchedulerType,
					consts.TabletNodeType,
				))
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponentsSummary).ToNot(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.BlockedComponentsSummary).To(BeEmpty())

				By("Wait cluster update with full update complete")
				EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateRunning())
				Expect(ytsaurus).Should(HaveObservedGeneration())
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponents).To(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponentsSummary).To(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.BlockedComponentsSummary).To(BeEmpty())

				podsAfterFullUpdate := getComponentPods(ctx, namespace)
				pods := getChangedPods(podsBeforeUpdate, podsAfterFullUpdate)
				Expect(pods.Heated).To(BeEmpty(), "heated")
				Expect(pods.Created).To(BeEmpty(), "created")
				Expect(pods.Deleted).To(BeEmpty(), "deleted")
				Expect(pods.Updated).ToNot(BeEmpty(), "updated")
				Expect(pods.Unchanged).To(BeEmpty(), "unchanged")
			})

			It("Should be updated according to Component=TabletNodesOnly,ExecNodesOnly", func(ctx context.Context) {

				By("Run cluster update with component:Type:ExecNodeType")
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{
					Component: ytv1.Component{
						Type: consts.ExecNodeType,
					},
				}}
				updateSpecToTriggerAllComponentUpdate(ytsaurus)
				UpdateObject(ctx, ytsaurus)

				EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveObservedGeneration())
				Expect(ytsaurus).Should(HaveClusterUpdatingComponents(consts.ExecNodeType))
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponentsSummary).ToNot(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.BlockedComponentsSummary).ToNot(BeEmpty())

				By("Wait cluster update with component:Type:ExecNodeType complete")
				EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateUpdateBlocked())
				Expect(ytsaurus).Should(HaveObservedGeneration())
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponents).To(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponentsSummary).To(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.BlockedComponentsSummary).ToNot(BeEmpty())

				checkClusterHealth(ctx, ytClient)

				podsAfterEndUpdate := getComponentPods(ctx, namespace)
				pods := getChangedPods(podsBeforeUpdate, podsAfterEndUpdate)
				Expect(pods.Heated).To(BeEmpty(), "heated")
				Expect(pods.Created).To(BeEmpty(), "created")
				Expect(pods.Deleted).To(BeEmpty(), "deleted")
				Expect(pods.Updated).To(ConsistOf("end-0"), "updated")

				By("Run cluster update with component:Type:TabletNodeType")
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{
					Component: ytv1.Component{
						Type: consts.TabletNodeType,
					},
				}}
				UpdateObject(ctx, ytsaurus)

				EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveObservedGeneration())
				Expect(ytsaurus).Should(HaveClusterUpdatingComponents(consts.TabletNodeType))
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponentsSummary).ToNot(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.BlockedComponentsSummary).ToNot(BeEmpty())

				By("Wait cluster update with component:Type:TabletNodeType complete")
				EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateUpdateBlocked())
				Expect(ytsaurus).Should(HaveObservedGeneration())
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponents).To(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponentsSummary).To(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.BlockedComponentsSummary).ToNot(BeEmpty())

				checkClusterHealth(ctx, ytClient)

				podsAfterTndUpdate := getComponentPods(ctx, namespace)
				pods = getChangedPods(podsAfterEndUpdate, podsAfterTndUpdate)
				Expect(pods.Heated).To(BeEmpty(), "heated")
				Expect(pods.Created).To(BeEmpty(), "created")
				Expect(pods.Deleted).To(BeEmpty(), "deleted")
				Expect(pods.Updated).To(ConsistOf("tnd-0", "tnd-1", "tnd-2"), "updated")
			})

			It("Should be updated according to UpdatePlan=MasterOnly,ComponentClassStateless", func(ctx context.Context) {

				By("Run cluster update with component:Type:MasterType")
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{
					Component: ytv1.Component{
						Type: consts.MasterType,
					},
				}}
				updateSpecToTriggerAllComponentUpdate(ytsaurus)
				UpdateObject(ctx, ytsaurus)

				EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveObservedGeneration())
				Expect(ytsaurus).Should(HaveClusterUpdatingComponents(consts.MasterType))
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponentsSummary).ToNot(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.BlockedComponentsSummary).ToNot(BeEmpty())

				By("Wait cluster update with component:Type:MasterType complete")
				EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateUpdateBlocked())
				Expect(ytsaurus).Should(HaveObservedGeneration())
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponents).To(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponentsSummary).To(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.BlockedComponentsSummary).ToNot(BeEmpty())

				checkClusterHealth(ctx, ytClient)

				podsAfterMasterUpdate := getComponentPods(ctx, namespace)
				pods := getChangedPods(podsBeforeUpdate, podsAfterMasterUpdate)
				Expect(pods.Heated).To(BeEmpty(), "heated")
				Expect(pods.Created).To(BeEmpty(), "created")
				Expect(pods.Deleted).To(BeEmpty(), "deleted")
				Expect(pods.Updated).To(ConsistOf("ms-0"), "updated")

				By("Run cluster update with class:ComponentClassStateless")
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{
					Class: consts.ComponentClassStateless,
				}}
				UpdateObject(ctx, ytsaurus)

				EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveObservedGeneration())
				Expect(ytsaurus).Should(HaveClusterUpdatingComponents(
					consts.ControllerAgentType,
					consts.DiscoveryType,
					consts.ExecNodeType,
					consts.HttpProxyType,
					consts.MasterCacheType,
					consts.SchedulerType,
				))
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponentsSummary).ToNot(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.BlockedComponentsSummary).ToNot(BeEmpty())

				By("Wait cluster update with class:ComponentClassStateless complete")
				EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateUpdateBlocked())
				Expect(ytsaurus).Should(HaveObservedGeneration())
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponents).To(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponentsSummary).To(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.BlockedComponentsSummary).ToNot(BeEmpty())

				checkClusterHealth(ctx, ytClient)
				podsAfterStatelessUpdate := getComponentPods(ctx, namespace)
				pods = getChangedPods(podsAfterMasterUpdate, podsAfterStatelessUpdate)
				Expect(pods.Heated).To(BeEmpty(), "heated")
				Expect(pods.Deleted).To(BeEmpty(), "deleted")
				Expect(pods.Created).To(BeEmpty(), "created")
				Expect(pods.Updated).To(ConsistOf("ca-0", "ds-0", "end-0", "hp-0", "msc-0", "sch-0"), "updated")
			})

			It("Should update only specified data node group", func(ctx context.Context) {
				By("Adding second data node group")
				ytsaurus.Spec.DataNodes = append(ytsaurus.Spec.DataNodes, ytv1.DataNodesSpec{
					InstanceSpec: ytBuilder.CreateDataNodeInstanceSpec(1),
					Name:         "dn-2",
				})
				ytsaurus.Status.UpdateStatus.Conditions = append(ytsaurus.Status.UpdateStatus.Conditions, metav1.Condition{
					Type:    consts.ConditionDataNodesWithImaginaryChunksAbsent,
					Status:  metav1.ConditionTrue,
					Message: "Emulate that all data nodes have real chunks, since it is not relevant to this test",
				})
				UpdateObject(ctx, ytsaurus)

				EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveClusterState(ytv1.ClusterStateReconfiguration))
				EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateRunning())
				podsBeforeUpdate = getComponentPods(ctx, namespace)

				By("Run cluster update with update plan targeting only second data node group")
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{
					Component: ytv1.Component{
						Type: consts.DataNodeType,
						Name: "dn-2",
					},
				}}
				updateSpecToTriggerAllComponentUpdate(ytsaurus)
				UpdateObject(ctx, ytsaurus)

				EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveObservedGeneration())
				Expect(ytsaurus).Should(HaveClusterUpdatingComponentsNames("dn-2"))
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponentsSummary).ToNot(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.BlockedComponentsSummary).ToNot(BeEmpty())

				By("Wait cluster update with component:DataNodeType:dn-2 complete")
				EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateUpdateBlocked())
				Expect(ytsaurus).Should(HaveObservedGeneration())
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponents).To(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponentsSummary).To(BeEmpty())
				Expect(ytsaurus.Status.UpdateStatus.BlockedComponentsSummary).ToNot(BeEmpty())

				checkClusterHealth(ctx, ytClient)

				podsAfterUpdate := getComponentPods(ctx, namespace)
				pods := getChangedPods(podsBeforeUpdate, podsAfterUpdate)
				Expect(pods.Heated).To(BeEmpty(), "heated")
				Expect(pods.Created).To(BeEmpty(), "created")
				Expect(pods.Deleted).To(BeEmpty(), "deleted")
				// Only the second data node group should be updated
				Expect(pods.Updated).To(ConsistOf("dnd-dn-2-0"), "updated")
			})

		}) // update selector

		Context("With config overrides", Label("overrides"), func() {
			var overrides *corev1.ConfigMap

			BeforeEach(func() {
				By("Adding config overrides")
				ytBuilder.WithOverrides()
				overrides = ytBuilder.Overrides
				objects = append(objects, overrides)
			})

			Context("With a containerd exec node", func() {
				BeforeEach(func() {
					By("Adding CRI job environment")
					ytBuilder.WithCRIJobEnvironment()
					ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{
						{Component: ytv1.Component{Type: consts.DiscoveryType}},
						{Component: ytv1.Component{Type: consts.ExecNodeType}},
					}
				})

				It("ConfigOverrides update should trigger reconciliation", func(ctx context.Context) {
					By("Updating config overrides")
					overrides.Data["ytserver-discovery.yson"] = `{resource_limits = {total_memory = 123456789;};}`
					overrides.Data["containerd.toml"] = `{"plugins" = {"io.containerd.grpc.v1.cri" = {registry = {configs = {"cr.test" = {auth = {username = user; password = password;}}}}}}}`
					UpdateObject(ctx, overrides)

					By("Waiting cluster update starts")
					EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveClusterStateUpdating())
					Expect(ytsaurus).Should(HaveClusterUpdatingComponents(
						consts.DiscoveryType,
						consts.ExecNodeType,
					)) // change in containerd.toml must trigger exec node update

					By("Waiting cluster update completes")
					EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateRunning())

					podsAfterUpdate := getComponentPods(ctx, namespace)
					pods := getChangedPods(podsBeforeUpdate, podsAfterUpdate)
					Expect(pods.Heated).To(BeEmpty(), "heated")
					Expect(pods.Created).To(BeEmpty(), "created")
					Expect(pods.Deleted).To(BeEmpty(), "deleted")
					Expect(pods.Updated).To(ConsistOf("ds-0", "end-0"), "updated")
				})
			})

			It("Applies cypress patch by config overrides", func(ctx context.Context) {
				By("Updating config overrides")
				overrides.Data["cypress-patch.yson"] = YsonPretty(
					ypatch.PatchSet{
						"//sys/scheduler/config": {
							ypatch.Replace("/spec_template/issue_temporary_token", true),
						},
					},
				)
				UpdateObject(ctx, overrides)

				Eventually(func() (any, error) {
					var value any
					err := ytClient.GetNode(ctx, ypath.Path("//sys/scheduler/config/spec_template/issue_temporary_token"), &value, nil)
					return value, err
				}, upgradeTimeout, pollInterval).Should(BeTrueBecause("scheduler config issue_temporary_token should be set"))
			})

		}) // update overrides

		Context("Misc update test cases", Label("misc"), func() {

			It("Masters are not updated during maintenance", Label("master"), func(ctx context.Context) {

				setMasterMaintenance := func(maintenance bool) {
					var masters []string
					Expect(ytClient.ListNode(ctx, ypath.Path("//sys/primary_masters"), &masters, nil)).Should(Succeed())
					Expect(masters).Should(HaveLen(1))
					Expect(ytClient.SetNode(ctx, ypath.Path("//sys/primary_masters").Child(masters[0]).Attr("maintenance"), maintenance, nil)).To(Succeed())
				}

				By("Setting master maintenance to stop in PossibilityCheck", func() {
					setMasterMaintenance(true)
				})

				By("Run cluster update")
				podsBeforeUpdate := getComponentPods(ctx, namespace)
				updateSpecToTriggerAllComponentUpdate(ytsaurus)
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassEverything}}
				UpdateObject(ctx, ytsaurus)

				By("Waiting for cluster state UpdateBlocked")
				EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveClusterStateUpdateBlocked())
				Expect(ytsaurus).Should(HaveStatusCondition(consts.ConditionUpdateIsPossible, ConditionStatusFalse()))

				By("Check consistent UpdateIsPossible")
				ConsistentlyYtsaurus(ctx, ytsaurus, consistencyTimeout).Should(And(
					HaveClusterStateUpdateBlocked(),
					HaveStatusCondition(consts.ConditionUpdateIsPossible, ConditionStatusFalse()),
				))

				By("Checking that pods are not changed")
				Consistently(ctx, func(ctx context.Context) changedObjects {
					return getChangedPods(podsBeforeUpdate, getComponentPods(ctx, namespace))
				}, consistencyTimeout, pollInterval).To(HaveField("Changed", BeEmpty()))

				// This is a test for specific regression bug when master pods are recreated during PossibilityCheck stage.
				By("Check that master pod was NOT recreated at the PossibilityCheck stage")
				pods := getChangedPods(podsBeforeUpdate, getComponentPods(ctx, namespace))
				Expect(pods.Heated).To(BeEmpty(), "heated")
				Expect(pods.Created).To(BeEmpty(), "created")
				Expect(pods.Deleted).To(BeEmpty(), "deleted")
				Expect(pods.Updated).To(BeEmpty(), "updated")

				By("Removing master maintenance to resume update", func() {
					setMasterMaintenance(false)
				})

				By("Waiting cluster update completes")
				EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateRunning())
			})

		}) // update misc

		Context("With tablet nodes", Label("tablet"), func() {

			BeforeEach(func() {
				ytBuilder.WithTabletNodes()
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassEverything}}
			})

			It("Should run and try to update Ytsaurus with tablet cell bundle which is not in `good` health", func(ctx context.Context) {

				By("Check that tablet cell bundles are in `good` health")
				Eventually(func() bool {
					notGoodBundles, err := components.GetNotGoodTabletCellBundles(ctx, ytClient)
					if err != nil {
						return false
					}
					return len(notGoodBundles) == 0
				}, upgradeTimeout, pollInterval).Should(BeTrueBecause("all tablet cell bundles should be in good health"))

				By("Ban all tablet nodes")
				for i := range ytsaurus.Spec.TabletNodes[0].InstanceCount {
					Expect(ytClient.SetNode(ctx, ypath.Path(fmt.Sprintf(
						"//sys/cluster_nodes/tnd-%v.tablet-nodes.%v.svc.cluster.local:9022/@banned", i, namespace)), true, nil)).Should(Succeed())
				}

				By("Waiting tablet cell bundles are not in `good` health")
				Eventually(func() bool {
					notGoodBundles, err := components.GetNotGoodTabletCellBundles(ctx, ytClient)
					if err != nil {
						return false
					}
					return len(notGoodBundles) > 0
				}, reactionTimeout, pollInterval).Should(BeTrueBecause("some tablet cell bundles should not be in good health after banning"))

				runImpossibleUpdateAndRollback(ytsaurus, ytClient)
			})

		}) // update tablet

		Context("With data nodes", Label("data"), func() {

			BeforeEach(func() {
				Expect(ytsaurus.Spec.DataNodes).ToNot(BeEmpty())

				// FIXME: Why?
				By("Removing tablet nodes")
				ytsaurus.Spec.TabletNodes = []ytv1.TabletNodesSpec{}
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassEverything}}
			})

			It("Should run and try to update Ytsaurus with lvc", func(ctx context.Context) {

				By("Create a chunk")
				_, err := ytClient.CreateNode(ctx, ypath.Path("//tmp/a"), yt.NodeTable, nil)
				Expect(err).Should(Succeed())

				Eventually(func(g Gomega) {
					writer, err := ytClient.WriteTable(ctx, ypath.Path("//tmp/a"), nil)
					g.Expect(err).ShouldNot(HaveOccurred())
					g.Expect(writer.Write(testRow{A: "123"})).Should(Succeed())
					g.Expect(writer.Commit()).Should(Succeed())
				}, reactionTimeout, pollInterval).Should(Succeed())

				By("Ban all data nodes")
				for i := range ytsaurus.Spec.DataNodes[0].InstanceCount {
					node_path := ypath.Path(fmt.Sprintf("//sys/cluster_nodes/dnd-%v.data-nodes.%v.svc.cluster.local:9012/@banned", i, namespace))
					Expect(ytClient.SetNode(ctx, node_path, true, nil)).Should(Succeed())
				}

				By("Waiting for lvc > 0")
				Eventually(func() bool {
					lvcCount := 0
					err := ytClient.GetNode(ctx, ypath.Path(consts.LostVitalChunksCountPath), &lvcCount, nil)
					if err != nil {
						return false
					}
					return lvcCount > 0
				}, reactionTimeout, pollInterval).Should(BeTrueBecause("lost vital chunks count should be greater than zero after banning data nodes"))

				runImpossibleUpdateAndRollback(ytsaurus, ytClient)
			})

		}) // update data

		Context("With query tracker", Label("query-tracker"), func() {

			BeforeEach(func() {
				ytBuilder.WithQueryTracker()
			})

			It("Should run with query tracker and check that query tracker rpc address set up correctly", func(ctx context.Context) {
				By("Check that query tracker channel exists in cluster_connection")
				Expect(ytClient.NodeExists(ctx, ypath.Path("//sys/@cluster_connection/query_tracker/stages/production/channel"), nil)).Should(BeTrueBecause("query tracker channel should exist in cluster_connection"))
			})

		}) // update query-tracker

		Context("With yql agent", Label("yql-agent"), func() {
			BeforeEach(func() {
				ytBuilder.WithQueryTracker()
				ytBuilder.WithYqlAgent()
				ytBuilder.WithoutYqlUdf()
			})

			It("Should run with yql agent and check that yql agent channel options set up correctly", func(ctx context.Context) {

				By("Check that yql agent channel exists in cluster_connection")
				Expect(ytClient.NodeExists(ctx, ypath.Path("//sys/@cluster_connection/yql_agent/stages/production/channel"), nil)).Should(BeTrueBecause("yql agent channel should exist in cluster_connection"))
				result := true
				Expect(ytClient.GetNode(ctx, ypath.Path("//sys/@cluster_connection/yql_agent/stages/production/channel/disable_balancing_on_single_address"), &result, nil)).Should(Succeed())
				Expect(result).Should(BeFalseBecause("disable_balancing_on_single_address should be false"))

				By("Check that access control object namespace 'queries' exists")
				Expect(ytClient.NodeExists(ctx, ypath.Path("//sys/access_control_object_namespaces/queries"), nil)).Should(BeTrueBecause("access control object namespace queries should exist"))

				By("Check that access control object 'nobody' in namespace 'queries' exists")
				Expect(ytClient.NodeExists(ctx, ypath.Path("//sys/access_control_object_namespaces/queries/nobody"), nil)).Should(BeTrueBecause("access control object nobody in namespace queries should exist"))

				By("Check that access control object 'everyone' in namespace 'queries' exists")
				Expect(ytClient.NodeExists(ctx, ypath.Path("//sys/access_control_object_namespaces/queries/everyone"), nil)).Should(BeTrueBecause("access control object everyone in namespace queries should exist"))

				By("Check that access control object 'everyone-use' in namespace 'queries' exists")
				Expect(ytClient.NodeExists(ctx, ypath.Path("//sys/access_control_object_namespaces/queries/everyone-use"), nil)).Should(BeTrueBecause("access control object everyone-use in namespace queries should exist"))

				By("Check that access control object 'everyone-share' in namespace 'queries' exists")
				Expect(ytClient.NodeExists(ctx, ypath.Path("//sys/access_control_object_namespaces/queries/everyone-share"), nil)).Should(BeTrueBecause("access control object everyone-share in namespace queries should exist"))

				By("Check that access control object namespace 'queries' allows users to create children and owners to do everything")
				queriesAcl := []map[string]interface{}{}
				Expect(ytClient.GetNode(ctx, ypath.Path("//sys/access_control_object_namespaces/queries/@acl"), &queriesAcl, nil)).Should(Succeed())
				Expect(queriesAcl).Should(ConsistOf(
					SatisfyAll(
						HaveKeyWithValue("action", "allow"),
						HaveKeyWithValue("subjects", ConsistOf("users")),
						HaveKeyWithValue("permissions", ConsistOf("modify_children")),
						HaveKeyWithValue("inheritance_mode", "object_only"),
					),
					SatisfyAll(
						HaveKeyWithValue("action", "allow"),
						HaveKeyWithValue("subjects", ConsistOf("owner")),
						HaveKeyWithValue("permissions", ConsistOf("read", "write", "administer", "remove")),
						HaveKeyWithValue("inheritance_mode", "immediate_descendants_only"),
					),
				))

				By("Check that access control object 'everyone' in namespace 'queries' allows everyone to read and use")
				everyonePrincipalAcl := []map[string]interface{}{}
				Expect(ytClient.GetNode(ctx, ypath.Path("//sys/access_control_object_namespaces/queries/everyone/@principal_acl"), &everyonePrincipalAcl, nil)).Should(Succeed())
				Expect(everyonePrincipalAcl).Should(ConsistOf(
					SatisfyAll(
						HaveKeyWithValue("action", "allow"),
						HaveKeyWithValue("subjects", ConsistOf("everyone")),
						HaveKeyWithValue("permissions", ConsistOf("read", "use")),
					),
				))

				By("Check that access control object 'everyone-share' in namespace 'queries' allows everyone to read and use")
				everyoneSharePrincipalAcl := []map[string]interface{}{}
				Expect(ytClient.GetNode(ctx, ypath.Path("//sys/access_control_object_namespaces/queries/everyone-share/@principal_acl"), &everyoneSharePrincipalAcl, nil)).Should(Succeed())
				Expect(everyoneSharePrincipalAcl).Should(ConsistOf(
					SatisfyAll(
						HaveKeyWithValue("action", "allow"),
						HaveKeyWithValue("subjects", ConsistOf("everyone")),
						HaveKeyWithValue("permissions", ConsistOf("read", "use")),
					),
				))

				By("Check that access control object 'everyone-use' in namespace 'queries' allows everyone to use")
				everyoneUsePrincipalAcl := []map[string]interface{}{}
				Expect(ytClient.GetNode(ctx, ypath.Path("//sys/access_control_object_namespaces/queries/everyone-use/@principal_acl"), &everyoneUsePrincipalAcl, nil)).Should(Succeed())
				Expect(everyoneUsePrincipalAcl).Should(ConsistOf(
					SatisfyAll(
						HaveKeyWithValue("action", "allow"),
						HaveKeyWithValue("subjects", ConsistOf("everyone")),
						HaveKeyWithValue("permissions", ConsistOf("use")),
					),
				))
			})

		}) // update yql-agent

		Context("With queue agent", Label("queue-agent"), func() {
			BeforeEach(func() {
				ytBuilder.WithQueueAgent()
			})

			It("Should run with queue agent", func(ctx context.Context) {
				Expect(ytClient.NodeExists(ctx, ypath.Path("//sys/queue_agents/queues"), nil)).Should(BeTrueBecause("queue_agents/queues node should exist"))
				Expect(ytClient.NodeExists(ctx, ypath.Path("//sys/queue_agents/consumers"), nil)).Should(BeTrueBecause("queue_agents/consumers node should exist"))
			})

		}) // update queue-agent

		Context("With timbertruck", Label("timbertruck"), func() {
			BeforeEach(func() {
				ytBuilder.WithTimbertruck()
				ytsaurus.Spec.PrimaryMasters.InstanceSpec.Locations = append(
					ytsaurus.Spec.PrimaryMasters.InstanceSpec.Locations,
					ytv1.LocationSpec{
						LocationType: ytv1.LocationTypeLogs,
						Path:         "/yt/logs",
					},
				)
				ytsaurus.Spec.PrimaryMasters.InstanceSpec.Volumes = append(
					ytsaurus.Spec.PrimaryMasters.InstanceSpec.Volumes,
					ytv1.Volume{
						Name: "logs",
						VolumeSource: ytv1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{},
						},
					},
				)
				ytsaurus.Spec.PrimaryMasters.InstanceSpec.VolumeMounts = append(
					ytsaurus.Spec.PrimaryMasters.InstanceSpec.VolumeMounts,
					corev1.VolumeMount{
						Name:      "logs",
						MountPath: "/yt/logs",
					},
				)
				ytsaurus.Spec.PrimaryMasters.InstanceSpec.StructuredLoggers = append(
					ytsaurus.Spec.PrimaryMasters.InstanceSpec.StructuredLoggers,
					ytv1.StructuredLoggerSpec{
						Category: ptr.To("Access"),
						BaseLoggerSpec: ytv1.BaseLoggerSpec{
							Name:   "access",
							Format: ytv1.LogFormatJson,
						},
					},
				)
			})

			It("Should not block cluster update", func(ctx context.Context) {
				By("Triggering a cluster update")
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassEverything}}
				updateSpecToTriggerAllComponentUpdate(ytsaurus)
				UpdateObject(ctx, ytsaurus)

				EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveClusterStateUpdating())

				By("Waiting cluster update completes")
				EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateRunning())
				Expect(ytsaurus).Should(HaveStatusConditionTrue(consts.ConditionTimbertruckPrepared))
			})

			It("Should mount timbertruck configmap on master pods", func(ctx context.Context) {
				masterLabeller := generator.GetComponentLabeller(consts.MasterType, "")
				configMapName := masterLabeller.GetSidecarConfigMapName(consts.TimbertruckContainerName)
				// Per-component file name so config overrides can target this component (see timbertruckConfigFileName).
				configFileName := masterLabeller.GetFullComponentLabel() + "-timbertruck.yaml"

				By("Checking timbertruck configmap exists with snake_case keys")
				var configMap corev1.ConfigMap
				Expect(k8sClient.Get(ctx, client.ObjectKey{Name: configMapName, Namespace: namespace}, &configMap)).Should(Succeed())
				Expect(configMap.Data).To(HaveKey(configFileName))
				configYaml := configMap.Data[configFileName]
				Expect(configYaml).To(ContainSubstring("work_dir:"))
				Expect(configYaml).To(ContainSubstring("json_logs:"))
				Expect(configYaml).To(ContainSubstring("queue_batch_size:"))
				Expect(configYaml).NotTo(ContainSubstring("WorkDir:"))
				Expect(configYaml).NotTo(ContainSubstring("JsonLogs:"))

				By("Checking master statefulset has timbertruck container with configmap mounted")
				var sts appsv1.StatefulSet
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      masterLabeller.GetServerStatefulSetName(),
					Namespace: namespace,
				}, &sts)).Should(Succeed())

				var ttContainer *corev1.Container
				for i := range sts.Spec.Template.Spec.Containers {
					c := &sts.Spec.Template.Spec.Containers[i]
					if c.Name == consts.TimbertruckContainerName {
						ttContainer = c
						break
					}
				}
				Expect(ttContainer).NotTo(BeNil(), "timbertruck container must be present")
				Expect(ttContainer.Command).To(ContainElement(ContainSubstring(
					"exec /usr/bin/timbertruck_os -config " + consts.ConfigMountPoint + "/" + configFileName)))

				configMounted := false
				for _, m := range ttContainer.VolumeMounts {
					if m.MountPath == consts.ConfigMountPoint {
						configMounted = true
						break
					}
				}
				Expect(configMounted).To(BeTrueBecause("timbertruck container must mount " + consts.ConfigMountPoint))
			})

		}) // update timbertruck

		Context("With timbertruck on http-proxy", Label("timbertruck"), func() {
			BeforeEach(func() {
				// The sidecar image is defined cluster-wide; individual loggers opt in via enableDelivery.
				ytBuilder.WithTimbertruckImage()
				ytsaurus.Spec.HTTPProxies[0].InstanceSpec.Locations = append(
					ytsaurus.Spec.HTTPProxies[0].InstanceSpec.Locations,
					ytv1.LocationSpec{
						LocationType: ytv1.LocationTypeLogs,
						Path:         "/yt/logs",
					},
				)
				ytsaurus.Spec.HTTPProxies[0].InstanceSpec.Volumes = append(
					ytsaurus.Spec.HTTPProxies[0].InstanceSpec.Volumes,
					ytv1.Volume{
						Name: "logs",
						VolumeSource: ytv1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{},
						},
					},
				)
				ytsaurus.Spec.HTTPProxies[0].InstanceSpec.VolumeMounts = append(
					ytsaurus.Spec.HTTPProxies[0].InstanceSpec.VolumeMounts,
					corev1.VolumeMount{
						Name:      "logs",
						MountPath: "/yt/logs",
					},
				)
				ytsaurus.Spec.HTTPProxies[0].InstanceSpec.StructuredLoggers = append(
					ytsaurus.Spec.HTTPProxies[0].InstanceSpec.StructuredLoggers,
					ytv1.StructuredLoggerSpec{
						Category: ptr.To("Access"),
						BaseLoggerSpec: ytv1.BaseLoggerSpec{
							Name:   "access",
							Format: ytv1.LogFormatJson,
						},
						EnableDelivery: ptr.To(true),
					},
				)
			})

			It("Should mount timbertruck configmap on http-proxy pods", func(ctx context.Context) {
				hpLabeller := generator.GetComponentLabeller(consts.HttpProxyType, ytsaurus.Spec.HTTPProxies[0].Role)
				configMapName := hpLabeller.GetSidecarConfigMapName(consts.TimbertruckContainerName)
				// Per-component file name so config overrides can target this component (see timbertruckConfigFileName).
				configFileName := hpLabeller.GetFullComponentLabel() + "-timbertruck.yaml"

				By("Checking timbertruck configmap exists with snake_case keys")
				var configMap corev1.ConfigMap
				Expect(k8sClient.Get(ctx, client.ObjectKey{Name: configMapName, Namespace: namespace}, &configMap)).Should(Succeed())
				Expect(configMap.Data).To(HaveKey(configFileName))
				configYaml := configMap.Data[configFileName]
				Expect(configYaml).To(ContainSubstring("work_dir:"))
				Expect(configYaml).To(ContainSubstring("json_logs:"))
				Expect(configYaml).To(ContainSubstring("queue_batch_size:"))

				By("Checking http-proxy statefulset has timbertruck container with configmap mounted")
				var sts appsv1.StatefulSet
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      hpLabeller.GetServerStatefulSetName(),
					Namespace: namespace,
				}, &sts)).Should(Succeed())

				var ttContainer *corev1.Container
				for i := range sts.Spec.Template.Spec.Containers {
					c := &sts.Spec.Template.Spec.Containers[i]
					if c.Name == consts.TimbertruckContainerName {
						ttContainer = c
						break
					}
				}
				Expect(ttContainer).NotTo(BeNil(), "timbertruck container must be present")
				Expect(ttContainer.Command).To(ContainElement(ContainSubstring(
					"exec /usr/bin/timbertruck_os -config " + consts.ConfigMountPoint + "/" + configFileName)))

				configMounted := false
				for _, m := range ttContainer.VolumeMounts {
					if m.MountPath == consts.ConfigMountPoint {
						configMounted = true
						break
					}
				}
				Expect(configMounted).To(BeTrueBecause("timbertruck container must mount " + consts.ConfigMountPoint))

				By("Checking timbertruck was prepared")
				EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveStatusConditionTrue(consts.ConditionTimbertruckPrepared))
			})

			// NOTE: this exercises that http-proxy delivery survives a full cluster update; it does not
			// change the timbertruck image specifically (the test env has a single valid sidecar image).
			It("Should keep timbertruck delivery after a cluster update", func(ctx context.Context) {
				hpLabeller := generator.GetComponentLabeller(consts.HttpProxyType, ytsaurus.Spec.HTTPProxies[0].Role)

				By("Triggering a cluster update")
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassEverything}}
				updateSpecToTriggerAllComponentUpdate(ytsaurus)
				UpdateObject(ctx, ytsaurus)

				EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveClusterStateUpdating())

				By("Waiting cluster update completes")
				EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateRunning())
				Expect(ytsaurus).Should(HaveStatusConditionTrue(consts.ConditionTimbertruckPrepared))

				By("Checking http-proxy statefulset still carries the timbertruck sidecar")
				var sts appsv1.StatefulSet
				Expect(k8sClient.Get(ctx, client.ObjectKey{
					Name:      hpLabeller.GetServerStatefulSetName(),
					Namespace: namespace,
				}, &sts)).Should(Succeed())

				hasTimbertruck := false
				for i := range sts.Spec.Template.Spec.Containers {
					if sts.Spec.Template.Spec.Containers[i].Name == consts.TimbertruckContainerName {
						hasTimbertruck = true
						break
					}
				}
				Expect(hasTimbertruck).To(BeTrueBecause("timbertruck container must survive a cluster update"))
			})

		}) // update timbertruck http-proxy

	}) // update

	Context("Remote ytsaurus tests", Label("remote"), func() {
		var remoteYtsaurus *ytv1.RemoteYtsaurus
		var remoteNodes client.Object

		BeforeEach(func() {
			remoteYtsaurus = ytBuilder.CreateRemoteYtsaurus()
			objects = append(objects, remoteYtsaurus)
			remoteNodes = nil
		})

		JustBeforeEach(func(ctx context.Context) {
			By("Waiting remote nodes are Running")
			Expect(remoteNodes).ToNot(BeNil())
			// FIXME(khlebnikov): Why timeout is so large?
			EventuallyObject(ctx, remoteNodes, reactionTimeout*2).Should(HaveRemoteNodeReleaseStatusRunning())
			Expect(remoteNodes).To(HaveObservedGeneration())
		})

		Context("With remote exec nodes", Label("exec"), func() {
			BeforeEach(func() {
				ytBuilder.WithBaseComponents()

				By("Adding remote exec nodes")

				// Ensure that no local exec nodes exist, only remote ones (which will be created later).
				ytsaurus.Spec.ExecNodes = nil

				remoteNodes = ytBuilder.CreateRemoteExecNodes()
				remoteComponentNames[consts.ExecNodeType] = []string{remoteNodes.GetName()}
				objects = append(objects, remoteNodes)
			})

			It("Should create ytsaurus with remote exec nodes and execute a job", func(ctx context.Context) {

				By("Running running vanilla operation")
				NewVanillaOperation(ytClient).Run(ctx)

				By("Running sort operation to ensure exec node works")
				op := runAndCheckSortOperation(ytClient)

				result, err := ytClient.ListJobs(ctx, op.ID(), &yt.ListJobsOptions{
					JobState: &yt.JobCompleted,
				})
				Expect(err).ShouldNot(HaveOccurred())
				for _, job := range result.Jobs {
					fmt.Println(job)
				}

				statuses, err := yt.ListAllJobs(ctx, ytClient, op.ID(), &yt.ListJobsOptions{
					JobState: &yt.JobCompleted,
				})
				Expect(err).ShouldNot(HaveOccurred())
				// This is flaking for some reason. Sometimes list of jobs is empty.
				// Disabling it for now.
				// Expect(statuses).Should(Not(BeEmpty()))
				for _, status := range statuses {
					Expect(status.Address).Should(
						ContainSubstring("end-"+remoteNodes.GetName()),
						"actual status: %s", status,
					)
				}
			})

		}) // remote exec

		Context("With remote data nodes", Label("data"), func() {
			BeforeEach(func() {
				By("Adding remote data nodes")
				remoteNodes = ytBuilder.CreateRemoteDataNodes()
				remoteComponentNames[consts.DataNodeType] = []string{remoteNodes.GetName()}
				objects = append(objects, remoteNodes)
			})

			It("Should create ytsaurus with remote data nodes and write to a table", func(ctx context.Context) {

				By("Create a chunk on a remote data node")
				_, errCreateNode := ytClient.CreateNode(ctx, ypath.Path("//tmp/a"), yt.NodeTable, &yt.CreateNodeOptions{})
				Expect(errCreateNode).Should(Succeed())

				Eventually(func(g Gomega) {
					writer, err := ytClient.WriteTable(ctx, ypath.Path("//tmp/a"), nil)
					g.Expect(err).ShouldNot(HaveOccurred())
					g.Expect(writer.Write(testRow{A: "123"})).Should(Succeed())
					g.Expect(writer.Commit()).Should(Succeed())
				}, reactionTimeout, pollInterval).Should(Succeed())
			})

		}) // remote data

		Context("With remote tablet nodes", Label("tablet"), func() {
			BeforeEach(func() {
				// We have to create the minimal YT - with master, discovery servers and data-nodes
				ytBuilder.WithDataNodes()

				By("Adding remote tablet nodes")
				remoteNodes = ytBuilder.CreateRemoteTabletNodes()
				remoteComponentNames[consts.TabletNodeType] = []string{remoteNodes.GetName()}
				objects = append(objects, remoteNodes)
			})

			It("Should create ytsaurus with remote tablet nodes and write to a table", func(ctx context.Context) {

				dynamicTableTest := "//sys/test-tnd-remote"

				type newOperation struct {
					ID       string `yson:"id,key"`
					Status   string `yson:"status"`
					Restarts uint64 `yson:"restarts"`
				}

				newSchema, err := schema.Infer(newOperation{})
				Expect(err).Should(Succeed())

				By("Creating a tablet cell in the default bundle client")
				tabletCellID, errCreateTabletCell := ytClient.CreateObject(ctx, "tablet_cell", &yt.CreateObjectOptions{
					Attributes: map[string]interface{}{
						"tablet_cell_bundle": components.DefaultBundle,
					},
				})
				Expect(errCreateTabletCell).Should(Succeed())
				Eventually(func() bool {
					isTableCellHealthGood, err := components.WaitTabletCellHealth(ctx, ytClient, tabletCellID)
					if err != nil {
						return false
					}
					return isTableCellHealthGood
				}, upgradeTimeout, pollInterval).Should(BeTrueBecause("tablet cell should be in good health"))

				By("Create a dynamic table on a remote tablet node")

				_, errCreateNode := ytClient.CreateNode(ctx, ypath.Path(dynamicTableTest), yt.NodeTable, &yt.CreateNodeOptions{
					Attributes: map[string]interface{}{
						"dynamic": true,
						"schema":  newSchema,
					},
				})
				Expect(errCreateNode).Should(Succeed())

				By("Check that tablet cell bundles are in `good` health")

				Eventually(func() bool {
					notGoodBundles, err := components.GetNotGoodTabletCellBundles(ctx, ytClient)
					if err != nil {
						return false
					}
					return len(notGoodBundles) == 0
				}, upgradeTimeout, pollInterval).Should(BeTrueBecause("all tablet cell bundles should be in good health"))

				By("Mounting the dynamic table")
				errMount := ytClient.MountTable(ctx, ypath.Path(dynamicTableTest), &yt.MountTableOptions{})
				Expect(errMount).Should(Succeed())

				Eventually(func() bool {
					isTableMounted, err := components.WaitTabletStateMounted(ctx, ytClient, ypath.Path(dynamicTableTest))
					if err != nil {
						return false
					}
					return isTableMounted
				}, upgradeTimeout, pollInterval).Should(BeTrueBecause("dynamic table should be in mounted state"))

				By("Inserting a row into dynamic table")
				Eventually(func(g Gomega) {
					var testRow newOperation
					testRow.ID = "1"
					testRow.Status = "Completed"
					testRow.Restarts = 2
					errInsertRows := ytClient.InsertRows(ctx, ypath.Path(dynamicTableTest), []any{&testRow}, nil)
					g.Expect(errInsertRows).ShouldNot(HaveOccurred())
				}, reactionTimeout, pollInterval).Should(Succeed())
			})

		}) // remote tablet

	}) // remote

	DescribeTableSubtree("Integration tests", Label("integration"), func(epoch string) {
		images := testutil.Images[epoch]
		if epoch == "" || images.Core == "" {
			return
		}
		ytVersion := images.YtsaurusVersion.String()

		BeforeEach(func() {
			By("Setting images")
			log.Info("YTsaurus images",
				"coreImage", images.Core,
				"chytImage", images.Chyt,
				"strawberry", images.Strawberry,
				"queryTracker", images.QueryTracker,
			)
			ytBuilder.Images = images
			ytsaurus.Spec.CoreImage = images.Core
		})

		Context("With CRI job environment", Label(ytVersion, "cri"), func() {
			BeforeEach(func() {
				By("Adding exec nodes with a CRI job environment")
				ytBuilder.WithScheduler()
				ytBuilder.WithControllerAgents()
				ytBuilder.WithExecNodes()
				ytBuilder.WithDataNodes()
				ytsaurus.Spec.ExecNodes[0].JobResources.Limits[corev1.ResourceMemory] = resource.MustParse("1Gi")
			})

			getContainerIDs := func(ctx context.Context) map[string]string {
				GinkgoHelper()
				pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, "end-0", metav1.GetOptions{})
				Expect(err).To(Succeed())
				ids := make(map[string]string)
				for _, status := range pod.Status.ContainerStatuses {
					ids[status.Name] = status.ContainerID
				}
				Expect(ids).To(HaveKeyWithValue(consts.YTServerContainerName, Not(BeEmpty())))
				Expect(ids).To(HaveKeyWithValue(consts.JobsContainerName, Not(BeEmpty())))
				return ids
			}

			var initialContainerIDs map[string]string
			JustBeforeEach(func(ctx context.Context) {
				initialContainerIDs = getContainerIDs(ctx)

				By("Exceeding the jobs sidecar memory limit")
				op := NewVanillaOperation(ytClient)
				op.RawSpec = map[string]any{
					"tasks": map[string]any{
						"test": map[string]any{
							// Without a newline, tail buffers the input. Even if isolation breaks,
							// it can consume only 1.25 GiB of input and then exit successfully.
							"command":               "head -c 1280M /dev/zero | tail -n 1 >/dev/null",
							"cpu_limit":             1,
							"memory_limit":          2 << 30, // Above the 1 GiB parent cgroup limit.
							"memory_reserve_factor": 0.0625,  // Reserve 128 MiB for scheduling.
							"job_count":             1,
						},
					},
					"fail_on_job_restart":  true,
					"max_failed_job_count": 1,
				}
				Expect(op.Start(ctx)).To(Succeed())
				op.WaitFinish(ctx)
				Expect(op.GetState()).To(Equal(yt.StateFailed))
				Expect(op.Status.Result).NotTo(BeNil())
				resultErr := op.Status.Result.Error
				Expect(resultErr).To(HaveOccurred())
				// The exec node reports an OOM-killed job proxy as resource_overdraft
				// when the runtime supplies the OOM flag, or as SIGKILL otherwise.
				if resultErr.Attributes["job_abort_reason"] != "resource_overdraft" {
					signal := yterrors.FindErrorCode(resultErr, yterrors.CodeProcessSignal)
					Expect(signal).To(HaveOccurred(), "expected an OOM-related job failure: %v", resultErr)
					Expect(signal.Attributes["signal"]).To(BeNumerically("==", 9))
				}
			})

			checkExecNodeRecovery := func(ctx context.Context) {
				By("Checking that the exec node and its CRI sidecar can run another job without restarting")
				NewVanillaOperation(ytClient).Run(ctx)
				Expect(getContainerIDs(ctx)).To(Equal(initialContainerIDs))
			}

			Context("With containerd", Label("containerd"), func() {
				BeforeEach(func() {
					ytBuilder.WithCRIJobEnvironment()
				})

				It("Verify CRI job environment", checkExecNodeRecovery)

				Context("With nvidia runtime", Label("nvidia"), func() {
					BeforeEach(func() {
						if ytBuilder.Images.YtsaurusVersion.LessThan(version.MustParse("25.2.0")) {
							Skip("Ytsaurus before 25.2 do not support nvidia runtime")
						}
						ytBuilder.WithNvidiaContainerRuntime()
					})
					It("Verify CRI job environment", checkExecNodeRecovery)
				})
			}) // integration cri containerd

			Context("With CRI-O", Label("crio"), func() {

				BeforeEach(func() {
					if ytBuilder.Images.YtsaurusVersion.LessThan(version.MustParse("25.2.0")) {
						Skip("Ytsaurus before 25.2 do not support CRI-O")
					}

					ytBuilder.CRIService = ptr.To(ytv1.CRIServiceCRIO)
					ytBuilder.WithCRIJobEnvironment()

					if os.Getenv("YTSAURUS_CRIO_READY") == "" {
						By("Adding CRI-O install script")

						installCRIOScript := `#!/bin/bash
# Install CRI-O and CRI tools, see https://cri-o.io/
set -eux -o pipefail
: ${K8S_VERSION=v1.36}
: ${CRIO_VERSION=v1.36}
mkdir -p /etc/apt/keyrings
curl -fsSL "https://pkgs.k8s.io/core:/stable:/${K8S_VERSION}/deb/Release.key" -o /etc/apt/keyrings/kubernetes-apt-keyring.asc
curl -fsSL "https://download.opensuse.org/repositories/isv:/cri-o:/stable:/${CRIO_VERSION}/deb/Release.key" -o /etc/apt/keyrings/cri-o-apt-keyring.asc
tee /etc/apt/sources.list.d/kubernetes.list <<EOF
deb [signed-by=/etc/apt/keyrings/kubernetes-apt-keyring.asc] https://pkgs.k8s.io/core:/stable:/${K8S_VERSION}/deb/ /
EOF
tee /etc/apt/sources.list.d/cri-o.list <<EOF
deb [signed-by=/etc/apt/keyrings/cri-o-apt-keyring.asc] https://download.opensuse.org/repositories/isv:/cri-o:/stable:/${CRIO_VERSION}/deb/ /
EOF
sed "s|http://archive.ubuntu.com/ubuntu|http://azure.archive.ubuntu.com/ubuntu|g" -i /etc/apt/sources.list /etc/apt/sources.list.d/*
export DEBIAN_FRONTEND=noninteractive
apt update -q --error-on=any
apt install -y --no-install-recommends cri-tools cri-o
exec "$@"`

						scripts := corev1.ConfigMap{
							ObjectMeta: metav1.ObjectMeta{
								Name: "scripts",
							},
							Data: map[string]string{
								"install-crio.sh": installCRIOScript,
							},
						}

						objects = append(objects, &scripts)
						execNode := &ytsaurus.Spec.ExecNodes[0]
						execNode.Volumes = append(execNode.Volumes, ytv1.Volume{
							Name: "scripts",
							VolumeSource: ytv1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "scripts",
									},
									DefaultMode: ptr.To(int32(0o555)),
								},
							},
						})
						execNode.VolumeMounts = append(execNode.VolumeMounts, corev1.VolumeMount{
							Name:      "scripts",
							MountPath: "/yt/scripts",
							ReadOnly:  true,
						})
						execNode.JobEnvironment.CRI.EntrypointWrapper = []string{
							"tini",
							"--",
							"/yt/scripts/install-crio.sh",
						}
					}
				})

				It("Verify CRI-O job environment", Label("crun"), checkExecNodeRecovery)

				Context("With runc runtime", Label("runc"), func() {
					BeforeEach(func() {
						ytBuilder.WithOverrides()
						overrides := ytBuilder.Overrides
						objects = append(objects, overrides)
						overrides.Data["crio.conf"] = `{"crio" = { "runtime" = { "default_runtime" = "runc" }}}`
					})
					It("Verify CRI-O job environment", checkExecNodeRecovery)
				})

				Context("With nvidia runtime", Label("nvidia"), func() {
					BeforeEach(func() {
						ytBuilder.WithNvidiaContainerRuntime()
					})
					It("Verify CRI-O job environment", checkExecNodeRecovery)
				})

			}) // integration cri crio
		})

		Context("With RPC proxy", Label(ytVersion, "rpc-proxy"), func() {
			BeforeEach(func() {
				ytBuilder.WithRPCProxies()
			})

			It("Rpc proxies should require authentication", func(ctx context.Context) {
				// Just in case, so dirty dev environment wouldn't interfere.
				Expect(os.Unsetenv("YT_TOKEN")).Should(Succeed())

				By("Checking RPC proxy without token does not work")
				cli, err := ytrpc.NewClient(&yt.Config{
					Proxy:                 ytProxyAddress,
					RPCProxy:              ytRPCProxyAddress,
					DisableProxyDiscovery: true,
					Logger:                ytLogger,
				})
				Expect(err).Should(Succeed())

				_, err = cli.NodeExists(ctx, ypath.Path("/"), nil)
				Expect(yterrors.ContainsErrorCode(err, yterrors.CodeRPCAuthenticationError)).Should(BeTrueBecause("unauthenticated RPC request should produce CodeRPCAuthenticationError"))

				By("Checking RPC proxy works with token")
				cli = getYtRPCClient(httpClient, ytProxyAddress, ytRPCProxyAddress)
				// Expect(cli.WhoAmI(ctx, nil)).To(HaveField("Login", consts.DefaultAdminLogin))

				_, err = cli.NodeExists(ctx, ypath.Path("/"), nil)
				Expect(err).Should(Succeed())
			})

		}) // integration rpc-proxy

		Context("With host network", Label(ytVersion, "host-network"), func() {

			BeforeEach(func() {
				ytsaurus.Spec.HostNetwork = ptr.To(true)
			})

			It("Sensors should be annotated with host", func(ctx context.Context) {
				var primaryMasters []string
				Expect(ytClient.ListNode(ctx, ypath.Path("//sys/primary_masters"), &primaryMasters, nil)).Should(Succeed())
				Expect(primaryMasters).Should(Not(BeEmpty()))

				masterAddress := primaryMasters[0]

				monitoringPort := 0
				Expect(ytClient.GetNode(ctx, ypath.Path(fmt.Sprintf("//sys/primary_masters/%v/orchid/config/monitoring_port", masterAddress)), &monitoringPort, nil)).Should(Succeed())

				msPod := getMasterPod(testutil.MasterPodName, namespace)
				log.Info("Pod", "ip", msPod.Status.PodIP)

				rsp, err := http.Get(fmt.Sprintf(
					"http://%v:%v/solomon/all",
					msPod.Status.PodIP,
					monitoringPort))
				Expect(err).Should(Succeed())
				Expect(rsp.StatusCode).Should(Equal(http.StatusOK))

				body, err := io.ReadAll(rsp.Body)
				Expect(err).Should(Succeed())

				Expect(json.Valid(body)).Should(BeTrueBecause("monitoring response body should be valid JSON"))

				var parsedBody map[string]any
				Expect(json.Unmarshal(body, &parsedBody)).Should(Succeed())

				sensors, ok := parsedBody["sensors"].([]any)
				Expect(ok).Should(BeTrueBecause("parsed body should contain sensors as []any"))
				Expect(sensors).ShouldNot(BeEmpty())

				sensor, ok := sensors[0].(map[string]any)
				Expect(ok).Should(BeTrueBecause("sensor should be a map[string]any"))
				Expect("labels").Should(BeKeyOf(sensor))

				labels, ok := sensor["labels"].(map[string]any)
				Expect(ok).Should(BeTrueBecause("sensor labels should be a map[string]any"))
				Expect("host").Should(BeKeyOf(labels))
				Expect("pod").Should(BeKeyOf(labels))
				// We don not check the actual value, since it is something weird in our testing setup.
				Expect(labels["host"]).ShouldNot(BeEmpty())
				Expect(labels["pod"]).Should(Equal("ms-0"))
				log.Info("Result", "host", labels["host"], "pod", labels["pod"])
			})

		}) // integration host-network

		Context("With YQL", Label(ytVersion, "yql"), func() {

			BeforeEach(func() {
				By("Adding base components and rpc-proxy")
				ytBuilder.WithBaseComponents()
				ytBuilder.WithRPCProxies()

				By("Adding query-tracker and yql-agent")
				ytBuilder.WithQueryTracker()
				ytBuilder.WithYqlAgent()
				ytBuilder.WithoutYqlUdf()
				// FIXME(khlebnikov): DQ is still broken.
				// ytBuilder.WithYqlAgentDQ()
			})

			It("Checking YQL", func(ctx context.Context) {
				// Some queries are executed in JustBeforeEach.
			})

		}) // integration yql

		Context("With CHYT", Label(ytVersion, "chyt"), func() {

			BeforeEach(func() {
				By("Adding strawberry")
				ytBuilder.WithBaseComponents()
				ytBuilder.WithStrawberryController()

				By("Adding CHYT instance")
				chyt := ytBuilder.CreateChyt()
				objects = append(objects, chyt)
			})

			It("Checks ClickHouse", func(ctx context.Context) {
				By("Checking strawberry address in ui_config is a fully-qualified service name")
				strawberryLabeller := generator.GetComponentLabeller(consts.StrawberryControllerType, "")
				expectedBaseURL := fmt.Sprintf("http://strawberry.%s.svc.%s:%d",
					strawberryLabeller.GetNamespace(),
					strawberryLabeller.GetClusterDomain(),
					consts.StrawberryHTTPAPIPort)
				var chytControllerBaseURL string
				Expect(ytClient.GetNode(ctx, ypath.Path("//sys/@ui_config/chyt_controller_base_url"), &chytControllerBaseURL, nil)).To(Succeed())
				Expect(chytControllerBaseURL).To(Equal(expectedBaseURL))

				By("Creating table")
				Expect(queryClickHouse(ctx, httpClient, ytProxyAddress,
					"CREATE TABLE `//tmp/chyt_test` ENGINE = YtTable() AS SELECT 1",
				)).To(Equal(""))
			})

		}) // integration chyt

		Context("With Bus RPC TLS", Label(ytVersion, "tls"), func() {
			var nativeServerCert, nativeClientCert *certv1.Certificate

			BeforeEach(func() {
				if images.Core == "" || images.Chyt == "" || images.Strawberry == "" || images.QueryTracker == "" {
					Skip("One of required images is not specified")
				}

				By("Adding native transport TLS certificates")
				nativeServerCert = certBuilder.BuildCertificate(ytsaurus.Name+"-server", []string{
					ytsaurus.Name,
				})
				nativeClientCert = certBuilder.BuildCertificate(ytsaurus.Name+"-client", []string{
					ytsaurus.Name,
				})
				objects = append(objects,
					nativeServerCert,
					nativeClientCert,
				)

				if images.YtsaurusVersion.GreaterThanEqual(version.MustParse("25.3.0")) {
					By("Enabling RPC proxy public address")
					ytsaurus.Spec.ClusterFeatures.RPCProxyHavePublicAddress = true
				}

				if images.YtsaurusVersion.GreaterThanEqual(version.MustParse("25.2.0")) {
					By("Activating mutual TLS interconnect")
					ytBuilder.WithNativeTransportTLS(nativeServerCert.Name, nativeClientCert.Name)
				} else {
					By("Activating TLS-only interconnect")
					ytBuilder.WithNativeTransportTLS(nativeServerCert.Name, "")
				}

				By("Adding all components")
				ytBuilder.WithBaseComponents()
				ytBuilder.WithRPCProxies()

				// FIXME(khlebnikov): Bus mTLS in query-tracker is still broken somewhere.
				if images.QueryTrackerVersion.GreaterThan(version.MustParse("0.1.2")) {
					By("Adding query-tracker and yql-agent")
					ytBuilder.WithQueryTracker()
					ytBuilder.WithYqlAgent()
					ytBuilder.WithoutYqlUdf()
					// FIXME(khlebnikov): YQL DQ is still broken for HTTPS-only.
					// ytBuilder.WithYqlAgentDQ()
				} else {
					By("Skipping query-tracker and yql-agent")
				}

				ytBuilder.WithStrawberryController()

				// FIXME(khlebnikov): Workaround for bug in strawberry controller logging.
				ytsaurus.Spec.StrawberryController.LogToStderr = true

				withHTTPSProxy(true)

				withRPCTLSProxy()

				By("Adding CHYT instance")
				chyt := ytBuilder.CreateChyt()
				chyt.Spec.Image = images.Chyt
				objects = append(objects, chyt)
			})

			JustAfterEach(func(ctx context.Context) {
				// TODO(khlebnikov): Ping component pairs.
				// TODO(khlebnikov): Poke CHYT servers orchid.
				By("Checking connections between cluster components")
				clusterComponents, err := ListClusterComponents(ctx, ytClient)
				Expect(err).To(Succeed())
				for _, component := range clusterComponents {
					// NOTE: This triggers connection between master and instance to fetch orchid.
					conns, err := component.GetBusConnections(ctx)
					Expect(err).To(Succeed())
					log.Info("Bus connections", "type", component.Type, "node", component.Address, "count", len(conns))
					for connID, conn := range conns {
						if !conn.Encrypted && component.Type == consts.RpcProxyType {
							continue
						}
						Expect(conn.Encrypted).To(BeTrueBecause("connection %q between %q and %q band %q should be encrypted", connID, component.Address, conn.Address, conn.MultiplexingBand))
					}
				}
			})

			It("Verify that mTLS is active", func(ctx context.Context) {
				By("Getting CHYT operation id")
				clickHouseID, err := queryClickHouseID(ctx, httpClient, ytProxyAddress)
				Expect(err).To(Succeed())

				By("Creating table //tmp/chyt_test")
				Expect(queryClickHouse(ctx, httpClient, ytProxyAddress,
					"CREATE TABLE `//tmp/chyt_test` ENGINE = YtTable() AS SELECT 1",
				)).To(Equal(""))

				By("Reissuing RPC TLS certificates", func() {
					reissueCertificate(ctx, nativeServerCert)
					reissueCertificate(ctx, nativeClientCert)
				})

				// Restart http proxy to drop bus connection cache
				// TODO(khlebnikov): Add better management to orchid.
				By("Restarting http proxy", func() {
					podName := fmt.Sprintf("%s-%d", generator.GetComponentLabeller(consts.HttpProxyType, "").GetServerStatefulSetName(), 0)
					restartPod(ctx, namespace, podName)
				})

				By("Waiting http proxy", func() {
					Eventually(func(ctx context.Context) (bool, error) {
						return ytClient.NodeExists(ctx, ypath.Path("/"), nil)
					}, bootstrapTimeout, pollInterval, ctx).MustPassRepeatedly(5).Should(BeTrueBecause("root node should exist via HTTP proxy after certificate reissue"))
				})

				// FIXME(khlebnikov): Workaround for DNS issues inside cluster.
				By("Waiting cluster components", func() {
					components, err := ListClusterComponents(ctx, ytClient)
					Expect(err).To(Succeed())
					for _, component := range components {
						Eventually(component.GetBusService, bootstrapTimeout, pollInterval, ctx).ShouldNot(HaveField("Name", ""))
					}
				})

				By("Waiting for chyt operation restart by strawberry")
				Eventually(ctx, queryClickHouseID, chytBootstrapTimeout).WithArguments(httpClient, ytProxyAddress).ToNot(Equal(clickHouseID))

				By("Waiting CHYT readiness")
				Eventually(ctx, queryClickHouse, chytBootstrapTimeout, pollInterval).WithArguments(
					httpClient, ytProxyAddress, "SELECT 1",
				).MustPassRepeatedly(3).Should(Equal("1\n"))

				By("Checking table //tmp/chyt_test")
				Expect(queryClickHouse(ctx, httpClient, ytProxyAddress,
					"SELECT * FROM `//tmp/chyt_test`;",
				)).To(Equal("1\n"))
			})
		}) // integration tls

		Context("With secondary cells", Label(ytVersion, "multicell"), func() {

			BeforeEach(func() {
				brokenVersions, err := version.ParseConstraints("~24.2")
				Expect(err).To(Succeed())
				if brokenVersions.Check(&images.YtsaurusVersion) {
					Skip(fmt.Sprintf("YTsaurus version %v does not support multicell", images.YtsaurusVersion.Original()))
				}

				By("Adding data nodes")
				ytBuilder.WithDataNodes()
			})

			Context("Create cluster with secondary master", Label("initialization"), func() {

				BeforeEach(func() {
					By("Setting 3 replicas for each master cell")
					ytsaurus.Spec.PrimaryMasters.InstanceCount = 3

					By("Adding two secondary master cells")
					ytBuilder.WithSecondaryMaster()
					ytBuilder.WithSecondaryMaster()

					// Give role chunk host to all master cells.
					ytsaurus.Spec.PrimaryMasters.Roles = ptr.To(ytv1.GetMasterCellRoles(nil, true, false))
				})

				It("Verifies master cells", Label(epoch), Label(images.YtsaurusVersion.String()), func(ctx context.Context) {
					By("Checking chunk server for primary master cells")
					checkMasterCellChunkServer(ctx, ytClient, ytsaurus.Spec.PrimaryMasters.CellTag)

					By("Checking chunk server for secondary master cells")
					checkMasterCellChunkServer(ctx, ytClient, ytsaurus.Spec.SecondaryMasters[0].CellTag)
					checkMasterCellChunkServer(ctx, ytClient, ytsaurus.Spec.SecondaryMasters[1].CellTag)
					// TODO: Check cypress portals.
				})

			}) // integration multicell initialization

			Context("Extending cluster with secondary master", Label("maintenance"), func() {
				BeforeEach(func(ctx context.Context) {
					By("Setting 3 replicas for each master cell")
					ytsaurus.Spec.PrimaryMasters.InstanceCount = 3
				})

				It("Verifies master cells", Label(epoch), Label(images.YtsaurusVersion.String()), func(ctx context.Context) {
					podsBeforeMaintenance := getComponentPods(ctx, namespace)

					By("Starting cluster maintenance")
					ytsaurus.Spec.ClusterMaintenance = &ytv1.ClusterMaintenance{
						Shutdown: ytv1.ClusterShutdownExceptMasters,
					}
					UpdateObject(ctx, ytsaurus)

					By("Waiting cluster state maintenance")
					EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterState(ytv1.ClusterStateMaintenance))
					Expect(getComponentPods(ctx, namespace)).To(HaveEach(HaveField("Labels", Or(
						HaveKeyWithValue("app.kubernetes.io/name", "yt-image-heater"),
						HaveKeyWithValue("app.kubernetes.io/component", "yt-master"),
					))))

					By("Allowing update everything")
					ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassEverything}}
					By("Keeping primary master default roles")
					ytsaurus.Spec.PrimaryMasters.Roles = ptr.To(ytv1.GetMasterCellRoles(nil, true, false))
					By("Adding secondary master cell with default roles")
					cell := ytBuilder.WithSecondaryMaster()
					cell.InstanceCount = 0
					By("Adding secondary master cell with empty roles")
					cell = ytBuilder.WithSecondaryMaster()
					cell.InstanceCount = 0
					cell.Roles = ptr.To([]ytv1.MasterCellRole{})

					By("Initiating update")
					UpdateObject(ctx, ytsaurus)

					By("Waiting cluster state maintenance")
					EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(And(
						HaveObservedGeneration(),
						HaveClusterState(ytv1.ClusterStateMaintenance),
					))
					Expect(ytsaurus.Status.UpdateStatus.MasterCellsMaintenance).To(ConsistOf([]ytv1.MasterCellMaintenanceInfo{
						{CellTag: 2, Unregistered: true},
						{CellTag: 3, Unregistered: true},
					}))

					By("Adding secondary cell instances")
					ytsaurus.Spec.SecondaryMasters[0].InstanceCount = 3
					ytsaurus.Spec.SecondaryMasters[1].InstanceCount = 3

					By("Initiating update")
					UpdateObject(ctx, ytsaurus)

					By("Waiting cluster state maintenance")
					EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(And(
						HaveObservedGeneration(),
						HaveClusterState(ytv1.ClusterStateMaintenance),
					))
					Expect(ytsaurus.Status.UpdateStatus.MasterCellsMaintenance).To(BeEmpty())

					Expect(getComponentPods(ctx, namespace)).To(HaveEach(HaveField("Labels", Or(
						HaveKeyWithValue("app.kubernetes.io/name", "yt-image-heater"),
						HaveKeyWithValue("app.kubernetes.io/component", "yt-master"),
						HaveKeyWithValue("app.kubernetes.io/component", "yt-master-2"),
						HaveKeyWithValue("app.kubernetes.io/component", "yt-master-3"),
					))))

					By("Ending cluster maintenance")
					ytsaurus.Spec.ClusterMaintenance = nil
					UpdateObject(ctx, ytsaurus)

					By("Waiting cluster state running")
					EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateRunning())

					podsAfterMantenance := getComponentPods(ctx, namespace)

					pods := getChangedPods(podsBeforeMaintenance, podsAfterMantenance)
					Expect(pods.Heated).To(BeEmpty(), "heated")
					Expect(pods.Created).To(ConsistOf("ms-2-0", "ms-2-1", "ms-2-2", "ms-3-0", "ms-3-1", "ms-3-2"), "created")
					Expect(pods.Deleted).To(BeEmpty(), "deleted")
					Expect(pods.Updated).To(ConsistOf("ms-0", "ms-1", "ms-2", "hp-0", "dnd-0", "dnd-1", "dnd-2", "ds-0"), "updated")

					By("Checking primary cell")
					checkMasterCellChunkServer(ctx, ytClient, ytsaurus.Spec.PrimaryMasters.CellTag)
					By("Checking secondary cell")
					checkMasterCellChunkServer(ctx, ytClient, ytsaurus.Spec.SecondaryMasters[0].CellTag)

					By("Starting cluster maintenance to check master cell roles assignation")
					ytsaurus.Spec.ClusterMaintenance = &ytv1.ClusterMaintenance{
						Shutdown: ytv1.ClusterShutdownExceptMasters,
					}
					UpdateObject(ctx, ytsaurus)
					By("Waiting cluster state maintenance")
					EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(And(
						HaveObservedGeneration(),
						HaveClusterState(ytv1.ClusterStateMaintenance),
					))

					By("Assigning roles to third cell")
					ytsaurus.Spec.ClusterMaintenance.AssignMasterCellsRoles = true
					ytsaurus.Spec.SecondaryMasters[1].Roles = ytsaurus.Spec.SecondaryMasters[0].Roles
					UpdateObject(ctx, ytsaurus)
					By("Waiting cluster state maintenance")
					EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(And(
						HaveObservedGeneration(),
						HaveClusterState(ytv1.ClusterStateMaintenance),
					))

					By("Ending cluster maintenance")
					ytsaurus.Spec.ClusterMaintenance = nil
					UpdateObject(ctx, ytsaurus)

					By("Waiting cluster state running")
					EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateRunning())

					By("Checking third cell")
					checkMasterCellChunkServer(ctx, ytClient, ytsaurus.Spec.SecondaryMasters[1].CellTag)
				})

			}) // integration multicell maintenance

		}) // integration multicell

	},
		Entry("YTsaurus PAST", Label("PAST"), testutil.YtsaurusPastVersion),
		Entry("YTsaurus PREV", Label("PREV"), testutil.YtsaurusPrevVersion),
		Entry("YTsaurus CURR", Label("CURR"), testutil.YtsaurusCurrVersion),
		Entry("YTsaurus NEXT", Label("NEXT"), testutil.YtsaurusNextVersion),
		Entry("YTsaurus LATE", Label("LATE"), testutil.YtsaurusLateVersion),
	) // integration

	// FIXME(khlebnikov): Refactor this - update just one component.
	Context("update plan strategy testing", Label("update", "plan", "strategy"), func() {
		var podsBeforeUpdate map[string]corev1.Pod

		withQueryTrackerAndYQLAgent := func() {
			ytBuilder.WithQueryTracker()
			ytBuilder.WithYqlAgent()
			// Streaming::Process scans up to RLIMIT_NOFILE before exec. Kind can inherit a limit over one billion.
			ytsaurus.Spec.YQLAgents.EntrypointWrapper = []string{"prlimit", "--nofile=4096:", "--"}
		}

		BeforeEach(func() {
			By("Adding base components")
			ytBuilder.WithBaseComponents()
		})

		JustBeforeEach(func(ctx context.Context) {
			By("Getting pods before actions")
			podsBeforeUpdate = getComponentPods(ctx, namespace)
		})

		Context("rolling HTTP proxies and bulk YQL agents", Label("rollingupdate", "bulk"), func() {
			BeforeEach(func() {
				withQueryTrackerAndYQLAgent()
				ytsaurus.Spec.HTTPProxies[0].InstanceCount = 2
				ytsaurus.Spec.HTTPProxies[0].MinReadyInstanceCount = ptr.To(int32(1))
			})

			It("recreates bulk YQL agents while the default HTTP proxy rollout is held open", func(ctx context.Context) {
				By("Changing both components' static logging configurations in one update")
				hp := &ytsaurus.Spec.HTTPProxies[0]
				hp.Loggers[0].MinLogLevel = ytv1.LogLevelWarning
				// New proxy pods cannot start until this ConfigMap exists. The old replica
				// continues serving the YT client while YQL completes its bulk update.
				const gate = "hold-proxy-rollout"
				hp.Volumes = append(hp.Volumes, ytv1.Volume{
					Name: gate, VolumeSource: ytv1.VolumeSource{
						ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: gate}},
					},
				})
				hp.VolumeMounts = append(hp.VolumeMounts, corev1.VolumeMount{Name: gate, MountPath: "/tmp/hold-proxy-rollout"})
				ytsaurus.Spec.YQLAgents.Loggers[0].MinLogLevel = ytv1.LogLevelWarning
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{
					{
						Component: ytv1.Component{Type: consts.HttpProxyType},
						Strategy: &ytv1.ComponentUpdateStrategy{
							RollingUpdate: &ytv1.ComponentRollingUpdateMode{},
							RunPreChecks:  ptr.To(true),
						},
					},
					{
						Component: ytv1.Component{Type: consts.YqlAgentType},
						Strategy:  &ytv1.ComponentUpdateStrategy{RunPreChecks: ptr.To(true)},
					},
				}
				UpdateObject(ctx, ytsaurus)

				By("Waiting for YQL to pass its precheck and remove its old pods")
				yqlAgent := generator.GetComponentLabeller(consts.YqlAgentType, "")
				EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(And(
					HaveClusterUpdatingComponents(consts.HttpProxyType, consts.YqlAgentType),
					HaveUpdateStatusConditionTrue(yqlAgent.GetReadyCondition()),
					HaveUpdateStatusConditionTrue(yqlAgent.GetPodsRemovedCondition()),
				))

				By("Checking that the new YQL pod is serving before the proxy rollout is released")
				yql := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "yqla"}}
				Eventually(ctx, func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(yql), yql)).To(Succeed())
					g.Expect(yql.Spec.Replicas).To(HaveValue(Equal(int32(1))))
					g.Expect(yql.Status.ObservedGeneration).To(Equal(yql.Generation))
					g.Expect(yql.Status.AvailableReplicas).To(Equal(int32(1)))
					g.Expect(yql.Status.UpdatedReplicas).To(Equal(int32(1)))
					var pod corev1.Pod
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "yqla-0"}, &pod)).To(Succeed())
					g.Expect(pod.UID).NotTo(Equal(podsBeforeUpdate["yqla-0"].UID))
				}, upgradeTimeout, pollInterval).Should(Succeed())
				proxy := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "hp"}}
				EventuallyObject(ctx, proxy, reactionTimeout).Should(And(
					HaveField("Status.UpdatedReplicas", int32(1)),
					HaveField("Status.AvailableReplicas", int32(1)),
				))
				CurrentlyObject(ctx, ytsaurus).Should(HaveClusterStateUpdating())

				By("Allowing the new proxy pods to start")
				Expect(k8sClient.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: gate}})).To(Succeed())

				By("Waiting for both components to finish updating")
				EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateRunning())
				pods := getChangedPods(podsBeforeUpdate, getComponentPods(ctx, namespace))
				Expect(pods.Updated).To(ConsistOf("hp-0", "hp-1", "yqla-0"))
			})
		})

		Context("OnDelete scheduler and bulk query tracker", Label("ondelete", "bulk"), func() {
			BeforeEach(func() {
				ytBuilder.WithQueryTracker()
			})

			It("completes the query tracker state job while the scheduler waits for manual deletion", func(ctx context.Context) {
				qt := generator.GetComponentLabeller(consts.QueryTrackerType, "")
				sch := generator.GetComponentLabeller(consts.SchedulerType, "")
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: qt.GetInitJobName("qt-state")}}
				CurrentlyObject(ctx, job).Should(HaveField("Status.Succeeded", int32(1)))
				bootstrapJobUID := job.UID
				oldScheduler := podsBeforeUpdate["sch-0"]

				By("Starting both group updates in one generation")
				ytsaurus.Spec.QueryTrackers.Loggers[0].MinLogLevel = ytv1.LogLevelWarning
				ytsaurus.Spec.Schedulers.Loggers[0].MinLogLevel = ytv1.LogLevelWarning
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{
					{
						Component: ytv1.Component{Type: consts.QueryTrackerType},
						Strategy:  &ytv1.ComponentUpdateStrategy{RunPreChecks: ptr.To(true)},
					},
					{
						Component: ytv1.Component{Type: consts.SchedulerType},
						Strategy:  &ytv1.ComponentUpdateStrategy{OnDelete: &ytv1.ComponentOnDeleteUpdateMode{}},
					},
				}
				UpdateObject(ctx, ytsaurus)

				By("Waiting for the new query tracker state job to complete while the scheduler is held")
				EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(And(
					HaveClusterUpdatingComponents(consts.SchedulerType, consts.QueryTrackerType),
					HaveUpdateStatusConditionTrue(sch.GetWaitingOnDeleteUpdateCondition()),
					HaveUpdateStatusConditionTrue(qt.GetPodsRemovedCondition()),
					HaveUpdateStatusConditionTrue(consts.ConditionQTStateUpdated),
				))
				CurrentlyObject(ctx, job).Should(And(
					HaveField("UID", Not(Equal(bootstrapJobUID))),
					HaveField("Status.Succeeded", int32(1)),
				))
				updatedJobUID := job.UID
				replacement := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "qt-0"}}
				CurrentlyObject(ctx, replacement).Should(HaveField("UID", Not(Equal(podsBeforeUpdate["qt-0"].UID))))
				Expect(replacement.Labels[appsv1.StatefulSetRevisionLabel]).NotTo(Equal(podsBeforeUpdate["qt-0"].Labels[appsv1.StatefulSetRevisionLabel]))
				scheduler := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: oldScheduler.Name}}
				CurrentlyObject(ctx, scheduler).Should(HaveField("UID", oldScheduler.UID))
				Expect(scheduler.Labels[appsv1.StatefulSetRevisionLabel]).To(Equal(oldScheduler.Labels[appsv1.StatefulSetRevisionLabel]))

				By("Releasing the scheduler and verifying the state job is not repeated")
				Expect(k8sClient.Delete(ctx, scheduler)).To(Succeed())
				EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateRunning())
				CurrentlyObject(ctx, job).Should(HaveField("UID", updatedJobUID))
			})
		})

		Context("OnDelete RPC proxy and bulk components with update jobs", Label("ondelete", "bulk"), func() {
			BeforeEach(func() {
				ytBuilder.WithRPCProxies()
				withQueryTrackerAndYQLAgent()
				ytBuilder.WithQueueAgent()
			})

			It("completes component state jobs while the RPC proxy waits for manual deletion", func(ctx context.Context) {
				groups := []struct {
					component consts.ComponentType
					spec      *ytv1.InstanceSpec
					job       string
					condition string
				}{
					{consts.SchedulerType, &ytsaurus.Spec.Schedulers.InstanceSpec, "op-archive", string(ytv1.UpdateStateWaitingForOpArchiveUpdate) + consts.ConditionUpdateStateComplete},
					{consts.QueryTrackerType, &ytsaurus.Spec.QueryTrackers.InstanceSpec, "qt-state", consts.ConditionQTStateUpdated},
					{consts.QueueAgentType, &ytsaurus.Spec.QueueAgents.InstanceSpec, "qa-state", consts.ConditionQAStateUpdated},
					{consts.YqlAgentType, &ytsaurus.Spec.YQLAgents.InstanceSpec, "yql-agent-environment", string(ytv1.UpdateStateWaitingForYqlaUpdate) + consts.ConditionUpdateStateComplete},
				}
				jobUIDs := make(map[*batchv1.Job]types.UID)
				oldProxy := podsBeforeUpdate["rp-0"]

				By("Starting the four bulk updates and the OnDelete RPC proxy update together")
				ytsaurus.Spec.RPCProxies[0].Loggers[0].MinLogLevel = ytv1.LogLevelWarning
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{
					Component: ytv1.Component{Type: consts.RpcProxyType},
					Strategy:  &ytv1.ComponentUpdateStrategy{OnDelete: &ytv1.ComponentOnDeleteUpdateMode{}},
				}}
				for _, group := range groups {
					labeller := generator.GetComponentLabeller(group.component, "")
					job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: labeller.GetInitJobName(group.job)}}
					CurrentlyObject(ctx, job).Should(HaveField("Status.Succeeded", int32(1)))
					jobUIDs[job] = job.UID
					group.spec.Loggers[0].MinLogLevel = ytv1.LogLevelWarning
					ytsaurus.Spec.UpdatePlan = append(ytsaurus.Spec.UpdatePlan, ytv1.ComponentUpdateSelector{
						Component: ytv1.Component{Type: group.component},
						Strategy:  &ytv1.ComponentUpdateStrategy{RunPreChecks: ptr.To(true)},
					})
				}
				UpdateObject(ctx, ytsaurus)

				By("Checking that every group completed its own new job before releasing the RPC proxy")
				rpcProxy := generator.GetComponentLabeller(consts.RpcProxyType, "")
				for _, group := range groups {
					EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(And(
						HaveClusterStateUpdating(),
						HaveUpdateStatusConditionTrue(rpcProxy.GetWaitingOnDeleteUpdateCondition()),
						HaveUpdateStatusConditionTrue(group.condition),
					))
				}
				EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveField(
					"Status.UpdateStatus.UpdatingComponentsSummary", MatchRegexp(`^\{rp \(waiting [^)]+\)\}$`),
				))
				for job, bootstrapUID := range jobUIDs {
					CurrentlyObject(ctx, job).Should(And(
						HaveField("UID", Not(Equal(bootstrapUID))),
						HaveField("Status.Succeeded", int32(1)),
					))
					jobUIDs[job] = job.UID
				}
				proxy := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: oldProxy.Name}}
				CurrentlyObject(ctx, proxy).Should(HaveField("UID", oldProxy.UID))
				Expect(proxy.Labels[appsv1.StatefulSetRevisionLabel]).To(Equal(oldProxy.Labels[appsv1.StatefulSetRevisionLabel]))

				By("Releasing the RPC proxy and checking that the jobs ran only once")
				Expect(k8sClient.Delete(ctx, proxy)).To(Succeed())
				EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateRunning())
				for job, updateUID := range jobUIDs {
					CurrentlyObject(ctx, job).Should(HaveField("UID", updateUID))
				}
			})
		})

		DescribeTableSubtree("bulk strategy", Label("bulk"),
			func(componentType consts.ComponentType, stsName string) {
				BeforeEach(func() {

					switch componentType {
					case consts.QueryTrackerType:
						ytBuilder.WithQueryTracker()
						ytsaurus.Spec.QueryTrackers = &ytv1.QueryTrackerSpec{
							InstanceSpec: ytv1.InstanceSpec{
								Image:         ptr.To(testutil.PrevImages.QueryTracker),
								InstanceCount: 3,
							},
						}
					case consts.MasterType:
						ytsaurus.Spec.PrimaryMasters.InstanceCount = 3
					case consts.ControllerAgentType:
						ytsaurus.Spec.ControllerAgents.InstanceCount = 3
					case consts.DiscoveryType:
						ytsaurus.Spec.Discovery.InstanceCount = 3
					case consts.HttpProxyType:
						ytsaurus.Spec.HTTPProxies[0].InstanceCount = 3
					case consts.ExecNodeType:
						ytsaurus.Spec.ExecNodes[0].InstanceCount = 3
					}
					ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{
						{
							Component: ytv1.Component{Type: componentType},
							Strategy: &ytv1.ComponentUpdateStrategy{
								RunPreChecks: ptr.To(true),
							},
						},
					}
				})
				It("Should update "+stsName+" in bulkUpdate mode and have Running state", func(ctx context.Context) {

					By("Trigger " + stsName + " update")
					switch componentType {
					case consts.QueryTrackerType:
						ytsaurus.Spec.QueryTrackers.Image = ptr.To(testutil.CurrImages.QueryTracker)
						updateSpecToTriggerAllComponentUpdate(ytsaurus)
					default:
						updateSpecToTriggerAllComponentUpdate(ytsaurus)
					}

					UpdateObject(ctx, ytsaurus)
					EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveObservedGeneration())

					By("Waiting cluster update completes")
					EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateUpdateBlocked())

					By("Fetching updated StatefulSet revision")
					sts := appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: stsName}}
					EventuallyObject(ctx, &sts, reactionTimeout).Should(WithTransform(
						func(current *appsv1.StatefulSet) string {
							return current.Status.UpdateRevision
						},
						Not(BeEmpty()),
					))
					updateRevision := sts.Status.UpdateRevision

					By("Waiting for pods to move to the new revision")
					Eventually(func() bool {
						podsNow := getComponentPods(ctx, namespace)
						for name, pod := range podsNow {
							if strings.HasPrefix(name, stsName+"-") {
								if pod.Labels[appsv1.StatefulSetRevisionLabel] != updateRevision {
									return false
								}
							}
						}
						return true
					}, upgradeTimeout, pollInterval).Should(BeTrueBecause("all %s pods should be on the new revision %s", stsName, updateRevision))

					checkClusterHealth(ctx, ytClient)
					checkChunkLocations(ytClient)
				})
			},
			Entry("update query tracker", Label(consts.GetStatefulSetPrefix(consts.QueryTrackerType)), consts.QueryTrackerType, consts.GetStatefulSetPrefix(consts.QueryTrackerType)),
			Entry("update master", Label(consts.GetStatefulSetPrefix(consts.MasterType)), consts.MasterType, consts.GetStatefulSetPrefix(consts.MasterType)),
			Entry("update controller-agent", Label(consts.GetStatefulSetPrefix(consts.ControllerAgentType)), consts.ControllerAgentType, consts.GetStatefulSetPrefix(consts.ControllerAgentType)),
			Entry("update discovery", Label(consts.GetStatefulSetPrefix(consts.DiscoveryType)), consts.DiscoveryType, consts.GetStatefulSetPrefix(consts.DiscoveryType)),
			Entry("update http-proxy", Label(consts.GetStatefulSetPrefix(consts.HttpProxyType)), consts.HttpProxyType, consts.GetStatefulSetPrefix(consts.HttpProxyType)),
			Entry("update end-node", Label(consts.GetStatefulSetPrefix(consts.ExecNodeType)), consts.ExecNodeType, consts.GetStatefulSetPrefix(consts.ExecNodeType)),
			Entry("update tnd-node", Label(consts.GetStatefulSetPrefix(consts.TabletNodeType)), consts.TabletNodeType, consts.GetStatefulSetPrefix(consts.TabletNodeType)),
			Entry("update dnd-node", Label(consts.GetStatefulSetPrefix(consts.DataNodeType)), consts.DataNodeType, consts.GetStatefulSetPrefix(consts.DataNodeType)),
		)

		DescribeTableSubtree("on-delete strategy", Label("ondelete"),
			func(componentType consts.ComponentType, stsName string) {
				BeforeEach(func() {
					switch componentType {
					case consts.SchedulerType:
						ytsaurus.Spec.Schedulers = &ytv1.SchedulersSpec{
							InstanceSpec: ytv1.InstanceSpec{
								Image:         ptr.To(testutil.PrevImages.Core),
								InstanceCount: 3,
							},
						}
					case consts.MasterType:
						ytsaurus.Spec.PrimaryMasters.InstanceCount = 3
					case consts.MasterCacheType:
						ytsaurus.Spec.MasterCaches.InstanceCount = 3
					case consts.RpcProxyType:
						ytBuilder.WithRPCProxies()
						ytsaurus.Spec.RPCProxies[0].InstanceCount = 3
					}
					ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{
						{
							Component: ytv1.Component{Type: componentType},
							Strategy: &ytv1.ComponentUpdateStrategy{
								OnDelete:     &ytv1.ComponentOnDeleteUpdateMode{},
								RunPreChecks: ptr.To(true),
							},
						},
					}
				})
				It("should update "+stsName+" with OnDelete strategy and have cluster Running state", func(ctx context.Context) {

					By("Trigger " + stsName + " update")
					switch componentType {
					case consts.SchedulerType:
						ytsaurus.Spec.Schedulers.Image = ptr.To(testutil.CurrImages.Core)
						updateSpecToTriggerAllComponentUpdate(ytsaurus)
					default:
						updateSpecToTriggerAllComponentUpdate(ytsaurus)
					}

					UpdateObject(ctx, ytsaurus)
					EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveObservedGeneration())

					By("Verify OnDelete mode is activated")
					EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(
						HaveClusterUpdateState(ytv1.UpdateStateWaitingForPodsRemoval),
					)

					By("Verify StatefulSet has OnDelete update strategy")
					sts := appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: stsName}}
					EventuallyObject(ctx, &sts, reactionTimeout).Should(HaveField("Spec.UpdateStrategy.Type", appsv1.OnDeleteStatefulSetStrategyType))

					By("Verify StatefulSet has a new revision but pods stay on the old one")
					EventuallyObject(ctx, &sts, reactionTimeout).Should(WithTransform(
						func(current *appsv1.StatefulSet) bool {
							return current.Status.CurrentRevision != "" &&
								current.Status.UpdateRevision != "" &&
								current.Status.UpdateRevision != current.Status.CurrentRevision
						},
						BeTrueBecause("StatefulSet %s should have update revision different from current revision", stsName),
					))

					oldRev := sts.Status.CurrentRevision
					Consistently(func() bool {
						podsNow := getComponentPods(ctx, namespace)
						for name, pod := range podsNow {
							if strings.HasPrefix(name, stsName+"-") {
								if pod.Labels[appsv1.StatefulSetRevisionLabel] != oldRev {
									return false
								}
							}
						}
						return true
					}, 10*time.Second).Should(BeTrueBecause("all %s pods should remain on old revision %s", stsName, oldRev))

					By("Manually delete component pods")
					for name := range podsBeforeUpdate {
						if strings.HasPrefix(name, stsName+"-") {
							var pod corev1.Pod
							err := k8sClient.Get(ctx, types.NamespacedName{
								Namespace: namespace,
								Name:      name,
							}, &pod)
							if err == nil {
								Expect(k8sClient.Delete(ctx, &pod)).Should(Succeed())
							}
						}
					}

					By("Waiting cluster update completes")
					EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateUpdateBlocked())

					By("Fetching updated StatefulSet revision")
					EventuallyObject(ctx, &sts, reactionTimeout).Should(WithTransform(
						func(current *appsv1.StatefulSet) string {
							return current.Status.UpdateRevision
						},
						Not(BeEmpty()),
					))
					updateRevision := sts.Status.UpdateRevision

					By("Waiting for pods to move to the new revision")
					Eventually(func() bool {
						podsNow := getComponentPods(ctx, namespace)
						for name, pod := range podsNow {
							if strings.HasPrefix(name, stsName+"-") {
								if pod.Labels[appsv1.StatefulSetRevisionLabel] != updateRevision {
									return false
								}
							}
						}
						return true
					}, upgradeTimeout, pollInterval).Should(BeTrueBecause("all %s pods should be on the new revision %s", stsName, updateRevision))
				})
			},
			Entry("update scheduler", Label(consts.GetStatefulSetPrefix(consts.SchedulerType)), consts.SchedulerType, consts.GetStatefulSetPrefix(consts.SchedulerType)),
			Entry("update master", Label(consts.GetStatefulSetPrefix(consts.MasterType)), consts.MasterType, consts.GetStatefulSetPrefix(consts.MasterType)),
			Entry("update master-caches", Label(consts.GetStatefulSetPrefix(consts.MasterCacheType)), consts.MasterCacheType, consts.GetStatefulSetPrefix(consts.MasterCacheType)),
			Entry("update rpc-proxy", Label(consts.GetStatefulSetPrefix(consts.RpcProxyType)), consts.RpcProxyType, consts.GetStatefulSetPrefix(consts.RpcProxyType)),
		)

		DescribeTableSubtree("rolling-update strategy", Label("rollingupdate"),
			func(componentType consts.ComponentType, stsName string, minReady int32) {
				BeforeEach(func() {
					switch componentType {
					case consts.HttpProxyType:
						ytsaurus.Spec.HTTPProxies[0].InstanceCount = int32(6)
						ytsaurus.Spec.HTTPProxies[0].MinReadyInstanceCount = ptr.To(minReady)
					case consts.ExecNodeType:
						execNode := &ytsaurus.Spec.ExecNodes[0]
						execNode.InstanceCount = 3
						execNode.MinReadyInstanceCount = ptr.To(minReady)
						execNode.Privileged = true
						ytBuilder.SetupCRIJobEnvironment(execNode)

						foundNodeDataMount := false
						for i := range execNode.VolumeMounts {
							if execNode.VolumeMounts[i].Name != "node-data" {
								continue
							}
							execNode.VolumeMounts[i].MountPropagation = ptr.To(corev1.MountPropagationBidirectional)
							foundNodeDataMount = true
						}
						Expect(foundNodeDataMount).To(BeTrueBecause("found node-data volume mount"))
					}
					ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{
						{
							Component: ytv1.Component{Type: componentType},
							Strategy: &ytv1.ComponentUpdateStrategy{
								RollingUpdate: &ytv1.ComponentRollingUpdateMode{},
								RunPreChecks:  ptr.To(true),
							},
						},
					}
				})

				It("should update "+stsName+" with RollingUpdate strategy and have cluster Running state", func(ctx context.Context) {
					By("Trigger " + stsName + " update")
					updateSpecToTriggerAllComponentUpdate(ytsaurus)

					UpdateObject(ctx, ytsaurus)
					EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveObservedGeneration())

					By("Verify rolling update mode is activated")
					EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(
						HaveClusterUpdateState(ytv1.UpdateStateWaitingForPodsRemoval),
					)

					By("Verify StatefulSet has RollingUpdate strategy and expected maxUnavailable settings")
					sts := appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: stsName}}
					EventuallyObject(ctx, &sts, reactionTimeout).Should(WithTransform(
						func(current *appsv1.StatefulSet) bool {
							if current.Spec.UpdateStrategy.Type != "" &&
								current.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType {
								return false
							}
							rolling := current.Spec.UpdateStrategy.RollingUpdate
							if rolling == nil || rolling.Partition == nil || current.Spec.Replicas == nil {
								return false
							}

							// If present, verify it matches controller formula.
							if rolling.MaxUnavailable != nil {
								expectedMaxUnavailable := *current.Spec.Replicas - minReady
								return rolling.MaxUnavailable.IntVal == expectedMaxUnavailable
							}

							return true
						},
						BeTrueBecause("StatefulSet %s should have RollingUpdate strategy with correct partition and maxUnavailable", stsName),
					))

					if componentType == consts.ExecNodeType {

						By("Verify rolling update keeps exec-node CRI pod spec enrichments")
						Eventually(func(g Gomega) {
							g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: stsName}, &sts)).To(Succeed())

							podSpec := sts.Spec.Template.Spec
							g.Expect(podSpec.InitContainers).ToNot(BeEmpty())
							for _, initContainer := range podSpec.InitContainers {
								g.Expect(initContainer.SecurityContext).ToNot(BeNil(), initContainer.Name)
								g.Expect(initContainer.SecurityContext.Privileged).ToNot(BeNil(), initContainer.Name)
								g.Expect(*initContainer.SecurityContext.Privileged).To(BeTrueBecause("privileged"), initContainer.Name)
							}

							serverContainer := findContainer(podSpec.Containers, consts.YTServerContainerName)
							g.Expect(serverContainer).ToNot(BeNil())
							g.Expect(serverContainer.SecurityContext).ToNot(BeNil())
							g.Expect(serverContainer.SecurityContext.Privileged).ToNot(BeNil())
							g.Expect(*serverContainer.SecurityContext.Privileged).To(BeTrueBecause("privileged"))

							serverMount := findVolumeMount(serverContainer.VolumeMounts, "node-data")
							g.Expect(serverMount).ToNot(BeNil())
							g.Expect(serverMount.MountPropagation).ToNot(BeNil())
							g.Expect(*serverMount.MountPropagation).To(Equal(corev1.MountPropagationBidirectional))

							jobsContainer := findContainer(podSpec.Containers, consts.JobsContainerName)
							g.Expect(jobsContainer).ToNot(BeNil())
							g.Expect(jobsContainer.SecurityContext).ToNot(BeNil())
							g.Expect(jobsContainer.SecurityContext.Privileged).ToNot(BeNil())
							g.Expect(*jobsContainer.SecurityContext.Privileged).To(BeTrueBecause("privileged"))

							jobsMount := findVolumeMount(jobsContainer.VolumeMounts, "node-data")
							g.Expect(jobsMount).ToNot(BeNil())
							g.Expect(jobsMount.MountPropagation).ToNot(BeNil())
							g.Expect(*jobsMount.MountPropagation).To(Equal(corev1.MountPropagationHostToContainer))
						}, reactionTimeout, pollInterval).Should(Succeed())
					}

					By("Waiting cluster update completes")
					EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateUpdateBlocked())

					By("Fetching updated StatefulSet revision")
					EventuallyObject(ctx, &sts, reactionTimeout).Should(WithTransform(
						func(current *appsv1.StatefulSet) string {
							return current.Status.UpdateRevision
						},
						Not(BeEmpty()),
					))
					updateRevision := sts.Status.UpdateRevision

					By("Verify final RollingUpdate partition is zero")
					Expect(sts.Spec.UpdateStrategy.RollingUpdate).ShouldNot(BeNil())
					Expect(sts.Spec.UpdateStrategy.RollingUpdate.Partition).ShouldNot(BeNil())
					Expect(*sts.Spec.UpdateStrategy.RollingUpdate.Partition).To(Equal(int32(0)))

					By("Waiting for pods to move to the new revision")
					Eventually(func() bool {
						podsNow := getComponentPods(ctx, namespace)
						for name, pod := range podsNow {
							if strings.HasPrefix(name, stsName+"-") {
								if pod.Labels[appsv1.StatefulSetRevisionLabel] != updateRevision {
									return false
								}
							}
						}
						return true
					}, upgradeTimeout, pollInterval).Should(BeTrueBecause("all %s pods should be on the new revision %s", stsName, updateRevision))

					By("Verifying only target component pods were recreated")
					podsAfterUpdate := getComponentPods(ctx, namespace)
					pods := getChangedPods(podsBeforeUpdate, podsAfterUpdate)

					var expectedUpdated []string
					for name := range podsBeforeUpdate {
						if strings.HasPrefix(name, stsName+"-") {
							expectedUpdated = append(expectedUpdated, name)
						}
					}
					sort.Strings(expectedUpdated)

					Expect(pods.Created).To(BeEmpty(), "created")
					Expect(pods.Deleted).To(BeEmpty(), "deleted")
					Expect(pods.Updated).To(ConsistOf(expectedUpdated), "updated")
				})
			},
			Entry("update http-proxy", Label(consts.GetStatefulSetPrefix(consts.HttpProxyType)), consts.HttpProxyType, consts.GetStatefulSetPrefix(consts.HttpProxyType), int32(2)),
			Entry("update exec-node with CRI sidecar", Label(consts.GetStatefulSetPrefix(consts.ExecNodeType)), consts.ExecNodeType, consts.GetStatefulSetPrefix(consts.ExecNodeType), int32(2)),
		)
		Context("concurrent rolling update for multiple data-node groups", Label("rollingupdate-dnd"), func() {
			const (
				defaultDndStsName = "dnd"
				namedDndStsName   = "dnd-3c25"
			)

			BeforeEach(func() {
				ytBuilder.WithNamedDataNodes(ptr.To("3c25"))
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{
					{
						// Unnamed selector matches all DataNode groups.
						Component: ytv1.Component{Type: consts.DataNodeType},
						Strategy: &ytv1.ComponentUpdateStrategy{
							RollingUpdate: &ytv1.ComponentRollingUpdateMode{},
							RunPreChecks:  ptr.To(true),
						},
						Concurrency: ptr.To(int32(1)),
					},
				}
			})

			It("should update data-node groups sequentially (default first, then 3c25) and reach Running state", func(ctx context.Context) {
				By("Triggering update")
				updateSpecToTriggerAllComponentUpdate(ytsaurus)
				UpdateObject(ctx, ytsaurus)
				EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveObservedGeneration())

				By("Verifying only default dnd group is updating first (Concurrency=1)")
				EventuallyYtsaurus(ctx, ytsaurus, reactionTimeout).Should(HaveClusterUpdatingComponentsNames(""))
				Expect(ytsaurus.Status.UpdateStatus.UpdatingComponentsSummary).To(ContainSubstring(defaultDndStsName))
				Expect(ytsaurus.Status.UpdateStatus.BlockedComponentsSummary).To(ContainSubstring(namedDndStsName))

				By("Verifying named rack (3c25) pods are untouched while default is updating")
				podsNow := getComponentPods(ctx, namespace)
				for name := range podsBeforeUpdate {
					if strings.HasPrefix(name, namedDndStsName+"-") {
						pod, stillExists := podsNow[name]
						Expect(stillExists).To(BeTrueBecause("named rack pod %s should still exist before its turn", name))
						Expect(pod.DeletionTimestamp.IsZero()).To(BeTrueBecause("named rack pod %s should not be deleting before its turn", name))
					}
				}

				By("Waiting for cluster update to complete")
				EventuallyYtsaurus(ctx, ytsaurus, upgradeTimeout).Should(HaveClusterStateUpdateBlocked())

				defaultSts := appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: defaultDndStsName}}
				namedSts := appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: namedDndStsName}}

				By("Verifying default rack pods are on the new revision")
				EventuallyObject(ctx, &defaultSts, reactionTimeout).Should(WithTransform(
					func(current *appsv1.StatefulSet) string { return current.Status.UpdateRevision },
					Not(BeEmpty()),
				))
				defaultUpdateRevision := defaultSts.Status.UpdateRevision
				Eventually(func() bool {
					podsNow := getComponentPods(ctx, namespace)
					for name, pod := range podsNow {
						if strings.HasPrefix(name, defaultDndStsName+"-") && !strings.HasPrefix(name, namedDndStsName+"-") {
							if pod.Labels[appsv1.StatefulSetRevisionLabel] != defaultUpdateRevision {
								return false
							}
						}
					}
					return true
				}, upgradeTimeout, pollInterval).Should(BeTrueBecause("all default rack pods should be on the new revision %s", defaultUpdateRevision))

				By("Verifying named rack (3c25) pods are on the new revision")
				EventuallyObject(ctx, &namedSts, reactionTimeout).Should(WithTransform(
					func(current *appsv1.StatefulSet) string { return current.Status.UpdateRevision },
					Not(BeEmpty()),
				))
				namedUpdateRevision := namedSts.Status.UpdateRevision
				Eventually(func() bool {
					podsNow := getComponentPods(ctx, namespace)
					for name, pod := range podsNow {
						if strings.HasPrefix(name, namedDndStsName+"-") {
							if pod.Labels[appsv1.StatefulSetRevisionLabel] != namedUpdateRevision {
								return false
							}
						}
					}
					return true
				}, upgradeTimeout, pollInterval).Should(BeTrueBecause("all named rack pods should be on the new revision %s", namedUpdateRevision))

				checkClusterHealth(ctx, ytClient)
				checkChunkLocations(ytClient)
			})
		})
	}) // update plan strategy
})

var _ = Describe("Spec version lock test", Label("version_lock"), Ordered, func() {
	var testNamespace string

	BeforeAll(func(ctx context.Context) {
		currentSpec := CurrentSpecReport()

		namespaceObject := corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-e2e-",
				Labels: map[string]string{
					"app.kubernetes.io/component": "test",
					"app.kubernetes.io/name":      "test-" + strings.Join(currentSpec.Labels(), "-"),
					"app.kubernetes.io/part-of":   "ytsaurus-dev",
				},
				Annotations: map[string]string{
					"kubernetes.io/description": currentSpec.LeafNodeText,
				},
			},
		}

		Expect(k8sClient.Create(ctx, &namespaceObject)).Should(Succeed())

		testNamespace = namespaceObject.Name // Fetch unique namespace name
	})

	Context("Spec Version Constraint Lock", func() {
		const (
			operatorVersion = version.DevelVersion
		)

		var (
			builder  *testutil.YtsaurusBuilder
			ytsaurus *ytv1.Ytsaurus
		)

		newYtsaurus := func() *ytv1.Ytsaurus {
			builder = &testutil.YtsaurusBuilder{
				Images:    testutil.CurrImages,
				Namespace: testNamespace,
			}

			builder.CreateMinimal()
			builder.WithBaseComponents()
			return builder.Ytsaurus
		}

		BeforeEach(func() {
			ytsaurus = newYtsaurus()
		})

		// A known string is required for tests to work reliably, other there is no way to
		// write proper assertions, at least not easily.
		It("Expect the tests to use a sentinel version string", func() {
			Expect(version.GetVersion()).To(Equal(operatorVersion))
		})

		DescribeTable("YT Spec version requirement works for all available operators",
			func(constraint string, errMsg string) {
				ytsaurus.Spec.RequiresOperatorVersion = constraint

				err := k8sClient.Create(context.Background(), ytsaurus)
				if errMsg != "" {
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).Should(MatchRegexp(errMsg))
				} else {
					Expect(err).To(Not(HaveOccurred()))

					DeferCleanup(func() {
						err := k8sClient.Delete(context.Background(), ytsaurus)
						Expect(err).NotTo(HaveOccurred())
					})
				}
			},

			Entry("Handles empty version in spec", "", ""),
			Entry("Rejects invalid version constraint", "abcd", `spec.requiresOperatorVersion: Invalid value: "abcd": improper constraint: "abcd"`),
			Entry("Handles success case for exact version match", operatorVersion, ""),
			Entry("Handles failure case for exact version match", "= 2.0.0", "current operator version .* does not satisfy the spec version constraint: .*"),
			Entry("Handles success case for not equal", "!= 2.0.0", ""),
			Entry("Handles failure case for not equal", "!= "+operatorVersion, "current operator version .* does not satisfy the spec version constraint: .*"),
			Entry("Handles success case for greater version", "> 0.0.0-beta", ""),
			Entry("Handles failure case for greater version", "> 2.0.0", "current operator version .* does not satisfy the spec version constraint: .*"),
			Entry("Handles success case for lower version", "< 2.0.0", ""),
			Entry("Handles failure case for lower version", "< "+operatorVersion, "current operator version .* does not satisfy the spec version constraint: .*"),
			Entry("Handles success case for any patch version", "~"+operatorVersion, ""),
			Entry("Handles failure case for any patch version", "~2.0", "current operator version .* does not satisfy the spec version constraint: .*"),
		)
	})

	AfterAll(func(ctx context.Context) {
		namespaceObject := corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: testNamespace,
			},
		}

		Expect(k8sClient.Delete(ctx, &namespaceObject)).Should(Succeed())
	})
})

func waitForTabletCellMapAfterUpgrade(ctx context.Context, ytClient yt.Client) {
	By("Waiting for the tablet cell map after the master image upgrade")
	// When upgrading to 25.3 the master rebuilds this map from the old snapshot.
	// The world initializer retries every five minutes if its first transaction fails.
	Eventually(ctx, func(ctx context.Context) (bool, error) {
		return ytClient.NodeExists(ctx, ypath.Path(consts.TabletCellsPath), nil)
	}, 10*time.Minute, 5*time.Second).Should(BeTrueBecause("//sys/tablet_cells should exist after the upgrade"))
}

func checkClusterHealth(ctx context.Context, ytClient yt.Client) {
	By("Checking that cluster is alive")
	var res []string
	Expect(ytClient.ListNode(ctx, ypath.Path("/"), &res, nil)).Should(Succeed())

	By("Checking cluster alerts", func() {
		Eventually(func() bool {
			var clusterHealth ClusterHealthReport
			clusterHealth.Collect(ctx, ytClient)
			return len(clusterHealth.Alerts) == 0 && len(clusterHealth.Errors) == 0
		}, reactionTimeout, pollInterval).Should(BeTrueBecause("cluster should have no alerts and no errors"))
	})

	By("Checking that tablet cell bundles are in `good` health")
	Eventually(func() bool {
		notGoodBundles, err := components.GetNotGoodTabletCellBundles(ctx, ytClient)
		if err != nil {
			return false
		}
		return len(notGoodBundles) == 0
	}, reactionTimeout, pollInterval).Should(BeTrueBecause("all tablet cell bundles should be in good health"))
}

func createTestUser(ytClient yt.Client) {
	By("Create a test user")
	// BUG: https://github.com/ytsaurus/ytsaurus-k8s-operator/issues/775
	Eventually(func() (bool, error) {
		_, err := ytClient.CreateObject(specCtx, yt.NodeUser, &yt.CreateObjectOptions{
			Attributes: map[string]any{"name": "test-user"},
		})
		// FIXME(khlebnikov): Access denied for user "admin": ...
		if yterrors.ContainsErrorCode(err, yterrors.CodeAuthorizationError) {
			log.Error(err, "CreateObject")
			return false, nil
		}
		return true, err
	}, reactionTimeout, pollInterval).Should(BeTrueBecause("test user should be created successfully"))

	By("Check that test user cannot access things they shouldn't")
	hasPermission, err := ytClient.CheckPermission(specCtx, "test-user", yt.PermissionWrite, ypath.Path("//sys/groups/superusers"), nil)
	Expect(err).Should(Succeed())
	Expect(hasPermission.Action).Should(Equal(yt.ActionDeny))
}

func checkPodLabelCount(pods map[string]corev1.Pod, labelKey string, labelValue string, expectedCount int) {
	podCount := 0
	for _, pod := range pods {
		if pod.Labels[labelKey] == labelValue {
			podCount++
		}
	}
	Expect(podCount).Should(Equal(expectedCount))
}

func checkPodLabels(ctx context.Context, namespace string) {
	cluster := testutil.YtsaurusName
	pods := getAllPods(ctx, namespace)

	for _, pod := range pods {
		log.Info("Pod", "name", pod.Name, "labels", pod.Labels)
	}

	Expect(pods).Should(ContainElement(And(
		HaveField("Name", "dnd-0"),
		HaveField("Labels", And(
			HaveKeyWithValue("app.kubernetes.io/name", "yt-data-node"),
			HaveKeyWithValue("app.kubernetes.io/component", "yt-data-node"),
			HaveKeyWithValue("yt_component", fmt.Sprintf("%v-yt-data-node", cluster)),
			HaveKeyWithValue("app.kubernetes.io/managed-by", "ytsaurus-k8s-operator"),
			HaveKeyWithValue("app.kubernetes.io/part-of", fmt.Sprintf("yt-%v", cluster)),
			HaveKeyWithValue("ytsaurus.tech/cluster-name", cluster),
		)),
	)))
	Expect(pods).Should(ContainElement(And(
		HaveField("Name", "dnd-dn-t-1"),
		HaveField("Labels", And(
			HaveKeyWithValue("app.kubernetes.io/name", "yt-data-node"),
			HaveKeyWithValue("app.kubernetes.io/component", "yt-data-node-dn-t"),
			HaveKeyWithValue("yt_component", fmt.Sprintf("%v-yt-data-node-dn-t", cluster)),
			HaveKeyWithValue("app.kubernetes.io/managed-by", "ytsaurus-k8s-operator"),
			HaveKeyWithValue("app.kubernetes.io/part-of", fmt.Sprintf("yt-%v", cluster)),
			HaveKeyWithValue("ytsaurus.tech/cluster-name", cluster),
		)),
	)))
	checkPodLabelCount(pods, "app.kubernetes.io/name", "yt-data-node", 6)
	checkPodLabelCount(pods, "app.kubernetes.io/component", "yt-data-node", 3)
	checkPodLabelCount(pods, "app.kubernetes.io/component", "yt-data-node-dn-t", 3)

	Expect(pods).Should(ContainElement(And(
		HaveField("Name", "ms-0"),
		HaveField("Labels", And(
			HaveKeyWithValue("app.kubernetes.io/name", "yt-master"),
			HaveKeyWithValue("app.kubernetes.io/component", "yt-master"),
			HaveKeyWithValue("yt_component", fmt.Sprintf("%v-yt-master", cluster)),
			HaveKeyWithValue("app.kubernetes.io/managed-by", "ytsaurus-k8s-operator"),
			HaveKeyWithValue("app.kubernetes.io/part-of", fmt.Sprintf("yt-%v", cluster)),
			HaveKeyWithValue("ytsaurus.tech/cluster-name", cluster),
		)),
	)))
	checkPodLabelCount(pods, "app.kubernetes.io/name", "yt-master", 1)

	// Init jobs have their own suffixes.
	checkPodLabelCount(pods, "app.kubernetes.io/name", "yt-scheduler", 1)
}

func checkChunkLocations(ytClient yt.Client) {
	// https://github.com/ytsaurus/ytsaurus-k8s-operator/issues/396
	// we expect enable_real_chunk_locations being set to true for all currently tested/supported versions.
	// FIXME(khlebnikov): Check master reigh.
	realChunkLocationPath := "//sys/@config/node_tracker/enable_real_chunk_locations"
	var realChunkLocationsValue bool
	err := ytClient.GetNode(specCtx, ypath.Path(realChunkLocationPath), &realChunkLocationsValue, nil)
	Expect(err).Should(Or(Succeed(), Satisfy(yterrors.ContainsResolveError)))
	if err == nil {
		Expect(realChunkLocationsValue).Should(BeTrueBecause("enable_real_chunk_locations should be true at %s", realChunkLocationPath))
	}

	var values []yson.ValueWithAttrs
	Expect(ytClient.ListNode(specCtx, ypath.Path(consts.ComponentCypressPath(consts.DataNodeType)), &values, &yt.ListNodeOptions{
		Attributes: []string{"use_imaginary_chunk_locations"},
	})).Should(Succeed())

	for _, node := range values {
		Expect(node.Attrs["use_imaginary_chunk_locations"]).ShouldNot(BeTrueBecause("use_imaginary_chunk_locations should not be set on data node"))
	}
}

type TestOperation struct {
	Client  yt.Client
	Spec    *ytspec.Spec
	RawSpec any

	Id     yt.OperationID
	Status *yt.OperationStatus
}

func (o *TestOperation) Start(ctx context.Context) error {
	spec := o.RawSpec
	if spec == nil {
		spec = o.Spec
	}
	id, err := o.Client.StartOperation(ctx, o.Spec.Type, spec, nil)
	if err == nil {
		log.Info("Operation started", "id", id)
		o.Id = id
	}
	return err
}

func (o *TestOperation) UpdateStatus(ctx context.Context) (status *yt.OperationStatus, err error) {
	status, err = o.Client.GetOperation(ctx, o.Id, nil)
	o.Status = status
	return status, err
}

func (o *TestOperation) GetState() yt.OperationState {
	if o.Status == nil {
		return ""
	}
	return o.Status.State
}

func (o *TestOperation) IsFinished() bool {
	return o.Status != nil && o.Status.State.IsFinished()
}

func (o *TestOperation) GetError() error {
	// FIXME(khlebnikov): Non-nil error "OK" error must be eliminated.
	if o.Status != nil && o.Status.Result != nil && o.Status.Result.Error.Code != yterrors.CodeOK {
		return o.Status.Result.Error
	}
	return nil
}

func (o *TestOperation) WaitStatus(ctx context.Context) {
	Eventually(ctx, o.UpdateStatus, operationTimeout, operationPollInterval).ShouldNot(BeNil())
}

func (o *TestOperation) WaitFinish(ctx context.Context) {
	trackStatus := NewOprationStatusTracker()
	Eventually(ctx, func(ctx context.Context) (bool, error) {
		status, err := o.UpdateStatus(ctx)
		if err != nil {
			return false, StopTrying("get operation failed").Wrap(err)
		}
		trackStatus(status)
		return o.IsFinished(), err
	}, operationTimeout, operationPollInterval, specCtx).Should(BeTrueBecause("operation %s should finish", o.Id))
}

func (o *TestOperation) WaitSuccess(ctx context.Context) {
	o.WaitFinish(ctx)
	Expect(o.GetState()).To(Equal(yt.StateCompleted))
	Expect(o.GetError()).To(Succeed())
}

func (o *TestOperation) Abort(ctx context.Context) error {
	err := o.Client.AbortOperation(ctx, o.Id, nil)
	if yterrors.ContainsErrorCode(err, yterrors.CodeNoSuchOperation) {
		Expect(o.UpdateStatus(ctx)).ToNot(BeNil())
		if o.IsFinished() {
			log.Info("Operation is finished", "id", o.Id, "state", o.GetState(), "error", o.GetError())
			return nil
		}
	}
	if err == nil {
		log.Info("Operation is aborted", "id", o.Id)
	}
	return err
}

func (o *TestOperation) Run(ctx context.Context) *yt.OperationStatus {
	Expect(o.Start(ctx)).To(Succeed())
	o.WaitSuccess(ctx)
	return o.Status
}

func NewOprationStatusTracker() func(opStatus *yt.OperationStatus) bool {
	var prevState yt.OperationState
	var prevJobs yt.TotalJobCounter
	return func(opStatus *yt.OperationStatus) bool {
		if opStatus == nil {
			return false
		}
		changed := false
		jobs := ptr.Deref(opStatus.BriefProgress.TotalJobCounter, yt.TotalJobCounter{})
		if prevState != opStatus.State || !reflect.DeepEqual(&prevJobs, &jobs) {
			log.Info("Operation progress",
				"id", opStatus.ID,
				"state", opStatus.State,
				"result", opStatus.Result,
				"running", jobs.Running,
				"completed", jobs.Completed,
				"total", jobs.Total,
			)
			prevState = opStatus.State
			prevJobs = jobs
			changed = true
		}
		return changed
	}
}

func NewVanillaOperation(ytClient yt.Client) *TestOperation {
	return &TestOperation{
		Client: ytClient,
		Spec: &ytspec.Spec{
			Type:  yt.OperationVanilla,
			Title: "e2e test operation",
			Tasks: map[string]*ytspec.UserScript{
				"test": {
					Command:     "true",
					CPULimit:    operationCPULimit,
					MemoryLimit: operationMemoryLimit,
					JobCount:    1,
				},
			},
			MaxFailedJobCount: 1,
		},
	}
}

func runAndCheckSortOperation(ytClient yt.Client) mapreduce.Operation {
	testTablePathIn := ypath.Path("//tmp/testexec")
	testTablePathOut := ypath.Path("//tmp/testexec-out")
	_, err := ytClient.CreateNode(
		specCtx,
		testTablePathIn,
		yt.NodeTable,
		nil,
	)
	Expect(err).Should(Succeed())
	_, err = ytClient.CreateNode(
		specCtx,
		testTablePathOut,
		yt.NodeTable,
		nil,
	)
	Expect(err).Should(Succeed())

	type Row struct {
		Key string `yson:"key"`
	}
	keys := []string{
		"xxx",
		"aaa",
		"bbb",
	}
	writer, err := ytClient.WriteTable(specCtx, testTablePathIn, nil)
	Expect(err).Should(Succeed())
	for _, key := range keys {
		err = writer.Write(Row{Key: key})
		Expect(err).Should(Succeed())
	}
	err = writer.Commit()
	Expect(err).Should(Succeed())

	mrCli := mapreduce.New(ytClient)
	op, err := mrCli.Sort(&ytspec.Spec{
		Type:            yt.OperationSort,
		InputTablePaths: []ypath.YPath{testTablePathIn},
		OutputTablePath: testTablePathOut,
		SortBy:          []string{"key"},
		TimeLimit:       yson.Duration(3 * time.Minute),
	})
	Expect(err).Should(Succeed())
	err = op.Wait()
	Expect(err).Should(Succeed())

	reader, err := ytClient.ReadTable(specCtx, testTablePathOut, nil)
	Expect(err).Should(Succeed())

	var rows []string
	for reader.Next() {
		row := Row{}
		err = reader.Scan(&row)
		Expect(err).Should(Succeed())
		rows = append(rows, row.Key)
	}

	sort.Strings(keys)
	Expect(rows).Should(Equal(keys))
	return op
}

func NewMapTestOperation(ytClient yt.Client) *TestOperation {
	testTablePathIn := ypath.Path("//tmp/testmap-in")
	testTablePathOut := ypath.Path("//tmp/testmap-out")
	_, err := ytClient.CreateNode(
		specCtx,
		testTablePathIn,
		yt.NodeTable,
		nil,
	)
	Expect(err).Should(Succeed())
	_, err = ytClient.CreateNode(
		specCtx,
		testTablePathOut,
		yt.NodeTable,
		nil,
	)
	Expect(err).Should(Succeed())

	type Row struct {
		Key string `yson:"key"`
	}
	keys := []string{
		"a",
		"b",
		"c",
	}
	writer, err := ytClient.WriteTable(specCtx, testTablePathIn, nil)
	Expect(err).Should(Succeed())
	for _, key := range keys {
		err = writer.Write(Row{Key: key})
		Expect(err).Should(Succeed())
	}
	err = writer.Commit()
	Expect(err).Should(Succeed())

	return &TestOperation{
		Client: ytClient,
		Spec: &ytspec.Spec{
			Type:             yt.OperationMap,
			Title:            "e2e test map operation",
			InputTablePaths:  []ypath.YPath{testTablePathIn},
			OutputTablePaths: []ypath.YPath{testTablePathOut},
			Mapper: &ytspec.UserScript{
				Command:     "cat",
				CPULimit:    operationCPULimit,
				MemoryLimit: operationMemoryLimit,
			},
			MaxFailedJobCount: 1,
		},
	}
}

var _ = Describe("Check operator", Label("operator"), func() {
	It("Tests operator metrics are available", Label("metrics"), func(ctx context.Context) {
		metricsURL, err := getOperatorMetricsURL(ctx)
		Expect(err).NotTo(HaveOccurred())
		metrics, err := collectMetrics(ctx, metricsURL)
		Expect(err).NotTo(HaveOccurred())
		Expect(metrics).NotTo(BeEmpty())
	})
})
