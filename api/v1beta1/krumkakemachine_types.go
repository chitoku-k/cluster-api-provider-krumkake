package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

const (
	// MachineFinalizer allows KrumkakeMachineReconciler to clean up resources associated with KrumkakeMachine before removing it from the apiserver.
	MachineFinalizer = "krumkakemachine.infrastructure.cluster.x-k8s.io"
)

// KrumkakeMachineSpec defines the desired state of KrumkakeMachine.
// +kubebuilder:validation:AtLeastOneOf=imageSelector;imageName
type KrumkakeMachineSpec struct {
	// ProviderID is the unique identifier as specified by the cloud provider.
	// +optional
	ProviderID string `json:"providerID,omitempty"`

	// ImageSelector is a selector which must be true for the KrumkakeImage to be used.
	// +optional
	ImageSelector *metav1.LabelSelector `json:"imageSelector,omitempty"`

	// ImageName is the name of the KrumkakeImage.
	// +optional
	ImageName string `json:"imageName,omitempty"`

	// Talos is the spec of the Talos VM.
	// +optional
	Talos *KrumkakeMachineTalosSpec `json:"talos,omitempty,omitzero"`

	// Vultr is the spec of the Vultr machine.
	// +optional
	Vultr *KrumkakeMachineVultrSpec `json:"vultr,omitempty,omitzero"`
}

// KrumkakeMachineTalosSpec defines the desired Talos VM's state of KrumkakeMachineTalosSpec.
type KrumkakeMachineTalosSpec struct {
	// CPU is the number of virtual CPUs of the machine.
	// +required
	CPU int `json:"cpu"`

	// RAM is the amount of memory in MB of the machine.
	// +required
	RAM int `json:"ram"`

	// Storage is the disk size in GB of the machine.
	// +required
	Storage int `json:"storage"`

	// StoragePool is the name of the storage pool.
	// +required
	StoragePool string `json:"storagePool"`

	// Networking is the networking of the machine.
	// +required
	Networking KrumkakeMachineTalosNetworking `json:"networking"`
}

// KrumkakeMachineTalosNetworking defines the networking of a Talos machine.
type KrumkakeMachineTalosNetworking struct {
	// Interfaces are the network interfaces of a machine.
	// +required
	Interfaces []KrumkakeMachineTalosInterface `json:"interfaces"`
}

// KrumkakeMachineTalosInterface defines the network interface of a Talos machine.
type KrumkakeMachineTalosInterface struct {
	// Name is the name of the interface.
	// +required
	Name string `json:"name"`

	// Link is the kernel name of the host link the interface is attached to.
	// +required
	Link string `json:"link"`

	// Attachment defines how the interface is attached to the host link.
	// +optional
	Attachment KrumkakeMachineTalosInterfaceAttachment `json:"attachment,omitempty"`
}

// KrumkakeMachineTalosInterfaceAttachment represents how the interface is attached to the host link.
type KrumkakeMachineTalosInterfaceAttachment string

const (
	KrumkakeMachineTalosInterfaceAttachmentMacvtap = KrumkakeMachineTalosInterfaceAttachment("macvtap")
	KrumkakeMachineTalosInterfaceAttachmentBridge  = KrumkakeMachineTalosInterfaceAttachment("bridge")
)

// KrumkakeMachineVultrSpec defines the desired Vultr's state of KrumkakeMachineVultrSpec.
type KrumkakeMachineVultrSpec struct {
	// The Vultr Region (DCID) the machine lives on.
	// +required
	Region string `json:"region"`

	// PlanID is the ID of the Vultr VPS plan.
	PlanID string `json:"planID,omitempty"`

	// VPCID is the ID of the VPC to be attached.
	// +optional
	VPCID string `json:"vpcID,omitempty"`

	// VPCOnly indicates that the VPS will not receive a public IP or public NIC when true.
	VPCOnly bool `json:"vpcOnly,omitempty"`

	// The Vultr firewall group ID to attach to the instance.
	// +optional
	FirewallGroupID string `json:"firewallGroupID,omitempty"`

	// SSHKeys is the list of the SSH keys to attach to the instance.
	// +optional
	SSHKeys []string `json:"sshKeys,omitempty"`
}

