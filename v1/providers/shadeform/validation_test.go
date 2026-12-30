package v1

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/brevdev/cloud/internal/validation"

	"github.com/brevdev/cloud/internal/ssh"
	v1 "github.com/brevdev/cloud/v1"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestValidationFunctions(t *testing.T) {
	t.Parallel()
	checkSkip(t)
	apiKey := getAPIKey()

	config := validation.ProviderConfig{
		Credential: NewShadeformCredential("validation-test", apiKey),
		StableIDs:  []v1.InstanceTypeID{"verda_B200_helsinki-finland-5", "massedcompute_L40_desmoines-usa-1"},
	}

	validation.RunValidationSuite(t, config)
}

func TestInstanceLifecycleValidation(t *testing.T) {
	t.Parallel()
	checkSkip(t)
	apiKey := getAPIKey()

	config := validation.ProviderConfig{
		Credential: NewShadeformCredential("validation-test", apiKey),
	}

	validation.RunInstanceLifecycleValidation(t, config)
}

func TestInstanceTypeFilter(t *testing.T) {
	checkSkip(t)
	apiKey := getAPIKey()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)

	client := NewShadeformClient("validation-test", apiKey)
	client.WithConfiguration(Configuration{
		AllowedInstanceTypes: map[string]map[string]bool{
			"hyperstack": {
				"A4000": true,
			},
		},
	})

	types, err := client.GetInstanceTypes(ctx, v1.GetInstanceTypeArgs{})
	require.NoError(t, err)
	require.NotEmpty(t, types, "Should have instance types")
	require.True(t, len(types) == 1, "Instance types should return only one entry")
	require.True(t, types[0].Type == "hyperstack_A4000", "returned instance type does not match expectations")

	if !types[0].IsAvailable {
		return
	}

	instance, err := client.CreateInstance(ctx, v1.CreateInstanceAttrs{
		RefID:        uuid.New().String(),
		InstanceType: types[0].Type,
		Location:     types[0].Location,
		PublicKey:    ssh.GetTestPublicKey(),
		Name:         "test_name",
		FirewallRules: v1.FirewallRules{
			EgressRules: []v1.FirewallRule{
				{
					ID:       "test-rule1",
					FromPort: 80,
					ToPort:   8080,
					IPRanges: []string{"127.0.0.1", "10.0.0.0/24"},
				},
				{
					ID:       "test-rule2",
					FromPort: 5432,
					ToPort:   5432,
					IPRanges: []string{"127.0.0.1", "10.0.0.0/24"},
				},
			},
			IngressRules: []v1.FirewallRule{
				{
					ID:       "test-rule3",
					FromPort: 80,
					ToPort:   8080,
					IPRanges: []string{"127.0.0.1", "10.0.0.0/24"},
				},
				{
					ID:       "test-rule4",
					FromPort: 5432,
					ToPort:   5432,
					IPRanges: []string{"127.0.0.1", "10.0.0.0/24"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("ValidateCreateInstance failed: %v", err)
	}
	require.NotNil(t, instance)

	t.Run("ValidateSSHAccessible", func(t *testing.T) {
		err := v1.ValidateInstanceSSHAccessible(ctx, client, instance, ssh.GetTestPrivateKey())
		require.NoError(t, err, "ValidateSSHAccessible should pass")
	})

	t.Run("ValidateTerminateInstance", func(t *testing.T) {
		err := v1.ValidateTerminateInstance(ctx, client, instance)
		require.NoError(t, err, "ValidateTerminateInstance should pass")
	})
}

func TestHandleShadeformAPIErrorResponse(t *testing.T) {
	tests := []struct {
		name          string
		httpResp      *http.Response
		expectedError error
	}{
		{
			name:          "OutOfStockError",
			httpResp:      &http.Response{StatusCode: http.StatusConflict, Body: io.NopCloser(strings.NewReader(`{"error_code": "OUT_OF_STOCK", "error": "Out of stock"}`))},
			expectedError: v1.ErrInsufficientResources,
		},
		{
			name:          "OtherShadeformError",
			httpResp:      &http.Response{StatusCode: http.StatusConflict, Body: io.NopCloser(strings.NewReader(`{"error_code": "INTERNAL_SERVER_ERROR", "error": "Internal server error"}`))},
			expectedError: errors.New(`shadeform API error: error code: INTERNAL_SERVER_ERROR, error: Internal server error`),
		},
		{
			name:          "OtherHTTPError",
			httpResp:      &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader("error"))},
			expectedError: errors.New("shadeform HTTP error: [500], error"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := handleShadeformAPIErrorResponse(tt.httpResp)
			require.Contains(t, err.Error(), tt.expectedError.Error())
		})
	}
}

func TestOutOfStockError(t *testing.T) {
	checkSkip(t)
	apiKey := getAPIKey()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)

	client := NewShadeformClient("validation-test", apiKey)
	client.WithConfiguration(Configuration{})

	_, err := client.CreateInstance(ctx, v1.CreateInstanceAttrs{
		RefID:        uuid.New().String(),
		InstanceType: "datacrunch_H200x8",
		Location:     "abc123", // Put a region that is not valid
		PublicKey:    ssh.GetTestPublicKey(),
		Name:         "test_name",
		FirewallRules: v1.FirewallRules{
			EgressRules: []v1.FirewallRule{
				{
					ID:       "test-rule1",
					FromPort: 80,
					ToPort:   8080,
					IPRanges: []string{"127.0.0.1", "10.0.0.0/24"},
				},
				{
					ID:       "test-rule2",
					FromPort: 5432,
					ToPort:   5432,
					IPRanges: []string{"127.0.0.1", "10.0.0.0/24"},
				},
			},
			IngressRules: []v1.FirewallRule{
				{
					ID:       "test-rule3",
					FromPort: 80,
					ToPort:   8080,
					IPRanges: []string{"127.0.0.1", "10.0.0.0/24"},
				},
				{
					ID:       "test-rule4",
					FromPort: 5432,
					ToPort:   5432,
					IPRanges: []string{"127.0.0.1", "10.0.0.0/24"},
				},
			},
		},
	})
	if err == nil {
		t.Fatalf("ValidateCreateInstance failed: Should have resulted in an insufficientResourcesError")
	}
	require.True(t, errors.Is(err, v1.ErrInsufficientResources), "Error must be ErrInsufficientResources")
}

func TestOutOfStockErrorOnFallbackRegion(t *testing.T) {
	checkSkip(t)
	apiKey := getAPIKey()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)

	client := NewShadeformClient("validation-test", apiKey)
	client.WithConfiguration(Configuration{})

	// Every region a launch tries uses the same RefID, so the second attempt
	// finds the SSH key the first attempt saved before running out of stock.
	attrs := v1.CreateInstanceAttrs{
		RefID:        uuid.New().String(),
		InstanceType: "datacrunch_H200x8",
		Location:     "abc123", // Put a region that is not valid
		PublicKey:    ssh.GetTestPublicKey(),
		Name:         "test_name",
	}
	for attempt := 1; attempt <= 2; attempt++ {
		_, err := client.CreateInstance(ctx, attrs)
		require.ErrorIs(t, err, v1.ErrInsufficientResources, "attempt %d", attempt)
	}
}

func checkSkip(t *testing.T) {
	apiKey := getAPIKey()
	isValidationTest := os.Getenv("VALIDATION_TEST")
	if apiKey == "" && isValidationTest != "" {
		t.Fatal("SHADEFORM_API_KEY not set, but VALIDATION_TEST is set")
	} else if apiKey == "" && isValidationTest == "" {
		t.Skip("SHADEFORM_API_KEY not set, skipping shadeform validation tests")
	}
}

func getAPIKey() string {
	return os.Getenv("SHADEFORM_API_KEY")
}
