package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	kontrolerv1alpha1 "kontroler-controller/api/v1alpha1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("WorkerPool Controller", func() {
	Context("When reconciling a WorkerPool resource", func() {
		const resourceName = "test-workerpool"
		ctx := context.Background()
		nn := types.NamespacedName{Name: resourceName, Namespace: "default"}

		BeforeEach(func() {
			oldDBType, wasSet := os.LookupEnv("DB_TYPE")
			Expect(os.Setenv("DB_TYPE", "postgresql")).To(Succeed())
			if wasSet {
				DeferCleanup(os.Setenv, "DB_TYPE", oldDBType)
			} else {
				DeferCleanup(os.Unsetenv, "DB_TYPE")
			}
			wp := &kontrolerv1alpha1.WorkerPool{
				ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: "default"},
				Spec: kontrolerv1alpha1.WorkerPoolSpec{
					Replicas: ptrInt32(1),
					Image:    "busybox:latest",
					Concurrency: &struct {
						MaxConcurrentClaims *int32 "json:\"maxConcurrentClaims,omitempty\""
						ClaimBatchSize      *int32 "json:\"claimBatchSize,omitempty\""
					}{
						MaxConcurrentClaims: ptrInt32(5),
						ClaimBatchSize:      ptrInt32(2),
					},
				},
			}
			Expect(k8sClient.Create(ctx, wp)).To(Succeed())
		})

		AfterEach(func() {
			wp := &kontrolerv1alpha1.WorkerPool{}
			_ = k8sClient.Get(ctx, nn, wp)
			_ = k8sClient.Delete(ctx, wp)
		})

		It("should create a Deployment for the WorkerPool", func() {
			reconciler := &WorkerPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())

			// give controller-runtime fake client a moment to persist
			// then retrieve Deployment
			dep := &appsv1.Deployment{}
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: resourceName + "-workers", Namespace: "default"}, dep)
			}, 5*time.Second, 250*time.Millisecond).Should(Succeed())
			Expect(dep.Spec.Replicas).NotTo(BeNil())
			Expect(*dep.Spec.Replicas).To(Equal(int32(1)))
			Expect(dep.Spec.Template.Spec.ServiceAccountName).To(Equal(resourceName + "-sa"))
			Expect(dep.Spec.Template.Spec.Containers[0].Env).To(ContainElement(HaveField("Name", "POD_NAME")))
		})

		It("should propagate database TLS and runtime settings to workers", func() {
			values := map[string]string{
				"POD_NAMESPACE": "default", "DB_TYPE": "postgresql", "DB_ENDPOINT": "db:5432",
				"DB_NAME": "kontroler", "DB_USER": "worker", "DB_PASSWORD_SECRET": "worker-db",
				"DB_PASSWORD_KEY": "password", "DB_SSL_MODE": "verify-full",
				"DB_SSL_SECRET_NAME": "db-tls", "DB_SSL_CA_CERT": "/etc/kontroler/ssl/ca.crt",
			}
			old := map[string]string{}
			for key, value := range values {
				old[key] = os.Getenv(key)
				Expect(os.Setenv(key, value)).To(Succeed())
			}
			defer func() {
				for key, value := range old {
					if value == "" {
						_ = os.Unsetenv(key)
					} else {
						_ = os.Setenv(key, value)
					}
				}
			}()
			wp := &kontrolerv1alpha1.WorkerPool{}
			Expect(k8sClient.Get(ctx, nn, wp)).To(Succeed())
			wp.Spec.Metrics = &struct {
				Enabled    bool   `json:"enabled,omitempty"`
				ScrapePort *int32 `json:"scrapePort,omitempty"`
			}{Enabled: false, ScrapePort: ptrInt32(9101)}
			wp.Spec.GracefulShutdownSeconds = ptrInt32(15)
			Expect(k8sClient.Update(ctx, wp)).To(Succeed())

			reconciler := &WorkerPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: resourceName + "-workers", Namespace: "default"}, dep)).To(Succeed())
			container := dep.Spec.Template.Spec.Containers[0]
			env := map[string]corev1.EnvVar{}
			for _, item := range container.Env {
				env[item.Name] = item
			}
			Expect(env["DB_PASSWORD"].ValueFrom.SecretKeyRef.Name).To(Equal("worker-db"))
			Expect(env["DB_PASSWORD"].ValueFrom.SecretKeyRef.Key).To(Equal("password"))
			Expect(env["DB_SSL_MODE"].Value).To(Equal("verify-full"))
			Expect(env["WORKER_METRICS_ENABLED"].Value).To(Equal("false"))
			Expect(env["WORKER_METRICS_PORT"].Value).To(Equal("9101"))
			Expect(*dep.Spec.Template.Spec.TerminationGracePeriodSeconds).To(Equal(int64(15)))
			Expect(env["POD_NAMESPACE"].ValueFrom.FieldRef.FieldPath).To(Equal("metadata.namespace"))
			Expect(container.VolumeMounts).To(ContainElement(HaveField("MountPath", "/etc/kontroler/ssl/ca.crt")))
			Expect(dep.Spec.Template.Spec.Volumes).To(ContainElement(HaveField("Name", "db-ssl")))
		})

		It("rejects WorkerPools outside the controller namespace", func() {
			old, wasSet := os.LookupEnv("POD_NAMESPACE")
			Expect(os.Setenv("POD_NAMESPACE", "operator-system")).To(Succeed())
			defer func() {
				if wasSet {
					_ = os.Setenv("POD_NAMESPACE", old)
				} else {
					_ = os.Unsetenv("POD_NAMESPACE")
				}
			}()
			Expect(validateWorkerPoolSpec(&kontrolerv1alpha1.WorkerPool{ObjectMeta: metav1.ObjectMeta{Namespace: "default"}})).To(MatchError(ContainSubstring("must match controller namespace")))
		})

		It("should merge PodTemplate into generated Deployment", func() {
			// create a WorkerPool with rich PodTemplate
			n := "test-podtemplate"
			nn2 := types.NamespacedName{Name: n, Namespace: "default"}
			nodeSel := map[string]string{"node-role.kubernetes.io/worker": "true"}
			ips := []kontrolerv1alpha1.LocalObjectReference{{Name: "my-pull-secret"}}
			mountName := "workspace"
			volumes := []kontrolerv1alpha1.Volume{{Name: mountName, PersistentVolumeClaim: &kontrolerv1alpha1.PersistentVolumeClaimVolumeSource{ClaimName: "my-claim"}}}
			vms := []kontrolerv1alpha1.VolumeMount{{Name: mountName, MountPath: "/workspace", ReadOnly: false}}
			fs := int64(1000)
			resources := &kontrolerv1alpha1.ResourceRequirements{
				Requests: map[string]string{"cpu": "100m", "memory": "128Mi"},
				Limits:   map[string]string{"cpu": "500m", "memory": "512Mi"},
			}

			// build an affinity JSON
			aff := &corev1.Affinity{
				NodeAffinity: &corev1.NodeAffinity{},
			}
			affJSON, _ := json.Marshal(aff)
			affWrapper := &kontrolerv1alpha1.Affinity{
				NodeAffinity: &apiextensionsv1.JSON{Raw: affJSON},
			}

			wp := &kontrolerv1alpha1.WorkerPool{
				ObjectMeta: metav1.ObjectMeta{Name: n, Namespace: "default"},
				Spec: kontrolerv1alpha1.WorkerPoolSpec{
					Replicas: ptrInt32(1),
					Image:    "busybox:latest",
					PodTemplate: &kontrolerv1alpha1.PodTemplateSpec{
						NodeSelector:                 nodeSel,
						ServiceAccountName:           "sa-name",
						AutomountServiceAccountToken: ptrBool(true),
						ActiveDeadlineSeconds:        ptrInt64(120),
						ImagePullSecrets:             ips,
						Tolerations:                  []kontrolerv1alpha1.Toleration{{Key: "k1", Operator: "Equal", Value: "v1", Effect: "NoSchedule"}},
						Volumes:                      volumes,
						VolumeMounts:                 vms,
						SecurityContext:              &kontrolerv1alpha1.PodSecurityContext{FSGroup: &fs},
						Resources:                    resources,
						Affinity:                     affWrapper,
					},
				},
			}

			Expect(k8sClient.Create(ctx, wp)).To(Succeed())

			reconciler := &WorkerPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nn2})
			Expect(err).NotTo(HaveOccurred())

			dep := &appsv1.Deployment{}
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: n + "-workers", Namespace: "default"}, dep)
			}, 5*time.Second, 250*time.Millisecond).Should(Succeed())

			// assertions
			Expect(dep.Spec.Template.Spec.NodeSelector).To(Equal(nodeSel))
			Expect(dep.Spec.Template.Spec.ServiceAccountName).To(Equal("sa-name"))
			Expect(*dep.Spec.Template.Spec.AutomountServiceAccountToken).To(BeTrue())
			Expect(dep.Spec.Template.Spec.ActiveDeadlineSeconds).NotTo(BeNil())
			Expect(*dep.Spec.Template.Spec.ActiveDeadlineSeconds).To(Equal(int64(120)))
			// image pull secret
			Expect(len(dep.Spec.Template.Spec.ImagePullSecrets)).To(Equal(1))
			Expect(dep.Spec.Template.Spec.ImagePullSecrets[0].Name).To(Equal("my-pull-secret"))
			// tolerations
			Expect(len(dep.Spec.Template.Spec.Tolerations)).To(Equal(1))
			Expect(dep.Spec.Template.Spec.Tolerations[0].Key).To(Equal("k1"))
			// volumes
			found := false
			for _, v := range dep.Spec.Template.Spec.Volumes {
				if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == "my-claim" {
					found = true
					break
				}
			}
			Expect(found).To(BeTrue())
			// volume mounts
			Expect(len(dep.Spec.Template.Spec.Containers[0].VolumeMounts)).To(BeNumerically(">=", 1))
			// security context
			Expect(dep.Spec.Template.Spec.SecurityContext).NotTo(BeNil())
			Expect(dep.Spec.Template.Spec.SecurityContext.FSGroup).NotTo(BeNil())
			Expect(*dep.Spec.Template.Spec.SecurityContext.FSGroup).To(Equal(int64(1000)))
			// resources
			reqs := dep.Spec.Template.Spec.Containers[0].Resources.Requests
			cpu := reqs[corev1.ResourceCPU]
			memory := reqs[corev1.ResourceMemory]
			Expect(cpu.String()).To(Equal("100m"))
			Expect(memory.String()).To(Equal("128Mi"))
			// affinity presence
			Expect(dep.Spec.Template.Spec.Affinity).NotTo(BeNil())
		})

		It("should add finalizer on create", func() {
			// create simple WP
			n := "test-finalizer"
			nnF := types.NamespacedName{Name: n, Namespace: "default"}
			wp := &kontrolerv1alpha1.WorkerPool{
				ObjectMeta: metav1.ObjectMeta{Name: n, Namespace: "default"},
				Spec: kontrolerv1alpha1.WorkerPoolSpec{
					Replicas: ptrInt32(1),
				},
			}
			Expect(k8sClient.Create(ctx, wp)).To(Succeed())

			reconciler := &WorkerPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nnF})
			Expect(err).NotTo(HaveOccurred())

			// fetch and assert finalizer present
			got := &kontrolerv1alpha1.WorkerPool{}
			Expect(k8sClient.Get(ctx, nnF, got)).To(Succeed())
			Expect(containsString(got.ObjectMeta.Finalizers, workerPoolFinalizer)).To(BeTrue())
		})

		It("should scale down and remove finalizer on deletion", func() {
			// create WP
			n := "test-delete"
			nn3 := types.NamespacedName{Name: n, Namespace: "default"}
			wp := &kontrolerv1alpha1.WorkerPool{
				ObjectMeta: metav1.ObjectMeta{Name: n, Namespace: "default"},
				Spec: kontrolerv1alpha1.WorkerPoolSpec{
					Replicas:                ptrInt32(1),
					GracefulShutdownSeconds: ptrInt32(30),
				},
			}
			Expect(k8sClient.Create(ctx, wp)).To(Succeed())

			reconciler := &WorkerPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nn3})
			Expect(err).NotTo(HaveOccurred())

			// ensure deployment exists
			dep := &appsv1.Deployment{}
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: n + "-workers", Namespace: "default"}, dep)
			}, 5*time.Second, 250*time.Millisecond).Should(Succeed())

			// simulate ready replicas present
			dep.Status.ReadyReplicas = 1
			Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())

			// delete the WorkerPool (sets deletionTimestamp)
			Expect(k8sClient.Delete(ctx, wp)).To(Succeed())

			// first reconcile should scale deployment to 0
			res, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nn3})
			Expect(err).NotTo(HaveOccurred())
			// expect reconcile to request a requeue while waiting for pods to drain
			Expect(res.RequeueAfter).To(BeNumerically(">=", 2*time.Second))

			// fetch deployment and assert replicas = 0
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: n + "-workers", Namespace: "default"}, dep)).To(Succeed())
			Expect(dep.Spec.Replicas).NotTo(BeNil())
			Expect(*dep.Spec.Replicas).To(Equal(int32(0)))

			// still has readyReplicas, simulate pods terminated
			dep.Status.ReadyReplicas = 0
			Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())

			// second reconcile should remove finalizer and allow deletion
			_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nn3})
			Expect(err).NotTo(HaveOccurred())

			// object should be deleted (not found)
			Eventually(func() bool {
				err := k8sClient.Get(ctx, nn3, &kontrolerv1alpha1.WorkerPool{})
				return apierrors.IsNotFound(err)
			}, 5*time.Second, 250*time.Millisecond).Should(BeTrue())
		})

		It("should return error when adding finalizer fails", func() {
			// create WP
			n := "test-fail-finalizer"
			nnF := types.NamespacedName{Name: n, Namespace: "default"}
			wp := &kontrolerv1alpha1.WorkerPool{
				ObjectMeta: metav1.ObjectMeta{Name: n, Namespace: "default"},
				Spec:       kontrolerv1alpha1.WorkerPoolSpec{Replicas: ptrInt32(1)},
			}
			Expect(k8sClient.Create(ctx, wp)).To(Succeed())

			fcli := newFailingClient(k8sClient)
			fcli.FailOnUpdateKind("WorkerPool")
			reconciler := &WorkerPoolReconciler{Client: fcli, Scheme: k8sClient.Scheme()}
			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nnF})
			Expect(err).To(HaveOccurred())

			// fetch original object: finalizer should not be present
			got := &kontrolerv1alpha1.WorkerPool{}
			Expect(k8sClient.Get(ctx, nnF, got)).To(Succeed())
			Expect(containsString(got.ObjectMeta.Finalizers, workerPoolFinalizer)).To(BeFalse())
		})

		It("should return error when scaling deployment to zero fails", func() {
			// create WP and reconcile to create deployment
			n := "test-fail-scale"
			nnS := types.NamespacedName{Name: n, Namespace: "default"}
			wp := &kontrolerv1alpha1.WorkerPool{ObjectMeta: metav1.ObjectMeta{Name: n, Namespace: "default"}, Spec: kontrolerv1alpha1.WorkerPoolSpec{Replicas: ptrInt32(1)}}
			Expect(k8sClient.Create(ctx, wp)).To(Succeed())
			reconciler := &WorkerPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nnS})
			Expect(err).NotTo(HaveOccurred())

			// delete WP to set deletionTimestamp
			Expect(k8sClient.Delete(ctx, wp)).To(Succeed())

			// create failing client that errors on Deployment updates
			fcli := newFailingClient(k8sClient)
			fcli.FailOnUpdateKind("Deployment")
			reconcilerErr := &WorkerPoolReconciler{Client: fcli, Scheme: k8sClient.Scheme()}
			_, err = reconcilerErr.Reconcile(ctx, ctrl.Request{NamespacedName: nnS})
			Expect(err).To(HaveOccurred())

			// finalizer should still be present
			got := &kontrolerv1alpha1.WorkerPool{}
			Expect(k8sClient.Get(ctx, nnS, got)).To(Succeed())
			Expect(containsString(got.ObjectMeta.Finalizers, workerPoolFinalizer)).To(BeTrue())
		})

		It("should return error when removing finalizer fails", func() {
			// create WP and reconcile to create deployment
			n := "test-fail-remove-finalizer"
			nnR := types.NamespacedName{Name: n, Namespace: "default"}
			wp := &kontrolerv1alpha1.WorkerPool{ObjectMeta: metav1.ObjectMeta{Name: n, Namespace: "default"}, Spec: kontrolerv1alpha1.WorkerPoolSpec{Replicas: ptrInt32(1)}}
			Expect(k8sClient.Create(ctx, wp)).To(Succeed())
			reconciler := &WorkerPoolReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: nnR})
			Expect(err).NotTo(HaveOccurred())

			// simulate deployment ready=0
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: n + "-workers", Namespace: "default"}, dep)).To(Succeed())
			// delete WP
			Expect(k8sClient.Delete(ctx, wp)).To(Succeed())
			// set dep ready replicas to 0 to allow finalizer removal path
			dep.Status.ReadyReplicas = 0
			Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())

			// failing client that errors when updating WorkerPool (removing finalizer)
			fcli := newFailingClient(k8sClient)
			fcli.FailOnUpdateKind("WorkerPool")
			reconcilerErr := &WorkerPoolReconciler{Client: fcli, Scheme: k8sClient.Scheme()}
			_, err = reconcilerErr.Reconcile(ctx, ctrl.Request{NamespacedName: nnR})
			Expect(err).To(HaveOccurred())

			// finalizer should still be present
			got := &kontrolerv1alpha1.WorkerPool{}
			Expect(k8sClient.Get(ctx, nnR, got)).To(Succeed())
			Expect(containsString(got.ObjectMeta.Finalizers, workerPoolFinalizer)).To(BeTrue())
		})

	})
})

