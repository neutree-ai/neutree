package orchestrator

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator/resourceparser"
	"github.com/neutree-ai/neutree/internal/cluster/component/hami"
	"github.com/neutree-ai/neutree/internal/deploy"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

const managedDeviceLabelValue = "true"

func needsPlacementHashRefresh(ctx *OrchestratorContext, existing *appsv1.Deployment, changed int, hash string) bool {
	previous := existing.Annotations[annEndpointSpecHash]
	if existing.Name == "" || previous == hash {
		return false
	}

	return ctx.Endpoint.Spec.Placement != nil || (changed == 0 && previous != "" && ownsInferenceDeployment(existing.Labels, ctx))
}

func inferenceDeploymentLabels(ctx *OrchestratorContext) map[string]string {
	return map[string]string{
		"endpoint":                         ctx.Endpoint.Metadata.Name,
		v1.NeutreeClusterLabelKey:          ctx.Cluster.Metadata.Name,
		v1.NeutreeClusterWorkspaceLabelKey: ctx.Cluster.Metadata.Workspace,
		v1.LabelManagedBy:                  v1.LabelManagedByValue,
	}
}

func ownsInferenceDeployment(values map[string]string, ctx *OrchestratorContext) bool {
	return labels.SelectorFromSet(inferenceDeploymentLabels(ctx)).Matches(labels.Set(values))
}

