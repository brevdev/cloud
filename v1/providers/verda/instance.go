package verda

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/alecthomas/units"
	v1 "github.com/brevdev/cloud/v1"
	verdago "github.com/verda-cloud/verdacloud-sdk-go/pkg/verda"
	"golang.org/x/crypto/ssh"
)

const (
	maxInstanceDescriptionLength = 100
	instanceIdentitySeparator    = "_"
	firewallResourceNamePrefix   = "brev-firewall"
	sshKeyResourceNamePrefix     = "brev-key"
	defaultSSHUser               = "brev"
	defaultSSHPort               = 22
	devPlaneStageTag             = "dev-plane-stage"
	cloudCredIDTag               = "dev-plane-x-cloudCredId" //nolint:gosec // not a credential
)

var resourceNameInvalidCharacters = regexp.MustCompile(`[^a-z0-9-]+`)

func (c *VerdaClient) CreateInstance(ctx context.Context, attrs v1.CreateInstanceAttrs) (*v1.Instance, error) { //nolint:gocyclo,funlen // complexity is acceptable for a single func
	location := attrs.Location
	if location == "" {
		location = c.location
	}
	if attrs.RefID == "" {
		return nil, errors.New("verda instance RefID is required")
	}
	if attrs.InstanceType == "" {
		return nil, errors.New("verda instance type is required")
	}
	if location == "" {
		return nil, errors.New("verda instance location is required")
	}
	if attrs.PublicKey == "" {
		return nil, errors.New("verda instance public key is required")
	}
	if attrs.UserDataBase64 != "" {
		return nil, errors.New("verda provider does not support instance user data")
	}

	// Verda lacks tags, so we will use the description field to house a small amount of Brev metadata
	stage := attrs.Tags[devPlaneStageTag]
	if stage == "" {
		stage = "unknown"
	}
	cloudCredRefID := attrs.Tags[cloudCredIDTag]
	if cloudCredRefID == "" {
		cloudCredRefID = c.refID
	}
	description, err := makeInstanceDescription(stage, cloudCredRefID, attrs.RefID)
	if err != nil {
		return nil, err
	}

	// "hostname" is essentially the Brev environment name
	hostname := strings.TrimSpace(attrs.Name)
	if hostname == "" {
		hostname = attrs.RefID
	}

	// Images are necessary at creation time, but can be derived by the instance type
	image, err := c.selectImage(ctx, attrs.InstanceType, attrs.ImageID)
	if err != nil {
		return nil, err
	}

	// SSH keys are independent resources, so must be created and cleaned up separately
	publicKey, err := normalizeSSHPublicKey(attrs.PublicKey)
	if err != nil {
		return nil, err
	}
	sshKeyID, err := c.ensureSSHKey(ctx, publicKey, attrs.RefID)
	if err != nil {
		return nil, err
	}

	// Startup scripts are independent resources, so must be created and cleaned up separately
	startupScript, err := buildStartupScript(attrs.FirewallRules, publicKey)
	if err != nil {
		return nil, errors.Join(err, c.cleanupManagedResources(ctx, attrs.RefID))
	}
	managedScript, err := c.client.StartupScripts.AddStartupScript(ctx, &verdago.CreateStartupScriptRequest{
		Name:   managedResourceName(firewallResourceNamePrefix, attrs.RefID),
		Script: startupScript,
	})
	if err != nil {
		return nil, errors.Join(wrapVerdaError(err), c.cleanupManagedResources(ctx, attrs.RefID))
	}

	request := verdago.CreateInstanceRequest{
		InstanceType:    attrs.InstanceType,
		Image:           image,
		Hostname:        hostname,
		Description:     description,
		SSHKeyIDs:       []string{sshKeyID},
		LocationCode:    location,
		StartupScriptID: &managedScript.ID,
		IsSpot:          attrs.UseSpot,
	}
	if diskSizeGiB := requestedDiskSizeGiB(attrs); diskSizeGiB > 0 {
		request.OSVolume = &verdago.OSVolumeCreateRequest{
			Name: managedResourceName(hostname+"-os", attrs.RefID),
			Size: diskSizeGiB,
		}
		if attrs.UseSpot {
			request.OSVolume.OnSpotDiscontinue = verdago.SpotDiscontinueDeletePermanent
		}
	}

	verdaInstance, err := c.client.Instances.Create(ctx, request)
	if err != nil {
		return nil, errors.Join(wrapVerdaError(err), c.cleanupManagedResources(ctx, attrs.RefID))
	}
	instance, err := c.verdaInstanceToInstance(ctx, verdaInstance)
	if err != nil {
		return nil, errors.Join(err, c.cleanupManagedResources(ctx, attrs.RefID))
	}
	return instance, nil
}

