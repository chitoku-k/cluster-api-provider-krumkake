package controller

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"text/template"
	"time"

	infrastructurev1beta1 "github.com/chitoku-k/cluster-api-provider-krumkake/api/v1beta1"
	"github.com/chitoku-k/cluster-api-provider-krumkake/context"
	"github.com/cloudflare/cloudflare-go/v7"
	cloudflareaccounts "github.com/cloudflare/cloudflare-go/v7/accounts"
	cloudflareloadbalancers "github.com/cloudflare/cloudflare-go/v7/load_balancers"
	projectcalicov3 "github.com/projectcalico/api/pkg/apis/projectcalico/v3"
	clientsetprojectcalico "github.com/projectcalico/api/pkg/client/clientset_generated/clientset"
	calicomodel "github.com/projectcalico/calico/libcalico-go/lib/backend/model"
	"github.com/vultr/govultr/v3"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	cloudproviderapi "k8s.io/cloud-provider/api"
	nodeutil "k8s.io/component-helpers/node/util"
	"k8s.io/utils/ptr"
	clusterv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	clusterutil "sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/predicates"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
)

type KrumkakeMachineReconciler struct {
	client.Client
	Scheme                        *runtime.Scheme
	InstanceService               govultr.InstanceService
	FQDNTemplate                  *template.Template
	CloudflareAccountID           string
	CloudflarePoolID              string
	CloudflareSubscriptionService *cloudflareaccounts.SubscriptionService
	CloudflarePoolService         *cloudflareloadbalancers.PoolService
}

// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=krumkakemachines,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=krumkakemachines/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters;machines,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete

func (r *KrumkakeMachineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	log.Info("Reconciling KrumkakeMachine")

	krumkakeMachine := &infrastructurev1beta1.KrumkakeMachine{}
	if err := r.Get(ctx, req.NamespacedName, krumkakeMachine); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	machine, err := clusterutil.GetOwnerMachine(ctx, r.Client, krumkakeMachine.ObjectMeta)
	if err != nil {
		return ctrl.Result{}, err
	}
	if machine == nil {
		log.Info("Waiting for Machine Controller to set OwnerRef on KrumkakeMachine")
		return ctrl.Result{}, nil
	}

	cluster, err := clusterutil.GetClusterFromMetadata(ctx, r.Client, machine.ObjectMeta)
	if err != nil {
		log.Info("KrumkakeMachine owner Machine is missing cluster label or cluster does not exist")
		return ctrl.Result{}, err
	}

	krumkakeCluster := &infrastructurev1beta1.KrumkakeCluster{}
	krumkakeClusterName := client.ObjectKey{
		Namespace: krumkakeMachine.Namespace,
		Name:      cluster.Spec.InfrastructureRef.Name,
	}
	if err := r.Get(ctx, krumkakeClusterName, krumkakeCluster); err != nil {
		log.Info("KrumkakeCluster is not available yet.")
		return ctrl.Result{}, nil
	}
	if annotations.IsPaused(cluster, krumkakeCluster) {
		return ctrl.Result{}, nil
	}

	machineCtx := context.MachineContext{
		Context:         ctx,
		Cluster:         cluster,
		KrumkakeCluster: krumkakeCluster,
		Machine:         machine,
		KrumkakeMachine: krumkakeMachine,
		Logger:          ctrl.LoggerFrom(ctx).WithName(req.String()),
	}

	patchHelper, err := patch.NewHelper(krumkakeMachine, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	defer func() {
		if err := machineCtx.Patch(patchHelper); err != nil {
			machineCtx.Logger.Error(err, "failed to patch KrumkakeMachine")
		}
	}()

	if !controllerutil.ContainsFinalizer(krumkakeMachine, infrastructurev1beta1.MachineFinalizer) {
		controllerutil.AddFinalizer(krumkakeMachine, infrastructurev1beta1.MachineFinalizer)
		return ctrl.Result{}, nil
	}

	if !krumkakeMachine.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(machineCtx)
	} else {
		return r.reconcileNormal(machineCtx)
	}
}