func refreshPlacementHash(ctx *OrchestratorContext, objects *unstructured.UnstructuredList, hash, version string) error {
	target, err := inferenceDeployment(objects, util.ClusterNamespace(ctx.Cluster), ctx.Endpoint.Metadata.Name)
	if err != nil {
		return err
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(target.GroupVersionKind())

	if err := ctx.ctrClient.Get(context.Background(), client.ObjectKeyFromObject(target), live); err != nil {
		return fmt.Errorf("read deployment to confirm placement: %w", err)
	}

	if !ownsInferenceDeployment(live.GetLabels(), ctx) {
		return fmt.Errorf("deployment %s is not owned by this endpoint", live.GetName())
	}

	annotations := live.GetAnnotations()
	if annotations[annEndpointSpecHash] == hash {
		return nil
	}

	drifted, err := deploy.SpecDrifted(target, live)
	if err != nil {
		return err
	}

	if drifted {
		return fmt.Errorf("deployment %s has not converged to the desired placement", live.GetName())
	}

	patch := client.MergeFromWithOptions(live.DeepCopy(), client.MergeFromWithOptimisticLock{})

	if annotations == nil {
		annotations = make(map[string]string)
	}

	annotations[annEndpointSpecHash] = hash
	annotations[annNeutreeVersion] = version
	live.SetAnnotations(annotations)

	return ctx.ctrClient.Patch(context.Background(), live, patch)
}

func (k *kubernetesOrchestrator) applyPlacement(ctx *OrchestratorContext, objects *unstructured.UnstructuredList, checkScheduling bool) error {
	spec := ctx.Endpoint.Spec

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

	for key, value := range spec.Placement.NodeSelector {
		if current, exists := pod.Spec.NodeSelector[key]; exists && current != value {
			return fmt.Errorf("node selector %q conflicts with template", key)
		}

		pod.Spec.NodeSelector[key] = value
	}

	if len(spec.Placement.DeviceSelector) > 0 {
		if err := k.applyDevicePool(ctx, &pod, checkScheduling); err != nil {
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
	} else if err := checkPlacementLabels(ctx.ctrClient, &pod.Spec, ctx.Cluster, checkScheduling); err != nil {
		return err
	}

	if err := unstructured.SetNestedStringMap(template, pod.Spec.NodeSelector, "spec", "nodeSelector"); err != nil {
		return err
	}

	return unstructured.SetNestedMap(target.Object, template, "spec", "template")
}

func (k *kubernetesOrchestrator) devicePlacement(ctx *OrchestratorContext, groups []v1.DeviceSelector) (accelerator.DevicePlacement, error) {
	resources := ctx.Endpoint.Spec.Resources
	if k.acceleratorMgr == nil || resources == nil {
		return accelerator.DevicePlacement{}, fmt.Errorf("device selection requires an accelerator plugin")
	}

	converter, found := k.acceleratorMgr.GetConverter(resources.GetAcceleratorType())
	if !found {
		return accelerator.DevicePlacement{}, fmt.Errorf("no accelerator plugin for %s", resources.GetAcceleratorType())
	}

	return accelerator.ResolveDevicePlacement(converter, accelerator.ConvertInput{
		Endpoint: ctx.Endpoint, Cluster: ctx.Cluster, Spec: resources,
	}, groups)
}

func (k *kubernetesOrchestrator) applyDevicePool(ctx *OrchestratorContext, pod *corev1.PodTemplateSpec, checkScheduling bool) error {
	spec := ctx.Endpoint.Spec

	policy, err := k.devicePlacement(ctx, spec.Placement.DeviceSelector)
	if err != nil {
		return err
	}

	scheduler := hami.SchedulerName

	if configured, exists := ctx.Cluster.Spec.AcceleratorVirtualization.ConfigPatch["schedulerName"]; exists {
		value, valid := configured.(string)
		if !valid || value == "" {
			return fmt.Errorf("invalid HAMi scheduler name")
		}

		scheduler = value
	}

	if pod.Spec.SchedulerName != "" && pod.Spec.SchedulerName != scheduler {
		return fmt.Errorf("scheduler %q conflicts with %q", pod.Spec.SchedulerName, scheduler)
	}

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

	groups, err := effectiveDevicePool(ctx.ctrClient, pod, spec.Placement.DeviceSelector, policy)
	if err != nil {
		return err
	}

	if err := spec.ValidateDevicePool(ctx.Cluster, groups, checkScheduling); err != nil {
		return fmt.Errorf("after applying template and node constraints: %w", err)
	}

	effective, err := k.devicePlacement(ctx, groups)
	if err != nil {
		return err
	}

	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}

	pod.Annotations[effective.AllowKey] = effective.AllowedIDs
	pod.Annotations[resourceparser.PlacementContainerAnnotation] = container.Name

	return nil
}

func checkPlacementLabels(reader client.Reader, spec *corev1.PodSpec, cluster *v1.Cluster, checkScheduling bool) error {
	var nodes corev1.NodeList
	if err := reader.List(context.Background(), &nodes, client.MatchingLabels(spec.NodeSelector)); err != nil {
		return fmt.Errorf("list placement nodes: %w", err)
	}

	for index := range nodes.Items {
		if checkScheduling && (nodes.Items[index].Spec.Unschedulable || cluster.NodePolicy(nodes.Items[index].Name).Disable) {
			continue
		}

		if len(matchingNodeTerms(spec, &nodes.Items[index])) > 0 {
			return nil
		}
	}

	return fmt.Errorf("no node matches the requested labels, required affinity and scheduling restrictions")
}

func effectiveDevicePool(reader client.Reader, pod *corev1.PodTemplateSpec,
	requested []v1.DeviceSelector, policy accelerator.DevicePlacement,
) ([]v1.DeviceSelector, error) {
	var groups []v1.DeviceSelector
	var branches []corev1.NodeSelectorTerm

	for _, group := range requested {
		var node corev1.Node
		if err := reader.Get(context.Background(), client.ObjectKey{Name: group.Node}, &node); err != nil {
			return nil, fmt.Errorf("read placement node %s: %w", group.Node, err)
		}

		if node.Labels[policy.ScopeLabel] != managedDeviceLabelValue {
			return nil, fmt.Errorf("node %s is outside HAMi scope", group.Node)
		}

		if !labels.SelectorFromSet(pod.Spec.NodeSelector).Matches(labels.Set(node.Labels)) {
			continue
		}

		terms := matchingNodeTerms(&pod.Spec, &node)
		if len(terms) == 0 {
			continue
		}

		ids, err := policy.EligibleIDs(&node, pod.Annotations, group.IDs)
		if err != nil {
			return nil, err
		}

		if len(ids) == 0 {
			continue
		}

		groups = append(groups, v1.DeviceSelector{Node: group.Node, IDs: ids})
		branches = append(branches, terms...)
	}

	if len(groups) == 0 {
		return nil, fmt.Errorf("no selected device matches the node and template constraints")
	}

	if pod.Spec.Affinity == nil {
		pod.Spec.Affinity = &corev1.Affinity{}
	}

	if pod.Spec.Affinity.NodeAffinity == nil {
		pod.Spec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
	}

	pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{NodeSelectorTerms: branches}

	return groups, nil
}

func matchingNodeTerms(spec *corev1.PodSpec, node *corev1.Node) []corev1.NodeSelectorTerm {
	var required *corev1.NodeSelector
	if spec.Affinity != nil && spec.Affinity.NodeAffinity != nil {
		required = spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	}

	terms := []corev1.NodeSelectorTerm{{}}
	if required != nil {
		terms = required.NodeSelectorTerms
	}

	var result []corev1.NodeSelectorTerm

	for _, term := range terms {
		if required != nil && len(term.MatchExpressions)+len(term.MatchFields) == 0 {
			continue
		}

		if !matchesNodeRequirements(term.MatchExpressions, node.Labels) || !matchesNodeName(term.MatchFields, node.Name) {
			continue
		}

		term.MatchFields = []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node.Name}}}
		result = append(result, term)
	}

	return result
}

func matchesNodeName(fields []corev1.NodeSelectorRequirement, name string) bool {
	for _, field := range fields {
		if field.Key != "metadata.name" || len(field.Values) != 1 ||
			(field.Operator != corev1.NodeSelectorOpIn && field.Operator != corev1.NodeSelectorOpNotIn) ||
			(field.Operator == corev1.NodeSelectorOpIn) != (field.Values[0] == name) {
			return false
		}
	}

	return true
}

func matchesNodeRequirements(requirements []corev1.NodeSelectorRequirement, values map[string]string) bool {
	operators := map[corev1.NodeSelectorOperator]selection.Operator{
		corev1.NodeSelectorOpIn: selection.In, corev1.NodeSelectorOpNotIn: selection.NotIn,
		corev1.NodeSelectorOpExists: selection.Exists, corev1.NodeSelectorOpDoesNotExist: selection.DoesNotExist,
		corev1.NodeSelectorOpGt: selection.GreaterThan, corev1.NodeSelectorOpLt: selection.LessThan,
	}

	for _, requirement := range requirements {
		filter, err := labels.NewRequirement(requirement.Key, operators[requirement.Operator], requirement.Values)
		if err != nil || !filter.Matches(labels.Set(values)) {
			return false
		}
	}

	return true
}
