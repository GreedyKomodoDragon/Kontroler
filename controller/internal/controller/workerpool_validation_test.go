package controller

import (
	"strings"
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

func TestWorkerPoolRejectsSQLite(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "operator-system")
	wp := &kontrolerv1alpha1.WorkerPool{ObjectMeta: metav1.ObjectMeta{Namespace: "operator-system"}}
	for _, backend := range []string{"sqlite", ""} {
		t.Setenv("DB_TYPE", backend)
		if err := validateWorkerPoolSpec(wp); err == nil || !strings.Contains(err.Error(), "require PostgreSQL") {
			t.Fatalf("expected backend %q to be rejected, got %v", backend, err)
		}
	}
	t.Setenv("DB_TYPE", "postgresql")
	if err := validateWorkerPoolSpec(wp); err != nil {
		t.Fatal(err)
	}
}
