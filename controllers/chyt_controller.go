/*
Copyright 2023.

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

package controllers

import (
	"context"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
)

// ChytReconciler reconciles a Chyt object
type ChytReconciler struct {
	BaseReconciler
}

//+kubebuilder:rbac:groups=cluster.ytsaurus.tech,resources=chyts,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=cluster.ytsaurus.tech,resources=chyts/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=cluster.ytsaurus.tech,resources=chyts/finalizers,verbs=update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the Chyt object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.14.4/pkg/reconcile
func (r *ChytReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var chyt ytv1.Chyt
	if err := r.Get(ctx, req.NamespacedName, &chyt); err != nil {
		logger.Error(err, "unable to fetch Chyt")
		// we'll ignore not-found errors, since they can't be fixed by an immediate
		// requeue (we'll need to wait for a new notification), and we can get them
		// on deleted requests.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Changing operator instance label triggers watch event, no need to poll.
	if r.ShouldIgnoreResource(ctx, &chyt) {
		return ctrl.Result{}, nil
	}

	var ytsaurus ytv1.Ytsaurus
	ytsaurusName := types.NamespacedName{Name: chyt.Spec.Ytsaurus.Name, Namespace: req.Namespace}
	if err := r.Get(ctx, ytsaurusName, &ytsaurus); err != nil {
		logger.Error(err, "unable to fetch Ytsaurus for chyt")
		return ctrl.Result{RequeueAfter: time.Second * 10}, err
	}

	logger.V(1).Info("found Chyt")

	return r.Sync(ctx, &chyt, &ytsaurus)
}

// SetupWithManager sets up the controller with the Manager.
func (r *ChytReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// See https://book.kubebuilder.io/reference/watching-resources/externally-managed for the reference implementation
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &ytv1.Chyt{}, ytsaurusField, func(rawObj client.Object) []string {
		chyt := rawObj.(*ytv1.Chyt)
		if chyt.Spec.Ytsaurus == nil {
			return nil
		}
		return []string{chyt.Spec.Ytsaurus.Name}
	}); err != nil {
		return err
	}

	return ctrl.NewControllerManagedBy(mgr).
		WithLogConstructor(r.LogConstructor).
		For(&ytv1.Chyt{}).
		Owns(&batchv1.Job{}).
		Owns(&corev1.Secret{}).
		Watches(
			&ytv1.Ytsaurus{},
			handler.EnqueueRequestsFromMapFunc(r.findChytForYtsaurus),
			builder.WithPredicates(ytsaurusReadyToWorkPredicate()),
		).
		Complete(r)
}

func (r *ChytReconciler) findChytForYtsaurus(ctx context.Context, ytsaurus client.Object) []reconcile.Request {
	attachedChyts := &ytv1.ChytList{}
	listOps := &client.ListOptions{
		FieldSelector: fields.OneTermEqualSelector(ytsaurusField, ytsaurus.GetName()),
		Namespace:     ytsaurus.GetNamespace(),
	}
	if err := r.List(ctx, attachedChyts, listOps); err != nil {
		log.FromContext(ctx).Error(err, "unable to list Chyt for ytsaurus")
		return nil
	}

	var requests []reconcile.Request
	for _, item := range attachedChyts.Items {
		if item.Status.ReleaseStatus == ytv1.ChytReleaseStatusFinished {
			continue
		}
		requests = append(requests, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(&item),
		})
	}
	return requests
}
