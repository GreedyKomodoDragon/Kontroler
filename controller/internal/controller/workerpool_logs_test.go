package controller

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kontrolerv1alpha1 "kontroler-controller/api/v1alpha1"
	"kontroler-controller/internal/config"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestWorkerPoolLogStorage(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "operator-system")
	t.Setenv("POD_NAME", "manager-pod")
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, storeType, mountPath string
		persistent, wantError      bool
		parentMount, readOnly      bool
		existing                   string
	}{
		{name: "shared filesystem", storeType: "filesystem", mountPath: "/logs", persistent: true},
		{name: "nested log directory", storeType: "filesystem", mountPath: "/", persistent: true},
		{name: "sibling directory", storeType: "filesystem", mountPath: "/logs-other", persistent: true, wantError: true},
		{name: "ephemeral logs", storeType: "filesystem", mountPath: "/logs", wantError: true},
		{name: "s3 secret references", storeType: "s3"},
		{name: "most specific PVC", storeType: "filesystem", mountPath: "/logs", persistent: true, parentMount: true},
		{name: "ephemeral mount shadows PVC", storeType: "filesystem", mountPath: "/logs", parentMount: true, wantError: true},
		{name: "read-only mount shadows PVC", storeType: "filesystem", mountPath: "/logs", persistent: true,
			parentMount: true, readOnly: true, wantError: true},
		{name: "reuse template entries", storeType: "filesystem", mountPath: "/logs", persistent: true, existing: "matching"},
		{name: "reuse template volume", storeType: "filesystem", mountPath: "/logs", persistent: true, existing: "volume-only"},
		{name: "conflicting template volume", storeType: "filesystem", mountPath: "/logs", persistent: true,
			existing: "conflicting-volume", wantError: true},
		{name: "conflicting template mount", storeType: "filesystem", mountPath: "/logs", persistent: true,
			existing: "conflicting-mount", wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			credential := corev1.EnvVar{Name: "AWS_SECRET_ACCESS_KEY", ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "s3-creds"}, Key: "secret-key",
				},
			}}
			mount := corev1.VolumeMount{Name: "logs", MountPath: tt.mountPath, SubPath: "kontroler", ReadOnly: tt.readOnly}
			volume := corev1.Volume{Name: "logs"}
			if tt.persistent {
				volume.PersistentVolumeClaim = &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "shared-logs"}
			} else {
				volume.EmptyDir = &corev1.EmptyDirVolumeSource{}
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "manager-pod", Namespace: "operator-system"},
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{volume},
					Containers: []corev1.Container{{Name: "manager", VolumeMounts: []corev1.VolumeMount{mount},
						Env: []corev1.EnvVar{credential, {Name: "S3_BUCKETNAME", Value: "logs-bucket"},
							{Name: "DB_PASSWORD", Value: "unrelated"}},
					}},
				},
			}
			nonRoot := true
			pod.Spec.SecurityContext = &corev1.PodSecurityContext{RunAsNonRoot: &nonRoot}
			if tt.parentMount {
				pod.Spec.Containers[0].VolumeMounts = append([]corev1.VolumeMount{{Name: "parent", MountPath: "/"}}, mount)
				pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
					Name: "parent", VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "parent-logs"},
					},
				})
			}
			r := &WorkerPoolReconciler{
				Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build(),
				LogStore: config.LogStore{StoreType: tt.storeType,
					FileSystem: config.FileSystemLogStoreConfig{BaseDir: "/logs"}},
			}
			spec := corev1.PodSpec{Containers: []corev1.Container{{Name: "worker"}}}
			if tt.existing != "" {
				spec.Volumes = []corev1.Volume{*volume.DeepCopy()}
				if tt.existing != "volume-only" {
					spec.Containers[0].VolumeMounts = []corev1.VolumeMount{mount}
				}
				switch tt.existing {
				case "conflicting-volume":
					spec.Volumes[0].PersistentVolumeClaim.ClaimName = "different-logs"
				case "conflicting-mount":
					spec.Containers[0].VolumeMounts[0].ReadOnly = true
				}
			}
			err := r.configureWorkerLogStore(context.Background(), &spec)
			if (err != nil) != tt.wantError {
				t.Fatalf("unexpected log configuration result: %v", err)
			}
			if tt.wantError {
				return
			}
			env := map[string]corev1.EnvVar{}
			for _, value := range spec.Containers[0].Env {
				env[value.Name] = value
			}
			if env["LOG_STORE_TYPE"].Value != tt.storeType {
				t.Fatalf("wrong log backend: %v", env)
			}
			if tt.storeType == "filesystem" {
				if !reflect.DeepEqual(spec.SecurityContext, pod.Spec.SecurityContext) {
					t.Fatal("worker did not preserve the controller non-root policy")
				}
				if env["LOG_DIR"].Value != "/logs" || !reflect.DeepEqual(spec.Volumes, []corev1.Volume{volume}) ||
					!reflect.DeepEqual(spec.Containers[0].VolumeMounts, []corev1.VolumeMount{mount}) {
					t.Fatalf("worker does not share the controller log directory: %+v", spec)
				}
			} else if !reflect.DeepEqual(env[credential.Name], credential) || env["S3_BUCKETNAME"].Value != "logs-bucket" {
				t.Fatalf("S3 settings or Secret reference were not preserved: %v", env)
			}
			if _, leaked := env["DB_PASSWORD"]; leaked {
				t.Fatal("copied unrelated controller credentials")
			}
		})
	}
}

func TestWorkerPoolRBACAllowsPodLogs(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme, rbacv1.AddToScheme, kontrolerv1alpha1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	r := &WorkerPoolReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Scheme: scheme}
	wp := &kontrolerv1alpha1.WorkerPool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "operator-system", UID: "pool-uid"},
	}
	if _, err := r.ensureWorkerRBAC(context.Background(), wp); err != nil {
		t.Fatal(err)
	}
	var role rbacv1.Role
	name := types.NamespacedName{Name: "pool-pod-ops", Namespace: wp.Namespace}
	if err := r.Get(context.Background(), name, &role); err != nil {
		t.Fatal(err)
	}
	for _, rule := range role.Rules {
		if reflect.DeepEqual(rule.Resources, []string{"pods/log"}) && reflect.DeepEqual(rule.Verbs, []string{"get"}) {
			return
		}
	}
	t.Fatal("worker role cannot read pod logs")
}
