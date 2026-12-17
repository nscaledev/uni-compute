/*
Copyright 2025 the Unikorn Authors.
Copyright 2026 Nscale.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package instance

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	computev1 "github.com/unikorn-cloud/compute/pkg/apis/unikorn/v1alpha1"
	"github.com/unikorn-cloud/compute/pkg/constants"
	computeids "github.com/unikorn-cloud/compute/pkg/ids"
	computeapi "github.com/unikorn-cloud/compute/pkg/openapi"
	"github.com/unikorn-cloud/compute/pkg/server/handler/region"
	"github.com/unikorn-cloud/compute/pkg/server/handler/util"
	corev1 "github.com/unikorn-cloud/core/pkg/apis/unikorn/v1alpha1"
	coreconstants "github.com/unikorn-cloud/core/pkg/constants"
	coreerrors "github.com/unikorn-cloud/core/pkg/errors"
	coreapi "github.com/unikorn-cloud/core/pkg/openapi"
	"github.com/unikorn-cloud/core/pkg/server/conversion"
	"github.com/unikorn-cloud/core/pkg/server/errors"
	"github.com/unikorn-cloud/core/pkg/server/reservedtags"
	"github.com/unikorn-cloud/core/pkg/server/saga"
	coreutil "github.com/unikorn-cloud/core/pkg/server/util"
	"github.com/unikorn-cloud/identity/pkg/authz"
	identityclient "github.com/unikorn-cloud/identity/pkg/client"
	"github.com/unikorn-cloud/identity/pkg/handler/common"
	identityids "github.com/unikorn-cloud/identity/pkg/ids"
	identityapi "github.com/unikorn-cloud/identity/pkg/openapi"
	"github.com/unikorn-cloud/identity/pkg/principal"
	"github.com/unikorn-cloud/identity/pkg/rbac"
	regionv1 "github.com/unikorn-cloud/region/pkg/apis/unikorn/v1alpha1"
	regionconstants "github.com/unikorn-cloud/region/pkg/constants"
	regionids "github.com/unikorn-cloud/region/pkg/ids"
	regionapi "github.com/unikorn-cloud/region/pkg/openapi"
	regionuserdata "github.com/unikorn-cloud/region/pkg/userdata"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Client struct {
	// client ia a Kubernetes client.
	client client.Client
	// namespace we are running in.
	namespace string
	// identity is a client to access the identity service.
	identity identityapi.ClientWithResponsesInterface
	// region is a client to access regions.
	region regionapi.ClientWithResponsesInterface
	// reservedTags reserves tag prefixes for the holders of an RBAC endpoint.
	reservedTags reservedtags.Options
}

// New creates a new client.
func NewClient(client client.Client, namespace string, identity identityapi.ClientWithResponsesInterface, region regionapi.ClientWithResponsesInterface, reservedTags reservedtags.Options) *Client {
	return &Client{
		client:       client,
		namespace:    namespace,
		identity:     identity,
		region:       region,
		reservedTags: reservedTags,
	}
}

// holdsReservedTagEndpoint reports whether the caller holds a reserved tag
// prefix's endpoint in the instance's project.  It MUST NOT record a decision,
// as not holding one is a normal outcome, not a denied request.
func holdsReservedTagEndpoint(ctx context.Context, operation identityapi.AclOperation, organizationID identityids.OrganizationID, projectID identityids.ProjectID) reservedtags.Holds {
	return func(endpoint string) bool {
		return rbac.PermitsProjectScopeID(ctx, endpoint, operation, organizationID, projectID)
	}
}

func convertCreateToUpdateRequest(in *computeapi.InstanceCreate) (*computeapi.InstanceUpdate, error) {
	t, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to marshal request", err)
	}

	out := &computeapi.InstanceUpdate{}

	if err := json.Unmarshal(t, out); err != nil {
		return nil, fmt.Errorf("%w: failed to unmarshal request", err)
	}

	return out, nil
}

func ConvertNetworking(in *computev1.ComputeInstanceNetworking) *computeapi.InstanceNetworking {
	if in == nil {
		return nil
	}

	var out computeapi.InstanceNetworking

	if in.PublicIP {
		out.PublicIP = ptr.To(true)
	}

	if len(in.SecurityGroupIDs) > 0 {
		out.SecurityGroups = ptr.To(in.SecurityGroupIDs)
	}

	if len(in.AllowedSourceAddresses) > 0 {
		allowedSourceAddresses := make([]string, len(in.AllowedSourceAddresses))

		for i := range in.AllowedSourceAddresses {
			allowedSourceAddresses[i] = in.AllowedSourceAddresses[i].String()
		}

		out.AllowedSourceAddresses = ptr.To(allowedSourceAddresses)
	}

	if reflect.ValueOf(out).IsZero() {
		return nil
	}

	return &out
}

func ConvertUserData(in []byte) *[]byte {
	if in == nil {
		return nil
	}

	return &in
}

func convertVolumes(in []computev1.ComputeInstanceVolumeSpec) (*computeapi.InstanceVolumeList, error) {
	if len(in) == 0 {
		//nolint:nilnil
		return nil, nil
	}

	out := make(computeapi.InstanceVolumeList, len(in))

	for i := range in {
		id, err := regionids.ParseVolumeID(in[i].ID)
		if err != nil {
			return nil, err
		}

		out[i] = id
	}

	return &out, nil
}

func generateVolumes(in *computeapi.InstanceVolumeList) []computev1.ComputeInstanceVolumeSpec {
	if in == nil {
		return nil
	}

	out := make([]computev1.ComputeInstanceVolumeSpec, len(*in))

	for i := range *in {
		out[i].ID = (*in)[i].String()
	}

	return out
}

func updatedVolumes(in *computeapi.InstanceVolumeList, current []computev1.ComputeInstanceVolumeSpec) []computev1.ComputeInstanceVolumeSpec {
	if in == nil {
		return current
	}

	return generateVolumes(in)
}

// updatedInstance is the stored instance with the update applied. The SSH CA
// is create-time only and MUST be kept from the stored instance, or omitting
// it on update would clear it here while region keeps it.
func updatedInstance(current, required *computev1.ComputeInstance, request *computeapi.InstanceUpdate) *computev1.ComputeInstance {
	updated := current.DeepCopy()
	updated.Labels = required.Labels
	updated.Annotations = required.Annotations
	updated.Spec = required.Spec
	updated.Spec.SSHCertificateAuthorityID = current.Spec.SSHCertificateAuthorityID
	updated.Spec.Volumes = updatedVolumes(request.Spec.Volumes, current.Spec.Volumes)

	return updated
}

func convertVolumeStatuses(in []computev1.ComputeInstanceVolumeStatus) (*computeapi.InstanceVolumeStatusList, error) {
	if len(in) == 0 {
		//nolint:nilnil
		return nil, nil
	}

	out := make(computeapi.InstanceVolumeStatusList, len(in))

	for i := range in {
		id, err := regionids.ParseVolumeID(in[i].ID)
		if err != nil {
			return nil, err
		}

		out[i] = computeapi.InstanceVolumeStatus{
			Id:                 id,
			ProvisioningStatus: in[i].ProvisioningStatus,
			Device:             in[i].Device,
		}
		if in[i].Message != "" {
			out[i].Message = ptr.To(in[i].Message)
		}
	}

	return &out, nil
}

// instancePowerState projects the instance's Active condition (the lifecycle/power
// axis mirrored from the backing region server) onto the API enum. An absent
// condition or an unrecognised reason yields nil, so the field is omitted rather
// than reported as a bogus value; this matches the provisioner-side ingest
// convention, keep them in lockstep.

//nolint:cyclop // The explicit lifecycle mapping keeps unknown states fail-closed.
func instancePowerState(in *computev1.ComputeInstance) *regionapi.InstanceLifecyclePhase {
	active, err := computev1.GetActiveCondition(in)
	if err != nil {
		return nil
	}

	switch active.Reason {
	case regionv1.ActiveConditionReasonPending:
		return ptr.To(regionapi.InstanceLifecyclePhasePending)
	case regionv1.ActiveConditionReasonQueued:
		return ptr.To(regionapi.InstanceLifecyclePhaseQueued)
	case regionv1.ActiveConditionReasonBuilding:
		return ptr.To(regionapi.InstanceLifecyclePhaseBuilding)
	case regionv1.ActiveConditionReasonRebuilding:
		return ptr.To(regionapi.InstanceLifecyclePhaseRebuilding)
	case regionv1.ActiveConditionReasonRebooting:
		return ptr.To(regionapi.InstanceLifecyclePhaseRebooting)
	case regionv1.ActiveConditionReasonRunning:
		return ptr.To(regionapi.InstanceLifecyclePhaseRunning)
	case regionv1.ActiveConditionReasonStopping:
		return ptr.To(regionapi.InstanceLifecyclePhaseStopping)
	case regionv1.ActiveConditionReasonStopped:
		return ptr.To(regionapi.InstanceLifecyclePhaseStopped)
	case regionv1.ActiveConditionReasonError:
		return ptr.To(regionapi.InstanceLifecyclePhaseError)
	}

	return nil
}

// parseOptionalSSHCertificateAuthorityID parses an optional SSH certificate authority
// ID stored as a string on the CRD back to the typed ID, failing closed on a malformed
// value. A nil input (no CA referenced) yields a nil output.
func parseOptionalSSHCertificateAuthorityID(in *string) (*regionapi.SshCertificateAuthorityId, error) {
	if in == nil {
		//nolint:nilnil
		return nil, nil
	}

	id, err := regionids.ParseSSHCertificateAuthorityID(*in)
	if err != nil {
		return nil, err
	}

	return &id, nil
}

func convert(in *computev1.ComputeInstance) (*computeapi.InstanceRead, error) {
	// The flavor, image and SSH CA IDs are stored as strings on the CRD spec; parse
	// them back to the typed IDs for the read model. They were UUID-validated on the
	// write path, so a malformed value here means a tampered resource: fail closed.
	flavorID, err := regionids.ParseFlavorID(in.Spec.FlavorID)
	if err != nil {
		return nil, err
	}

	imageID, err := regionids.ParseImageID(in.Spec.ImageID)
	if err != nil {
		return nil, err
	}

	sshCertificateAuthorityID, err := parseOptionalSSHCertificateAuthorityID(in.Spec.SSHCertificateAuthorityID)
	if err != nil {
		return nil, err
	}

	volumes, err := convertVolumes(in.Spec.Volumes)
	if err != nil {
		return nil, err
	}

	volumeStatuses, err := convertVolumeStatuses(in.Status.Volumes)
	if err != nil {
		return nil, err
	}

	out := &computeapi.InstanceRead{
		Metadata: conversion.ProjectScopedResourceReadMetadata(in, in.Spec.Tags),
		Spec: computeapi.InstanceSpec{
			FlavorId:                  flavorID,
			ImageId:                   imageID,
			Networking:                ConvertNetworking(in.Spec.Networking),
			SshCertificateAuthorityId: sshCertificateAuthorityID,
			UserData:                  ConvertUserData(in.Spec.UserData),
			Volumes:                   volumes,
		},
		Status: computeapi.InstanceStatus{
			RegionId:   in.Labels[regionconstants.RegionLabel],
			NetworkId:  in.Labels[regionconstants.NetworkLabel],
			PowerState: instancePowerState(in),
			PrivateIP:  in.Status.PrivateIP,
			PublicIP:   in.Status.PublicIP,
			MacAddress: in.Status.MACAddress,
			Volumes:    volumeStatuses,
		},
	}

	return out, nil
}

func convertList(in *computev1.ComputeInstanceList) ([]computeapi.InstanceRead, error) {
	out := make([]computeapi.InstanceRead, len(in.Items))

	for i := range in.Items {
		item, err := convert(&in.Items[i])
		if err != nil {
			return nil, err
		}

		out[i] = *item
	}

	return out, nil
}

// scopeFromLabels recovers the typed owning organization and project IDs from a
// resource's labels, failing closed if either is missing or malformed.
func scopeFromLabels(l map[string]string) (identityids.OrganizationID, identityids.ProjectID, error) {
	organizationID, err := identityids.ParseOrganizationID(l[coreconstants.OrganizationLabel])
	if err != nil {
		return identityids.OrganizationID{}, identityids.ProjectID{}, err
	}

	projectID, err := identityids.ParseProjectID(l[coreconstants.ProjectLabel])
	if err != nil {
		return identityids.OrganizationID{}, identityids.ProjectID{}, err
	}

	return organizationID, projectID, nil
}

func GenerateNetworking(in *computeapi.InstanceNetworking) (*computev1.ComputeInstanceNetworking, error) {
	if in == nil {
		//nolint:nilnil
		return nil, nil
	}

	var temp computev1.ComputeInstanceNetworking

	networking := *in

	if networking.PublicIP != nil {
		temp.PublicIP = *networking.PublicIP
	}

	if networking.SecurityGroups != nil {
		temp.SecurityGroupIDs = *networking.SecurityGroups
	}

	if networking.AllowedSourceAddresses != nil {
		allowedSourceAddresses := *networking.AllowedSourceAddresses

		temp.AllowedSourceAddresses = make([]corev1.IPv4Prefix, len(allowedSourceAddresses))

		for i, v := range allowedSourceAddresses {
			_, prefix, err := net.ParseCIDR(v)
			if err != nil {
				return nil, errors.OAuth2InvalidRequest("failed to parse IPv4 prefix").WithError(err)
			}

			temp.AllowedSourceAddresses[i] = corev1.IPv4Prefix{
				IPNet: *prefix,
			}
		}
	}

	if reflect.ValueOf(temp).IsZero() {
		//nolint:nilnil
		return nil, nil
	}

	return &temp, nil
}

func GenerateUserData(in *[]byte) []byte {
	if in == nil || len(*in) == 0 {
		return nil
	}

	return *in
}

// withStoredUserData resolves an update's user-data as region does: omitted
// keeps the stored value, "" clears it, and anything else replaces it.
// It runs before validation so an unchanged payload is not re-checked.
func withStoredUserData(current *computev1.ComputeInstance, request *computeapi.InstanceUpdate) *computeapi.InstanceUpdate {
	if request.Spec.UserData != nil || current.Spec.UserData == nil {
		return request
	}

	resolved := *request
	resolved.Spec.UserData = ptr.To(slices.Clone(current.Spec.UserData))

	return &resolved
}

// validateUpdatedUserData applies the create rules to user-data on update,
// but only when it changes, or a flavor change will recreate the server
// through region's create. Unchanged user-data is never re-checked otherwise,
// so instances stored under older rules stay updatable. The stored CA governs,
// as it does in region. See the README.
func validateUpdatedUserData(current *computev1.ComputeInstance, request *computeapi.InstanceUpdate) error {
	userDataChanged := !bytes.Equal(current.Spec.UserData, GenerateUserData(request.Spec.UserData))

	if !userDataChanged && sameFlavor(current.Spec.FlavorID, request.Spec.FlavorId) {
		return nil
	}

	return regionuserdata.Validate(request.Spec.UserData, current.Spec.SSHCertificateAuthorityID != nil)
}

// validateSSHCertificateAuthorityUnchanged: the CA is set at create only, as
// in region, because SSH trust is set up by first-boot user-data and cannot be
// reconciled afterwards. Omitting it on update keeps the stored one.
func validateSSHCertificateAuthorityUnchanged(current *computev1.ComputeInstance, request *computeapi.InstanceUpdate) error {
	if request.Spec.SshCertificateAuthorityId == nil || sameSSHCertificateAuthority(current.Spec.SSHCertificateAuthorityID, request.Spec.SshCertificateAuthorityId) {
		return nil
	}

	return errors.HTTPUnprocessableContent("instance SSH certificate authorities are immutable")
}

// sameSSHCertificateAuthority compares IDs, not strings: older instances may
// store a non-canonical form. One that does not parse counts as changed.
func sameSSHCertificateAuthority(stored *string, requested *regionapi.SshCertificateAuthorityId) bool {
	if stored == nil || requested == nil {
		return stored == nil && requested == nil
	}

	id, err := regionids.ParseSSHCertificateAuthorityID(*stored)

	return err == nil && id == *requested
}

func sameFlavor(stored string, requested regionapi.FlavorId) bool {
	id, err := regionids.ParseFlavorID(stored)

	return err == nil && id == requested
}

func (c *Client) validateSSHCertificateAuthorityReference(ctx context.Context, organizationID identityids.OrganizationID, projectID identityids.ProjectID, sshCertificateAuthorityID *regionapi.SshCertificateAuthorityId) error {
	if sshCertificateAuthorityID == nil {
		return nil
	}

	response, err := c.region.GetApiV2SshcertificateauthoritiesSshCertificateAuthorityIDWithResponse(ctx, *sshCertificateAuthorityID)
	if err != nil {
		return err
	}

	if response.StatusCode() != http.StatusOK {
		return errors.PropagateError(response.HTTPResponse, response)
	}

	return validateSSHCertificateAuthorityScope(response.JSON200, organizationID, projectID)
}

func validateSSHCertificateAuthorityScope(resource *regionapi.SshCertificateAuthorityV2Response, organizationID identityids.OrganizationID, projectID identityids.ProjectID) error {
	if resource.Metadata.OrganizationId != organizationID.String() || resource.Metadata.ProjectId != projectID.String() {
		return errors.HTTPUnprocessableContent("sshCertificateAuthorityId must reference an SSH certificate authority in the same organization and project as the instance")
	}

	return nil
}

func validateNetworkScope(resource *regionapi.NetworkV2Read, organizationID identityids.OrganizationID, projectID identityids.ProjectID) error {
	if resource.Metadata.OrganizationId != organizationID.String() || resource.Metadata.ProjectId != projectID.String() {
		return errors.HTTPUnprocessableContent("networkId must reference a network in the same organization and project as the instance")
	}

	return nil
}

func validateVolumeScope(resource *regionapi.VolumeV2Response, organizationID identityids.OrganizationID, projectID identityids.ProjectID, regionID regionids.RegionID) error {
	if resource.Metadata.OrganizationId != organizationID.String() || resource.Metadata.ProjectId != projectID.String() || resource.Status.RegionId != regionID {
		return errors.HTTPUnprocessableContent("volumes must reference volumes in the same organization, project, and region as the instance")
	}

	return nil
}

func validateUniqueVolumes(volumes computeapi.InstanceVolumeList) error {
	seen := map[regionids.VolumeID]struct{}{}

	for _, id := range volumes {
		if _, ok := seen[id]; ok {
			return errors.HTTPUnprocessableContent("volumes must not contain duplicate IDs")
		}

		seen[id] = struct{}{}
	}

	return nil
}

func (c *Client) getVolume(ctx context.Context, id regionids.VolumeID) (*regionapi.VolumeV2Response, error) {
	response, err := c.region.GetApiV2VolumesVolumeIDWithResponse(ctx, id)
	if err != nil {
		return nil, err
	}

	if response.StatusCode() == http.StatusForbidden {
		return nil, errors.HTTPNotFound()
	}

	if response.StatusCode() != http.StatusOK {
		return nil, errors.PropagateError(response.HTTPResponse, response)
	}

	return response.JSON200, nil
}

func (c *Client) getVolumes(ctx context.Context, volumes computeapi.InstanceVolumeList) ([]*regionapi.VolumeV2Response, error) {
	resources := make([]*regionapi.VolumeV2Response, 0, len(volumes))

	for _, id := range volumes {
		resource, err := c.getVolume(ctx, id)
		if err != nil {
			return nil, err
		}

		resources = append(resources, resource)
	}

	return resources, nil
}

// validateVolume rejects a volume the instance can never use. A volume attached
// to another instance is accepted: region holds the instance until it is free.
func validateVolume(resource *regionapi.VolumeV2Response, organizationID identityids.OrganizationID, projectID identityids.ProjectID, regionID regionids.RegionID, networkID regionids.NetworkID) error {
	if err := validateVolumeScope(resource, organizationID, projectID, regionID); err != nil {
		return err
	}

	if resource.Spec.NetworkId != networkID {
		return errors.HTTPUnprocessableContent("a referenced volume must belong to the same network as the instance")
	}

	if resource.Metadata.ProvisioningStatus == coreapi.ResourceProvisioningStatusDeprovisioning {
		return errors.HTTPUnprocessableContent("volume is being deleted")
	}

	return nil
}

func (c *Client) getVolumeClasses(ctx context.Context, regionID regionids.RegionID) (regionapi.VolumeClassListV2Response, error) {
	params := &regionapi.GetApiV2VolumeclassesParams{
		RegionID: &regionapi.RegionIDQueryParameter{regionID.String()},
	}

	response, err := c.region.GetApiV2VolumeclassesWithResponse(ctx, params)
	if err != nil {
		return nil, err
	}

	if response.StatusCode() != http.StatusOK {
		return nil, errors.PropagateError(response.HTTPResponse, response)
	}

	return *response.JSON200, nil
}

func validateVolumeClasses(resources []*regionapi.VolumeV2Response, classes regionapi.VolumeClassListV2Response, flavorID regionids.FlavorID) error {
	for _, resource := range resources {
		index := slices.IndexFunc(classes, func(class regionapi.VolumeClassV2Read) bool {
			return class.Metadata.Id == resource.Spec.VolumeClassId
		})
		if index < 0 {
			return errors.HTTPUnprocessableContent(fmt.Sprintf("volume class %s was not found in the instance region", resource.Spec.VolumeClassId))
		}

		supportedFlavorIDs := classes[index].Spec.SupportedFlavorIds
		if supportedFlavorIDs == nil || len(*supportedFlavorIDs) == 0 || !slices.Contains(*supportedFlavorIDs, flavorID) {
			return errors.HTTPUnprocessableContent("volume class does not support the server flavor")
		}
	}

	return nil
}

func (c *Client) validateVolumes(ctx context.Context, volumes *computeapi.InstanceVolumeList, organizationID identityids.OrganizationID, projectID identityids.ProjectID, regionID regionids.RegionID, networkID regionids.NetworkID, flavorID regionids.FlavorID) error {
	if volumes == nil || len(*volumes) == 0 {
		return nil
	}

	if err := validateUniqueVolumes(*volumes); err != nil {
		return err
	}

	resources, err := c.getVolumes(ctx, *volumes)
	if err != nil {
		return err
	}

	for _, resource := range resources {
		if err := validateVolume(resource, organizationID, projectID, regionID, networkID); err != nil {
			return err
		}
	}

	classes, err := c.getVolumeClasses(ctx, regionID)
	if err != nil {
		return err
	}

	return validateVolumeClasses(resources, classes, flavorID)
}

func (c *Client) validateUpdateVolumes(ctx context.Context, volumes *computeapi.InstanceVolumeList, currentVolumes []computev1.ComputeInstanceVolumeSpec, currentFlavorID string, organizationID identityids.OrganizationID, projectID identityids.ProjectID, regionID regionids.RegionID, networkID regionids.NetworkID, flavorID regionids.FlavorID) error {
	if volumes != nil {
		return c.validateVolumes(ctx, volumes, organizationID, projectID, regionID, networkID, flavorID)
	}

	if currentFlavorID == flavorID.String() || len(currentVolumes) == 0 {
		return nil
	}

	retainedVolumes, err := convertVolumes(currentVolumes)
	if err != nil {
		return err
	}

	resources, err := c.getVolumes(ctx, *retainedVolumes)
	if err != nil {
		return err
	}

	classes, err := c.getVolumeClasses(ctx, regionID)
	if err != nil {
		return err
	}

	return validateVolumeClasses(resources, classes, flavorID)
}

func (c *Client) validateCreateRequest(ctx context.Context, request *computeapi.InstanceCreate, organizationID identityids.OrganizationID, projectID identityids.ProjectID, regionID regionids.RegionID) (*regionapi.Flavor, error) {
	flavor, _, err := c.getAndValidateFlavorAndImage(principal.NewImpersonateContext(ctx), organizationID, regionID, request.Spec.FlavorId, request.Spec.ImageId)
	if err != nil {
		return nil, err
	}

	if err := c.validateSecurityGroups(principal.NewImpersonateContext(ctx), request.Spec.NetworkId, request.Spec.Networking); err != nil {
		return nil, err
	}

	// Reject user-data that is not recognizable cloud-init, so a malformed
	// payload surfaces as a 422 at the instance boundary rather than failing
	// region-side during managed cloud-init augmentation or silently inside the
	// guest at boot. The shared helper owns the 422 construction so the
	// behaviour is identical to the region servers API by construction.
	if err := regionuserdata.Validate(request.Spec.UserData, request.Spec.SshCertificateAuthorityId != nil); err != nil {
		return nil, err
	}

	if err := c.validateSSHCertificateAuthorityReference(principal.NewImpersonateContext(ctx), organizationID, projectID, request.Spec.SshCertificateAuthorityId); err != nil {
		return nil, err
	}

	if err := c.validateVolumes(principal.NewImpersonateContext(ctx), request.Spec.Volumes, organizationID, projectID, regionID, request.Spec.NetworkId, request.Spec.FlavorId); err != nil {
		return nil, err
	}

	return flavor, nil
}

func (c *Client) validateUpdateRequest(ctx context.Context, request *computeapi.InstanceUpdate, current *computev1.ComputeInstance, organizationID identityids.OrganizationID, projectID identityids.ProjectID, regionID regionids.RegionID, networkID regionids.NetworkID) error {
	if err := c.validateSecurityGroups(principal.NewImpersonateContext(ctx), networkID, request.Spec.Networking); err != nil {
		return err
	}

	if err := validateSSHCertificateAuthorityUnchanged(current, request); err != nil {
		return err
	}

	if err := validateUpdatedUserData(current, request); err != nil {
		return err
	}

	if err := c.validateUpdateVolumes(principal.NewImpersonateContext(ctx), request.Spec.Volumes, current.Spec.Volumes, current.Spec.FlavorID, organizationID, projectID, regionID, networkID, request.Spec.FlavorId); err != nil {
		return err
	}

	// Checked against the tags of the version being written, which the update
	// saga writes under an optimistic lock.
	return c.reservedTags.OnUpdate(ctx, current.Spec.Tags, conversion.GenerateTagList(request.Metadata.Tags), holdsReservedTagEndpoint(ctx, identityapi.Update, organizationID, projectID))
}

func (c *Client) generate(ctx context.Context, in *computeapi.InstanceUpdate, organizationID identityids.OrganizationID, projectID identityids.ProjectID, regionID regionids.RegionID, networkID regionids.NetworkID) (*computev1.ComputeInstance, error) {
	networking, err := GenerateNetworking(in.Spec.Networking)
	if err != nil {
		return nil, err
	}

	// The network ID is a UUID-backed typed ID; the deterministic metadata builder
	// keys the instance namespace off it.
	networkNamespace := uuid.UUID(networkID)

	var sshCertificateAuthorityID *string
	if in.Spec.SshCertificateAuthorityId != nil {
		sshCertificateAuthorityID = ptr.To(in.Spec.SshCertificateAuthorityId.String())
	}

	out := &computev1.ComputeInstance{
		ObjectMeta: conversion.NewDeterministicObjectMetadata(&in.Metadata, c.namespace, networkNamespace, in.Metadata.Name).
			WithOrganization(organizationID.String()).
			WithProject(projectID.String()).
			WithLabel(regionconstants.RegionLabel, regionID.String()).
			WithLabel(regionconstants.NetworkLabel, networkID.String()).
			Get(),
		Spec: computev1.ComputeInstanceSpec{
			Tags: conversion.GenerateTagList(in.Metadata.Tags),
			MachineGeneric: corev1.MachineGeneric{
				FlavorID: in.Spec.FlavorId.String(),
				ImageID:  in.Spec.ImageId.String(),
			},
			Networking:                networking,
			SSHCertificateAuthorityID: sshCertificateAuthorityID,
			UserData:                  GenerateUserData(in.Spec.UserData),
			Volumes:                   generateVolumes(in.Spec.Volumes),
		},
	}

	if err := util.InjectUserPrincipal(ctx, organizationID, projectID); err != nil {
		return nil, fmt.Errorf("%w: unable to set principal information", err)
	}

	if err := common.SetIdentityMetadata(ctx, &out.ObjectMeta); err != nil {
		return nil, fmt.Errorf("%w: failed to set identity metadata", err)
	}

	return out, nil
}

func (c *Client) List(ctx context.Context, params computeapi.GetApiV2InstancesParams) (computeapi.InstancesRead, error) {
	var err error

	selector := labels.Everything()

	selector, err = rbac.AddOrganizationAndProjectIDQuery(ctx, selector, util.OrganizationIDQuery(params.OrganizationID), util.ProjectIDQuery(params.ProjectID))
	if err != nil {
		return nil, fmt.Errorf("%w: failed to add identity label selector", err)
	}

	selector, err = util.AddRegionIDQuery(selector, params.RegionID)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to add region label selector", err)
	}

	selector, err = util.AddNetworkIDQuery(selector, params.NetworkID)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to add network label selector", err)
	}

	options := &client.ListOptions{
		Namespace:     c.namespace,
		LabelSelector: selector,
	}

	result := &computev1.ComputeInstanceList{}

	if err := c.client.List(ctx, result, options); err != nil {
		return nil, fmt.Errorf("%w: unable to list instances", err)
	}

	tagSelector, err := coreutil.DecodeTagSelectorParam(params.Tag)
	if err != nil {
		return nil, err
	}

	result.Items = slices.DeleteFunc(result.Items, func(resource computev1.ComputeInstance) bool {
		if !resource.Spec.Tags.ContainsAll(tagSelector) {
			return true
		}

		// Scope is recovered from the resource's labels (plain strings); parse to typed
		// IDs for the scope check and fail closed (drop the resource) if malformed.
		organizationID, projectID, err := scopeFromLabels(resource.Labels)
		if err != nil {
			return true
		}

		return !rbac.PermitsProjectScopeID(ctx, "compute:instances", identityapi.Read, organizationID, projectID)
	})

	slices.SortStableFunc(result.Items, func(a, b computev1.ComputeInstance) int {
		return cmp.Compare(a.Name, b.Name)
	})

	return convertList(result)
}

func (c *Client) generateAllocation(flavor *regionapi.Flavor, publicIP bool) identityapi.ResourceAllocationList {
	var gpus int

	if flavor.Spec.Gpu != nil {
		gpus = flavor.Spec.Gpu.PhysicalCount
	}

	var floatingips int

	if publicIP {
		floatingips = 1
	}

	required := identityapi.ResourceAllocationList{
		{
			Kind:      "servers",
			Committed: 1,
		},
		{
			Kind:      "gpus",
			Committed: gpus,
		},
		{
			Kind:      "floatingips",
			Committed: floatingips,
		},
	}

	return required
}

func (c *Client) getFlavor(ctx context.Context, organizationID identityids.OrganizationID, regionID regionids.RegionID, id regionids.FlavorID) (*regionapi.Flavor, error) {
	resources, err := region.New(c.region).Flavors(ctx, organizationID, regionID)
	if err != nil {
		return nil, err
	}

	match := func(resource regionapi.Flavor) bool {
		return resource.Metadata.Id == id.String()
	}

	index := slices.IndexFunc(resources, match)
	if index < 0 {
		return nil, errors.OAuth2InvalidRequest("requested flavor does not exist or is not accessible")
	}

	return &resources[index], nil
}

func (c *Client) getImage(ctx context.Context, organizationID identityids.OrganizationID, regionID regionids.RegionID, id regionids.ImageID) (*regionapi.Image, error) {
	resources, err := region.New(c.region).AvailableImages(ctx, organizationID, regionID)
	if err != nil {
		return nil, err
	}

	match := func(resource regionapi.Image) bool {
		return resource.Metadata.Id == id.String()
	}

	index := slices.IndexFunc(resources, match)
	if index < 0 {
		return nil, errors.OAuth2InvalidRequest("requested image does not exist or is not accessible")
	}

	return &resources[index], nil
}

func (c *Client) validateSecurityGroups(ctx context.Context, networkID regionids.NetworkID, networking *computeapi.InstanceNetworking) error {
	if networking == nil || networking.SecurityGroups == nil {
		return nil
	}

	for _, id := range *networking.SecurityGroups {
		// Security group IDs arrive as a list of plain strings (stored/echoed from
		// the read path); parse each to the typed ID, failing closed if malformed.
		securityGroupID, err := regionids.ParseSecurityGroupID(id)
		if err != nil {
			return err
		}

		securityGroup, err := region.GetSecurityGroup(ctx, c.region, securityGroupID)
		if err != nil {
			return err
		}

		if err := validateSecurityGroupNetwork(securityGroup, networkID); err != nil {
			return err
		}
	}

	return nil
}

// validateSecurityGroupNetwork denies a security group reference that belongs to a
// different network. A security group fetched from the region service only proves the
// caller MAY see it, which a caller authorized across several tenancies satisfies even
// for a security group in another network. A network belongs to exactly one identity
// (one underlying OpenStack project), which belongs to one organization and project,
// so requiring the security group to share the instance's network closes the
// cross-tenancy hole at its natural granularity and matches what OpenStack permits. The
// owning network is the read model's status.networkId, the same field region enforces
// against, so the identical rule applies across both services.
func validateSecurityGroupNetwork(resource *regionapi.SecurityGroupV2Read, networkID regionids.NetworkID) error {
	if resource.Status.NetworkId != networkID.String() {
		return errors.HTTPUnprocessableContent("a referenced security group must belong to the same network as the instance")
	}

	return nil
}

//nolint:unparam
func (c *Client) getAndValidateFlavorAndImage(ctx context.Context, organizationID identityids.OrganizationID, regionID regionids.RegionID, flavorID regionids.FlavorID, imageID regionids.ImageID) (*regionapi.Flavor, *regionapi.Image, error) {
	flavor, err := c.getFlavor(ctx, organizationID, regionID, flavorID)
	if err != nil {
		return nil, nil, err
	}

	image, err := c.getImage(ctx, organizationID, regionID, imageID)
	if err != nil {
		return nil, nil, err
	}

	if err := validateFlavorAndImage(flavor, image); err != nil {
		return nil, nil, err
	}

	return flavor, image, nil
}

func validateFlavorAndImage(flavor *regionapi.Flavor, image *regionapi.Image) error {
	// An image still uploading is accepted: region waits for it and checks the fit again once it is ready.
	if image.Status.State == regionapi.ImageStateFailed {
		return errors.OAuth2InvalidRequest("Image has failed; select a different image")
	}

	if flavor.Spec.Architecture != image.Spec.Architecture {
		return errors.OAuth2InvalidRequest("CPU architecture of flavor (", flavor.Spec.Architecture, ") does not match that of the image (", image.Spec.Architecture, "}")
	}

	if flavor.Spec.Disk < image.Spec.SizeGiB {
		return errors.OAuth2InvalidRequest("Flavor disk (", flavor.Spec.Disk, " GIB) is too small for the image (", image.Spec.SizeGiB, " GiB)")
	}

	if err := ValidateVirtualization(flavor, image); err != nil {
		return err
	}

	return nil
}

func ValidateVirtualization(flavor *regionapi.Flavor, image *regionapi.Image) error {
	flavorBaremetal := flavor.Spec.Baremetal != nil && *flavor.Spec.Baremetal

	switch image.Spec.Virtualization {
	case regionapi.ImageVirtualizationAny:
		// compatible with both baremetal and VM flavors
	case regionapi.ImageVirtualizationBaremetal:
		if !flavorBaremetal {
			return errors.OAuth2InvalidRequest("image requires a baremetal flavor")
		}
	case regionapi.ImageVirtualizationVirtualized:
		if flavorBaremetal {
			return errors.OAuth2InvalidRequest("image requires a virtualized flavor")
		}
	}

	return nil
}

type createSaga struct {
	client   *Client
	resource *computev1.ComputeInstance
	flavor   *regionapi.Flavor
}

func newCreateSaga(client *Client, resource *computev1.ComputeInstance, flavor *regionapi.Flavor) *createSaga {
	return &createSaga{
		client:   client,
		resource: resource,
		flavor:   flavor,
	}
}

func (s *createSaga) createAllocation(ctx context.Context) error {
	required := s.client.generateAllocation(s.flavor, s.resource.PublicIPEnabled())

	return identityclient.NewAllocations(s.client.client, s.client.identity).Create(ctx, s.resource, required)
}

func (s *createSaga) deleteAllocation(ctx context.Context) error {
	return identityclient.NewAllocations(s.client.client, s.client.identity).Delete(ctx, s.resource)
}

func (s *createSaga) createInstance(ctx context.Context) error {
	if err := s.client.client.Create(ctx, s.resource); err != nil {
		if kerrors.IsAlreadyExists(err) {
			return errors.HTTPConflict()
		}

		return fmt.Errorf("%w: unable to create instance", err)
	}

	return nil
}

func (s *createSaga) Actions() []saga.Action {
	return []saga.Action{
		saga.NewAction("create quota allocation", s.createAllocation, s.deleteAllocation),
		saga.NewAction("create instance", s.createInstance, nil),
	}
}

// authorizeCreate checks the caller may create instances in the project, and
// owns every reserved tag prefix the request writes under.
func (c *Client) authorizeCreate(ctx context.Context, request *computeapi.InstanceCreate) error {
	organizationID := request.Spec.OrganizationId
	projectID := request.Spec.ProjectId

	target := authz.Target{
		Endpoint:  "compute:instances",
		Operation: authz.Create,
		Kind:      authz.Primary,
	}

	if err := rbac.AllowProjectScopeCreateOn(ctx, c.identity, target, organizationID, projectID); err != nil {
		return err
	}

	return c.reservedTags.OnCreate(ctx, conversion.GenerateTagList(request.Metadata.Tags), holdsReservedTagEndpoint(ctx, identityapi.Create, organizationID, projectID))
}

func (c *Client) Create(ctx context.Context, request *computeapi.InstanceCreate) (*computeapi.InstanceRead, error) {
	organizationID := request.Spec.OrganizationId
	projectID := request.Spec.ProjectId

	if err := c.authorizeCreate(ctx, request); err != nil {
		return nil, err
	}

	// Inject the org/project into the principal for the impersonated region reads
	// below. Identity builds the impersonated ACL from every organization of the
	// caller and uses the injected one only when that list is empty. Region
	// therefore authorizes a read against the caller's whole ACL, not against the
	// scope of this request. The network read proves only that the caller can see
	// the network, so the scope check below is still required.
	if err := util.InjectUserPrincipal(ctx, organizationID, projectID); err != nil {
		return nil, err
	}

	network, err := region.GetNetwork(principal.NewImpersonateContext(ctx), c.region, request.Spec.NetworkId)
	if err != nil {
		return nil, err
	}

	if err := validateNetworkScope(network, organizationID, projectID); err != nil {
		return nil, err
	}

	// The region ID comes from the region read model (a string); parse it to the
	// typed ID for the downstream region calls, failing closed if malformed.
	regionID, err := regionids.ParseRegionID(network.Status.RegionId)
	if err != nil {
		return nil, err
	}

	flavor, err := c.validateCreateRequest(ctx, request, organizationID, projectID, regionID)
	if err != nil {
		return nil, err
	}

	updateRequest, err := convertCreateToUpdateRequest(request)
	if err != nil {
		return nil, err
	}

	resource, err := c.generate(ctx, updateRequest, organizationID, projectID, regionID, request.Spec.NetworkId)
	if err != nil {
		return nil, err
	}

	s := newCreateSaga(c, resource, flavor)

	if err := saga.Run(ctx, s); err != nil {
		return nil, err
	}

	return convert(resource)
}

// get is the only way to load an instance: it authorizes the operation on it
// exactly once, so an operation cannot reach an instance unchecked, and a
// primary kind makes that decision the request's audit record.  A primary is
// declared before the fetch, so a request that fails on it is still recorded.
// The fetch MUST come before the check, as scope lives in the instance's
// labels, which also keeps 404 ahead of 403.  See the README's Authorization
// section.
func (c *Client) get(ctx context.Context, instanceID computeids.InstanceID, operation authz.Operation, kind authz.Kind) (*computev1.ComputeInstance, error) {
	if kind == authz.Primary {
		authz.Declare(ctx, authz.Target{
			Endpoint:  "compute:instances",
			Operation: operation,
			ObjectID:  uuid.UUID(instanceID),
		})
	}

	result := &computev1.ComputeInstance{}

	if err := c.client.Get(ctx, client.ObjectKey{Namespace: c.namespace, Name: instanceID.String()}, result); err != nil {
		if kerrors.IsNotFound(err) {
			return nil, errors.HTTPNotFound().WithError(err)
		}

		return nil, fmt.Errorf("%w: unable to lookup instance", err)
	}

	organizationID, projectID, err := scopeFromLabels(result.Labels)
	if err != nil {
		return nil, err
	}

	target := authz.Target{
		Endpoint:   "compute:instances",
		Operation:  operation,
		Kind:       kind,
		ObjectName: result.Labels[coreconstants.NameLabel],
		ObjectID:   uuid.UUID(instanceID),
	}

	if err := rbac.AllowProjectScopeOn(ctx, target, organizationID, projectID); err != nil {
		return nil, err
	}

	return result, nil
}

func (c *Client) Get(ctx context.Context, instanceID computeids.InstanceID) (*computeapi.InstanceRead, error) {
	result, err := c.get(ctx, instanceID, authz.Read, authz.Subordinate)
	if err != nil {
		return nil, err
	}

	return convert(result)
}

type updateSaga struct {
	client        *Client
	current       *computev1.ComputeInstance
	updated       *computev1.ComputeInstance
	currentFlavor *regionapi.Flavor
	flavor        *regionapi.Flavor
	// revertBy ends the allocation revert before the update lock expires.
	revertBy time.Time
}

func newUpdateSaga(client *Client, current, updated *computev1.ComputeInstance, currentFlavor, flavor *regionapi.Flavor, revertBy time.Time) *updateSaga {
	return &updateSaga{
		client:        client,
		current:       current,
		updated:       updated,
		currentFlavor: currentFlavor,
		flavor:        flavor,
		revertBy:      revertBy,
	}
}

func (s *updateSaga) updateAllocation(ctx context.Context) error {
	required := s.client.generateAllocation(s.flavor, s.updated.PublicIPEnabled())

	return identityclient.NewAllocations(s.client.client, s.client.identity).Update(ctx, s.current, required)
}

func (s *updateSaga) revertAllocation(ctx context.Context) error {
	// The saga's context has often ended, which may be why it failed.
	ctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), s.revertBy)
	defer cancel()

	required := s.client.generateAllocation(s.currentFlavor, s.current.PublicIPEnabled())

	return identityclient.NewAllocations(s.client.client, s.client.identity).Update(ctx, s.current, required)
}

func (s *updateSaga) updateInstance(ctx context.Context) error {
	if err := s.client.client.Patch(ctx, s.updated, client.MergeFromWithOptions(s.current, &client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("%w: unable to update instance", err)
	}

	return nil
}

func (s *updateSaga) Actions() []saga.Action {
	return []saga.Action{
		saga.NewAction("update quota allocation", s.updateAllocation, s.revertAllocation),
		saga.NewAction("update instance", s.updateInstance, nil),
	}
}

func (c *Client) resolveUpdateFlavors(ctx context.Context, organizationID identityids.OrganizationID, regionID regionids.RegionID, current *computev1.ComputeInstance, request *computeapi.InstanceUpdate) (*regionapi.Flavor, *regionapi.Flavor, error) {
	// The current flavor/image IDs are read back from the CRD spec (strings); parse
	// them to typed IDs, failing closed if malformed.
	currentFlavorID, err := regionids.ParseFlavorID(current.Spec.FlavorID)
	if err != nil {
		return nil, nil, err
	}

	currentImageID, err := regionids.ParseImageID(current.Spec.ImageID)
	if err != nil {
		return nil, nil, err
	}

	currentFlavor, _, err := c.getAndValidateFlavorAndImage(ctx, organizationID, regionID, currentFlavorID, currentImageID)
	if err != nil {
		return nil, nil, err
	}

	flavor, _, err := c.getAndValidateFlavorAndImage(ctx, organizationID, regionID, request.Spec.FlavorId, request.Spec.ImageId)
	if err != nil {
		return nil, nil, err
	}

	return currentFlavor, flavor, nil
}

// updateScope recovers the typed scope, region and network IDs from the
// instance's labels (plain strings, failing closed if malformed).
func updateScope(current *computev1.ComputeInstance) (identityids.OrganizationID, identityids.ProjectID, regionids.RegionID, regionids.NetworkID, error) {
	organizationID, projectID, err := scopeFromLabels(current.Labels)
	if err != nil {
		return identityids.OrganizationID{}, identityids.ProjectID{}, regionids.RegionID{}, regionids.NetworkID{}, err
	}

	regionID, err := regionids.ParseRegionID(current.Labels[regionconstants.RegionLabel])
	if err != nil {
		return identityids.OrganizationID{}, identityids.ProjectID{}, regionids.RegionID{}, regionids.NetworkID{}, err
	}

	networkID, err := regionids.ParseNetworkID(current.Labels[regionconstants.NetworkLabel])
	if err != nil {
		return identityids.OrganizationID{}, identityids.ProjectID{}, regionids.RegionID{}, regionids.NetworkID{}, err
	}

	return organizationID, projectID, regionID, networkID, nil
}

func (c *Client) Update(ctx context.Context, instanceID computeids.InstanceID, request *computeapi.InstanceUpdate) (*computeapi.InstanceRead, error) {
	current, err := c.get(ctx, instanceID, authz.Update, authz.Primary)
	if err != nil {
		return nil, err
	}

	organizationID, projectID, regionID, networkID, err := updateScope(current)
	if err != nil {
		return nil, err
	}

	if current.DeletionTimestamp != nil {
		return nil, errors.OAuth2InvalidRequest("server is being deleted")
	}

	if request.Metadata.Name != current.Labels[coreconstants.NameLabel] {
		return nil, errors.HTTPUnprocessableContent("instance names are immutable")
	}

	if err := util.InjectUserPrincipal(ctx, organizationID, projectID); err != nil {
		return nil, err
	}

	currentFlavor, flavor, err := c.resolveUpdateFlavors(principal.NewImpersonateContext(ctx), organizationID, regionID, current, request)
	if err != nil {
		return nil, err
	}

	request = withStoredUserData(current, request)

	if err := c.validateUpdateRequest(ctx, request, current, organizationID, projectID, regionID, networkID); err != nil {
		return nil, err
	}

	required, err := c.generate(ctx, request, organizationID, projectID, regionID, networkID)
	if err != nil {
		return nil, err
	}

	// Preserve allocation information.
	// TODO: this is smell code, perhaps we want to rejig the interface to accept both
	// current and updated resources, and that can transparently do the preservation.
	required.Annotations[coreconstants.AllocationAnnotation] = current.Annotations[coreconstants.AllocationAnnotation]

	return c.updateLocked(ctx, current, required, request, currentFlavor, flavor)
}

// updateLocked runs the update saga while holding the instance's update lock.
func (c *Client) updateLocked(ctx context.Context, current, required *computev1.ComputeInstance, request *computeapi.InstanceUpdate, currentFlavor, flavor *regionapi.Flavor) (*computeapi.InstanceRead, error) {
	locked, callsEnd, err := c.lockForUpdate(ctx, current)
	if err != nil {
		return nil, err
	}

	lockedContext, cancel := context.WithDeadline(ctx, callsEnd.Add(-updateRevertTime))
	defer cancel()

	// The update's annotations omit the lock, so a successful patch releases it.
	updated := updatedInstance(locked, required, request)

	s := newUpdateSaga(c, locked, updated, currentFlavor, flavor, callsEnd)

	if err := saga.Run(lockedContext, s); err != nil {
		// A call cut off by the deadline or a cancelled request may still
		// land, so the lock is left to expire rather than let another update
		// start meanwhile.
		if lockedContext.Err() == nil {
			c.unlock(ctx, locked)
		}

		return nil, err
	}

	return convert(s.updated)
}

func (c *Client) Delete(ctx context.Context, instanceID computeids.InstanceID) error {
	resource, err := c.get(ctx, instanceID, authz.Delete, authz.Primary)
	if err != nil {
		return err
	}

	if resource.DeletionTimestamp != nil {
		return nil
	}

	if err := c.client.Delete(ctx, resource); err != nil {
		if kerrors.IsNotFound(err) {
			return errors.HTTPNotFound().WithError(err)
		}

		return fmt.Errorf("%w: unable to delete instance", err)
	}

	return nil
}

func (c *Client) serverID(ctx context.Context, instance *computev1.ComputeInstance) (regionids.ServerID, error) {
	// Constrain the search domain.
	params := &regionapi.GetApiV2ServersParams{
		OrganizationID: &computeapi.OrganizationIDQueryParameter{
			instance.Labels[coreconstants.OrganizationLabel],
		},
		ProjectID: &computeapi.ProjectIDQueryParameter{
			instance.Labels[coreconstants.ProjectLabel],
		},
		RegionID: &computeapi.RegionIDQueryParameter{
			instance.Labels[regionconstants.RegionLabel],
		},
		NetworkID: &computeapi.NetworkIDQueryParameter{
			instance.Labels[regionconstants.NetworkLabel],
		},
		Tag: &coreapi.TagSelectorParameter{
			constants.InstanceLabel + "=" + instance.Name,
		},
	}

	response, err := c.region.GetApiV2ServersWithResponse(ctx, params)
	if err != nil {
		return regionids.ServerID{}, fmt.Errorf("%w: unable to query servers for instance", err)
	}

	if response.StatusCode() != http.StatusOK {
		return regionids.ServerID{}, fmt.Errorf("%w: unable to query servers for instance - incorrect status code", coreerrors.ErrAPIStatus)
	}

	servers := *response.JSON200

	if len(servers) != 1 {
		return regionids.ServerID{}, fmt.Errorf("%w: unable to query server for instance - incorrect number of matches", coreerrors.ErrConsistency)
	}

	// The server ID comes from the region read model (a string); parse it to the
	// typed ID used by the region server-action calls, failing closed if malformed.
	return regionids.ParseServerID(servers[0].Metadata.Id)
}

func (c *Client) SSHKey(ctx context.Context, instanceID computeids.InstanceID) (*regionapi.SshKey, error) {
	resource, err := c.get(ctx, instanceID, authz.Read, authz.Subordinate)
	if err != nil {
		return nil, err
	}

	serverID, err := c.serverID(ctx, resource)
	if err != nil {
		return nil, err
	}

	response, err := c.region.GetApiV2ServersServerIDSshkeyWithResponse(ctx, serverID)
	if err != nil {
		return nil, fmt.Errorf("%w: unable to fetch SSH key for instance", err)
	}

	if response.StatusCode() != http.StatusOK {
		return nil, fmt.Errorf("%w: unable to fetch SSH key for instance - incorrect status code", coreerrors.ErrAPIStatus)
	}

	return response.JSON200, nil
}

func (c *Client) Start(ctx context.Context, instanceID computeids.InstanceID) error {
	resource, err := c.get(ctx, instanceID, authz.Action(identityapi.Update, "start"), authz.Primary)
	if err != nil {
		return err
	}

	serverID, err := c.serverID(ctx, resource)
	if err != nil {
		return err
	}

	response, err := c.region.PostApiV2ServersServerIDStartWithResponse(ctx, serverID)
	if err != nil {
		return fmt.Errorf("%w: unable to start server for instance", err)
	}

	if response.StatusCode() != http.StatusAccepted {
		return fmt.Errorf("%w: unable to start server for instance - incorrect status code", coreerrors.ErrAPIStatus)
	}

	return nil
}

func (c *Client) Stop(ctx context.Context, instanceID computeids.InstanceID) error {
	resource, err := c.get(ctx, instanceID, authz.Action(identityapi.Update, "stop"), authz.Primary)
	if err != nil {
		return err
	}

	serverID, err := c.serverID(ctx, resource)
	if err != nil {
		return err
	}

	response, err := c.region.PostApiV2ServersServerIDStopWithResponse(ctx, serverID)
	if err != nil {
		return fmt.Errorf("%w: unable to stop server for instance", err)
	}

	if response.StatusCode() != http.StatusAccepted {
		return fmt.Errorf("%w: unable to stop server for instance - incorrect status code", coreerrors.ErrAPIStatus)
	}

	return nil
}

func (c *Client) Reboot(ctx context.Context, instanceID computeids.InstanceID, params computeapi.PostApiV2InstancesInstanceIDRebootParams) error {
	resource, err := c.get(ctx, instanceID, authz.Action(identityapi.Update, "reboot"), authz.Primary)
	if err != nil {
		return err
	}

	serverID, err := c.serverID(ctx, resource)
	if err != nil {
		return err
	}

	// TODO: we should just pass this through...
	if params.Hard != nil && *params.Hard {
		response, err := c.region.PostApiV2ServersServerIDHardrebootWithResponse(ctx, serverID)
		if err != nil {
			return fmt.Errorf("%w: unable to reboot server for instance", err)
		}

		if response.StatusCode() != http.StatusAccepted {
			return fmt.Errorf("%w: unable to reboot server for instance - incorrect status code", coreerrors.ErrAPIStatus)
		}

		return nil
	}

	response, err := c.region.PostApiV2ServersServerIDSoftrebootWithResponse(ctx, serverID)
	if err != nil {
		return fmt.Errorf("%w: unable to reboot server for instance", err)
	}

	if response.StatusCode() != http.StatusAccepted {
		return fmt.Errorf("%w: unable to reboot server for instance - incorrect status code", coreerrors.ErrAPIStatus)
	}

	return nil
}

// dropSystemTags removes any tags that are reserved for this service to use.
func dropSystemTags(meta *coreapi.ResourceMetadata) {
	if meta.Tags == nil {
		return
	}

	tags := *meta.Tags
	tags = slices.DeleteFunc(tags, func(t coreapi.Tag) bool {
		return strings.HasPrefix(t.Name, constants.SystemTagPrefix)
	})

	meta.Tags = &tags
}

func setTag(meta *coreapi.ResourceMetadata, tag, value string) {
	var tags coreapi.TagList
	if requestTags := meta.Tags; requestTags != nil {
		tags = *requestTags
	}

	tags = append(tags, coreapi.Tag{
		Name:  tag,
		Value: value,
	})

	meta.Tags = &tags
}

func (c *Client) Snapshot(ctx context.Context, instanceID computeids.InstanceID, params computeapi.InstanceSnapshotCreate) (*regionapi.ImageResponse, error) {
	resource, err := c.get(ctx, instanceID, authz.Action(identityapi.Update, "snapshot"), authz.Primary)
	if err != nil {
		return nil, err
	}

	// The snapshot becomes an organization image, so the caller needs image
	// create at organization scope.
	organizationID, projectID, err := scopeFromLabels(resource.Labels)
	if err != nil {
		return nil, err
	}

	imageCreate := authz.Target{
		Endpoint:  "region:images",
		Operation: authz.Create,
		Kind:      authz.Subordinate,
	}

	if err := rbac.AllowOrganizationScopeOn(ctx, imageCreate, organizationID); err != nil {
		return nil, err
	}

	// The image is created with the caller's tags, so they are held to the
	// same reserved prefixes as an instance create.
	if err := c.reservedTags.OnCreate(ctx, conversion.GenerateTagList(params.Metadata.Tags), holdsReservedTagEndpoint(ctx, identityapi.Create, organizationID, projectID)); err != nil {
		return nil, err
	}

	serverID, err := c.serverID(ctx, resource)
	if err != nil {
		return nil, err
	}

	var requestBody regionapi.SnapshotCreate
	requestBody.Metadata = params.Metadata

	dropSystemTags(&requestBody.Metadata)
	setTag(&requestBody.Metadata, constants.InstanceIDTag, instanceID.String())

	requestBody.Spec = regionapi.SnapshotCreateSpec{}

	response, err := c.region.PostApiV2ServersServerIDSnapshotWithResponse(ctx, serverID, requestBody)
	if err != nil {
		return nil, err
	}

	if response.StatusCode() != http.StatusCreated {
		return nil, fmt.Errorf("%w: unable to create snapshot for instance - incorrect status code", coreerrors.ErrAPIStatus)
	}

	return response.JSON201, nil
}

func (c *Client) ConsoleOutput(ctx context.Context, instanceID computeids.InstanceID, params computeapi.GetApiV2InstancesInstanceIDConsoleoutputParams) (*regionapi.ConsoleOutputResponse, error) {
	resource, err := c.get(ctx, instanceID, authz.Read, authz.Subordinate)
	if err != nil {
		return nil, err
	}

	serverID, err := c.serverID(ctx, resource)
	if err != nil {
		return nil, err
	}

	var requestParams *regionapi.GetApiV2ServersServerIDConsoleoutputParams

	if params.Length != nil {
		requestParams = &regionapi.GetApiV2ServersServerIDConsoleoutputParams{
			Length: params.Length,
		}
	}

	response, err := c.region.GetApiV2ServersServerIDConsoleoutputWithResponse(ctx, serverID, requestParams)
	if err != nil {
		return nil, fmt.Errorf("%w: unable to get console output for instance", err)
	}

	if response.StatusCode() != http.StatusOK {
		return nil, fmt.Errorf("%w: unable to get console output for instance - incorrect status code", coreerrors.ErrAPIStatus)
	}

	return response.JSON200, nil
}

func (c *Client) ConsoleSession(ctx context.Context, instanceID computeids.InstanceID) (*regionapi.ConsoleSessionResponse, error) {
	resource, err := c.get(ctx, instanceID, authz.Read, authz.Subordinate)
	if err != nil {
		return nil, err
	}

	serverID, err := c.serverID(ctx, resource)
	if err != nil {
		return nil, err
	}

	response, err := c.region.GetApiV2ServersServerIDConsolesessionsWithResponse(ctx, serverID)
	if err != nil {
		return nil, fmt.Errorf("%w: unable to start console session for instance", err)
	}

	if response.StatusCode() != http.StatusOK {
		return nil, fmt.Errorf("%w: unable to start console session for instance - incorrect status code", coreerrors.ErrAPIStatus)
	}

	return response.JSON200, nil
}
