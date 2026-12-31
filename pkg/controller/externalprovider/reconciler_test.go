/*
Copyright 2026 The opendatahub.io Authors.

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

package externalprovider

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	inferencev1alpha1 "github.com/opendatahub-io/ai-gateway-payload-processing/api/inference/v1alpha1"
	ctrlcommon "github.com/opendatahub-io/ai-gateway-payload-processing/pkg/controller/common"
)

var (
	k8sClient   client.Client
	cacheReader client.Reader
	testEnv     *envtest.Environment
	ctx         context.Context
	cancel      context.CancelFunc

	serviceEntryGVK = schema.GroupVersionKind{
		Group: "networking.istio.io", Version: "v1", Kind: "ServiceEntry",
	}
	destinationRuleGVK = schema.GroupVersionKind{
		Group: "networking.istio.io", Version: "v1", Kind: "DestinationRule",
	}
)

func TestMain(m *testing.M) {
	ctrl.SetLogger(zap.New(zap.WriteTo(os.Stderr), zap.UseDevMode(true)))

	ctx, cancel = context.WithCancel(context.Background())

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(inferencev1alpha1.AddToScheme(scheme))

	testEnv = &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "..", "config", "crd", "bases"),
			filepath.Join("..", "..", "..", "test", "testdata", "crds", "istio"),
		},
		Scheme: scheme,
	}

	cfg, err := testEnv.Start()
	if err != nil {
		panic(err)
	}

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		panic(err)
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		panic(err)
	}

	if err := (&Reconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		panic(err)
	}
	cacheReader = mgr.GetClient()

	go func() {
		if err := mgr.Start(ctx); err != nil {
			panic(err)
		}
	}()

	code := m.Run()

	cancel()
	if err := testEnv.Stop(); err != nil {
		panic(err)
	}
	os.Exit(code)
}

// --- helpers ---

func createTestNamespace(t *testing.T) string {
	t.Helper()
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "test-ep-"},
	}
	require.NoError(t, k8sClient.Create(ctx, ns))
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, ns)
	})
	return ns.Name
}

func createSecret(t *testing.T, name, namespace string) {
	t.Helper()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Data:       map[string][]byte{"api-key": []byte("test-key")},
	}
	require.NoError(t, k8sClient.Create(ctx, secret))
}

func newExternalProvider(name, namespace, endpoint, secretName string) *inferencev1alpha1.ExternalProvider {
	return &inferencev1alpha1.ExternalProvider{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: inferencev1alpha1.ExternalProviderSpec{
			Provider: "openai",
			Endpoint: endpoint,
			Auth: inferencev1alpha1.AuthConfig{
				Type:      "apikey",
				SecretRef: inferencev1alpha1.NameReference{Name: secretName},
			},
		},
	}
}

func waitForPhase(t *testing.T, name, namespace, expectedPhase string) {
	t.Helper()
	require.Eventually(t, func() bool {
		p := &inferencev1alpha1.ExternalProvider{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, p); err != nil {
			return false
		}
		return p.Status.Phase == expectedPhase
	}, 10*time.Second, 100*time.Millisecond, "expected phase %s", expectedPhase)
}

func getUnstructured(t *testing.T, gvk schema.GroupVersionKind, name, namespace string) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, obj))
	return obj
}

// --- test cases ---

func TestReconcile_CreatesResources(t *testing.T) {
	ns := createTestNamespace(t)
	createSecret(t, "openai-key", ns)

	provider := newExternalProvider("my-openai", ns, "api.openai.com", "openai-key")
	require.NoError(t, k8sClient.Create(ctx, provider))

	waitForPhase(t, "my-openai", ns, "Ready")

	// Verify Service
	svc := &corev1.Service{}
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "my-openai", Namespace: ns}, svc))
	assert.Equal(t, corev1.ServiceTypeExternalName, svc.Spec.Type)
	assert.Equal(t, "api.openai.com", svc.Spec.ExternalName)
	assert.Equal(t, int32(443), svc.Spec.Ports[0].Port)
	assert.Equal(t, managedByValue, svc.Labels[ctrlcommon.LabelManagedBy])

	// Verify ServiceEntry
	se := getUnstructured(t, serviceEntryGVK, "my-openai", ns)
	seSpec := se.Object["spec"].(map[string]any)
	hosts := seSpec["hosts"].([]any)
	assert.Equal(t, "api.openai.com", hosts[0])
	assert.Equal(t, "MESH_EXTERNAL", seSpec["location"])
	assert.Equal(t, "DNS", seSpec["resolution"])

	// Verify DestinationRule
	dr := getUnstructured(t, destinationRuleGVK, "my-openai", ns)
	drSpec := dr.Object["spec"].(map[string]any)
	assert.Equal(t, "api.openai.com", drSpec["host"])
	tp := drSpec["trafficPolicy"].(map[string]any)
	tlsCfg := tp["tls"].(map[string]any)
	assert.Equal(t, "SIMPLE", tlsCfg["mode"])

	// Verify status condition
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "my-openai", Namespace: ns}, provider))
	require.Len(t, provider.Status.Conditions, 1)
	assert.Equal(t, ctrlcommon.ConditionTypeReady, provider.Status.Conditions[0].Type)
	assert.Equal(t, metav1.ConditionTrue, provider.Status.Conditions[0].Status)
	assert.Equal(t, "Reconciled", provider.Status.Conditions[0].Reason)
}

func TestReconcile_RejectsForeignTransport(t *testing.T) {
	const name = "backend"
	previous := newExternalProvider(name, "", "old.example.com", "key")
	previous.UID = "previous-uid"
	rule := buildDestinationRule(previous.Spec.Endpoint, name, "", true, commonLabels(name))
	setUnstructuredOwner(previous, rule)

	for _, tc := range []struct {
		kind     string
		foreign  client.Object
		conflict string
	}{
		{
			kind: "Service",
			foreign: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec: corev1.ServiceSpec{
					Selector: map[string]string{"app": "simulator"},
					Ports:    []corev1.ServicePort{{Port: 8080}},
				},
			},
			conflict: ctrlcommon.LabelManagedBy,
		},
		{
			kind: "ServiceEntry",
			foreign: buildServiceEntry("other.example.com", name, "", 443, true,
				map[string]string{ctrlcommon.LabelManagedBy: "another-controller"}),
			conflict: ctrlcommon.LabelManagedBy,
		},
		{kind: "DestinationRule", foreign: rule, conflict: string(previous.UID)},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			ns := createTestNamespace(t)
			createSecret(t, "key", ns)
			tc.foreign.SetNamespace(ns)
			require.NoError(t, k8sClient.Create(ctx, tc.foreign))
			key := client.ObjectKeyFromObject(tc.foreign)
			provider := newExternalProvider(name, ns, "api.openai.com", "key")
			require.NoError(t, k8sClient.Create(ctx, provider))

			require.EventuallyWithT(t, func(c *assert.CollectT) {
				require.NoError(c, k8sClient.Get(ctx, key, provider))
				assert.Equal(c, "Failed", provider.Status.Phase)
				ready := meta.FindStatusCondition(provider.Status.Conditions, ctrlcommon.ConditionTypeReady)
				require.NotNil(c, ready)
				assert.Equal(c, metav1.ConditionFalse, ready.Status)
				assert.Equal(c, "ReconcileFailed", ready.Reason)
				assert.Contains(c, ready.Message, tc.kind)
				assert.Contains(c, ready.Message, key.String())
				assert.Contains(c, ready.Message, tc.conflict)
			}, 10*time.Second, 100*time.Millisecond)

			current := tc.foreign.DeepCopyObject().(client.Object)
			require.NoError(t, k8sClient.Get(ctx, key, current))
			assert.Equal(t, tc.foreign.GetResourceVersion(), current.GetResourceVersion())

			// Foreign resources may not trigger an owner watch. The retry must recover.
			require.NoError(t, k8sClient.Delete(ctx, tc.foreign))
			waitForPhase(t, name, ns, "Ready")
		})
	}
}

func TestReconcile_RepairsMissingController(t *testing.T) {
	ns := createTestNamespace(t)
	createSecret(t, "key", ns)
	provider := newExternalProvider("repair", ns, "api.openai.com", "key")
	svc := buildService(provider.Spec.Endpoint, provider.Name, ns, 443, commonLabels(provider.Name))
	require.NoError(t, k8sClient.Create(ctx, svc))
	require.NoError(t, k8sClient.Create(ctx, provider))
	waitForPhase(t, provider.Name, ns, "Ready")
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(provider), svc))
	assert.True(t, metav1.IsControlledBy(svc, provider))
}

func TestCleanupTransport_SkipsOtherController(t *testing.T) {
	ns := createTestNamespace(t)
	const name = "claimed"
	provider := newExternalProvider(name, ns, "api.openai.com", "key")
	provider.UID = "current-uid"
	previous := provider.DeepCopy()
	previous.UID = "previous-uid"
	svc := buildService(provider.Spec.Endpoint, name, ns, 443, commonLabels(name))
	svc.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(previous, inferencev1alpha1.GroupVersion.WithKind("ExternalProvider"))}
	rule := buildDestinationRule(provider.Spec.Endpoint, name, ns, true, commonLabels(name))
	setUnstructuredOwner(previous, rule)
	entry := buildServiceEntry(provider.Spec.Endpoint, name, ns, 443, true, commonLabels(name))
	setUnstructuredOwner(provider, entry)
	for _, obj := range []client.Object{svc, entry, rule} {
		require.NoError(t, k8sClient.Create(ctx, obj))
	}

	r := &Reconciler{Client: k8sClient}
	require.NoError(t, r.cleanupTransport(ctx, logr.Discard(), provider))
	key := client.ObjectKeyFromObject(provider)
	require.NoError(t, k8sClient.Get(ctx, key, svc))
	require.NoError(t, k8sClient.Get(ctx, key, rule))
	assert.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, entry)))
}

func TestReconcile_UpdateEndpoint(t *testing.T) {
	ns := createTestNamespace(t)
	createSecret(t, "key", ns)

	provider := newExternalProvider("updatable", ns, "api.openai.com", "key")
	require.NoError(t, k8sClient.Create(ctx, provider))
	waitForPhase(t, "updatable", ns, "Ready")

	// Update endpoint
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "updatable", Namespace: ns}, provider))
	provider.Spec.Endpoint = "api.anthropic.com"
	require.NoError(t, k8sClient.Update(ctx, provider))

	// Wait for Service to reflect the new endpoint
	require.Eventually(t, func() bool {
		svc := &corev1.Service{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "updatable", Namespace: ns}, svc); err != nil {
			return false
		}
		return svc.Spec.ExternalName == "api.anthropic.com"
	}, 10*time.Second, 100*time.Millisecond)

	// Verify ServiceEntry updated
	require.Eventually(t, func() bool {
		se := getUnstructured(t, serviceEntryGVK, "updatable", ns)
		seSpec, ok := se.Object["spec"].(map[string]any)
		if !ok {
			return false
		}
		hosts, ok := seSpec["hosts"].([]any)
		return ok && len(hosts) > 0 && hosts[0] == "api.anthropic.com"
	}, 10*time.Second, 100*time.Millisecond)

	// Verify DestinationRule updated
	require.Eventually(t, func() bool {
		dr := getUnstructured(t, destinationRuleGVK, "updatable", ns)
		drSpec, ok := dr.Object["spec"].(map[string]any)
		return ok && drSpec["host"] == "api.anthropic.com"
	}, 10*time.Second, 100*time.Millisecond)
}

// --- AGC-managed reference status suppression ---

func newReferencingModel(name, namespace, providerName, providerNamespace string) *inferencev1alpha1.ExternalModel {
	return &inferencev1alpha1.ExternalModel{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: inferencev1alpha1.ExternalModelSpec{
			ExternalProviderRefs: []inferencev1alpha1.ExternalProviderRef{{
				Ref:         inferencev1alpha1.ExternalProviderReference{Name: providerName, Namespace: providerNamespace},
				TargetModel: "gpt-4o",
				APIFormat:   "openai-chat",
				Path:        "/v1/chat/completions",
			}},
		},
	}
}

func withGatewayRefs(model *inferencev1alpha1.ExternalModel) *inferencev1alpha1.ExternalModel {
	model.Spec.GatewayRefs = []inferencev1alpha1.NamespacedObjectReference{
		{Name: "tenant-gateway", Namespace: "gateway-ns"},
	}
	return model
}

// A successful API write does not guarantee that the independent model watch
// has reached the controller cache before the provider's first reconcile.
func createCachedModel(t *testing.T, model *inferencev1alpha1.ExternalModel) {
	t.Helper()
	require.NoError(t, k8sClient.Create(ctx, model))
	require.Eventually(t, func() bool {
		cached := &inferencev1alpha1.ExternalModel{}
		if err := cacheReader.Get(ctx, client.ObjectKeyFromObject(model), cached); err != nil {
			return false
		}
		return cached.UID == model.UID
	}, 10*time.Second, 100*time.Millisecond, "model must be visible to the controller before creating its provider")
}

func waitForService(t *testing.T, name, namespace string) {
	t.Helper()
	require.Eventually(t, func() bool {
		svc := &corev1.Service{}
		return k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, svc) == nil
	}, 10*time.Second, 100*time.Millisecond, "expected Service %s/%s", namespace, name)
}

func requireNoPhase(t *testing.T, name, namespace string) {
	t.Helper()
	require.Never(t, func() bool {
		p := &inferencev1alpha1.ExternalProvider{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, p); err != nil {
			return false
		}
		return p.Status.Phase != ""
	}, 2*time.Second, 100*time.Millisecond, "IPP must not write status for AGC-only referenced providers")
}

func TestReconcile_StatusSuppressedForAGCOnlyReference(t *testing.T) {
	ns := createTestNamespace(t)
	createSecret(t, "key", ns)

	// The AGC-managed model exists before the provider, so the very first
	// provider reconcile sees the AGC-only reference.
	model := withGatewayRefs(newReferencingModel("agc-model", ns, "my-openai", ""))
	createCachedModel(t, model)

	provider := newExternalProvider("my-openai", ns, "api.openai.com", "key")
	require.NoError(t, k8sClient.Create(ctx, provider))

	// Transport is still reconciled...
	waitForService(t, "my-openai", ns)

	// ...but IPP must not write status: AGC owns it for AGC-only references.
	requireNoPhase(t, "my-openai", ns)
}

func TestReconcile_StatusSuppressedForForeignReference(t *testing.T) {
	ns := createTestNamespace(t)
	other := createTestNamespace(t)
	createSecret(t, "key", ns)

	// AGC-managed model in another namespace referencing this provider via an
	// explicit cross-namespace ref.
	model := newReferencingModel("agc-model", other, "my-openai", ns)
	createCachedModel(t, model)

	provider := newExternalProvider("my-openai", ns, "api.openai.com", "key")
	require.NoError(t, k8sClient.Create(ctx, provider))

	waitForService(t, "my-openai", ns)
	requireNoPhase(t, "my-openai", ns)
}

func TestReconcile_StatusWrittenForSharedProvider(t *testing.T) {
	ns := createTestNamespace(t)
	createSecret(t, "key", ns)

	// Both an AGC-managed model and a legacy-shaped model reference the
	// provider: the legacy reference keeps IPP status writes active.
	agcModel := withGatewayRefs(newReferencingModel("agc-model", ns, "shared", ""))
	require.NoError(t, k8sClient.Create(ctx, agcModel))
	legacyModel := newReferencingModel("legacy-model", ns, "shared", "")
	require.NoError(t, k8sClient.Create(ctx, legacyModel))

	provider := newExternalProvider("shared", ns, "api.openai.com", "key")
	require.NoError(t, k8sClient.Create(ctx, provider))

	waitForPhase(t, "shared", ns, "Ready")
}

func TestReconcile_StatusResumesWhenLegacyModelAdded(t *testing.T) {
	ns := createTestNamespace(t)
	createSecret(t, "key", ns)

	// Start suppressed: only an AGC-managed model references the provider.
	agcModel := withGatewayRefs(newReferencingModel("agc-model", ns, "resumes", ""))
	createCachedModel(t, agcModel)

	provider := newExternalProvider("resumes", ns, "api.openai.com", "key")
	require.NoError(t, k8sClient.Create(ctx, provider))
	waitForService(t, "resumes", ns)
	requireNoPhase(t, "resumes", ns)

	// A legacy-shaped model referencing the same provider restores IPP status
	// writes via the model -> provider cross-watch.
	legacyModel := newReferencingModel("legacy-model", ns, "resumes", "")
	require.NoError(t, k8sClient.Create(ctx, legacyModel))

	waitForPhase(t, "resumes", ns, "Ready")
}

// --- AIGC finalizer deferral ---

func addAIGCFinalizer(t *testing.T, name, namespace string) {
	t.Helper()
	provider := &inferencev1alpha1.ExternalProvider{}
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, provider))
	provider.Finalizers = append(provider.Finalizers, aigcExternalProviderFinalizer)
	require.NoError(t, k8sClient.Update(ctx, provider))
}

func removeAIGCFinalizer(t *testing.T, name, namespace string) {
	t.Helper()
	provider := &inferencev1alpha1.ExternalProvider{}
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, provider))
	finalizers := make([]string, 0, len(provider.Finalizers))
	for _, f := range provider.Finalizers {
		if f != aigcExternalProviderFinalizer {
			finalizers = append(finalizers, f)
		}
	}
	provider.Finalizers = finalizers
	require.NoError(t, k8sClient.Update(ctx, provider))
}

func waitForNoService(t *testing.T, name, namespace string) {
	t.Helper()
	require.Eventually(t, func() bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, &corev1.Service{}))
	}, 10*time.Second, 100*time.Millisecond, "expected Service %s/%s to be removed", namespace, name)
}

func waitForNoUnstructured(t *testing.T, gvk schema.GroupVersionKind, name, namespace string) {
	t.Helper()
	require.Eventually(t, func() bool {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(gvk)
		return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, obj))
	}, 10*time.Second, 100*time.Millisecond, "expected %s %s/%s to be removed", gvk.Kind, namespace, name)
}

func TestReconcile_DeferWhenAIGCClaimsProvider(t *testing.T) {
	ns := createTestNamespace(t)
	createSecret(t, "key", ns)

	// IPP serves the provider first: transport exists and status is written.
	provider := newExternalProvider("claimed", ns, "api.openai.com", "key")
	require.NoError(t, k8sClient.Create(ctx, provider))
	waitForPhase(t, "claimed", ns, "Ready")
	waitForService(t, "claimed", ns)

	// AIGC claims the provider by adding its cleanup finalizer.
	addAIGCFinalizer(t, "claimed", ns)

	// IPP removes its transport...
	waitForNoService(t, "claimed", ns)
	waitForNoUnstructured(t, serviceEntryGVK, "claimed", ns)
	waitForNoUnstructured(t, destinationRuleGVK, "claimed", ns)

	// ...and leaves status to AIGC: a status AIGC writes after claiming
	// must survive IPP's reconciles.
	provider = &inferencev1alpha1.ExternalProvider{}
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "claimed", Namespace: ns}, provider))
	provider.Status.Phase = "Pending"
	require.NoError(t, k8sClient.Status().Update(ctx, provider))
	require.Never(t, func() bool {
		p := &inferencev1alpha1.ExternalProvider{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "claimed", Namespace: ns}, p); err != nil {
			return false
		}
		return p.Status.Phase != "Pending"
	}, 2*time.Second, 100*time.Millisecond, "IPP must not write status for a provider claimed by AIGC")
}

func TestReconcile_DeferFromCreationWhenAIGCClaimPrecedes(t *testing.T) {
	ns := createTestNamespace(t)
	createSecret(t, "key", ns)

	// The AIGC finalizer is present before IPP's first reconcile, as in a
	// namespace AIGC has served all along.
	provider := newExternalProvider("pre-claimed", ns, "api.openai.com", "key")
	provider.Finalizers = []string{aigcExternalProviderFinalizer}
	require.NoError(t, k8sClient.Create(ctx, provider))

	requireNoPhase(t, "pre-claimed", ns)
	svc := &corev1.Service{}
	err := k8sClient.Get(ctx, types.NamespacedName{Name: "pre-claimed", Namespace: ns}, svc)
	assert.True(t, apierrors.IsNotFound(err), "IPP must not create transport for a provider claimed by AIGC")
}

func TestReconcile_ResumeWhenAIGCReleasesProvider(t *testing.T) {
	ns := createTestNamespace(t)
	createSecret(t, "key", ns)

	provider := newExternalProvider("released", ns, "api.openai.com", "key")
	provider.Finalizers = []string{aigcExternalProviderFinalizer}
	require.NoError(t, k8sClient.Create(ctx, provider))
	requireNoPhase(t, "released", ns)

	// AIGC releases its claim when the namespace selects IPP again.
	removeAIGCFinalizer(t, "released", ns)

	waitForPhase(t, "released", ns, "Ready")
	waitForService(t, "released", ns)
}

func TestReconcile_CleanupSkipsForeignObjects(t *testing.T) {
	ns := createTestNamespace(t)
	createSecret(t, "key", ns)

	provider := newExternalProvider("foreign", ns, "api.openai.com", "key")
	provider.Finalizers = []string{aigcExternalProviderFinalizer}
	require.NoError(t, k8sClient.Create(ctx, provider))
	requireNoPhase(t, "foreign", ns)

	// An object IPP does not manage at the transport name: another
	// controller's Service with no managed-by label.
	foreignSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foreign",
			Namespace: ns,
			Labels:    map[string]string{"owner": "someone-else"},
		},
		Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeExternalName, ExternalName: "elsewhere.example.com"},
	}
	require.NoError(t, k8sClient.Create(ctx, foreignSvc))

	// Trigger a reconcile of the deferred provider: the deferral cleanup
	// must not collect the foreign object.
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "foreign", Namespace: ns}, provider))
	{
		providerCopy := provider.DeepCopy()
		providerCopy.Annotations = map[string]string{"reconcile-trigger": "1"}
		require.NoError(t, k8sClient.Update(ctx, providerCopy))
	}

	require.Never(t, func() bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: "foreign", Namespace: ns}, &corev1.Service{}))
	}, 2*time.Second, 100*time.Millisecond, "deferral cleanup must not delete objects IPP does not manage")
}

// --- resource builder tests (folded from resources_test.go) ---

func TestCommonLabels(t *testing.T) {
	labels := commonLabels("my-openai")

	assert.Equal(t, managedByValue, labels[ctrlcommon.LabelManagedBy])
	assert.Equal(t, "my-openai", labels[labelExternalProvider])
	assert.Len(t, labels, 2)
}

func TestBuildService(t *testing.T) {
	tests := []struct {
		name      string
		endpoint  string
		svcName   string
		namespace string
		port      int32
	}{
		{
			name:      "standard OpenAI provider",
			endpoint:  "api.openai.com",
			svcName:   "my-openai",
			namespace: "models",
			port:      443,
		},
		{
			name:      "custom port provider",
			endpoint:  "bedrock.us-east-1.amazonaws.com",
			svcName:   "my-bedrock",
			namespace: "llm",
			port:      8443,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := buildService(tt.endpoint, tt.svcName, tt.namespace, tt.port, commonLabels(tt.svcName))

			assert.Equal(t, tt.svcName, svc.Name)
			assert.Equal(t, tt.namespace, svc.Namespace)
			assert.Equal(t, corev1.ServiceTypeExternalName, svc.Spec.Type)
			assert.Equal(t, tt.endpoint, svc.Spec.ExternalName)
			require.Len(t, svc.Spec.Ports, 1)
			assert.Equal(t, tt.port, svc.Spec.Ports[0].Port)
			assert.Equal(t, tt.port, svc.Spec.Ports[0].TargetPort.IntVal)
			assert.Equal(t, managedByValue, svc.Labels[ctrlcommon.LabelManagedBy])
			assert.Equal(t, tt.svcName, svc.Labels[labelExternalProvider])
		})
	}
}

func TestBuildServiceEntry(t *testing.T) {
	se := buildServiceEntry("api.openai.com", "my-openai", "models", 443, true, commonLabels("my-openai"))

	assert.Equal(t, "ServiceEntry", se.GetKind())
	assert.Equal(t, "networking.istio.io/v1", se.GetAPIVersion())
	assert.Equal(t, "my-openai", se.GetName())
	assert.Equal(t, "models", se.GetNamespace())
	assert.Equal(t, managedByValue, se.GetLabels()[ctrlcommon.LabelManagedBy])

	spec, ok := se.Object["spec"].(map[string]any)
	require.True(t, ok)

	hosts, ok := spec["hosts"].([]any)
	require.True(t, ok)
	assert.Equal(t, "api.openai.com", hosts[0])

	assert.Equal(t, "MESH_EXTERNAL", spec["location"])
	assert.Equal(t, "DNS", spec["resolution"])

	ports, ok := spec["ports"].([]any)
	require.True(t, ok)
	require.Len(t, ports, 1)
	port, ok := ports[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, int64(443), port["number"])
	assert.Equal(t, "https", port["name"])
	assert.Equal(t, "HTTPS", port["protocol"])
}

func TestBuildServiceEntry_CustomPort(t *testing.T) {
	se := buildServiceEntry("vllm.internal.svc", "my-vllm", "models", 8443, true, commonLabels("my-vllm"))

	spec, ok := se.Object["spec"].(map[string]any)
	require.True(t, ok)
	ports, ok := spec["ports"].([]any)
	require.True(t, ok)
	port, ok := ports[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, int64(8443), port["number"])
}

func TestBuildServiceEntry_NoTLS(t *testing.T) {
	se := buildServiceEntry("vllm.internal.svc", "my-vllm", "models", 8080, false, commonLabels("my-vllm"))

	spec, ok := se.Object["spec"].(map[string]any)
	require.True(t, ok)
	ports, ok := spec["ports"].([]any)
	require.True(t, ok)
	port, ok := ports[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, int64(8080), port["number"])
	assert.Equal(t, "http", port["name"])
	assert.Equal(t, "HTTP", port["protocol"])
}

func TestBuildDestinationRule(t *testing.T) {
	dr := buildDestinationRule("api.openai.com", "my-openai", "models", true, commonLabels("my-openai"))

	assert.Equal(t, "DestinationRule", dr.GetKind())
	assert.Equal(t, "networking.istio.io/v1", dr.GetAPIVersion())
	assert.Equal(t, "my-openai", dr.GetName())
	assert.Equal(t, "models", dr.GetNamespace())
	assert.Equal(t, managedByValue, dr.GetLabels()[ctrlcommon.LabelManagedBy])

	spec, ok := dr.Object["spec"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "api.openai.com", spec["host"])

	trafficPolicy, ok := spec["trafficPolicy"].(map[string]any)
	require.True(t, ok)
	tls, ok := trafficPolicy["tls"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "SIMPLE", tls["mode"])
}

func TestBuildDestinationRule_NoTLS(t *testing.T) {
	dr := buildDestinationRule("vllm.internal.svc", "my-vllm", "models", false, commonLabels("my-vllm"))

	spec, ok := dr.Object["spec"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "vllm.internal.svc", spec["host"])

	trafficPolicy, ok := spec["trafficPolicy"].(map[string]any)
	require.True(t, ok)
	tls, ok := trafficPolicy["tls"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "DISABLE", tls["mode"])
}

func TestBuildDestinationRule_DifferentProviders(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		provider string
	}{
		{"anthropic", "api.anthropic.com", "my-anthropic"},
		{"bedrock", "bedrock.us-east-1.amazonaws.com", "my-bedrock"},
		{"azure", "my-deployment.openai.azure.com", "my-azure"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dr := buildDestinationRule(tt.endpoint, tt.provider, "models", true, commonLabels(tt.provider))

			spec, ok := dr.Object["spec"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, tt.endpoint, spec["host"])
			assert.Equal(t, tt.provider, dr.GetName())
		})
	}
}

func TestReconcile_DeleteProvider(t *testing.T) {
	ns := createTestNamespace(t)
	createSecret(t, "key", ns)

	provider := newExternalProvider("to-delete", ns, "api.openai.com", "key")
	require.NoError(t, k8sClient.Create(ctx, provider))
	waitForPhase(t, "to-delete", ns, "Ready")

	// Verify OwnerReferences on Service
	svc := &corev1.Service{}
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "to-delete", Namespace: ns}, svc))
	require.Len(t, svc.OwnerReferences, 1)
	assert.Equal(t, "ExternalProvider", svc.OwnerReferences[0].Kind)
	assert.Equal(t, "to-delete", svc.OwnerReferences[0].Name)
	assert.True(t, *svc.OwnerReferences[0].Controller)

	// Verify OwnerReferences on ServiceEntry
	se := getUnstructured(t, serviceEntryGVK, "to-delete", ns)
	seOwners := se.GetOwnerReferences()
	require.Len(t, seOwners, 1)
	assert.Equal(t, "ExternalProvider", seOwners[0].Kind)

	// Verify OwnerReferences on DestinationRule
	dr := getUnstructured(t, destinationRuleGVK, "to-delete", ns)
	drOwners := dr.GetOwnerReferences()
	require.Len(t, drOwners, 1)
	assert.Equal(t, "ExternalProvider", drOwners[0].Kind)

	// Delete the provider
	require.NoError(t, k8sClient.Delete(ctx, provider))

	// Verify the provider is gone
	require.Eventually(t, func() bool {
		err := k8sClient.Get(ctx, types.NamespacedName{Name: "to-delete", Namespace: ns}, &inferencev1alpha1.ExternalProvider{})
		return apierrors.IsNotFound(err)
	}, 10*time.Second, 100*time.Millisecond)
}

func TestReconcile_Idempotency(t *testing.T) {
	ns := createTestNamespace(t)
	createSecret(t, "key", ns)

	provider := newExternalProvider("idempotent", ns, "api.openai.com", "key")
	require.NoError(t, k8sClient.Create(ctx, provider))
	waitForPhase(t, "idempotent", ns, "Ready")

	// Record resourceVersions of all managed resources
	svc := &corev1.Service{}
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "idempotent", Namespace: ns}, svc))
	svcRV := svc.ResourceVersion

	se := getUnstructured(t, serviceEntryGVK, "idempotent", ns)
	seRV := se.GetResourceVersion()

	dr := getUnstructured(t, destinationRuleGVK, "idempotent", ns)
	drRV := dr.GetResourceVersion()

	// Trigger a re-reconcile by adding an annotation (bumps Generation)
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "idempotent", Namespace: ns}, provider))
	if provider.Annotations == nil {
		provider.Annotations = map[string]string{}
	}
	provider.Annotations["test"] = "trigger-reconcile"
	require.NoError(t, k8sClient.Update(ctx, provider))

	// Wait for the reconciler to process the new generation
	require.Eventually(t, func() bool {
		p := &inferencev1alpha1.ExternalProvider{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "idempotent", Namespace: ns}, p); err != nil {
			return false
		}
		if len(p.Status.Conditions) == 0 {
			return false
		}
		return p.Status.Conditions[0].ObservedGeneration == p.Generation
	}, 10*time.Second, 100*time.Millisecond)

	// Verify resourceVersions unchanged — no unnecessary writes
	svc = &corev1.Service{}
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "idempotent", Namespace: ns}, svc))
	assert.Equal(t, svcRV, svc.ResourceVersion, "Service should not have been updated")

	se = getUnstructured(t, serviceEntryGVK, "idempotent", ns)
	assert.Equal(t, seRV, se.GetResourceVersion(), "ServiceEntry should not have been updated")

	dr = getUnstructured(t, destinationRuleGVK, "idempotent", ns)
	assert.Equal(t, drRV, dr.GetResourceVersion(), "DestinationRule should not have been updated")
}

func TestReconcile_MissingSecret(t *testing.T) {
	ns := createTestNamespace(t)
	// Intentionally do NOT create the secret

	provider := newExternalProvider("no-secret", ns, "api.openai.com", "nonexistent-secret")
	require.NoError(t, k8sClient.Create(ctx, provider))

	waitForPhase(t, "no-secret", ns, "Failed")

	// Verify condition has meaningful message
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "no-secret", Namespace: ns}, provider))
	require.Len(t, provider.Status.Conditions, 1)
	assert.Equal(t, metav1.ConditionFalse, provider.Status.Conditions[0].Status)
	assert.Equal(t, "SecretNotFound", provider.Status.Conditions[0].Reason)
	assert.Contains(t, provider.Status.Conditions[0].Message, "nonexistent-secret")

	// Networking resources should NOT be created (validation runs before resource creation)
	svc := &corev1.Service{}
	err := k8sClient.Get(ctx, types.NamespacedName{Name: "no-secret", Namespace: ns}, svc)
	assert.True(t, apierrors.IsNotFound(err), "Service should not exist when secret is missing")
}

func TestReconcile_CustomPort(t *testing.T) {
	ns := createTestNamespace(t)
	createSecret(t, "vllm-key", ns)

	provider := newExternalProvider("my-vllm", ns, "vllm.internal.svc", "vllm-key")
	provider.Spec.Auth.Type = "apikey" // valid CRD enum value
	provider.Annotations = map[string]string{
		ctrlcommon.AnnotationPort: "8080",
		ctrlcommon.AnnotationTLS:  "true",
	}
	require.NoError(t, k8sClient.Create(ctx, provider))

	waitForPhase(t, "my-vllm", ns, "Ready")

	// Verify Service uses custom port
	svc := &corev1.Service{}
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "my-vllm", Namespace: ns}, svc))
	assert.Equal(t, corev1.ServiceTypeExternalName, svc.Spec.Type)
	assert.Equal(t, "vllm.internal.svc", svc.Spec.ExternalName)
	assert.Equal(t, int32(8080), svc.Spec.Ports[0].Port)

	// Verify ServiceEntry uses HTTPS protocol with custom port
	se := getUnstructured(t, serviceEntryGVK, "my-vllm", ns)
	seSpec := se.Object["spec"].(map[string]any)
	ports := seSpec["ports"].([]any)
	port := ports[0].(map[string]any)
	assert.Equal(t, int64(8080), port["number"])
	assert.Equal(t, "https", port["name"])
	assert.Equal(t, "HTTPS", port["protocol"])

	// Verify DestinationRule uses SIMPLE TLS mode
	dr := getUnstructured(t, destinationRuleGVK, "my-vllm", ns)
	drSpec := dr.Object["spec"].(map[string]any)
	tp := drSpec["trafficPolicy"].(map[string]any)
	tlsCfg := tp["tls"].(map[string]any)
	assert.Equal(t, "SIMPLE", tlsCfg["mode"])
}

func TestReconcile_APIKeyWithTLSDisabled(t *testing.T) {
	ns := createTestNamespace(t)
	createSecret(t, "insecure-key", ns)

	provider := newExternalProvider("insecure-ep", ns, "api.example.com", "insecure-key")
	provider.Annotations = map[string]string{
		ctrlcommon.AnnotationTLS: "false",
	}
	require.NoError(t, k8sClient.Create(ctx, provider))

	// Should reach Failed phase because plaintext+apikey is rejected
	waitForPhase(t, "insecure-ep", ns, "Failed")

	// Verify condition message references insecure transport
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "insecure-ep", Namespace: ns}, provider))
	require.Len(t, provider.Status.Conditions, 1)
	assert.Equal(t, metav1.ConditionFalse, provider.Status.Conditions[0].Status)
	assert.Equal(t, "InsecureTransport", provider.Status.Conditions[0].Reason)
	assert.Contains(t, provider.Status.Conditions[0].Message, "apikey")

	// Networking resources should NOT be created
	svc := &corev1.Service{}
	err := k8sClient.Get(ctx, types.NamespacedName{Name: "insecure-ep", Namespace: ns}, svc)
	assert.True(t, apierrors.IsNotFound(err), "Service should not exist when transport is insecure")
}

func TestReconcile_TwoProviders(t *testing.T) {
	ns := createTestNamespace(t)
	createSecret(t, "openai-key", ns)
	createSecret(t, "anthropic-key", ns)

	p1 := newExternalProvider("prov-openai", ns, "api.openai.com", "openai-key")
	p2 := newExternalProvider("prov-anthropic", ns, "api.anthropic.com", "anthropic-key")
	p2.Spec.Provider = "anthropic"
	require.NoError(t, k8sClient.Create(ctx, p1))
	require.NoError(t, k8sClient.Create(ctx, p2))

	waitForPhase(t, "prov-openai", ns, "Ready")
	waitForPhase(t, "prov-anthropic", ns, "Ready")

	// Verify independent Services
	svc1 := &corev1.Service{}
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "prov-openai", Namespace: ns}, svc1))
	assert.Equal(t, "api.openai.com", svc1.Spec.ExternalName)

	svc2 := &corev1.Service{}
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Name: "prov-anthropic", Namespace: ns}, svc2))
	assert.Equal(t, "api.anthropic.com", svc2.Spec.ExternalName)

	// Verify independent ServiceEntries
	se1 := getUnstructured(t, serviceEntryGVK, "prov-openai", ns)
	se2 := getUnstructured(t, serviceEntryGVK, "prov-anthropic", ns)

	spec1 := se1.Object["spec"].(map[string]any)
	spec2 := se2.Object["spec"].(map[string]any)
	assert.Equal(t, "api.openai.com", spec1["hosts"].([]any)[0])
	assert.Equal(t, "api.anthropic.com", spec2["hosts"].([]any)[0])

	// Verify labels don't cross-contaminate
	assert.Equal(t, "prov-openai", se1.GetLabels()[labelExternalProvider])
	assert.Equal(t, "prov-anthropic", se2.GetLabels()[labelExternalProvider])

	// Verify OwnerReferences point to correct provider
	assert.Equal(t, "prov-openai", se1.GetOwnerReferences()[0].Name)
	assert.Equal(t, "prov-anthropic", se2.GetOwnerReferences()[0].Name)
}
