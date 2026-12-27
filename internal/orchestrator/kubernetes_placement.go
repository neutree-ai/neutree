package orchestrator

import (
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/util"
)

func applyEndpointPlacement(ctx *OrchestratorContext, manifests *unstructured.UnstructuredList) error {
	placement := ctx.Endpoint.Spec.Placement

	target, err := findEndpointDeployment(manifests, util.ClusterNamespace(ctx.Cluster), ctx.Endpoint.Metadata.Name)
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
		if err := restrictToSelectedNodes(&pod.Spec, placement.DeviceSelector); err != nil {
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

func restrictToSelectedNodes(podSpec *corev1.PodSpec, selectors []v1.DeviceSelector) error {
	if podSpec.Affinity == nil {
		podSpec.Affinity = &corev1.Affinity{}
	}

	if podSpec.Affinity.NodeAffinity == nil {
		podSpec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
	}

	affinity := podSpec.Affinity.NodeAffinity
	required := affinity.RequiredDuringSchedulingIgnoredDuringExecution
	terms := []corev1.NodeSelectorTerm{{}}

	if required != nil {
		terms = required.NodeSelectorTerms
	}

	var branches []corev1.NodeSelectorTerm

	// Required terms are alternatives. Restrict each one so no branch bypasses the selected nodes.
	for _, term := range terms {
		if required != nil && len(term.MatchExpressions)+len(term.MatchFields) == 0 {
			continue
		}

		for _, group := range selectors {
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

func matchesNodeName(requirements []corev1.NodeSelectorRequirement, nodeName string) bool {
	return !slices.ContainsFunc(requirements, func(field corev1.NodeSelectorRequirement) bool {
		return field.Key != "metadata.name" || len(field.Values) != 1 ||
			(field.Operator != corev1.NodeSelectorOpIn && field.Operator != corev1.NodeSelectorOpNotIn) ||
			(field.Operator == corev1.NodeSelectorOpIn) != (field.Values[0] == nodeName)
	})
}
