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
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inferencev1alpha1 "github.com/opendatahub-io/ai-gateway-payload-processing/api/inference/v1alpha1"
	ctrlcommon "github.com/opendatahub-io/ai-gateway-payload-processing/pkg/controller/common"
)

const (
	labelExternalProvider = "inference.opendatahub.io/external-provider"
	managedByValue        = "ipp-external-provider-reconciler"

	// aigcExternalProviderFinalizer is added by the AI Gateway Controller
	// (AIGC) to every ExternalProvider in a namespace it serves — before its
	// tenant gates, including namespaces with no MaasTenantConfig — and
	// released when the namespace selects IPP. Its presence is AIGC's claim
	// of provider status and transport ownership.
	aigcExternalProviderFinalizer = "inference.opendatahub.io/external-provider-cleanup"
)

var istioTransportGVKs = []schema.GroupVersionKind{
	{Group: "networking.istio.io", Version: "v1", Kind: "ServiceEntry"},
	{Group: "networking.istio.io", Version: "v1", Kind: "DestinationRule"},
}

//+kubebuilder:rbac:groups=inference.opendatahub.io,resources=externalproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=inference.opendatahub.io,resources=externalproviders/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=inference.opendatahub.io,resources=externalproviders/finalizers,verbs=update
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;delete
//+kubebuilder:rbac:groups=networking.istio.io,resources=serviceentries,verbs=get;list;watch;create;update;delete
//+kubebuilder:rbac:groups=networking.istio.io,resources=destinationrules,verbs=get;list;watch;create;update;delete

// Reconciler watches ExternalProvider CRs and creates the shared Istio
// networking resources (Service, ServiceEntry, DestinationRule) for each
// external provider endpoint.
type Reconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ExternalProvider")

	provider := &inferencev1alpha1.ExternalProvider{}
	if err := r.Get(ctx, req.NamespacedName, provider); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !provider.GetDeletionTimestamp().IsZero() {
		return ctrl.Result{}, nil
	}

	// AIGC claims this provider: defer entirely. Remove
	// the transport IPP created for it and write no status, so the two
	// controllers never fight over the object. When the namespace selects
	// IPP again, AIGC releases the finalizer and the provider watch
	// resumes full reconciliation.
	if controllerutil.ContainsFinalizer(provider, aigcExternalProviderFinalizer) {
		if err := r.cleanupTransport(ctx, logger, provider); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// When only AGC-managed ExternalModels reference this
	// provider, its status belongs to AGC. Transport resources are still
	// reconciled, but status writes are suppressed so IPP cannot fight AGC's
	// status on the same object. Providers referenced by at least one
	// IPP-reconciled model — or by no model at all — keep existing behavior.
	statusSuppressed, err := r.referencedByAGCOnly(ctx, provider)
	if err != nil {
		return ctrl.Result{}, err
	}
	setStatus := func(phase string, condStatus metav1.ConditionStatus, reason, message string) {
		if statusSuppressed {
			return
		}
		r.setStatus(ctx, logger, provider, phase, condStatus, reason, message)
	}

	if provider.Status.Phase == "" {
		setStatus("Pending", metav1.ConditionFalse, "Reconciling", "Reconciliation in progress")
	}

	if err := r.validateSecretRef(ctx, provider); err != nil {
		setStatus("Failed", metav1.ConditionFalse, "SecretNotFound", err.Error())
		return ctrl.Result{}, err
	}

	// Validate connection annotations before reconciling resources.
	// These are user-configuration errors that will not resolve on retry.
	conn, err := ctrlcommon.GetConnectionSettings(provider.GetAnnotations())
	if err != nil {
		msg := fmt.Sprintf("invalid connection annotations: %s", err)
		setStatus("Failed", metav1.ConditionFalse, "InvalidAnnotations", msg)
		return ctrl.Result{}, nil
	}
	if err := ctrlcommon.ValidateConnectionSecurity(conn, provider.Spec.Auth.Type); err != nil {
		msg := fmt.Sprintf("insecure transport configuration: %s", err)
		setStatus("Failed", metav1.ConditionFalse, "InsecureTransport", msg)
		return ctrl.Result{}, nil
	}

	if err := r.reconcileResources(ctx, logger, provider, conn); err != nil {
		setStatus("Failed", metav1.ConditionFalse, "ReconcileFailed", err.Error())
		return ctrl.Result{}, err
	}

	setStatus("Ready", metav1.ConditionTrue, "Reconciled", "All resources created successfully")
	return ctrl.Result{}, nil
}

