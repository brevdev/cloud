package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/alecthomas/units"
	"github.com/brevdev/cloud/internal/errors"
	v1 "github.com/brevdev/cloud/v1"
	openapi "github.com/brevdev/cloud/v1/providers/shadeform/gen/shadeform"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

const (
	hostname                 = "shadecloud"
	refIDTagName             = "refID"
	cloudCredRefIDTagName    = "cloudCredRefID" //nolint:gosec // not a secret
	instanceNameFormat       = "%v_%v"
	instanceNameSeparator    = "_"
	outOfStockErrorCode      = "OUT_OF_STOCK"
	sshKeyNameInUseErrorCode = "ALREADY_IN_USE"
	lifecycleStatusPreempted = "preempted"
)

var errSSHKeyNameInUse = errors.New("SSH key name is already in use")

type DefaultErrorResponse struct {
	ErrorCode string `json:"error_code"`
	Error     string `json:"error"`
}

func (c *ShadeformClient) CreateInstance(ctx context.Context, attrs v1.CreateInstanceAttrs) (*v1.Instance, error) { //nolint:gocyclo,funlen // ok
	authCtx := c.makeAuthContext(ctx)

	c.logger.Debug(ctx, "Creating instance", v1.LogField("instanceAttrs", attrs))
	// Check if the instance type is allowed by configuration
	allowed, _ := c.isInstanceTypeAllowed(attrs.InstanceType)
	if !allowed {
		return nil, errors.WrapAndTrace(fmt.Errorf("instance type: %v is not deployable", attrs.InstanceType))
	}

	sshKeyID := ""

	keyPairName := attrs.RefID
	if attrs.KeyPairName != nil {
		keyPairName = *attrs.KeyPairName
	}

	if keyPairName == "" {
		keyPairName = uuid.New().String()
		c.logger.Debug(ctx, "No key pair name provided, generating new one", v1.LogField("keyPairName", keyPairName))
	}

	if attrs.PublicKey != "" {
		var err error
		sshKeyID, err = c.ensureSSHKey(ctx, keyPairName, attrs.PublicKey)
		if err != nil {
			return nil, errors.WrapAndTrace(fmt.Errorf("failed to add SSH key: %w", err))
		}
	}

	region := attrs.Location
	cloud, shadeInstanceType, err := c.getShadeformCloudAndInstanceType(attrs.InstanceType)
	if err != nil {
		return nil, errors.WrapAndTrace(err)
	}

	// Add refID tag
	refIDTag, err := c.createTag(refIDTagName, attrs.RefID)
	if err != nil {
		return nil, errors.WrapAndTrace(err)
	}

	// Add cloudRefID tag
	cloudCredRefIDTag, err := c.createTag(cloudCredRefIDTagName, c.GetReferenceID())
	if err != nil {
		return nil, errors.WrapAndTrace(err)
	}

	tags := []string{refIDTag, cloudCredRefIDTag}
	// Add all other tags
	for key, value := range attrs.Tags {
		createdTag, err := c.createTag(key, value)
		if err != nil {
			return nil, errors.WrapAndTrace(err)
		}
		tags = append(tags, createdTag)
	}

	base64Script, err := c.GenerateBootstrapScript(cloud, attrs.FirewallRules)
	if err != nil {
		return nil, errors.WrapAndTrace(err)
	}

	req := openapi.CreateRequest{
		Cloud:             cloud,
		Region:            region,
		ShadeInstanceType: shadeInstanceType,
		Name:              c.getInstanceNameForShadeform(attrs.RefID, attrs.Name),
		ShadeCloud:        true,
		Tags:              tags,
		SshKeyId:          &sshKeyID,
		LaunchConfiguration: &openapi.LaunchConfiguration{
			Type: "script",
			ScriptConfiguration: &openapi.ScriptConfiguration{
				Base64Script: base64Script,
			},
		},
	}

	// See: https://docs.shadeform.ai/guides/spotinstances#launching-a-spot-instance
	if strings.HasSuffix(attrs.InstanceType, spotInstanceTypeSuffix) {
		req.AdditionalProperties = map[string]any{rentalTypeKey: rentalTypeSpot}
	}

	resp, httpResp, err := c.client.DefaultAPI.InstancesCreate(authCtx).CreateRequest(req).Execute()
	if httpResp != nil && httpResp.Body != nil {
		defer func() { _ = httpResp.Body.Close() }()
	}
	if err != nil {
		return nil, errors.WrapAndTrace(fmt.Errorf("failed to create instance: %w", handleShadeformAPIErrorResponse(httpResp)))
	}
	if resp == nil {
		return nil, errors.WrapAndTrace(fmt.Errorf("no instance returned from create request"))
	}

	// Since Shadeform doesn't return the full instance that's created, we need to make a second API call to get
	// the created instance after we call create
	createdInstance, err := c.GetInstance(authCtx, v1.CloudProviderInstanceID(resp.Id))
	if err != nil {
		return nil, errors.WrapAndTrace(err)
	}

	return createdInstance, nil
}

