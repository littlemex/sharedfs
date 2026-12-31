package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// FilesystemShareAccessPointSpec asks for the access point of one path and access of a share. It
// carries only what says which one: the file system, the owner and the creation mode are read by
// the access-point controller from the share itself, so a request cannot widen what the share is.
type FilesystemShareAccessPointSpec struct {
	// +required
	ShareRef ShareReference `json:"shareRef"`

	// namespace the path was expanded for; empty for a fixed path.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace,omitempty"`

	// path is the share's path, expanded.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Path string `json:"path"`

	// +required
	Access Access `json:"access"`
}

// FilesystemShareAccessPointStatus is written by the access-point controller only.
type FilesystemShareAccessPointStatus struct {
	// accessPointId of a checked access point: its file system, root and user are as the share
	// says.
	// +optional
	AccessPointID string `json:"accessPointId,omitempty"`
	// +optional
	FileSystemID string `json:"fileSystemId,omitempty"`
	// rootDirectory is the access point's root, as AWS reports it.
	// +optional
	RootDirectory string `json:"rootDirectory,omitempty"`
	// created says the controller made the access point, so it may delete it.
	// +optional
	Created bool `json:"created,omitempty"`
	// conditions: Ready.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=fsap,categories=sharedfs
// +kubebuilder:validation:XValidation:rule="self.spec == oldSelf.spec",message="spec is immutable"
// +kubebuilder:printcolumn:name="Share",type=string,JSONPath=`.spec.shareRef.name`
// +kubebuilder:printcolumn:name="Path",type=string,JSONPath=`.spec.path`
// +kubebuilder:printcolumn:name="Access",type=string,JSONPath=`.spec.access`
// +kubebuilder:printcolumn:name="AccessPoint",type=string,JSONPath=`.status.accessPointId`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`

// FilesystemShareAccessPoint is one access point sharedfs needs. The core controller creates it;
// the optional access-point controller, the only component with AWS credentials, makes or checks
// the access point and reports it.
type FilesystemShareAccessPoint struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`
	// +required
	Spec FilesystemShareAccessPointSpec `json:"spec"`
	// +optional
	Status FilesystemShareAccessPointStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// FilesystemShareAccessPointList contains a list of FilesystemShareAccessPoint.
type FilesystemShareAccessPointList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []FilesystemShareAccessPoint `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &FilesystemShareAccessPoint{}, &FilesystemShareAccessPointList{})
		return nil
	})
}
