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

package externalmodel

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	inferencev1alpha1 "github.com/opendatahub-io/ai-gateway-payload-processing/api/inference/v1alpha1"
	ctrlcommon "github.com/opendatahub-io/ai-gateway-payload-processing/pkg/controller/common"
	providerresolver "github.com/opendatahub-io/ai-gateway-payload-processing/pkg/plugins/model-provider-resolver"
)

const (
	labelExternalModel = "inference.opendatahub.io/external-model"
	managedByValue     = "ipp-external-model-reconciler"
)

//+kubebuilder:rbac:groups=inference.opendatahub.io,resources=externalmodels,verbs=get;list;watch
//+kubebuilder:rbac:groups=inference.opendatahub.io,resources=externalmodels/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=inference.opendatahub.io,resources=externalmodels/finalizers,verbs=update
//+kubebuilder:rbac:groups=inference.opendatahub.io,resources=externalproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;create;update;delete

// Reconciler watches ExternalModel CRs, resolves the referenced ExternalProvider,
// and creates an HTTPRoute that routes client traffic to the provider's Service.
type Reconciler struct {
	client.Client
	Scheme           *runtime.Scheme
	GatewayName      string
	GatewayNamespace string
	RouteTimeout     string
}

func (r *Reconciler) gatewayName() string {
	if r.GatewayName != "" {
		return r.GatewayName
	}
	return ctrlcommon.DefaultGatewayName
}

func (r *Reconciler) gatewayNamespace() string {
	if r.GatewayNamespace != "" {
		return r.GatewayNamespace
	}
	return ctrlcommon.DefaultGatewayNamespace
}

func (r *Reconciler) routeTimeout() string {
	if r.RouteTimeout != "" {
		return r.RouteTimeout
	}
	return ctrlcommon.DefaultRouteTimeout
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ExternalModel")

	model := &inferencev1alpha1.ExternalModel{}
	if err := r.Get(ctx, req.NamespacedName, model); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !model.GetDeletionTimestamp().IsZero() {
		return ctrl.Result{}, nil
	}

	// AGC attachments (spec.gatewayRefs) are served by
	// ai-gateway-controller regardless of the model namespace, and AGC owns
	// their status; so are the models AGC serves through their own Praxis
	// tenant (IsAGCServed). Withdraw any HTTPRoute this controller still owns
	// from a previous reconciliation, then leave the object alone.
	if ctrlcommon.IsAGCAttached(model) || ctrlcommon.IsAGCServed(model) {
		if err := r.deleteOwnedHTTPRoute(ctx, model); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to withdraw HTTPRoute for AGC-managed ExternalModel %q: %w", model.Name, err)
		}
		logger.Info("skipping ExternalModel served by AGC",
			"name", model.Name, "namespace", model.Namespace, "attached", ctrlcommon.IsAGCAttached(model))
		return ctrl.Result{}, nil
	}

	if model.Status.Phase == "" {
		r.setStatus(ctx, logger, model, "Pending", metav1.ConditionFalse, "Reconciling", "Reconciliation in progress")
	}

	if err := r.reconcileHTTPRoute(ctx, logger, model); err != nil {
		r.setStatus(ctx, logger, model, "Failed", metav1.ConditionFalse, "ReconcileFailed", err.Error())
		return ctrl.Result{}, err
	}

	model.Status.HTTPRouteName = model.Name
	r.setStatus(ctx, logger, model, "Ready", metav1.ConditionTrue, "Reconciled", "HTTPRoute created successfully")
	return ctrl.Result{}, nil
}

// resolvedRef holds the ExternalProvider info resolved for one ExternalProviderRef.
type resolvedRef struct {
	providerName     string
	providerEndpoint string
	targetModel      string
	port             int32
}