func (r *KrumkakeMachineReconciler) reconcileNormal(ctx context.MachineContext) (ctrl.Result, error) {
	if !ptr.Deref(ctx.Cluster.Status.Initialization.InfrastructureProvisioned, false) {
		return ctrl.Result{}, nil
	}
	if ctx.Machine.Spec.Bootstrap.DataSecretName == nil {
		return ctrl.Result{}, nil
	}

	if ctx.KrumkakeMachine.Spec.Vultr.Region != "" {
		return r.reconcileNormalVultr(ctx)
	}

	ctx.KrumkakeMachine.Status.Initialization.Provisioned = new(true)
	return ctrl.Result{}, nil
}

func (r *KrumkakeMachineReconciler) reconcileNormalVultr(ctx context.MachineContext) (ctrl.Result, error) {
	var instance *govultr.Instance
	var res *http.Response
	var err error
	if ctx.KrumkakeMachine.Spec.ProviderID == "" {
		dataSecretName := types.NamespacedName{Namespace: ctx.KrumkakeMachine.Namespace, Name: *ctx.Machine.Spec.Bootstrap.DataSecretName}
		dataSecret := &corev1.Secret{}
		if err := r.Get(ctx, dataSecretName, dataSecret); err != nil {
			return ctrl.Result{}, err
		}

		dataSecretValue, ok := dataSecret.Data["value"]
		if !ok {
			return ctrl.Result{}, fmt.Errorf("no value found in the secret")
		}

		var krumkakeImage *infrastructurev1beta1.KrumkakeImage
		krumkakeImage, err = r.getKrumkakeImage(ctx)
		if err != nil {
			return ctrl.Result{}, err
		}
		ctx.KrumkakeMachine.Spec.ImageName = krumkakeImage.Name

		if ptr.Deref(krumkakeImage.Status.Vultr.SnapshotStatus, infrastructurev1beta1.SnapshotStatusNone) != infrastructurev1beta1.SnapshotStatusComplete {
			return ctrl.Result{}, nil
		}

		var attachVPC []string
		if vpcID := ctx.KrumkakeMachine.Spec.Vultr.VPCID; vpcID != "" {
			attachVPC = append(attachVPC, vpcID)
		}

		instance, res, err = r.InstanceService.Create(ctx, &govultr.InstanceCreateReq{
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
	} else if instanceID, ok := strings.CutPrefix(ctx.KrumkakeMachine.Spec.ProviderID, "vultr://"); ok {
		instance, res, err = r.InstanceService.Get(ctx, instanceID)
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

	ctx.KrumkakeMachine.Spec.ProviderID = fmt.Sprintf("vultr://%s", instance.ID)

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

func (r *KrumkakeMachineReconciler) reconcileNode(ctx context.MachineContext) (ctrl.Result, error) {
	if ctx.Machine.Status.NodeRef.Name == "" {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	kubeconfigSecretName := types.NamespacedName{Namespace: ctx.Cluster.Namespace, Name: ctx.Cluster.Name + "-kubeconfig"}
	kubeconfigSecret := &corev1.Secret{}
	if err := r.Get(ctx, kubeconfigSecretName, kubeconfigSecret); err != nil {
		return ctrl.Result{}, err
	}

	kubeconfigSecretValue, ok := kubeconfigSecret.Data["value"]
	if !ok {
		return ctrl.Result{}, fmt.Errorf("no value found in the kubeconfig secret")
	}

	restConfig, err := clientcmd.RESTConfigFromKubeConfig(kubeconfigSecretValue)
	if err != nil {
		return ctrl.Result{}, err
	}

	ctx.WorkloadClusterClient.Interface, err = kubernetes.NewForConfig(restConfig)
	if err != nil {
		return ctrl.Result{}, err
	}

	ctx.WorkloadClusterClient.ProjectcalicoInterface, err = clientsetprojectcalico.NewForConfig(restConfig)
	if err != nil {
		return ctrl.Result{}, err
	}

	node, err := ctx.WorkloadClusterClient.CoreV1().Nodes().Get(ctx, ctx.Machine.Status.NodeRef.Name, metav1.GetOptions{})
	if err != nil {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	ctx.Node = node.DeepCopy()
	ctx.Node.Status.Addresses = make([]corev1.NodeAddress, 0, len(ctx.KrumkakeMachine.Status.Addresses))
	for _, address := range ctx.KrumkakeMachine.Status.Addresses {
		ctx.Node.Status.Addresses = append(ctx.Node.Status.Addresses, corev1.NodeAddress{
			Type:    corev1.NodeAddressType(address.Type),
			Address: address.Address,
		})
	}
	if !slices.Equal(node.Status.Addresses, ctx.Node.Status.Addresses) {
		ctx.Node, _, err = nodeutil.PatchNodeStatus(ctx.WorkloadClusterClient.CoreV1(), types.NodeName(node.Name), node, ctx.Node)
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	ctx.Node.Spec.Taints = slices.DeleteFunc(node.Spec.Taints, func(taint corev1.Taint) bool {
		return taint.MatchTaint(&corev1.Taint{Key: cloudproviderapi.TaintExternalCloudProvider, Effect: corev1.TaintEffectNoSchedule})
	})
	if !slices.Equal(node.Spec.Taints, ctx.Node.Spec.Taints) {
		nodePatch := client.MergeFrom(node)
		nodePatchData, err := nodePatch.Data(ctx.Node)
		if err != nil {
			return ctrl.Result{}, err
		}
		ctx.Node, err = ctx.WorkloadClusterClient.CoreV1().Nodes().Patch(ctx, node.Name, nodePatch.Type(), nodePatchData, metav1.PatchOptions{})
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	if err := errors.Join(
		r.reconcileCertificateSigningRequest(ctx),
		r.reconcileIPPool(ctx),
		r.reconcileFelixConfiguration(ctx),
	); err != nil {
		return ctrl.Result{}, err
	}

	blockAffinityList, err := ctx.WorkloadClusterClient.ProjectcalicoV3().BlockAffinities().List(ctx, metav1.ListOptions{
		LabelSelector: calicomodel.CalculateBlockAffinityLabelSelector(calicomodel.BlockAffinityListOptions{
			Host:         node.Name,
			AffinityType: calicomodel.IPAMAffinityTypeHost,
		}).String(),
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(blockAffinityList.Items) == 0 {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	ctx.Node.Spec.PodCIDRs = make([]string, 0, len(blockAffinityList.Items))
	for _, blockAffinity := range blockAffinityList.Items {
		if blockAffinity.Spec.State != projectcalicov3.StateConfirmed {
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		ctx.Node.Spec.PodCIDRs = append(ctx.Node.Spec.PodCIDRs, blockAffinity.Spec.CIDR)
	}
	slices.SortFunc(ctx.Node.Spec.PodCIDRs, func(a, b string) int {
		prefixA, _ := netip.ParsePrefix(a)
		prefixB, _ := netip.ParsePrefix(b)
		return prefixA.Compare(prefixB)
	})
	if !slices.Equal(node.Spec.PodCIDRs, ctx.Node.Spec.PodCIDRs) {
		nodePatch := client.MergeFrom(node)
		nodePatchData, err := nodePatch.Data(ctx.Node)
		if err != nil {
			return ctrl.Result{}, err
		}
		ctx.Node, err = ctx.WorkloadClusterClient.CoreV1().Nodes().Patch(ctx, node.Name, nodePatch.Type(), nodePatchData, metav1.PatchOptions{})
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *KrumkakeMachineReconciler) reconcileCertificateSigningRequest(ctx context.MachineContext) error {
	certificateSigningRequestListOptions := metav1.ListOptions{FieldSelector: fields.OneTermEqualSelector("spec.signerName", certificatesv1.KubeletServingSignerName).String()}
	certificateSigningRequestList, err := ctx.WorkloadClusterClient.CertificatesV1().CertificateSigningRequests().List(ctx, certificateSigningRequestListOptions)
	if err != nil {
		return err
	}

	for _, certificateSigningRequest := range certificateSigningRequestList.Items {
		if nodeName, ok := strings.CutPrefix(certificateSigningRequest.Spec.Username, "system:node:"); !ok || nodeName != ctx.Node.Name {
			continue
		}

		if slices.ContainsFunc(certificateSigningRequest.Status.Conditions, func(condition certificatesv1.CertificateSigningRequestCondition) bool {
			return condition.Type == certificatesv1.CertificateApproved
		}) {
			continue
		}

		usages := sets.New(certificateSigningRequest.Spec.Usages...)
		if !sets.New(certificatesv1.UsageDigitalSignature, certificatesv1.UsageKeyEncipherment, certificatesv1.UsageServerAuth).IsSuperset(usages) {
			continue
		}

		block, _ := pem.Decode(certificateSigningRequest.Spec.Request)
		if block == nil || block.Type != "CERTIFICATE REQUEST" {
			continue
		}

		csr, err := x509.ParseCertificateRequest(block.Bytes)
		if err != nil {
			ctx.Logger.Error(err, "failed to parse request", "CertificateSigningRequest", certificateSigningRequest.Name)
			continue
		}

		if !slices.Equal(csr.Subject.Organization, []string{"system:nodes"}) {
			continue
		}
		if csr.Subject.CommonName != certificateSigningRequest.Spec.Username {
			continue
		}
		if len(csr.EmailAddresses) != 0 {
			continue
		}
		if len(csr.URIs) != 0 {
			continue
		}
		if len(csr.DNSNames) == 0 && len(csr.IPAddresses) == 0 {
			continue
		}

		dnsNames := sets.New(csr.DNSNames...)
		ipAddresses := sets.New[netip.Addr]()
		for _, ipAddress := range csr.IPAddresses {
			ipAddr, ok := netip.AddrFromSlice(ipAddress)
			if !ok {
				continue
			}
			ipAddresses.Insert(ipAddr)
		}

		nodeDNSNames := sets.New(ctx.Node.Name)
		nodeIPAddresses := sets.New[netip.Addr]()
		for _, address := range ctx.Node.Status.Addresses {
			switch address.Type {
			case corev1.NodeInternalDNS, corev1.NodeExternalDNS:
				nodeDNSNames.Insert(address.Address)
			case corev1.NodeInternalIP, corev1.NodeExternalIP:
				ipAddr, err := netip.ParseAddr(address.Address)
				if err != nil {
					continue
				}
				nodeIPAddresses.Insert(ipAddr)
			}
		}

		if !nodeDNSNames.IsSuperset(dnsNames) || !nodeIPAddresses.IsSuperset(ipAddresses) {
			continue
		}

		certificateSigningRequest.Status.Conditions = append(certificateSigningRequest.Status.Conditions, certificatesv1.CertificateSigningRequestCondition{
			Type:           certificatesv1.CertificateApproved,
			Status:         corev1.ConditionTrue,
			Reason:         "KrumkakeMachineApprove",
			Message:        "This CSR was approved by cluster-api-provider-krumkake.",
			LastUpdateTime: metav1.Now(),
		})

		if _, err := ctx.WorkloadClusterClient.CertificatesV1().CertificateSigningRequests().UpdateApproval(ctx, certificateSigningRequest.Name, &certificateSigningRequest, metav1.UpdateOptions{}); err != nil {
			return err
		}
	}

	return nil
}

func (r *KrumkakeMachineReconciler) reconcileIPPool(ctx context.MachineContext) error {
	var cidr netip.Prefix
	for _, address := range ctx.Node.Status.Addresses {
		if address.Type != corev1.NodeExternalIP {
			continue
		}
		addr, _ := netip.ParseAddr(address.Address)
		if !addr.Is6() {
			continue
		}
		cidr, _ = addr.Prefix(80)
	}
	if !cidr.IsValid() {
		return nil
	}

	if _, err := ctx.WorkloadClusterClient.ProjectcalicoV3().IPPools().Get(ctx, ctx.Node.Name, metav1.GetOptions{}); apierrors.IsNotFound(err) {
		ipPool := &projectcalicov3.IPPool{
			Name: ctx.Node.Name,
			Spec: projectcalicov3.IPPoolSpec{
				CIDR:         cidr.String(),
				VXLANMode:    projectcalicov3.VXLANModeNever,
				IPIPMode:     projectcalicov3.IPIPModeNever,
				NATOutgoing:  false,
				NodeSelector: fmt.Sprintf("%s == %q", corev1.LabelHostname, ctx.Node.Labels[corev1.LabelHostname]),
			},
		}
		if err := controllerutil.SetOwnerReference(ctx.Node, ipPool, r.Scheme); err != nil {
			return err
		}
		if _, err := ctx.WorkloadClusterClient.ProjectcalicoV3().IPPools().Create(ctx, ipPool, metav1.CreateOptions{}); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	return nil
}

func (r *KrumkakeMachineReconciler) reconcileFelixConfiguration(ctx context.MachineContext) error {
	var routeSourceAddress string
	for _, address := range ctx.Node.Status.Addresses {
		if address.Type != corev1.NodeInternalIP {
			continue
		}
		addr, _ := netip.ParseAddr(address.Address)
		if !addr.Is4() {
			continue
		}
		routeSourceAddress = addr.String()
	}
	if routeSourceAddress == "" {
		return nil
	}

	if _, err := ctx.WorkloadClusterClient.ProjectcalicoV3().FelixConfigurations().Get(ctx, "node."+ctx.Node.Name, metav1.GetOptions{}); apierrors.IsNotFound(err) {
		felixConfiguration := &projectcalicov3.FelixConfiguration{
			Name: "node." + ctx.Node.Name,
			Spec: projectcalicov3.FelixConfigurationSpec{
				DeviceRouteSourceAddress: routeSourceAddress,
			},
		}
		if err := controllerutil.SetOwnerReference(ctx.Node, felixConfiguration, r.Scheme); err != nil {
			return err
		}
		if _, err := ctx.WorkloadClusterClient.ProjectcalicoV3().FelixConfigurations().Create(ctx, felixConfiguration, metav1.CreateOptions{}); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	return nil
}

func (r *KrumkakeMachineReconciler) reconcileLoadBalancer(ctx context.MachineContext) error {
	if r.CloudflareAccountID == "" || r.CloudflarePoolID == "" {
		return nil
	}

	if !clusterutil.IsControlPlaneMachine(ctx.Machine) {
		return nil
	}

	primaryAddress, addresses := r.extractMachineAddress(ctx, ctx.Machine)
	if len(addresses) == 0 {
		return nil
	}

	pool, err := r.CloudflarePoolService.Get(ctx, r.CloudflarePoolID, cloudflareloadbalancers.PoolGetParams{AccountID: cloudflare.F(r.CloudflareAccountID)})
	if err != nil {
		return err
	}

	var origins []cloudflareloadbalancers.OriginParam
	for _, origin := range pool.Origins {
		param := cloudflareloadbalancers.OriginParam{
			Address:      cloudflare.F(origin.Address),
			Enabled:      cloudflare.F(origin.Enabled),
			FlattenCNAME: cloudflare.F(origin.FlattenCNAME),
			Name:         cloudflare.F(origin.Name),
			Port:         cloudflare.F(origin.Port),
			Weight:       cloudflare.F(origin.Weight),
		}
		if len(origin.Header.Host) > 0 {
			param.Header = cloudflare.F(cloudflareloadbalancers.HeaderParam{Host: cloudflare.F(origin.Header.Host)})
		}
		if len(origin.VirtualNetworkID) > 0 {
			param.VirtualNetworkID = cloudflare.F(origin.VirtualNetworkID)
		}
		origins = append(origins, param)
	}

	var matchesOrigins bool
	for _, origin := range pool.Origins {
		if slices.Contains(addresses, origin.Address) {
			matchesOrigins = true
			break
		}
	}

	if ctx.KrumkakeMachine.DeletionTimestamp.IsZero() {
		if matchesOrigins || primaryAddress == "" {
			return nil
		}

		if ok, err := r.hasLoadBalancerEndpointCapacity(ctx); err != nil || !ok {
			return err
		}

		origins = append(origins, cloudflareloadbalancers.OriginParam{
			Address: cloudflare.F(primaryAddress),
			Name:    cloudflare.F(ctx.Machine.Name),
		})
	} else {
		if !matchesOrigins {
			return nil
		}

		origins = slices.DeleteFunc(origins, func(origin cloudflareloadbalancers.OriginParam) bool {
			return slices.Contains(addresses, origin.Address.Value)
		})

		machineLabels := map[string]string{clusterv1beta2.ClusterNameLabel: ctx.Cluster.Name, clusterv1beta2.MachineControlPlaneLabel: ""}
		machineList := &clusterv1beta2.MachineList{}
		if err := r.List(ctx, machineList, client.InNamespace(ctx.Cluster.Namespace), client.MatchingLabels(machineLabels)); err != nil {
			ctx.Logger.Error(err, "failed to list machines")
		}
		for _, machine := range machineList.Items {
			if machine.Name == ctx.Machine.Name {
				continue
			}
			if !machine.DeletionTimestamp.IsZero() {
				continue
			}

			primaryAddress, addresses := r.extractMachineAddress(ctx, &machine)
			if slices.ContainsFunc(origins, func(origin cloudflareloadbalancers.OriginParam) bool {
				return slices.Contains(addresses, origin.Address.Value)
			}) {
				continue
			}

			origins = append(origins, cloudflareloadbalancers.OriginParam{
				Address: cloudflare.F(primaryAddress),
				Name:    cloudflare.F(ctx.Machine.Name),
			})
			break
		}
	}

	if _, err := r.CloudflarePoolService.Edit(ctx, r.CloudflarePoolID, cloudflareloadbalancers.PoolEditParams{AccountID: cloudflare.F(r.CloudflareAccountID), Origins: cloudflare.F(origins)}); err != nil {
		return err
	}

	return nil
}

func (r *KrumkakeMachineReconciler) reconcileDelete(ctx context.MachineContext) (ctrl.Result, error) {
	if err := r.reconcileLoadBalancer(ctx); err != nil {
		return ctrl.Result{}, err
	}

	if instanceID, ok := strings.CutPrefix(ctx.KrumkakeMachine.Spec.ProviderID, "vultr://"); ok {
		instance, res, err := r.InstanceService.Get(ctx, instanceID)
		if err != nil {
			if res != nil && res.StatusCode == http.StatusNotFound {
				ctx.KrumkakeMachine.Spec.ProviderID = ""
				ctx.KrumkakeMachine.Status.Vultr = infrastructurev1beta1.KrumkakeMachineVultrStatus{}
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}

		if err := r.InstanceService.Delete(ctx, instance.ID); err != nil {
			return ctrl.Result{}, err
		}
	}

	controllerutil.RemoveFinalizer(ctx.KrumkakeMachine, infrastructurev1beta1.MachineFinalizer)
	return ctrl.Result{}, nil
}

func (r *KrumkakeMachineReconciler) getKrumkakeImage(ctx context.MachineContext) (*infrastructurev1beta1.KrumkakeImage, error) {
	switch {
	case ctx.KrumkakeMachine.Spec.ImageName != "":
		krumkakeImage := &infrastructurev1beta1.KrumkakeImage{}
		krumkakeImageName := types.NamespacedName{Namespace: ctx.KrumkakeMachine.Namespace, Name: ctx.KrumkakeMachine.Spec.ImageName}
		if err := r.Get(ctx, krumkakeImageName, krumkakeImage); err != nil {
			return nil, err
		}
		return krumkakeImage, nil

	case ctx.KrumkakeMachine.Spec.ImageSelector != nil:
		krumkakeImageList := &infrastructurev1beta1.KrumkakeImageList{}

		labelSelector, err := metav1.LabelSelectorAsSelector(ctx.KrumkakeMachine.Spec.ImageSelector)
		if err != nil {
			return nil, err
		}
		if err := r.List(
			ctx,
			krumkakeImageList,
			client.InNamespace(ctx.KrumkakeMachine.Namespace),
			client.MatchingLabelsSelector{Selector: labelSelector},
			client.MatchingFields(map[string]string{"spec.version": ctx.Machine.Spec.Version}),
		); err != nil {
			return nil, err
		}

		if len(krumkakeImageList.Items) == 0 {
			return nil, fmt.Errorf("no matching image found")
		}
		return &krumkakeImageList.Items[0], nil

	default:
		return nil, fmt.Errorf("imageName or imageSelector must be specified")
	}
}

func (r *KrumkakeMachineReconciler) hasLoadBalancerEndpointCapacity(ctx context.Context) (bool, error) {
	var currentOrigins, maxOrigins int

	type componentValue struct {
		Name        string `json:"name"`
		DisplayName string `json:"display_name"`
		Value       int    `json:"value"`
		Kind        string `json:"kind"`
	}

	pools, err := r.CloudflarePoolService.List(ctx, cloudflareloadbalancers.PoolListParams{AccountID: cloudflare.F(r.CloudflareAccountID)})
	for pools != nil {
		for _, pool := range pools.Result {
			currentOrigins += len(pool.Origins)
		}
		pools, err = pools.GetNextPage()
	}
	if err != nil {
		return false, err
	}

	subscriptions, err := r.CloudflareSubscriptionService.Get(ctx, cloudflareaccounts.SubscriptionGetParams{AccountID: cloudflare.F(r.CloudflareAccountID)})
	for subscriptions != nil {
		for _, subscription := range subscriptions.Result {
			if !strings.HasPrefix(string(subscription.RatePlan.ID), "load_balancing_") {
				continue
			}

			var componentValues []componentValue
			if err := json.Unmarshal([]byte(subscription.JSON.ExtraFields["component_values"].Raw()), &componentValues); err != nil {
				continue
			}
			for _, component := range componentValues {
				if component.Name == "load_balancing_origins" {
					maxOrigins += component.Value
				}
			}
		}
		subscriptions, err = subscriptions.GetNextPage()
	}
	if err != nil {
		return false, err
	}

	return currentOrigins < maxOrigins, nil
}

func (r *KrumkakeMachineReconciler) extractMachineAddress(ctx context.MachineContext, machine *clusterv1beta2.Machine) (string, []string) {
	var primaryAddress string
	var allAddresses []string

	for _, address := range machine.Status.Addresses {
		if address.Type == clusterv1beta2.MachineExternalIP && primaryAddress == "" {
			primaryAddress = address.Address
		}
		switch address.Type {
		case clusterv1beta2.MachineExternalIP, clusterv1beta2.MachineExternalDNS, clusterv1beta2.MachineHostName:
			allAddresses = append(allAddresses, address.Address)
		}
	}

	if fqdn := r.executeFQDNTemplate(ctx, machine); fqdn != "" {
		primaryAddress = fqdn
		allAddresses = append(allAddresses, fqdn)
	}

	return primaryAddress, allAddresses
}

func (r *KrumkakeMachineReconciler) executeFQDNTemplate(ctx context.MachineContext, machine *clusterv1beta2.Machine) string {
	if r.FQDNTemplate == nil {
		return ""
	}

	var sb strings.Builder
	if err := r.FQDNTemplate.Execute(&sb, machine); err != nil {
		ctx.Logger.Error(err, "failed to execute FQDN template")
		return ""
	}

	return sb.String()
}

func (r *KrumkakeMachineReconciler) KrumkakeClusterToKrumkakeMachines(ctx context.Context, obj client.Object) []ctrl.Request {
	var result []ctrl.Request
	log := ctrl.LoggerFrom(ctx)

	krumkakeCluster := obj.(*infrastructurev1beta1.KrumkakeCluster)
	cluster, err := clusterutil.GetOwnerCluster(ctx, r.Client, krumkakeCluster.ObjectMeta)
	if err != nil || cluster == nil {
		return nil
	}

	machineLabels := map[string]string{clusterv1beta2.ClusterNameLabel: cluster.Name}
	machineList := &clusterv1beta2.MachineList{}
	if err := r.List(ctx, machineList, client.InNamespace(cluster.Namespace), client.MatchingLabels(machineLabels)); err != nil {
		log.Error(err, "failed to list machines")
		return nil
	}

	for _, machine := range machineList.Items {
		if machine.Spec.InfrastructureRef.Name == "" {
			continue
		}
		name := client.ObjectKey{Namespace: machine.Namespace, Name: machine.Spec.InfrastructureRef.Name}
		result = append(result, ctrl.Request{NamespacedName: name})
	}

	return result
}

func (r *KrumkakeMachineReconciler) KrumkakeImageToKrumkakeMachines(ctx context.Context, obj client.Object) []ctrl.Request {
	var result []ctrl.Request
	log := ctrl.LoggerFrom(ctx)

	krumkakeImage := obj.(*infrastructurev1beta1.KrumkakeImage)
	if ptr.Deref(krumkakeImage.Status.Vultr.SnapshotStatus, infrastructurev1beta1.SnapshotStatusNone) != infrastructurev1beta1.SnapshotStatusComplete {
		return nil
	}

	krumkakeMachineList := &infrastructurev1beta1.KrumkakeMachineList{}
	if err := r.List(ctx, krumkakeMachineList, client.InNamespace(krumkakeImage.Namespace)); err != nil {
		log.Error(err, "failed to list machines")
		return nil
	}

	for _, krumkakeMachine := range krumkakeMachineList.Items {
		machine, err := clusterutil.GetOwnerMachine(ctx, r.Client, krumkakeMachine.ObjectMeta)
		if err != nil {
			continue
		}
		if machine == nil || machine.Spec.Version != krumkakeImage.Spec.Version {
			continue
		}

		switch {
		case krumkakeMachine.Spec.ImageName != "":
			if krumkakeMachine.Spec.ImageName != krumkakeImage.Name {
				continue
			}

		case krumkakeMachine.Spec.ImageSelector != nil:
			labelSelector, err := metav1.LabelSelectorAsSelector(krumkakeMachine.Spec.ImageSelector)
			if err != nil {
				continue
			}
			if !labelSelector.Matches(labels.Set(krumkakeImage.Labels)) {
				continue
			}

		default:
			continue
		}

		name := client.ObjectKeyFromObject(&krumkakeMachine)
		result = append(result, ctrl.Request{NamespacedName: name})
	}

	return result
}

func (r *KrumkakeMachineReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	clusterToKrumkakeMachines, err := clusterutil.ClusterToTypedObjectsMapper(mgr.GetClient(), &infrastructurev1beta1.KrumkakeMachineList{}, mgr.GetScheme())
	if err != nil {
		return err
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&infrastructurev1beta1.KrumkakeMachine{}).
		WithEventFilter(predicates.ResourceNotPaused(mgr.GetScheme(), ctrl.LoggerFrom(ctx))).
		Watches(
			&clusterv1beta2.Machine{},
			handler.EnqueueRequestsFromMapFunc(clusterutil.MachineToInfrastructureMapFunc(infrastructurev1beta1.GroupVersion.WithKind("KrumkakeMachine"))),
		).
		Watches(
			&infrastructurev1beta1.KrumkakeCluster{},
			handler.EnqueueRequestsFromMapFunc(r.KrumkakeClusterToKrumkakeMachines),
		).
		Watches(
			&infrastructurev1beta1.KrumkakeImage{},
			handler.EnqueueRequestsFromMapFunc(r.KrumkakeImageToKrumkakeMachines),
		).
		Watches(
			&clusterv1beta2.Cluster{},
			handler.EnqueueRequestsFromMapFunc(clusterToKrumkakeMachines),
			builder.WithPredicates(predicates.ClusterPausedTransitionsOrInfrastructureProvisioned(mgr.GetScheme(), ctrl.LoggerFrom(ctx))),
		).
		Complete(r)
}