// referencedByAGCOnly reports whether the provider is referenced exclusively
// by AGC-managed ExternalModels. References invisible to this controller
// (e.g. models in other namespaces when the cache is namespace-scoped) do
// not suppress status writes; the check fails open to legacy behavior.
func (r *Reconciler) referencedByAGCOnly(ctx context.Context, provider *inferencev1alpha1.ExternalProvider) (bool, error) {
	modelList := &inferencev1alpha1.ExternalModelList{}
	if err := r.List(ctx, modelList); err != nil {
		return false, fmt.Errorf("failed to list ExternalModels: %w", err)
	}
	agcOnly := false
	for i := range modelList.Items {
		model := &modelList.Items[i]
		if !modelReferencesProvider(model, provider) {
			continue
		}
		if ctrlcommon.IsAGCManaged(model) {
			agcOnly = true
		} else {
			return false, nil
		}
	}
	return agcOnly, nil
}

// modelReferencesProvider reports whether the model's provider refs resolve
// to the given provider: an omitted ref namespace means the model namespace.
func modelReferencesProvider(model *inferencev1alpha1.ExternalModel, provider *inferencev1alpha1.ExternalProvider) bool {
	for _, ref := range model.Spec.ExternalProviderRefs {
		namespace := ref.Ref.Namespace
		if namespace == "" {
			namespace = model.Namespace
		}
		if namespace == provider.Namespace && ref.Ref.Name == provider.Name {
			return true
		}
	}
	return false
}

// MapModelToProviders returns reconcile requests for the ExternalProviders
// referenced by the changed ExternalModel. The reference set determines
// whether IPP may write provider status, so model changes
// must re-evaluate the referenced providers.
func (r *Reconciler) MapModelToProviders(ctx context.Context, obj client.Object) []reconcile.Request {
	model := obj.(*inferencev1alpha1.ExternalModel)
	requests := make([]reconcile.Request, 0, len(model.Spec.ExternalProviderRefs))
	for _, ref := range model.Spec.ExternalProviderRefs {
		namespace := ref.Ref.Namespace
		if namespace == "" {
			namespace = model.Namespace
		}
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: ref.Ref.Name, Namespace: namespace},
		})
	}
	return requests
}

func (r *Reconciler) reconcileResources(ctx context.Context, logger logr.Logger, provider *inferencev1alpha1.ExternalProvider, conn ctrlcommon.ConnectionSettings) error {
	name := provider.Name
	ns := provider.Namespace
	endpoint := provider.Spec.Endpoint
	labels := commonLabels(name)

	// 1. ExternalName Service
	svc := buildService(endpoint, name, ns, conn.Port, labels)
	if err := controllerutil.SetControllerReference(provider, svc, r.Scheme); err != nil {
		return fmt.Errorf("failed to set owner on Service: %w", err)
	}
	if err := r.applyService(ctx, logger, svc); err != nil {
		return fmt.Errorf("failed to apply Service: %w", err)
	}

	// 2. ServiceEntry registers a host Istio does not already know.
	// A cluster-local Service is already in the registry. MESH_EXTERNAL for
	// that host removes its cluster. Delete an IPP-managed entry left behind.
	if isClusterLocalEndpoint(endpoint) {
		if err := r.deleteManagedServiceEntry(ctx, logger, name, ns); err != nil {
			return err
		}
	} else {
		se := buildServiceEntry(endpoint, name, ns, conn.Port, conn.TLSEnabled, labels)
		setUnstructuredOwner(provider, se)
		if err := r.applyUnstructured(ctx, logger, se); err != nil {
			return fmt.Errorf("failed to apply ServiceEntry: %w", err)
		}
	}

	// 3. DestinationRule (TLS origination when TLS is enabled)
	dr := buildDestinationRule(endpoint, name, ns, conn.TLSEnabled, labels)
	setUnstructuredOwner(provider, dr)
	if err := r.applyUnstructured(ctx, logger, dr); err != nil {
		return fmt.Errorf("failed to apply DestinationRule: %w", err)
	}

	logger.Info("ExternalProvider resources reconciled",
		"service", name,
		"serviceEntry", name,
		"destinationRule", name,
		"port", conn.Port,
		"tls", conn.TLSEnabled,
	)
	return nil
}

// transportDeletePreconditions constrains a transport delete to the object
// observed by the preceding Get: if another controller replaces or relabels
// the object in between, the API server rejects the delete (conflict) and
// the next reconcile re-reads and re-checks the label instead of removing
// an object IPP no longer owns.
func transportDeletePreconditions(obj client.Object) *metav1.Preconditions {
	uid := obj.GetUID()
	rv := obj.GetResourceVersion()
	return &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}
}