func (c *VerdaClient) GetInstance(ctx context.Context, id v1.CloudProviderInstanceID) (*v1.Instance, error) {
	verdaInstance, err := c.client.Instances.GetByID(ctx, string(id))
	if err != nil {
		return nil, wrapVerdaError(err)
	}
	instance, err := c.verdaInstanceToInstance(ctx, verdaInstance)
	if err != nil {
		return nil, err
	}
	return instance, nil
}

func (c *VerdaClient) ListInstances(ctx context.Context, args v1.ListInstancesArgs) ([]v1.Instance, error) {
	verdaInstances, err := c.client.Instances.Get(ctx, "")
	if err != nil {
		return nil, wrapVerdaError(err)
	}

	instances := make([]v1.Instance, 0, len(verdaInstances))
	for i := range verdaInstances {
		instance, err := c.verdaInstanceToInstance(ctx, &verdaInstances[i])
		if err != nil {
			return nil, err
		}
		if len(args.InstanceIDs) > 0 && !slices.Contains(args.InstanceIDs, instance.CloudID) {
			continue
		}
		if len(args.Locations) > 0 && !args.Locations.IsAllowed(instance.Location) {
			continue
		}
		instances = append(instances, *instance)
	}
	return instances, nil
}

func (c *VerdaClient) TerminateInstance(ctx context.Context, id v1.CloudProviderInstanceID) error {
	verdaInstance, err := c.client.Instances.GetByID(ctx, string(id))
	if err != nil {
		wrappedErr := wrapVerdaError(err)
		if errors.Is(wrappedErr, v1.ErrInstanceNotFound) {
			return nil
		}
		return wrappedErr
	}

	volumeIDs := verdaInstance.VolumeIDs
	if verdaInstance.OSVolumeID != nil && !slices.Contains(volumeIDs, *verdaInstance.OSVolumeID) {
		volumeIDs = append(volumeIDs, *verdaInstance.OSVolumeID)
	}
	err = c.performInstanceAction(ctx, verdago.InstanceActionRequest{
		Action:            verdago.ActionDelete,
		ID:                []string{string(id)},
		VolumeIDs:         volumeIDs,
		DeletePermanently: true,
	})
	if err != nil {
		return wrapVerdaError(err)
	}

	_, _, refID, err := parseInstanceDescription(verdaInstance.Description)
	if err != nil {
		return err
	}
	return c.cleanupManagedResources(ctx, refID)
}

func (c *VerdaClient) StopInstance(ctx context.Context, id v1.CloudProviderInstanceID) error {
	return c.performInstanceAction(ctx, verdago.InstanceActionRequest{
		Action: verdago.ActionShutdown,
		ID:     []string{string(id)},
	})
}

func (c *VerdaClient) StartInstance(ctx context.Context, id v1.CloudProviderInstanceID) error {
	return c.performInstanceAction(ctx, verdago.InstanceActionRequest{
		Action: verdago.ActionStart,
		ID:     []string{string(id)},
	})
}

func (c *VerdaClient) performInstanceAction(ctx context.Context, request verdago.InstanceActionRequest) error {
	results, err := c.client.Instances.Action(ctx, request)
	if err != nil {
		return wrapVerdaError(err)
	}
	for _, result := range results {
		if strings.EqualFold(result.Status, "error") {
			return fmt.Errorf(
				"verda instance %s action %s failed: %s",
				result.InstanceID,
				result.Action,
				result.Error,
			)
		}
	}
	return nil
}

func (c *VerdaClient) selectImage(ctx context.Context, instanceType string, requestedImage string) (string, error) {
	if requestedImage != "" {
		return requestedImage, nil
	}
	images, err := c.client.Images.GetImagesByInstanceType(ctx, instanceType)
	if err != nil {
		return "", wrapVerdaError(err)
	}
	for _, image := range images {
		if image.IsDefault && !image.IsCluster {
			return image.ImageType, nil
		}
	}
	for _, image := range images {
		if !image.IsCluster {
			return image.ImageType, nil
		}
	}
	return "", fmt.Errorf("verda has no compatible image for instance type %s", instanceType)
}

