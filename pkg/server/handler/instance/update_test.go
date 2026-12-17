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
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	computev1 "github.com/unikorn-cloud/compute/pkg/apis/unikorn/v1alpha1"
	computeids "github.com/unikorn-cloud/compute/pkg/ids"
	computeapi "github.com/unikorn-cloud/compute/pkg/openapi"
	"github.com/unikorn-cloud/compute/pkg/server/handler/instance"
	coreconstants "github.com/unikorn-cloud/core/pkg/constants"
	coreapi "github.com/unikorn-cloud/core/pkg/openapi"
	coreerrors "github.com/unikorn-cloud/core/pkg/server/errors"
	"github.com/unikorn-cloud/core/pkg/server/reservedtags"
	identityids "github.com/unikorn-cloud/identity/pkg/ids"
	"github.com/unikorn-cloud/identity/pkg/middleware/authorization"
	identityapi "github.com/unikorn-cloud/identity/pkg/openapi"
	identitymock "github.com/unikorn-cloud/identity/pkg/openapi/mock"
	"github.com/unikorn-cloud/identity/pkg/principal"
	"github.com/unikorn-cloud/identity/pkg/rbac"
	regionconstants "github.com/unikorn-cloud/region/pkg/constants"
	regionapi "github.com/unikorn-cloud/region/pkg/openapi"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestUpdateUserData drives an instance PUT through Update and checks the
// stored ComputeInstance. The stored payload is one the current rules reject,
// so keeping it shows it was not re-validated, and rejecting it on a flavor
// change shows omitted user data is filled in before validation.
func TestUpdateUserData(t *testing.T) {
	t.Parallel()

	const (
		instanceID   = "0f0c7d3e-5d3c-4b8e-9a4e-6b1f2c3d4e5f"
		regionID     = "a73e9c26-af56-4562-8352-9512e0586f3b"
		networkID    = "5b2c9a8e-7f1d-4e3a-9c6b-2d4e8f1a3b5c"
		allocationID = "8e7d6c5b-4a39-4281-9f0e-1d2c3b4a5968"
	)

	stored := []byte("plain text")
	replacement := []byte("#cloud-config\nusers: []\n")

	tests := []struct {
		name      string
		flavorID  string
		userData  string
		wantError bool
		expected  []byte
	}{
		{name: "omitted keeps", expected: stored},
		{name: "empty clears", userData: `,"userData":""`, expected: nil},
		{name: "value replaces", userData: `,"userData":"` + string(mustJSONBytes(t, replacement)) + `"`, expected: replacement},
		// A flavor change recreates the server, so the kept user data must
		// pass region's create rules.
		{name: "omitted with flavor change is validated", flavorID: otherInstanceFlavorID, wantError: true, expected: stored},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			scheme := runtime.NewScheme()
			require.NoError(t, computev1.AddToScheme(scheme))

			current := &computev1.ComputeInstance{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "test",
					Name:      instanceID,
					Labels: map[string]string{
						coreconstants.NameLabel:         "test-instance",
						coreconstants.OrganizationLabel: organizationID,
						coreconstants.ProjectLabel:      projectID,
						regionconstants.RegionLabel:     regionID,
						regionconstants.NetworkLabel:    networkID,
					},
					Annotations: map[string]string{
						coreconstants.AllocationAnnotation: allocationID,
						coreconstants.CreatorAnnotation:    "user",
					},
				},
				Spec: computev1.ComputeInstanceSpec{
					UserData: stored,
				},
			}
			current.Spec.FlavorID = instanceFlavorID
			current.Spec.ImageID = instanceImageID

			mapper := meta.NewDefaultRESTMapper(nil)
			mapper.Add(computev1.SchemeGroupVersion.WithKind("ComputeInstance"), meta.RESTScopeNamespace)

			kube := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).WithObjects(current).Build()

			ctrl := gomock.NewController(t)
			identity := identitymock.NewMockClientWithResponsesInterface(ctrl)

			// A rejected update must not touch the allocation.
			if !tc.wantError {
				identity.EXPECT().
					PutApiV1OrganizationsOrganizationIDProjectsProjectIDAllocationsAllocationIDWithResponse(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(&identityapi.PutApiV1OrganizationsOrganizationIDProjectsProjectIDAllocationsAllocationIDResponse{
						HTTPResponse: &http.Response{StatusCode: http.StatusOK},
					}, nil)
			}

			c := instance.NewClient(kube, "test", identity, newFlavorAndImageRegionClient(t), reservedtags.Options{})

			flavorID := tc.flavorID
			if flavorID == "" {
				flavorID = instanceFlavorID
			}

			body := `{"metadata":{"name":"test-instance"},"spec":{"flavorId":"` + flavorID + `","imageId":"` + instanceImageID + `"` + tc.userData + `}}`

			request := &computeapi.InstanceUpdate{}
			require.NoError(t, json.Unmarshal([]byte(body), request))

			_, err := c.Update(updateContext(t), computeids.MustParseInstanceID(instanceID), request)
			if tc.wantError {
				require.True(t, coreerrors.IsUnprocessableContent(err), "expected 422, got: %v", err)
			} else {
				require.NoError(t, err)
			}

			result := &computev1.ComputeInstance{}
			require.NoError(t, kube.Get(t.Context(), client.ObjectKeyFromObject(current), result))
			require.Equal(t, tc.expected, result.Spec.UserData)
		})
	}
}

