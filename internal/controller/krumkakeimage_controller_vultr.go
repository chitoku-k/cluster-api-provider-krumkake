package controller

import (
	"net/http"
	"time"

	infrastructurev1beta1 "github.com/chitoku-k/cluster-api-provider-krumkake/api/v1beta1"
	"github.com/chitoku-k/cluster-api-provider-krumkake/context"
	"github.com/vultr/govultr/v3"
	ctrl "sigs.k8s.io/controller-runtime"
)

func (r *KrumkakeImageReconciler) reconcileNormalVultr(ctx context.ImageContext) (ctrl.Result, error) {
	switch ctx.KrumkakeImage.Status.Vultr.GetSnapshotStatus() {
	case infrastructurev1beta1.SnapshotStatusNone:
		url, err := r.resolveImageURL(ctx, ctx.KrumkakeImage.Spec.URL)
		if err != nil {
			return ctrl.Result{}, err
		}

		snapshot, _, err := r.VultrSnapshotService.CreateFromURL(ctx, &govultr.SnapshotURLReq{URL: url, UEFI: new(ctx.KrumkakeImage.Spec.UEFI)})
		if err != nil {
			ctx.KrumkakeImage.Status.Vultr.SnapshotStatus = new(infrastructurev1beta1.SnapshotStatusError)
			return ctrl.Result{}, err
		}
		ctx.KrumkakeImage.Status.Vultr.SnapshotID = snapshot.ID

		switch snapshot.Status {
		case "pending":
			ctx.KrumkakeImage.Status.Vultr.SnapshotStatus = new(infrastructurev1beta1.SnapshotStatusPending)
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil

		default:
			ctx.Logger.Info("unexpected snapshot status", "id", snapshot.ID, "status", snapshot.Status)
			ctx.KrumkakeImage.Status.Vultr.SnapshotStatus = new(infrastructurev1beta1.SnapshotStatusError)
			return ctrl.Result{}, nil
		}

	case infrastructurev1beta1.SnapshotStatusPending:
		snapshot, res, err := r.VultrSnapshotService.Get(ctx, ctx.KrumkakeImage.Status.Vultr.GetSnapshotID())
		if err != nil {
			if res != nil && res.StatusCode == http.StatusNotFound {
				ctx.KrumkakeImage.Status.Vultr.SnapshotID = ""
				ctx.KrumkakeImage.Status.Vultr.SnapshotStatus = new(infrastructurev1beta1.SnapshotStatusError)
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}

		switch snapshot.Status {
		case "complete":
			ctx.KrumkakeImage.Status.Vultr.SnapshotStatus = new(infrastructurev1beta1.SnapshotStatusComplete)

		case "pending":
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil

		default:
			ctx.Logger.Info("unexpected snapshot status", "id", snapshot.ID, "status", snapshot.Status)
			ctx.KrumkakeImage.Status.Vultr.SnapshotStatus = new(infrastructurev1beta1.SnapshotStatusError)
			return ctrl.Result{}, nil
		}
	}

	return ctrl.Result{}, nil
}

func (r *KrumkakeImageReconciler) resolveImageURL(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return "", err
	}

	res, err := r.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = res.Body.Close()
	}()

	return res.Request.URL.String(), nil
}

func (r *KrumkakeImageReconciler) reconcileDeleteVultr(ctx context.ImageContext, snapshotID string) (ctrl.Result, error) {
	if err := r.VultrSnapshotService.Delete(ctx, snapshotID); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}
