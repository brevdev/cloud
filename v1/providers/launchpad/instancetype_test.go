package v1

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/brevdev/cloud/internal/validation"
	v1 "github.com/brevdev/cloud/v1"
	openapi "github.com/brevdev/cloud/v1/providers/launchpad/gen/launchpad"
)

func TestGetInstanceTypes(t *testing.T) {
	t.Parallel()
	checkSkip(t)
	apiKey := getAPIKey()

	config := validation.ProviderConfig{
		Credential: NewLaunchpadCredential("brev-cloud-sdk-test", apiKey, "https://stage.launchpad.api.nvidia.com"),
	}

	client, err := config.Credential.MakeClient(context.Background(), config.Location)
	if err != nil {
		t.Fatalf("failed to make client: %v", err)
	}

	instanceTypes, err := client.GetInstanceTypes(context.Background(), v1.GetInstanceTypeArgs{
		Locations: []string{"all"},
	})
	if err != nil {
		t.Fatalf("failed to get instance types: %v", err)
	}

	t.Logf("instance types: %v", instanceTypes)
}

func TestGetInstanceTypesDeduplicatesLaunchpadCatalog(t *testing.T) {
	t.Parallel()

	nvme := openapi.InstanceTypeStorage{Type: "nvme", SizeGb: 100}
	ssd := openapi.InstanceTypeStorage{Type: "ssd", SizeGb: 500}
	largerSSD := openapi.InstanceTypeStorage{Type: "ssd", SizeGb: 1000}
	smaller := openapi.InstanceType{
		Cloud:      "dmz",
		Capacity:   map[string]int32{"pdx": 1, "iad": 1},
		Gpu:        openapi.InstanceTypeGpu{Family: "gh200", Count: 1, InterconnectionType: "sxm"},
		SystemArch: openapi.SystemArchARM64,
		Storage:    []openapi.InstanceTypeStorage{ssd, nvme, ssd},
	}
	larger := smaller
	larger.Capacity = map[string]int32{"pdx": 1}
	larger.Storage = []openapi.InstanceTypeStorage{nvme, ssd, ssd, ssd, ssd, largerSSD}
	smaller.Storage = append(smaller.Storage, openapi.InstanceTypeStorage{Type: "ssd", SizeGb: 250})

	for _, offers := range [][]openapi.InstanceType{
		{larger, smaller},
		{smaller, larger},
	} {
		response, err := json.Marshal(openapi.PaginatedInstanceTypeList{Results: offers})
		require.NoError(t, err)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(response)
		}))
		t.Cleanup(server.Close)
		client, err := NewLaunchpadClient(*NewLaunchpadCredential("test", "test", server.URL))
		require.NoError(t, err)

		types, err := client.GetInstanceTypes(t.Context(), v1.GetInstanceTypeArgs{})
		require.NoError(t, err)
		require.Len(t, types, 2)
		for _, it := range types {
			groupedSSD := v1.Storage{Type: "ssd", Count: 2, Size: gbToBytes(500), SizeBytes: v1.NewBytes(500, v1.Gigabyte)}
			if it.Location == "pdx" {
				require.Len(t, it.SupportedStorage, 2)
				require.Equal(t, groupedSSD, it.SupportedStorage[1])
			} else {
				require.Equal(t, "iad", it.Location)
				require.Len(t, it.SupportedStorage, 3)
				require.Equal(t, groupedSSD, it.SupportedStorage[2])
			}
			require.Equal(t, "nvme", it.SupportedStorage[0].Type)
			require.EqualValues(t, 1, it.SupportedStorage[0].Count)
		}
		require.NotEqual(t, types[0].ID, types[1].ID)
	}
}

func TestInstanceTypeInfo(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name             string
		instanceType     string
		instanceTypeInfo instanceTypeInfo
	}{
		{
			name:         "valid instance type",
			instanceType: "nebius.l4x1.pcie.public",
			instanceTypeInfo: instanceTypeInfo{
				cloud:             "nebius",
				gpuName:           "l4",
				gpuCount:          1,
				gpuNetworkDetails: "pcie",
				workshopID:        "public",
			},
		},
		{
			name:         "valid instance type",
			instanceType: "oci.b200x8.sxm6.dgxc",
			instanceTypeInfo: instanceTypeInfo{
				cloud:             "oci",
				gpuName:           "b200",
				gpuCount:          8,
				gpuNetworkDetails: "sxm6",
				workshopID:        "dgxc",
			},
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			instanceTypeInfo, err := getInstanceTypeInfo(tt.instanceType)
			if err != nil {
				t.Fatalf("failed to get instance type info: %v", err)
			}

			// validate instance type info
			require.Equal(t, tt.instanceTypeInfo, instanceTypeInfo)

			// validate round trip
			instanceTypeValue := makeInstanceTypeName(tt.instanceTypeInfo)
			require.Equal(t, tt.instanceType, instanceTypeValue)
		})
	}
}

func TestLaunchpadGpusToGpusUsesNominalGB(t *testing.T) {
	t.Parallel()

	gpus := launchpadGpusToGpus([]openapi.InstanceTypeGpu{{MemoryGb: 48}})

	require.Len(t, gpus, 1)
	require.Equal(t, v1.NewBytes(48, v1.Gigabyte), gpus[0].MemoryBytes)
}

func TestMakeGenericInstanceTypeID(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		instanceType   v1.InstanceType
		instanceTypeID v1.InstanceTypeID
	}{
		{
			name: "existing ID",
			instanceType: v1.InstanceType{
				ID:           "abc123",
				Location:     "foo",
				AvailableAzs: []string{"bar"},
				Type:         "baz",
			},
			instanceTypeID: "abc123",
		},
		{
			name: "no available azs",
			instanceType: v1.InstanceType{
				Location: "us-east-1",
				Type:     "a100",
			},
			instanceTypeID: "us-east-1-noSub-a100",
		},
		{
			name: "available azs",
			instanceType: v1.InstanceType{
				Location:     "us-east-1",
				Type:         "a100",
				AvailableAzs: []string{"us-east-1a"},
			},
			instanceTypeID: "us-east-1-us-east-1a-a100",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			instanceTypeID := v1.MakeGenericInstanceTypeID(tt.instanceType)
			require.Equal(t, tt.instanceTypeID, instanceTypeID)
		})
	}
}
