package jobrunner

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

func TestValidateSpec(t *testing.T) {
	images := map[string]bool{
		"busybox": true, "busybox:1.36": true, "library/busybox:latest": true,
		"registry.example.com:5000/Team/app:v1": false, // repository names are lowercase
		"registry.example.com:5000/team/app:v1": true,
		"localhost/app":                         true, "10.0.0.1:5000/a/b_c:V1.2-x": true,
		"app@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855":    true,
		"app:v1@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855": true,
		"": false, "-app": false, "a b": false, "app:v1\n": false, "app;x": false, "app:$X": false, "$X/app": false,
	}
	for image, ok := range images {
		err := ValidateSpec(&v1.JobSpec{Image: image})
		assert.Equal(t, ok, err == nil, "image %q: %v", image, err)
	}

	names := map[string]bool{
		"A": true, "_a1": true, "http_proxy": true, "HF_TOKEN": true,
		"": false, "1A": false, "A-B": false, "a.b": false, "A B": false, "A=B": false, "A\n": false, "变量": false, "A$B": false,
	}
	for name, ok := range names {
		err := ValidateSpec(&v1.JobSpec{Image: "busybox", Env: map[string]string{name: "it's $HOME\n中文"}})
		assert.Equal(t, ok, err == nil, "env name %q: %v", name, err)
	}
}

func TestSubmitValidatesTheStoredSpec(t *testing.T) {
	job := testJob()
	job.Spec.Env = map[string]string{"A-B": "1"}

	ray, svc := newTestRay(nil)
	k8s := newKubernetes(nil, testCluster(), nil)

	for _, r := range []Runner{ray, k8s} {
		_, err := r.Submit(context.Background(), job, nil)
		assert.ErrorIs(t, err, ErrInvalidInput)
	}

	svc.AssertNotCalled(t, "SubmitJob")
}
