package v1

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/brevdev/cloud/v1"
	openapi "github.com/brevdev/cloud/v1/providers/shadeform/gen/shadeform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

const providerInstanceInfoPath = "/instances/provider-id/info"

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
		case providerInstanceInfoPath:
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

func TestCreateInstanceRentalTypeFollowsInstanceType(t *testing.T) {
	for _, spotSKU := range []bool{false, true} {
		rentalType := "on_demand"
		instanceType := "excesssupply_A100_80GB"
		if spotSKU {
			rentalType = "spot"
			instanceType += "_spot"
		}
		t.Run(rentalType, func(t *testing.T) {
			data := shadeformInstanceJSON(t, "creating", "", rentalType)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/instances/create":
					var req map[string]interface{}
					require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					assert.Equal(t, "A100_80GB", req["shade_instance_type"])
					assert.Equal(t, true, req["shade_cloud"])
					if spotSKU {
						assert.Equal(t, "spot", req["rental_type"])
					} else {
						assert.NotContains(t, req, "rental_type")
					}
					_, _ = w.Write([]byte(`{"id":"provider-id"}`))
				case providerInstanceInfoPath:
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
			instance, err := client.CreateInstance(context.Background(), v1.CreateInstanceAttrs{
				InstanceType: instanceType,
				UseSpot:      !spotSKU,
				RefID:        "ref",
				Location:     "us-central-1",
			})
			require.NoError(t, err)
			assert.Equal(t, spotSKU, instance.Spot)
		})
	}
}

func testSSHPublicKey(t *testing.T) string {
	t.Helper()
	publicKey, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	sshKey, err := ssh.NewPublicKey(publicKey)
	require.NoError(t, err)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshKey)))
}

func shadeformSSHKeysJSON(t *testing.T, keys ...openapi.SshKey) string {
	t.Helper()
	data, err := json.Marshal(openapi.SshKeysResponse{SshKeys: keys})
	require.NoError(t, err)
	return string(data)
}

func TestCreateInstanceSSHKey(t *testing.T) {
	userKey := testSSHPublicKey(t)
	otherKey := testSSHPublicKey(t)
	nameInUse := `{"error_code":"ALREADY_IN_USE","error":"There is already an SSH Key with name [ref]"}`

	for _, tc := range []struct {
		name       string
		addStatus  int
		addBody    string
		listBody   string // empty means the key list must not be requested
		wantKeyID  string
		wantErrMsg string
	}{
		{
			name:      "new key",
			addStatus: http.StatusOK,
			addBody:   `{"id":"new-key-id"}`,
			wantKeyID: "new-key-id",
		},
		{
			// An earlier region saved the key, then ran out of stock.
			name:      "name in use reuses existing key",
			addStatus: http.StatusConflict,
			addBody:   nameInUse,
			listBody: shadeformSSHKeysJSON(t,
				openapi.SshKey{Id: "other-key-id", Name: "other", PublicKey: otherKey},
				openapi.SshKey{Id: "existing-key-id", Name: "ref", PublicKey: userKey + " saved-comment"},
			),
			wantKeyID: "existing-key-id",
		},
		{
			name:       "name in use with a different public key",
			addStatus:  http.StatusConflict,
			addBody:    nameInUse,
			listBody:   shadeformSSHKeysJSON(t, openapi.SshKey{Id: "existing-key-id", Name: "ref", PublicKey: otherKey}),
			wantErrMsg: `SSH key "ref" already exists with a different public key`,
		},
		{
			name:       "name in use but missing from list",
			addStatus:  http.StatusConflict,
			addBody:    nameInUse,
			listBody:   shadeformSSHKeysJSON(t),
			wantErrMsg: `SSH key "ref" already exists but is not in the SSH key list`,
		},
		{
			name:       "other add error",
			addStatus:  http.StatusInternalServerError,
			addBody:    `{"error":"boom"}`,
			wantErrMsg: "500 Internal Server Error",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := shadeformInstanceJSON(t, "creating", "", "on_demand")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/sshkeys/add":
					var req map[string]interface{}
					require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					assert.Equal(t, "ref", req["name"])
					w.WriteHeader(tc.addStatus)
					_, _ = w.Write([]byte(tc.addBody))
				case "/sshkeys":
					if tc.listBody == "" {
						t.Errorf("unexpected SSH key list request")
					}
					_, _ = w.Write([]byte(tc.listBody))
				case "/instances/create":
					if tc.wantErrMsg != "" {
						t.Errorf("instance create should not be called")
					}
					var req map[string]interface{}
					require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					assert.Equal(t, tc.wantKeyID, req["ssh_key_id"])
					_, _ = w.Write([]byte(`{"id":"provider-id"}`))
				case providerInstanceInfoPath:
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

			_, err := client.CreateInstance(context.Background(), v1.CreateInstanceAttrs{
				InstanceType: "excesssupply_A100_80GB",
				RefID:        "ref",
				Location:     "us-central-1",
				PublicKey:    userKey + " user@laptop",
			})
			if tc.wantErrMsg != "" {
				require.ErrorContains(t, err, tc.wantErrMsg)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestAddSSHKeyWithoutResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.Close()
	config := openapi.NewConfiguration()
	config.Servers = openapi.ServerConfigurations{{URL: server.URL}}
	client := NewShadeformClient("cred", "key")
	client.client = openapi.NewAPIClient(config)

	_, err := client.addSSHKey(context.Background(), "ref", testSSHPublicKey(t))
	require.ErrorContains(t, err, "failed to add SSH Key")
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