func updateContext(t *testing.T) context.Context {
	t.Helper()

	acl := &identityapi.Acl{
		Organizations: &identityapi.AclOrganizationList{
			{
				Id: organizationID,
				Endpoints: &identityapi.AclEndpoints{
					{
						Name:       "compute:instances",
						Operations: identityapi.AclOperations{identityapi.Read, identityapi.Update},
					},
				},
			},
		},
	}

	ctx := rbac.NewContext(t.Context(), acl)
	ctx = authorization.NewContext(ctx, &authorization.Info{Userinfo: &identityapi.Userinfo{Sub: "user"}})

	return principal.NewContext(ctx, &principal.Principal{Actor: "user"})
}

// otherInstanceFlavorID is a second flavor compatible with the image.
const otherInstanceFlavorID = "d1e2f3a4-b5c6-4d7e-8f90-1a2b3c4d5e6f"

// newFlavorAndImageRegionClient serves the flavor and image lists the update
// path reads, with two compatible flavors and one image.
func newFlavorAndImageRegionClient(t *testing.T) regionapi.ClientWithResponsesInterface {
	t.Helper()

	flavors := []regionapi.Flavor{{
		Metadata: coreapi.StaticResourceMetadata{Id: instanceFlavorID},
		Spec:     regionapi.FlavorSpec{Architecture: regionapi.ArchitectureX8664, Disk: 20},
	}, {
		Metadata: coreapi.StaticResourceMetadata{Id: otherInstanceFlavorID},
		Spec:     regionapi.FlavorSpec{Architecture: regionapi.ArchitectureX8664, Disk: 20},
	}}
	images := []regionapi.Image{{
		Metadata: coreapi.StaticResourceMetadata{Id: instanceImageID},
		Spec: regionapi.ImageSpec{
			Architecture:   regionapi.ArchitectureX8664,
			SizeGiB:        10,
			Virtualization: regionapi.ImageVirtualizationVirtualized,
		},
		Status: regionapi.ImageStatus{State: regionapi.ImageStateReady},
	}}

	regionClient, err := regionapi.NewClientWithResponses("http://region.example", regionapi.WithHTTPClient(regionRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body []byte

		switch {
		case strings.HasSuffix(r.URL.Path, "/flavors"):
			body = mustJSON(t, flavors)
		case strings.HasSuffix(r.URL.Path, "/images"):
			body = mustJSON(t, images)
		default:
			t.Errorf("unexpected region request %s %s", r.Method, r.URL.Path)
		}

		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    r,
		}, nil
	})))
	require.NoError(t, err)

	return regionClient
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()

	out, err := json.Marshal(v)
	require.NoError(t, err)

	return out
}

