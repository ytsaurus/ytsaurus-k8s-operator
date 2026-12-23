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

func (r *ChytReconciler) Sync(ctx context.Context, resource *ytv1.Chyt, ytsaurus *ytv1.Ytsaurus) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	chyt := apiproxy.NewChyt(resource, r.Client, r.Recorder, r.Scheme)

	cfgen := ytconfig.NewLocalNodeGenerator(ytcluster.NewCluster(ytsaurus), resource.Name, r.ClusterDomain)

	component := components.NewChyt(cfgen, chyt, ytsaurus)

	err := component.Fetch(ctx)
	if err != nil {
		logger.Error(err, "failed to fetch CHYT status for controller")
		return ctrl.Result{Requeue: true}, err
	}

	if chyt.GetResource().Status.ReleaseStatus == ytv1.ChytReleaseStatusFinished {
		return ctrl.Result{}, nil
	}

	status, err := component.Sync(ctx, true)
	if err != nil {
		return ctrl.Result{}, err
	}

	if status.SyncStatus == components.SyncStatusBlocked {
		// Watch event wakes up reconciler when YTsaurus cluster becomes ready to work.
		logger.Info("CHYT initialization is blocked", "message", status.Message)
		return ctrl.Result{}, nil
	}

	if status.SyncStatus == components.SyncStatusReady {
		logger.Info("CHYT initialization finished")

		err := chyt.SaveReleaseStatus(ctx, ytv1.ChytReleaseStatusFinished)
		return ctrl.Result{Requeue: true}, err
	}

	if _, err := component.Sync(ctx, false); err != nil {
		logger.Error(err, "component sync failed", "component", "chyt")
		return ctrl.Result{Requeue: true}, err
	}

	if err := chyt.UpdateStatus(ctx); err != nil {
		logger.Error(err, "update chyt status failed")
		return ctrl.Result{Requeue: true}, err
	}

	return ctrl.Result{Requeue: true}, nil
}
