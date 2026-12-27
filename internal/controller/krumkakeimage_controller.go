package controller

import (
	"errors"
	"net/http"
	"slices"

	infrastructurev1beta1 "github.com/chitoku-k/cluster-api-provider-krumkake/api/v1beta1"
	"github.com/chitoku-k/cluster-api-provider-krumkake/context"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/vultr/govultr/v3"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/cluster-api/util/patch"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
)

type KrumkakeImageReconciler struct {
	client.Client
	Scheme                     *runtime.Scheme
	TalosContentLibraryID      string
	TalosContentLibraryService machineapi.ContentLibraryServiceClient
	VultrSnapshotService       govultr.SnapshotService
	HTTPClient                 *http.Client
}

// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=krumkakeimages,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=krumkakeimages/status,verbs=get;update;patch

func (r *KrumkakeImageReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	log.Info("Reconciling KrumkakeImage")

	krumkakeImage := &infrastructurev1beta1.KrumkakeImage{}
	if err := r.Get(ctx, req.NamespacedName, krumkakeImage); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	imageCtx := context.ImageContext{
		Context:       ctx,
		KrumkakeImage: krumkakeImage,
		Logger:        ctrl.LoggerFrom(ctx).WithName(req.String()),
	}

	patchHelper, err := patch.NewHelper(krumkakeImage, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	defer func() {
		if err := imageCtx.Patch(patchHelper); err != nil {
			imageCtx.Logger.Error(err, "failed to patch KrumkakeImage")
		}
	}()

	if !controllerutil.ContainsFinalizer(krumkakeImage, infrastructurev1beta1.ImageFinalizer) {
		controllerutil.AddFinalizer(krumkakeImage, infrastructurev1beta1.ImageFinalizer)
		return ctrl.Result{}, nil
	}

	if !krumkakeImage.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(imageCtx)
	} else {
		return r.reconcileNormal(imageCtx)
	}
}

func (r *KrumkakeImageReconciler) reconcileNormal(ctx context.ImageContext) (ctrl.Result, error) {
	krumkakeMachineList := &infrastructurev1beta1.KrumkakeMachineList{}
	if err := r.List(ctx, krumkakeMachineList, client.MatchingFields{"spec.imageName": ctx.KrumkakeImage.Name}); err != nil {
		return ctrl.Result{}, err
	}

	var result ctrl.Result
	var errs error

	if found := slices.ContainsFunc(krumkakeMachineList.Items, func(krumkakeMachine infrastructurev1beta1.KrumkakeMachine) bool {
		return krumkakeMachine.Spec.Talos != nil
	}); found {
		r, err := r.reconcileNormalTalos(ctx)
		if err != nil {
			errs = errors.Join(errs, err)
		}
		result = ctrl.Result{RequeueAfter: max(result.RequeueAfter, r.RequeueAfter)}
	}

	if found := slices.ContainsFunc(krumkakeMachineList.Items, func(krumkakeMachine infrastructurev1beta1.KrumkakeMachine) bool {
		return krumkakeMachine.Spec.Vultr != nil
	}); found {
		r, err := r.reconcileNormalVultr(ctx)
		if err != nil {
			errs = errors.Join(errs, err)
		}
		result = ctrl.Result{RequeueAfter: max(result.RequeueAfter, r.RequeueAfter)}
	}

	return result, errs
}

func (r *KrumkakeImageReconciler) reconcileDelete(ctx context.ImageContext) (ctrl.Result, error) {
	var result ctrl.Result
	var errs error

	if library, name, sha256 := ctx.KrumkakeImage.Status.Talos.GetLibraryNameSHA(); library != "" && name != "" && sha256 != "" {
		r, err := r.reconcileDeleteTalos(ctx, library, name, sha256)
		if err != nil {
			errs = errors.Join(errs, err)
		}
		result = ctrl.Result{RequeueAfter: max(result.RequeueAfter, r.RequeueAfter)}
	}

	if snapshotID := ctx.KrumkakeImage.Status.Vultr.GetSnapshotID(); snapshotID != "" {
		r, err := r.reconcileDeleteVultr(ctx, snapshotID)
		if err != nil {
			errs = errors.Join(errs, err)
		}
		result = ctrl.Result{RequeueAfter: max(result.RequeueAfter, r.RequeueAfter)}
	}

	controllerutil.RemoveFinalizer(ctx.KrumkakeImage, infrastructurev1beta1.ImageFinalizer)
	return result, errs
}

func (r *KrumkakeImageReconciler) KrumkakeMachineToKrumkakeImages(ctx context.Context, obj client.Object) []ctrl.Request {
	krumkakeMachine := obj.(*infrastructurev1beta1.KrumkakeMachine)
	if krumkakeMachine.Spec.ImageName == "" || krumkakeMachine.Spec.Vultr != nil && krumkakeMachine.Spec.Talos != nil {
		return nil
	}

	name := client.ObjectKey{Namespace: krumkakeMachine.Namespace, Name: krumkakeMachine.Spec.ImageName}
	return []ctrl.Request{
		{NamespacedName: name},
	}
}

func (r *KrumkakeImageReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&infrastructurev1beta1.KrumkakeImage{}).
		Watches(
			&infrastructurev1beta1.KrumkakeMachine{},
			handler.EnqueueRequestsFromMapFunc(r.KrumkakeMachineToKrumkakeImages),
		).
		Complete(r)
}