// cleanupTransport removes the Istio networking resources IPP created for
// the provider. Objects IPP does not manage (no managed-by label) are left
// alone, so a same-named object owned by another controller is never
// collected by this handoff.
func (r *Reconciler) cleanupTransport(ctx context.Context, logger logr.Logger, provider *inferencev1alpha1.ExternalProvider) error {
	name := provider.Name
	ns := provider.Namespace

	svc := &corev1.Service{}
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, svc); err == nil {
		if svc.Labels[ctrlcommon.LabelManagedBy] == managedByValue {
			logger.Info("Removing IPP transport for provider claimed by AIGC", "service", name, "namespace", ns)
			if err := r.Delete(ctx, svc, &client.DeleteOptions{Preconditions: transportDeletePreconditions(svc)}); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("failed to delete Service %s/%s: %w", ns, name, err)
			}
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get Service %s/%s: %w", ns, name, err)
	}

	for _, gvk := range istioTransportGVKs {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(gvk)
		if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, obj); err == nil {
			if obj.GetLabels()[ctrlcommon.LabelManagedBy] == managedByValue {
				logger.Info("Removing IPP transport for provider claimed by AIGC", "kind", gvk.Kind, "name", name, "namespace", ns)
				if err := r.Delete(ctx, obj, &client.DeleteOptions{Preconditions: transportDeletePreconditions(obj)}); err != nil && !apierrors.IsNotFound(err) {
					return fmt.Errorf("failed to delete %s %s/%s: %w", gvk.Kind, ns, name, err)
				}
			}
		} else if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get %s %s/%s: %w", gvk.Kind, ns, name, err)
		}
	}
	return nil
}

func (r *Reconciler) validateSecretRef(ctx context.Context, provider *inferencev1alpha1.ExternalProvider) error {
	key := types.NamespacedName{
		Name:      provider.Spec.Auth.SecretRef.Name,
		Namespace: provider.Namespace,
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("secret %q not found in namespace %q", key.Name, key.Namespace)
		}
		return fmt.Errorf("failed to get secret %q: %w", key.Name, err)
	}
	return nil
}

func (r *Reconciler) setStatus(ctx context.Context, logger logr.Logger, provider *inferencev1alpha1.ExternalProvider, phase string, condStatus metav1.ConditionStatus, reason, message string) {
	provider.Status.Phase = phase
	meta.SetStatusCondition(&provider.Status.Conditions, metav1.Condition{
		Type:               ctrlcommon.ConditionTypeReady,
		Status:             condStatus,
		ObservedGeneration: provider.Generation,
		Reason:             reason,
		Message:            message,
	})
	if err := r.Status().Update(ctx, provider); err != nil {
		logger.Error(err, "failed to update ExternalProvider status")
	}
}

func setUnstructuredOwner(owner *inferencev1alpha1.ExternalProvider, obj *unstructured.Unstructured) {
	isController := true
	blockDeletion := true
	obj.SetOwnerReferences([]metav1.OwnerReference{
		{
			APIVersion:         inferencev1alpha1.GroupVersion.String(),
			Kind:               "ExternalProvider",
			Name:               owner.Name,
			UID:                owner.UID,
			Controller:         &isController,
			BlockOwnerDeletion: &blockDeletion,
		},
	})
}

