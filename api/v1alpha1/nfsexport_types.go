package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type PVCReference struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	ClaimName string `json:"claimName"`
}
type ExportSource struct {
	PersistentVolumeClaim PVCReference `json:"persistentVolumeClaim"`
}
type ExportService struct {
	// +kubebuilder:default=ClusterIP
	// +kubebuilder:validation:Enum=ClusterIP;LoadBalancer
	Type string `json:"type,omitempty"`
	// CIDRs allowed to reach a LoadBalancer (provider support required).
	LoadBalancerSourceRanges []string `json:"loadBalancerSourceRanges,omitempty"`
}

// LockState selects persistent storage for ArcticWolf's NLM recovery records.
// +kubebuilder:validation:XValidation:rule="!has(self.existingClaim) || (!has(self.storageClassName) && !has(self.size))",message="existingClaim cannot be combined with storageClassName or size"
type LockState struct {
	// ExistingClaim names a dedicated state PVC in the export namespace.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	ExistingClaim string `json:"existingClaim,omitempty"`
	// StorageClassName selects the class for a new state PVC. Omit it for the cluster default.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	StorageClassName string `json:"storageClassName,omitempty"`
	// Size requests storage for a new state PVC. Defaults to 64Mi for managed claims.
	// +kubebuilder:validation:XValidation:rule="quantity(string(self)).isGreaterThan(quantity('0'))",message="size must be a positive storage quantity"
	Size *resource.Quantity `json:"size,omitempty"`
}

// ManagedSize applies the default only when provisioning a claim. A schema
// default on size would also populate it alongside existingClaim.
func (s *LockState) ManagedSize() resource.Quantity {
	if s == nil || s.Size == nil {
		return resource.MustParse("64Mi")
	}
	return s.Size.DeepCopy()
}

// ExportLocking requests NFSv3 cross-client file locks.
type ExportLocking struct {
	// Enabled requests NLM locking. It defaults to false.
	// +kubebuilder:default=false
	Enabled bool `json:"enabled,omitempty"`
	// State configures the recovery PVC used when locking is enabled.
	State *LockState `json:"state,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.locking) || !has(self.locking.state) || !has(self.locking.state.existingClaim) || self.locking.state.existingClaim != self.source.persistentVolumeClaim.claimName",message="locking state must use a different PVC from the export source"
// +kubebuilder:validation:XValidation:rule="!has(self.locking) || !self.locking.enabled || !has(self.service) || self.service.type == 'ClusterIP'",message="locking requires a ClusterIP service"
// +kubebuilder:validation:XValidation:rule="!has(self.haMode) || self.haMode != 'Standard' || (has(self.locking) && self.locking.enabled)",message="Standard HA requires locking"
// +kubebuilder:validation:XValidation:rule="(has(self.haMode) && self.haMode == 'Standard') == (has(oldSelf.haMode) && oldSelf.haMode == 'Standard')",message="Standard HA must be selected at creation"
// +kubebuilder:validation:XValidation:rule="!has(self.fastFailureDetection) || !self.fastFailureDetection || (has(self.haMode) && self.haMode == 'Standard')",message="Fast failure detection requires Standard HA"
// +kubebuilder:validation:XValidation:rule="(has(self.fastFailureDetection) && self.fastFailureDetection) == (has(oldSelf.fastFailureDetection) && oldSelf.fastFailureDetection)",message="Fast failure detection must be selected at creation"
type NFSExportSpec struct {
	// FastFailureDetection requires a provider-renewed writer Lease for readiness.
	// Expiry signals suspicion only. The provider must still fence the writer.
	FastFailureDetection bool `json:"fastFailureDetection,omitempty"`
	// HAMode selects provider-controlled startup for a new locking export.
	// +kubebuilder:validation:Enum=Disabled;Standard
	// +kubebuilder:default=Disabled
	HAMode string `json:"haMode,omitempty"`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="source is immutable"
	Source ExportSource `json:"source"`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="exportPath is immutable"
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^/([A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*)?$`
	ExportPath string `json:"exportPath"`
	// +kubebuilder:default=true
	ReadOnly *bool `json:"readOnly,omitempty"`
	// +kubebuilder:default=root
	// +kubebuilder:validation:Enum=root;all
	Squash  string        `json:"squash,omitempty"`
	Service ExportService `json:"service,omitempty"`
	// Locking enables NFSv3 NLM for ClusterIP exports. It is disabled by default.
	// +kubebuilder:default={}
	Locking *ExportLocking `json:"locking,omitempty"`
}
type Endpoint struct {
	Server       string   `json:"server"`
	Share        string   `json:"share"`
	MountOptions []string `json:"mountOptions"`
}

// HAStatus summarizes the provider journal. It never grants access to storage.
type HAStatus struct {
	// LeaseUID pins the provider heartbeat across renewals and writer changes.
	LeaseUID      string `json:"leaseUID,omitempty"`
	ServiceUID    string `json:"serviceUID,omitempty"`
	JournalUID    string `json:"journalUID,omitempty"`
	OperationID   string `json:"operationID,omitempty"`
	BindingDigest string `json:"bindingDigest,omitempty"`
	Phase         string `json:"phase,omitempty"`
	// Term and revision are decimal strings to preserve uint64 values.
	Term     string `json:"term,omitempty"`
	Revision string `json:"revision,omitempty"`
}

type NFSExportStatus struct {
	HA           *HAStatus `json:"ha,omitempty"`
	SourcePVCUID string    `json:"sourcePVCUID,omitempty"`
	// StatePVCName and StatePVCUID pin the recovery claim across locking changes.
	StatePVCName string `json:"statePVCName,omitempty"`
	// StatePVCUID identifies the original claim even if its name is reused.
	StatePVCUID        string    `json:"statePVCUID,omitempty"`
	HandleKeyDigest    string    `json:"handleKeyDigest,omitempty"`
	ObservedGeneration int64     `json:"observedGeneration,omitempty"`
	Endpoint           *Endpoint `json:"endpoint,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Server",type=string,JSONPath=".status.endpoint.server"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// NFSExport is the Schema for the nfsexports API.
type NFSExport struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NFSExportSpec   `json:"spec"`
	Status NFSExportStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NFSExportList contains a list of NFSExport.
type NFSExportList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NFSExport `json:"items"`
}

func init() {
	SchemeBuilder.Register(&NFSExport{}, &NFSExportList{})
}
