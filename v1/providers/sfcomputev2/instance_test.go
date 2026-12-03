package v2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/brevdev/cloud/v1"
	"github.com/stretchr/testify/require"
)

const (
	sshDetailsNotAvailableBody = `{"error":{"type":"not_found","message":"SSH details not currently available"}}`
	rateLimitedBody            = `{"error":{"type":"rate_limited","message":"Too many requests. Retry after 1 seconds."}}`
)

func TestNormalizeTerminateInstanceErrorTreatsNotFoundAsAlreadyGone(t *testing.T) {
	t.Parallel()

	providerErr := fmt.Errorf("release instance: %w", &apiError{
		statusCode: http.StatusNotFound,
		body:       `{"error":"not found"}`,
	})

	err := normalizeTerminateInstanceError(providerErr)

	require.ErrorIs(t, err, v1.ErrInstanceNotFound)
	var responseErr *apiError
	require.False(t, errors.As(err, &responseErr))
}

func TestNormalizeTerminateInstanceErrorPreservesRetryableFailure(t *testing.T) {
	t.Parallel()

	providerErr := errors.New("provider rate limited")

	err := normalizeTerminateInstanceError(providerErr)

	require.ErrorIs(t, err, providerErr)
}

func TestMakeSFCNameIsDeterministic(t *testing.T) {
	t.Parallel()

	tags := v1.Tags{"dev-plane-x-environmentId": "p82qfn5qs"}

	first := makeSFCName("inst-2toqsvHXfalevkjPXY2QNJZL9HF", tags)
	second := makeSFCName("inst-2toqsvHXfalevkjPXY2QNJZL9HF", tags)

	require.Equal(t, first, second)
}

func TestMakeSFCNameIsUniquePerInstance(t *testing.T) {
	t.Parallel()

	// Same environment, two instances: re-provisioning must not reuse the previous name.
	tags := v1.Tags{"dev-plane-x-environmentId": "p82qfn5qs"}

	first := makeSFCName("inst-2toqsvHXfalevkjPXY2QNJZL9HF", tags)
	second := makeSFCName("inst-2gAgPPd3QC1nmSjaWg8kc7UfyDx", tags)

	require.NotEqual(t, first, second)
}

func TestIsSSHDetailsPending(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	notFound := fmt.Errorf("get ssh info: %w", &apiError{statusCode: http.StatusNotFound, body: sshDetailsNotAvailableBody})
	serverError := &apiError{statusCode: http.StatusInternalServerError, body: "internal error"}

	tests := []struct {
		name      string
		err       error
		createdAt time.Time
		want      bool
	}{
		{name: "404 for a new instance", err: notFound, createdAt: now.Add(-time.Minute), want: true},
		{name: "404 just before the window ends", err: notFound, createdAt: now.Add(-sshDetailsPendingWindow + time.Second), want: true},
		{name: "404 once the window has ended", err: notFound, createdAt: now.Add(-sshDetailsPendingWindow), want: false},
		{name: "server error for a new instance", err: serverError, createdAt: now.Add(-time.Minute), want: false},
		{name: "transport error for a new instance", err: errors.New("connection reset"), createdAt: now.Add(-time.Minute), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isSSHDetailsPending(tt.err, tt.createdAt.Unix(), now))
		})
	}
}

func TestListInstancesKeepsNewInstanceWithoutSSHDetailsAsPending(t *testing.T) {
	t.Parallel()

	recently := time.Now().Add(-time.Minute).Unix()
	listed := []instanceResponse{
		{ID: "inst_starting", Status: instanceStatusRunning, CreatedAt: recently},
		{ID: "inst_ready", Status: instanceStatusRunning, CreatedAt: recently},
		{ID: "inst_old", Status: instanceStatusRunning, CreatedAt: time.Now().Add(-2 * sshDetailsPendingWindow).Unix()},
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/integrations/brev/v1/instances":
			writeJSON(t, writer, listInstancesResponse{Data: listed})
		case "/integrations/brev/v1/instances/inst_ready/ssh":
			writeJSON(t, writer, instanceSSHInfo{Hostname: "192.0.2.1", Port: 2222})
		default:
			http.Error(writer, sshDetailsNotAvailableBody, http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	instances, err := newTestSFCClient(server.URL).ListInstances(context.Background(), v1.ListInstancesArgs{})
	require.NoError(t, err)

	byID := map[v1.CloudProviderInstanceID]v1.Instance{}
	for _, instance := range instances {
		byID[instance.CloudID] = instance
	}
	require.Equal(t, v1.LifecycleStatusPending, byID["inst_starting"].Status.LifecycleStatus)
	require.Empty(t, byID["inst_starting"].PublicIP)
	require.Equal(t, v1.LifecycleStatusRunning, byID["inst_ready"].Status.LifecycleStatus)
	require.Equal(t, "192.0.2.1", byID["inst_ready"].PublicIP)
	require.Equal(t, 2222, byID["inst_ready"].SSHPort)
	require.NotContains(t, byID, v1.CloudProviderInstanceID("inst_old"))
}

func TestListInstancesFailsInsteadOfDroppingInstanceOnUninformativeSSHError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		respond func(t *testing.T, writer http.ResponseWriter)
	}{
		{name: "rate limited", respond: respondWithStatus(http.StatusTooManyRequests)},
		{name: "rejected credentials", respond: respondWithStatus(http.StatusUnauthorized)},
		{name: "server error", respond: respondWithStatus(http.StatusInternalServerError)},
		{name: "service unavailable", respond: respondWithStatus(http.StatusServiceUnavailable)},
		{name: "connection dropped", respond: func(t *testing.T, writer http.ResponseWriter) {
			hijacker, ok := writer.(http.Hijacker)
			require.True(t, ok)
			conn, _, err := hijacker.Hijack()
			require.NoError(t, err)
			require.NoError(t, conn.Close())
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := newTestSFCClient(newFailingSSHServer(t, tt.respond).URL)
			client.client.rateLimitRetryDelay = 0

			instances, err := client.ListInstances(context.Background(), v1.ListInstancesArgs{})
			require.ErrorContains(t, err, "inst_failing")
			require.Nil(t, instances)
		})
	}
}

