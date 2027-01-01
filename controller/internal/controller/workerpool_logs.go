package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

func (r *WorkerPoolReconciler) configureWorkerLogStore(ctx context.Context, spec *corev1.PodSpec) error {
	if r.LogStore.StoreType == "" {
		return nil
	}
	var controllerPod corev1.Pod
	if err := r.Get(ctx, types.NamespacedName{
		Namespace: os.Getenv("POD_NAMESPACE"), Name: os.Getenv("POD_NAME"),
	}, &controllerPod); err != nil {
		return fmt.Errorf("get controller pod for worker log storage: %w", err)
	}
	worker := &spec.Containers[0]
	worker.Env = append(worker.Env, corev1.EnvVar{Name: "LOG_STORE_TYPE", Value: r.LogStore.StoreType})
	for _, container := range controllerPod.Spec.Containers {
		if container.Name != "manager" {
			continue
		}
		switch r.LogStore.StoreType {
		case "s3":
			// Preserve Secret references instead of putting resolved credentials in the Deployment.
			for _, env := range container.Env {
				switch env.Name {
				case "S3_BUCKETNAME", "S3_ENDPOINT", "AWS_REGION", "AWS_DEFAULT_REGION",
					"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN":
					worker.Env = append(worker.Env, env)
				}
			}
			return nil
		case "filesystem":
			baseDir := r.LogStore.FileSystem.BaseDir
			var logMount *corev1.VolumeMount
			for i := range container.VolumeMounts {
				mount := &container.VolumeMounts[i]
				rel, err := filepath.Rel(mount.MountPath, baseDir)
				outsideLogDir := rel == ".." || strings.HasPrefix(rel, "../")
				if err != nil || outsideLogDir {
					continue
				}
				if logMount == nil || len(filepath.Clean(mount.MountPath)) > len(filepath.Clean(logMount.MountPath)) {
					logMount = mount
				}
			}
			if logMount != nil && !logMount.ReadOnly && logMount.SubPathExpr == "" {
				mount := *logMount
				for _, volume := range controllerPod.Spec.Volumes {
					if volume.Name != mount.Name || volume.PersistentVolumeClaim == nil {
						continue
					}
					if volume.PersistentVolumeClaim.ReadOnly {
						continue
					}
					worker.Env = append(worker.Env, corev1.EnvVar{Name: "LOG_DIR", Value: baseDir})
					volumeExists := false
					for _, existing := range spec.Volumes {
						if existing.Name != volume.Name {
							continue
						}
						if !reflect.DeepEqual(existing, volume) {
							return fmt.Errorf("worker volume %q conflicts with the controller log volume", volume.Name)
						}
						volumeExists = true
					}
					mountExists := false
					for _, existing := range worker.VolumeMounts {
						if existing.MountPath != mount.MountPath {
							continue
						}
						if !reflect.DeepEqual(existing, mount) {
							return fmt.Errorf("worker mount at %q conflicts with the controller log mount", mount.MountPath)
						}
						mountExists = true
					}
					if !volumeExists {
						spec.Volumes = append(spec.Volumes, volume)
					}
					if !mountExists {
						worker.VolumeMounts = append(worker.VolumeMounts, mount)
					}
					if spec.SecurityContext == nil {
						spec.SecurityContext = controllerPod.Spec.SecurityContext.DeepCopy()
					}
					return nil
				}
			}
			return fmt.Errorf("filesystem worker logs require a writable PVC mounted at %q in the controller", baseDir)
		default:
			return fmt.Errorf("unsupported log store type: %s", r.LogStore.StoreType)
		}
	}
	return fmt.Errorf("controller pod has no manager container")
}
