package jobrunner

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator/mocks"
	"github.com/neutree-ai/neutree/internal/accelerator/plugin"
	"github.com/neutree-ai/neutree/internal/util"
)

func testCluster() *v1.Cluster {
	return &v1.Cluster{
		Metadata: &v1.Metadata{Name: "k8s", Workspace: "default"},
		Spec:     &v1.ClusterSpec{Type: v1.KubernetesClusterType},
	}
}

func testJob() *v1.Job {
	return &v1.Job{
		ID:       42,
		Metadata: &v1.Metadata{Name: "train", Workspace: "default"},
		Spec: &v1.JobSpec{
			Cluster: "k8s",
			Image:   "busybox:1.36",
			Command: []string{"sh", "-c", "echo ok"},
			Env:     map[string]string{"B": "2", "A": "1"},
		},
	}
}

func newTestRunner(t *testing.T, mgr *mocks.MockManager, objs ...client.Object) (*kubernetesRunner, client.Client) {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, batchv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()

	return newKubernetes(cli, testCluster(), mgr), cli
}

func getJob(t *testing.T, r *kubernetesRunner, name string) *batchv1.Job {
	t.Helper()

	obj := &batchv1.Job{}
	require.NoError(t, r.client.Get(context.Background(), client.ObjectKey{Namespace: r.namespace, Name: name}, obj))

	return obj
}

func TestSubmitSetsPlatformEnv(t *testing.T) {
	r, _ := newTestRunner(t, nil)
	job := testJob()
	job.Spec.Env["CONTROL_PLANE_ARTIFACT_URL"] = "http://user-set"

	ref, err := r.Submit(context.Background(), job, map[string]string{
		"CONTROL_PLANE_ARTIFACT_URL": "http://api:3000/api/v1/jobs/default/train/artifacts", "CONTROL_PLANE_ARTIFACT_TOKEN": "tok",
	})
	require.NoError(t, err)

	assert.Equal(t, []corev1.EnvVar{
		{Name: "A", Value: "1"}, {Name: "B", Value: "2"},
		{Name: "CONTROL_PLANE_ARTIFACT_TOKEN", Value: "tok"},
		{Name: "CONTROL_PLANE_ARTIFACT_URL", Value: "http://api:3000/api/v1/jobs/default/train/artifacts"},
	}, getJob(t, r, ref).Spec.Template.Spec.Containers[0].Env)
}

func TestSubmitRendersJob(t *testing.T) {
	r, _ := newTestRunner(t, nil)
	job := testJob()
	job.Spec.TimeoutSeconds = ptr.To(90)
	job.Spec.Resources = &v1.ResourceSpec{CPU: ptr.To("2"), Memory: ptr.To("4")}

	ref, err := r.Submit(context.Background(), job, nil)
	require.NoError(t, err)
	assert.Equal(t, "job-42", ref)

	obj := getJob(t, r, ref)
	assert.Equal(t, int32(0), *obj.Spec.BackoffLimit)
	assert.Equal(t, int64(90), *obj.Spec.ActiveDeadlineSeconds)
	assert.Equal(t, finishedTTLSeconds, *obj.Spec.TTLSecondsAfterFinished)

	pod := obj.Spec.Template
	assert.Equal(t, corev1.RestartPolicyNever, pod.Spec.RestartPolicy)
	assert.Equal(t, "job", pod.Labels["app"])
	assert.Equal(t, "train", pod.Labels[jobLabelKey])
	assert.Equal(t, "default", pod.Labels["workspace"])
	assert.NotEqual(t, "inference", pod.Labels["app"])
	assert.Equal(t, "image-pull-secret", pod.Spec.ImagePullSecrets[0].Name)

	c := pod.Spec.Containers[0]
	assert.Equal(t, "busybox:1.36", c.Image)
	assert.Equal(t, []string{"sh", "-c", "echo ok"}, c.Command)
	assert.Equal(t, corev1.TerminationMessageFallbackToLogsOnError, c.TerminationMessagePolicy)
	assert.Equal(t, []corev1.EnvVar{{Name: "A", Value: "1"}, {Name: "B", Value: "2"}}, c.Env)
	assert.Equal(t, "2", c.Resources.Requests.Cpu().String())
	assert.Equal(t, "4Gi", c.Resources.Limits.Memory().String())
}

func TestSubmitNoTimeoutAndIdempotent(t *testing.T) {
	r, _ := newTestRunner(t, nil)

	_, err := r.Submit(context.Background(), testJob(), nil)
	require.NoError(t, err)
	_, err = r.Submit(context.Background(), testJob(), nil)
	require.NoError(t, err)

	assert.Nil(t, getJob(t, r, "job-42").Spec.ActiveDeadlineSeconds)
}

