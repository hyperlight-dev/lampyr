// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The Hyperlight Authors.

package agentgateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hyperlight-dev/lampyr/internal/fiberdintegration"
	"github.com/hyperlight-dev/lampyr/internal/project"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"knative.dev/networking/pkg/apis/networking"
	netv1alpha1 "knative.dev/networking/pkg/apis/networking/v1alpha1"
	servingv1 "knative.dev/serving/pkg/apis/serving/v1"
)

func generateTestCert(t *testing.T, host string) ([]byte, []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

func TestControllerSyncMarksKIngressReadyAndWritesConfig(t *testing.T) {
	router, _ := setupTestRouter(t, project.ExecutionReuse, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))

	ing := &netv1alpha1.Ingress{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "networking.internal.knative.dev/v1alpha1",
			Kind:       "Ingress",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:       "hello",
			Namespace:  "default",
			Generation: 3,
			Annotations: map[string]string{
				networking.IngressClassAnnotationKey: IngressClass,
			},
		},
		Spec: netv1alpha1.IngressSpec{
			Rules: []netv1alpha1.IngressRule{{
				Hosts:      []string{"hello.default.localhost"},
				Visibility: netv1alpha1.IngressVisibilityExternalIP,
				HTTP: &netv1alpha1.HTTPIngressRuleValue{
					Paths: []netv1alpha1.HTTPIngressPath{{
						Splits: []netv1alpha1.IngressBackendSplit{{
							IngressBackend: netv1alpha1.IngressBackend{
								ServiceNamespace: "default",
								ServiceName:      "hello-00001",
								ServicePort:      intstr.FromInt(80),
							},
							Percent: 100,
						}},
					}},
				},
			}},
		},
	}
	ingMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(ing)
	if err != nil {
		t.Fatal(err)
	}

	fakeAPI := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), &unstructured.Unstructured{Object: ingMap})

	readySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz/ready" || strings.HasPrefix(r.URL.Path, "/__lampyr_config_gen/") {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(readySrv.Close)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	ctrl := &Controller{
		API:                fakeAPI,
		Router:             router,
		Table:              NewTable(),
		ConfigPath:         cfgPath,
		CertsDir:           filepath.Join(dir, "certs"),
		ReadinessURL:       readySrv.URL + "/healthz/ready",
		GenerationProbeURL: readySrv.URL,
	}
	if err := ctrl.Sync(context.Background()); err != nil {
		t.Fatalf("Sync failed: %v", err)
	}

	cfgData, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read written config: %v", err)
	}
	if !strings.Contains(string(cfgData), "hello.default.localhost") || !strings.Contains(string(cfgData), "extproc.fiberTarget") {
		t.Fatalf("unexpected generated config:\n%s", cfgData)
	}

	updatedRaw, err := fakeAPI.Resource(kingressGVR).Namespace("default").Get(context.Background(), "hello", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var updated netv1alpha1.Ingress
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(updatedRaw.Object, &updated); err != nil {
		t.Fatal(err)
	}
	if !updated.Status.GetCondition(netv1alpha1.IngressConditionReady).IsTrue() || updated.Status.ObservedGeneration != 3 {
		t.Fatalf("KIngress status was not marked Ready: %+v", updated.Status)
	}
}