// KrumkakeMachineStatus defines the observed state of KrumkakeMachine.
type KrumkakeMachineStatus struct {
	// Initialization represents the observations of the KrumkakeMachine initialization process.
	// +optional
	Initialization KrumkakeMachineInitializationStatus `json:"initialization,omitempty,omitzero"`

	// Addresses contains the associated addresses for the machine.
	// +optional
	Addresses []clusterv1beta2.MachineAddress `json:"addresses"`

	// CPU represents the number of virtual CPUs of the machine.
	// +optional
	CPU int `json:"cpu,omitempty"`

	// RAM represents the amount of memory in MB of the machine.
	// +optional
	RAM int `json:"ram,omitempty"`

	// Storage represents the disk size in GB of the machine.
	// +optional
	Storage int `json:"storage,omitempty"`

	// Talos represents the Talos machine's status.
	// +optional
	Talos KrumkakeMachineTalosStatus `json:"talos,omitempty,omitzero"`

	// Vultr represents the Vultr machine's status.
	// +optional
	Vultr KrumkakeMachineVultrStatus `json:"vultr,omitempty,omitzero"`

	// Conditions defines current service state of the KrumkakeMachine.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// KrumkakeMachineInitializationStatus defines the initialization status of KrumkakeMachine.
type KrumkakeMachineInitializationStatus struct {
	// Provisioned represents whether the infrastructure is fully provisioned.
	// +optional
	Provisioned *bool `json:"provisioned,omitempty"`
}

// KrumkakeMachineTalosStatus defines the observed Talos VM's state of KrumkakeMachine.
type KrumkakeMachineTalosStatus struct {
	// PowerStatus represents the power status of server.
	// +optional
	PowerStatus *PowerStatus `json:"powerStatus,omitempty"`

	// ServerStatus represents the state of server.
	// +optional
	ServerStatus *ServerStatus `json:"serverStatus,omitempty"`
}

// KrumkakeMachineVultrStatus defines the observed Vultr's state of KrumkakeMachine.
type KrumkakeMachineVultrStatus struct {
	// ServerStatus represents the status of subscription.
	// +optional
	SubscriptionStatus *SubscriptionStatus `json:"subscriptionStatus,omitempty"`

	// PowerStatus represents the power status of server.
	// +optional
	PowerStatus *PowerStatus `json:"powerStatus,omitempty"`

	// ServerStatus represents the state of server.
	// +optional
	ServerStatus *ServerStatus `json:"serverStatus,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:printcolumn:name="Cluster",type="string",JSONPath=".metadata.labels.cluster\\.x-k8s\\.io/cluster-name",description="Cluster to which this KrumkakeMachine belongs"
// +kubebuilder:printcolumn:name="Provider ID",type="string",JSONPath=".spec.providerID",description="Provider ID"
// +kubebuilder:printcolumn:name="Machine",type="string",JSONPath=".metadata.ownerReferences[?(@.kind==\"Machine\")].name",description="Machine object which owns this KrumkakeMachine"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:resource:path=krumkakemachines,scope=Namespaced,categories=cluster-api
// +kubebuilder:subresource:status

// KrumkakeMachine is the Schema for the krumkakemachines API.
type KrumkakeMachine struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   KrumkakeMachineSpec   `json:"spec"`
	Status KrumkakeMachineStatus `json:"status,omitempty"`
}

func (k *KrumkakeMachine) GetConditions() []metav1.Condition {
	return k.Status.Conditions
}

func (k *KrumkakeMachine) SetConditions(conditions []metav1.Condition) {
	k.Status.Conditions = conditions
}

// +kubebuilder:object:root=true

// KrumkakeMachineList contains a list of KrumkakeMachine.
type KrumkakeMachineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []KrumkakeMachine `json:"items"`
}