func handleShadeformAPIErrorResponse(httpResp *http.Response) error {
	// Read the details of the API response
	httpStatusCode := httpResp.StatusCode
	httpMessageBytes, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return errors.WrapAndTrace(fmt.Errorf("failed to read shadeform API response body: %w", err))
	}

	// Most well-structured errors are 409, so handle these as a special case
	if httpStatusCode == http.StatusConflict {
		// Unmarshal the response body into a Shadeform DefaultErrorResponse
		var shadeformErrorResponse DefaultErrorResponse
		err = json.Unmarshal(httpMessageBytes, &shadeformErrorResponse)
		if err != nil {
			return errors.WrapAndTrace(fmt.Errorf("failed to unmarshal shadeform API response body: %w", err))
		}

		// Handle Shadeform specific errors and attempt to translate them into Brev errors
		if shadeformErrorResponse.ErrorCode == outOfStockErrorCode {
			return v1.ErrInsufficientResources
		} else {
			// For all other error codes, return the error object from the API response
			return errors.WrapAndTrace(fmt.Errorf("shadeform API error: error code: %v, error: %v", shadeformErrorResponse.ErrorCode, shadeformErrorResponse.Error))
		}
	}

	// For all other HTTP status codes, return the status code and body
	return errors.WrapAndTrace(fmt.Errorf("shadeform HTTP error: [%d], %s", httpStatusCode, string(httpMessageBytes)))
}

func (c *ShadeformClient) getInstanceNameForShadeform(refID string, providedName string) string {
	return fmt.Sprintf(instanceNameFormat, refID, providedName)
}

func (c *ShadeformClient) getProvidedInstanceName(shadeformInstanceName string) string {
	before, after, found := strings.Cut(shadeformInstanceName, instanceNameSeparator)
	if found {
		return after
	} else {
		return before
	}
}

func (c *ShadeformClient) addSSHKey(ctx context.Context, keyPairName string, publicKey string) (string, error) {
	authCtx := c.makeAuthContext(ctx)

	request := openapi.AddSshKeyRequest{
		Name:      keyPairName,
		PublicKey: publicKey,
	}

	resp, httpResp, err := c.client.DefaultAPI.SshKeysAdd(authCtx).AddSshKeyRequest(request).Execute()
	if httpResp != nil && httpResp.Body != nil {
		defer func() { _ = httpResp.Body.Close() }()
	}
	if err != nil {
		if httpResp == nil {
			return "", errors.WrapAndTrace(fmt.Errorf("failed to add SSH Key: %w", err))
		}
		httpMessage, _ := io.ReadAll(httpResp.Body)
		if isSSHKeyNameInUse(httpResp.StatusCode, httpMessage) {
			return "", errors.WrapAndTrace(fmt.Errorf("%w: %s", errSSHKeyNameInUse, string(httpMessage)))
		}
		return "", errors.WrapAndTrace(fmt.Errorf("failed to add SSH Key: %w, %s", err, string(httpMessage)))
	}

	if resp == nil {
		return "", errors.WrapAndTrace(fmt.Errorf("no instance returned from post request"))
	}

	return resp.Id, nil
}

// ensureSSHKey adds publicKey under name, or reuses the key already saved under that name.
// Every region a launch tries calls CreateInstance with the same name, so a region tried
// after a failed one finds the key that the failed region saved.
func (c *ShadeformClient) ensureSSHKey(ctx context.Context, name string, publicKey string) (string, error) {
	id, err := c.addSSHKey(ctx, name, publicKey)
	if err == nil || !errors.Is(err, errSSHKeyNameInUse) {
		return id, err
	}

	c.logger.Debug(ctx, "SSH key name already in use, reusing existing key", v1.LogField("keyPairName", name))
	return c.findSSHKeyID(ctx, name, publicKey)
}

