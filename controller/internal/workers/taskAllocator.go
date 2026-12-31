package workers

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"kontroler-controller/api/v1alpha1"
	"kontroler-controller/internal/db"
	"kontroler-controller/internal/utils"

	"al.essio.dev/pkg/shellescape"
	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	labelManagedBy     = "managed-by"
	labelKontrolerType = "kontroler/type"
	labelKontrolerID   = "kontroler/id"
	labelWorkerPool    = "kontroler/workerpool"

	annotationTaskRID   = "kontroler/task-rid"
	annotationDagRunID  = "kontroler/dagRun-id"
	annotationTaskID    = "kontroler/task-id"
	annotationClaimedBy = "kontroler/claimed-by"

	finalizerLogCollection = "kontroler/logcollection"
	initScriptCommand      = `printf %s > /script/my-script.sh && echo "Script created" || echo "Failed to write script" >&2 &&
						chmod 555 /script/my-script.sh && echo "Permissions set" || echo "Failed to set permissions" >&2`
)

var (
	finaliserSlice []string = []string{finalizerLogCollection}
	// default to sh so scripts run on minimal images like alpine
	// run the script explicitly with /bin/sh to avoid honoring shebangs that reference bash
	scriptExecCommand = []string{"sh", "-c", "/bin/sh /script/my-script.sh"}
)

type TaskAllocator interface {
	AllocateTask(context.Context, *db.Task, int, int, string, string) (types.UID, error)
	AllocateTaskWithEnv(context.Context, *db.Task, int, int, string, []v1.EnvVar, *v1.ResourceRequirements, string) (types.UID, error)
	CreateEnvs(task *db.Task) *[]v1.EnvVar
}

type taskAllocator struct {
	clientSet      *kubernetes.Clientset
	id             string
	workerPoolName string
	podPool        *sync.Pool
}

func NewTaskAllocator(clientSet *kubernetes.Clientset, id string, workerPoolName ...string) TaskAllocator {
	poolName := ""
	if len(workerPoolName) > 0 {
		poolName = workerPoolName[0]
	}
	pool := &sync.Pool{
		New: func() any {
			return &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						labelManagedBy:     "kontroler",
						labelKontrolerType: "task",
					},
					Annotations: map[string]string{},
					Finalizers:  finaliserSlice,
				},
			}
		},
	}

	return &taskAllocator{
		clientSet:      clientSet,
		id:             id,
		workerPoolName: poolName,
		podPool:        pool,
	}
}

func (t *taskAllocator) AllocateTask(ctx context.Context, task *db.Task, dagRunId, taskRunId int, namespace string, claimedBy string) (types.UID, error) {
	envs := t.CreateEnvs(task)
	if envs == nil {
		return "", fmt.Errorf("failed to create envs")
	}

	return t.allocatePod(ctx, task, dagRunId, taskRunId, namespace, *envs, nil, claimedBy)
}

func (t *taskAllocator) AllocateTaskWithEnv(ctx context.Context, task *db.Task, dagRunId, taskRunId int, namespace string, envs []v1.EnvVar, resources *v1.ResourceRequirements, claimedBy string) (types.UID, error) {
	return t.allocatePod(ctx, task, dagRunId, taskRunId, namespace, envs, resources, claimedBy)
}

func (t *taskAllocator) allocatePod(ctx context.Context, task *db.Task, dagRunId, taskRunId int, namespace string, envs []v1.EnvVar, resources *v1.ResourceRequirements, claimedBy string) (types.UID, error) {
	podSpec := t.createPodSpec(task, envs, resources)

	// using pod pool to reduce struct re-creation
	pod := t.podPool.Get().(*v1.Pod)
	defer t.podPool.Put(pod)

	// required metadata
	pod.ObjectMeta.Labels[labelKontrolerID] = t.id
	if t.workerPoolName != "" {
		pod.ObjectMeta.Labels[labelWorkerPool] = t.workerPoolName
	} else {
		delete(pod.ObjectMeta.Labels, labelWorkerPool)
	}
	pod.ObjectMeta.Annotations[annotationTaskRID] = strconv.Itoa(taskRunId)
	pod.ObjectMeta.Annotations[annotationDagRunID] = strconv.Itoa(dagRunId)
	pod.ObjectMeta.Annotations[annotationTaskID] = strconv.Itoa(task.Id)
	if claimedBy != "" {
		pod.ObjectMeta.Annotations[annotationClaimedBy] = claimedBy
	} else {
		// Ensure we don't leave an empty claimed-by annotation on reused pod objects
		delete(pod.ObjectMeta.Annotations, annotationClaimedBy)
	}

	// set podspec
	pod.Spec = *podSpec

	// Attempt pod creation with retry on name collision
	for i := 0; i < 5; i++ {
		pod.ObjectMeta.Name = utils.GenerateRandomName()

		createdPod, err := t.clientSet.CoreV1().Pods(namespace).Create(ctx, pod, metav1.CreateOptions{})
		if err != nil {
			if strings.Contains(err.Error(), "already exists") {
				continue
			} else {
				return "", err
			}
		}

		return createdPod.UID, nil
	}

	return "", fmt.Errorf("failed to create pod due to naming collisions")
}

