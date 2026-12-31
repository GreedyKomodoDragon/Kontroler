package controller

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kontrolerv1alpha1 "kontroler-controller/api/v1alpha1"
)

func TestWorkerPoolMustUseControllerNamespace(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "operator-system")
	wp := &kontrolerv1alpha1.WorkerPool{ObjectMeta: metav1.ObjectMeta{Namespace: "tasks"}}
	if err := validateWorkerPoolSpec(wp); err == nil {
		t.Fatal("expected WorkerPool in a different namespace to be rejected")
	}
}