// mustJSONBytes returns the base64 form JSON uses for a byte slice, unquoted.
func mustJSONBytes(t *testing.T, v []byte) []byte {
	t.Helper()

	out := mustJSON(t, v)

	return out[1 : len(out)-1]
}

const lockedInstanceID = "0f0c7d3e-5d3c-4b8e-9a4e-6b1f2c3d4e5f"

// newLockFixture stores an instance with no public IP and the given extra
// annotations.
func newLockFixture(t *testing.T, annotations map[string]string) (client.Client, *computev1.ComputeInstance) {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, computev1.AddToScheme(scheme))

	current := &computev1.ComputeInstance{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test",
			Name:      lockedInstanceID,
			Labels: map[string]string{
				coreconstants.NameLabel:         "test-instance",
				coreconstants.OrganizationLabel: organizationID,
				coreconstants.ProjectLabel:      projectID,
				regionconstants.RegionLabel:     "a73e9c26-af56-4562-8352-9512e0586f3b",
				regionconstants.NetworkLabel:    "5b2c9a8e-7f1d-4e3a-9c6b-2d4e8f1a3b5c",
			},
			Annotations: map[string]string{
				coreconstants.AllocationAnnotation: "8e7d6c5b-4a39-4281-9f0e-1d2c3b4a5968",
				coreconstants.CreatorAnnotation:    "user",
			},
		},
	}
	current.Spec.FlavorID = instanceFlavorID
	current.Spec.ImageID = instanceImageID

	maps.Copy(current.Annotations, annotations)

	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(computev1.SchemeGroupVersion.WithKind("ComputeInstance"), meta.RESTScopeNamespace)

	// Like the real client, a patch fails once its context has ended.
	patch := func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
		if err := ctx.Err(); err != nil {
			return err
		}

		return c.Patch(ctx, obj, p, opts...)
	}

	return fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).WithObjects(current).WithInterceptorFuncs(interceptor.Funcs{Patch: patch}).Build(), current
}

// updatePublicIP enables the instance's public IP.
func updatePublicIP(ctx context.Context, c *instance.Client) error {
	body := `{"metadata":{"name":"test-instance"},"spec":{"flavorId":"` + instanceFlavorID + `","imageId":"` + instanceImageID + `","networking":{"publicIP":true}}}`

	request := &computeapi.InstanceUpdate{}
	if err := json.Unmarshal([]byte(body), request); err != nil {
		return err
	}

	_, err := c.Update(ctx, computeids.MustParseInstanceID(lockedInstanceID), request)

	return err
}

type allocationPut = func(context.Context, identityids.OrganizationID, identityids.ProjectID, identityids.AllocationID, identityapi.AllocationWrite, ...identityapi.RequestEditorFn) (*identityapi.PutApiV1OrganizationsOrganizationIDProjectsProjectIDAllocationsAllocationIDResponse, error)

func allocationResponse(status int) *identityapi.PutApiV1OrganizationsOrganizationIDProjectsProjectIDAllocationsAllocationIDResponse {
	return &identityapi.PutApiV1OrganizationsOrganizationIDProjectsProjectIDAllocationsAllocationIDResponse{
		HTTPResponse: &http.Response{StatusCode: status},
	}
}