func (r *Reconciler) reconcileHTTPRoute(ctx context.Context, logger logr.Logger, model *inferencev1alpha1.ExternalModel) error {
	if len(model.Spec.ExternalProviderRefs) == 0 {
		return fmt.Errorf("ExternalModel %q has no externalProviderRefs", model.Name)
	}

	var resolved []resolvedRef
	var skipReasons []string
	localRef := false
	for _, ref := range model.Spec.ExternalProviderRefs {
		if ref.Ref.Namespace != "" && ref.Ref.Namespace != model.Namespace {
			// Cross-namespace references are never resolved by IPP. A
			// mixed-shape model keeps serving through its local
			// references; a foreign-only model is handled below.
			skipReasons = append(skipReasons, fmt.Sprintf("cross-namespace ExternalProvider reference %q is not supported", ref.Ref.Namespace+"/"+ref.Ref.Name))
			continue
		}
		localRef = true
		provider := &inferencev1alpha1.ExternalProvider{}
		providerKey := types.NamespacedName{Name: ref.Ref.Name, Namespace: model.Namespace}
		if err := r.Get(ctx, providerKey, provider); err != nil {
			if apierrors.IsNotFound(err) {
				logger.Error(err, "ExternalProvider not found, skipping", "provider", ref.Ref.Name)
				skipReasons = append(skipReasons, fmt.Sprintf("ExternalProvider %q not found in namespace %q", ref.Ref.Name, model.Namespace))
				continue
			}
			return fmt.Errorf("failed to get ExternalProvider %q: %w", ref.Ref.Name, err)
		}
		if provider.Status.Phase != "Ready" {
			logger.Info("ExternalProvider not ready, skipping", "provider", ref.Ref.Name, "phase", provider.Status.Phase)
			skipReasons = append(skipReasons, fmt.Sprintf("ExternalProvider %q is not ready (phase: %s)", ref.Ref.Name, provider.Status.Phase))
			continue
		}
		if _, err := ctrlcommon.ResolvePath(ref.Path, mergeConfig(provider.Spec.Config, ref.Config), ref.TargetModel); err != nil {
			logger.Error(err, "path resolution failed, skipping", "provider", ref.Ref.Name, "path", ref.Path)
			skipReasons = append(skipReasons, fmt.Sprintf("path %q: %v", ref.Path, err))
			continue
		}
		conn, err := ctrlcommon.GetConnectionSettings(provider.GetAnnotations())
		if err != nil {
			logger.Error(err, "invalid connection annotations, skipping", "provider", ref.Ref.Name)
			skipReasons = append(skipReasons, fmt.Sprintf("ExternalProvider %q: %v", ref.Ref.Name, err))
			continue
		}
		resolved = append(resolved, resolvedRef{
			providerName:     provider.Name,
			providerEndpoint: provider.Spec.Endpoint,
			targetModel:      ref.TargetModel,
			port:             conn.Port,
		})
	}

	if len(resolved) == 0 {
		if !localRef && len(model.Spec.ExternalProviderRefs) > 0 {
			// Foreign-only reference set: nothing can serve the model, and
			// AGC does not claim models by reference shape — in namespaces
			// selecting IPP it never writes model status
			// (cleanupUnselectedModel), so IPP stays the status owner.
			// Withdraw the route rather than keep last-known-good: the
			// reference set is unservable, not transiently failing.
			if err := r.deleteOwnedHTTPRoute(ctx, model); err != nil {
				return fmt.Errorf("failed to remove stale HTTPRoute: %w", err)
			}
			model.Status.HTTPRouteName = ""
		}
		// A mixed-shape model whose local references all fail resolution
		// keeps its last-known-good route, exactly like a local-only model:
		// the shape is servable, so this is a transient readiness failure
		// rather than a handoff. (Main withdrew the route whenever a
		// foreign reference was present; that rationale only holds for
		// unservable shapes, handled above.)
		return fmt.Errorf("ExternalModel %q: no provider refs resolved successfully: %s", model.Name, strings.Join(skipReasons, "; "))
	}

	labels := commonLabels(model.Name)
	hr := buildHTTPRoute(
		resolved,
		model.Name,
		clientModelName(model),
		model.Namespace,
		r.gatewayName(),
		r.gatewayNamespace(),
		r.routeTimeout(),
		labels,
	)

	if err := controllerutil.SetControllerReference(model, hr, r.Scheme); err != nil {
		return fmt.Errorf("failed to set owner on HTTPRoute: %w", err)
	}

	if err := r.applyHTTPRoute(ctx, logger, hr); err != nil {
		return fmt.Errorf("failed to apply HTTPRoute: %w", err)
	}

	providerNames := make([]string, len(resolved))
	for i, rr := range resolved {
		providerNames[i] = rr.providerName
	}
	logger.Info("ExternalModel HTTPRoute reconciled",
		"httpRoute", model.Name,
		"providers", providerNames,
		"targetModel", resolved[0].targetModel,
	)
	return nil
}

// deleteOwnedHTTPRoute deletes the HTTPRoute only if this ExternalModel controls it.
func (r *Reconciler) deleteOwnedHTTPRoute(ctx context.Context, model *inferencev1alpha1.ExternalModel) error {
	route := &gatewayapiv1.HTTPRoute{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(model), route); err != nil {
		return client.IgnoreNotFound(err)
	}
	if route.Labels[ctrlcommon.LabelManagedBy] != managedByValue || !metav1.IsControlledBy(route, model) {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, route, client.Preconditions{UID: &route.UID}))
}

