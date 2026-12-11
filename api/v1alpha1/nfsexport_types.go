package v1alpha1

import (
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
type NFSExportSpec struct {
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
}
type Endpoint struct {
	Server       string   `json:"server"`
	Share        string   `json:"share"`
	MountOptions []string `json:"mountOptions"`
}
type NFSExportStatus struct {
	SourcePVCUID       string    `json:"sourcePVCUID,omitempty"`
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
