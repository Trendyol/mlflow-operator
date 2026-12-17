// Package v1alpha1 contains API Schema definitions for the mlflow v1alpha1 API group.
// +kubebuilder:object:generate=true
// +groupName=mlflow.trendyol.com
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// GroupVersion is group version used to register these objects.
	GroupVersion = schema.GroupVersion{Group: "mlflow.trendyol.com", Version: "v1alpha1"}

	// SchemeBuilder registers the v1alpha1 API types on a Kubernetes runtime.Scheme.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme adds the types in this group-version to the given scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion,
		&MLflowServer{},
		&MLflowServerList{},
	)
	metav1.AddToGroupVersion(scheme, GroupVersion)
	return nil
}
