package jobrunner

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/pkg/errors"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/internal/cluster"
	"github.com/neutree-ai/neutree/internal/util"
	accpkg "github.com/neutree-ai/neutree/pkg/accelerator"
)

const (
	// appLabelValue must never be "inference": the router treats those pods as backends.
	appLabelValue = "job"
	jobLabelKey   = "neutree.ai/job"
	// recordIDLabelKey carries the database ID, which is unique across workspaces.
	recordIDLabelKey = "neutree.ai/job-record-id"

	containerName = "job"
	// Terminal Jobs are garbage-collected by Kubernetes after this long.
	finishedTTLSeconds int32 = 3600

	// The kubelet of a lost node never confirms that a pod ended. Stop gives up
	// on such a pod this long after its grace period.
	lostPodTimeout = time.Minute
)

type kubernetesRunner struct {
	client         client.Client
	cluster        *v1.Cluster
	namespace      string
	acceleratorMgr accelerator.Manager
	// clientset is built on first use: only Logs needs the typed client.
	clientset kubernetes.Interface
}

func newKubernetesFromCluster(c *v1.Cluster, mgr accelerator.Manager) (Runner, error) {
	cli, err := util.GetClientFromCluster(c)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get kubernetes client")
	}

	return newKubernetes(cli, c, mgr), nil
}

func newKubernetes(cli client.Client, c *v1.Cluster, mgr accelerator.Manager) *kubernetesRunner {
	return &kubernetesRunner{client: cli, cluster: c, namespace: util.ClusterNamespace(c), acceleratorMgr: mgr}
}

func (k *kubernetesRunner) Submit(ctx context.Context, job *v1.Job, env map[string]string) (string, error) {
	obj, err := k.render(job, env)
	if err != nil {
		return "", err
	}

	if err := k.client.Create(ctx, obj); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", errors.Wrapf(err, "failed to create job %s/%s", obj.Namespace, obj.Name)
	}

	return obj.Name, nil
}

func (k *kubernetesRunner) render(job *v1.Job, platformEnv map[string]string) (*batchv1.Job, error) {
	if job.Spec == nil || job.Metadata == nil {
		return nil, errors.Wrap(ErrInvalidInput, "job has no spec")
	}

	if err := ValidateSpec(job.Spec); err != nil {
		return nil, err
	}

	res, err := k.convertResources(job)
	if err != nil {
		return nil, errors.Wrap(ErrInvalidInput, err.Error())
	}

	requests, err := parseQuantities(res.Requests)
	if err != nil {
		return nil, errors.Wrap(ErrInvalidInput, err.Error())
	}

	limits, err := parseQuantities(res.Limits)
	if err != nil {
		return nil, errors.Wrap(ErrInvalidInput, err.Error())
	}

	env := map[string]string{}
	maps.Copy(env, res.Env)
	// The user's variables win over the accelerator defaults.
	maps.Copy(env, job.Spec.Env)
	maps.Copy(env, platformEnv)

	labels := map[string]string{
		"app":             appLabelValue,
		jobLabelKey:       job.Metadata.Name,
		"workspace":       job.Metadata.Workspace,
		"cluster":         job.Spec.Cluster,
		v1.LabelManagedBy: v1.LabelManagedByValue,
		recordIDLabelKey:  fmt.Sprint(job.ID),
	}

	backoffLimit := int32(0)
	ttl := finishedTTLSeconds

	obj := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: RuntimeName(job), Namespace: k.namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &backoffLimit,
			TTLSecondsAfterFinished: &ttl,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: res.Annotations},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					NodeSelector:  res.NodeSelector,
					ImagePullSecrets: []corev1.LocalObjectReference{
						{Name: cluster.ImagePullSecretName},
					},
					Containers: []corev1.Container{{
						Name:                     containerName,
						Image:                    job.Spec.Image,
						Command:                  job.Spec.Command,
						Env:                      sortedEnv(env),
						Resources:                corev1.ResourceRequirements{Requests: requests, Limits: limits},
						TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
					}},
				},
			},
		},
	}

	if t := job.Spec.TimeoutSeconds; t != nil && *t > 0 {
		// Counts from Job start, so scheduling and image pull are included.
		deadline := int64(*t)
		obj.Spec.ActiveDeadlineSeconds = &deadline
	}

	return obj, nil
}

