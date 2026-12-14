package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	llmv1alpha1 "github.com/apeirora/showroom-msp-private-llm/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	testBYOCEndpoint = "https://byoc.example.test"
	testKubeSystemNS = "kube-system"
)

type syntheticTimeoutError struct {
	msg     string
	timeout bool
}

func (e syntheticTimeoutError) Error() string   { return e.msg }
func (e syntheticTimeoutError) Timeout() bool   { return e.timeout }
func (e syntheticTimeoutError) Temporary() bool { return e.timeout }

type failingBYOCRemoteClient struct {
	client.Client
	getErr          func(key client.ObjectKey, obj client.Object) error
	kubeSystemReads int
}

func (c *failingBYOCRemoteClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Namespace); ok && key.Name == testKubeSystemNS {
		c.kubeSystemReads++
	}
	if c.getErr != nil {
		if err := c.getErr(key, obj); err != nil {
			return err
		}
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestBYOCDefaultRemoteClientUsesStaticMapperWithoutDiscovery(t *testing.T) {
	var discoveryHits []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api", "/apis", "/api/v1", "/apis/apps/v1":
			discoveryHits = append(discoveryHits, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var payload any
		switch r.URL.Path {
		case "/api/v1/namespaces/kube-system":
			payload = corev1.Namespace{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
				ObjectMeta: metav1.ObjectMeta{Name: testKubeSystemNS, UID: "cluster-uid-123"},
			}
		case "/api/v1/namespaces/private-llm/secrets/test-secret":
			payload = corev1.Secret{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
				ObjectMeta: metav1.ObjectMeta{Namespace: byocNamespace, Name: "test-secret"},
			}
		case "/api/v1/namespaces/private-llm/configmaps/test-cm":
			payload = corev1.ConfigMap{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
				ObjectMeta: metav1.ObjectMeta{Namespace: byocNamespace, Name: "test-cm"},
			}
		case "/api/v1/namespaces/private-llm/services/test-svc":
			payload = corev1.Service{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
				ObjectMeta: metav1.ObjectMeta{Namespace: byocNamespace, Name: "test-svc"},
			}
		case "/apis/apps/v1/namespaces/private-llm/deployments/test-deploy":
			payload = appsv1.Deployment{
				TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
				ObjectMeta: metav1.ObjectMeta{Namespace: byocNamespace, Name: "test-deploy"},
			}
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(payload)
	}))
	defer server.Close()

	sch := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme} {
		if err := add(sch); err != nil {
			t.Fatal(err)
		}
	}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	kubeconfig := transportKubeconfig(server.URL, "    certificate-authority-data: "+base64.StdEncoding.EncodeToString(ca), "")

	r := &LLMInstanceReconciler{Scheme: sch}
	remote, closeRemote, err := r.defaultRemoteClientWithClose(kubeconfig)
	if err != nil {
		t.Fatalf("defaultRemoteClientWithClose failed: %v", err)
	}
	defer closeRemote()

	ctx := context.Background()
	var ns corev1.Namespace
	if err := remote.Get(ctx, client.ObjectKey{Name: testKubeSystemNS}, &ns); err != nil || ns.UID != "cluster-uid-123" {
		t.Fatalf("Namespace get failed: uid=%q err=%v", ns.UID, err)
	}
	if err := remote.Get(ctx, client.ObjectKey{Namespace: byocNamespace, Name: "test-secret"}, &corev1.Secret{}); err != nil {
		t.Fatalf("Secret get failed: %v", err)
	}
	if err := remote.Get(ctx, client.ObjectKey{Namespace: byocNamespace, Name: "test-cm"}, &corev1.ConfigMap{}); err != nil {
		t.Fatalf("ConfigMap get failed: %v", err)
	}
	if err := remote.Get(ctx, client.ObjectKey{Namespace: byocNamespace, Name: "test-svc"}, &corev1.Service{}); err != nil {
		t.Fatalf("Service get failed: %v", err)
	}
	if err := remote.Get(ctx, client.ObjectKey{Namespace: byocNamespace, Name: "test-deploy"}, &appsv1.Deployment{}); err != nil {
		t.Fatalf("Deployment get failed: %v", err)
	}
	if len(discoveryHits) != 0 {
		t.Fatalf("static RESTMapper unexpectedly triggered API discovery: %v", discoveryHits)
	}
}

