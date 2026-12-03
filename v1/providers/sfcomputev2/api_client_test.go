package v2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAPIClientUsesBrevContract(t *testing.T) {
	t.Parallel()

	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		require.Equal(t, "Bearer api-key", request.Header.Get("Authorization"))

		switch request.Method + " " + request.URL.Path {
		case "POST /integrations/brev/v1/instances":
			var body map[string]any
			require.NoError(t, json.NewDecoder(request.Body).Decode(&body))
			require.Equal(t, "sfc:pool:account:workspace:default", body["pool"])
			require.Equal(t, "sfc:image:sfcompute:public:ubuntu", body["image"])
			require.Equal(t, "is_sku", body["instance_sku"])
			require.Equal(t, "cloud-init", body["cloud_init_user_data"])
			tags, ok := body["tags"].(map[string]any)
			require.True(t, ok)
			require.Equal(t, "brev-ref", tags[tagKeyRefID])
			require.Equal(t, false, body["_preview_enable_infiniband"])
			writeJSON(t, writer, instanceResponse{ID: "inst_created", Status: instanceStatusAwaitingAllocation})
		case "GET /integrations/brev/v1/instances":
			require.Equal(t, "sfc:workspace:account:workspace", request.URL.Query().Get("workspace"))
			require.Equal(t, []string{"sfc:pool:account:workspace:default"}, request.URL.Query()["pool"])
			require.Equal(t, "200", request.URL.Query().Get("limit"))
			if request.URL.Query().Get("starting_after") == "" {
				writeJSON(t, writer, listInstancesResponse{
					Cursor:  pointerTo("next-page"),
					HasMore: true,
					Data:    []instanceResponse{{ID: "inst_listed_1"}},
				})
				return
			}
			require.Equal(t, "next-page", request.URL.Query().Get("starting_after"))
			writeJSON(t, writer, listInstancesResponse{Data: []instanceResponse{{ID: "inst_listed_2"}}})
		case "GET /integrations/brev/v1/instances/inst_test":
			writeJSON(t, writer, instanceResponse{ID: "inst_test", Status: instanceStatusRunning})
		case "GET /integrations/brev/v1/instances/inst_test/ssh":
			writeJSON(t, writer, instanceSSHInfo{Hostname: "192.0.2.1", Port: 22})
		case "POST /integrations/brev/v1/instances/inst_test/terminate":
			writeJSON(t, writer, instanceResponse{ID: "inst_test", Status: instanceStatusTerminated})
		case "GET /integrations/brev/v1/pools/sfc:pool:account:workspace:default":
			writeJSON(t, writer, poolResponse{AllocationSchedule: allocationSchedule{
				ByInstanceSKU: map[string][]scheduleEntry{"is_sku": {{StartAt: 0, NodeCount: 1}}},
			}})
		default:
			http.NotFound(writer, request)
		}
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	client := newAPIClient("api-key")
	client.baseURL = server.URL
	ctx := context.Background()

	created, err := client.createInstance(ctx, createInstanceRequest{
		Pool:              "sfc:pool:account:workspace:default",
		Image:             "sfc:image:sfcompute:public:ubuntu",
		InstanceSKU:       "is_sku",
		CloudInitUserData: pointerTo("cloud-init"),
		Tags:              map[string]string{tagKeyRefID: "brev-ref"},
	})
	require.NoError(t, err)
	require.Equal(t, "inst_created", created.ID)

	listed, err := client.listInstances(
		ctx,
		"sfc:workspace:account:workspace",
		"sfc:pool:account:workspace:default",
	)
	require.NoError(t, err)
	require.Equal(t, []instanceResponse{{ID: "inst_listed_1"}, {ID: "inst_listed_2"}}, listed.Data)

	instance, err := client.getInstance(ctx, "inst_test")
	require.NoError(t, err)
	require.Equal(t, instanceStatusRunning, instance.Status)

	sshInfo, err := client.getSSHInfo(ctx, "inst_test")
	require.NoError(t, err)
	require.Equal(t, "192.0.2.1", sshInfo.Hostname)

	require.NoError(t, client.terminateInstance(ctx, "inst_test"))

	pool, err := client.getPool(ctx, "sfc:pool:account:workspace:default")
	require.NoError(t, err)
	require.Equal(t, 1, pool.AllocationSchedule.ByInstanceSKU["is_sku"][0].NodeCount)
}