// convertResources mirrors the orchestrator's endpoint conversion, which is
// not exported: CPU and memory first, then the accelerator plugin.
func (k *kubernetesRunner) convertResources(job *v1.Job) (*v1.KubernetesResourceSpec, error) {
	res := &v1.KubernetesResourceSpec{
		Requests: map[string]string{}, Limits: map[string]string{},
		NodeSelector: map[string]string{}, Annotations: map[string]string{}, Env: map[string]string{},
	}

	spec := job.Spec.Resources
	if spec == nil {
		return res, nil
	}

	if cpu := spec.GetCPUCount(); cpu > 0 {
		res.Requests["cpu"] = fmt.Sprintf("%.0f", cpu)
		res.Limits["cpu"] = res.Requests["cpu"]
	}

	if mem := spec.GetMemoryInGB(); mem > 0 {
		res.Requests["memory"] = fmt.Sprintf("%.0fGi", mem)
		res.Limits["memory"] = res.Requests["memory"]
	}

	if accType := spec.GetAcceleratorType(); accType != "" {
		converter, ok := k.acceleratorMgr.GetConverter(accType)
		if !ok {
			return nil, fmt.Errorf("no converter found for accelerator type: %s", accType)
		}

		out, err := converter.ConvertToKubernetes(accpkg.ConvertInput{Cluster: k.cluster, Spec: spec})
		if err != nil {
			return nil, fmt.Errorf("conversion failed for %s: %w", accType, err)
		}

		if out != nil {
			maps.Copy(res.Requests, out.Requests)
			maps.Copy(res.Limits, out.Limits)
			maps.Copy(res.NodeSelector, out.NodeSelector)
			maps.Copy(res.Annotations, out.Annotations)
			maps.Copy(res.Env, out.Env)
		}
	}

	for key, v := range spec.GetCustomResources() {
		res.Requests[key] = v
		res.Limits[key] = v
	}

	return res, nil
}

func parseQuantities(in map[string]string) (corev1.ResourceList, error) {
	if len(in) == 0 {
		return nil, nil
	}

	out := corev1.ResourceList{}

	for name, v := range in {
		q, err := resource.ParseQuantity(v)
		if err != nil {
			return nil, fmt.Errorf("invalid quantity %q for %s: %w", v, name, err)
		}

		out[corev1.ResourceName(name)] = q
	}

	return out, nil
}

func sortedEnv(env map[string]string) []corev1.EnvVar {
	out := make([]corev1.EnvVar, 0, len(env))
	for _, key := range slices.Sorted(maps.Keys(env)) {
		out = append(out, corev1.EnvVar{Name: key, Value: env[key]})
	}

	return out
}

func (k *kubernetesRunner) GetStatus(ctx context.Context, job *v1.Job) (*Status, error) {
	obj := &batchv1.Job{}
	if err := k.client.Get(ctx, client.ObjectKey{Namespace: k.namespace, Name: runtimeRef(job)}, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, ErrNotFound
		}

		return nil, errors.Wrap(err, "failed to get job")
	}

	pods, err := k.listPods(ctx, job)
	if err != nil {
		return nil, err
	}

	return statusFromObjects(obj, pods), nil
}

func (k *kubernetesRunner) listPods(ctx context.Context, job *v1.Job) ([]corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := k.client.List(ctx, pods, client.InNamespace(k.namespace),
		client.MatchingLabels{"job-name": runtimeRef(job)}); err != nil {
		return nil, errors.Wrap(err, "failed to list job pods")
	}

	return pods.Items, nil
}

func statusFromObjects(obj *batchv1.Job, pods []corev1.Pod) *Status {
	if cond := jobCondition(obj, batchv1.JobComplete); cond != nil {
		zero := 0

		return &Status{
			Phase: v1.JobPhaseSUCCEEDED, ExitCode: &zero,
			StartTime: formatTime(obj.Status.StartTime), CompletionTime: formatTime(obj.Status.CompletionTime),
		}
	}

	if cond := jobCondition(obj, batchv1.JobFailed); cond != nil {
		st := &Status{
			Phase: v1.JobPhaseFAILED, StartTime: formatTime(obj.Status.StartTime),
			CompletionTime: formatTime(&cond.LastTransitionTime),
		}

		if cond.Reason == batchv1.JobReasonDeadlineExceeded {
			st.Reason = v1.JobReasonTimeout
			st.ErrorMessage = cond.Message

			return st
		}

		if code, msg, ok := failedContainer(pods); ok {
			st.Reason = v1.JobReasonExitCode
			st.ExitCode = &code
			st.ErrorMessage = msg

			return st
		}

		// The pod may be gone or never ran (eviction, node loss).
		st.Reason = v1.JobReasonRuntimeSetup
		st.ErrorMessage = strings.TrimSpace(cond.Reason + ": " + cond.Message)

		return st
	}

	return activeStatus(obj, pods)
}

func activeStatus(obj *batchv1.Job, pods []corev1.Pod) *Status {
	st := &Status{Phase: v1.JobPhasePENDING}

	for i := range pods {
		pod := &pods[i]
		if pod.Status.Phase == corev1.PodPending {
			if msg := pendingReason(pod); msg != "" {
				st.ErrorMessage = msg
			}

			continue
		}

		// Succeeded/Failed pods are a moment before the Job condition catches up.
		st.Phase = v1.JobPhaseRUNNING
		st.ErrorMessage = ""
		st.StartTime = podStartTime(pod, obj)

		return st
	}

	return st
}