func TestTLSSecretIsolationPermissionsAndPruning(t *testing.T) {
	router, _ := setupTestRouter(t, project.ExecutionReuse, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))

	certPEM, keyPEM := generateTestCert(t, "secure.default.localhost")
	sameNSSecret := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: "app-tls", Namespace: "default"},
		Data:       map[string][]byte{corev1.TLSCertKey: certPEM, corev1.TLSPrivateKeyKey: keyPEM},
	}
	systemSecret := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: "fiber-router-tls", Namespace: "lampyr-system"},
		Data:       map[string][]byte{corev1.TLSCertKey: certPEM, corev1.TLSPrivateKeyKey: keyPEM},
	}

	crossNSIng := &netv1alpha1.Ingress{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.internal.knative.dev/v1alpha1", Kind: "Ingress"},
		ObjectMeta: metav1.ObjectMeta{Name: "cross-ns", Namespace: "default", Generation: 1, Annotations: map[string]string{networking.IngressClassAnnotationKey: IngressClass}},
		Spec: netv1alpha1.IngressSpec{
			TLS: []netv1alpha1.IngressTLS{{
				Hosts:           []string{"stolen.default.localhost"},
				SecretNamespace: "lampyr-system",
				SecretName:      "fiber-router-tls",
			}},
			Rules: []netv1alpha1.IngressRule{{
				Hosts:      []string{"stolen.default.localhost"},
				Visibility: netv1alpha1.IngressVisibilityExternalIP,
				HTTP: &netv1alpha1.HTTPIngressRuleValue{
					Paths: []netv1alpha1.HTTPIngressPath{{
						Splits: []netv1alpha1.IngressBackendSplit{{
							IngressBackend: netv1alpha1.IngressBackend{ServiceNamespace: "default", ServiceName: "hello-00001", ServicePort: intstr.FromInt(80)},
							Percent:        100,
						}},
					}},
				},
			}},
		},
	}
	validIng := &netv1alpha1.Ingress{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.internal.knative.dev/v1alpha1", Kind: "Ingress"},
		ObjectMeta: metav1.ObjectMeta{Name: "valid-tls", Namespace: "default", Generation: 1, Annotations: map[string]string{networking.IngressClassAnnotationKey: IngressClass}},
		Spec: netv1alpha1.IngressSpec{
			HTTPOption: netv1alpha1.HTTPOptionRedirected,
			TLS: []netv1alpha1.IngressTLS{{
				Hosts:      []string{"secure.default.localhost"},
				SecretName: "app-tls",
			}},
			Rules: []netv1alpha1.IngressRule{{
				Hosts:      []string{"secure.default.localhost"},
				Visibility: netv1alpha1.IngressVisibilityExternalIP,
				HTTP: &netv1alpha1.HTTPIngressRuleValue{
					Paths: []netv1alpha1.HTTPIngressPath{{
						Splits: []netv1alpha1.IngressBackendSplit{{
							IngressBackend: netv1alpha1.IngressBackend{ServiceNamespace: "default", ServiceName: "hello-00001", ServicePort: intstr.FromInt(80)},
							Percent:        100,
						}},
					}},
				},
			}},
		},
	}

	toUnstr := func(obj any) *unstructured.Unstructured {
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if err != nil {
			t.Fatal(err)
		}
		return &unstructured.Unstructured{Object: m}
	}

	fakeAPI := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			kingressGVR: "IngressList",
			secretGVR:   "SecretList",
		},
		toUnstr(sameNSSecret),
		toUnstr(systemSecret),
		toUnstr(crossNSIng),
		toUnstr(validIng),
	)

	dir := t.TempDir()
	certsDir := filepath.Join(dir, "certs")
	ctrl := &Controller{
		API:        fakeAPI,
		Router:     router,
		Table:      NewTable(),
		ConfigPath: filepath.Join(dir, "config.yaml"),
		CertsDir:   certsDir,
	}
	if err := ctrl.Sync(context.Background()); err != nil {
		t.Fatalf("Sync failed: %v", err)
	}

	// Cross-namespace TLS reference must be rejected (Ready=False).
	crossRaw, err := fakeAPI.Resource(kingressGVR).Namespace("default").Get(context.Background(), "cross-ns", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var updatedCross netv1alpha1.Ingress
	_ = runtime.DefaultUnstructuredConverter.FromUnstructured(crossRaw.Object, &updatedCross)
	if updatedCross.Status.GetCondition(netv1alpha1.IngressConditionReady).IsTrue() {
		t.Fatalf("cross-namespace TLS KIngress was erroneously marked Ready: %+v", updatedCross.Status)
	}

	// Valid same-namespace TLS secret must materialize tls.key with mode 0600.
	keyPath := filepath.Join(certsDir, certDirKey("default", "app-tls", certPEM, keyPEM), "tls.key")
	keyInfo, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat materialized tls.key: %v", err)
	}
	if keyInfo.Mode().Perm() != 0o600 {
		t.Fatalf("tls.key mode = %o, want 0600", keyInfo.Mode().Perm())
	}

	// Deleting valid-tls KIngress must prune its materialized secret directory.
	if err := fakeAPI.Resource(kingressGVR).Namespace("default").Delete(context.Background(), "valid-tls", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatalf("expected deleted KIngress TLS key %s to be pruned, stat err=%v", keyPath, err)
	}
}