// helper ptrs
func ptrInt32(i int32) *int32 { return &i }

func ptrInt64(i int64) *int64 { return &i }

func ptrBool(b bool) *bool { return &b }

// failingClient wraps a real client and injects failures for Update on specific resources
type failingClient struct {
	client.Client
	failOnUpdateNames map[string]struct{}
	failOnUpdateKinds map[string]struct{}
}

func newFailingClient(base client.Client) *failingClient {
	return &failingClient{Client: base, failOnUpdateNames: map[string]struct{}{}, failOnUpdateKinds: map[string]struct{}{}}
}

func (f *failingClient) FailOnUpdateName(name string) { f.failOnUpdateNames[name] = struct{}{} }
func (f *failingClient) FailOnUpdateKind(kind string) { f.failOnUpdateKinds[kind] = struct{}{} }

func (f *failingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	// name-based failure
	if obj != nil {
		if accessor, err := meta.Accessor(obj); err == nil {
			if _, ok := f.failOnUpdateNames[accessor.GetName()]; ok {
				return fmt.Errorf("injected update error for name %s", accessor.GetName())
			}
		}
	}

	// kind/type based failure
	switch obj.(type) {
	case *kontrolerv1alpha1.WorkerPool:
		if _, ok := f.failOnUpdateKinds["WorkerPool"]; ok {
			return fmt.Errorf("injected update error for kind WorkerPool")
		}
	case *appsv1.Deployment:
		if _, ok := f.failOnUpdateKinds["Deployment"]; ok {
			return fmt.Errorf("injected update error for kind Deployment")
		}
	}

	return f.Client.Update(ctx, obj, opts...)
}
