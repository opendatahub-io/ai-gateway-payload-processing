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

package common

import (
	"context"
	"fmt"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const driftRepairDelay = 5 * time.Second

// NewManagedCache returns a cache limited to objects labeled managed-by=managedBy.
// The manager starts it. Watching through the manager's own cache would load every
// object of the watched kinds in the cluster.
func NewManagedCache(mgr ctrl.Manager, managedBy string) (cache.Cache, error) {
	opts := cache.Options{
		HTTPClient:           mgr.GetHTTPClient(),
		Scheme:               mgr.GetScheme(),
		Mapper:               mgr.GetRESTMapper(),
		DefaultLabelSelector: labels.SelectorFromSet(labels.Set{LabelManagedBy: managedBy}),
	}
	// Same scope as the manager's cache.
	if namespace := os.Getenv("NAMESPACE"); namespace != "" {
		opts.DefaultNamespaces = map[string]cache.Config{namespace: {}}
	}
	managed, err := cache.New(mgr.GetConfig(), opts)
	if err != nil {
		return nil, fmt.Errorf("failed to create cache for %s: %w", managedBy, err)
	}
	if err := mgr.Add(managed); err != nil {
		return nil, fmt.Errorf("failed to add cache for %s: %w", managedBy, err)
	}
	return managed, nil
}

// IsCRDAvailable reports whether the cluster serves the kind of obj. A watch on a
// missing kind stops the whole process at startup.
func IsCRDAvailable(mgr ctrl.Manager, obj client.Object) (bool, error) {
	gvk, err := apiutil.GVKForObject(obj, mgr.GetScheme())
	if err != nil {
		return false, err
	}
	_, err = mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
	if meta.IsNoMatchError(err) {
		ctrl.Log.WithName("setup").Info("CRD not found, changes to this kind will not be reverted until it is installed and this pod restarts", "gvk", gvk.String())
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to look up %s: %w", gvk, err)
	}
	return true, nil
}

type queue = workqueue.TypedRateLimitingInterface[reconcile.Request]

// EnqueueOwner reconciles the controller owner of an updated or deleted object
// after driftRepairDelay. Every pod runs the controllers without leader election,
// so without the delay two versions that want different specs would overwrite each
// other in a tight loop.
func EnqueueOwner(mgr ctrl.Manager, owner client.Object) handler.EventHandler {
	h := handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), owner, handler.OnlyControllerOwner())
	return handler.Funcs{
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q queue) {
			h.Update(ctx, e, delayedQueue{q})
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q queue) {
			h.Delete(ctx, e, delayedQueue{q})
		},
	}
}

type delayedQueue struct{ queue }

func (q delayedQueue) Add(req reconcile.Request) {
	q.AddAfter(req, driftRepairDelay)
}
