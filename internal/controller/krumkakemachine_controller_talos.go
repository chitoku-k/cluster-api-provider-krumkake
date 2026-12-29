package controller

import (
	"net/netip"
	"strconv"
	"strings"
	"time"

	infrastructurev1beta1 "github.com/chitoku-k/cluster-api-provider-krumkake/api/v1beta1"
	"github.com/chitoku-k/cluster-api-provider-krumkake/context"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	configconfig "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"github.com/siderolabs/talos/pkg/machinery/config/container"
	hypervisorcfg "github.com/siderolabs/talos/pkg/machinery/config/types/hypervisor"
	"github.com/siderolabs/talos/pkg/machinery/config/types/meta"
	networkcfg "github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/siderolabs/talos/pkg/machinery/hypervisorhelpers"
	configres "github.com/siderolabs/talos/pkg/machinery/resources/config"
	"github.com/siderolabs/talos/pkg/machinery/resources/hypervisor"
	"go.yaml.in/yaml/v4"
	clusterv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	providerIDPrefixTalos = "talos://"
)

func (r *KrumkakeMachineReconciler) reconcileNormalTalos(ctx context.MachineContext, dataSecretValue []byte, krumkakeImage *infrastructurev1beta1.KrumkakeImage) (ctrl.Result, error) {
	var virtualMachineName string
	if ctx.KrumkakeMachine.Spec.ProviderID == "" {
		if krumkakeImage.Status.Talos.GetImageStatus() != infrastructurev1beta1.ImageStatusComplete {
			return ctrl.Result{}, nil
		}

		var firmwareType hypervisorhelpers.VirtualMachineFirmwareType
		if krumkakeImage.Spec.UEFI {
			firmwareType = hypervisorhelpers.VirtualMachineFirmwareTypeUEFI
		} else {
			firmwareType = hypervisorhelpers.VirtualMachineFirmwareTypeBIOS
		}

		interfacesConfig := make([]hypervisorcfg.VirtualMachineInterface, 0, len(ctx.KrumkakeMachine.Spec.Talos.Networking.Interfaces))
		for _, iface := range ctx.KrumkakeMachine.Spec.Talos.Networking.Interfaces {
			var attachment hypervisorhelpers.VirtualMachineInterfaceAttachment
			switch iface.Attachment {
			case infrastructurev1beta1.KrumkakeMachineTalosInterfaceAttachmentMacvtap:
				attachment = hypervisorhelpers.VirtualMachineInterfaceAttachmentMacvtap
			case infrastructurev1beta1.KrumkakeMachineTalosInterfaceAttachmentBridge:
				attachment = hypervisorhelpers.VirtualMachineInterfaceAttachmentBridge
			}

			interfacesConfig = append(interfacesConfig, hypervisorcfg.VirtualMachineInterface{
				InterfaceName:    iface.Name,
				InterfaceLink:    iface.Link,
				AttachmentConfig: attachment,
			})
		}

		vm := hypervisorcfg.NewVirtualMachineConfigV1Alpha1()
		vm.MetaName = strings.ReplaceAll(ctx.KrumkakeMachine.Name, ".", "-")
		vm.PowerStateConfig = hypervisorhelpers.PowerStateRunning
		vm.CPUConfig.CPUCount = uint32(ctx.KrumkakeMachine.Spec.Talos.CPU)
		vm.MemoryConfig.MemorySize = meta.MustByteSize(strconv.Itoa(ctx.KrumkakeMachine.Spec.Talos.RAM) + "MiB")
		vm.FirmwareConfig.FirmwareType = firmwareType
		vm.DisksConfig = hypervisorcfg.VirtualMachineDiskList{
			{
				DiskName: "rootfs",
				DiskPool: ctx.KrumkakeMachine.Spec.Talos.StoragePool,
				DiskSize: meta.MustByteSize(strconv.Itoa(ctx.KrumkakeMachine.Spec.Talos.Storage) + "GiB"),
				ProvisionConfig: hypervisorcfg.VirtualMachineDiskProvision{
					FromImageConfig: &hypervisorcfg.VirtualMachineDiskFromImage{
						ImageLibrary: krumkakeImage.Status.Talos.Library,
						ImageFile:    krumkakeImage.Status.Talos.Name,
					},
				},
			},
		}
		vm.NetworkingConfig.InterfacesConfig = interfacesConfig
		vm.GuestConfig.CloudInitConfig = &hypervisorcfg.VirtualMachineCloudInit{
			PoolConfig:     ctx.KrumkakeMachine.Spec.Talos.StoragePool,
			MetaDataConfig: "local-hostname: " + ctx.KrumkakeMachine.Name + "\n" + "instance-id: " + vm.MetaName,
			UserDataConfig: string(dataSecretValue),
		}
		vm.GuestConfig.AgentConfig = &hypervisorcfg.VirtualMachineAgent{
			AgentEnabled: new(true),
		}

		if err := r.createTalosVirtualMachine(ctx, vm); err != nil {
			return ctrl.Result{}, err
		}

		virtualMachineName = vm.MetaName
	} else if name, ok := strings.CutPrefix(ctx.KrumkakeMachine.Spec.ProviderID, providerIDPrefixTalos); ok {
		virtualMachineName = name
	} else {
		return ctrl.Result{}, nil
	}

	virtualMachineStatus, err := safe.StateGetByID[*hypervisor.VirtualMachineStatus](ctx, r.TalosState, virtualMachineName)
	if err != nil {
		if state.IsNotFoundError(err) {
			ctx.KrumkakeMachine.Spec.ProviderID = ""
			ctx.KrumkakeMachine.Status.Talos = infrastructurev1beta1.KrumkakeMachineTalosStatus{}
			return ctrl.Result{}, nil
		}
		ctx.KrumkakeMachine.Status.Talos.ServerStatus = new(infrastructurev1beta1.ServerStatusError)
		return ctrl.Result{}, err
	}

	ctx.KrumkakeMachine.Spec.ProviderID = providerIDPrefixTalos + virtualMachineStatus.Metadata().ID()

	var internalIP string
	var externalIPs []string
	for _, addr := range virtualMachineStatus.TypedSpec().Addresses {
		prefix, err := netip.ParsePrefix(addr)
		if err != nil {
			continue
		}
		ipAddr := prefix.Addr()
		switch {
		case ipAddr.Is4() && ipAddr.IsPrivate():
			internalIP = ipAddr.String()
		case ipAddr.Is4() && !ipAddr.IsPrivate() || ipAddr.Is6() && ipAddr.IsGlobalUnicast():
			externalIPs = append(externalIPs, ipAddr.String())
		}
	}

	ctx.KrumkakeMachine.Status.Addresses = make([]clusterv1beta2.MachineAddress, 0, 3)
	for _, externalIP := range externalIPs {
		ctx.KrumkakeMachine.Status.Addresses = append(ctx.KrumkakeMachine.Status.Addresses, clusterv1beta2.MachineAddress{
			Type:    clusterv1beta2.MachineExternalIP,
			Address: externalIP,
		})
	}
	if internalIP != "" {
		ctx.KrumkakeMachine.Status.Addresses = append(ctx.KrumkakeMachine.Status.Addresses, clusterv1beta2.MachineAddress{
			Type:    clusterv1beta2.MachineInternalIP,
			Address: internalIP,
		})
	}
	ctx.KrumkakeMachine.Status.Addresses = append(ctx.KrumkakeMachine.Status.Addresses, clusterv1beta2.MachineAddress{
		Type:    clusterv1beta2.MachineHostName,
		Address: ctx.KrumkakeMachine.Name,
	})

	switch virtualMachineStatus.TypedSpec().PowerState {
	case hypervisorhelpers.VirtualMachinePowerStateRunning:
		ctx.KrumkakeMachine.Status.Talos.PowerStatus = new(infrastructurev1beta1.PowerStatusRunning)
	case hypervisorhelpers.VirtualMachinePowerStateStopped:
		ctx.KrumkakeMachine.Status.Talos.PowerStatus = new(infrastructurev1beta1.PowerStatusStopped)
	default:
		ctx.KrumkakeMachine.Status.Talos.PowerStatus = nil
	}

	switch virtualMachineStatus.TypedSpec().Stage {
	case hypervisorhelpers.VirtualMachineStageError:
		ctx.KrumkakeMachine.Status.Talos.ServerStatus = new(infrastructurev1beta1.ServerStatusError)
	case hypervisorhelpers.VirtualMachineStagePending:
		ctx.KrumkakeMachine.Status.Talos.ServerStatus = new(infrastructurev1beta1.ServerStatusInstallingBooting)
	case hypervisorhelpers.VirtualMachineStageReady:
		ctx.KrumkakeMachine.Status.Talos.ServerStatus = new(infrastructurev1beta1.ServerStatusOK)
	default:
		ctx.KrumkakeMachine.Status.Talos.ServerStatus = nil
	}

	if len(virtualMachineStatus.TypedSpec().Addresses) > 0 {
		ctx.KrumkakeMachine.Status.Initialization.Provisioned = new(true)
		return r.reconcileNode(ctx)
	} else {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
}

func (r *KrumkakeMachineReconciler) reconcileTalosBGPInstanceConfig(ctx context.MachineContext) error {
	if ctx.KrumkakeCluster.Spec.Talos.BGP.Name == "" {
		return nil
	}

	machineConfig, err := safe.StateGetByID[*configres.MachineConfig](ctx, r.TalosState, configres.ActiveID)
	if err != nil {
		return err
	}

	machineLabels := map[string]string{clusterv1beta2.ClusterNameLabel: ctx.Cluster.Name}
	machineList := &clusterv1beta2.MachineList{}
	if err := r.List(ctx, machineList, client.InNamespace(ctx.Cluster.Namespace), client.MatchingLabels(machineLabels)); err != nil {
		return err
	}

	bgpNeighborConfigs := make([]networkcfg.BGPNeighborConfig, 0, len(machineList.Items)*2)
	for _, machine := range machineList.Items {
		if !strings.HasPrefix(machine.Spec.ProviderID, providerIDPrefixTalos) {
			continue
		}

		var ipv4, ipv6 bool
		for _, addr := range machine.Status.Addresses {
			if addr.Type != clusterv1beta2.MachineExternalIP && addr.Type != clusterv1beta2.MachineInternalIP {
				continue
			}
			ipAddr, err := netip.ParseAddr(addr.Address)
			if err != nil {
				continue
			}
			if ipAddr.Is4() && ipv4 || ipAddr.Is6() && ipv6 {
				continue
			}

			ipv4, ipv6 = ipv4 || ipAddr.Is4(), ipv6 || ipAddr.Is6()
			bgpNeighborConfigs = append(bgpNeighborConfigs, networkcfg.BGPNeighborConfig{
				NeighborAddressConfig: meta.Addr{Addr: ipAddr},
				NeighborPeerASN:       ctx.KrumkakeCluster.Spec.Talos.BGP.NeighborPeerASN,
				NeighborEBGPMultiHop:  ctx.KrumkakeCluster.Spec.Talos.BGP.NeighborEBGPMultiHop,
			})
		}
	}

	allDocs := machineConfig.Provider().Documents()
	docs := make([]configconfig.Document, 0, len(allDocs)-1)
	for _, doc := range allDocs {
		if bgpInstanceConfig, ok := doc.(*networkcfg.BGPInstanceConfigV1Alpha1); ok && bgpInstanceConfig.MetaName == ctx.KrumkakeCluster.Spec.Talos.BGP.Name {
			bgpInstanceConfig.BGPNeighborConfigs = bgpNeighborConfigs
		}
		docs = append(docs, doc)
	}

	cfg, err := container.New(docs...)
	if err != nil {
		return err
	}

	bytes, err := cfg.Bytes()
	if err != nil {
		return err
	}

	if _, err := r.TalosMachineService.ApplyConfiguration(ctx, &machineapi.ApplyConfigurationRequest{
		Data: bytes,
		Mode: machineapi.ApplyConfigurationRequest_AUTO,
	}); err != nil {
		return err
	}

	return nil
}

func (r *KrumkakeMachineReconciler) createTalosVirtualMachine(ctx context.MachineContext, vm *hypervisorcfg.VirtualMachineConfigV1Alpha1) error {
	doc, err := yaml.Marshal(vm)
	if err != nil {
		return err
	}

	patch, err := configpatcher.LoadPatch(doc)
	if err != nil {
		return err
	}

	machineConfig, err := safe.StateGetByID[*configres.MachineConfig](ctx, r.TalosState, configres.ActiveID)
	if err != nil {
		return err
	}

	out, err := configpatcher.Apply(configpatcher.WithConfig(machineConfig.Provider()), []configpatcher.Patch{patch})
	if err != nil {
		return err
	}

	bytes, err := out.Bytes()
	if err != nil {
		return err
	}

	if _, err := r.TalosMachineService.ApplyConfiguration(ctx, &machineapi.ApplyConfigurationRequest{
		Data: bytes,
		Mode: machineapi.ApplyConfigurationRequest_AUTO,
	}); err != nil {
		return err
	}

	return nil
}

func (r *KrumkakeMachineReconciler) reconcileDeleteTalos(ctx context.MachineContext) (ctrl.Result, error) {
	if name, ok := strings.CutPrefix(ctx.KrumkakeMachine.Spec.ProviderID, providerIDPrefixTalos); ok {
		if _, err := safe.StateGetByID[*hypervisor.VirtualMachineStatus](ctx, r.TalosState, name); err != nil {
			if state.IsNotFoundError(err) {
				ctx.KrumkakeMachine.Spec.ProviderID = ""
				ctx.KrumkakeMachine.Status.Talos = infrastructurev1beta1.KrumkakeMachineTalosStatus{}
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}

		if err := r.deleteTalosVirtualMachine(ctx, name); err != nil {
			return ctrl.Result{}, err
		}
	}

	controllerutil.RemoveFinalizer(ctx.KrumkakeMachine, infrastructurev1beta1.MachineFinalizer)
	return ctrl.Result{}, nil
}

func (r *KrumkakeMachineReconciler) deleteTalosVirtualMachine(ctx context.MachineContext, name string) error {
	machineConfig, err := safe.StateGetByID[*configres.MachineConfig](ctx, r.TalosState, configres.ActiveID)
	if err != nil {
		return err
	}

	allDocs := machineConfig.Provider().Documents()
	docs := make([]configconfig.Document, 0, len(allDocs)-1)
	for _, doc := range allDocs {
		if named, ok := doc.(configconfig.NamedDocument); ok && doc.Kind() == hypervisorcfg.VirtualMachineConfigKind && named.Name() == name {
			continue
		}
		docs = append(docs, doc)
	}

	cfg, err := container.New(docs...)
	if err != nil {
		return err
	}

	bytes, err := cfg.Bytes()
	if err != nil {
		return err
	}

	if _, err := r.TalosMachineService.ApplyConfiguration(ctx, &machineapi.ApplyConfigurationRequest{
		Data: bytes,
		Mode: machineapi.ApplyConfigurationRequest_AUTO,
	}); err != nil {
		return err
	}

	return nil
}
