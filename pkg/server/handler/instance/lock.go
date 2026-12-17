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

package instance

import (
	"context"
	goerrors "errors"
	"fmt"
	"maps"
	"time"

	computev1 "github.com/unikorn-cloud/compute/pkg/apis/unikorn/v1alpha1"
	"github.com/unikorn-cloud/core/pkg/server/errors"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// updateLockAnnotation holds an instance for one update until the time it
// records. Identity sets an allocation to whatever it is sent, so an update's
// allocation write, instance patch and compensation must not interleave with
// another update's, in this replica or any other.
const updateLockAnnotation = "compute.unikorn-cloud.org/update-lock"

var errUpdateLocked = goerrors.New("instance is being updated")

const (
	updateLockDuration = 30 * time.Second
	// updateLockMargin ends the holder's calls before the lock expires, so a
	// call cut off by the deadline is not still in flight when another update
	// takes over.
	updateLockMargin = 5 * time.Second
	// updateRevertTime is kept back from the update's own calls for reverting
	// the allocation, which runs even if the request has ended.
	updateRevertTime = 5 * time.Second
	// updateUnlockTimeout bounds the release, which runs after the request may
	// have ended.
	updateUnlockTimeout = 5 * time.Second
)

// lockForUpdate holds the instance for an update. The lock is taken by an
// optimistic patch of the version read, so the returned copy is the latest
// version and its spec is the one the caller validated. It returns the time
// by which the holder's calls must end.
func (c *Client) lockForUpdate(ctx context.Context, current *computev1.ComputeInstance) (*computev1.ComputeInstance, time.Time, error) {
	now := time.Now()

	if held, err := time.Parse(time.RFC3339Nano, current.Annotations[updateLockAnnotation]); err == nil && now.Before(held) {
		return nil, time.Time{}, errors.HTTPConflict().WithError(errUpdateLocked)
	}

	expiry := now.Add(updateLockDuration)

	locked := current.DeepCopy()
	locked.Annotations = maps.Clone(current.Annotations)

	if locked.Annotations == nil {
		locked.Annotations = map[string]string{}
	}

	locked.Annotations[updateLockAnnotation] = expiry.Format(time.RFC3339Nano)

	if err := c.client.Patch(ctx, locked, client.MergeFromWithOptions(current, &client.MergeFromWithOptimisticLock{})); err != nil {
		if kerrors.IsConflict(err) {
			return nil, time.Time{}, errors.HTTPConflict().WithError(err)
		}

		return nil, time.Time{}, fmt.Errorf("%w: unable to lock instance", err)
	}

	return locked, expiry.Add(-updateLockMargin), nil
}

// unlock releases a lock that a failed update still holds. The locked copy
// is tried first, as the cache may not have seen the lock yet; a lock that has
// since been taken over, or is gone, is left alone.
func (c *Client) unlock(ctx context.Context, locked *computev1.ComputeInstance) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), updateUnlockTimeout)
	defer cancel()

	value := locked.Annotations[updateLockAnnotation]
	current := locked

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if current == nil {
			current = &computev1.ComputeInstance{}

			if err := c.client.Get(ctx, client.ObjectKeyFromObject(locked), current); err != nil {
				return client.IgnoreNotFound(err)
			}

			if current.Annotations[updateLockAnnotation] != value {
				return nil
			}
		}

		unlocked := current.DeepCopy()
		delete(unlocked.Annotations, updateLockAnnotation)

		err := c.client.Patch(ctx, unlocked, client.MergeFromWithOptions(current, &client.MergeFromWithOptimisticLock{}))
		current = nil

		return client.IgnoreNotFound(err)
	})
	if err != nil {
		log.FromContext(ctx).Error(err, "unable to unlock instance, leaving the lock to expire", "instance", locked.Name)
	}
}