func TestSubmitGPUResources(t *testing.T) {
	mgr := &mocks.MockManager{}
	mgr.On("GetConverter", string(v1.AcceleratorTypeNVIDIAGPU)).Return(plugin.NewGPUConverter(), true)

	r, _ := newTestRunner(t, mgr)
	job := testJob()
	job.Spec.Resources = &v1.ResourceSpec{
		GPU:         ptr.To("1"),
		Accelerator: map[string]string{v1.AcceleratorTypeKey: string(v1.AcceleratorTypeNVIDIAGPU), v1.AcceleratorProductKey: "L40S"},
	}

	_, err := r.Submit(context.Background(), job, nil)
	require.NoError(t, err)

	obj := getJob(t, r, "job-42")
	gpu := obj.Spec.Template.Spec.Containers[0].Resources.Limits["nvidia.com/gpu"]
	assert.Equal(t, "1", gpu.String())
	assert.Equal(t, "L40S", obj.Spec.Template.Spec.NodeSelector["nvidia.com/gpu.product"])
}

func TestSubmitInvalidResources(t *testing.T) {
	mgr := &mocks.MockManager{}
	mgr.On("GetConverter", mock.Anything).Return(nil, false)

	r, _ := newTestRunner(t, mgr)
	job := testJob()
	job.Spec.Resources = &v1.ResourceSpec{Accelerator: map[string]string{v1.AcceleratorTypeKey: "unknown"}}

	_, err := r.Submit(context.Background(), job, nil)
	assert.ErrorIs(t, err, ErrInvalidInput)
}

func TestNewRejectsUnknownClusterType(t *testing.T) {
	c := testCluster()
	c.Spec.Type = "unknown"

	_, err := New(c, nil)
	assert.ErrorIs(t, err, ErrInvalidInput)
}

func condition(t batchv1.JobConditionType, reason, msg string, at time.Time) batchv1.JobCondition {
	return batchv1.JobCondition{Type: t, Status: corev1.ConditionTrue, Reason: reason, Message: msg,
		LastTransitionTime: metav1.NewTime(at)}
}

func k8sPod(phase corev1.PodPhase, cs ...corev1.ContainerStatus) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "job-42-abcde", Namespace: "ns", Labels: map[string]string{"job-name": "job-42"}},
		Status:     corev1.PodStatus{Phase: phase, ContainerStatuses: cs},
	}
}