func TestControllerSyncRevisionsFromKubernetesWithoutRoutesDir(t *testing.T) {
	fc := &fakeFiberClient{endpoint: "10.244.0.10:30001"}
	router, err := fiberdintegration.NewRouter(fakeHomeResolver{client: fc}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = router.Close() })

	zero := int64(0)
	timeoutSec := int64(45)
	rev := &servingv1.Revision{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "serving.knative.dev/v1",
			Kind:       "Revision",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "app-00001",
			Namespace: "default",
			UID:       "uid-1",
			Labels: map[string]string{
				"serving.knative.dev/routingState": "active",
			},
			Annotations: map[string]string{
				"lampyr.dev/fiberd-template": "reg.example/app@sha256:" + strings.Repeat("a", 64),
				"lampyr.dev/execution-mode":  project.ExecutionReuse,
				"lampyr.dev/idle-timeout":    "60s",
			},
		},
		Spec: servingv1.RevisionSpec{
			ContainerConcurrency: &zero,
			TimeoutSeconds:       &timeoutSec,
			PodSpec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "user-container",
					Ports: []corev1.ContainerPort{{Name: "h2c", ContainerPort: 8080}},
				}},
			},
		},
	}
	rev.Status.InitializeConditions()

	ing := &netv1alpha1.Ingress{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "networking.internal.knative.dev/v1alpha1",
			Kind:       "Ingress",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:       "app",
			Namespace:  "default",
			Generation: 1,
			Annotations: map[string]string{
				networking.IngressClassAnnotationKey: IngressClass,
			},
		},
		Spec: netv1alpha1.IngressSpec{
			Rules: []netv1alpha1.IngressRule{{
				Hosts:      []string{"app.default.localhost"},
				Visibility: netv1alpha1.IngressVisibilityExternalIP,
				HTTP: &netv1alpha1.HTTPIngressRuleValue{
					Paths: []netv1alpha1.HTTPIngressPath{{
						Splits: []netv1alpha1.IngressBackendSplit{{
							IngressBackend: netv1alpha1.IngressBackend{
								ServiceNamespace: "default",
								ServiceName:      "app-00001",
								ServicePort:      intstr.FromInt(80),
							},
							Percent: 100,
						}},
					}},
				},
			}},
		},
	}

	revMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(rev)
	if err != nil {
		t.Fatal(err)
	}
	ingMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(ing)
	if err != nil {
		t.Fatal(err)
	}

	fakeAPI := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			revisionGVR: "RevisionList",
			kingressGVR: "IngressList",
			secretGVR:   "SecretList",
		},
		&unstructured.Unstructured{Object: revMap},
		&unstructured.Unstructured{Object: ingMap},
	)

	dir := t.TempDir()
	ctrl := &Controller{
		API:           fakeAPI,
		Router:        router,
		Table:         NewTable(),
		SyncRevisions: true,
		ConfigPath:    filepath.Join(dir, "config.yaml"),
		CertsDir:      filepath.Join(dir, "certs"),
	}

	probe := router.ProbeHandler()
	preReady := httptest.NewRecorder()
	probe.ServeHTTP(preReady, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if preReady.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz before initial Sync = %d, want 503", preReady.Code)
	}

	// 1. Revision not Ready yet: KIngress stays unready and Router rejects traffic.
	if err := ctrl.Sync(context.Background()); err != nil {
		t.Fatalf("Sync before Revision Ready: %v", err)
	}
	postReady := httptest.NewRecorder()
	probe.ServeHTTP(postReady, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if postReady.Code != http.StatusOK {
		t.Fatalf("/readyz after initial Sync = %d, want 200", postReady.Code)
	}
	if _, fail := router.BeginAcquisition(context.Background(), "default", "app-00001", http.MethodGet, "/"); fail == nil {
		t.Fatal("unready Revision should not be routable yet")
	}
	ingRaw, err := fakeAPI.Resource(kingressGVR).Namespace("default").Get(context.Background(), "app", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var curIng netv1alpha1.Ingress
	_ = runtime.DefaultUnstructuredConverter.FromUnstructured(ingRaw.Object, &curIng)
	if curIng.Status.GetCondition(netv1alpha1.IngressConditionReady).IsTrue() {
		t.Fatal("KIngress became Ready before its target Revision was Ready")
	}

	// 2. Revision becomes Ready: Sync loads RevisionRoute into Router and marks KIngress Ready.
	rev.Status.MarkResourcesAvailableTrue()
	rev.Status.MarkContainerHealthyTrue()
	rev.Status.MarkActiveTrue()
	readyRevMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(rev)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fakeAPI.Resource(revisionGVR).Namespace("default").Update(context.Background(), &unstructured.Unstructured{Object: readyRevMap}, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Sync(context.Background()); err != nil {
		t.Fatalf("Sync after Revision Ready: %v", err)
	}
	lease, fail := router.BeginAcquisition(context.Background(), "default", "app-00001", http.MethodGet, "/")
	if fail != nil {
		t.Fatalf("BeginAcquisition after Revision Ready failed: %+v", fail)
	}
	if !lease.AllowConcurrent || lease.Timeout != 45*time.Second {
		t.Fatalf("unexpected synced Lease settings: AllowConcurrent=%v Timeout=%s", lease.AllowConcurrent, lease.Timeout)
	}
	lease.Finish(http.StatusOK, fiberdintegration.LeaseOK)

	ingRaw, err = fakeAPI.Resource(kingressGVR).Namespace("default").Get(context.Background(), "app", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	curIng = netv1alpha1.Ingress{}
	_ = runtime.DefaultUnstructuredConverter.FromUnstructured(ingRaw.Object, &curIng)
	if !curIng.Status.GetCondition(netv1alpha1.IngressConditionReady).IsTrue() {
		t.Fatalf("KIngress was not marked Ready once Revision became Ready: %+v", curIng.Status)
	}
	renderedCfg, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(renderedCfg), "version: HTTP/2.0") {
		t.Fatalf("expected direct h2c Revision route to set HTTP/2.0:\n%s", renderedCfg)
	}

	// 2b. Recreated Revision with a new UID while unready does NOT inherit readiness.
	recreated := rev.DeepCopy()
	recreated.UID = "uid-2"
	recreated.Status = servingv1.RevisionStatus{}
	recreated.Status.InitializeConditions()
	recreatedMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(recreated)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fakeAPI.Resource(revisionGVR).Namespace("default").Update(context.Background(), &unstructured.Unstructured{Object: recreatedMap}, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, fail := router.BeginAcquisition(context.Background(), "default", "app-00001", http.MethodGet, "/"); fail == nil {
		t.Fatal("recreated unready Revision with new UID inherited previous readiness")
	}
	ingRaw, err = fakeAPI.Resource(kingressGVR).Namespace("default").Get(context.Background(), "app", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	curIng = netv1alpha1.Ingress{}
	_ = runtime.DefaultUnstructuredConverter.FromUnstructured(ingRaw.Object, &curIng)
	if curIng.Status.GetCondition(netv1alpha1.IngressConditionReady).IsTrue() {
		t.Fatalf("KIngress remained Ready=True after target Revision became unready: %+v", curIng.Status)
	}

	// 3. Revision deleted: Sync removes it from Router.
	if err := fakeAPI.Resource(revisionGVR).Namespace("default").Delete(context.Background(), "app-00001", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(router.Revisions()) != 0 {
		t.Fatalf("deleted Revision remained in Router: %+v", router.Revisions())
	}
}