func (r *Reconciler) applyService(ctx context.Context, logger logr.Logger, desired *corev1.Service) error {
	existing := &corev1.Service{}
	err := r.Get(ctx, types.NamespacedName{Name: desired.Name, Namespace: desired.Namespace}, existing)
	if apierrors.IsNotFound(err) {
		logger.Info("Creating Service", "name", desired.Name)
		return r.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	if !equality.Semantic.DeepEqual(existing.Spec, desired.Spec) ||
		!equality.Semantic.DeepEqual(existing.Labels, desired.Labels) ||
		!equality.Semantic.DeepEqual(existing.OwnerReferences, desired.OwnerReferences) {
		existing.Spec = desired.Spec
		existing.Labels = desired.Labels
		existing.OwnerReferences = desired.OwnerReferences
		logger.Info("Updating Service", "name", desired.Name)
		return r.Update(ctx, existing)
	}
	return nil
}

func (r *Reconciler) applyUnstructured(ctx context.Context, logger logr.Logger, desired *unstructured.Unstructured) error {
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(desired.GroupVersionKind())
	err := r.Get(ctx, types.NamespacedName{Name: desired.GetName(), Namespace: desired.GetNamespace()}, existing)
	if apierrors.IsNotFound(err) {
		logger.Info("Creating resource", "kind", desired.GetKind(), "name", desired.GetName())
		return r.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	if equality.Semantic.DeepEqual(existing.Object["spec"], desired.Object["spec"]) &&
		equality.Semantic.DeepEqual(existing.GetLabels(), desired.GetLabels()) &&
		equality.Semantic.DeepEqual(existing.GetOwnerReferences(), desired.GetOwnerReferences()) {
		return nil
	}
	desired.SetResourceVersion(existing.GetResourceVersion())
	logger.Info("Updating resource", "kind", desired.GetKind(), "name", desired.GetName())
	return r.Update(ctx, desired)
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	managedByPredicate, err := predicate.LabelSelectorPredicate(metav1.LabelSelector{
		MatchLabels: map[string]string{ctrlcommon.LabelManagedBy: managedByValue},
	})
	if err != nil {
		return err
	}

	seObj := &unstructured.Unstructured{}
	seObj.SetGroupVersionKind(schema.GroupVersionKind{Group: "networking.istio.io", Version: "v1", Kind: "ServiceEntry"})

	drObj := &unstructured.Unstructured{}
	drObj.SetGroupVersionKind(schema.GroupVersionKind{Group: "networking.istio.io", Version: "v1", Kind: "DestinationRule"})

	ownerHandler := handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &inferencev1alpha1.ExternalProvider{})

	return ctrl.NewControllerManagedBy(mgr).
		For(&inferencev1alpha1.ExternalProvider{}).
		Owns(&corev1.Service{}, builder.WithPredicates(managedByPredicate)).
		Watches(seObj, ownerHandler, builder.WithPredicates(managedByPredicate)).
		Watches(drObj, ownerHandler, builder.WithPredicates(managedByPredicate)).
		Watches(&inferencev1alpha1.ExternalModel{},
			handler.EnqueueRequestsFromMapFunc(r.MapModelToProviders),
			// The status-suppression decision reads only model spec, so
			// filter status-only updates (create, delete and spec changes
			// still pass).
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("external-provider-reconciler").
		Complete(r)
}

func commonLabels(providerName string) map[string]string {
	return map[string]string{
		ctrlcommon.LabelManagedBy: managedByValue,
		labelExternalProvider:     providerName,
	}
}

func buildService(endpoint, name, namespace string, port int32, labels map[string]string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			Type:         corev1.ServiceTypeExternalName,
			ExternalName: endpoint,
			Ports: []corev1.ServicePort{
				{
					Port:       port,
					TargetPort: intstr.FromInt32(port),
				},
			},
		},
	}
}

// isClusterLocalEndpoint reports whether endpoint is a Kubernetes Service
// DNS name. Istio already discovers those Services.
func isClusterLocalEndpoint(endpoint string) bool {
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(endpoint)), ".")
	return strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".svc.cluster.local")
}

func (r *Reconciler) deleteManagedServiceEntry(ctx context.Context, logger logr.Logger, name, namespace string) error {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "networking.istio.io", Version: "v1", Kind: "ServiceEntry"})
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get ServiceEntry %s/%s: %w", namespace, name, err)
	}
	if obj.GetLabels()[ctrlcommon.LabelManagedBy] != managedByValue {
		logger.Info("ServiceEntry is not IPP-managed, leaving it in place", "name", name, "namespace", namespace)
		return nil
	}
	logger.Info("Deleting ServiceEntry for in-cluster endpoint", "name", name, "namespace", namespace)
	if err := r.Delete(ctx, obj, &client.DeleteOptions{Preconditions: transportDeletePreconditions(obj)}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete ServiceEntry %s/%s: %w", namespace, name, err)
	}
	return nil
}

func buildServiceEntry(endpoint, name, namespace string, port int32, tlsEnabled bool, labels map[string]string) *unstructured.Unstructured {
	se := &unstructured.Unstructured{}
	se.SetAPIVersion("networking.istio.io/v1")
	se.SetKind("ServiceEntry")
	se.SetName(name)
	se.SetNamespace(namespace)
	se.SetLabels(labels)

	protocol := "HTTPS"
	portName := "https"
	if !tlsEnabled {
		protocol = "HTTP"
		portName = "http"
	}

	se.Object["spec"] = map[string]any{
		"hosts":      []any{endpoint},
		"location":   "MESH_EXTERNAL",
		"resolution": "DNS",
		"ports": []any{
			map[string]any{
				"number":   int64(port),
				"name":     portName,
				"protocol": protocol,
			},
		},
	}
	return se
}

func buildDestinationRule(endpoint, name, namespace string, tlsEnabled bool, labels map[string]string) *unstructured.Unstructured {
	dr := &unstructured.Unstructured{}
	dr.SetAPIVersion("networking.istio.io/v1")
	dr.SetKind("DestinationRule")
	dr.SetName(name)
	dr.SetNamespace(namespace)
	dr.SetLabels(labels)

	tlsMode := "SIMPLE"
	if !tlsEnabled {
		tlsMode = "DISABLE"
	}

	dr.Object["spec"] = map[string]any{
		"host": endpoint,
		"trafficPolicy": map[string]any{
			"tls": map[string]any{
				"mode": tlsMode,
			},
		},
	}
	return dr
}
