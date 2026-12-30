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

package main

import (
	"os"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	gatewayapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	inferencev1alpha1 "github.com/opendatahub-io/ai-gateway-payload-processing/api/inference/v1alpha1"
	"github.com/opendatahub-io/ai-gateway-payload-processing/pkg/controller/externalmodel"
	"github.com/opendatahub-io/ai-gateway-payload-processing/pkg/controller/externalprovider"
	"github.com/opendatahub-io/ai-gateway-payload-processing/pkg/controller/legacymigration"
)

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(inferencev1alpha1.AddToScheme(scheme))
	utilruntime.Must(gatewayapiv1.Install(scheme))
}

// setupProviderController registers the ExternalProvider controller.
// It creates Service, ServiceEntry, and DestinationRule resources.
// ExternalModel changes re-evaluate whether IPP may write provider status
func setupProviderController(mgr ctrl.Manager) error {
	return (&externalprovider.Reconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr)
}

// setupModelController registers the ExternalModel controller.
// It creates HTTPRoute resources with the configured gateway parent ref.
func setupModelController(mgr ctrl.Manager) error {
	return (&externalmodel.Reconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		GatewayName:      os.Getenv("GATEWAY_NAME"),
		GatewayNamespace: os.Getenv("GATEWAY_NAMESPACE"),
	}).SetupWithManager(mgr)
}

// setupLegacyMigrationController registers the legacy migration controller.
// It watches maas.opendatahub.io ExternalModel CRs and creates corresponding
// inference.opendatahub.io ExternalProvider + ExternalModel CRs.
// Skips registration if the legacy CRD is not installed on the cluster.
func setupLegacyMigrationController(mgr ctrl.Manager) error {
	gvk := legacymigration.LegacyExternalModelGVK
	_, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		ctrl.Log.WithName("setup").Info("legacy ExternalModel CRD not found, skipping migration controller",
			"group", gvk.Group, "version", gvk.Version, "kind", gvk.Kind)
		return nil
	}

	legacyObj := &unstructured.Unstructured{}
	legacyObj.SetGroupVersionKind(gvk)

	return ctrl.NewControllerManagedBy(mgr).
		For(legacyObj).
		Named("legacy-migration").
		Complete(&legacymigration.Reconciler{Client: mgr.GetClient()})
}