// findSSHKeyID returns the ID of the SSH key saved under name, if it holds publicKey.
func (c *ShadeformClient) findSSHKeyID(ctx context.Context, name string, publicKey string) (string, error) {
	authCtx := c.makeAuthContext(ctx)

	resp, httpResp, err := c.client.DefaultAPI.SshKeys(authCtx).Execute()
	if httpResp != nil && httpResp.Body != nil {
		defer func() { _ = httpResp.Body.Close() }()
	}
	if err != nil {
		return "", errors.WrapAndTrace(fmt.Errorf("failed to list SSH keys: %w", err))
	}
	if resp == nil {
		return "", errors.WrapAndTrace(errors.New("no SSH keys returned from list request"))
	}

	for _, key := range resp.SshKeys {
		if key.Name != name {
			continue
		}
		if !sameSSHPublicKey(key.PublicKey, publicKey) {
			return "", errors.WrapAndTrace(fmt.Errorf("SSH key %q already exists with a different public key", name))
		}
		return key.Id, nil
	}
	return "", errors.WrapAndTrace(fmt.Errorf("SSH key %q already exists but is not in the SSH key list", name))
}

// isSSHKeyNameInUse reports whether a failed add SSH key response means the name is already taken.
func isSSHKeyNameInUse(statusCode int, body []byte) bool {
	// The wording the earlier check matched on; kept so that response is still handled.
	if strings.Contains(string(body), "name must be unique") {
		return true
	}
	if statusCode != http.StatusConflict {
		return false
	}
	var errorResponse DefaultErrorResponse
	return json.Unmarshal(body, &errorResponse) == nil && errorResponse.ErrorCode == sshKeyNameInUseErrorCode
}