func (t *taskAllocator) createPodSpec(task *db.Task, envs []v1.EnvVar, resources *v1.ResourceRequirements) *v1.PodSpec {
	podSpec := v1.PodSpec{
		RestartPolicy: v1.RestartPolicyNever,
		Volumes:       []v1.Volume{},
	}

	if task.Script != "" {
		t.addScriptVolume(&podSpec, task)

		scriptInjectorImage := task.ScriptInjectorImage
		if scriptInjectorImage == "" {
			// Kontroler has tests and uses UBI images/recommends as base for best experience with kontroler
			scriptInjectorImage = "registry.access.redhat.com/ubi9/ubi-micro:latest"
		}

		// We only support bash, so any container you need to use e.g. scriptInjectorImage or task.Image
		// Needs to have bash installed. ubuntu + UBI8 both *should* work
		podSpec.InitContainers = []v1.Container{
			{
				Name:  "script-copier",
				Image: scriptInjectorImage,
				Command: []string{
					"sh", "-c", fmt.Sprintf(initScriptCommand, shellescape.Quote(task.Script)),
				},
				VolumeMounts: []v1.VolumeMount{
					{
						Name:      "shared-scripts",
						MountPath: "/script",
					},
				},
			},
		}

		podSpec.Containers = []v1.Container{
			{
				Name:    task.Name,
				Image:   task.Image,
				Command: scriptExecCommand,
				Env:     envs,
			},
		}

		mount := v1.VolumeMount{
			Name:      "shared-scripts",
			MountPath: "/script",
			ReadOnly:  true,
		}

		// We check as AllocateTaskWithEnv re-uses the mounts to avoid going to the database
		// Downside is that it will create two volumes with the same values
		if task.PodTemplate == nil || (task.PodTemplate != nil && !containsVolumeMount(task.PodTemplate.VolumeMounts, mount)) {
			podSpec.Containers[0].VolumeMounts = []v1.VolumeMount{mount}
		}

	} else {
		t.addDefaultContainer(&podSpec, task, envs)
	}

	// Apply PodTemplate if provided
	if task.PodTemplate != nil {
		t.applyPodTemplate(&podSpec, task)
	}

	// Override resources if provided
	if resources != nil {
		podSpec.Containers[0].Resources = *resources
	}

	return &podSpec
}

func (t *taskAllocator) addScriptVolume(podSpec *v1.PodSpec, task *db.Task) {
	vol := v1.Volume{
		Name: "shared-scripts",
		VolumeSource: v1.VolumeSource{
			EmptyDir: &v1.EmptyDirVolumeSource{},
		},
	}

	if task.PodTemplate == nil || !containsVolume(task.PodTemplate.Volumes, vol) {
		podSpec.Volumes = append(podSpec.Volumes, vol)
	}
}

func (t *taskAllocator) addDefaultContainer(podSpec *v1.PodSpec, task *db.Task, envs []v1.EnvVar) {
	podSpec.Containers = []v1.Container{
		{
			Name:    task.Name,
			Image:   task.Image,
			Command: task.Command,
			Args:    task.Args,
			Env:     envs,
		},
	}
}

// Helper function to apply PodTemplate attributes to the pod spec
func (t *taskAllocator) applyPodTemplate(podSpec *v1.PodSpec, task *db.Task) {
	// Convert CRD-safe PodTemplateSpec to k8s types
	volumes, mounts, imagePullSecrets, securityContext, tolerations, affinity, resources := task.PodTemplate.ToK8sParts()

	podSpec.Volumes = append(podSpec.Volumes, volumes...)
	podSpec.ImagePullSecrets = append(podSpec.ImagePullSecrets, imagePullSecrets...)
	podSpec.SecurityContext = securityContext
	podSpec.NodeSelector = task.PodTemplate.NodeSelector
	podSpec.Tolerations = append(podSpec.Tolerations, tolerations...)
	podSpec.Affinity = affinity
	podSpec.ServiceAccountName = task.PodTemplate.ServiceAccountName
	podSpec.AutomountServiceAccountToken = task.PodTemplate.AutomountServiceAccountToken
	podSpec.ActiveDeadlineSeconds = task.PodTemplate.ActiveDeadlineSeconds

	if podSpec.Containers[0].VolumeMounts == nil {
		podSpec.Containers[0].VolumeMounts = mounts
	} else {
		podSpec.Containers[0].VolumeMounts = append(podSpec.Containers[0].VolumeMounts, mounts...)
	}

	if resources != nil {
		podSpec.Containers[0].Resources = *resources
	}
}

func (t *taskAllocator) CreateEnvs(task *db.Task) *[]v1.EnvVar {
	envs := []v1.EnvVar{}
	for _, param := range task.Parameters {
		if param.IsSecret {
			envs = append(envs, v1.EnvVar{
				Name: param.Name,
				ValueFrom: &v1.EnvVarSource{
					SecretKeyRef: &v1.SecretKeySelector{
						LocalObjectReference: v1.LocalObjectReference{
							Name: param.Value,
						},
						// Current Version will also look into Key "secret"
						Key: "secret",
					},
				},
			})
		} else {
			envs = append(envs, v1.EnvVar{
				Name:  param.Name,
				Value: param.Value,
			})
		}
	}

	return &envs
}

func containsVolumeMount(slice []v1alpha1.VolumeMount, item v1.VolumeMount) bool {
	for _, v := range slice {
		if v.Name == item.Name && v.MountPath == item.MountPath && v.ReadOnly == item.ReadOnly {
			return true
		}
	}
	return false
}

func containsVolume(slice []v1alpha1.Volume, item v1.Volume) bool {
	for _, v := range slice {
		if v.Name == item.Name {
			return true
		}
	}
	return false
}