func TestIsTransientBYOCError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"deadline exceeded", context.DeadlineExceeded, true},
		{"wrapped deadline exceeded", errors.Join(errors.New("outer"), context.DeadlineExceeded), true},
		{"net timeout", syntheticTimeoutError{msg: "i/o timeout", timeout: true}, true},
		{"net non-timeout", syntheticTimeoutError{msg: "connection refused", timeout: false}, false},
		{"api timeout", apierrors.NewTimeoutError("slow", 5), true},
		{"api server timeout", apierrors.NewServerTimeout(schema.GroupResource{Resource: "namespaces"}, "get", 5), true},
		{"unauthorized", apierrors.NewUnauthorized("denied"), false},
		{"forbidden", apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, testKubeSystemNS, errors.New("rbac")), false},
		{"generic error", errors.New("refusing unowned BYOC object"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTransientBYOCError(tc.err); got != tc.want {
				t.Fatalf("isTransientBYOCError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func newReadyBYOCResilienceFixture(t *testing.T) (*LLMInstanceReconciler, *failingBYOCRemoteClient, *llmv1alpha1.LLMInstance, *time.Time, *int) {
	t.Helper()
	f := newBYOCCacheFixture(t, true)
	if err := networkingv1.AddToScheme(f.r.Scheme); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 12, 19, 0, 0, 0, time.UTC)

	f.r.SlugPolicy = testLegacySlugPolicy(f.inst)
	f.inst.Finalizers = []string{"llm.privatellms.msp/llminstance-finalizer"}
	if err := f.local.Update(context.Background(), f.inst); err != nil {
		t.Fatal(err)
	}
	f.inst.Status.Slug = cacheTestSlug
	f.inst.Status.SlugSource = testLegacySlugSource
	f.inst.Status.Phase = slugReadyPhase
	f.inst.Status.Endpoint = testBYOCEndpoint
	f.inst.Status.ActiveBYOCTLSDomain = f.r.BYOCTLS.Domain
	f.inst.Status.ActiveBYOCTLSNamespace = f.r.BYOCTLS.Namespace
	meta.SetStatusCondition(&f.inst.Status.Conditions, metav1.Condition{
		Type:               slugReadyPhase,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: f.inst.Generation,
		Reason:             "Provisioned",
		Message:            "LLM instance is ready",
	})
	if err := f.local.Status().Update(context.Background(), f.inst); err != nil {
		t.Fatal(err)
	}

	remote := &failingBYOCRemoteClient{Client: f.remote}
	builderCalls := 0
	f.r.RemoteClientBuilder = func([]byte) (client.Client, error) {
		builderCalls++
		return remote, nil
	}
	f.r.BYOCTransientGracePeriod = 5 * time.Minute
	f.r.now = func() time.Time { return now }
	return f.r, remote, f.inst, &now, &builderCalls
}

func TestBYOCPreservesEndpointOnTransientTimeoutAndFailsClosedAfterGrace(t *testing.T) {
	r, remote, inst, now, _ := newReadyBYOCResilienceFixture(t)
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(inst)}

	remote.getErr = func(key client.ObjectKey, obj client.Object) error {
		if _, ok := obj.(*corev1.Namespace); ok && key.Name == testKubeSystemNS {
			return syntheticTimeoutError{msg: "dial tcp 194.11.242.8:443: i/o timeout", timeout: true}
		}
		return nil
	}

	// First transient timeout starts the grace window, preserves Endpoint + Ready=True,
	// and schedules a bounded requeue without exponential backoff overshoot.
	res, err := r.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("expected nil error with bounded RequeueAfter during grace, got %v", err)
	}
	if res.RequeueAfter != byocTransientRequeueAfter {
		t.Fatalf("expected RequeueAfter=%v, got %v", byocTransientRequeueAfter, res.RequeueAfter)
	}
	var stored llmv1alpha1.LLMInstance
	if err := r.Get(ctx, req.NamespacedName, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Endpoint != testBYOCEndpoint || !meta.IsStatusConditionTrue(stored.Status.Conditions, slugReadyPhase) {
		t.Fatalf("transient timeout wiped active BYOC endpoint: endpoint=%q ready=%v", stored.Status.Endpoint, meta.FindStatusCondition(stored.Status.Conditions, slugReadyPhase))
	}

	// Near end of grace (4m50s elapsed -> 10s remaining) -> RequeueAfter is capped to 10s.
	*now = now.Add(4*time.Minute + 50*time.Second)
	res, err = r.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("expected nil error while still inside grace, got %v", err)
	}
	if res.RequeueAfter != 10*time.Second {
		t.Fatalf("expected RequeueAfter capped to remaining 10s, got %v", res.RequeueAfter)
	}
	if err := r.Get(ctx, req.NamespacedName, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Endpoint != testBYOCEndpoint || !meta.IsStatusConditionTrue(stored.Status.Conditions, slugReadyPhase) {
		t.Fatalf("endpoint wiped before grace expired: endpoint=%q", stored.Status.Endpoint)
	}

	// At/past grace (5m00s total) -> fails closed and withdraws Endpoint.
	*now = now.Add(10 * time.Second)
	if _, err := r.Reconcile(ctx, req); err == nil {
		t.Fatal("expected timeout error after grace expiry")
	}
	if err := r.Get(ctx, req.NamespacedName, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Endpoint != "" {
		t.Fatalf("expected endpoint withdrawn after grace expiry, got %q", stored.Status.Endpoint)
	}
	ready := meta.FindStatusCondition(stored.Status.Conditions, slugReadyPhase)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != byocReasonReconcileFailed || ready.Message != byocMessageReconcileFailed {
		t.Fatalf("expected Ready=False %s after grace expiry on unchanged target, got %+v", byocReasonReconcileFailed, ready)
	}
}

func TestBYOCTransientTimeoutDuringWorkloadReconcilePreservesEndpoint(t *testing.T) {
	r, remote, inst, now, builderCalls := newReadyBYOCResilienceFixture(t)
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(inst)}

	remote.getErr = func(key client.ObjectKey, obj client.Object) error {
		if _, ok := obj.(*corev1.Namespace); ok && key.Name == byocNamespace {
			return context.DeadlineExceeded
		}
		return nil
	}

	res, err := r.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("expected bounded requeue during workload remote timeout grace, got %v", err)
	}
	if res.RequeueAfter != byocTransientRequeueAfter {
		t.Fatalf("expected RequeueAfter=%v, got %v", byocTransientRequeueAfter, res.RequeueAfter)
	}
	if *builderCalls != 1 || remote.kubeSystemReads != 1 {
		t.Fatalf("expected single remote client and single kube-system check per reconcile, got builderCalls=%d kubeSystemReads=%d", *builderCalls, remote.kubeSystemReads)
	}
	var stored llmv1alpha1.LLMInstance
	if err := r.Get(ctx, req.NamespacedName, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Endpoint != testBYOCEndpoint || !meta.IsStatusConditionTrue(stored.Status.Conditions, slugReadyPhase) {
		t.Fatalf("workload timeout wiped active BYOC endpoint within grace: endpoint=%q", stored.Status.Endpoint)
	}

	// Past grace -> fails closed with BYOCReconcileFailed.
	*now = now.Add(6 * time.Minute)
	if _, err := r.Reconcile(ctx, req); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded after grace, got %v", err)
	}
	if err := r.Get(ctx, req.NamespacedName, &stored); err != nil {
		t.Fatal(err)
	}
	ready := meta.FindStatusCondition(stored.Status.Conditions, slugReadyPhase)
	if stored.Status.Endpoint != "" || ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "BYOCReconcileFailed" {
		t.Fatalf("expected fail-closed BYOCReconcileFailed after grace, endpoint=%q ready=%+v", stored.Status.Endpoint, ready)
	}
}

