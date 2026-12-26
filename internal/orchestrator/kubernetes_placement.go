package orchestrator

import (
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/cluster/component/hami"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

func (k *kubernetesOrchestrator) applyPlacement(ctx *OrchestratorContext, objects *unstructured.UnstructuredList) error {
	placement := ctx.Endpoint.Spec.Placement

	target, err := inferenceDeployment(objects, util.ClusterNamespace(ctx.Cluster), ctx.Endpoint.Metadata.Name)
	if err != nil {
		return err
	}

	template, found, err := unstructured.NestedMap(target.Object, "spec", "template")
	if err != nil || !found {
		return fmt.Errorf("invalid pod template in deployment %s", target.GetName())
	}

	var pod corev1.PodTemplateSpec
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(template, &pod); err != nil {
		return fmt.Errorf("decode inference pod template: %w", err)
	}

	if pod.Spec.NodeName != "" {
		return fmt.Errorf("placement cannot bypass scheduling through nodeName")
	}

	if pod.Spec.NodeSelector == nil {
		pod.Spec.NodeSelector = map[string]string{}
	}

	for key, value := range placement.NodeSelector {
		if current, exists := pod.Spec.NodeSelector[key]; exists && current != value {
			return fmt.Errorf("node selector %q conflicts with template", key)
		}

		pod.Spec.NodeSelector[key] = value
	}

	if len(placement.DeviceSelector) > 0 {
		if err := k.applyDevicePool(ctx, &pod); err != nil {
			return err
		}

		if err := unstructured.SetNestedStringMap(template, pod.Annotations, "metadata", "annotations"); err != nil {
			return err
		}

		if err := unstructured.SetNestedField(template, pod.Spec.SchedulerName, "spec", "schedulerName"); err != nil {
			return err
		}

		required, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution)
		if err != nil {
			return err
		}

		if err := unstructured.SetNestedMap(template, required, "spec", "affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution"); err != nil {
			return err
		}
	}

	if err := unstructured.SetNestedStringMap(template, pod.Spec.NodeSelector, "spec", "nodeSelector"); err != nil {
		return err
	}

	return unstructured.SetNestedMap(target.Object, template, "spec", "template")
}

func (k *kubernetesOrchestrator) applyDevicePool(ctx *OrchestratorContext, pod *corev1.PodTemplateSpec) error {
	spec := ctx.Endpoint.Spec
	groups := spec.Placement.DeviceSelector

	converter, found := k.acceleratorMgr.GetConverter(spec.Resources.GetAcceleratorType())
	if !found {
		return fmt.Errorf("no accelerator plugin for %s", spec.Resources.GetAcceleratorType())
	}

	policy, err := accelerator.ResolveDevicePlacement(converter, accelerator.ConvertInput{
		Endpoint: ctx.Endpoint, Cluster: ctx.Cluster, Spec: spec.Resources,
	}, groups)
	if err != nil {
		return err
	}

	scheduler, err := hami.EffectiveSchedulerName(ctx.Cluster.Spec.AcceleratorVirtualization)
	if err != nil {
		return err
	}

	if pod.Spec.SchedulerName != "" && pod.Spec.SchedulerName != scheduler {
		return fmt.Errorf("scheduler %q conflicts with %q", pod.Spec.SchedulerName, scheduler)
	}

	const managedDeviceLabelValue = "true"

	if current, exists := pod.Spec.NodeSelector[policy.ScopeLabel]; exists && current != managedDeviceLabelValue {
		return fmt.Errorf("node selector %q conflicts with HAMi scope", policy.ScopeLabel)
	}

	container := engineContainer(pod.Spec.Containers, ctx.Engine.Metadata.Name)
	if container == nil {
		return fmt.Errorf("missing inference container %q", ctx.Engine.Metadata.Name)
	}

	limit, found := container.Resources.Limits[policy.Resource]
	if !found || limit.CmpInt64(int64(spec.Resources.GetGPUCount())) != 0 {
		return fmt.Errorf("inference container must request %v units of %s", spec.Resources.GetGPUCount(), policy.Resource)
	}

	if request, exists := container.Resources.Requests[policy.Resource]; exists && request.Cmp(limit) != 0 {
		return fmt.Errorf("inconsistent request and limit for %s", policy.Resource)
	}

	pod.Spec.SchedulerName = scheduler
	pod.Spec.NodeSelector[policy.ScopeLabel] = managedDeviceLabelValue

	if err := policy.ApplyAnnotations(pod); err != nil {
		return err
	}

	return restrictDeviceNodes(&pod.Spec, groups)
}

func restrictDeviceNodes(spec *corev1.PodSpec, groups []v1.DeviceSelector) error {
	if spec.Affinity == nil {
		spec.Affinity = &corev1.Affinity{}
	}

	if spec.Affinity.NodeAffinity == nil {
		spec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
	}

	affinity := spec.Affinity.NodeAffinity
	required := affinity.RequiredDuringSchedulingIgnoredDuringExecution
	terms := []corev1.NodeSelectorTerm{{}}

	if required != nil {
		terms = required.NodeSelectorTerms
	}

	var branches []corev1.NodeSelectorTerm

	for _, term := range terms {
		if required != nil && len(term.MatchExpressions)+len(term.MatchFields) == 0 {
			continue
		}

		for _, group := range groups {
			if !matchesNodeName(term.MatchFields, group.Node) {
				continue
			}

			branches = append(branches, corev1.NodeSelectorTerm{
				MatchExpressions: term.MatchExpressions,
				MatchFields: []corev1.NodeSelectorRequirement{{
					Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{group.Node},
				}},
			})
		}
	}

	if len(branches) == 0 {
		return fmt.Errorf("device nodes conflict with required node affinity")
	}

	affinity.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{NodeSelectorTerms: branches}

	return nil
}

func matchesNodeName(fields []corev1.NodeSelectorRequirement, name string) bool {
	return !slices.ContainsFunc(fields, func(field corev1.NodeSelectorRequirement) bool {
		return field.Key != "metadata.name" || len(field.Values) != 1 ||
			(field.Operator != corev1.NodeSelectorOpIn && field.Operator != corev1.NodeSelectorOpNotIn) ||
			(field.Operator == corev1.NodeSelectorOpIn) != (field.Values[0] == name)
	})
}
