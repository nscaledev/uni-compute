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
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/unikorn-cloud/compute/pkg/constants"
	unikornv1core "github.com/unikorn-cloud/core/pkg/apis/unikorn/v1alpha1"
	coreclient "github.com/unikorn-cloud/core/pkg/client"
	coreconstants "github.com/unikorn-cloud/core/pkg/constants"
	coreapi "github.com/unikorn-cloud/core/pkg/openapi"
	"github.com/unikorn-cloud/core/pkg/provisioners"
	servererrors "github.com/unikorn-cloud/core/pkg/server/errors"
	regionclient "github.com/unikorn-cloud/region/pkg/client"
	regionconstants "github.com/unikorn-cloud/region/pkg/constants"
	regionids "github.com/unikorn-cloud/region/pkg/ids"
	regionapi "github.com/unikorn-cloud/region/pkg/openapi"
)

// getRegionClient returns an authenticated client.
// TODO: the client should be cached for an appropriate period to avoid polluting the
// caches in identity with new tokens during busy periods.
func (p *Provisioner) getRegionClient(ctx context.Context) (regionapi.ClientWithResponsesInterface, error) {
	cli, err := coreclient.FromContext(ctx)
	if err != nil {
		return nil, err
	}

	client, err := regionclient.New(cli, p.options.regionOptions, &p.options.clientOptions).ControllerClient(ctx, &p.instance)
	if err != nil {
		return nil, err
	}

	return client, nil
}

// getServer lists the server that belongs to this instance.
func (p *Provisioner) getServer(ctx context.Context, client regionapi.ClientWithResponsesInterface) (*regionapi.ServerV2Response, error) {
	params := &regionapi.GetApiV2ServersParams{
		OrganizationID: &regionapi.OrganizationIDQueryParameter{
			p.instance.Labels[coreconstants.OrganizationLabel],
		},
		ProjectID: &regionapi.ProjectIDQueryParameter{
			p.instance.Labels[coreconstants.ProjectLabel],
		},
		RegionID: &regionapi.RegionIDQueryParameter{
			p.instance.Labels[regionconstants.RegionLabel],
		},
		NetworkID: &regionapi.NetworkIDQueryParameter{
			p.instance.Labels[regionconstants.NetworkLabel],
		},
		Tag: &coreapi.TagSelectorParameter{
			constants.InstanceLabel + "=" + p.instance.Name,
		},
	}

	response, err := client.GetApiV2ServersWithResponse(ctx, params)
	if err != nil {
		return nil, err
	}

	if response.StatusCode() != http.StatusOK {
		return nil, servererrors.PropagateError(response.HTTPResponse, response)
	}

	result := *response.JSON200

	if len(result) == 0 {
		//nolint:nilnil
		return nil, nil
	}

	return &result[0], nil
}

// createServer creates a new server.
func (p *Provisioner) createServer(ctx context.Context, client regionapi.ClientWithResponsesInterface, request *regionapi.ServerV2Create) (*regionapi.ServerV2Response, error) {
	resp, err := client.PostApiV2ServersWithResponse(ctx, *request)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode() != http.StatusCreated {
		return nil, serverRequestError(resp.HTTPResponse, resp, resp.JSON422)
	}

	if resp.JSON201 == nil {
		return nil, fmt.Errorf("%w: server create response has no JSON body", errRegionResponse)
	}

	return resp.JSON201, nil
}

// updateServer updates a server.
func (p *Provisioner) updateServer(ctx context.Context, client regionapi.ClientWithResponsesInterface, serverID regionids.ServerID, request *regionapi.ServerV2Update) (*regionapi.ServerV2Response, error) {
	resp, err := client.PutApiV2ServersServerIDWithResponse(ctx, serverID, *request)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode() != http.StatusAccepted {
		return nil, serverRequestError(resp.HTTPResponse, resp, resp.JSON422)
	}

	if resp.JSON202 == nil {
		return nil, fmt.Errorf("%w: server update response has no JSON body", errRegionResponse)
	}

	return resp.JSON202, nil
}

// deleteServer deletes a server.
func (p *Provisioner) deleteServer(ctx context.Context, client regionapi.ClientWithResponsesInterface, id regionids.ServerID) error {
	resp, err := client.DeleteApiV2ServersServerIDWithResponse(ctx, id)
	if err != nil {
		return err
	}

	// Gone already, ignore me!
	if resp.StatusCode() == http.StatusNotFound {
		return nil
	}

	if resp.StatusCode() != http.StatusAccepted {
		return servererrors.PropagateError(resp.HTTPResponse, resp)
	}

	// TODO: add to the status in a deprovisioning state.
	return nil
}

// errRegionResponse is a region answer compute cannot read.
var errRegionResponse = errors.New("unreadable region response")

// maxRejectionMessage caps region's reason on the user-visible condition.
const maxRejectionMessage = 1024

// serverRequestError is the outcome of region refusing a server create or
// update.  A 422 means the request must change (region waits on anything that
// clears by itself), so it waits for a spec change with region's reason on the
// condition.  Every other status keeps the 10s retry: region's 400 also covers
// platform faults.  See the README's "Region rejections" section.
func serverRequestError(httpResponse *http.Response, response any, unprocessable *coreapi.UnprocessableContentResponse) error {
	err := servererrors.PropagateError(httpResponse, response)

	if httpResponse.StatusCode != http.StatusUnprocessableEntity {
		return err
	}

	message := "the region service rejected the server request"

	if unprocessable != nil && unprocessable.ErrorDescription != "" {
		message = unprocessable.ErrorDescription

		if runes := []rune(message); len(runes) > maxRejectionMessage {
			message = string(runes[:maxRejectionMessage])
		}
	}

	return fmt.Errorf("%w: %w", provisioners.UserActionRequired(unikornv1core.ConditionReasonErrored, message), err)
}