func (c *VerdaClient) ensureSSHKey(ctx context.Context, publicKey string, refID string) (string, error) {
	keys, err := c.client.SSHKeys.GetAllSSHKeys(ctx)
	if err != nil {
		return "", wrapVerdaError(err)
	}
	for _, key := range keys {
		if strings.TrimSpace(key.PublicKey) == strings.TrimSpace(publicKey) {
			return key.ID, nil
		}
	}

	key, err := c.client.SSHKeys.AddSSHKey(ctx, &verdago.CreateSSHKeyRequest{
		Name:      managedResourceName(sshKeyResourceNamePrefix, refID),
		PublicKey: publicKey,
	})
	if err != nil {
		return "", wrapVerdaError(err)
	}
	return key.ID, nil
}

func normalizeSSHPublicKey(publicKey string) (string, error) {
	publicKey = strings.TrimSpace(publicKey)
	if key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(publicKey)); err == nil {
		return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), nil
	}

	block, _ := pem.Decode([]byte(publicKey))
	if block == nil {
		return "", errors.New("verda public key must be OpenSSH or PEM encoded")
	}
	parsedKey, pkixErr := x509.ParsePKIXPublicKey(block.Bytes)
	if pkixErr != nil {
		rsaKey, pkcs1Err := x509.ParsePKCS1PublicKey(block.Bytes)
		if pkcs1Err != nil {
			return "", fmt.Errorf("parse verda PEM public key: %w", errors.Join(pkixErr, pkcs1Err))
		}
		parsedKey = rsaKey
	}
	key, err := ssh.NewPublicKey(parsedKey)
	if err != nil {
		return "", fmt.Errorf("convert verda public key to OpenSSH: %w", err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), nil
}

func (c *VerdaClient) cleanupManagedResources(ctx context.Context, refID string) error {
	if refID == "" {
		return nil
	}

	var cleanupErrors []error
	scriptName := managedResourceName(firewallResourceNamePrefix, refID)
	scripts, err := c.client.StartupScripts.GetAllStartupScripts(ctx)
	if err != nil {
		cleanupErrors = append(cleanupErrors, wrapVerdaError(err))
	} else {
		for _, script := range scripts {
			if script.Name != scriptName {
				continue
			}
			if err := c.client.StartupScripts.DeleteStartupScript(ctx, script.ID); err != nil {
				cleanupErrors = append(cleanupErrors, wrapVerdaError(err))
			}
		}
	}

	keyName := managedResourceName(sshKeyResourceNamePrefix, refID)
	keys, err := c.client.SSHKeys.GetAllSSHKeys(ctx)
	if err != nil {
		cleanupErrors = append(cleanupErrors, wrapVerdaError(err))
	} else {
		for _, key := range keys {
			if key.Name != keyName {
				continue
			}
			if err := c.client.SSHKeys.DeleteSSHKey(ctx, key.ID); err != nil {
				cleanupErrors = append(cleanupErrors, wrapVerdaError(err))
			}
		}
	}
	return errors.Join(cleanupErrors...)
}

func (c *VerdaClient) verdaInstanceToInstance(ctx context.Context, verdaInstance *verdago.Instance) (*v1.Instance, error) {
	stage, cloudCredRefID, refID, err := parseInstanceDescription(verdaInstance.Description)
	if err != nil {
		return nil, err
	}

	publicIP := ""
	if verdaInstance.IP != nil {
		publicIP = *verdaInstance.IP
	}

	instance := &v1.Instance{
		Name:           verdaInstance.Hostname,
		RefID:          refID,
		CloudCredRefID: cloudCredRefID,
		CreatedAt:      verdaInstance.CreatedAt,
		CloudID:        v1.CloudProviderInstanceID(verdaInstance.ID),
		PublicIP:       publicIP,
		PublicDNS:      publicIP,
		Hostname:       verdaInstance.Hostname,
		ImageID:        verdaInstance.Image,
		InstanceType:   verdaInstance.InstanceType,
		SSHUser:        defaultSSHUser,
		SSHPort:        defaultSSHPort,
		Status: v1.Status{
			LifecycleStatus: verdaStatusToLifecycleStatus(verdaInstance.Status),
		},
		Location:   verdaInstance.Location,
		Spot:       verdaInstance.IsSpot,
		Stoppable:  true,
		Rebootable: false,
		Tags: v1.Tags{
			devPlaneStageTag: stage,
			cloudCredIDTag:   cloudCredRefID,
		},
	}
	instance.InstanceTypeID = v1.MakeGenericInstanceTypeIDFromInstance(*instance)

	if verdaInstance.OSVolumeID != nil {
		volume, err := c.client.Volumes.GetVolume(ctx, *verdaInstance.OSVolumeID)
		if err != nil {
			return nil, wrapVerdaError(err)
		}
		instance.VolumeType = "nvme"
		instance.DiskSize = units.Base2Bytes(volume.Size) * units.GiB
		instance.DiskSizeBytes = v1.NewBytes(v1.BytesValue(volume.Size), v1.Gibibyte)
	}

	return instance, nil
}

