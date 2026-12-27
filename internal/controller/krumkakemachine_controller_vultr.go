package controller

import (
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	infrastructurev1beta1 "github.com/chitoku-k/cluster-api-provider-krumkake/api/v1beta1"
	"github.com/chitoku-k/cluster-api-provider-krumkake/context"
	"github.com/vultr/govultr/v3"
	"k8s.io/utils/ptr"
	clusterv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	providerIDPrefixVultr = "vultr://"
)

func (r *KrumkakeMachineReconciler) reconcileNormalVultr(ctx context.MachineContext, dataSecretValue []byte, krumkakeImage *infrastructurev1beta1.KrumkakeImage) (ctrl.Result, error) {
	var instance *govultr.Instance
	var res *http.Response
	var err error
	if ctx.KrumkakeMachine.Spec.ProviderID == "" {
		if ptr.Deref(krumkakeImage.Status.Vultr.SnapshotStatus, infrastructurev1beta1.SnapshotStatusNone) != infrastructurev1beta1.SnapshotStatusComplete {
			return ctrl.Result{}, nil
		}

		var attachVPC []string
		if vpcID := ctx.KrumkakeMachine.Spec.Vultr.VPCID; vpcID != "" {
			attachVPC = append(attachVPC, vpcID)
		}

		instance, res, err = r.VultrInstanceService.Create(ctx, &govultr.InstanceCreateReq{
			Region: ctx.KrumkakeMachine.Spec.Vultr.Region,
			Plan:   ctx.KrumkakeMachine.Spec.Vultr.PlanID,
			Label:  ctx.KrumkakeMachine.Name,
			Tags: []string{
				fmt.Sprintf("clusterUID:%s", ctx.KrumkakeCluster.UID),
				fmt.Sprintf("clusterName:%s", ctx.KrumkakeCluster.Name),
				fmt.Sprintf("machineUID:%s", ctx.KrumkakeMachine.UID),
				fmt.Sprintf("machineName:%s", ctx.KrumkakeMachine.Name),
				fmt.Sprintf("namespace:%s", ctx.KrumkakeMachine.Namespace),
			},
			FirewallGroupID: ctx.KrumkakeMachine.Spec.Vultr.FirewallGroupID,
			SnapshotID:      krumkakeImage.Status.Vultr.SnapshotID,
			Hostname:        ctx.KrumkakeMachine.Name,
			EnableIPv6:      new(true),
			AttachVPC:       attachVPC,
			VPCOnly:         &ctx.KrumkakeMachine.Spec.Vultr.VPCOnly,
			SSHKeys:         ctx.KrumkakeMachine.Spec.Vultr.SSHKeys,
			UserData:        base64.StdEncoding.EncodeToString(dataSecretValue),
		})
	} else if instanceID, ok := strings.CutPrefix(ctx.KrumkakeMachine.Spec.ProviderID, providerIDPrefixVultr); ok {
		instance, res, err = r.VultrInstanceService.Get(ctx, instanceID)
	} else {
		return ctrl.Result{}, err
	}

	if err != nil {
		if res != nil && res.StatusCode == http.StatusNotFound {
			ctx.KrumkakeMachine.Spec.ProviderID = ""
			ctx.KrumkakeMachine.Status.Vultr = infrastructurev1beta1.KrumkakeMachineVultrStatus{}
			return ctrl.Result{}, nil
		}
		ctx.KrumkakeMachine.Status.Vultr.ServerStatus = new(infrastructurev1beta1.ServerStatusError)
		return ctrl.Result{}, err
	}

	ctx.KrumkakeMachine.Spec.ProviderID = providerIDPrefixVultr + instance.ID

	ctx.KrumkakeMachine.Status.Addresses = make([]clusterv1beta2.MachineAddress, 0, 4)
	if instance.MainIP != net.IPv4zero.String() {
		ctx.KrumkakeMachine.Status.Addresses = append(ctx.KrumkakeMachine.Status.Addresses, clusterv1beta2.MachineAddress{
			Type:    clusterv1beta2.MachineExternalIP,
			Address: instance.MainIP,
		})
	}
	if instance.V6Network != "" {
		ctx.KrumkakeMachine.Status.Addresses = append(ctx.KrumkakeMachine.Status.Addresses, clusterv1beta2.MachineAddress{
			Type:    clusterv1beta2.MachineExternalIP,
			Address: instance.V6Network + "1",
		})
	}
	if instance.InternalIP != "" {
		ctx.KrumkakeMachine.Status.Addresses = append(ctx.KrumkakeMachine.Status.Addresses, clusterv1beta2.MachineAddress{
			Type:    clusterv1beta2.MachineInternalIP,
			Address: instance.InternalIP,
		})
	}
	ctx.KrumkakeMachine.Status.Addresses = append(ctx.KrumkakeMachine.Status.Addresses, clusterv1beta2.MachineAddress{
		Type:    clusterv1beta2.MachineHostName,
		Address: instance.Hostname,
	})

	ctx.KrumkakeMachine.Status.CPU = int(instance.VCPUCount)
	ctx.KrumkakeMachine.Status.RAM = instance.RAM
	ctx.KrumkakeMachine.Status.Storage = instance.Disk

	switch instance.Status {
	case "active":
		ctx.KrumkakeMachine.Status.Vultr.SubscriptionStatus = new(infrastructurev1beta1.SubscriptionStatusActive)
	case "suspended":
		ctx.KrumkakeMachine.Status.Vultr.SubscriptionStatus = new(infrastructurev1beta1.SubscriptionStatusSuspended)
	case "closed":
		ctx.KrumkakeMachine.Status.Vultr.SubscriptionStatus = new(infrastructurev1beta1.SubscriptionStatusClosed)
	case "pending":
		ctx.KrumkakeMachine.Status.Vultr.SubscriptionStatus = new(infrastructurev1beta1.SubscriptionStatusPending)
	}

	switch instance.PowerStatus {
	case "starting":
		ctx.KrumkakeMachine.Status.Vultr.PowerStatus = new(infrastructurev1beta1.PowerStatusStarting)
	case "stopped":
		ctx.KrumkakeMachine.Status.Vultr.PowerStatus = new(infrastructurev1beta1.PowerStatusStopped)
	case "running":
		ctx.KrumkakeMachine.Status.Vultr.PowerStatus = new(infrastructurev1beta1.PowerStatusRunning)
	}

	switch instance.ServerStatus {
	case "none":
		ctx.KrumkakeMachine.Status.Vultr.ServerStatus = new(infrastructurev1beta1.ServerStatusNone)
	case "locked":
		ctx.KrumkakeMachine.Status.Vultr.ServerStatus = new(infrastructurev1beta1.ServerStatusLocked)
	case "installingbooting":
		ctx.KrumkakeMachine.Status.Vultr.ServerStatus = new(infrastructurev1beta1.ServerStatusInstallingBooting)
	case "ok":
		ctx.KrumkakeMachine.Status.Vultr.ServerStatus = new(infrastructurev1beta1.ServerStatusOK)
		ctx.KrumkakeMachine.Status.Initialization.Provisioned = new(true)
		if err := r.reconcileLoadBalancer(ctx); err != nil {
			return ctrl.Result{}, err
		}
		return r.reconcileNode(ctx)
	}

	return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
}

func (r *KrumkakeMachineReconciler) reconcileDeleteVultr(ctx context.MachineContext) (ctrl.Result, error) {
	if err := r.reconcileLoadBalancer(ctx); err != nil {
		return ctrl.Result{}, err
	}

	if instanceID, ok := strings.CutPrefix(ctx.KrumkakeMachine.Spec.ProviderID, providerIDPrefixVultr); ok {
		instance, res, err := r.VultrInstanceService.Get(ctx, instanceID)
		if err != nil {
			if res != nil && res.StatusCode == http.StatusNotFound {
				ctx.KrumkakeMachine.Spec.ProviderID = ""
				ctx.KrumkakeMachine.Status.Vultr = infrastructurev1beta1.KrumkakeMachineVultrStatus{}
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}

		if err := r.VultrInstanceService.Delete(ctx, instance.ID); err != nil {
			return ctrl.Result{}, err
		}
	}

	controllerutil.RemoveFinalizer(ctx.KrumkakeMachine, infrastructurev1beta1.MachineFinalizer)
	return ctrl.Result{}, nil
}
