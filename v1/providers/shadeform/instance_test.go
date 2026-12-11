package v1

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	v1 "github.com/brevdev/cloud/v1"
	openapi "github.com/brevdev/cloud/v1/providers/shadeform/gen/shadeform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func shadeformInstanceJSON(t *testing.T, status, details, rentalType string) []byte {
	t.Helper()
	instance := openapi.InstanceInfoResponse{
		Id: "provider-id", Cloud: "excesssupply", Region: "us-central-1",
		ShadeInstanceType: "A100_80GB", Name: "ref_test", Status: openapi.Status(status),
		StatusDetails: &details, Tags: []string{"refID=ref", "cloudCredRefID=cred"},
		AdditionalProperties: map[string]interface{}{"rental_terms": map[string]interface{}{"rental_type": rentalType, "ending_at": nil}},
	}
	data, err := json.Marshal(instance)
	require.NoError(t, err)
	return data
}

func TestInstanceRentalAndPreemption(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status, details, rentalType string
		want                        v1.LifecycleStatus
	}{
		{"active", "", "spot", v1.LifecycleStatusRunning},
		{"deleting", "preempted", "spot", v1.LifecycleStatusPreempting},
		{"deleted", "preempted", "spot", v1.LifecycleStatusPreempted},
		{"deleting", "", "spot", v1.LifecycleStatusTerminating},
		{"deleted", "", "spot", v1.LifecycleStatusTerminated},
		{"deleted", "error", "spot", v1.LifecycleStatusTerminated},
		{"active", "", "on_demand", v1.LifecycleStatusRunning},
		{"active", "", "", v1.LifecycleStatusRunning},
	} {
		t.Run(tc.status+"/"+tc.details+"/"+tc.rentalType, func(t *testing.T) {
			t.Parallel()
			client := NewShadeformClient("cred", "key")
			data := shadeformInstanceJSON(t, tc.status, tc.details, tc.rentalType)
			var info openapi.InstanceInfoResponse
			var listed openapi.Instance
			require.NoError(t, json.Unmarshal(data, &info))
			require.NoError(t, json.Unmarshal(data, &listed))
			fromInfo, err := client.convertInstanceInfoResponseToV1Instance(info)
			require.NoError(t, err)
			fromList, err := client.convertShadeformInstanceToV1Instance(listed)
			require.NoError(t, err)
			for _, instance := range []*v1.Instance{fromInfo, fromList} {
				assert.Equal(t, tc.want, instance.Status.LifecycleStatus)
				assert.Equal(t, tc.rentalType == "spot", instance.Spot)
				assert.Equal(t, fromInfo.InstanceTypeID, instance.InstanceTypeID)
			}
		})
	}
}

func TestGetReclaimedInstanceAfterItDisappearsFromList(t *testing.T) {
	data := shadeformInstanceJSON(t, "deleted", "preempted", "spot")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/instances":
			_, _ = w.Write([]byte(`{"instances":[]}`))
		case "/instances/provider-id/info":
			_, _ = w.Write(data)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client := NewShadeformClient("cred", "key")
	config := openapi.NewConfiguration()
	config.Servers = openapi.ServerConfigurations{{URL: server.URL}}
	client.client = openapi.NewAPIClient(config)
	instances, err := client.ListInstances(context.Background(), v1.ListInstancesArgs{})
	require.NoError(t, err)
	require.Empty(t, instances)
	instance, err := client.GetInstance(context.Background(), "provider-id")
	require.NoError(t, err)
	assert.Equal(t, v1.LifecycleStatusPreempted, instance.Status.LifecycleStatus)
}

func TestCreateInstanceRentalType(t *testing.T) {
	for _, spot := range []bool{false, true} {
		t.Run(map[bool]string{false: "on_demand", true: "spot"}[spot], func(t *testing.T) {
			rentalType := "on_demand"
			instanceType := "excesssupply_A100_80GB"
			if spot {
				rentalType = "spot"
				instanceType += "_spot"
			}
			data := shadeformInstanceJSON(t, "creating", "", rentalType)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/instances/create":
					var req map[string]interface{}
					require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					assert.Equal(t, "A100_80GB", req["shade_instance_type"])
					assert.Equal(t, true, req["shade_cloud"])
					if spot {
						assert.Equal(t, "spot", req["rental_type"])
					} else {
						assert.NotContains(t, req, "rental_type")
					}
					_, _ = w.Write([]byte(`{"id":"provider-id"}`))
				case "/instances/provider-id/info":
					_, _ = w.Write(data)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			client := NewShadeformClient("cred", "key")
			config := openapi.NewConfiguration()
			config.Servers = openapi.ServerConfigurations{{URL: server.URL}}
			client.client = openapi.NewAPIClient(config)
			instance, err := client.CreateInstance(context.Background(), v1.CreateInstanceAttrs{InstanceType: instanceType, UseSpot: spot, RefID: "ref", Location: "us-central-1"})
			require.NoError(t, err)
			assert.Equal(t, spot, instance.Spot)
		})
	}
}

func TestCreateInstanceRejectsMismatchedSpotSelection(t *testing.T) {
	client := NewShadeformClient("cred", "key")
	for _, attrs := range []v1.CreateInstanceAttrs{
		{InstanceType: "excesssupply_A100_spot"},
		{InstanceType: "excesssupply_A100", UseSpot: true},
	} {
		_, err := client.CreateInstance(context.Background(), attrs)
		require.ErrorContains(t, err, "spot selection must match")
	}
}

func TestGetInstanceNotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	config := openapi.NewConfiguration()
	config.Servers = openapi.ServerConfigurations{{URL: server.URL}}
	client := NewShadeformClient("cred", "key")
	client.client = openapi.NewAPIClient(config)
	_, err := client.GetInstance(context.Background(), "missing-id")
	require.ErrorIs(t, err, v1.ErrInstanceNotFound)
}

func TestTerminateInstance(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNotFound, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
			}))
			defer server.Close()
			config := openapi.NewConfiguration()
			config.Servers = openapi.ServerConfigurations{{URL: server.URL}}
			client := NewShadeformClient("cred", "key")
			client.client = openapi.NewAPIClient(config)

			err := client.TerminateInstance(context.Background(), "instance-id")
			if status == http.StatusServiceUnavailable {
				require.ErrorContains(t, err, "503 Service Unavailable")
				return
			}
			require.NoError(t, err)
		})
	}
}
