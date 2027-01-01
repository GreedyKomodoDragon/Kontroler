package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kontrolerv1alpha1 "kontroler-controller/api/v1alpha1"
	"kontroler-controller/internal/config"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	log "sigs.k8s.io/controller-runtime/pkg/log"
)

// WorkerPoolReconciler reconciles a WorkerPool object
type WorkerPoolReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	LogStore config.LogStore
}

const (
	workerPoolFinalizer = "workerpool.finalizers.kontroler.greedykomodo"
)

//+kubebuilder:rbac:groups=kontroler.greedykomodo,resources=workerpools,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=kontroler.greedykomodo,resources=workerpools/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=pods/log,verbs=get
//+kubebuilder:rbac:groups=core,resources=events,verbs=get;list;watch
//+kubebuilder:rbac:groups=core,resources=persistentvolumeclaims,verbs=get;update;delete
//+kubebuilder:rbac:groups=core,resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;create;update;patch;delete

func (r *WorkerPoolReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx).WithName("workerpool-reconciler").WithValues("workerpool", req.NamespacedName)

	var wp kontrolerv1alpha1.WorkerPool
	if err := r.Get(ctx, req.NamespacedName, &wp); err != nil {
		// resource not found or other error
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if wp.DeletionTimestamp.IsZero() {
		if err := validateWorkerPoolSpec(&wp); err != nil {
			return ctrl.Result{}, err
		}
	}

	// default replicas
	replicas := int32(1)
	if wp.Spec.Replicas != nil {
		replicas = *wp.Spec.Replicas
	}

	// ensure service account + role + rolebinding exist for worker pods
	defaultSA := ""
	if wp.Spec.PodTemplate == nil || wp.Spec.PodTemplate.ServiceAccountName == "" {
		saName, err := r.ensureWorkerRBAC(ctx, &wp)
		if err != nil {
			log.Error(err, "failed to ensure worker RBAC resources")
			return ctrl.Result{}, err
		}
		defaultSA = saName
	}

	// construct desired Deployment
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      wp.Name + "-workers",
			Namespace: wp.Namespace,
			Labels: map[string]string{
				"app":        "kontroler-worker",
				"workerpool": wp.Name,
			},
		},
	}

	// Ensure the selector is set to match the labels (required by k8s)
	dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: dep.Labels}

	// Ensure finalizer present on create/update
	if dep == nil {
		dep = &appsv1.Deployment{}
	}

	if dep.ObjectMeta.Annotations == nil {
		dep.ObjectMeta.Annotations = map[string]string{}
	}

	// Add finalizer to WorkerPool if not present
	if wp.ObjectMeta.DeletionTimestamp.IsZero() {
		if !containsString(wp.ObjectMeta.Finalizers, workerPoolFinalizer) {
			wp.ObjectMeta.Finalizers = append(wp.ObjectMeta.Finalizers, workerPoolFinalizer)
			if err := r.Update(ctx, &wp); err != nil {
				log.Error(err, "failed to add finalizer to WorkerPool")
				return ctrl.Result{}, err
			}
		}
	}

	// If deletion timestamp is set, handle graceful shutdown
	if !wp.ObjectMeta.DeletionTimestamp.IsZero() {
		// reconcile deletion: scale deployment to zero and wait for pods to terminate
		var existing appsv1.Deployment
		if err := r.Get(ctx, types.NamespacedName{Name: wp.Name + "-workers", Namespace: wp.Namespace}, &existing); err == nil {
			zero := int32(0)
			if existing.Spec.Replicas == nil || *existing.Spec.Replicas != 0 {
				existing.Spec.Replicas = &zero
				if err := r.Update(ctx, &existing); err != nil {
					log.Error(err, "failed to scale deployment to zero during WorkerPool deletion")
					return ctrl.Result{}, err
				}
			}

			// if readyReplicas still > 0, requeue and wait
			if existing.Status.ReadyReplicas > 0 {
				log.Info("waiting for deployment readyReplicas to become 0 before removing finalizer", "readyReplicas", existing.Status.ReadyReplicas)
				return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
			}

			// remove finalizer and allow deletion to continue
			wp.ObjectMeta.Finalizers = removeString(wp.ObjectMeta.Finalizers, workerPoolFinalizer)
			if err := r.Update(ctx, &wp); err != nil {
				log.Error(err, "failed to remove finalizer from WorkerPool")
				return ctrl.Result{}, err
			}

			return ctrl.Result{}, nil
		}
		// if deployment not found, simply remove finalizer
		if containsString(wp.ObjectMeta.Finalizers, workerPoolFinalizer) {
			wp.ObjectMeta.Finalizers = removeString(wp.ObjectMeta.Finalizers, workerPoolFinalizer)
			if err := r.Update(ctx, &wp); err != nil {
				log.Error(err, "failed to remove finalizer from WorkerPool (no deployment present)")
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	opResult, err := controllerutil.CreateOrUpdate(ctx, r.Client, dep, func() error {
		dep.Spec.Template.Spec = corev1.PodSpec{}
		// set owner
		if err := controllerutil.SetControllerReference(&wp, dep, r.Scheme); err != nil {
			return err
		}

		dep.Spec.Replicas = &replicas
		dep.Spec.Template.Spec.ServiceAccountName = defaultSA
		// Pod template
		var containerImage string
		if wp.Spec.Image != "" {
			containerImage = wp.Spec.Image
		} else {
			containerImage = "greedykomodo/kontroler-worker:latest"
		}

		// default envs and mapping
		var envs []corev1.EnvVar

		// propagate DB settings from controller environment into worker pods for distributed mode
		// If the controller is configured with DB envs (via Helm), copy them so workers can connect
		if dbType := os.Getenv("DB_TYPE"); dbType != "" {
			envs = append(envs, corev1.EnvVar{Name: "DB_TYPE", Value: dbType})
		}
		if dbEndpoint := os.Getenv("DB_ENDPOINT"); dbEndpoint != "" {
			envs = append(envs, corev1.EnvVar{Name: "DB_ENDPOINT", Value: dbEndpoint})
		}
		if dbName := os.Getenv("DB_NAME"); dbName != "" {
			envs = append(envs, corev1.EnvVar{Name: "DB_NAME", Value: dbName})
		}
		if dbUser := os.Getenv("DB_USER"); dbUser != "" {
			envs = append(envs, corev1.EnvVar{Name: "DB_USER", Value: dbUser})
		}
		for _, name := range []string{"DB_SSL_MODE", "DB_SSL_CA_CERT", "DB_SSL_CERT", "DB_SSL_KEY"} {
			if value := os.Getenv(name); value != "" {
				envs = append(envs, corev1.EnvVar{Name: name, Value: value})
			}
		}
		// Prefer the pool secret, then the controller's configured secret.
		secretName := wp.Spec.DBSecretRef
		if secretName == "" {
			secretName = os.Getenv("DB_PASSWORD_SECRET")
		}
		if secretName == "" {
			secretName = "postgres-postgresql"
		}
		secretKey := os.Getenv("DB_PASSWORD_KEY")
		if secretKey == "" {
			secretKey = "postgres-password"
		}
		// Add DB_PASSWORD env var from secret if secret exists in cluster
		envs = append(envs, corev1.EnvVar{
			Name: "DB_PASSWORD",
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
				Key:                  secretKey,
			}},
		})
		dep.Spec.Template.Spec.Containers = []corev1.Container{{
			Name:            "worker",
			Image:           containerImage,
			Env:             envs,
			Ports:           []corev1.ContainerPort{{ContainerPort: 9100, Name: "metrics"}},
			ImagePullPolicy: corev1.PullIfNotPresent,
		}}
		if wp.Spec.GracefulShutdownSeconds != nil {
			gracePeriod := int64(*wp.Spec.GracefulShutdownSeconds)
			dep.Spec.Template.Spec.TerminationGracePeriodSeconds = &gracePeriod
		}
		if wp.Spec.Metrics != nil {
			port := int32(9100)
			if wp.Spec.Metrics.ScrapePort != nil {
				port = *wp.Spec.Metrics.ScrapePort
			}
			envs = append(envs,
				corev1.EnvVar{Name: "WORKER_METRICS_ENABLED", Value: strconv.FormatBool(wp.Spec.Metrics.Enabled)},
				corev1.EnvVar{Name: "WORKER_METRICS_PORT", Value: fmt.Sprintf("%d", port)})
			dep.Spec.Template.Spec.Containers[0].Ports[0].ContainerPort = port
		}
		envs = append(envs,
			corev1.EnvVar{Name: "POD_NAMESPACE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}},
			corev1.EnvVar{Name: "POD_NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}})
		if secretName := os.Getenv("DB_SSL_SECRET_NAME"); secretName != "" {
			items := []corev1.KeyToPath{}
			for _, name := range []string{"DB_SSL_CA_CERT", "DB_SSL_CERT", "DB_SSL_KEY"} {
				if path := os.Getenv(name); path != "" {
					items = append(items, corev1.KeyToPath{Key: filepath.Base(path), Path: filepath.Base(path)})
					dep.Spec.Template.Spec.Containers[0].VolumeMounts = append(dep.Spec.Template.Spec.Containers[0].VolumeMounts,
						corev1.VolumeMount{Name: "db-ssl", MountPath: path, SubPath: filepath.Base(path), ReadOnly: true})
				}
			}
			if len(items) > 0 {
				dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes, corev1.Volume{Name: "db-ssl", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secretName, Items: items}}})
			}
		}

		if wp.Spec.Concurrency != nil {
			if wp.Spec.Concurrency.ClaimBatchSize != nil {
				envs = append(envs, corev1.EnvVar{Name: "CLAIM_BATCH_SIZE", Value: fmtIntPtr(wp.Spec.Concurrency.ClaimBatchSize)})
			}
			if wp.Spec.Concurrency.MaxConcurrentClaims != nil {
				envs = append(envs, corev1.EnvVar{Name: "MAX_CONCURRENT_CLAIMS", Value: fmtIntPtr(wp.Spec.Concurrency.MaxConcurrentClaims)})
			}
		}

		if wp.Spec.Lease != nil && wp.Spec.Lease.TTLSeconds != nil {
			envs = append(envs, corev1.EnvVar{Name: "DEFAULT_LEASE_TTL_SECONDS", Value: fmtIntPtr(wp.Spec.Lease.TTLSeconds)})
		}

		// mount DB secret name as env var reference if provided
		if wp.Spec.DBSecretRef != "" {
			envs = append(envs, corev1.EnvVar{Name: "DB_SECRET_NAME", Value: wp.Spec.DBSecretRef})
		}

		// build container spec
		// ensure selector matches labels
		dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: dep.Labels}
		dep.Spec.Template.ObjectMeta = metav1.ObjectMeta{Labels: dep.Labels}
		dep.Spec.Template.Spec.Containers[0].Image = containerImage
		dep.Spec.Template.Spec.Containers[0].Env = append([]corev1.EnvVar{{Name: "WORKERPOOL_NAME", Value: wp.Name}}, envs...)

		// merge PodTemplate from spec if provided
		if wp.Spec.PodTemplate != nil {
			pt := wp.Spec.PodTemplate

			// node selector
			if pt.NodeSelector != nil {
				dep.Spec.Template.Spec.NodeSelector = pt.NodeSelector
			}

			// service account
			if pt.ServiceAccountName != "" {
				dep.Spec.Template.Spec.ServiceAccountName = pt.ServiceAccountName
			}

			// automount service account token
			if pt.AutomountServiceAccountToken != nil {
				a := *pt.AutomountServiceAccountToken
				dep.Spec.Template.Spec.AutomountServiceAccountToken = &a
			}

			// active deadline seconds
			if pt.ActiveDeadlineSeconds != nil {
				dep.Spec.Template.Spec.ActiveDeadlineSeconds = pt.ActiveDeadlineSeconds
			}

			// image pull secrets
			if len(pt.ImagePullSecrets) > 0 {
				ips := make([]corev1.LocalObjectReference, 0, len(pt.ImagePullSecrets))
				for _, s := range pt.ImagePullSecrets {
					ips = append(ips, corev1.LocalObjectReference{Name: s.Name})
				}
				dep.Spec.Template.Spec.ImagePullSecrets = ips
			}

			// tolerations
			if len(pt.Tolerations) > 0 {
				tols := make([]corev1.Toleration, 0, len(pt.Tolerations))
				for _, t := range pt.Tolerations {
					tols = append(tols, corev1.Toleration{
						Key:               t.Key,
						Operator:          corev1.TolerationOperator(t.Operator),
						Value:             t.Value,
						Effect:            corev1.TaintEffect(t.Effect),
						TolerationSeconds: t.TolerationSeconds,
					})
				}
				dep.Spec.Template.Spec.Tolerations = tols
			}

			// volumes
			if len(pt.Volumes) > 0 {
				vols := dep.Spec.Template.Spec.Volumes
				for _, v := range pt.Volumes {
					vol := corev1.Volume{Name: v.Name}
					if v.EmptyDir != nil {
						vol.VolumeSource = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
					} else if v.PersistentVolumeClaim != nil {
						vol.VolumeSource = corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: v.PersistentVolumeClaim.ClaimName}}
					}
					vols = append(vols, vol)
				}
				dep.Spec.Template.Spec.Volumes = vols
			}

			// container volume mounts
			if len(pt.VolumeMounts) > 0 {
				mounts := dep.Spec.Template.Spec.Containers[0].VolumeMounts
				for _, vm := range pt.VolumeMounts {
					mounts = append(mounts, corev1.VolumeMount{Name: vm.Name, MountPath: vm.MountPath, ReadOnly: vm.ReadOnly})
				}
				dep.Spec.Template.Spec.Containers[0].VolumeMounts = mounts
			}

			// security context (only FSGroup supported)
			if pt.SecurityContext != nil {
				psc := &corev1.PodSecurityContext{}
				if pt.SecurityContext.FSGroup != nil {
					psc.FSGroup = pt.SecurityContext.FSGroup
				}
				dep.Spec.Template.Spec.SecurityContext = psc
			}

			// resources for the first container if provided
			if pt.Resources != nil {
				req := corev1.ResourceList{}
				lim := corev1.ResourceList{}
				for k, v := range pt.Resources.Requests {
					if r, err := resource.ParseQuantity(v); err == nil {
						req[corev1.ResourceName(k)] = r
					}
				}
				for k, v := range pt.Resources.Limits {
					if r, err := resource.ParseQuantity(v); err == nil {
						lim[corev1.ResourceName(k)] = r
					}
				}
				if dep.Spec.Template.Spec.Containers[0].Resources.Requests == nil {
					dep.Spec.Template.Spec.Containers[0].Resources.Requests = req
				} else {
					for k, q := range req {
						dep.Spec.Template.Spec.Containers[0].Resources.Requests[k] = q
					}
				}
				if dep.Spec.Template.Spec.Containers[0].Resources.Limits == nil {
					dep.Spec.Template.Spec.Containers[0].Resources.Limits = lim
				} else {
					for k, q := range lim {
						dep.Spec.Template.Spec.Containers[0].Resources.Limits[k] = q
					}
				}
			}

			// affinity: provided as raw JSON; attempt to unmarshal into corev1.Affinity parts
			if pt.Affinity != nil {
				var af corev1.Affinity
				// nodeAffinity
				if pt.Affinity.NodeAffinity != nil {
					_ = json.Unmarshal(pt.Affinity.NodeAffinity.Raw, &af.NodeAffinity)
				}
				if pt.Affinity.PodAffinity != nil {
					_ = json.Unmarshal(pt.Affinity.PodAffinity.Raw, &af.PodAffinity)
				}
				if pt.Affinity.PodAntiAffinity != nil {
					_ = json.Unmarshal(pt.Affinity.PodAntiAffinity.Raw, &af.PodAntiAffinity)
				}
				dep.Spec.Template.Spec.Affinity = &af
			}
		}

		return r.configureWorkerLogStore(ctx, &dep.Spec.Template.Spec)
	})

	if err != nil {
		log.Error(err, "failed to create or update deployment")
		return ctrl.Result{}, err
	}

	// update status
	wp.Status.Replicas = replicas
	// fetch ready replicas
	var curr appsv1.Deployment
	if err := r.Get(ctx, types.NamespacedName{Name: dep.Name, Namespace: dep.Namespace}, &curr); err == nil {
		wp.Status.ReadyReplicas = curr.Status.ReadyReplicas
		t := metav1.NewTime(time.Now())
		wp.Status.LastReconcileTime = &t
		_ = r.Status().Update(ctx, &wp)
	}

	// Ensure finalizer is present on the resource if not deleting
	if wp.ObjectMeta.DeletionTimestamp.IsZero() && !containsString(wp.ObjectMeta.Finalizers, workerPoolFinalizer) {
		wp.ObjectMeta.Finalizers = append(wp.ObjectMeta.Finalizers, workerPoolFinalizer)
		if err := r.Update(ctx, &wp); err != nil {
			log.Error(err, "failed to add finalizer to WorkerPool during reconcile")
			return ctrl.Result{}, err
		}
	}

	log.Info("reconciled workerpool", "name", wp.Name, "result", opResult)
	return ctrl.Result{}, nil
}

func validateWorkerPoolSpec(wp *kontrolerv1alpha1.WorkerPool) error {
	controllerNamespace := os.Getenv("POD_NAMESPACE")
	if controllerNamespace != "" && wp.Namespace != controllerNamespace {
		return fmt.Errorf("WorkerPool namespace %q must match controller namespace %q", wp.Namespace, controllerNamespace)
	}
	if os.Getenv("DB_TYPE") != "postgresql" {
		return fmt.Errorf("WorkerPools require PostgreSQL; SQLite workers cannot share the controller database")
	}
	return nil
}

func (r *WorkerPoolReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&kontrolerv1alpha1.WorkerPool{}).
		Owns(&appsv1.Deployment{}).
		Complete(r)
}

// helper functions (small adapters)
func fmtIntPtr(p *int32) string {
	if p == nil {
		return ""
	}
	return fmt.Sprintf("%d", *p)
}