func TestBYOCNonTransientErrorAndTargetChangeFailClosedImmediately(t *testing.T) {
	t.Run("non-transient forbidden error fails closed immediately", func(t *testing.T) {
		r, remote, inst, _, _ := newReadyBYOCResilienceFixture(t)
		ctx := context.Background()
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(inst)}
		remote.getErr = func(key client.ObjectKey, obj client.Object) error {
			if _, ok := obj.(*corev1.Namespace); ok && key.Name == testKubeSystemNS {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, testKubeSystemNS, errors.New("denied"))
			}
			return nil
		}
		if _, err := r.Reconcile(ctx, req); err == nil {
			t.Fatal("expected forbidden error")
		}
		var stored llmv1alpha1.LLMInstance
		if err := r.Get(ctx, req.NamespacedName, &stored); err != nil {
			t.Fatal(err)
		}
		ready := meta.FindStatusCondition(stored.Status.Conditions, slugReadyPhase)
		if stored.Status.Endpoint != "" || ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != byocReasonReconcileFailed {
			t.Fatalf("non-transient error on unchanged target did not fail closed with %s: endpoint=%q ready=%+v", byocReasonReconcileFailed, stored.Status.Endpoint, ready)
		}
	})

	t.Run("target change fails closed immediately even on timeout", func(t *testing.T) {
		r, remote, inst, _, _ := newReadyBYOCResilienceFixture(t)
		ctx := context.Background()
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(inst)}
		var current llmv1alpha1.LLMInstance
		if err := r.Get(ctx, req.NamespacedName, &current); err != nil {
			t.Fatal(err)
		}
		current.Spec.ClusterRef.KubeconfigSecretName = "other-remote"
		if err := r.Update(ctx, &current); err != nil {
			t.Fatal(err)
		}
		remote.getErr = func(key client.ObjectKey, obj client.Object) error {
			if _, ok := obj.(*corev1.Namespace); ok && key.Name == testKubeSystemNS {
				return context.DeadlineExceeded
			}
			return nil
		}
		if _, err := r.Reconcile(ctx, req); err == nil {
			t.Fatal("expected timeout error during target cleanup")
		}
		var stored llmv1alpha1.LLMInstance
		if err := r.Get(ctx, req.NamespacedName, &stored); err != nil {
			t.Fatal(err)
		}
		ready := meta.FindStatusCondition(stored.Status.Conditions, slugReadyPhase)
		if stored.Status.Endpoint != "" || ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != byocReasonTargetCleanupFailed {
			t.Fatalf("target change did not fail closed with %s on timeout: endpoint=%q ready=%+v", byocReasonTargetCleanupFailed, stored.Status.Endpoint, ready)
		}
	})

	t.Run("same-URL cluster replacement fails closed immediately", func(t *testing.T) {
		r, remote, inst, _, _ := newReadyBYOCResilienceFixture(t)
		ctx := context.Background()
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(inst)}
		var ns corev1.Namespace
		if err := remote.Client.Get(ctx, client.ObjectKey{Name: testKubeSystemNS}, &ns); err != nil {
			t.Fatal(err)
		}
		ns.UID = types.UID("replaced-cluster-uid")
		if err := remote.Update(ctx, &ns); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Reconcile(ctx, req); err == nil {
			t.Fatal("expected cluster replacement cleanup refusal")
		}
		var stored llmv1alpha1.LLMInstance
		if err := r.Get(ctx, req.NamespacedName, &stored); err != nil {
			t.Fatal(err)
		}
		ready := meta.FindStatusCondition(stored.Status.Conditions, slugReadyPhase)
		if stored.Status.Endpoint != "" || ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != byocReasonTargetCleanupFailed {
			t.Fatalf("same-URL cluster replacement did not fail closed with %s: endpoint=%q ready=%+v", byocReasonTargetCleanupFailed, stored.Status.Endpoint, ready)
		}
	})

	t.Run("local API timeout is not granted remote BYOC grace", func(t *testing.T) {
		r, _, inst, _, _ := newReadyBYOCResilienceFixture(t)
		ctx := context.Background()
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(inst)}
		r.Client = &localTimeoutClient{Client: r.Client, failNamespace: r.BYOCTLS.Namespace}
		if _, err := r.Reconcile(ctx, req); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected local DeadlineExceeded to fail closed immediately, got %v", err)
		}
		var stored llmv1alpha1.LLMInstance
		if err := r.Get(ctx, req.NamespacedName, &stored); err != nil {
			t.Fatal(err)
		}
		ready := meta.FindStatusCondition(stored.Status.Conditions, slugReadyPhase)
		if stored.Status.Endpoint != "" || ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "BYOCReconcileFailed" {
			t.Fatalf("local timeout did not fail closed immediately: endpoint=%q ready=%+v", stored.Status.Endpoint, ready)
		}
	})
}

type localTimeoutClient struct {
	client.Client
	failNamespace string
}

func (c *localTimeoutClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if key.Namespace == c.failNamespace {
		return context.DeadlineExceeded
	}
	return c.Client.Get(ctx, key, obj, opts...)
}