func verdaStatusToLifecycleStatus(status string) v1.LifecycleStatus {
	switch status {
	case verdago.StatusRunning:
		return v1.LifecycleStatusRunning
	case verdago.StatusOffline:
		return v1.LifecycleStatusStopped
	case verdago.StatusDeleting:
		return v1.LifecycleStatusTerminating
	case verdago.StatusDiscontinued, verdago.StatusNotFound:
		return v1.LifecycleStatusTerminated
	case verdago.StatusError, verdago.StatusNoCapacity:
		return v1.LifecycleStatusFailed
	default:
		return v1.LifecycleStatusPending
	}
}

func makeInstanceDescription(stage, cloudCredRefID, refID string) (string, error) {
	// SplitN preserves separators only in the final field (refID).
	if strings.Contains(stage, instanceIdentitySeparator) {
		return "", errors.New("verda instance stage must not contain underscores")
	}
	if strings.Contains(cloudCredRefID, instanceIdentitySeparator) {
		return "", errors.New("verda instance cloud credential reference ID must not contain underscores")
	}
	description := strings.Join([]string{stage, cloudCredRefID, refID}, instanceIdentitySeparator)
	if len(description) > maxInstanceDescriptionLength {
		return "", fmt.Errorf(
			"verda instance identity is %d characters; maximum description length is %d",
			len(description),
			maxInstanceDescriptionLength,
		)
	}
	return description, nil
}

func parseInstanceDescription(description string) (stage, cloudCredRefID, refID string, err error) {
	parts := strings.SplitN(description, instanceIdentitySeparator, 3)
	if len(parts) != 3 || slices.Contains(parts, "") {
		return "", "", "", fmt.Errorf("invalid verda instance description %q", description)
	}
	return parts[0], parts[1], parts[2], nil
}

func managedResourceName(prefix, refID string) string {
	suffix := strings.ToLower(refID)
	suffix = resourceNameInvalidCharacters.ReplaceAllString(suffix, "-")
	suffix = strings.Trim(suffix, "-")
	name := strings.Trim(strings.ToLower(prefix), "-")
	if suffix != "" {
		name += "-" + suffix
	}
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-")
	}
	return name
}

func requestedDiskSizeGiB(attrs v1.CreateInstanceAttrs) int {
	var byteCount *big.Int
	switch {
	case attrs.DiskSizeBytes.Value() > 0:
		byteCount = attrs.DiskSizeBytes.ByteCount()
	case attrs.DiskSize > 0:
		byteCount = big.NewInt(int64(attrs.DiskSize))
	default:
		return 0
	}

	bytesPerGiB := big.NewInt(1 << 30)
	sizeGiB, remainder := new(big.Int).QuoRem(byteCount, bytesPerGiB, new(big.Int))
	if remainder.Sign() > 0 {
		sizeGiB.Add(sizeGiB, big.NewInt(1))
	}
	if !sizeGiB.IsInt64() || sizeGiB.Int64() > int64(^uint(0)>>1) {
		return 0
	}
	return int(sizeGiB.Int64())
}

func (c *VerdaClient) GetInstancePollTime() time.Duration {
	return 10 * time.Second
}

func (c *VerdaClient) MergeInstanceForUpdate(_ v1.Instance, newInstance v1.Instance) v1.Instance {
	return newInstance
}

func (c *VerdaClient) MergeInstanceTypeForUpdate(_ v1.InstanceType, newInstanceType v1.InstanceType) v1.InstanceType {
	return newInstanceType
}