func lockClient(t *testing.T, kube client.Client, put allocationPut) *instance.Client {
	t.Helper()

	identity := identitymock.NewMockClientWithResponsesInterface(gomock.NewController(t))
	identity.EXPECT().
		PutApiV1OrganizationsOrganizationIDProjectsProjectIDAllocationsAllocationIDWithResponse(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(put).
		AnyTimes()

	return instance.NewClient(kube, "test", identity, newFlavorAndImageRegionClient(t), reservedtags.Options{})
}

// TestConcurrentUpdatesKeepAllocation interleaves two updates that both
// enable a public IP: B reads the instance and blocks in its allocation write
// while A runs to completion, then B finishes. The stored allocation must
// match the stored instance.
func TestConcurrentUpdatesKeepAllocation(t *testing.T) {
	t.Parallel()

	kube, current := newLockFixture(t, nil)

	var (
		lock        sync.Mutex
		calls       int
		floatingIPs = -1
	)

	// The first allocation write (B's) blocks until A has finished.
	entered := make(chan struct{})
	release := make(chan struct{})

	c := lockClient(t, kube, func(_ context.Context, _ identityids.OrganizationID, _ identityids.ProjectID, _ identityids.AllocationID, body identityapi.AllocationWrite, _ ...identityapi.RequestEditorFn) (*identityapi.PutApiV1OrganizationsOrganizationIDProjectsProjectIDAllocationsAllocationIDResponse, error) {
		lock.Lock()
		calls++
		first := calls == 1
		lock.Unlock()

		if first {
			close(entered)
			<-release
		}

		count, ok := allocationKind(body.Spec.Allocations, "floatingips")
		assert.True(t, ok)

		lock.Lock()
		floatingIPs = count
		lock.Unlock()

		return allocationResponse(http.StatusOK), nil
	})

	errB := make(chan error, 1)

	go func() {
		errB <- updatePublicIP(updateContext(t), c)
	}()

	<-entered

	// The stored lock is what other replicas, and other server versions, read.
	held := &computev1.ComputeInstance{}
	require.NoError(t, kube.Get(t.Context(), client.ObjectKeyFromObject(current), held))
	expiry, err := time.Parse(time.RFC3339Nano, held.Annotations["compute.unikorn-cloud.org/update-lock"])
	require.NoError(t, err)
	require.WithinDuration(t, time.Now().Add(30*time.Second), expiry, 5*time.Second)

	errA := updatePublicIP(updateContext(t), c)

	close(release)

	require.NoError(t, <-errB)
	require.True(t, coreerrors.IsConflict(errA), "expected 409, got: %v", errA)

	result := &computev1.ComputeInstance{}
	require.NoError(t, kube.Get(t.Context(), client.ObjectKeyFromObject(current), result))
	require.True(t, result.PublicIPEnabled())
	require.Equal(t, 1, floatingIPs)
	require.NotContains(t, result.Annotations, "compute.unikorn-cloud.org/update-lock")
}

// TestUpdateLockIsReleased checks that neither a failed update nor a crashed
// holder leaves the instance locked for good.
func TestUpdateLockIsReleased(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		annotations map[string]string
		status      int
		wantError   bool
	}{
		{name: "after a rejected allocation", status: http.StatusForbidden, wantError: true},
		{
			name:        "once expired",
			annotations: map[string]string{"compute.unikorn-cloud.org/update-lock": time.Now().Add(-time.Second).Format(time.RFC3339Nano)},
			status:      http.StatusOK,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			kube, current := newLockFixture(t, tc.annotations)

			c := lockClient(t, kube, func(context.Context, identityids.OrganizationID, identityids.ProjectID, identityids.AllocationID, identityapi.AllocationWrite, ...identityapi.RequestEditorFn) (*identityapi.PutApiV1OrganizationsOrganizationIDProjectsProjectIDAllocationsAllocationIDResponse, error) {
				return allocationResponse(tc.status), nil
			})

			err := updatePublicIP(updateContext(t), c)
			require.Equal(t, tc.wantError, err != nil, "error: %v", err)

			result := &computev1.ComputeInstance{}
			require.NoError(t, kube.Get(t.Context(), client.ObjectKeyFromObject(current), result))
			require.NotContains(t, result.Annotations, "compute.unikorn-cloud.org/update-lock")
		})
	}
}