func (r *Reconciler) setStatus(ctx context.Context, logger logr.Logger, model *inferencev1alpha1.ExternalModel, phase string, condStatus metav1.ConditionStatus, reason, message string) {
	model.Status.Phase = phase
	meta.SetStatusCondition(&model.Status.Conditions, metav1.Condition{
		Type:               ctrlcommon.ConditionTypeReady,
		Status:             condStatus,
		ObservedGeneration: model.Generation,
		Reason:             reason,
		Message:            message,
	})
	if err := r.Status().Update(ctx, model); err != nil {
		logger.Error(err, "failed to update ExternalModel status")
	}
}

func (r *Reconciler) applyHTTPRoute(ctx context.Context, logger logr.Logger, desired *gatewayapiv1.HTTPRoute) error {
	existing := &gatewayapiv1.HTTPRoute{}
	err := r.Get(ctx, types.NamespacedName{Name: desired.Name, Namespace: desired.Namespace}, existing)
	if apierrors.IsNotFound(err) {
		logger.Info("Creating HTTPRoute", "name", desired.Name)
		return r.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	if equality.Semantic.DeepEqual(existing.Spec, desired.Spec) &&
		equality.Semantic.DeepEqual(existing.Labels, desired.Labels) &&
		equality.Semantic.DeepEqual(existing.OwnerReferences, desired.OwnerReferences) {
		return nil
	}
	existing.Spec = desired.Spec
	existing.Labels = desired.Labels
	existing.OwnerReferences = desired.OwnerReferences
	logger.Info("Updating HTTPRoute", "name", desired.Name)
	return r.Update(ctx, existing)
}

// MapProviderToModels returns reconcile requests for all ExternalModels that
// reference the changed ExternalProvider.
func (r *Reconciler) MapProviderToModels(ctx context.Context, obj client.Object) []reconcile.Request {
	provider := obj.(*inferencev1alpha1.ExternalProvider)
	modelList := &inferencev1alpha1.ExternalModelList{}
	if err := r.List(ctx, modelList, client.InNamespace(provider.Namespace)); err != nil {
		return nil
	}

	var requests []reconcile.Request
	for i := range modelList.Items {
		model := &modelList.Items[i]
		for _, ref := range model.Spec.ExternalProviderRefs {
			if ref.Ref.Name == provider.Name {
				requests = append(requests, reconcile.Request{
					NamespacedName: types.NamespacedName{
						Name:      model.Name,
						Namespace: model.Namespace,
					},
				})
			}
		}
	}
	return requests
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	managed, err := ctrlcommon.NewManagedCache(mgr, managedByValue)
	if err != nil {
		return err
	}
	enqueueOwner := ctrlcommon.EnqueueOwner(mgr, &inferencev1alpha1.ExternalModel{})

	b := ctrl.NewControllerManagedBy(mgr).
		For(&inferencev1alpha1.ExternalModel{}).
		Watches(&inferencev1alpha1.ExternalProvider{},
			handler.EnqueueRequestsFromMapFunc(r.MapProviderToModels)).
		Named("external-model-controller")

	if ok, err := ctrlcommon.IsCRDAvailable(mgr, &gatewayapiv1.HTTPRoute{}); err != nil {
		return err
	} else if ok {
		b = b.WatchesRawSource(source.Kind[client.Object](managed, &gatewayapiv1.HTTPRoute{}, enqueueOwner))
	}

	return b.Complete(r)
}

func commonLabels(modelName string) map[string]string {
	return map[string]string{
		ctrlcommon.LabelManagedBy: managedByValue,
		labelExternalModel:        modelName,
	}
}

// selectedProviderHeader is the canonical header name from the plugin package.
const selectedProviderHeader = gatewayapiv1.HTTPHeaderName(providerresolver.SelectedProviderHeader)

// clientModelName is the name clients put in the request "model" field and
// that body-field-to-header copies into X-Gateway-Model-Name. The resolver
// keys its store by this same value, so the HTTPRoute header match must use
// it rather than metadata.name or the two never agree when spec.modelName is set.
func clientModelName(model *inferencev1alpha1.ExternalModel) string {
	if model.Spec.ModelName != "" {
		return model.Spec.ModelName
	}
	return model.Name
}

// buildHTTPRoute builds the HTTPRoute for an ExternalModel. modelName is the
// CR name (route name, labels, per-model path prefix); clientModelName is the
// value matched against X-Gateway-Model-Name.
func buildHTTPRoute(refs []resolvedRef, modelName, clientModelName, namespace string, gatewayName, gatewayNamespace, routeTimeout string, labels map[string]string) *gatewayapiv1.HTTPRoute {
	gwNamespace := gatewayapiv1.Namespace(gatewayNamespace)
	pathType := gatewayapiv1.PathMatchPathPrefix
	pathPrefix := "/" + namespace + "/" + modelName
	headerType := gatewayapiv1.HeaderMatchExact
	timeout := gatewayapiv1.Duration(routeTimeout)

	var rules []gatewayapiv1.HTTPRouteRule

	for _, ref := range refs {
		refPort := gatewayapiv1.PortNumber(ref.port)
		backendRefs := []gatewayapiv1.HTTPBackendRef{{
			BackendRef: gatewayapiv1.BackendRef{
				BackendObjectReference: gatewayapiv1.BackendObjectReference{
					Name: gatewayapiv1.ObjectName(ref.providerName),
					Port: &refPort,
				},
			},
		}}
		filters := []gatewayapiv1.HTTPRouteFilter{{
			Type: gatewayapiv1.HTTPRouteFilterRequestHeaderModifier,
			RequestHeaderModifier: &gatewayapiv1.HTTPHeaderFilter{
				Set: []gatewayapiv1.HTTPHeader{
					{Name: "Host", Value: ref.providerEndpoint},
				},
			},
		}}

		rules = append(rules, gatewayapiv1.HTTPRouteRule{
			Matches: []gatewayapiv1.HTTPRouteMatch{{
				Path: &gatewayapiv1.HTTPPathMatch{Type: &pathType, Value: &pathPrefix},
				Headers: []gatewayapiv1.HTTPHeaderMatch{{
					Name: selectedProviderHeader, Type: &headerType, Value: ref.providerName,
				}},
			}},
			BackendRefs: backendRefs,
			Filters:     filters,
			Timeouts:    &gatewayapiv1.HTTPRouteTimeouts{Request: &timeout},
		})

		rules = append(rules, gatewayapiv1.HTTPRouteRule{
			Matches: []gatewayapiv1.HTTPRouteMatch{{
				Path: &gatewayapiv1.HTTPPathMatch{Type: &pathType, Value: func() *string { s := "/"; return &s }()},
				Headers: []gatewayapiv1.HTTPHeaderMatch{
					{Name: "X-Gateway-Model-Name", Type: &headerType, Value: clientModelName},
					{Name: selectedProviderHeader, Type: &headerType, Value: ref.providerName},
				},
			}},
			BackendRefs: backendRefs,
			Filters:     filters,
			Timeouts:    &gatewayapiv1.HTTPRouteTimeouts{Request: &timeout},
		})
	}

	// Fallback rules (no x-ipp-selected-provider): route to refs[0]
	fallbackPort := gatewayapiv1.PortNumber(refs[0].port)
	fallbackBackendRefs := []gatewayapiv1.HTTPBackendRef{{
		BackendRef: gatewayapiv1.BackendRef{
			BackendObjectReference: gatewayapiv1.BackendObjectReference{
				Name: gatewayapiv1.ObjectName(refs[0].providerName),
				Port: &fallbackPort,
			},
		},
	}}
	fallbackFilters := []gatewayapiv1.HTTPRouteFilter{{
		Type: gatewayapiv1.HTTPRouteFilterRequestHeaderModifier,
		RequestHeaderModifier: &gatewayapiv1.HTTPHeaderFilter{
			Set: []gatewayapiv1.HTTPHeader{
				{Name: "Host", Value: refs[0].providerEndpoint},
			},
		},
	}}

	rules = append(rules,
		gatewayapiv1.HTTPRouteRule{
			Matches: []gatewayapiv1.HTTPRouteMatch{{
				Path: &gatewayapiv1.HTTPPathMatch{Type: &pathType, Value: &pathPrefix},
			}},
			BackendRefs: fallbackBackendRefs,
			Filters:     fallbackFilters,
			Timeouts:    &gatewayapiv1.HTTPRouteTimeouts{Request: &timeout},
		},
		gatewayapiv1.HTTPRouteRule{
			Matches: []gatewayapiv1.HTTPRouteMatch{{
				Headers: []gatewayapiv1.HTTPHeaderMatch{
					{Name: "X-Gateway-Model-Name", Type: &headerType, Value: clientModelName},
				},
			}},
			BackendRefs: fallbackBackendRefs,
			Filters:     fallbackFilters,
			Timeouts:    &gatewayapiv1.HTTPRouteTimeouts{Request: &timeout},
		},
	)

	return &gatewayapiv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      modelName,
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: gatewayapiv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayapiv1.CommonRouteSpec{
				ParentRefs: []gatewayapiv1.ParentReference{{
					Name:      gatewayapiv1.ObjectName(gatewayName),
					Namespace: &gwNamespace,
				}},
			},
			Rules: rules,
		},
	}
}

func mergeConfig(providerConfig, modelConfig map[string]string) map[string]string {
	merged := make(map[string]string, len(providerConfig)+len(modelConfig))
	for k, v := range providerConfig {
		merged[k] = v
	}
	for k, v := range modelConfig {
		merged[k] = v
	}
	return merged
}
