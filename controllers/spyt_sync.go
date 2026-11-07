package controllers

import (
	"context"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/components"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytcluster"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func (r *SpytReconciler) Sync(ctx context.Context, resource *ytv1.Spyt, ytsaurus *ytv1.Ytsaurus) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	spyt := apiproxy.NewSpyt(resource, r.Client, r.Recorder, r.Scheme)

	cfgen := ytconfig.NewLocalNodeGenerator(ytcluster.NewCluster(ytsaurus), resource.Name, r.ClusterDomain)

	component := components.NewSpyt(cfgen, spyt, ytsaurus)

	err := component.Fetch(ctx)
	if err != nil {
		logger.Error(err, "failed to fetch SPYT status for controller")
		return ctrl.Result{Requeue: true}, err
	}

	if spyt.GetResource().Status.ReleaseStatus == ytv1.SpytReleaseStatusFinished {
		return ctrl.Result{}, nil
	}

	componentStatus, err := component.Sync(ctx, true)
	if err != nil {
		return ctrl.Result{}, err
	}

	if componentStatus.SyncStatus == components.SyncStatusBlocked {
		// Watch event wakes up reconciler when YTsaurus cluster becomes ready to work.
		logger.Info("SPYT initialization is blocked", "message", componentStatus.Message)
		return ctrl.Result{}, nil
	}

	if componentStatus.SyncStatus == components.SyncStatusReady {
		logger.Info("SPYT initialization finished")

		err := spyt.SaveReleaseStatus(ctx, ytv1.SpytReleaseStatusFinished)
		return ctrl.Result{Requeue: true}, err
	}

	if _, err := component.Sync(ctx, false); err != nil {
		logger.Error(err, "component sync failed", "component", "spyt")
		return ctrl.Result{Requeue: true}, err
	}

	if err := spyt.UpdateStatus(ctx); err != nil {
		logger.Error(err, "update spyt status failed")
		return ctrl.Result{Requeue: true}, err
	}

	return ctrl.Result{Requeue: true}, nil
}
