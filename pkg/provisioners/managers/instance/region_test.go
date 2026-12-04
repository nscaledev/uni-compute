/*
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

package instance_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	unikornv1 "github.com/unikorn-cloud/compute/pkg/apis/unikorn/v1alpha1"
	unikornv1core "github.com/unikorn-cloud/core/pkg/apis/unikorn/v1alpha1"
	coreapi "github.com/unikorn-cloud/core/pkg/openapi"
	"github.com/unikorn-cloud/core/pkg/provisioners"
	coreerrors "github.com/unikorn-cloud/core/pkg/server/errors"
	regionv1 "github.com/unikorn-cloud/region/pkg/apis/unikorn/v1alpha1"
	regionapi "github.com/unikorn-cloud/region/pkg/openapi"
)

var errTransport = errors.New("connection refused")

// regionRejecting answers every request with the given status and error body,
// or with a transport error when status is 0.
func regionRejecting(t *testing.T, status int, code coreapi.ErrorError, description string) regionapi.ClientWithResponsesInterface {
	t.Helper()

	body, err := json.Marshal(coreapi.Error{Error: code, ErrorDescription: description})
	require.NoError(t, err)

	return newRegionClient(t, func(r *http.Request) (*http.Response, error) {
		if status == 0 {
			return nil, errTransport
		}

		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(bytes.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    r,
		}, nil
	})
}

// sendServerRequest drives a create (no current server) or an update (a
// current server whose volumes differ) against the given region.
func sendServerRequest(t *testing.T, region regionapi.ClientWithResponsesInterface, update bool) error {
	t.Helper()

	provisioner := newProvisionerForTest(nil)

	var current *regionapi.ServerV2Read

	if update {
		request, err := provisioner.GenerateServerUpdateRequest()
		require.NoError(t, err)

		current = &regionapi.ServerV2Read{
			Metadata: coreapi.ProjectScopedResourceReadMetadata{Id: testServerID, Name: request.Metadata.Name},
			Spec:     request.Spec,
		}
		current.Spec.Volumes = volumeList(testVolumeID)
	}

	_, err := provisioner.CreateOrUpdateServer(t.Context(), region, current)

	return err
}

// TestServerRequestRejectionWaitsForSpecChange verifies that region's 422 on a
// server create or update waits for a spec change with region's reason on the
// condition, and keeps region's error for the log.
func TestServerRequestRejectionWaitsForSpecChange(t *testing.T) {
	t.Parallel()

	const reason = "userData must be a recognized cloud-init format"

	long := strings.Repeat("é", 2000)

	for _, test := range []struct {
		name        string
		description string
		want        string
	}{
		{name: "region's reason", description: reason, want: reason},
		{name: "no reason", description: "", want: "the region service rejected the server request"},
		{name: "long reason is capped", description: long, want: strings.Repeat("é", 1024)},
	} {
		for _, update := range []bool{false, true} {
			t.Run(test.name+map[bool]string{false: "/create", true: "/update"}[update], func(t *testing.T) {
				t.Parallel()

				err := sendServerRequest(t, regionRejecting(t, http.StatusUnprocessableEntity, coreapi.UnprocessableContent, test.description), update)

				require.ErrorIs(t, err, provisioners.ErrUserActionRequired)

				var perr *provisioners.Error

				require.ErrorAs(t, err, &perr)
				assert.Equal(t, unikornv1core.ConditionReasonErrored, perr.Reason())
				assert.Equal(t, test.want, perr.Message())
				assert.True(t, coreerrors.IsUnprocessableContent(err), "region's error must stay wrapped for the log: %v", err)
			})
		}
	}
}

// TestServerRequestFailureKeepsRetrying verifies that every failure other than
// a 422 stays untyped, so the controller retries it.  Region's 400 also covers
// platform faults that clear by themselves.
func TestServerRequestFailureKeepsRetrying(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		status int
		code   coreapi.ErrorError
	}{
		{name: "bad request", status: http.StatusBadRequest, code: coreapi.InvalidRequest},
		{name: "conflict", status: http.StatusConflict, code: coreapi.Conflict},
		{name: "server error", status: http.StatusInternalServerError, code: coreapi.ServerError},
		{name: "transport error"},
	} {
		for _, update := range []bool{false, true} {
			t.Run(test.name+map[bool]string{false: "/create", true: "/update"}[update], func(t *testing.T) {
				t.Parallel()

				err := sendServerRequest(t, regionRejecting(t, test.status, test.code, "the platform is having a moment"), update)

				require.Error(t, err)
				assert.False(t, provisioners.IsTerminal(err), "must keep retrying: %v", err)

				var perr *provisioners.Error

				assert.NotErrorAs(t, err, &perr, "must not put a reason on the condition")
			})
		}
	}
}

// TestServerRequestRejectionWithoutJSONBody verifies that a 422 whose body is
// not region's JSON error still waits for a spec change, with the fixed
// message, rather than failing the pass.
func TestServerRequestRejectionWithoutJSONBody(t *testing.T) {
	t.Parallel()

	region := newRegionClient(t, func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnprocessableEntity,
			Body:       io.NopCloser(strings.NewReader("<html>unprocessable</html>")),
			Header:     http.Header{"Content-Type": []string{"text/html"}},
			Request:    r,
		}, nil
	})

	for _, update := range []bool{false, true} {
		err := sendServerRequest(t, region, update)

		require.ErrorIs(t, err, provisioners.ErrUserActionRequired)

		var perr *provisioners.Error

		require.ErrorAs(t, err, &perr)
		assert.Equal(t, "the region service rejected the server request", perr.Message())
	}
}

// TestServerRequestWithoutResponseBodyRetries verifies that a success status
// without region's JSON body fails the pass, so the controller retries, rather
// than handing back a nil server.
func TestServerRequestWithoutResponseBodyRetries(t *testing.T) {
	t.Parallel()

	for _, update := range []bool{false, true} {
		status := map[bool]int{false: http.StatusCreated, true: http.StatusAccepted}[update]

		region := newRegionClient(t, func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: status,
				Body:       io.NopCloser(strings.NewReader("ok")),
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Request:    r,
			}, nil
		})

		err := sendServerRequest(t, region, update)

		require.Error(t, err)
		require.NotErrorIs(t, err, provisioners.ErrUserActionRequired)
		require.NotErrorIs(t, err, provisioners.ErrYield)
	}
}

// TestProvisionKeepsServerStateWhileUpdateIsRejected verifies that while region
// rejects an update, the instance still mirrors the existing server's health
// and power state.
func TestProvisionKeepsServerStateWhileUpdateIsRejected(t *testing.T) {
	t.Parallel()

	provisioner := newProvisionerForTest(nil)
	instanceObject, ok := provisioner.Object().(*unikornv1.ComputeInstance)
	require.True(t, ok)

	request, err := provisioner.GenerateServerUpdateRequest()
	require.NoError(t, err)

	stopped := regionapi.InstanceLifecyclePhaseStopped
	current := regionapi.ServerV2Read{
		Metadata: coreapi.ProjectScopedResourceReadMetadata{
			Id:           testServerID,
			Name:         request.Metadata.Name,
			HealthStatus: coreapi.ResourceHealthStatusDegraded,
		},
		Spec:   request.Spec,
		Status: regionapi.ServerV2Status{PowerState: &stopped},
	}
	current.Spec.Volumes = volumeList(testVolumeID)

	list, err := json.Marshal(regionapi.ServersV2Read{current})
	require.NoError(t, err)

	rejection, err := json.Marshal(coreapi.Error{Error: coreapi.UnprocessableContent, ErrorDescription: "volume is not usable"})
	require.NoError(t, err)

	region := newRegionClient(t, func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, list
		if r.Method == http.MethodPut {
			status, body = http.StatusUnprocessableEntity, rejection
		}

		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(bytes.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    r,
		}, nil
	})

	err = provisioner.ProvisionServer(t.Context(), region)
	require.ErrorIs(t, err, provisioners.ErrUserActionRequired)

	active, err := unikornv1.GetActiveCondition(instanceObject)
	require.NoError(t, err)
	assert.Equal(t, regionv1.ActiveConditionReasonStopped, active.Reason)

	healthy, err := unikornv1core.GetHealthyCondition(instanceObject)
	require.NoError(t, err)
	assert.Equal(t, unikornv1core.ConditionReasonDegraded, healthy.Reason)
}