func TestListInstancesFailsWhenRequestIsCanceledPartWayThroughList(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var sshCalls atomic.Int32
	old := time.Now().Add(-2 * sshDetailsPendingWindow).Unix()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case brevAPIPath + "/instances":
			writeJSON(t, writer, listInstancesResponse{Data: []instanceResponse{
				{ID: "inst_ready", Status: instanceStatusRunning, CreatedAt: old},
				{ID: "inst_canceled", Status: instanceStatusRunning, CreatedAt: old},
			}})
		case brevAPIPath + "/instances/inst_ready/ssh":
			sshCalls.Add(1)
			writeJSON(t, writer, instanceSSHInfo{Hostname: "192.0.2.1", Port: 22})
		case brevAPIPath + "/instances/inst_canceled/ssh":
			sshCalls.Add(1)
			cancel()
			select {
			case <-request.Context().Done():
			case <-time.After(5 * time.Second):
			}
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(server.Close)

	client := newTestSFCClient(server.URL)
	client.failedListDelay = time.Minute

	start := time.Now()
	instances, err := client.ListInstances(ctx, v1.ListInstancesArgs{})
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "inst_canceled")
	require.Nil(t, instances)
	require.Equal(t, int32(2), sshCalls.Load())
	require.Less(t, time.Since(start), 10*time.Second)
}

func TestMakeClientWaitsOnePollIntervalBeforeFailingList(t *testing.T) {
	t.Parallel()

	cloudClient, err := NewSFCCredentialV2("cloud-cred", "api-key", "account", "workspace").MakeClient(context.Background(), "")
	require.NoError(t, err)
	client, ok := cloudClient.(*SFCClientV2)
	require.True(t, ok)
	require.Equal(t, client.GetInstancePollTime(), client.failedListDelay)
}

func TestListInstancesLogsWarnBeforeFailingList(t *testing.T) {
	t.Parallel()

	logger := &recordingLogger{}
	client := newTestSFCClient(newFailingSSHServer(t, respondWithStatus(http.StatusServiceUnavailable)).URL)
	client.logger = logger

	_, err := client.ListInstances(context.Background(), v1.ListInstancesArgs{})
	require.Error(t, err)
	require.Len(t, logger.warns, 1)
	require.Equal(t, "sfcv2: ListInstances failing list due to SSH error", logger.warns[0].msg)
	require.Equal(t, "inst_failing", logger.warns[0].fields["instanceID"])
	require.Contains(t, logger.warns[0].fields["error"], "status 503")
}

func TestListInstancesWaitsBeforeFailingList(t *testing.T) {
	t.Parallel()

	client := newTestSFCClient(newFailingSSHServer(t, respondWithStatus(http.StatusInternalServerError)).URL)
	client.failedListDelay = 100 * time.Millisecond

	start := time.Now()
	instances, err := client.ListInstances(context.Background(), v1.ListInstancesArgs{})
	require.ErrorContains(t, err, "inst_failing")
	require.Nil(t, instances)
	require.GreaterOrEqual(t, time.Since(start), 100*time.Millisecond)
}

func TestListInstancesDropsInstanceOnOtherSSHErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		respond func(t *testing.T, writer http.ResponseWriter)
	}{
		{name: "bad request", respond: respondWithStatus(http.StatusBadRequest)},
		{name: "bad JSON", respond: func(_ *testing.T, writer http.ResponseWriter) {
			_, _ = writer.Write([]byte("not json"))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := newTestSFCClient(newFailingSSHServer(t, tt.respond).URL)

			instances, err := client.ListInstances(context.Background(), v1.ListInstancesArgs{})
			require.NoError(t, err)
			require.Len(t, instances, 1)
			require.Equal(t, v1.CloudProviderInstanceID("inst_ready"), instances[0].CloudID)
		})
	}
}

