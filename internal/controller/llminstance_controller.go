/*
Copyright 2025.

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

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	unstructured "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	intstr "k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"

	llmv1alpha1 "github.com/apeirora/showroom-msp-private-llm/api/v1alpha1"
	"github.com/apeirora/showroom-msp-private-llm/internal/slugpolicy"
)

// LLMInstanceReconciler reconciles a LLMInstance object
type LLMInstanceReconciler struct {
	client.Client
	RouteReader         client.Reader
	SlugPolicy          *slugpolicy.Policy
	Scheme              *runtime.Scheme
	ModelServerCeilings ModelServerCeilings
	PublicHost          string
	AuthServiceURL      string
	// PublicScheme controls the URL scheme published in status.endpoint (e.g., "http" or "https").
	PublicScheme string
	// ExtraIngressAnnotations are merged into managed Ingress annotations.
	ExtraIngressAnnotations map[string]string
	// TLSSecretName, when non-empty, configures spec.tls with this secret for PublicHost.
	TLSSecretName string
	// BYOCTLS configures the managed per-instance certificate and DNS scope.
	BYOCTLS BYOCTLSConfig
	// BYOCHealthChecker overrides the verified, certificate-pinned external probe in tests.
	BYOCHealthChecker func(context.Context, string, string) error
	// ServiceHealthChecker probes service endpoints before publishing Ready=True.
	// If nil, a default HTTP checker is used.
	ServiceHealthChecker ServiceHealthChecker
	// RemoteClientBuilder builds a client for a BYOC cluster from kubeconfig
	// bytes. If nil, a default clientcmd-based builder is used.
	RemoteClientBuilder func(kubeconfig []byte) (client.Client, error)
	// BYOCTransientGracePeriod bounds how long an already-Ready, unchanged BYOC
	// instance keeps its published endpoint across transient remote API timeouts
	// before failing closed. Defaults to 5 minutes when zero.
	BYOCTransientGracePeriod time.Duration

	now                func() time.Time
	byocTransientMu    sync.Mutex
	byocTransientSince map[types.UID]time.Time
}

const tinyLlamaModel = "tinyllama"
const qwen3Model = "qwen3-4b"

const slugAnnotationKey = "llm.privatellms.msp/slug"
const provisioningRequeueAfter = 5 * time.Second

// stepRequeueAfter schedules the next reconcile step right after this one persisted a
// change to the object. The update event triggers a reconcile as well; this is the fallback.
const stepRequeueAfter = time.Second
const llamaServerImage = "ghcr.io/ggml-org/llama.cpp@sha256:51570a4f93c5ce81ac6f2b1ea16a58771cfded2adb34241df7e75329b24fe76e"

type ServiceHealthChecker func(ctx context.Context, targetURL string) error

//+kubebuilder:rbac:groups=llm.privatellms.msp,resources=llminstances,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=llm.privatellms.msp,resources=llminstances/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=llm.privatellms.msp,resources=llminstances/finalizers,verbs=update
// core resources
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// read kubeconfig and token secrets for BYOC mode
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// apps and services
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// The endpoints rule stays for one release: the chart and the controller image are pinned
// separately in the GitOps overlays, and a controller before the EndpointSlice change still reads Endpoints.
//+kubebuilder:rbac:groups="",resources=endpoints,verbs=get;list;watch
//+kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch
// networking
//+kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses,verbs=get;list;watch;create;update;patch;delete
// traefik middleware
//+kubebuilder:rbac:groups=traefik.io,resources=middlewares,verbs=get;list;watch;create;update;patch;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the LLMInstance object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.2/pkg/reconcile
func (r *LLMInstanceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, span := r.startTracing(ctx)
	defer span.End()

	logger := log.FromContext(ctx)

	inst, found, err := r.getInstance(ctx, req.NamespacedName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !found {
		return ctrl.Result{}, nil
	}

	// Keep cleanup credentials until owned remote resources are confirmed absent.
	if !inst.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.finalizeLLMInstance(ctx, inst, req)
	}
	const finalizerName = "llm.privatellms.msp/llminstance-finalizer"

	if _, err := r.selectSlug(inst); err != nil {
		return ctrl.Result{}, r.rejectSlug(ctx, inst, err)
	}

	// Upgrade an already-owned auth route even if settings or workload
	// reconciliation will reject this instance. Never create a new route here.
	if err := r.upgradeExistingAuthMiddleware(ctx, inst); err != nil {
		return ctrl.Result{}, r.rejectSlug(ctx, inst, err)
	}

	// Reject tenant settings before any local or remote workload changes.
	if err := r.ModelServerCeilings.check(inst); err != nil {
		return ctrl.Result{}, r.rejectModelSettings(ctx, inst, err.Error())
	}

	// Ensure finalizer is present (best-effort)
	if !ctrlutil.ContainsFinalizer(inst, finalizerName) {
		ctrlutil.AddFinalizer(inst, finalizerName)
		if err := r.Update(ctx, inst); err != nil {
			// Don't block reconcile; retry shortly
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		return ctrl.Result{RequeueAfter: stepRequeueAfter}, nil
	}

	slug, requeue, err := r.ensureSlug(ctx, inst)
	if err != nil {
		return ctrl.Result{}, r.rejectSlug(ctx, inst, err)
	}
	if requeue {
		return ctrl.Result{RequeueAfter: stepRequeueAfter}, nil
	}

	if !inst.IsBYOC() {
		if err := r.checkSlugRoute(ctx, inst, slug); err != nil {
			return ctrl.Result{}, r.rejectSlug(ctx, inst, err)
		}
	}

	model := modelForInstance(inst)

	byocTarget, err := r.cleanupChangedBYOCTarget(ctx, inst, slug)
	if err != nil {
		if errors.Is(err, errBYOCTransientAPI) {
			if requeueAfter, ok := r.shouldPreserveBYOCEndpoint(inst); ok {
				logger.Info("preserving active BYOC endpoint during transient remote API error", "name", req.NamespacedName, "requeueAfter", requeueAfter, "error", err.Error())
				return ctrl.Result{RequeueAfter: requeueAfter}, nil
			}
		}
		reason := byocReasonTargetCleanupFailed
		message := byocMessageTargetCleanupFailed
		if errors.Is(err, errBYOCUnchangedTargetUnavailable) {
			reason = byocReasonReconcileFailed
			message = byocMessageReconcileFailed
		}
		statusErr := r.updateProvisioningStatus(ctx, inst, "", reason, message)
		if statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{}, err
	}
	if byocTarget != nil {
		defer byocTarget.close()
	}

	if inst.IsBYOC() {
		return r.reconcileBYOC(ctx, inst, slug, model, byocTarget)
	}

	inst.Status.ActiveBYOCKubeconfigSecretName = ""

	labels := llamaLabels(inst.Name)

	if err := r.reconcileDeployment(ctx, inst, labels, model); err != nil {
		return ctrl.Result{}, r.rejectSlug(ctx, inst, err)
	}

	svcName := fmt.Sprintf("%s-llama", inst.Name)
	if err := r.reconcileService(ctx, inst, labels, svcName); err != nil {
		return ctrl.Result{}, r.rejectSlug(ctx, inst, err)
	}

	pathPrefix := fmt.Sprintf("/llm/%s", slug)

	if err := r.reconcileStripMiddleware(ctx, inst, labels, svcName, pathPrefix); err != nil {
		return ctrl.Result{}, r.rejectSlug(ctx, inst, err)
	}
	if err := r.reconcileForwardAuthMiddleware(ctx, inst, labels, svcName, slug); err != nil {
		return ctrl.Result{}, r.rejectSlug(ctx, inst, err)
	}
	if err := r.reconcileIngress(ctx, inst, labels, svcName, pathPrefix); err != nil {
		return ctrl.Result{}, r.rejectSlug(ctx, inst, err)
	}

	ready, reason, message, err := r.evaluateInstanceReadiness(ctx, inst, svcName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !ready {
		if err := r.updateProvisioningStatus(ctx, inst, r.instanceEndpoint(slug), reason, message); err != nil {
			return ctrl.Result{}, err
		}
		logger.Info("LLMInstance is still provisioning", "name", req.NamespacedName, "reason", reason)
		return ctrl.Result{RequeueAfter: provisioningRequeueAfter}, nil
	}

	if err := r.updateReadyStatus(ctx, inst, r.instanceEndpoint(slug)); err != nil {
		return ctrl.Result{}, err
	}

	logger.Info("reconciled LLMInstance", "name", req.NamespacedName)
	return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
}

func (r *LLMInstanceReconciler) startTracing(ctx context.Context) (context.Context, trace.Span) {
	tracer := otel.Tracer("github.com/apeirora/showroom-msp-private-llm/internal/controller")
	ctx, span := tracer.Start(ctx, "LLMInstanceReconciler.Reconcile", trace.WithAttributes())
	logger := log.FromContext(ctx)
	if sc := span.SpanContext(); sc.IsValid() {
		logger = logger.WithValues(
			"trace_id", sc.TraceID().String(),
			"span_id", sc.SpanID().String(),
		)
	}
	ctx = log.IntoContext(ctx, logger)
	return ctx, span
}

func (r *LLMInstanceReconciler) getInstance(ctx context.Context, name types.NamespacedName) (*llmv1alpha1.LLMInstance, bool, error) {
	inst := &llmv1alpha1.LLMInstance{}
	if err := r.routeReader().Get(ctx, name, inst); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return inst, true, nil
}

func llamaLabels(instanceName string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       "llama-cpp-server",
		"llm.privatellms.msp/instance": instanceName,
	}
}

type modelSelection struct {
	name                    string
	file                    string
	url                     string
	sha256                  string
	serverArgs              []string
	ephemeralStorageRequest string
	ephemeralStorageLimit   string
	memoryRequest           string
	memoryLimit             string
	cpuRequest              string
	cpuLimit                string
}

// modelForInstance resolves defaults once for both local and BYOC create/update paths.
func modelForInstance(inst *llmv1alpha1.LLMInstance) modelSelection {
	model := resolveModel(inst.Spec.Model)
	if resources := inst.Spec.Resources; resources != nil {
		if cpu := resources.CPU; cpu != nil {
			model.cpuRequest = fmt.Sprintf("%dm", cpu.RequestMilli)
			model.cpuLimit = fmt.Sprintf("%dm", cpu.LimitMilli)
		}
		if memory := resources.Memory; memory != nil {
			model.memoryRequest = fmt.Sprintf("%dMi", memory.RequestMiB)
			model.memoryLimit = fmt.Sprintf("%dMi", memory.LimitMiB)
		}
	}
	if inst.Spec.ContextSize != nil {
		model.serverArgs = setServerIntFlag(model.serverArgs, "--ctx-size", *inst.Spec.ContextSize)
	}
	if inst.Spec.ParallelSlots != nil {
		model.serverArgs = setServerIntFlag(model.serverArgs, "--parallel", *inst.Spec.ParallelSlots)
	}
	return model
}

func setServerIntFlag(args []string, flag string, value int32) []string {
	result := append([]string(nil), args...)
	for i := 0; i+1 < len(result); i++ {
		if result[i] == flag {
			result[i+1] = fmt.Sprint(value)
			return result
		}
	}
	return append(result, flag, fmt.Sprint(value))
}

func (m modelSelection) path() string {
	return "/models/" + m.file
}

func resolveModel(requested string) modelSelection {
	trimmed := strings.TrimSpace(requested)
	switch strings.ToLower(trimmed) {
	case qwen3Model, "qwen3-4b-q4_k_m", "qwen3-4b-q4_k_m.gguf":
		return modelSelection{
			name:                    "qwen3-4b",
			file:                    "Qwen3-4B-Q4_K_M.gguf",
			url:                     "https://huggingface.co/Qwen/Qwen3-4B-GGUF/resolve/34778e26c8fa5e8bc0daa2389a9f958cffb1aedd/Qwen3-4B-Q4_K_M.gguf",
			sha256:                  "7485fe6f11af29433bc51cab58009521f205840f5b4ae3a32fa7f92e8534fdf5",
			serverArgs:              []string{"--ctx-size", "8192", "--jinja", "--reasoning-format", "deepseek", "--reasoning", "off", "--no-webui"},
			ephemeralStorageRequest: "4Gi",
			ephemeralStorageLimit:   "5Gi",
			memoryRequest:           "4Gi",
			memoryLimit:             "7Gi",
			cpuRequest:              "500m",
			cpuLimit:                "1800m",
		}
	case "gemma-3-1b-it", "gemma-3-1b-it-q4_k_m", "gemma-3-1b-it-q4_k_m.gguf":
		name := trimmed
		if name == "" {
			name = "gemma-3-1b-it"
		}
		return modelSelection{
			name: name,
			file: "gemma-3-1b-it-Q4_K_M.gguf",
			url:  "https://huggingface.co/ggml-org/gemma-3-1b-it-GGUF/resolve/main/gemma-3-1b-it-Q4_K_M.gguf?download=true",
		}
	case "gemma-3-4b-it", "gemma-3-4b-it-q4_k_m", "gemma-3-4b-it-q4_k_m.gguf":
		name := trimmed
		if name == "" {
			name = "gemma-3-4b-it"
		}
		return modelSelection{
			name: name,
			file: "gemma-3-4b-it-Q4_K_M.gguf",
			url:  "https://huggingface.co/ggml-org/gemma-3-4b-it-GGUF/resolve/main/gemma-3-4b-it-Q4_K_M.gguf?download=true",
		}
	case "gemma-3-12b-it", "gemma-3-12b-it-q4_k_m", "gemma-3-12b-it-q4_k_m.gguf":
		name := trimmed
		if name == "" {
			name = "gemma-3-12b-it"
		}
		return modelSelection{
			name: name,
			file: "gemma-3-12b-it-Q4_K_M.gguf",
			url:  "https://huggingface.co/ggml-org/gemma-3-12b-it-GGUF/resolve/main/gemma-3-12b-it-Q4_K_M.gguf?download=true",
		}
	case "phi-2":
		name := trimmed
		if name == "" {
			name = "phi-2"
		}
		return modelSelection{
			name: name,
			file: "phi-2.Q4_0.gguf",
			url:  "https://huggingface.co/TheBloke/phi-2-GGUF/resolve/main/phi-2.Q4_0.gguf?download=true",
		}
	case "tinyllama-1.1b-chat-v1.0", tinyLlamaModel, "", "default":
		return modelSelection{
			name: trimmed,
			file: "tinyllama.gguf",
			url:  "https://huggingface.co/TheBloke/TinyLlama-1.1B-Chat-v1.0-GGUF/resolve/main/tinyllama-1.1b-chat-v1.0.Q4_K_M.gguf?download=true",
		}
	default:
		return modelSelection{
			name: trimmed,
			file: "tinyllama.gguf",
			url:  "https://huggingface.co/TheBloke/TinyLlama-1.1B-Chat-v1.0-GGUF/resolve/main/tinyllama-1.1b-chat-v1.0.Q4_K_M.gguf?download=true",
		}
	}
}

func (r *LLMInstanceReconciler) reconcileDeployment(ctx context.Context, inst *llmv1alpha1.LLMInstance, labels map[string]string, model modelSelection) error {
	logger := log.FromContext(ctx)
	deployName := fmt.Sprintf("%s-llama", inst.Name)
	desiredReplicas := inst.Spec.Replicas
	if desiredReplicas <= 0 {
		desiredReplicas = 1
	}

	var existing appsv1.Deployment
	key := client.ObjectKey{Namespace: inst.Namespace, Name: deployName}
	if err := r.Get(ctx, key, &existing); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		deploy := buildDeployment(inst, labels, desiredReplicas, model)
		if err := ctrl.SetControllerReference(inst, &deploy, r.Scheme); err != nil {
			return err
		}
		if err := r.Create(ctx, &deploy); err != nil {
			return err
		}
		logger.Info("created llama.cpp Deployment", "name", deployName)
		return nil
	}

	if !ownsLLMResource(inst, &existing) {
		return errSlugBackendOwnership
	}
	replicasChanged, previousReplicas := ensureDeploymentReplicas(&existing, desiredReplicas)
	modelChanged := ensureDeploymentModel(&existing, model)
	dnsPolicyChanged := ensureDeploymentDNSPolicy(&existing, effectiveDNSPolicy(inst))
	if !replicasChanged && !modelChanged && !dnsPolicyChanged {
		return nil
	}
	if err := r.Update(ctx, &existing); err != nil {
		return err
	}
	if replicasChanged {
		logger.Info("updated Deployment replicas", "name", deployName, "from", previousReplicas, "to", desiredReplicas)
	}
	if modelChanged {
		logger.Info("updated Deployment model configuration", "name", deployName, "model", model.name, "path", model.path())
	}
	if dnsPolicyChanged {
		logger.Info("updated Deployment DNS policy", "name", deployName, "dnsPolicy", effectiveDNSPolicy(inst))
	}
	return nil
}

func llamaModelVolume() corev1.Volume {
	return corev1.Volume{
		Name: "models-volume",
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
}

func llamaInitContainer(model modelSelection) corev1.Container {
	container := corev1.Container{
		Name:    "download-model",
		Image:   "curlimages/curl:8.8.0",
		Command: []string{"/bin/sh", "-c"},
		Args:    []string{modelDownloadCommand(model)},
		VolumeMounts: []corev1.VolumeMount{{
			Name:      "models-volume",
			MountPath: "/models",
		}},
	}
	if model.ephemeralStorageRequest != "" {
		container.Resources.Requests = corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse(model.ephemeralStorageRequest)}
	}
	if model.ephemeralStorageLimit != "" {
		container.Resources.Limits = corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse(model.ephemeralStorageLimit)}
	}
	return container
}

func modelDownloadCommand(model modelSelection) string {
	if model.sha256 != "" {
		temporaryPath := model.path() + ".partial"
		curlCommand := "curl --fail --location --retry 10 --retry-all-errors --retry-delay 5 --retry-max-time 600 --connect-timeout 30"
		return fmt.Sprintf(
			"if [ -f %s ] && printf '%s  %s\\n' | sha256sum -c -; then exit 0; fi; "+
				"rm -f %s; (%s --continue-at - --output %s %s || (rm -f %s && %s --output %s %s)) && "+
				"if printf '%s  %s\\n' | sha256sum -c -; then mv %s %s; else rm -f %s; exit 1; fi",
			model.path(), model.sha256, model.path(), model.path(), curlCommand, temporaryPath, model.url,
			temporaryPath, curlCommand, temporaryPath, model.url,
			model.sha256, temporaryPath, temporaryPath, model.path(), temporaryPath,
		)
	}
	command := fmt.Sprintf(
		"curl --fail --location --retry 10 --retry-all-errors --retry-delay 5 --retry-max-time 600 --connect-timeout 30 --continue-at - --output %s %s",
		model.path(),
		model.url,
	)
	return command
}

func llamaServerContainer(model modelSelection, extraArgs ...string) corev1.Container {
	modelPath := model.path()
	args := append([]string{
		"-m", modelPath,
		"--port", "8000",
		"--host", "0.0.0.0",
	}, model.serverArgs...)
	args = append(args, extraArgs...)
	container := corev1.Container{
		Name:           "llama-cpp-server",
		Image:          llamaServerImage,
		Command:        []string{"/app/llama-server"},
		Args:           args,
		Env:            []corev1.EnvVar{{Name: "MODEL_PATH", Value: modelPath}},
		Ports:          []corev1.ContainerPort{{ContainerPort: 8000, Protocol: corev1.ProtocolTCP}},
		ReadinessProbe: llmReadinessProbe(),
		LivenessProbe:  llmLivenessProbe(),
		VolumeMounts: []corev1.VolumeMount{{
			Name:      "models-volume",
			MountPath: "/models",
		}},
	}
	if model.cpuRequest != "" || model.memoryRequest != "" {
		container.Resources.Requests = corev1.ResourceList{}
		if model.cpuRequest != "" {
			container.Resources.Requests[corev1.ResourceCPU] = resource.MustParse(model.cpuRequest)
		}
		if model.memoryRequest != "" {
			container.Resources.Requests[corev1.ResourceMemory] = resource.MustParse(model.memoryRequest)
		}
	}
	if model.cpuLimit != "" || model.memoryLimit != "" {
		container.Resources.Limits = corev1.ResourceList{}
		if model.cpuLimit != "" {
			container.Resources.Limits[corev1.ResourceCPU] = resource.MustParse(model.cpuLimit)
		}
		if model.memoryLimit != "" {
			container.Resources.Limits[corev1.ResourceMemory] = resource.MustParse(model.memoryLimit)
		}
	}
	return container
}

func buildDeployment(inst *llmv1alpha1.LLMInstance, labels map[string]string, replicas int32, model modelSelection) appsv1.Deployment {
	volume := llamaModelVolume()
	initContainer := llamaInitContainer(model)
	container := llamaServerContainer(model)

	return appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-llama", inst.Name),
			Namespace: inst.Namespace,
			Labels:    copyStringMap(labels),
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: copyStringMap(labels)},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: copyStringMap(labels)},
				Spec: corev1.PodSpec{
					DNSPolicy:      effectiveDNSPolicy(inst),
					InitContainers: []corev1.Container{initContainer},
					Containers:     []corev1.Container{container},
					Volumes:        []corev1.Volume{volume},
				},
			},
		},
	}
}

func effectiveDNSPolicy(inst *llmv1alpha1.LLMInstance) corev1.DNSPolicy {
	if inst.Spec.DNSPolicy == corev1.DNSDefault {
		return corev1.DNSDefault
	}
	return corev1.DNSClusterFirst
}

func ensureDeploymentDNSPolicy(deploy *appsv1.Deployment, desired corev1.DNSPolicy) bool {
	if deploy.Spec.Template.Spec.DNSPolicy == desired {
		return false
	}
	deploy.Spec.Template.Spec.DNSPolicy = desired
	return true
}

func ensureDeploymentReplicas(deploy *appsv1.Deployment, desired int32) (bool, int32) {
	var current int32
	if deploy.Spec.Replicas != nil {
		current = *deploy.Spec.Replicas
	}
	if deploy.Spec.Replicas == nil || current != desired {
		deploy.Spec.Replicas = ptrTo(desired)
		return true, current
	}
	return false, current
}

func ensureDeploymentModel(deploy *appsv1.Deployment, model modelSelection, extraArgs ...string) bool {
	updated := false
	modelPath := model.path()
	desiredInitArg := modelDownloadCommand(model)
	desiredInit := llamaInitContainer(model)
	for i := range deploy.Spec.Template.Spec.InitContainers {
		c := &deploy.Spec.Template.Spec.InitContainers[i]
		if c.Name != "download-model" {
			continue
		}
		if len(c.Args) != 1 || c.Args[0] != desiredInitArg {
			c.Args = []string{desiredInitArg}
			updated = true
		}
		if !apiequality.Semantic.DeepEqual(c.Resources, desiredInit.Resources) {
			c.Resources = desiredInit.Resources
			updated = true
		}
	}

	desiredArgs := append([]string{"-m", modelPath, "--port", "8000", "--host", "0.0.0.0"}, model.serverArgs...)
	desiredArgs = append(desiredArgs, extraArgs...)
	desiredServer := llamaServerContainer(model, extraArgs...)
	for i := range deploy.Spec.Template.Spec.Containers {
		c := &deploy.Spec.Template.Spec.Containers[i]
		if c.Name != "llama-cpp-server" {
			continue
		}
		if c.Image != desiredServer.Image {
			c.Image = desiredServer.Image
			updated = true
		}
		hasEnv := false
		for j := range c.Env {
			env := &c.Env[j]
			if env.Name != "MODEL_PATH" {
				continue
			}
			hasEnv = true
			if env.Value != modelPath {
				env.Value = modelPath
				updated = true
			}
		}
		if !hasEnv {
			c.Env = append(c.Env, corev1.EnvVar{Name: "MODEL_PATH", Value: modelPath})
			updated = true
		}
		if !stringSliceEqual(c.Args, desiredArgs) {
			c.Args = desiredArgs
			updated = true
		}
		if !apiequality.Semantic.DeepEqual(c.Resources, desiredServer.Resources) {
			c.Resources = desiredServer.Resources
			updated = true
		}
		if ensureLLMContainerProbes(c) {
			updated = true
		}
	}

	return updated
}

func llmReadinessProbe() *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path: "/health",
				Port: intstr.FromInt(8000),
			},
		},
		PeriodSeconds:    5,
		TimeoutSeconds:   2,
		FailureThreshold: 6,
	}
}

func llmLivenessProbe() *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path: "/health",
				Port: intstr.FromInt(8000),
			},
		},
		InitialDelaySeconds: 20,
		PeriodSeconds:       10,
		TimeoutSeconds:      2,
		FailureThreshold:    6,
	}
}

func ensureLLMContainerProbes(c *corev1.Container) bool {
	updated := false
	if c.ReadinessProbe == nil ||
		c.ReadinessProbe.HTTPGet == nil ||
		c.ReadinessProbe.HTTPGet.Path != "/health" ||
		c.ReadinessProbe.HTTPGet.Port.IntValue() != 8000 {
		c.ReadinessProbe = llmReadinessProbe()
		updated = true
	}
	if c.LivenessProbe == nil ||
		c.LivenessProbe.HTTPGet == nil ||
		c.LivenessProbe.HTTPGet.Path != "/health" ||
		c.LivenessProbe.HTTPGet.Port.IntValue() != 8000 {
		c.LivenessProbe = llmLivenessProbe()
		updated = true
	}
	return updated
}

func stringSliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func ptrTo[T any](v T) *T {
	return &v
}

func (r *LLMInstanceReconciler) reconcileService(ctx context.Context, inst *llmv1alpha1.LLMInstance, labels map[string]string, svcName string) error {
	logger := log.FromContext(ctx)
	var svc corev1.Service
	key := client.ObjectKey{Namespace: inst.Namespace, Name: svcName}
	if err := r.Get(ctx, key, &svc); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		service := corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      svcName,
				Namespace: inst.Namespace,
				Labels:    copyStringMap(labels),
			},
			Spec: corev1.ServiceSpec{
				Selector: copyStringMap(labels),
				Ports: []corev1.ServicePort{{
					Name:       "http",
					Port:       8000,
					TargetPort: intstr.FromInt(8000),
					Protocol:   corev1.ProtocolTCP,
				}},
			},
		}
		if err := ctrl.SetControllerReference(inst, &service, r.Scheme); err != nil {
			return err
		}
		if err := r.Create(ctx, &service); err != nil {
			return err
		}
		logger.Info("created llama.cpp Service", "name", svcName)
		return nil
	}
	if !ownsLLMResource(inst, &svc) {
		return errSlugBackendOwnership
	}
	return nil
}

func (r *LLMInstanceReconciler) reconcileStripMiddleware(ctx context.Context, inst *llmv1alpha1.LLMInstance, labels map[string]string, svcName, pathPrefix string) error {
	logger := log.FromContext(ctx)
	mwName := stripMiddlewareName(svcName)
	mw := &unstructured.Unstructured{}
	mw.SetGroupVersionKind(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"})
	key := client.ObjectKey{Namespace: inst.Namespace, Name: mwName}
	if err := r.Get(ctx, key, mw); err != nil {
		if meta.IsNoMatchError(err) || strings.Contains(err.Error(), "no matches for kind \"Middleware\"") {
			logger.Info("Traefik Middleware CRD not found; skipping middleware creation", "error", err.Error())
			return nil
		}
		if !apierrors.IsNotFound(err) {
			return err
		}
		newMW := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "traefik.io/v1alpha1",
			"kind":       "Middleware",
			"metadata": map[string]interface{}{
				"name":      mwName,
				"namespace": inst.Namespace,
				"labels":    copyInterfaceMap(labels),
			},
			"spec": map[string]interface{}{
				"stripPrefix": map[string]interface{}{
					"prefixes": []interface{}{pathPrefix},
				},
			},
		}}
		if err := ctrl.SetControllerReference(inst, newMW, r.Scheme); err != nil {
			return err
		}
		if err := r.Create(ctx, newMW); err != nil {
			return err
		}
		logger.Info("created Traefik Middleware for prefix strip", "name", mwName, "path", pathPrefix)
		return nil
	}
	if !ownsLLMResource(inst, mw) {
		return fmt.Errorf("%w: refusing to update foreign strip middleware", errSlugRejection)
	}
	current, _, err := unstructured.NestedStringSlice(mw.Object, "spec", "stripPrefix", "prefixes")
	if err != nil {
		return fmt.Errorf("%w: invalid strip middleware: %w", errSlugRejection, err)
	}
	if len(current) == 1 && current[0] == pathPrefix {
		return nil
	}
	if err := unstructured.SetNestedStringSlice(mw.Object, []string{pathPrefix}, "spec", "stripPrefix", "prefixes"); err != nil {
		return fmt.Errorf("%w: invalid strip middleware: %w", errSlugRejection, err)
	}
	return r.Update(ctx, mw)
}

func (r *LLMInstanceReconciler) upgradeExistingAuthMiddleware(ctx context.Context, inst *llmv1alpha1.LLMInstance) error {
	if inst.IsBYOC() {
		return nil
	}
	selection, err := r.selectSlug(inst)
	if err != nil {
		return err
	}
	slug := selection.Slug
	svcName := fmt.Sprintf("%s-llama", inst.Name)
	return r.reconcileAuthMiddleware(ctx, inst, llamaLabels(inst.Name), svcName, slug, false)
}

func (r *LLMInstanceReconciler) reconcileForwardAuthMiddleware(ctx context.Context, inst *llmv1alpha1.LLMInstance, labels map[string]string, svcName, slug string) error {
	return r.reconcileAuthMiddleware(ctx, inst, labels, svcName, slug, true)
}

func (r *LLMInstanceReconciler) reconcileAuthMiddleware(ctx context.Context, inst *llmv1alpha1.LLMInstance, labels map[string]string, svcName, slug string, createIfMissing bool) error {
	if inst.UID == "" {
		return fmt.Errorf("%w: cannot bind forwardAuth to an instance without a UID", errSlugRejection)
	}
	query := url.Values{
		"namespace": {inst.Namespace}, "instance": {inst.Name},
		"uid": {string(inst.UID)}, "slug": {slug},
	}
	authAddr := strings.TrimRight(r.AuthServiceURL, "/") + "/auth/verify?" + query.Encode()
	mw := &unstructured.Unstructured{}
	mw.SetGroupVersionKind(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"})
	key := client.ObjectKey{Namespace: inst.Namespace, Name: authMiddlewareName(svcName)}
	err := r.Get(ctx, key, mw)
	if meta.IsNoMatchError(err) || (err != nil && strings.Contains(err.Error(), "no matches for kind \"Middleware\"")) {
		log.FromContext(ctx).Info("Traefik Middleware CRD not found; skipping forwardAuth middleware creation")
		return nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	creating := apierrors.IsNotFound(err)
	if creating && !createIfMissing {
		return nil
	}
	if creating {
		mw.SetName(key.Name)
		mw.SetNamespace(key.Namespace)
		mw.SetLabels(labels)
		if err := ctrl.SetControllerReference(inst, mw, r.Scheme); err != nil {
			return err
		}
	} else if !ownsLLMResource(inst, mw) {
		return fmt.Errorf("%w: refusing to update forwardAuth middleware %s: not owned by this LLMInstance", errSlugRejection, key)
	}
	current, _, err := unstructured.NestedMap(mw.Object, "spec", "forwardAuth")
	if err != nil {
		return fmt.Errorf("%w: invalid forwardAuth middleware: %w", errSlugRejection, err)
	}
	// Preserve unrelated forwardAuth options while enforcing the auth binding.
	desired := make(map[string]interface{}, len(current)+3)
	for key, value := range current {
		desired[key] = value
	}
	desired["address"] = authAddr
	desired["trustForwardHeader"] = false
	desired["authResponseHeaders"] = []interface{}{}
	if !creating && apiequality.Semantic.DeepEqual(current, desired) {
		return nil
	}
	if err := unstructured.SetNestedMap(mw.Object, desired, "spec", "forwardAuth"); err != nil {
		return fmt.Errorf("%w: invalid forwardAuth middleware: %w", errSlugRejection, err)
	}
	if creating {
		return r.Create(ctx, mw)
	}
	// Upgrade existing slug-only middlewares too; create-only reconciliation
	// would leave deployed routes unable to use the new authentication contract.
	return r.Update(ctx, mw)
}

func (r *LLMInstanceReconciler) reconcileIngress(ctx context.Context, inst *llmv1alpha1.LLMInstance, labels map[string]string, svcName, pathPrefix string) error {
	logger := log.FromContext(ctx)
	ingressName := svcName
	if err := r.checkSlugRoute(ctx, inst, strings.TrimPrefix(pathPrefix, "/llm/")); err != nil {
		return err
	}
	var ing networkingv1.Ingress
	key := client.ObjectKey{Namespace: inst.Namespace, Name: ingressName}
	if err := r.Get(ctx, key, &ing); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}

		newIngress := r.buildDesiredIngress(inst, labels, svcName, pathPrefix)
		if err := ctrl.SetControllerReference(inst, newIngress, r.Scheme); err != nil {
			return err
		}
		if err := r.Create(ctx, newIngress); err != nil {
			return err
		}
		logger.Info("created Ingress for llama.cpp", "name", ingressName)
		return nil
	}

	if !ownsSlugIngress(inst, &ing) {
		return errSlugRouteOwnership
	}
	isHTTPS := strings.EqualFold(r.PublicScheme, "https")
	desiredEntry := r.desiredIngressEntryPoints(isHTTPS)
	desiredMiddleware := desiredMiddlewareAnnotation(inst.Namespace, svcName)

	updated := r.ensureIngressAnnotations(&ing, desiredMiddleware, desiredEntry, isHTTPS)
	if r.applyExtraIngressAnnotations(&ing, true) {
		updated = true
	}
	if r.ensureIngressClass(&ing) {
		updated = true
	}
	if r.ensureIngressHTTPRule(&ing, pathPrefix, svcName) {
		updated = true
	}
	if r.ensureIngressTLS(&ing, isHTTPS) {
		updated = true
	}

	if !updated {
		return nil
	}
	if err := r.Update(ctx, &ing); err != nil {
		return err
	}
	logger.Info("updated Ingress to desired configuration", "ingress", ingressName)
	return nil
}

func (r *LLMInstanceReconciler) buildDesiredIngress(inst *llmv1alpha1.LLMInstance, labels map[string]string, svcName, pathPrefix string) *networkingv1.Ingress {
	className := "traefik"
	pathType := networkingv1.PathTypePrefix
	isHTTPS := strings.EqualFold(r.PublicScheme, "https")
	desiredEntry := r.desiredIngressEntryPoints(isHTTPS)
	ingress := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svcName,
			Namespace: inst.Namespace,
			Labels:    copyStringMap(labels),
			Annotations: map[string]string{
				"traefik.ingress.kubernetes.io/router.entrypoints": desiredEntry,
				"traefik.ingress.kubernetes.io/router.middlewares": desiredMiddlewareAnnotation(inst.Namespace, svcName),
			},
		},
		Spec: networkingv1.IngressSpec{
			IngressClassName: &className,
			Rules: []networkingv1.IngressRule{{
				Host: r.PublicHost,
				IngressRuleValue: networkingv1.IngressRuleValue{
					HTTP: &networkingv1.HTTPIngressRuleValue{
						Paths: []networkingv1.HTTPIngressPath{{
							Path:     pathPrefix,
							PathType: &pathType,
							Backend: networkingv1.IngressBackend{
								Service: &networkingv1.IngressServiceBackend{
									Name: svcName,
									Port: networkingv1.ServiceBackendPort{Number: 8000},
								},
							},
						}},
					},
				},
			}},
			TLS: func() []networkingv1.IngressTLS {
				if !isHTTPS {
					return nil
				}
				desiredTLS := strings.TrimSpace(r.TLSSecretName)
				if desiredTLS == "" {
					return nil
				}
				return []networkingv1.IngressTLS{{
					Hosts:      []string{r.PublicHost},
					SecretName: desiredTLS,
				}}
			}(),
		},
	}
	r.applyExtraIngressAnnotations(ingress, false)
	r.ensureIngressHTTPRule(ingress, pathPrefix, svcName)
	return ingress
}

func (r *LLMInstanceReconciler) desiredIngressEntryPoints(isHTTPS bool) string {
	if isHTTPS {
		return "websecure,web"
	}
	return "web"
}

func (r *LLMInstanceReconciler) ensureIngressAnnotations(ing *networkingv1.Ingress, desiredMiddleware, desiredEntry string, isHTTPS bool) bool {
	updated := false
	if ing.Annotations == nil {
		ing.Annotations = map[string]string{}
	}
	if ing.Annotations["traefik.ingress.kubernetes.io/router.middlewares"] != desiredMiddleware {
		ing.Annotations["traefik.ingress.kubernetes.io/router.middlewares"] = desiredMiddleware
		updated = true
	}
	if ing.Annotations["traefik.ingress.kubernetes.io/router.entrypoints"] != desiredEntry {
		ing.Annotations["traefik.ingress.kubernetes.io/router.entrypoints"] = desiredEntry
		updated = true
	}
	if isHTTPS {
		if ing.Annotations["traefik.ingress.kubernetes.io/router.tls"] != byocBootstrapTrue {
			ing.Annotations["traefik.ingress.kubernetes.io/router.tls"] = byocBootstrapTrue
			updated = true
		}
	} else if _, exists := ing.Annotations["traefik.ingress.kubernetes.io/router.tls"]; exists {
		delete(ing.Annotations, "traefik.ingress.kubernetes.io/router.tls")
		updated = true
	}
	return updated
}

func (r *LLMInstanceReconciler) applyExtraIngressAnnotations(ing *networkingv1.Ingress, override bool) bool {
	if len(r.ExtraIngressAnnotations) == 0 {
		return false
	}
	if ing.Annotations == nil {
		ing.Annotations = map[string]string{}
	}
	updated := false
	for k, v := range r.ExtraIngressAnnotations {
		current, exists := ing.Annotations[k]
		if !exists || override {
			ing.Annotations[k] = v
			updated = true
			continue
		}
		if current != v {
			ing.Annotations[k] = v
			updated = true
		}
	}
	return updated
}

func (r *LLMInstanceReconciler) ensureIngressClass(ing *networkingv1.Ingress) bool {
	className := "traefik"
	if ing.Spec.IngressClassName == nil || *ing.Spec.IngressClassName != className {
		ing.Spec.IngressClassName = &className
		return true
	}
	return false
}

func (r *LLMInstanceReconciler) ensureIngressHTTPRule(ing *networkingv1.Ingress, pathPrefix, svcName string) bool {
	desired := r.slugIngressRules(pathPrefix, svcName)
	changed := !apiequality.Semantic.DeepEqual(ing.Spec.Rules, desired) || ing.Spec.DefaultBackend != nil
	ing.Spec.Rules, ing.Spec.DefaultBackend = desired, nil
	// An override can turn the exact root path back into an unsafe raw prefix.
	if _, exists := ing.Annotations["traefik.ingress.kubernetes.io/router.pathmatcher"]; exists {
		delete(ing.Annotations, "traefik.ingress.kubernetes.io/router.pathmatcher")
		changed = true
	}
	return changed
}

func (r *LLMInstanceReconciler) ensureIngressTLS(ing *networkingv1.Ingress, isHTTPS bool) bool {
	desiredTLS := strings.TrimSpace(r.TLSSecretName)
	if !isHTTPS || desiredTLS == "" {
		return false
	}
	if len(ing.Spec.TLS) == 0 || ing.Spec.TLS[0].SecretName != desiredTLS || len(ing.Spec.TLS[0].Hosts) == 0 || ing.Spec.TLS[0].Hosts[0] != r.PublicHost {
		ing.Spec.TLS = []networkingv1.IngressTLS{{
			Hosts:      []string{r.PublicHost},
			SecretName: desiredTLS,
		}}
		return true
	}
	return false
}

func desiredMiddlewareAnnotation(namespace, svcName string) string {
	return fmt.Sprintf("%s-%s@kubernetescrd,%s-%s@kubernetescrd", namespace, authMiddlewareName(svcName), namespace, stripMiddlewareName(svcName))
}

func stripMiddlewareName(svcName string) string {
	return fmt.Sprintf("%s-strip", svcName)
}

func authMiddlewareName(svcName string) string {
	return fmt.Sprintf("%s-auth", svcName)
}

func deploymentReadiness(deploy *appsv1.Deployment, deployName string) (bool, string, string) {
	desiredReplicas := int32(1)
	if deploy.Spec.Replicas != nil && *deploy.Spec.Replicas > 0 {
		desiredReplicas = *deploy.Spec.Replicas
	}

	if deploy.Status.ObservedGeneration < deploy.Generation {
		return false, "DeploymentProgressing", fmt.Sprintf("Deployment %q has not observed latest generation", deployName)
	}
	if deploy.Status.UpdatedReplicas < desiredReplicas {
		return false, "DeploymentProgressing", fmt.Sprintf("Deployment %q updated replicas %d/%d", deployName, deploy.Status.UpdatedReplicas, desiredReplicas)
	}
	if deploy.Status.ReadyReplicas < desiredReplicas {
		return false, "DeploymentNotReady", fmt.Sprintf("Deployment %q ready replicas %d/%d", deployName, deploy.Status.ReadyReplicas, desiredReplicas)
	}
	if deploy.Status.AvailableReplicas < desiredReplicas {
		return false, "DeploymentNotAvailable", fmt.Sprintf("Deployment %q available replicas %d/%d", deployName, deploy.Status.AvailableReplicas, desiredReplicas)
	}
	return true, "", ""
}

func (r *LLMInstanceReconciler) evaluateInstanceReadiness(ctx context.Context, inst *llmv1alpha1.LLMInstance, svcName string) (bool, string, string, error) {
	deployName := fmt.Sprintf("%s-llama", inst.Name)
	var deploy appsv1.Deployment
	if err := r.Get(ctx, client.ObjectKey{Namespace: inst.Namespace, Name: deployName}, &deploy); err != nil {
		if apierrors.IsNotFound(err) {
			return false, "DeploymentNotFound", fmt.Sprintf("Deployment %q not found", deployName), nil
		}
		return false, "", "", err
	}

	if ready, reason, message := deploymentReadiness(&deploy, deployName); !ready {
		return false, reason, message, nil
	}

	endpointsReady, message, err := r.serviceHasReadyEndpoints(ctx, inst.Namespace, svcName, 8000)
	if err != nil {
		return false, "", "", err
	}
	if !endpointsReady {
		return false, "ServiceEndpointsMissing", message, nil
	}

	probeURL := r.serviceProbeURL(inst.Namespace, svcName, 8000, "/health")
	if err := r.runServiceHealthCheck(ctx, probeURL); err != nil {
		return false, "HealthCheckFailed", fmt.Sprintf("Service probe failed for %s: %v", probeURL, err), nil
	}

	return true, "Provisioned", "LLM instance is ready", nil
}

func (r *LLMInstanceReconciler) serviceHasReadyEndpoints(ctx context.Context, namespace, serviceName string, expectedPort int32) (bool, string, error) {
	var slices discoveryv1.EndpointSliceList
	if err := r.List(ctx, &slices,
		client.InNamespace(namespace),
		client.MatchingLabels{discoveryv1.LabelServiceName: serviceName},
	); err != nil {
		return false, "", err
	}
	if len(slices.Items) == 0 {
		return false, fmt.Sprintf("EndpointSlices for Service %q not found", serviceName), nil
	}
	for i := range slices.Items {
		if endpointSliceHasReadyPort(&slices.Items[i], expectedPort) {
			return true, "", nil
		}
	}
	return false, fmt.Sprintf("Service %q has no ready endpoints on port %d", serviceName, expectedPort), nil
}

// endpointSliceHasReadyPort reports whether the slice serves expectedPort with at least one ready endpoint.
func endpointSliceHasReadyPort(slice *discoveryv1.EndpointSlice, expectedPort int32) bool {
	servesPort := false
	for _, port := range slice.Ports {
		if port.Port != nil && *port.Port == expectedPort {
			servesPort = true
			break
		}
	}
	if !servesPort {
		return false
	}
	for _, endpoint := range slice.Endpoints {
		// The EndpointSlice API defines an unset ready condition as ready.
		if endpoint.Conditions.Ready == nil || *endpoint.Conditions.Ready {
			return true
		}
	}
	return false
}

func (r *LLMInstanceReconciler) serviceProbeURL(namespace, serviceName string, port int32, path string) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d%s", serviceName, namespace, port, path)
}

func (r *LLMInstanceReconciler) runServiceHealthCheck(ctx context.Context, targetURL string) error {
	checker := r.ServiceHealthChecker
	if checker == nil {
		checker = defaultServiceHealthChecker
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return checker(probeCtx, targetURL)
}

func defaultServiceHealthChecker(ctx context.Context, targetURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}
	httpClient := &http.Client{CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("unexpected status code %d", resp.StatusCode)
	}
	return nil
}

func (r *LLMInstanceReconciler) rejectModelSettings(ctx context.Context, inst *llmv1alpha1.LLMInstance, message string) error {
	previous := inst.Status.DeepCopy()
	meta.SetStatusCondition(&inst.Status.Conditions, metav1.Condition{
		Type: byocCertificateReadyState, Status: metav1.ConditionFalse, Reason: "ModelSettingsRejected",
		Message: message, ObservedGeneration: inst.Generation,
	})
	inst.Status.Phase = "Rejected"
	inst.Status.Endpoint = ""
	inst.Status.ObservedGeneration = inst.Generation
	if apiequality.Semantic.DeepEqual(*previous, inst.Status) {
		return nil
	}
	return r.Status().Update(ctx, inst)
}

func (r *LLMInstanceReconciler) updateProvisioningStatus(ctx context.Context, inst *llmv1alpha1.LLMInstance, endpoint, reason, message string) error {
	notReadyCond := metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionFalse,
		ObservedGeneration: inst.Generation,
		Reason:             reason,
		Message:            message,
	}
	meta.SetStatusCondition(&inst.Status.Conditions, notReadyCond)
	inst.Status.Phase = "Provisioning"
	inst.Status.Endpoint = endpoint
	inst.Status.ObservedGeneration = inst.Generation
	return r.Status().Update(ctx, inst)
}

func (r *LLMInstanceReconciler) updateReadyStatus(ctx context.Context, inst *llmv1alpha1.LLMInstance, endpoint string) error {
	readyCond := metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: inst.Generation,
		Reason:             "Provisioned",
		Message:            "LLM instance is ready",
	}

	meta.SetStatusCondition(&inst.Status.Conditions, readyCond)
	inst.Status.Phase = "Ready"
	inst.Status.Endpoint = endpoint
	inst.Status.ObservedGeneration = inst.Generation
	return r.Status().Update(ctx, inst)
}

func (r *LLMInstanceReconciler) instanceEndpoint(slug string) string {
	scheme := r.PublicScheme
	if scheme == "" {
		scheme = "http"
	}
	if strings.TrimSpace(r.PublicHost) == "" || strings.TrimSpace(slug) == "" {
		return ""
	}
	return fmt.Sprintf("%s://%s/llm/%s", scheme, r.PublicHost, slug)
}

func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func copyInterfaceMap(in map[string]string) map[string]interface{} {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]interface{}, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// SetupWithManager sets up the controller with the Manager.
func (r *LLMInstanceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&llmv1alpha1.LLMInstance{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&networkingv1.Ingress{}).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.findInstancesForSecret),
		).
		Complete(r)
}

func (r *LLMInstanceReconciler) finalizeLLMInstance(ctx context.Context, inst *llmv1alpha1.LLMInstance, req ctrl.Request) error {
	const finalizerName = "llm.privatellms.msp/llminstance-finalizer"

	if ctrlutil.ContainsFinalizer(inst, finalizerName) {
		// BYOC objects live on a remote cluster where ownerRefs GC cannot
		// reach; remove them explicitly (best-effort).
		if inst.IsBYOC() || inst.Status.ActiveBYOCKubeconfigSecretName != "" {
			if err := r.cleanupBYOC(ctx, inst); err != nil {
				return err
			}
		}
		// Attempt to remove owned resources via ownerRefs GC; nothing to do explicitly
		// Remove finalizer with small retry window to avoid blocking deletion
		for i := 0; i < 3; i++ {
			ctrlutil.RemoveFinalizer(inst, finalizerName)
			if err := r.Update(ctx, inst); err != nil {
				if apierrors.IsNotFound(err) {
					break
				}
				if apierrors.IsConflict(err) {
					fresh, ok, gerr := r.getInstance(ctx, req.NamespacedName)
					if gerr != nil || !ok {
						break
					}
					inst = fresh
					continue
				}
				return err
			}
			break
		}
	}
	return nil

}
