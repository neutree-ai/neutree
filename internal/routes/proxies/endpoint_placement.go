package proxies

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"

	internalaccelerator "github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

func normalizePlacementRequest(request *http.Request, input *endpointValidationInput) error {
	spec := input.Patch.Spec
	if err := spec.NormalizePlacement(); err != nil {
		return err
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(input.RawPayload["spec"], &fields); err != nil {
		return err
	}

	placement, err := json.Marshal(spec.Placement)
	if err != nil {
		return err
	}

	fields["placement"] = placement

	input.RawPayload["spec"], err = json.Marshal(fields)
	if err != nil {
		return err
	}

	input.Body, err = json.Marshal(input.RawPayload)
	if err != nil {
		return err
	}

	request.Body = io.NopCloser(bytes.NewReader(input.Body))
	request.ContentLength = int64(len(input.Body))
	request.Header.Set("Content-Length", strconv.Itoa(len(input.Body)))

	return nil
}

func validateEndpointPlacement(store endpointTargetReader, input *endpointValidationInput, manager internalaccelerator.CapabilityManager) *validationError {
	spec := input.New.Spec
	if input.Current != nil && input.Current.Spec != nil && endpointReplicaCount(spec) == 0 {
		previous := *input.Current.Spec
		previous.Replicas = spec.Replicas

		if reflect.DeepEqual(&previous, spec) {
			return nil
		}
	}

	cluster, lookupErr := resolveEndpointCluster(store, input.New)
	if lookupErr != nil {
		return lookupErr
	}

	if err := spec.ValidatePlacement(cluster); err != nil {
		return invalidEndpointPayloadError(err)
	}

	if len(spec.Placement.DeviceSelector) == 0 {
		return nil
	}

	if endpointReplicaCount(spec) == 0 {
		active := *input.New
		candidate := *spec
		candidate.Replicas.Num = nil
		active.Spec = &candidate

		if validationErr := validateEndpointResourceShape(store, &active); validationErr != nil {
			return validationErr
		}
	}

	resource := spec.Resources.GetAcceleratorType()

	rule, supported := manager.GetCapabilities()[resource][accelerator.FeatureDevicePlacement]
	if !supported {
		return invalidEndpointPayloadError(fmt.Errorf("spec.placement.device_selector: %s does not support device selection", resource))
	}

	if !rule.Supports(cluster) {
		return invalidEndpointPayloadError(fmt.Errorf("spec.placement.device_selector: %s requires cluster version >= %s with virtualization",
			resource, rule.MinClusterVersion))
	}

	converter, _ := manager.GetConverter(resource)
	conversion := accelerator.ConvertInput{Cluster: cluster, Endpoint: input.New, Spec: spec.Resources}

	if _, err := accelerator.ResolveDevicePlacement(converter, conversion, spec.Placement.DeviceSelector); err != nil {
		return invalidEndpointPayloadError(fmt.Errorf("spec.placement.device_selector: %w", err))
	}

	return nil
}
