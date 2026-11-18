package v2

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/alecthomas/units"
	"github.com/brevdev/cloud/internal/errors"
	"github.com/brevdev/cloud/internal/sshbootstrap"
	v1 "github.com/brevdev/cloud/v1"
)

// SFC instance names must match `[a-zA-Z0-9][a-zA-Z0-9._-]{0,254}`: start with an
// alphanumeric character, then alphanumerics/dot/underscore/hyphen, max 255 chars.
var (
	sfcNamePattern    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,254}$`)
	sfcNameDisallowed = regexp.MustCompile(`[^a-zA-Z0-9._-]`)
	sfcNameLeading    = regexp.MustCompile(`^[^a-zA-Z0-9]+`)
)

const sshDetailsPendingWindow = 45 * time.Minute

// sanitizeSFCName coerces a requested instance name into SFC's required format:
// disallowed characters are replaced with '-', leading non-alphanumeric characters are
// dropped (SFC requires an alphanumeric first character), and the result is truncated to
// the 255-char max. Returns "" if no usable characters remain.
func sanitizeSFCName(name string) string {
	name = sfcNameDisallowed.ReplaceAllString(name, "-")
	name = sfcNameLeading.ReplaceAllString(name, "")
	if len(name) > 255 {
		name = name[:255]
	}
	return name
}

func makeSFCName(refID string, tags v1.Tags) string {
	return sanitizeSFCName(refID + "-" + tags["dev-plane-x-environmentId"])
}

func (c *SFCClientV2) CreateInstance(ctx context.Context, attrs v1.CreateInstanceAttrs) (*v1.Instance, error) {
	cloudInit, err := sshCloudInit(attrs)
	if err != nil {
		return nil, errors.WrapAndTrace(err)
	}

	c.logger.Debug(ctx, "sfcv2: CreateInstance start",
		v1.LogField("name", attrs.Name),
		v1.LogField("location", attrs.Location),
	)

	tags := make(map[string]string, len(attrs.Tags)+2)
	maps.Copy(tags, attrs.Tags)
	tags[tagKeyCloudCredRefID] = c.refID
	tags[tagKeyRefID] = attrs.RefID

	// Spread instances across every SKU in the capacity rather than piling onto one.
	sku, err := c.selectAvailableSku(ctx)
	if err != nil {
		return nil, errors.WrapAndTrace(err)
	}

	req := createInstanceRequest{
		Pool:              c.GetDefaultPoolResourcePath(),
		Image:             c.GetDefaultImageResourcePath(),
		InstanceSKU:       sku,
		CloudInitUserData: &cloudInit,
		Tags:              tags,
	}
	if name := makeSFCName(attrs.RefID, attrs.Tags); sfcNamePattern.MatchString(name) {
		req.Name = &name
	}
	resp, err := c.client.createInstance(ctx, req)
	if err != nil {
		return nil, errors.WrapAndTrace(err)
	}
	if resp == nil {
		return nil, errors.WrapAndTrace(fmt.Errorf("no instance returned from create"))
	}

	instance, err := c.sfcInstanceToBrevInstance(resp, nil)
	if err != nil {
		return nil, errors.WrapAndTrace(err)
	}

	c.logger.Debug(ctx, "sfcv2: CreateInstance end",
		v1.LogField("instanceID", resp.ID),
		v1.LogField("instanceSku", sku),
	)

	instance.SSHCertificateBootstrap = attrs.SSHCertificateAuthority != nil
	return instance, nil
}

func sshCloudInit(attrs v1.CreateInstanceAttrs) (string, error) {
	var key string
	var err error
	if attrs.SSHCertificateAuthority != nil {
		key, err = sshbootstrap.AuthorizedKey(*attrs.SSHCertificateAuthority, defaultSSHUsername)
	} else {
		key, err = sshbootstrap.CanonicalPublicKey(attrs.PublicKey)
	}
	if err != nil {
		return "", fmt.Errorf("invalid SSH bootstrap key: %w", err)
	}
	script := fmt.Sprintf("#cloud-config\nssh_authorized_keys:\n  - %q", key)
	return base64.StdEncoding.EncodeToString([]byte(script)), nil
}

func (c *SFCClientV2) GetInstance(ctx context.Context, id v1.CloudProviderInstanceID) (*v1.Instance, error) {
	c.logger.Debug(ctx, "sfcv2: GetInstance start",
		v1.LogField("instanceID", id),
	)

	resp, err := c.client.getInstance(ctx, string(id))
	if err != nil {
		return nil, errors.WrapAndTrace(err)
	}
	if resp == nil {
		return nil, errors.WrapAndTrace(fmt.Errorf("instance %s not found", id))
	}

	sshInfo, err := c.getSSHInfo(ctx, resp)
	if err != nil {
		return nil, errors.WrapAndTrace(err)
	}

	instance, err := c.sfcInstanceToBrevInstance(resp, sshInfo)
	if err != nil {
		return nil, errors.WrapAndTrace(err)
	}

	c.logger.Debug(ctx, "sfcv2: GetInstance end",
		v1.LogField("instanceID", id),
		v1.LogField("status", resp.Status),
	)

	return instance, nil
}

func (c *SFCClientV2) ListInstances(ctx context.Context, args v1.ListInstancesArgs) ([]v1.Instance, error) {
	c.logger.Debug(ctx, "sfcv2: ListInstances start",
		v1.LogField("location", c.location),
	)

	poolID := c.GetDefaultPoolResourcePath()
	resp, err := c.client.listInstances(ctx, c.GetWorkspaceResourcePath(), poolID)
	if err != nil {
		return nil, errors.WrapAndTrace(err)
	}
	if resp == nil {
		return []v1.Instance{}, nil
	}

	var instances []v1.Instance
	for _, inst := range resp.Data {
		// Filter by instance IDs if specified.
		if len(args.InstanceIDs) > 0 && !slices.Contains(args.InstanceIDs, v1.CloudProviderInstanceID(inst.ID)) {
			continue
		}

		sshInfo, err := c.getSSHInfo(ctx, &inst)
		if err != nil {
			// Callers treat a missing instance as terminated, so an uninformative error fails the whole list.
			if isUninformativeError(err) {
				c.logger.Warn(ctx, "sfcv2: ListInstances failing list due to SSH error",
					v1.LogField("instanceID", inst.ID),
					v1.LogField("error", err.Error()),
				)
				waitOrDone(ctx, c.failedListDelay)
				return nil, errors.WrapAndTrace(fmt.Errorf("get SSH details for instance %s: %w", inst.ID, err))
			}
			c.logger.Error(ctx, err,
				v1.LogField("msg", "sfcv2: ListInstances skipping instance due to SSH error"),
				v1.LogField("instanceID", inst.ID),
			)
			continue
		}

		brevInst, err := c.sfcInstanceToBrevInstance(&inst, sshInfo)
		if err != nil {
			return nil, errors.WrapAndTrace(fmt.Errorf("convert instance %s: %w", inst.ID, err))
		}
		instances = append(instances, *brevInst)
	}

	c.logger.Debug(ctx, "sfcv2: ListInstances end",
		v1.LogField("instance count", len(instances)),
	)

	return instances, nil
}

func (c *SFCClientV2) TerminateInstance(ctx context.Context, id v1.CloudProviderInstanceID) error {
	c.logger.Debug(ctx, "sfcv2: TerminateInstance start",
		v1.LogField("instanceID", id),
	)

	if err := c.client.terminateInstance(ctx, string(id)); err != nil {
		return normalizeTerminateInstanceError(err)
	}

	c.logger.Debug(ctx, "sfcv2: TerminateInstance end",
		v1.LogField("instanceID", id),
	)

	return nil
}

func normalizeTerminateInstanceError(err error) error {
	var responseErr *apiError
	if errors.As(err, &responseErr) && responseErr.statusCode == http.StatusNotFound {
		// Termination is idempotent: a missing instance is already in the
		// requested terminal state. Do not retain the provider response body.
		return errors.WrapAndTrace(v1.ErrInstanceNotFound)
	}
	return errors.WrapAndTrace(err)
}

func (c *SFCClientV2) getSSHInfo(ctx context.Context, inst *instanceResponse) (*instanceSSHInfo, error) {
	if inst.Status != instanceStatusRunning {
		return nil, nil
	}

	resp, err := c.client.getSSHInfo(ctx, inst.ID)
	if err != nil {
		if isSSHDetailsPending(err, inst.CreatedAt, time.Now()) {
			c.logger.Info(ctx, "sfcv2: SSH details not available yet, reporting instance as pending",
				v1.LogField("instanceID", inst.ID),
			)
			return nil, nil
		}
		return nil, errors.WrapAndTrace(err)
	}
	if resp == nil {
		return nil, nil
	}

	return resp, nil
}

func waitOrDone(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func isSSHDetailsPending(err error, createdAt int64, now time.Time) bool {
	var responseErr *apiError
	if !errors.As(err, &responseErr) || responseErr.statusCode != http.StatusNotFound {
		return false
	}
	return now.Sub(time.Unix(createdAt, 0)) < sshDetailsPendingWindow
}

func (c *SFCClientV2) sfcInstanceToBrevInstance(inst *instanceResponse, sshInfo *instanceSSHInfo) (*v1.Instance, error) {
	tags := inst.Tags

	cloudCredRefID := tags[tagKeyCloudCredRefID]
	if cloudCredRefID == "" {
		cloudCredRefID = c.refID
	}

	userTags := make(v1.Tags)
	for k, v := range tags {
		switch k {
		case tagKeyCloudCredRefID, tagKeyRefID:
		default:
			userTags[k] = v
		}
	}

	status := sfcStatusToLifecycleStatus(inst.Status)
	if status == v1.LifecycleStatusRunning && sshInfo.GetHostname() == "" {
		// Brev can't reach the instance until SFC returns its SSH details.
		status = v1.LifecycleStatusPending
	}

	diskInt64, err := h100InstanceTypeMetadata.diskBytes.ByteCountInUnitInt64(v1.Gibibyte)
	if err != nil {
		return nil, err
	}
	diskSize := units.Base2Bytes(diskInt64 * int64(units.Gibibyte))

	return &v1.Instance{
		Name:          inst.Name,
		CloudID:       v1.CloudProviderInstanceID(inst.ID),
		RefID:         tags[tagKeyRefID],
		PublicDNS:     sshInfo.GetHostname(),
		PublicIP:      sshInfo.GetHostname(),
		SSHUser:       defaultSSHUsername,
		SSHPort:       int(sshInfo.GetPort()),
		CreatedAt:     time.Unix(inst.CreatedAt, 0),
		DiskSize:      diskSize,
		DiskSizeBytes: h100InstanceTypeMetadata.diskBytes,
		Status: v1.Status{
			LifecycleStatus: status,
		},
		InstanceTypeID: h100InstanceTypeMetadata.instanceTypeID,
		InstanceType:   h100InstanceType,
		Location:       sfcLocation,
		Spot:           false,
		Stoppable:      false,
		Rebootable:     false,
		CloudCredRefID: cloudCredRefID,
		Tags:           userTags,
	}, nil
}

func sfcStatusToLifecycleStatus(status instanceStatus) v1.LifecycleStatus {
	switch status {
	case instanceStatusAwaitingAllocation:
		return v1.LifecycleStatusPending
	case instanceStatusRunning:
		return v1.LifecycleStatusRunning
	case instanceStatusTerminated:
		return v1.LifecycleStatusTerminated
	case instanceStatusFailed:
		return v1.LifecycleStatusFailed
	default:
		return v1.LifecycleStatusPending
	}
}

func (c *SFCClientV2) RebootInstance(_ context.Context, _ v1.CloudProviderInstanceID) error {
	return v1.ErrNotImplemented
}

func (c *SFCClientV2) StopInstance(_ context.Context, _ v1.CloudProviderInstanceID) error {
	return v1.ErrNotImplemented
}

func (c *SFCClientV2) StartInstance(_ context.Context, _ v1.CloudProviderInstanceID) error {
	return v1.ErrNotImplemented
}

func (c *SFCClientV2) MergeInstanceForUpdate(_ v1.Instance, newInst v1.Instance) v1.Instance {
	return newInst
}

func (c *SFCClientV2) MergeInstanceTypeForUpdate(_ v1.InstanceType, newIt v1.InstanceType) v1.InstanceType {
	return newIt
}