func TestAPIClientReturnsResponseErrors(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, `{"error":"not found"}`, http.StatusNotFound)
	}))
	t.Cleanup(server.Close)

	client := newAPIClient("api-key")
	client.baseURL = server.URL

	_, err := client.getInstance(context.Background(), "inst_missing")
	var responseError *apiError
	require.ErrorAs(t, err, &responseError)
	require.Equal(t, http.StatusNotFound, responseError.statusCode)
	require.Contains(t, responseError.body, "not found")
}

func TestIsUninformativeError(t *testing.T) {
	t.Parallel()

	badJSON := json.Unmarshal([]byte("not json"), &struct{}{})
	require.Error(t, badJSON)

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "rate limited", err: &apiError{statusCode: http.StatusTooManyRequests}, want: true},
		{name: "rejected credentials", err: &apiError{statusCode: http.StatusUnauthorized}, want: true},
		{name: "forbidden", err: fmt.Errorf("get ssh info: %w", &apiError{statusCode: http.StatusForbidden}), want: true},
		{name: "request failed", err: &url.Error{Op: "Get", URL: defaultAPIURL, Err: errors.New("connection reset by peer")}, want: true},
		{name: "response cut off", err: io.ErrUnexpectedEOF, want: true},
		{name: "canceled", err: context.Canceled, want: true},
		{name: "deadline passed", err: fmt.Errorf("wait: %w", context.DeadlineExceeded), want: true},
		{name: "not found", err: &apiError{statusCode: http.StatusNotFound}, want: false},
		{name: "server error", err: &apiError{statusCode: http.StatusInternalServerError}, want: true},
		{name: "service unavailable", err: fmt.Errorf("get ssh info: %w", &apiError{statusCode: http.StatusServiceUnavailable}), want: true},
		{name: "conflict", err: &apiError{statusCode: http.StatusConflict}, want: false},
		{name: "bad JSON", err: badJSON, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isUninformativeError(tt.err))
		})
	}
}

func TestAPIClientRetriesOnlyRateLimitedSSHLookups(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		status    int
		wantCalls int32
	}{
		{name: "rate limited", status: http.StatusTooManyRequests, wantCalls: sshRateLimitRetries + 1},
		{name: "server error", status: http.StatusInternalServerError, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				http.Error(writer, "error", tt.status)
			}))
			t.Cleanup(server.Close)

			client := newAPIClient("api-key")
			client.baseURL = server.URL
			client.rateLimitRetryDelay = 0

			_, err := client.getSSHInfo(context.Background(), "inst_test")
			var responseError *apiError
			require.ErrorAs(t, err, &responseError)
			require.Equal(t, tt.status, responseError.statusCode)
			require.Equal(t, tt.wantCalls, calls.Load())
		})
	}
}

func TestAPIClientStopsRateLimitRetryWhenContextEnds(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, rateLimitedBody, http.StatusTooManyRequests)
	}))
	t.Cleanup(server.Close)

	client := newAPIClient("api-key")
	client.baseURL = server.URL
	client.rateLimitRetryDelay = time.Hour

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	t.Cleanup(cancel)

	_, err := client.getSSHInfo(ctx, "inst_test")
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func writeJSON(t *testing.T, writer http.ResponseWriter, value any) {
	t.Helper()
	writer.Header().Set("Content-Type", "application/json")
	require.NoError(t, json.NewEncoder(writer).Encode(value))
}

func pointerTo[T any](value T) *T {
	return &value
}
