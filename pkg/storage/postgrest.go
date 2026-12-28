package storage

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/pkg/errors"
	postgrest "github.com/supabase-community/postgrest-go"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/scheme"
)

// explicitly check that postgrestStorage implements the interfaces
var _ Storage = (*postgrestStorage)(nil)

type postgrestStorage struct {
	postgrestClient *postgrest.Client
}

func (s *postgrestStorage) genericList(table string, response interface{}, option ListOption) error {
	builder := s.postgrestClient.From(table).Select("*", "", false)
	applyListOption(builder, option)

	responseContent, _, err := builder.Execute()
	if err != nil {
		return err
	}

	return parseResponse(response, responseContent)
}

// GenericQuery performs a generic query on any table with custom select fields
func (s *postgrestStorage) GenericQuery(table string, selectFields string, filters []Filter, result interface{}) error {
	builder := s.postgrestClient.From(table).Select(selectFields, "", false)

	// Apply filters
	for _, filter := range filters {
		builder.Filter(filter.Column, filter.Operator, filter.Value)
	}

	responseContent, _, err := builder.Execute()
	if err != nil {
		return err
	}

	return parseResponse(result, responseContent)
}

func (s *postgrestStorage) Count(table string, filters []Filter) (int, error) {
	type CountResult struct {
		Count int `json:"count"`
	}

	var results []CountResult

	err := s.GenericQuery(table, "count", filters, &results)
	if err != nil {
		return 0, err
	}

	if len(results) == 0 {
		return 0, nil
	}

	return results[0].Count, nil
}

