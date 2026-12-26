// Package datasets serves the dataset routes that are not PostgREST tables.
package datasets

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/dataset"
	"github.com/neutree-ai/neutree/internal/dataset/builtin/content"
	"github.com/neutree-ai/neutree/internal/middleware"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	defaultPageSize = 20
	maxPageSize     = 100
	previewChars    = 200

	contentChunkBytes = 1 << 20
)

type Dependencies struct {
	Storage storage.Storage
}

// Request is one request of a dataset. The list returns the start of the text,
// the detail route returns all of it.
type Request struct {
	Index              int     `json:"index"`
	TimestampMs        *int64  `json:"timestamp_ms"`
	InputTokens        int     `json:"input_tokens"`
	OutputTokens       int     `json:"output_tokens"`
	SharedPrefixTokens *int    `json:"shared_prefix_tokens"`
	TextPreview        *string `json:"text_preview,omitempty"`
	Text               *string `json:"text,omitempty"`
}

type RequestList struct {
	Total int       `json:"total"`
	Items []Request `json:"items"`
}

// RegisterDatasetPreviewRoutes registers the routes that read dataset contents
func RegisterDatasetPreviewRoutes(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *Dependencies) {
	readGroup := group.Group("/datasets/:workspace/:name/requests")
	readGroup.Use(middlewares...)
	// Reads go through the service role, so check workspace permissions first.
	readGroup.Use(middleware.RequireWorkspacePermission("dataset:read", middleware.PermissionDependencies{Storage: deps.Storage}))

	readGroup.GET("", handleListRequests(deps))
	readGroup.GET("/:index", handleGetRequest(deps))
}

func handleListRequests(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		offset, err := queryInt(c, "offset", 0, 0)
		if err != nil {
			respondError(c, http.StatusBadRequest, err.Error())
			return
		}

		limit, err := queryInt(c, "limit", defaultPageSize, 1)
		if err != nil {
			respondError(c, http.StatusBadRequest, err.Error())
			return
		}

		ds := getReadyDataset(c, deps)
		if ds == nil {
			return
		}

		list := RequestList{Total: ds.Status.Summary.Requests, Items: []Request{}}

		requests, err := readRequests(deps, ds, offset, min(limit, maxPageSize))
		if err != nil {
			respondReadError(c, ds, err)
			return
		}

		for i := range requests {
			item := toRequest(offset+i, &requests[i])
			preview := firstChars(requests[i].Text, previewChars)
			item.TextPreview = &preview
			list.Items = append(list.Items, item)
		}

		c.JSON(http.StatusOK, list)
	}
}

func handleGetRequest(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		index, err := strconv.Atoi(c.Param("index"))
		if err != nil || index < 0 {
			respondError(c, http.StatusBadRequest, "index must be a non-negative integer")
			return
		}

		ds := getReadyDataset(c, deps)
		if ds == nil {
			return
		}

		requests, err := readRequests(deps, ds, index, 1)
		if err != nil {
			respondReadError(c, ds, err)
			return
		}

		if len(requests) == 0 {
			respondError(c, http.StatusNotFound, "request not found")
			return
		}

		item := toRequest(index, &requests[0])
		item.Text = &requests[0].Text

		c.JSON(http.StatusOK, item)
	}
}

func queryInt(c *gin.Context, name string, fallback, minimum int) (int, error) {
	raw := c.Query(name)
	if raw == "" {
		return fallback, nil
	}

	value, err := strconv.Atoi(raw)
	if err != nil || value < minimum {
		return 0, fmt.Errorf("%s must be an integer of at least %d", name, minimum)
	}

	return value, nil
}

// getReadyDataset answers the request and returns nil when there is no content to read.
func getReadyDataset(c *gin.Context, deps *Dependencies) *v1.Dataset {
	datasets, err := deps.Storage.ListDataset(storage.ListOption{
		Filters: []storage.Filter{
			{Column: "metadata->name", Operator: "eq", Value: strconv.Quote(c.Param("name"))},
			{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(c.Param("workspace"))},
		},
	})
	if err != nil {
		klog.Errorf("Failed to get dataset %s/%s: %v", c.Param("workspace"), c.Param("name"), err)
		respondError(c, http.StatusInternalServerError, "failed to get the dataset")

		return nil
	}

	if len(datasets) == 0 {
		respondError(c, http.StatusNotFound, "dataset not found")
		return nil
	}

	ds := &datasets[0]
	if ds.Spec == nil || ds.Status == nil || ds.Status.Phase != v1.DatasetPhaseREADY || ds.Status.Summary == nil {
		respondError(c, http.StatusConflict, "the dataset is not ready")
		return nil
	}

	return ds
}

func readRequests(deps *Dependencies, ds *v1.Dataset, offset, limit int) ([]dataset.Request, error) {
	if offset >= ds.Status.Summary.Requests {
		return nil, nil
	}

	f, err := OpenContent(deps.Storage, ds)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	return dataset.ReadRequests(f, offset, limit)
}

// OpenContent reads the content file of a dataset, which is compressed.
func OpenContent(s storage.Storage, ds *v1.Dataset) (io.ReadCloser, error) {
	if ds.Spec.SourceType == v1.DatasetSourceBuiltin {
		return content.Open(ds.GetName())
	}

	return io.NopCloser(&storedContent{storage: s, datasetID: ds.ID}), nil
}

func respondError(c *gin.Context, status int, message string) {
	c.JSON(status, gin.H{"code": strconv.Itoa(status), "message": message})
}

func respondReadError(c *gin.Context, ds *v1.Dataset, err error) {
	klog.Errorf("Failed to read the content of dataset %s: %v", ds.Metadata.WorkspaceName(), err)
	respondError(c, http.StatusInternalServerError, "failed to read the dataset content")
}

func toRequest(index int, r *dataset.Request) Request {
	return Request{
		Index:              index,
		TimestampMs:        r.TimestampMs,
		InputTokens:        r.InputTokens,
		OutputTokens:       r.OutputTokens,
		SharedPrefixTokens: r.SharedPrefixTokens,
	}
}

func firstChars(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i]
		}

		n--
	}

	return s
}

// storedContent reads an extracted dataset's content from the database in
// parts, so that a page near the start does not load all of it.
type storedContent struct {
	storage   storage.Storage
	datasetID int
	offset    int
	chunk     []byte
	done      bool
}

func (s *storedContent) Read(p []byte) (int, error) {
	if len(s.chunk) == 0 {
		if s.done {
			return 0, io.EOF
		}

		if err := s.fetch(); err != nil {
			return 0, err
		}

		if len(s.chunk) == 0 {
			return 0, io.EOF
		}
	}

	n := copy(p, s.chunk)
	s.chunk = s.chunk[n:]

	return n, nil
}

func (s *storedContent) fetch() error {
	var encoded *string

	if err := s.storage.CallDatabaseFunction("read_dataset_content", map[string]interface{}{
		"p_dataset_id": s.datasetID,
		"p_offset":     s.offset,
		"p_length":     contentChunkBytes,
	}, &encoded); err != nil {
		return err
	}

	if encoded == nil {
		return errors.New("the dataset has no stored content")
	}

	// PostgreSQL breaks base64 into lines; the decoder skips the line breaks.
	chunk, err := base64.StdEncoding.DecodeString(*encoded)
	if err != nil {
		return errors.Wrap(err, "failed to decode the stored content")
	}

	s.chunk = chunk
	s.offset += len(chunk)
	s.done = len(chunk) < contentChunkBytes

	return nil
}