func TestListInstancesFailsOnConversionError(t *testing.T) {
	original := h100InstanceTypeMetadata
	t.Cleanup(func() {
		h100InstanceTypeMetadata = original
	})
	h100InstanceTypeMetadata.diskBytes = v1.NewBytes(math.MaxInt64, v1.Exabyte)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case brevAPIPath + "/instances":
			writeJSON(t, writer, listInstancesResponse{Data: []instanceResponse{
				{ID: "inst_ready", Status: instanceStatusRunning, CreatedAt: time.Now().Add(-2 * sshDetailsPendingWindow).Unix()},
			}})
		case brevAPIPath + "/instances/inst_ready/ssh":
			writeJSON(t, writer, instanceSSHInfo{Hostname: "192.0.2.1", Port: 22})
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(server.Close)

	instances, err := newTestSFCClient(server.URL).ListInstances(context.Background(), v1.ListInstancesArgs{})
	require.ErrorContains(t, err, "convert instance inst_ready")
	require.Nil(t, instances)
}

func TestListInstancesKeepsRunningInstanceAfterRateLimitedSSHLookup(t *testing.T) {
	t.Parallel()

	var sshCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case brevAPIPath + "/instances":
			writeJSON(t, writer, listInstancesResponse{Data: []instanceResponse{
				{ID: "inst_running", Status: instanceStatusRunning, CreatedAt: time.Now().Add(-2 * sshDetailsPendingWindow).Unix()},
			}})
		case brevAPIPath + "/instances/inst_running/ssh":
			if sshCalls.Add(1) == 1 {
				http.Error(writer, rateLimitedBody, http.StatusTooManyRequests)
				return
			}
			writeJSON(t, writer, instanceSSHInfo{Hostname: "192.0.2.1", Port: 22})
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(server.Close)

	client := newTestSFCClient(server.URL)
	client.client.rateLimitRetryDelay = 0

	instances, err := client.ListInstances(context.Background(), v1.ListInstancesArgs{})
	require.NoError(t, err)
	require.Len(t, instances, 1)
	require.Equal(t, v1.LifecycleStatusRunning, instances[0].Status.LifecycleStatus)
	require.Equal(t, "192.0.2.1", instances[0].PublicIP)
	require.Equal(t, int32(2), sshCalls.Load())
}

func TestGetInstanceReportsNewInstanceWithoutSSHDetailsAsPending(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/integrations/brev/v1/instances/inst_starting" {
			writeJSON(t, writer, instanceResponse{ID: "inst_starting", Status: instanceStatusRunning, CreatedAt: time.Now().Add(-time.Minute).Unix()})
			return
		}
		http.Error(writer, sshDetailsNotAvailableBody, http.StatusNotFound)
	}))
	t.Cleanup(server.Close)

	instance, err := newTestSFCClient(server.URL).GetInstance(context.Background(), "inst_starting")
	require.NoError(t, err)
	require.Equal(t, v1.LifecycleStatusPending, instance.Status.LifecycleStatus)
	require.Empty(t, instance.PublicIP)
}

func newFailingSSHServer(t *testing.T, respond func(t *testing.T, writer http.ResponseWriter)) *httptest.Server {
	t.Helper()

	old := time.Now().Add(-2 * sshDetailsPendingWindow).Unix()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case brevAPIPath + "/instances":
			writeJSON(t, writer, listInstancesResponse{Data: []instanceResponse{
				{ID: "inst_ready", Status: instanceStatusRunning, CreatedAt: old},
				{ID: "inst_failing", Status: instanceStatusRunning, CreatedAt: old},
			}})
		case brevAPIPath + "/instances/inst_ready/ssh":
			writeJSON(t, writer, instanceSSHInfo{Hostname: "192.0.2.1", Port: 22})
		default:
			respond(t, writer)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func respondWithStatus(status int) func(*testing.T, http.ResponseWriter) {
	return func(_ *testing.T, writer http.ResponseWriter) {
		http.Error(writer, http.StatusText(status), status)
	}
}

type recordedLog struct {
	msg    string
	fields map[string]any
}

type recordingLogger struct {
	v1.NoopLogger
	warns []recordedLog
}

func (l *recordingLogger) Warn(_ context.Context, msg string, fields ...v1.Field) {
	entry := recordedLog{msg: msg, fields: make(map[string]any, len(fields))}
	for _, field := range fields {
		entry.fields[field.Key] = field.Value
	}
	l.warns = append(l.warns, entry)
}

func newTestSFCClient(baseURL string) *SFCClientV2 {
	client := newAPIClient("api-key")
	client.baseURL = baseURL
	return &SFCClientV2{
		refID:        "cloud-cred",
		organization: "account",
		workspace:    "workspace",
		client:       client,
		logger:       &v1.NoopLogger{},
	}
}
