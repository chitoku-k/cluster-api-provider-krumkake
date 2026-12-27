package controller

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	infrastructurev1beta1 "github.com/chitoku-k/cluster-api-provider-krumkake/api/v1beta1"
	"github.com/chitoku-k/cluster-api-provider-krumkake/context"
	"github.com/siderolabs/talos/pkg/machinery/api/common"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/cluster-api/util/patch"
	ctrl "sigs.k8s.io/controller-runtime"
)

func (r *KrumkakeImageReconciler) reconcileNormalTalos(ctx context.ImageContext) (ctrl.Result, error) {
	if ctx.KrumkakeImage.Status.Talos.GetImageStatus() == infrastructurev1beta1.ImageStatusNone {
		body, err := r.readImage(ctx, ctx.KrumkakeImage.Spec.URL)
		if err != nil {
			return ctrl.Result{}, err
		}

		cli, err := r.TalosContentLibraryService.Upload(ctx)
		if err != nil {
			_ = body.Close()
			return ctrl.Result{}, err
		}

		if err := cli.Send(&machineapi.ContentLibraryServiceUploadRequest{
			Request: &machineapi.ContentLibraryServiceUploadRequest_Info{
				Info: &machineapi.ContentLibraryServiceUploadInfo{
					LibraryId: r.TalosContentLibraryID,
					Name:      ctx.KrumkakeImage.Name,
				},
			},
		}); err != nil && !errors.Is(err, io.EOF) {
			_ = body.Close()
			return ctrl.Result{}, err
		}

		ctx.KrumkakeImage.Status.Talos.ImageStatus = new(infrastructurev1beta1.ImageStatusPending)
		patchHelper, err := patch.NewHelper(ctx.KrumkakeImage, r.Client)
		if err != nil {
			_ = body.Close()
			return ctrl.Result{}, err
		}

		go func() {
			defer func() {
				_ = body.Close()
				if err := ctx.Patch(patchHelper); err != nil {
					ctx.Logger.Error(err, "failed to patch KrumkakeImage")
				}
			}()

			buf := make([]byte, 1<<20)
			for {
				n, err := body.Read(buf)
				if n > 0 {
					if err := cli.Send(&machineapi.ContentLibraryServiceUploadRequest{
						Request: &machineapi.ContentLibraryServiceUploadRequest_Chunk{
							Chunk: &common.Data{
								Bytes: buf[:n],
							},
						},
					}); err != nil {
						if errors.Is(err, io.EOF) {
							break
						}
						ctx.KrumkakeImage.Status.Talos.ImageStatus = new(infrastructurev1beta1.ImageStatusError)
						return
					}
				}
				if err != nil {
					if errors.Is(err, io.EOF) {
						break
					}
					ctx.KrumkakeImage.Status.Talos.ImageStatus = new(infrastructurev1beta1.ImageStatusError)
					return
				}
			}

			res, err := cli.CloseAndRecv()
			if err != nil {
				ctx.KrumkakeImage.Status.Talos.ImageStatus = new(infrastructurev1beta1.ImageStatusError)
				return
			}

			ctx.KrumkakeImage.Status.Talos.Library = r.TalosContentLibraryID
			ctx.KrumkakeImage.Status.Talos.Name = res.Name
			ctx.KrumkakeImage.Status.Talos.SHA256 = strings.TrimPrefix(res.Digests.GetSha256(), "sha256:")
			ctx.KrumkakeImage.Status.Talos.ImageStatus = new(infrastructurev1beta1.ImageStatusComplete)
		}()
	}

	return ctrl.Result{}, nil
}

func (r *KrumkakeImageReconciler) readImage(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	res, err := r.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}

	if res.StatusCode >= 400 {
		_ = res.Body.Close()
		return nil, fmt.Errorf("failed response: %s", res.Status)
	}

	return res.Body, nil
}

func (r *KrumkakeImageReconciler) reconcileDeleteTalos(ctx context.ImageContext, library, name, sha256 string) (ctrl.Result, error) {
	if _, err := r.TalosContentLibraryService.Delete(ctx, &machineapi.ContentLibraryServiceDeleteRequest{
		LibraryId: library,
		Target: &machineapi.ContentLibraryServiceDeleteRequest_Name{
			Name: name,
		},
	}); err != nil {
		return ctrl.Result{}, err
	}

	if _, err := r.TalosContentLibraryService.Delete(ctx, &machineapi.ContentLibraryServiceDeleteRequest{
		LibraryId: library,
		Target: &machineapi.ContentLibraryServiceDeleteRequest_Sha256{
			Sha256: "sha256:" + sha256,
		},
	}); err != nil {
		if statusCode := status.Code(err); statusCode != codes.FailedPrecondition {
			return ctrl.Result{}, err
		}
	}

	return ctrl.Result{}, nil
}
