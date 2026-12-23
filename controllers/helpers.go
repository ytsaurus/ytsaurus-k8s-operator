package controllers

import (
	"context"
	"net"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/go-logr/logr"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
)

const (
	remoteClusterSpecField = "remoteClusterSpec"
	ytsaurusField          = "ytsaurus"
)

func GuessClusterDomain(ctx context.Context) (string, error) {
	apiSvc := "kubernetes.default.svc"
	cname, err := net.DefaultResolver.LookupCNAME(ctx, apiSvc)
	if err != nil {
		return "", err
	}

	clusterDomain := strings.TrimPrefix(cname, apiSvc)
	clusterDomain = strings.TrimPrefix(clusterDomain, ".")
	clusterDomain = strings.TrimSuffix(clusterDomain, ".")

	return clusterDomain, nil
}

type BaseReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder

	ControllerName        string
	WatchOperatorInstance string
	ClusterDomain         string
}

func (r *BaseReconciler) LogConstructor(request *reconcile.Request) logr.Logger {
	logger := log.Log.WithName(r.ControllerName)
	if request != nil {
		logger = logger.WithValues("controllerResource", request.String())
	}
	return logger
}

func (r *BaseReconciler) ShouldIgnoreResource(ctx context.Context, object client.Object) bool {
	// Redundant check and prevention for possible misconfiguration.
	// Normally resources should be filtered by controller runtime cache management.
	// Ignore resources with operator instance label even when started without instance scope.
	if instance := object.GetLabels()[consts.YTOperatorInstanceLabelName]; instance != r.WatchOperatorInstance {
		logger := log.FromContext(ctx)
		logger.Info(
			"Resource is managed by other operator instance",
			"resourceInstance", instance,
			"operatorInstance", r.WatchOperatorInstance,
		)
		return true
	}
	return false
}

// ytsaurusReadyToWorkPredicate filters events which could unblock resources waiting for YTsaurus cluster.
func ytsaurusReadyToWorkPredicate() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldYtsaurus, oldOk := e.ObjectOld.(*ytv1.Ytsaurus)
			newYtsaurus, newOk := e.ObjectNew.(*ytv1.Ytsaurus)
			return oldOk && newOk &&
				!apiproxy.IsClusterReadyToWork(oldYtsaurus.Status.State) &&
				apiproxy.IsClusterReadyToWork(newYtsaurus.Status.State)
		},
		DeleteFunc: func(event.DeleteEvent) bool {
			return false
		},
	}
}
