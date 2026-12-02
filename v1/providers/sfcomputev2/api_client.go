package v2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/brevdev/cloud/internal/errors"
)

const (
	defaultAPIURL = "https://api.sfcompute.com"
	brevAPIPath   = "/integrations/brev/v1"

	sshRateLimitRetries = 2
)

type apiClient struct {
	apiKey     string
	baseURL    string
	httpClient *http.Client

	// SF Compute's rate-limit responses ask callers to retry after one second.
	rateLimitRetryDelay time.Duration
}

type createInstanceRequest struct {
	Name                    *string           `json:"name,omitempty"`
	Pool                    string            `json:"pool"`
	Image                   string            `json:"image"`
	InstanceSKU             string            `json:"instance_sku"`
	CloudInitUserData       *string           `json:"cloud_init_user_data,omitempty"`
	Tags                    map[string]string `json:"tags,omitempty"`
	PreviewEnableInfiniband bool              `json:"_preview_enable_infiniband"`
}

type instanceStatus string

const (
	instanceStatusAwaitingAllocation instanceStatus = "awaiting_allocation"
	instanceStatusRunning            instanceStatus = "running"
	instanceStatusTerminated         instanceStatus = "terminated"
	instanceStatusFailed             instanceStatus = "failed"
)

type instanceSKUSummary struct {
	ID string `json:"id"`
}

type instanceResponse struct {
	ID          string              `json:"id"`
	Name        string              `json:"name"`
	Status      instanceStatus      `json:"status"`
	InstanceSKU *instanceSKUSummary `json:"instance_sku"`
	CreatedAt   int64               `json:"created_at"`
	Tags        map[string]string   `json:"tags"`
}

type listInstancesResponse struct {
	Cursor  *string            `json:"cursor,omitempty"`
	HasMore bool               `json:"has_more"`
	Data    []instanceResponse `json:"data"`
}

type instanceSSHInfo struct {
	Hostname string `json:"hostname"`
	Port     int64  `json:"port"`
}

func (i *instanceSSHInfo) GetHostname() string {
	if i == nil {
		return ""
	}
	return i.Hostname
}

func (i *instanceSSHInfo) GetPort() int64 {
	if i == nil {
		return 0
	}
	return i.Port
}

type scheduleEntry struct {
	StartAt   int64  `json:"start_at"`
	EndAt     *int64 `json:"end_at"`
	NodeCount int    `json:"node_count"`
}

type allocationSchedule struct {
	ByInstanceSKU map[string][]scheduleEntry `json:"by_instance_sku"`
}

type poolResponse struct {
	AllocationSchedule allocationSchedule `json:"allocation_schedule"`
}

type apiError struct {
	statusCode int
	body       string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("SFCompute API request failed: status %d: %s", e.statusCode, e.body)
}

func hasStatusCode(err error, statusCode int) bool {
	var responseErr *apiError
	return errors.As(err, &responseErr) && responseErr.statusCode == statusCode
}

func isServerError(err error) bool {
	var responseErr *apiError
	return errors.As(err, &responseErr) &&
		responseErr.statusCode >= http.StatusInternalServerError &&
		responseErr.statusCode < 600
}

// isUninformativeError reports errors that say nothing about the instance a request was for.
func isUninformativeError(err error) bool {
	if hasStatusCode(err, http.StatusTooManyRequests) ||
		hasStatusCode(err, http.StatusUnauthorized) ||
		hasStatusCode(err, http.StatusForbidden) ||
		isServerError(err) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

func newAPIClient(apiKey string) *apiClient {
	return &apiClient{
		apiKey:              apiKey,
		baseURL:             defaultAPIURL,
		httpClient:          &http.Client{Timeout: 60 * time.Second},
		rateLimitRetryDelay: time.Second,
	}
}

func (c *apiClient) createInstance(ctx context.Context, request createInstanceRequest) (*instanceResponse, error) {
	var response instanceResponse
	if err := c.do(ctx, http.MethodPost, "/instances", nil, request, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *apiClient) getInstance(ctx context.Context, id string) (*instanceResponse, error) {
	var response instanceResponse
	if err := c.do(ctx, http.MethodGet, "/instances/"+url.PathEscape(id), nil, nil, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *apiClient) listInstances(ctx context.Context, workspace, pool string) (*listInstancesResponse, error) {
	query := url.Values{"workspace": {workspace}, "pool": {pool}, "limit": {"200"}}
	var response listInstancesResponse
	for {
		var page listInstancesResponse
		if err := c.do(ctx, http.MethodGet, "/instances", query, nil, &page); err != nil {
			return nil, err
		}
		response.Data = append(response.Data, page.Data...)
		response.Cursor = page.Cursor
		response.HasMore = page.HasMore

		if !page.HasMore {
			return &response, nil
		}
		if page.Cursor == nil || *page.Cursor == "" {
			return nil, fmt.Errorf("list instances response has_more without a cursor")
		}
		if query.Get("starting_after") == *page.Cursor {
			return nil, fmt.Errorf("list instances response repeated cursor %q", *page.Cursor)
		}
		query.Set("starting_after", *page.Cursor)
	}
}

func (c *apiClient) terminateInstance(ctx context.Context, id string) error {
	var response instanceResponse
	return c.do(ctx, http.MethodPost, "/instances/"+url.PathEscape(id)+"/terminate", nil, nil, &response)
}

func (c *apiClient) getSSHInfo(ctx context.Context, id string) (*instanceSSHInfo, error) {
	for attempt := 0; ; attempt++ {
		var response instanceSSHInfo
		err := c.do(ctx, http.MethodGet, "/instances/"+url.PathEscape(id)+"/ssh", nil, nil, &response)
		if err == nil {
			return &response, nil
		}
		if attempt == sshRateLimitRetries || !hasStatusCode(err, http.StatusTooManyRequests) {
			return nil, err
		}

		timer := time.NewTimer(c.rateLimitRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *apiClient) getPool(ctx context.Context, id string) (*poolResponse, error) {
	var response poolResponse
	if err := c.do(ctx, http.MethodGet, "/pools/"+url.PathEscape(id), nil, nil, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func (c *apiClient) do(
	ctx context.Context,
	method string,
	path string,
	query url.Values,
	requestBody any,
	responseBody any,
) error {
	var body io.Reader
	if requestBody != nil {
		encoded, err := json.Marshal(requestBody)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}

	request, err := http.NewRequestWithContext(
		ctx,
		method,
		strings.TrimRight(c.baseURL, "/")+brevAPIPath+path,
		body,
	)
	if err != nil {
		return err
	}
	request.URL.RawQuery = query.Encode()
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+c.apiKey)
	if requestBody != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	response, err := c.httpClient.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()

	responseBytes, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return &apiError{statusCode: response.StatusCode, body: string(responseBytes)}
	}
	if responseBody == nil || len(responseBytes) == 0 {
		return nil
	}
	return json.Unmarshal(responseBytes, responseBody)
}