func podStartTime(pod *corev1.Pod, obj *batchv1.Job) string {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Running != nil {
			return formatTime(&cs.State.Running.StartedAt)
		}
	}

	if pod.Status.StartTime != nil {
		return formatTime(pod.Status.StartTime)
	}

	return formatTime(obj.Status.StartTime)
}

// pendingReason says what a pending pod is stuck on, if anything is known.
func pendingReason(pod *corev1.Pod) string {
	for _, cs := range append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...) {
		if w := cs.State.Waiting; w != nil && w.Reason != "" && w.Reason != "ContainerCreating" && w.Reason != "PodInitializing" {
			return strings.TrimSpace(w.Reason + ": " + w.Message)
		}
	}

	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Message != "" {
			return strings.TrimSpace(c.Reason + ": " + c.Message)
		}
	}

	return ""
}

func failedContainer(pods []corev1.Pod) (int, string, bool) {
	for i := range pods {
		for _, cs := range pods[i].Status.ContainerStatuses {
			if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
				msg := lastLine(t.Message)
				if msg == "" {
					msg = strings.TrimSpace(t.Reason)
				}

				return int(t.ExitCode), msg, true
			}
		}
	}

	return 0, "", false
}

func jobCondition(obj *batchv1.Job, t batchv1.JobConditionType) *batchv1.JobCondition {
	for i := range obj.Status.Conditions {
		if c := &obj.Status.Conditions[i]; c.Type == t && c.Status == corev1.ConditionTrue {
			return c
		}
	}

	return nil
}

func formatTime(t *metav1.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}

	return t.UTC().Format(time.RFC3339)
}

func (k *kubernetesRunner) Stop(ctx context.Context, job *v1.Job) error {
	if err := k.delete(ctx, job); err != nil {
		return err
	}

	pods, err := k.listPods(ctx, job)
	if err != nil {
		return err
	}

	for i := range pods {
		if !podEnded(&pods[i]) {
			return ErrStopping
		}
	}

	return nil
}

func podEnded(pod *corev1.Pod) bool {
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return true
	}

	// deletionTimestamp is when the grace period ends, not when it began.
	return pod.DeletionTimestamp != nil && time.Since(pod.DeletionTimestamp.Time) > lostPodTimeout
}

func (k *kubernetesRunner) Cleanup(ctx context.Context, job *v1.Job) error {
	return k.delete(ctx, job)
}

// Background propagation removes the Job at once and leaves pod removal to the
// garbage collector, so the call is idempotent and never waits on a pod.
func (k *kubernetesRunner) delete(ctx context.Context, job *v1.Job) error {
	obj := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: runtimeRef(job), Namespace: k.namespace}}

	err := k.client.Delete(ctx, obj, client.PropagationPolicy(metav1.DeletePropagationBackground))
	if err != nil && !apierrors.IsNotFound(err) {
		return errors.Wrapf(err, "failed to delete job %s/%s", obj.Namespace, obj.Name)
	}

	return nil
}

// Logs reads the newest pod of the job. Pods go away with the Job, at the
// latest finishedTTLSeconds after it ends.
func (k *kubernetesRunner) Logs(ctx context.Context, job *v1.Job, opts LogOptions) (io.ReadCloser, error) {
	if k.clientset == nil {
		cs, err := util.GetClientSetFromCluster(k.cluster)
		if err != nil {
			return nil, errors.Wrap(err, "failed to get kubernetes clientset")
		}

		k.clientset = cs
	}

	pods, err := k.clientset.CoreV1().Pods(k.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=%d", recordIDLabelKey, job.ID),
	})
	if err != nil {
		return nil, errors.Wrap(err, "failed to list job pods")
	}

	if len(pods.Items) == 0 {
		return nil, ErrNotFound
	}

	newest := newestPod(pods.Items)

	stream, err := k.clientset.CoreV1().Pods(k.namespace).GetLogs(newest.Name, &corev1.PodLogOptions{
		Container: containerName, TailLines: opts.TailLines,
	}).Stream(ctx)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, ErrNotFound
		}

		err = errors.Wrapf(err, "failed to read logs of pod %s", newest.Name)

		// Kubernetes answers 400 while the container has not started yet.
		if apierrors.IsBadRequest(err) {
			return nil, logsNotReadyError{err}
		}

		return nil, err
	}

	return stream, nil
}

// logsNotReadyError is ErrLogsNotReady with the text of the Kubernetes error,
// which says what the container is waiting for.
type logsNotReadyError struct{ error }

func (logsNotReadyError) Is(target error) bool { return target == ErrLogsNotReady }

func newestPod(pods []corev1.Pod) *corev1.Pod {
	newest := &pods[0]
	for i := range pods {
		if newest.CreationTimestamp.Before(&pods[i].CreationTimestamp) {
			newest = &pods[i]
		}
	}

	return newest
}