// sameSSHPublicKey compares two OpenSSH public keys, ignoring comments and whitespace.
func sameSSHPublicKey(a string, b string) bool {
	keyA, _, _, _, errA := ssh.ParseAuthorizedKey([]byte(a))
	keyB, _, _, _, errB := ssh.ParseAuthorizedKey([]byte(b))
	if errA != nil || errB != nil {
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	return bytes.Equal(keyA.Marshal(), keyB.Marshal())
}

func (c *ShadeformClient) GetInstance(ctx context.Context, instanceID v1.CloudProviderInstanceID) (*v1.Instance, error) {
	authCtx := c.makeAuthContext(ctx)

	resp, httpResp, err := c.client.DefaultAPI.InstancesInfo(authCtx, string(instanceID)).Execute()
	if httpResp != nil && httpResp.Body != nil {
		defer func() { _ = httpResp.Body.Close() }()
	}
	if err != nil {
		if httpResp != nil && httpResp.StatusCode == http.StatusNotFound {
			return nil, v1.ErrInstanceNotFound
		}
		return nil, errors.WrapAndTrace(fmt.Errorf("failed to get instance: %w", err))
	}

	if resp == nil {
		return nil, errors.WrapAndTrace(fmt.Errorf("no instance returned from get request"))
	}

	instance, err := c.convertInstanceInfoResponseToV1Instance(*resp)
	if err != nil {
		return nil, errors.WrapAndTrace(err)
	}

	return instance, nil
}

func (c *ShadeformClient) TerminateInstance(ctx context.Context, instanceID v1.CloudProviderInstanceID) error {
	authCtx := c.makeAuthContext(ctx)

	httpResp, err := c.client.DefaultAPI.InstancesDelete(authCtx, string(instanceID)).Execute()
	if httpResp != nil && httpResp.Body != nil {
		defer func() { _ = httpResp.Body.Close() }()
	}
	if err != nil {
		if httpResp != nil && httpResp.StatusCode == http.StatusNotFound {
			return nil
		}
		return errors.WrapAndTrace(fmt.Errorf("failed to terminate instance: %w", err))
	}

	return nil
}

func (c *ShadeformClient) ListInstances(ctx context.Context, _ v1.ListInstancesArgs) ([]v1.Instance, error) {
	authCtx := c.makeAuthContext(ctx)

	resp, httpResp, err := c.client.DefaultAPI.Instances(authCtx).Execute()
	if httpResp != nil && httpResp.Body != nil {
		defer func() { _ = httpResp.Body.Close() }()
	}
	if err != nil {
		return nil, errors.WrapAndTrace(fmt.Errorf("failed to list instances: %w", err))
	}

	var instances []v1.Instance
	for _, instance := range resp.Instances {
		singleInstance, err := c.convertShadeformInstanceToV1Instance(instance)
		if err != nil {
			c.logger.Warn(ctx, "skipping instance without refID tag",
				v1.LogField("instanceID", instance.Id),
				v1.LogField("instanceName", instance.Name),
				v1.LogField("error", err.Error()))
			continue
		}
		instances = append(instances, *singleInstance)
	}

	return instances, nil
}

func (c *ShadeformClient) RebootInstance(_ context.Context, _ v1.CloudProviderInstanceID) error {
	return v1.ErrNotImplemented
}

func (c *ShadeformClient) MergeInstanceForUpdate(_ v1.Instance, newInstance v1.Instance) v1.Instance {
	return newInstance
}

func (c *ShadeformClient) MergeInstanceTypeForUpdate(_ v1.InstanceType, newInstanceType v1.InstanceType) v1.InstanceType {
	return newInstanceType
}

type HasLifecycleStatus interface {
	GetStatus() openapi.Status
	GetStatusDetails() string
}

func (c *ShadeformClient) getLifecycleStatus(hasLifecycleStatus HasLifecycleStatus) v1.LifecycleStatus {
	var lifecycleStatus v1.LifecycleStatus
	switch hasLifecycleStatus.GetStatus() {
	case openapi.CREATING:
		lifecycleStatus = v1.LifecycleStatusPending
	case openapi.PENDING_PROVIDER:
		lifecycleStatus = v1.LifecycleStatusPending
	case openapi.PENDING:
		lifecycleStatus = v1.LifecycleStatusPending
	case openapi.ACTIVE:
		lifecycleStatus = v1.LifecycleStatusRunning
	case openapi.DELETING:
		if hasLifecycleStatus.GetStatusDetails() == lifecycleStatusPreempted {
			lifecycleStatus = v1.LifecycleStatusPreempting
		} else {
			lifecycleStatus = v1.LifecycleStatusTerminating
		}
	case openapi.DELETED:
		if hasLifecycleStatus.GetStatusDetails() == lifecycleStatusPreempted {
			lifecycleStatus = v1.LifecycleStatusPreempted
		} else {
			lifecycleStatus = v1.LifecycleStatusTerminated
		}
	case openapi.ERROR:
		lifecycleStatus = v1.LifecycleStatusFailed
	default:
		lifecycleStatus = v1.LifecycleStatusPending
	}
	return lifecycleStatus
}

// convertInstanceInfoResponseToV1Instance - converts Instance Info to v1 instance
func (c *ShadeformClient) convertInstanceInfoResponseToV1Instance(instanceInfo openapi.InstanceInfoResponse) (*v1.Instance, error) {
	instanceType := c.getInstanceType(instanceInfo.Cloud, instanceInfo.ShadeInstanceType)
	spot := isSpotRental(instanceInfo.AdditionalProperties)
	if spot {
		instanceType += spotInstanceTypeSuffix
	}
	lifeCycleStatus := c.getLifecycleStatus(&instanceInfo)

	tags, err := c.convertShadeformTagToV1Tag(instanceInfo.Tags)
	if err != nil {
		return nil, errors.WrapAndTrace(err)
	}

	refID, found := tags[refIDTagName]
	if !found {
		return nil, errors.WrapAndTrace(errors.New("could not find refID tag"))
	}
	delete(tags, refIDTagName)

	cloudCredRefID, found := tags[cloudCredRefIDTagName]
	if !found {
		return nil, errors.WrapAndTrace(errors.New("could not find cloudCredRefID tag"))
	}
	delete(tags, cloudCredRefIDTagName)

	diskSize := units.Base2Bytes(instanceInfo.Configuration.StorageInGb) * units.GiB

	instance := &v1.Instance{
		Name:           c.getProvidedInstanceName(instanceInfo.Name),
		CreatedAt:      instanceInfo.CreatedAt,
		CloudID:        v1.CloudProviderInstanceID(instanceInfo.Id),
		PublicIP:       instanceInfo.Ip,
		PublicDNS:      instanceInfo.Ip,
		Hostname:       hostname,
		ImageID:        instanceInfo.Configuration.Os,
		InstanceType:   instanceType,
		InstanceTypeID: v1.InstanceTypeID(c.getInstanceTypeID(instanceType, instanceInfo.Region)),
		DiskSize:       diskSize,
		DiskSizeBytes:  v1.NewBytes(v1.BytesValue(instanceInfo.Configuration.StorageInGb), v1.Gigabyte),
		SSHUser:        instanceInfo.SshUser,
		SSHPort:        int(instanceInfo.SshPort),
		Status: v1.Status{
			LifecycleStatus: lifeCycleStatus,
		},
		Spot:           spot,
		Location:       instanceInfo.Region,
		Stoppable:      false,
		Rebootable:     true,
		RefID:          refID,
		CloudCredRefID: cloudCredRefID,
	}

	return instance, nil
}

// convertInstanceInfoResponseToV1Instance - converts /instances response to v1 instance; the api struct is slightly
// different from instance info response and expected to diverge so keeping it as a separate function for now
func (c *ShadeformClient) convertShadeformInstanceToV1Instance(shadeformInstance openapi.Instance) (*v1.Instance, error) {
	instanceType := c.getInstanceType(shadeformInstance.Cloud, shadeformInstance.ShadeInstanceType)
	spot := isSpotRental(shadeformInstance.AdditionalProperties)
	if spot {
		instanceType += spotInstanceTypeSuffix
	}
	lifeCycleStatus := c.getLifecycleStatus(&shadeformInstance)

	tags, err := c.convertShadeformTagToV1Tag(shadeformInstance.Tags)
	if err != nil {
		return nil, errors.WrapAndTrace(err)
	}

	refID, found := tags[refIDTagName]
	if !found {
		return nil, fmt.Errorf("instance missing refID tag: instanceID=%s, instanceName=%s", shadeformInstance.Id, shadeformInstance.Name)
	}
	delete(tags, refIDTagName)

	cloudCredRefID, found := tags[cloudCredRefIDTagName]
	if !found {
		return nil, fmt.Errorf("instance missing cloudCredRefID tag: instanceID=%s, instanceName=%s", shadeformInstance.Id, shadeformInstance.Name)
	}
	delete(tags, cloudCredRefIDTagName)

	diskSize := units.Base2Bytes(shadeformInstance.Configuration.StorageInGb) * units.GiB

	instance := &v1.Instance{
		Name:           shadeformInstance.Name,
		CreatedAt:      shadeformInstance.CreatedAt,
		CloudID:        v1.CloudProviderInstanceID(shadeformInstance.Id),
		PublicIP:       shadeformInstance.Ip,
		PublicDNS:      shadeformInstance.Ip,
		Hostname:       hostname,
		ImageID:        shadeformInstance.Configuration.Os,
		InstanceType:   instanceType,
		InstanceTypeID: v1.InstanceTypeID(c.getInstanceTypeID(instanceType, shadeformInstance.Region)),
		DiskSize:       diskSize,
		DiskSizeBytes:  v1.NewBytes(v1.BytesValue(shadeformInstance.Configuration.StorageInGb), v1.Gigabyte),
		SSHUser:        shadeformInstance.SshUser,
		SSHPort:        int(shadeformInstance.SshPort),
		Status: v1.Status{
			LifecycleStatus: lifeCycleStatus,
		},
		Spot:           spot,
		Location:       shadeformInstance.Region,
		Stoppable:      false,
		Rebootable:     true,
		RefID:          refID,
		Tags:           tags,
		CloudCredRefID: cloudCredRefID,
	}

	return instance, nil
}

func (c *ShadeformClient) convertShadeformTagToV1Tag(shadeformTags []string) (v1.Tags, error) {
	tags := v1.Tags{}
	for _, tag := range shadeformTags {
		key, value, err := c.getTag(tag)
		if err != nil {
			return nil, errors.WrapAndTrace(err)
		}
		tags[key] = value
	}
	return tags, nil
}

func (c *ShadeformClient) createTag(key string, value string) (string, error) {
	if strings.Contains(key, "=") {
		return "", errors.WrapAndTrace(errors.New("tags cannot contain the '=' character"))
	}

	return fmt.Sprintf("%v=%v", key, value), nil
}

func (c *ShadeformClient) getTag(shadeformTag string) (string, string, error) {
	key, value, found := strings.Cut(shadeformTag, "=")
	if !found {
		return "", "", errors.WrapAndTrace(fmt.Errorf("tag %v does not conform to the key value tag format", shadeformTag))
	}
	return key, value, nil
}

// rental_terms is retained by the generated client's additional properties.
func isSpotRental(properties map[string]any) bool {
	terms, ok := properties["rental_terms"].(map[string]any)
	if !ok {
		return false
	}
	return terms[rentalTypeKey] == rentalTypeSpot
}