// TestUnlockLeavesTakenOverLock checks that a failed update does not remove a
// lock another update has since taken.
func TestUnlockLeavesTakenOverLock(t *testing.T) {
	t.Parallel()

	kube, current := newLockFixture(t, nil)

	other := time.Now().Add(time.Minute).Format(time.RFC3339Nano)

	c := lockClient(t, kube, func(ctx context.Context, _ identityids.OrganizationID, _ identityids.ProjectID, _ identityids.AllocationID, _ identityapi.AllocationWrite, _ ...identityapi.RequestEditorFn) (*identityapi.PutApiV1OrganizationsOrganizationIDProjectsProjectIDAllocationsAllocationIDResponse, error) {
		taken := &computev1.ComputeInstance{}
		require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(current), taken))
		taken.Annotations["compute.unikorn-cloud.org/update-lock"] = other
		require.NoError(t, kube.Update(ctx, taken))

		return allocationResponse(http.StatusForbidden), nil
	})

	require.Error(t, updatePublicIP(updateContext(t), c))

	result := &computev1.ComputeInstance{}
	require.NoError(t, kube.Get(t.Context(), client.ObjectKeyFromObject(current), result))
	require.Equal(t, other, result.Annotations["compute.unikorn-cloud.org/update-lock"])
}

// TestCancelledUpdateRevertsAllocation ends the request after the allocation
// is written, so the instance patch fails. The allocation must still be put
// back, and the lock left to expire, as the cut-off call may yet land.
func TestCancelledUpdateRevertsAllocation(t *testing.T) {
	t.Parallel()

	kube, current := newLockFixture(t, nil)

	ctx, cancel := context.WithCancel(updateContext(t))
	defer cancel()

	var floatingIPs []int

	c := lockClient(t, kube, func(ctx context.Context, _ identityids.OrganizationID, _ identityids.ProjectID, _ identityids.AllocationID, body identityapi.AllocationWrite, _ ...identityapi.RequestEditorFn) (*identityapi.PutApiV1OrganizationsOrganizationIDProjectsProjectIDAllocationsAllocationIDResponse, error) {
		// The revert is the second write; it must have a live context.
		if len(floatingIPs) == 1 {
			require.NoError(t, ctx.Err())
		}

		count, ok := allocationKind(body.Spec.Allocations, "floatingips")
		assert.True(t, ok)

		floatingIPs = append(floatingIPs, count)

		cancel()

		return allocationResponse(http.StatusOK), nil
	})

	require.ErrorIs(t, updatePublicIP(ctx, c), context.Canceled)
	require.Equal(t, []int{1, 0}, floatingIPs)

	result := &computev1.ComputeInstance{}
	require.NoError(t, kube.Get(t.Context(), client.ObjectKeyFromObject(current), result))
	require.False(t, result.PublicIPEnabled())
	require.Contains(t, result.Annotations, "compute.unikorn-cloud.org/update-lock")
}

// TestHeldLockIsDeclaredConflict checks that the response to an update of a
// locked instance is the 409 the API declares for it.
func TestHeldLockIsDeclaredConflict(t *testing.T) {
	t.Parallel()

	kube, _ := newLockFixture(t, map[string]string{
		"compute.unikorn-cloud.org/update-lock": time.Now().Add(time.Minute).Format(time.RFC3339Nano),
	})

	c := lockClient(t, kube, func(context.Context, identityids.OrganizationID, identityids.ProjectID, identityids.AllocationID, identityapi.AllocationWrite, ...identityapi.RequestEditorFn) (*identityapi.PutApiV1OrganizationsOrganizationIDProjectsProjectIDAllocationsAllocationIDResponse, error) {
		t.Error("a locked instance's allocation was written")

		return allocationResponse(http.StatusOK), nil
	})

	err := updatePublicIP(updateContext(t), c)

	recorder := httptest.NewRecorder()
	coreerrors.HandleError(recorder, httptest.NewRequest(http.MethodPut, "/", nil), err)

	response, err := computeapi.ParsePutApiV2InstancesInstanceIDResponse(recorder.Result())
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, response.StatusCode())
	require.NotNil(t, response.JSON409)
	require.Equal(t, coreapi.Conflict, response.JSON409.Error)
}
