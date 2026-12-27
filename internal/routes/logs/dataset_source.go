package logs

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/auth"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const datasetSourcePageSize = 50

// DatasetSourceRecord is one access log record a dataset is built from.
type DatasetSourceRecord struct {
	RequestID        string `json:"request_id"`
	Time             string `json:"time"`
	PromptTokens     *int   `json:"prompt_tokens"`
	CompletionTokens *int   `json:"completion_tokens"`
	UserAgent        string `json:"user_agent"`
	RequestBody      string `json:"request_body"`
	BodyTruncated    bool   `json:"body_truncated"`
	BodyIncomplete   bool   `json:"body_incomplete"`
}

// DatasetSourceResponse is a page of source records, newest first. NextBefore
// is empty on the last page.
type DatasetSourceResponse struct {
	Items      []DatasetSourceRecord `json:"items"`
	NextBefore string                `json:"next_before,omitempty"`
}

// RegisterDatasetSourceRoutes registers the route the build job of a dataset
// reads access log records from
func RegisterDatasetSourceRoutes(group *gin.RouterGroup, _ []gin.HandlerFunc, deps *Dependencies) {
	// The caller is a job with its artifact token, not a user, so the user auth
	// middlewares do not apply.
	group.GET("/datasets/:workspace/:name/source", handleDatasetSource(deps))
}