func (s *postgrestStorage) ListImageRegistry(option ListOption) ([]v1.ImageRegistry, error) {
	var response []v1.ImageRegistry
	err := s.genericList(IMAGE_REGISTRY_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) CreateImageRegistry(data *v1.ImageRegistry) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(IMAGE_REGISTRY_TABLE).Insert(data, true, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteImageRegistry(id string) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(IMAGE_REGISTRY_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateImageRegistry(id string, data *v1.ImageRegistry) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(IMAGE_REGISTRY_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) GetImageRegistry(id string) (*v1.ImageRegistry, error) {
	var (
		response []v1.ImageRegistry
		err      error
	)

	responseContent, _, err := s.postgrestClient.From(IMAGE_REGISTRY_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) ListLogSink(option ListOption) ([]v1.LogSink, error) {
	var response []v1.LogSink
	err := s.genericList(LOG_SINK_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) CreateLogSink(data *v1.LogSink) error {
	if _, _, err := s.postgrestClient.From(LOG_SINK_TABLE).Insert(data, true, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteLogSink(id string) error {
	if _, _, err := s.postgrestClient.From(LOG_SINK_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateLogSink(id string, data *v1.LogSink) error {
	if _, _, err := s.postgrestClient.From(LOG_SINK_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) GetLogSink(id string) (*v1.LogSink, error) {
	var response []v1.LogSink

	responseContent, _, err := s.postgrestClient.From(LOG_SINK_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) DeleteAlertReceiver(id string) error {
	if _, _, err := s.postgrestClient.From(ALERT_RECEIVER_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateAlertReceiver(id string, data *v1.AlertReceiver) error {
	if _, _, err := s.postgrestClient.From(ALERT_RECEIVER_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) ListJob(option ListOption) ([]v1.Job, error) {
	var response []v1.Job
	err := s.genericList(JOB_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) CreateJob(data *v1.Job) error {
	if _, _, err := s.postgrestClient.From(JOB_TABLE).Insert(data, true, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteJob(id string) error {
	if _, _, err := s.postgrestClient.From(JOB_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateJob(id string, data *v1.Job) error {
	if _, _, err := s.postgrestClient.From(JOB_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) GetJob(id string) (*v1.Job, error) {
	var response []v1.Job

	responseContent, _, err := s.postgrestClient.From(JOB_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) ListDataset(option ListOption) ([]v1.Dataset, error) {
	var response []v1.Dataset
	err := s.genericList(DATASET_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) CreateDataset(data *v1.Dataset) error {
	if _, _, err := s.postgrestClient.From(DATASET_TABLE).Insert(data, true, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteDataset(id string) error {
	if _, _, err := s.postgrestClient.From(DATASET_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateDataset(id string, data *v1.Dataset) error {
	if _, _, err := s.postgrestClient.From(DATASET_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) GetDataset(id string) (*v1.Dataset, error) {
	var response []v1.Dataset

	responseContent, _, err := s.postgrestClient.From(DATASET_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) ListBenchmark(option ListOption) ([]v1.Benchmark, error) {
	var response []v1.Benchmark
	err := s.genericList(BENCHMARK_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) CreateBenchmark(data *v1.Benchmark) error {
	if _, _, err := s.postgrestClient.From(BENCHMARK_TABLE).Insert(data, true, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteBenchmark(id string) error {
	if _, _, err := s.postgrestClient.From(BENCHMARK_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateBenchmark(id string, data *v1.Benchmark) error {
	if _, _, err := s.postgrestClient.From(BENCHMARK_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) GetBenchmark(id string) (*v1.Benchmark, error) {
	var response []v1.Benchmark

	responseContent, _, err := s.postgrestClient.From(BENCHMARK_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) ListModelRegistry(option ListOption) ([]v1.ModelRegistry, error) {
	var response []v1.ModelRegistry
	err := s.genericList(MODEL_REGISTRY_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) CreateModelRegistry(data *v1.ModelRegistry) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(MODEL_REGISTRY_TABLE).Insert(data, true, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteModelRegistry(id string) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(MODEL_REGISTRY_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateModelRegistry(id string, data *v1.ModelRegistry) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(MODEL_REGISTRY_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) GetModelRegistry(id string) (*v1.ModelRegistry, error) {
	var (
		response []v1.ModelRegistry
		err      error
	)

	responseContent, _, err := s.postgrestClient.From(MODEL_REGISTRY_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) ListModelAlias(option ListOption) ([]v1.ModelAlias, error) {
	var response []v1.ModelAlias
	err := s.genericList(MODEL_ALIAS_TABLE, &response, option)

	return response, err
}

// withoutDerivedFields returns a copy with the server-derived fields cleared, so
// a caller round-tripping an object read from the database does not send them
// back. Workspace is derived by a trigger from the referenced registry and is
// what the RLS policies are protecting, so it must never look client-writable.
func withoutDerivedFields(data *v1.ModelAlias) *v1.ModelAlias {
	if data == nil {
		return nil
	}

	sent := *data
	sent.Workspace = ""

	return &sent
}

func (s *postgrestStorage) CreateModelAlias(data *v1.ModelAlias) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(MODEL_ALIAS_TABLE).
		Insert(withoutDerivedFields(data), false, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteModelAlias(id string) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(MODEL_ALIAS_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateModelAlias(id string, data *v1.ModelAlias) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(MODEL_ALIAS_TABLE).
		Update(withoutDerivedFields(data), "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) GetModelAlias(id string) (*v1.ModelAlias, error) {
	var (
		response []v1.ModelAlias
		err      error
	)

	responseContent, _, err := s.postgrestClient.From(MODEL_ALIAS_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) ListCluster(option ListOption) ([]v1.Cluster, error) {
	var response []v1.Cluster
	err := s.genericList(CLUSTERS_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) CreateCluster(data *v1.Cluster) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(CLUSTERS_TABLE).Insert(data, true, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteCluster(id string) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(CLUSTERS_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateCluster(id string, data *v1.Cluster) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(CLUSTERS_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) GetCluster(id string) (*v1.Cluster, error) {
	var (
		response []v1.Cluster
		err      error
	)

	responseContent, _, err := s.postgrestClient.From(CLUSTERS_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func parseResponse(response interface{}, responseContent []byte) error {
	if err := json.Unmarshal(responseContent, response); err != nil {
		return errors.Wrap(err, "failed to parse response")
	}

	return nil
}

func (s *postgrestStorage) CreateRole(data *v1.Role) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(ROLE_TABLE).Insert(data, true, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteRole(id string) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(ROLE_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateRole(id string, data *v1.Role) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(ROLE_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) GetRole(id string) (*v1.Role, error) {
	var (
		response []v1.Role
		err      error
	)

	responseContent, _, err := s.postgrestClient.From(ROLE_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) ListStaticNodeCluster(option ListOption) ([]v1.StaticNodeCluster, error) {
	var response []v1.StaticNodeCluster
	err := s.genericList(STATIC_NODE_CLUSTER_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) CreateStaticNodeCluster(data *v1.StaticNodeCluster) error {
	_, _, err := s.postgrestClient.From(STATIC_NODE_CLUSTER_TABLE).Insert(data, true, "", "", "").Execute()

	return err
}

func (s *postgrestStorage) UpdateStaticNodeCluster(id string, data *v1.StaticNodeCluster) error {
	_, _, err := s.postgrestClient.From(STATIC_NODE_CLUSTER_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute()

	return err
}

func (s *postgrestStorage) DeleteStaticNodeCluster(id string) error {
	_, _, err := s.postgrestClient.From(STATIC_NODE_CLUSTER_TABLE).Delete("", "").Filter("id", "eq", id).Execute()

	return err
}

func (s *postgrestStorage) ListStaticNode(option ListOption) ([]v1.StaticNode, error) {
	var response []v1.StaticNode
	err := s.genericList(STATIC_NODE_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) CreateStaticNode(data *v1.StaticNode) error {
	_, _, err := s.postgrestClient.From(STATIC_NODE_TABLE).Insert(data, true, "", "", "").Execute()

	return err
}

func (s *postgrestStorage) UpdateStaticNode(id string, data *v1.StaticNode) error {
	_, _, err := s.postgrestClient.From(STATIC_NODE_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute()

	return err
}

func (s *postgrestStorage) DeleteStaticNode(id string) error {
	_, _, err := s.postgrestClient.From(STATIC_NODE_TABLE).Delete("", "").Filter("id", "eq", id).Execute()

	return err
}

func (s *postgrestStorage) ListRole(option ListOption) ([]v1.Role, error) {
	var response []v1.Role
	err := s.genericList(ROLE_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) CreateRoleAssignment(data *v1.RoleAssignment) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(ROLE_ASSIGNMENT_TABLE).Insert(data, true, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteRoleAssignment(id string) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(ROLE_ASSIGNMENT_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateRoleAssignment(id string, data *v1.RoleAssignment) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(ROLE_ASSIGNMENT_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) GetRoleAssignment(id string) (*v1.RoleAssignment, error) {
	var (
		response []v1.RoleAssignment
		err      error
	)

	responseContent, _, err := s.postgrestClient.From(ROLE_ASSIGNMENT_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) ListRoleAssignment(option ListOption) ([]v1.RoleAssignment, error) {
	var response []v1.RoleAssignment
	err := s.genericList(ROLE_ASSIGNMENT_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) CreateWorkspace(data *v1.Workspace) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(WORKSPACE_TABLE).Insert(data, true, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteWorkspace(id string) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(WORKSPACE_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateWorkspace(id string, data *v1.Workspace) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(WORKSPACE_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) GetWorkspace(id string) (*v1.Workspace, error) {
	var (
		response []v1.Workspace
		err      error
	)

	responseContent, _, err := s.postgrestClient.From(WORKSPACE_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) ListWorkspace(option ListOption) ([]v1.Workspace, error) {
	var response []v1.Workspace
	err := s.genericList(WORKSPACE_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) CreateApiKey(data *v1.ApiKey) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(API_KEY_TABLE).Insert(data, true, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteApiKey(id string) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(API_KEY_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateApiKey(id string, data *v1.ApiKey) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(API_KEY_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) ApiKeyOwnerActive(id string) (bool, error) {
	var active bool

	err := s.CallDatabaseFunction("api_key_owner_active", map[string]interface{}{"p_key_id": id}, &active)

	return active, err
}

func (s *postgrestStorage) GetApiKey(id string) (*v1.ApiKey, error) {
	var (
		response []v1.ApiKey
		err      error
	)

	responseContent, _, err := s.postgrestClient.From(API_KEY_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) ListApiKey(option ListOption) ([]v1.ApiKey, error) {
	var response []v1.ApiKey
	err := s.genericList(API_KEY_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) CreateEngine(data *v1.Engine) error {
	var (
		err error
	)

	// Assuming the table name is "engines"
	if _, _, err = s.postgrestClient.From(ENGINE_TABLE).Insert(data, true, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteEngine(id string) error {
	var (
		err error
	)

	// Assuming the table name is "engines"
	if _, _, err = s.postgrestClient.From(ENGINE_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateEngine(id string, data *v1.Engine) error {
	var (
		err error
	)

	// Assuming the table name is "engines"
	if _, _, err = s.postgrestClient.From(ENGINE_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) GetEngine(id string) (*v1.Engine, error) {
	var (
		response []v1.Engine
		err      error
	)

	// Assuming the table name is "engines"
	responseContent, _, err := s.postgrestClient.From(ENGINE_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) ListEngine(option ListOption) ([]v1.Engine, error) {
	var response []v1.Engine
	// Assuming the table name is "engines"
	err := s.genericList(ENGINE_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) CreateEndpoint(data *v1.Endpoint) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(ENDPOINT_TABLE).Insert(data, true, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteEndpoint(id string) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(ENDPOINT_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateEndpoint(id string, data *v1.Endpoint) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(ENDPOINT_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) GetEndpoint(id string) (*v1.Endpoint, error) {
	var (
		response []v1.Endpoint
		err      error
	)

	responseContent, _, err := s.postgrestClient.From(ENDPOINT_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) ListEndpoint(option ListOption) ([]v1.Endpoint, error) {
	var response []v1.Endpoint
	err := s.genericList(ENDPOINT_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) CallDatabaseFunction(method string, params map[string]interface{}, result interface{}) error {
	return s.CallDatabaseFunctionWithContext(context.Background(), method, params, result)
}

func (s *postgrestStorage) CallDatabaseFunctionWithContext(ctx context.Context, method string, params map[string]interface{}, result interface{}) error {
	if params == nil {
		params = map[string]interface{}{}
	}

	response, _, err := s.postgrestClient.From("rpc/"+method).Insert(params, false, "", "", "").ExecuteWithContext(ctx)
	if err != nil {
		return errors.Wrapf(err, "rpc %s failed", method)
	}

	if result == nil {
		return nil
	}

	if err := json.Unmarshal(response, result); err != nil {
		return errors.Wrapf(err, "failed to unmarshal response for rpc %s", method)
	}

	return nil
}

func (s *postgrestStorage) CreateModelCatalog(data *v1.ModelCatalog) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(MODEL_CATALOG_TABLE).Insert(data, true, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteModelCatalog(id string) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(MODEL_CATALOG_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateModelCatalog(id string, data *v1.ModelCatalog) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(MODEL_CATALOG_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) GetModelCatalog(id string) (*v1.ModelCatalog, error) {
	var (
		response []v1.ModelCatalog
		err      error
	)

	responseContent, _, err := s.postgrestClient.From(MODEL_CATALOG_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) ListModelCatalog(option ListOption) ([]v1.ModelCatalog, error) {
	var response []v1.ModelCatalog
	err := s.genericList(MODEL_CATALOG_TABLE, &response, option)

	return response, err
}

type postgrestObjectStorage struct {
	postgrestClient *postgrest.Client
	scheme          *scheme.Scheme
}

func (s *postgrestObjectStorage) Get(id string, obj scheme.Object) error {
	table, ok := s.scheme.KindToTable(obj.GetKind())
	if !ok {
		return errors.Errorf("unregistered type: %s", obj.GetKind())
	}

	responseContent, _, err := s.postgrestClient.From(table).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return err
	}

	var rawItems []json.RawMessage
	if err := parseResponse(&rawItems, responseContent); err != nil {
		return errors.Wrap(err, "failed to parse list response")
	}

	if len(rawItems) == 0 {
		return ErrResourceNotFound
	}

	return parseResponse(obj, rawItems[0])
}

func (s *postgrestObjectStorage) List(obj scheme.ObjectList, option ListOption) error {
	table, ok := s.scheme.KindToTable(strings.TrimSuffix(obj.GetKind(), "List"))
	if !ok {
		return errors.Errorf("unregistered type: %s", obj.GetKind())
	}

	builder := s.postgrestClient.From(table).Select("*", "", false)
	applyListOption(builder, option)

	responseContent, _, err := builder.Execute()
	if err != nil {
		return err
	}

	var rawItems []json.RawMessage
	if err := json.Unmarshal(responseContent, &rawItems); err != nil {
		return errors.Wrap(err, "failed to parse list response")
	}

	items := make([]scheme.Object, 0, len(rawItems))
	itemKind := strings.TrimSuffix(obj.GetKind(), "List")

	for _, rawItem := range rawItems {
		item, err := s.scheme.New(itemKind)
		if err != nil {
			return err
		}

		if err := json.Unmarshal(rawItem, item); err != nil {
			return errors.Wrapf(err, "failed to parse item in list")
		}

		items = append(items, item)
	}

	obj.SetItems(items)

	return nil
}

func (s *postgrestObjectStorage) UpdateMetadata(id string, data scheme.Object) error {
	table, ok := s.scheme.KindToTable(data.GetKind())
	if !ok {
		return errors.Errorf("unregistered type: %s", data.GetKind())
	}

	updateData := map[string]interface{}{
		"metadata": data.GetMetadata(),
	}
	_, _, err := s.postgrestClient.From(table).Update(updateData, "", "").Filter("id", "eq", id).Execute()

	return err
}

func (s *postgrestObjectStorage) UpdateSpec(id string, data scheme.Object) error {
	table, ok := s.scheme.KindToTable(data.GetKind())
	if !ok {
		return errors.Errorf("unregistered type: %s", data.GetKind())
	}

	updateData := map[string]interface{}{
		"spec": data.GetSpec(),
	}
	_, _, err := s.postgrestClient.From(table).Update(updateData, "", "").Filter("id", "eq", id).Execute()

	return err
}

func (s *postgrestObjectStorage) UpdateStatus(id string, data scheme.Object) error {
	table, ok := s.scheme.KindToTable(data.GetKind())
	if !ok {
		return errors.Errorf("unregistered type: %s", data.GetKind())
	}

	updateData := map[string]interface{}{
		"status": data.GetStatus(),
	}
	_, _, err := s.postgrestClient.From(table).Update(updateData, "", "").Filter("id", "eq", id).Execute()

	return err
}

// UserProfile storage implementations
func (s *postgrestStorage) CreateUserProfile(data *v1.UserProfile) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(USER_PROFILE_TABLE).Insert(data, true, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteUserProfile(id string) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(USER_PROFILE_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateUserProfile(id string, data *v1.UserProfile) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(USER_PROFILE_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) GetUserProfile(id string) (*v1.UserProfile, error) {
	var (
		response []v1.UserProfile
		err      error
	)

	responseContent, _, err := s.postgrestClient.From(USER_PROFILE_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) ListUserProfile(option ListOption) ([]v1.UserProfile, error) {
	var response []v1.UserProfile
	err := s.genericList(USER_PROFILE_TABLE, &response, option)

	return response, err
}

// ExternalEndpoint storage implementations
func (s *postgrestStorage) CreateExternalEndpoint(data *v1.ExternalEndpoint) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(EXTERNAL_ENDPOINT_TABLE).Insert(data, true, "", "", "").Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) DeleteExternalEndpoint(id string) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(EXTERNAL_ENDPOINT_TABLE).Delete("", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) UpdateExternalEndpoint(id string, data *v1.ExternalEndpoint) error {
	var (
		err error
	)

	if _, _, err = s.postgrestClient.From(EXTERNAL_ENDPOINT_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute(); err != nil {
		return err
	}

	return nil
}

func (s *postgrestStorage) GetExternalEndpoint(id string) (*v1.ExternalEndpoint, error) {
	var (
		response []v1.ExternalEndpoint
		err      error
	)

	responseContent, _, err := s.postgrestClient.From(EXTERNAL_ENDPOINT_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) ListExternalEndpoint(option ListOption) ([]v1.ExternalEndpoint, error) {
	var response []v1.ExternalEndpoint
	err := s.genericList(EXTERNAL_ENDPOINT_TABLE, &response, option)

	return response, err
}

// uniqueViolationCode is the Postgres SQLSTATE for a unique constraint failure.
// postgrest-go turns the PostgREST error body into "(<code>) <message>".
const uniqueViolationCode = "(23505)"

func (s *postgrestStorage) GetExternalIdentity(source, externalID string) (*ExternalIdentity, error) {
	var response []ExternalIdentity

	responseContent, _, err := s.postgrestClient.From(EXTERNAL_IDENTITY_TABLE).Select("source,external_id,user_id,username,email", "", false).
		Filter("source", "eq", source).Filter("external_id", "eq", externalID).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) CreateExternalIdentity(data *ExternalIdentity) error {
	_, _, err := s.postgrestClient.From(EXTERNAL_IDENTITY_TABLE).Insert(data, false, "", "minimal", "").Execute()
	if err != nil && strings.Contains(err.Error(), uniqueViolationCode) {
		return errors.Wrap(ErrResourceConflict, err.Error())
	}

	return err
}

func (s *postgrestStorage) SetExternalIdentityDeactivation(source, externalID, marker string) error {
	update := map[string]interface{}{"sync_deactivated": nullIfEmpty(marker)}

	_, _, err := s.postgrestClient.From(EXTERNAL_IDENTITY_TABLE).Update(update, "minimal", "").
		Filter("source", "eq", source).Filter("external_id", "eq", externalID).Execute()

	return err
}

func (s *postgrestStorage) UpdateExternalIdentityAccount(data *ExternalIdentity) error {
	update := map[string]interface{}{
		"username": nullIfEmpty(data.Username),
		"email":    nullIfEmpty(data.Email),
	}

	_, _, err := s.postgrestClient.From(EXTERNAL_IDENTITY_TABLE).Update(update, "minimal", "").
		Filter("source", "eq", data.Source).Filter("external_id", "eq", data.ExternalID).Execute()

	return err
}

func (s *postgrestStorage) ListIdentitySourceSyncUsers(identitySource string) ([]IdentitySourceSyncUser, error) {
	response := []IdentitySourceSyncUser{}
	if err := s.CallDatabaseFunction("list_identity_source_sync_users", map[string]interface{}{
		"p_identity_source": identitySource,
	}, &response); err != nil {
		return nil, err
	}

	return response, nil
}

func (s *postgrestStorage) RevokeUserSessions(userID string) error {
	return s.CallDatabaseFunction("revoke_user_sessions", map[string]interface{}{"p_user_id": userID}, nil)
}

func nullIfEmpty(v string) interface{} {
	if v == "" {
		return nil
	}

	return v
}

func (s *postgrestStorage) CreateIdentitySource(data *v1.IdentitySource) error {
	_, _, err := s.postgrestClient.From(IDENTITY_SOURCE_TABLE).Insert(data, true, "", "", "").Execute()

	return err
}

func (s *postgrestStorage) DeleteIdentitySource(id string) error {
	_, _, err := s.postgrestClient.From(IDENTITY_SOURCE_TABLE).Delete("", "").Filter("id", "eq", id).Execute()

	return err
}

func (s *postgrestStorage) UpdateIdentitySource(id string, data *v1.IdentitySource) error {
	_, _, err := s.postgrestClient.From(IDENTITY_SOURCE_TABLE).Update(data, "", "").Filter("id", "eq", id).Execute()

	return err
}

func (s *postgrestStorage) GetIdentitySource(id string) (*v1.IdentitySource, error) {
	var response []v1.IdentitySource

	responseContent, _, err := s.postgrestClient.From(IDENTITY_SOURCE_TABLE).Select("*", "", false).Filter("id", "eq", id).Execute()
	if err != nil {
		return nil, err
	}

	if err = parseResponse(&response, responseContent); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) ListIdentitySource(option ListOption) ([]v1.IdentitySource, error) {
	var response []v1.IdentitySource
	err := s.genericList(IDENTITY_SOURCE_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) ListLoginIdentitySources() ([]v1.LoginIdentitySource, error) {
	response := []v1.LoginIdentitySource{}
	if err := s.CallDatabaseFunction("list_login_identity_sources", map[string]interface{}{}, &response); err != nil {
		return nil, err
	}

	return response, nil
}

func (s *postgrestStorage) IsSessionActive(sessionID, userID string) (bool, error) {
	var active bool
	if err := s.CallDatabaseFunction("session_is_active", map[string]interface{}{
		"p_session_id": sessionID,
		"p_user_id":    userID,
	}, &active); err != nil {
		return false, err
	}

	return active, nil
}

func (s *postgrestStorage) GetIdentitySourceSecrets(name string) (*IdentitySourceSecrets, error) {
	var response []IdentitySourceSecrets
	if err := s.CallDatabaseFunction("get_identity_source_secrets", map[string]interface{}{"p_name": name}, &response); err != nil {
		return nil, err
	}

	if len(response) == 0 {
		return nil, ErrResourceNotFound
	}

	return &response[0], nil
}

func (s *postgrestStorage) CreateOrgUnit(data *v1.OrgUnit) error {
	_, _, err := s.postgrestClient.From(ORG_UNIT_TABLE).Insert(data, false, "", "minimal", "").Execute()

	return err
}

func (s *postgrestStorage) UpdateOrgUnit(id string, data *v1.OrgUnit) error {
	_, _, err := s.postgrestClient.From(ORG_UNIT_TABLE).Update(data, "minimal", "").Filter("id", "eq", id).Execute()

	return err
}

func (s *postgrestStorage) ListOrgUnit(option ListOption) ([]v1.OrgUnit, error) {
	var response []v1.OrgUnit
	err := s.genericList(ORG_UNIT_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) SetOrgUnitMember(data *OrgUnitMember) error {
	_, _, err := s.postgrestClient.From(ORG_UNIT_MEMBER_TABLE).Insert(data, true, "user_id", "minimal", "").Execute()

	return err
}

func (s *postgrestStorage) DeleteOrgUnitMember(userID string) error {
	_, _, err := s.postgrestClient.From(ORG_UNIT_MEMBER_TABLE).Delete("minimal", "").Filter("user_id", "eq", userID).Execute()

	return err
}

func (s *postgrestStorage) ListOrgUnitMember(option ListOption) ([]OrgUnitMember, error) {
	var response []OrgUnitMember
	err := s.genericList(ORG_UNIT_MEMBER_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) CreateTeam(data *v1.Team) error {
	_, _, err := s.postgrestClient.From(TEAM_TABLE).Insert(data, false, "", "minimal", "").Execute()

	return err
}

func (s *postgrestStorage) UpdateTeam(id string, data *v1.Team) error {
	_, _, err := s.postgrestClient.From(TEAM_TABLE).Update(data, "minimal", "").Filter("id", "eq", id).Execute()

	return err
}

func (s *postgrestStorage) ListTeam(option ListOption) ([]v1.Team, error) {
	var response []v1.Team
	err := s.genericList(TEAM_TABLE, &response, option)

	return response, err
}

func (s *postgrestStorage) AddTeamMember(data *TeamMember) error {
	_, _, err := s.postgrestClient.From(TEAM_MEMBER_TABLE).Insert(data, true, "team_id,user_id", "minimal", "").Execute()

	return err
}

func (s *postgrestStorage) DeleteTeamMember(teamID int, userID string) error {
	_, _, err := s.postgrestClient.From(TEAM_MEMBER_TABLE).Delete("minimal", "").
		Filter("team_id", "eq", strconv.Itoa(teamID)).Filter("user_id", "eq", userID).Execute()

	return err
}

func (s *postgrestStorage) ListTeamMember(option ListOption) ([]TeamMember, error) {
	var response []TeamMember
	err := s.genericList(TEAM_MEMBER_TABLE, &response, option)

	return response, err
}