func TestGetStatusMapping(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	started := metav1.NewTime(now.Add(-time.Minute))
	done := metav1.NewTime(now)

	tests := []struct {
		name   string
		status batchv1.JobStatus
		pod    *corev1.Pod
		check  func(t *testing.T, st *Status)
	}{
		{
			name:   "no pod yet",
			status: batchv1.JobStatus{},
			check: func(t *testing.T, st *Status) {
				assert.Equal(t, v1.JobPhasePENDING, st.Phase)
				assert.Empty(t, st.ErrorMessage)
			},
		},
		{
			name: "image pull backoff",
			pod: k8sPod(corev1.PodPending, corev1.ContainerStatus{
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "pull denied"}}}),
			check: func(t *testing.T, st *Status) {
				assert.Equal(t, v1.JobPhasePENDING, st.Phase)
				assert.Contains(t, st.ErrorMessage, "ImagePullBackOff")
				assert.Contains(t, st.ErrorMessage, "pull denied")
			},
		},
		{
			name: "container creating is not an error",
			pod: k8sPod(corev1.PodPending, corev1.ContainerStatus{
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}}),
			check: func(t *testing.T, st *Status) {
				assert.Equal(t, v1.JobPhasePENDING, st.Phase)
				assert.Empty(t, st.ErrorMessage)
			},
		},
		{
			name: "unschedulable",
			pod: func() *corev1.Pod {
				p := k8sPod(corev1.PodPending)
				p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
					Reason: "Unschedulable", Message: "0/1 nodes are available"}}

				return p
			}(),
			check: func(t *testing.T, st *Status) {
				assert.Equal(t, v1.JobPhasePENDING, st.Phase)
				assert.Contains(t, st.ErrorMessage, "0/1 nodes are available")
			},
		},
		{
			name: "running",
			pod: k8sPod(corev1.PodRunning, corev1.ContainerStatus{
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: started}}}),
			check: func(t *testing.T, st *Status) {
				assert.Equal(t, v1.JobPhaseRUNNING, st.Phase)
				assert.Equal(t, "2026-11-28T09:59:00Z", st.StartTime)
			},
		},
		{
			name: "complete",
			status: batchv1.JobStatus{StartTime: &started, CompletionTime: &done,
				Conditions: []batchv1.JobCondition{condition(batchv1.JobComplete, "", "", now)}},
			check: func(t *testing.T, st *Status) {
				assert.Equal(t, v1.JobPhaseSUCCEEDED, st.Phase)
				require.NotNil(t, st.ExitCode)
				assert.Equal(t, 0, *st.ExitCode)
				assert.Equal(t, "2026-11-28T10:00:00Z", st.CompletionTime)
			},
		},
		{
			name: "timeout",
			status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
				condition(batchv1.JobFailed, batchv1.JobReasonDeadlineExceeded, "Job was active longer than specified deadline", now)}},
			pod: k8sPod(corev1.PodFailed, corev1.ContainerStatus{
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137}}}),
			check: func(t *testing.T, st *Status) {
				assert.Equal(t, v1.JobPhaseFAILED, st.Phase)
				assert.Equal(t, v1.JobReasonTimeout, st.Reason)
				assert.Nil(t, st.ExitCode)
			},
		},
		{
			name: "non-zero exit",
			status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
				condition(batchv1.JobFailed, "BackoffLimitExceeded", "Job has reached the specified backoff limit", now)}},
			pod: k8sPod(corev1.PodFailed, corev1.ContainerStatus{
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 3, Reason: "Error", Message: "boom\n"}}}),
			check: func(t *testing.T, st *Status) {
				assert.Equal(t, v1.JobPhaseFAILED, st.Phase)
				assert.Equal(t, v1.JobReasonExitCode, st.Reason)
				require.NotNil(t, st.ExitCode)
				assert.Equal(t, 3, *st.ExitCode)
				assert.Equal(t, "boom", st.ErrorMessage)
			},
		},
		{
			name: "non-zero exit keeps the last log line",
			status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
				condition(batchv1.JobFailed, "BackoffLimitExceeded", "Job has reached the specified backoff limit", now)}},
			pod: k8sPod(corev1.PodFailed, corev1.ContainerStatus{
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 11, Reason: "Error", Message: "step 1\nendpoint unreachable\n\n"}}}),
			check: func(t *testing.T, st *Status) {
				assert.Equal(t, "endpoint unreachable", st.ErrorMessage)
			},
		},
		{
			name: "failed and pod gone",
			status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
				condition(batchv1.JobFailed, "BackoffLimitExceeded", "Job has reached the specified backoff limit", now)}},
			check: func(t *testing.T, st *Status) {
				assert.Equal(t, v1.JobPhaseFAILED, st.Phase)
				assert.Equal(t, v1.JobReasonRuntimeSetup, st.Reason)
				assert.Contains(t, st.ErrorMessage, "BackoffLimitExceeded")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r0, _ := newTestRunner(t, nil)
			obj := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "job-42", Namespace: r0.namespace}, Status: tt.status}
			objs := []client.Object{obj}

			if tt.pod != nil {
				tt.pod.Namespace = r0.namespace
				objs = append(objs, tt.pod)
			}

			r, _ := newTestRunner(t, nil, objs...)

			// Past its timeout: Kubernetes enforces it, so the runner never asks for a stop.
			job := testJob()
			job.Spec.TimeoutSeconds = ptr.To(10)
			job.Status = &v1.JobStatus{StartTime: "2026-11-28T09:59:00Z"}

			st, err := r.GetStatus(context.Background(), job)
			require.NoError(t, err)
			assert.False(t, st.DeadlineExceeded)
			tt.check(t, st)
		})
	}
}