func handleDatasetSource(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		source, status, err := authorizeDatasetSource(c, deps)
		if err != nil {
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}

		window, skip, err := datasetSourceWindow(source, c.Query("before"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		store := newTraceStore(deps)
		if store == nil {
			// Not 503: a proxy also answers that during a restart, and the job retries it.
			c.JSON(http.StatusNotImplemented, gin.H{"error": "ai trace store is not configured"})
			return
		}

		// The database narrowed endpoint_type to what the creator could read.
		items, more, err := store.ListRequests(
			workspaceScopeClause(c.Param("workspace"), true, true),
			traceFilters{
				EndpointType:   source.EndpointType,
				EndpointName:   source.Endpoint,
				APIKeyID:       source.APIKeyID,
				Model:          source.Model,
				Status:         strconv.Itoa(http.StatusOK),
				GenerationOnly: true,
			},
			skip, datasetSourcePageSize, window)
		if err != nil {
			klog.Errorf("dataset source %s/%s: %v", c.Param("workspace"), c.Param("name"), err)
			c.JSON(http.StatusBadGateway, gin.H{"error": "failed to query trace store"})

			return
		}

		resp := DatasetSourceResponse{Items: make([]DatasetSourceRecord, 0, len(items))}

		for i := range items {
			resp.Items = append(resp.Items, DatasetSourceRecord{
				RequestID:        items[i].RequestID,
				Time:             items[i].Time,
				PromptTokens:     items[i].PromptTokens,
				CompletionTokens: items[i].CompletionTokens,
				UserAgent:        items[i].UserAgent,
				RequestBody:      items[i].RequestBody,
				BodyTruncated:    items[i].BodyTruncated,
				BodyIncomplete:   items[i].BodyIncomplete,
			})
		}

		if more {
			resp.NextBefore = nextDatasetSourceCursor(items, c.Query("before"))
		}

		c.JSON(http.StatusOK, resp)
	}
}

// authorizeDatasetSource returns what the caller may read, which comes from the
// stored spec only. The token proves which job the caller is; status.job_id,
// which users cannot write, says whether that job builds this dataset.
func authorizeDatasetSource(c *gin.Context, deps *Dependencies) (*v1.DatasetAccessLog, int, error) {
	token, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
	if !ok || token == "" {
		return nil, http.StatusUnauthorized, errors.New("missing job token")
	}

	claims, err := auth.VerifyJobArtifactToken(deps.JwtSecret, token)
	if err != nil {
		return nil, http.StatusUnauthorized, err
	}

	forbidden := errors.New("the token is not for the job that builds this dataset")

	if claims.Workspace != c.Param("workspace") {
		return nil, http.StatusForbidden, forbidden
	}

	datasets, err := deps.Storage.ListDataset(storage.ListOption{
		Filters: []storage.Filter{
			{Column: "metadata->name", Operator: "eq", Value: strconv.Quote(c.Param("name"))},
			{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(c.Param("workspace"))},
		},
	})
	if err != nil {
		klog.Errorf("Failed to get dataset %s/%s: %v", c.Param("workspace"), c.Param("name"), err)
		return nil, http.StatusInternalServerError, errors.New("failed to get the dataset")
	}

	// 403, not 404: any job token could otherwise probe for dataset names.
	if len(datasets) == 0 {
		return nil, http.StatusForbidden, forbidden
	}

	ds := &datasets[0]
	if ds.GetDeletionTimestamp() != "" || ds.Spec == nil || ds.Spec.Cancel ||
		ds.Spec.SourceType != v1.DatasetSourceAccessLog || ds.Spec.AccessLog == nil {
		return nil, http.StatusForbidden, forbidden
	}

	if ds.Status == nil || (ds.Status.JobID == 0 && !ds.Status.Phase.IsTerminal() && ds.Status.Phase != v1.DatasetPhaseDELETED) {
		return nil, http.StatusConflict, errors.New("the dataset has no build job yet; retry")
	}

	if ds.Status.Phase != v1.DatasetPhaseBUILDING || ds.Status.JobID == 0 || ds.Status.JobID != claims.JobID {
		return nil, http.StatusForbidden, forbidden
	}

	return ds.Spec.AccessLog, http.StatusOK, nil
}

// datasetSourceWindow turns the spec and the cursor into a query window and the
// number of records in it to skip. A cursor is the time of the last record
// returned and how many records with that time were returned, so that records
// with equal times are neither lost nor repeated.
func datasetSourceWindow(source *v1.DatasetAccessLog, cursor string) (timeWindow, int, error) {
	start, err := time.Parse(time.RFC3339, source.StartTime)
	if err != nil {
		return timeWindow{}, 0, errors.Wrap(err, "invalid start time")
	}

	end, err := time.Parse(time.RFC3339, source.EndTime)
	if err != nil {
		return timeWindow{}, 0, errors.Wrap(err, "invalid end time")
	}

	skip := 0

	if cursor != "" {
		last, returned, err := parseDatasetSourceCursor(cursor)
		if err != nil {
			return timeWindow{}, 0, err
		}

		// The end of the window is exclusive.
		next := last.Add(time.Nanosecond)
		if next.After(end) || last.Before(start) {
			return timeWindow{}, 0, errors.New("the cursor is outside the time range of the dataset")
		}

		end, skip = next, returned
	}

	return timeWindow{Start: start.UTC().Format(time.RFC3339Nano), End: end.UTC().Format(time.RFC3339Nano)}, skip, nil
}

func parseDatasetSourceCursor(cursor string) (time.Time, int, error) {
	at, count, _ := strings.Cut(cursor, ",")

	last, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return time.Time{}, 0, errors.New("invalid cursor")
	}

	returned, err := strconv.Atoi(count)
	if err != nil || returned < 0 {
		return time.Time{}, 0, errors.New("invalid cursor")
	}

	return last, returned, nil
}

func nextDatasetSourceCursor(items []AITrace, cursor string) string {
	last := items[len(items)-1].Time
	returned := 0

	for i := len(items) - 1; i >= 0 && items[i].Time == last; i-- {
		returned++
	}

	// The whole page has the time of the previous cursor: keep counting.
	if at, count, err := parseDatasetSourceCursor(cursor); err == nil {
		if lastTime, err := time.Parse(time.RFC3339, last); err == nil && lastTime.Equal(at) {
			returned += count
		}
	}

	return fmt.Sprintf("%s,%d", last, returned)
}