func TestGetStatusNotFound(t *testing.T) {
	r, _ := newTestRunner(t, nil)

	_, err := r.GetStatus(context.Background(), testJob())
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestStopAndCleanupAreIdempotent(t *testing.T) {
	r, cli := newTestRunner(t, nil)
	_, err := r.Submit(context.Background(), testJob(), nil)
	require.NoError(t, err)

	require.NoError(t, r.Stop(context.Background(), testJob()))

	err = cli.Get(context.Background(), client.ObjectKey{Namespace: r.namespace, Name: "job-42"}, &batchv1.Job{})
	assert.True(t, apierrors.IsNotFound(err))

	assert.NoError(t, r.Stop(context.Background(), testJob()))
	assert.NoError(t, r.Cleanup(context.Background(), testJob()))
}

func TestStopWaitsForThePods(t *testing.T) {
	for name, tt := range map[string]struct {
		phase    corev1.PodPhase
		job      string
		graceEnd time.Duration // relative to now; 0 means the pod is not being deleted
		want     error
	}{
		"running":                  {corev1.PodRunning, "job-42", 0, ErrStopping},
		"terminating":              {corev1.PodRunning, "job-42", 30 * time.Second, ErrStopping},
		"grace period just over":   {corev1.PodRunning, "job-42", -30 * time.Second, ErrStopping},
		"on a lost node":           {corev1.PodRunning, "job-42", -61 * time.Second, nil},
		"succeeded":                {corev1.PodSucceeded, "job-42", 0, nil},
		"failed while terminating": {corev1.PodFailed, "job-42", 30 * time.Second, nil},
		"pod of another job":       {corev1.PodRunning, "job-43", 0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "p", Namespace: util.ClusterNamespace(testCluster()), Labels: map[string]string{"job-name": tt.job},
				},
				Status: corev1.PodStatus{Phase: tt.phase},
			}

			if tt.graceEnd != 0 {
				pod.DeletionTimestamp = &metav1.Time{Time: time.Now().Add(tt.graceEnd)}
				pod.Finalizers = []string{"test/keep"} // the fake client refuses a deleted pod without one
			}

			r, cli := newTestRunner(t, nil, pod)
			ref, err := r.Submit(context.Background(), testJob(), nil)
			require.NoError(t, err)

			// The second call finds the Job gone and still looks at the pods.
			for range 2 {
				assert.ErrorIs(t, r.Stop(context.Background(), testJob()), tt.want)
			}

			err = cli.Get(context.Background(), client.ObjectKey{Namespace: r.namespace, Name: ref}, &batchv1.Job{})
			assert.True(t, apierrors.IsNotFound(err))
			assert.NoError(t, r.Cleanup(context.Background(), testJob()), "cleanup does not wait")
		})
	}
}

func jobPod(name string, created time.Time, recordID string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: "ns", CreationTimestamp: metav1.NewTime(created),
		Labels: map[string]string{recordIDLabelKey: recordID},
	}}
}

func TestLogsReadsNewestPod(t *testing.T) {
	now := time.Now()
	cs := k8sfake.NewSimpleClientset(
		jobPod("job-42-old", now.Add(-time.Minute), "42"),
		jobPod("job-42-new", now, "42"),
		jobPod("job-7", now.Add(time.Minute), "7"),
	)
	r := &kubernetesRunner{clientset: cs, namespace: "ns"}

	rc, err := r.Logs(context.Background(), testJob(), LogOptions{TailLines: ptr.To(int64(5))})
	require.NoError(t, err)
	defer rc.Close()

	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	assert.Equal(t, "fake logs", string(got))

	var opts *corev1.PodLogOptions

	for _, a := range cs.Actions() {
		if ga, ok := a.(k8stesting.GenericAction); ok && a.GetSubresource() == "log" {
			opts, _ = ga.GetValue().(*corev1.PodLogOptions)
		}
	}

	require.NotNil(t, opts)
	assert.Equal(t, "job", opts.Container)
	assert.Equal(t, int64(5), *opts.TailLines)
}

func TestNewestPod(t *testing.T) {
	now := time.Now()
	pods := []corev1.Pod{*jobPod("a", now.Add(-time.Minute), "42"), *jobPod("b", now, "42"), *jobPod("c", now.Add(-time.Hour), "42")}

	assert.Equal(t, "b", newestPod(pods).Name)
}

func TestLogsNoPod(t *testing.T) {
	cs := k8sfake.NewSimpleClientset(jobPod("job-7", time.Now(), "7"))
	r := &kubernetesRunner{clientset: cs, namespace: "ns"}

	_, err := r.Logs(context.Background(), testJob(), LogOptions{})
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestLogsNotReady(t *testing.T) {
	r := &kubernetesRunner{namespace: "ns", clientset: k8sClientset(t, http.StatusBadRequest)}

	_, err := r.Logs(context.Background(), testJob(), LogOptions{})
	require.ErrorIs(t, err, ErrLogsNotReady)
	assert.EqualError(t, err, `failed to read logs of pod job-42-a: container "job" is waiting to start`)
}

// k8sClientset talks to an API server with one pod, whose logs fail with code.
// The fake clientset cannot make GetLogs fail.
func k8sClientset(t *testing.T, code int) kubernetes.Interface {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if !strings.HasSuffix(req.URL.Path, "/log") {
			_ = json.NewEncoder(w).Encode(corev1.PodList{
				TypeMeta: metav1.TypeMeta{Kind: "PodList", APIVersion: "v1"},
				Items:    []corev1.Pod{*jobPod("job-42-a", time.Now(), "42")},
			})

			return
		}

		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(metav1.Status{
			TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
			Status:   metav1.StatusFailure, Code: int32(code), Reason: metav1.StatusReasonBadRequest,
			Message: `container "job" is waiting to start`,
		})
	}))
	t.Cleanup(srv.Close)

	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	require.NoError(t, err)

	return cs
}
