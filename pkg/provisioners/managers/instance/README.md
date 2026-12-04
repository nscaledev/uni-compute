# `pkg/provisioners/managers/instance`

## Purpose

This package is the controller-side realization of the compute instance
abstraction.

It reads stored `ComputeInstance` desired state and makes sure there is a
matching backing `region.Server` with the expected shape. It also mirrors
provider-facing status back from the server onto the instance and tears down the
associated quota allocation after the backing server is gone.

If `pkg/server/handler/instance` defines the public contract, this package is
where that contract is translated into the hidden execution primitive.

## Invariants And Guard Rails

- A backing server is located by scoped `region` query plus the reserved
  instance tag, not by an explicit foreign key stored on the instance.
- Create and update requests sent to region always carry the reserved instance
  tag so later lookup and reverse mapping can find the server again.
- Create and update requests carry the instance's complete desired Volume set.
  An empty set is sent explicitly when the current Region Server spec still
  desires Volumes, so removing every Volume is not mistaken for an omitted update.
- Volume claims and provider attach/detach operations remain Region-owned.
  Replacements and retries resend only the complete desired set, and instance
  deletion deletes the backing Server without separate Volume cleanup.
- Instance status is projection-only here: IP addresses, MAC address, Volume
  attachment rows, lifecycle, and health are mirrored from the backing server.
  Desired Volumes without an observed row are synthesized as `pending`; Region
  rows for removed Volumes are retained through deprovisioning. Lifecycle is the
  generic `Active` condition (reusing region's `ActiveConditionReason` vocabulary —
  `Queued`/`Building` for baremetal, plus the `Rebuilding` reimage and
  `Rebooting` in-progress-reboot states),
  replacing region's retired `Status.Phase`. The backing server's error and wait
  detail (for example an image still uploading, or a Volume held by another
  server) is reconstructed onto the instance's `provisioningStatusDetail`
  unchanged, and lifecycle
  transitions are logged to the structured stream at parity with provisioning.
- Deprovision is two-stage:
  delete the backing server first, then release the identity allocation record
  only after the server is gone.
- The controller yields while region still reports provisioning or while delete
  is still in flight. Final instance completion is intentionally downstream of
  region's lifecycle.
- The region/network/flavor/image/server IDs needed to talk to region are read
  back from the instance's labels and spec as strings and parsed to typed IDs
  (see [`../../../ids`](../../../ids/README.md)) at the region-client call. This
  is fail-closed: a missing or malformed stored ID surfaces as a reconcile error
  rather than a request built from an unchecked string. The backing server ID is
  likewise parsed from the region read model only on the paths that actually call
  region (rebuild/update), not on the no-op path where desired and current specs
  already match.

## Region Rejections

When region refuses a server create or update, what happens depends on the
status:

- **422:** the request must change. Region waits on anything that clears by
  itself, such as an image still uploading or a Volume held by another server.
  The instance's condition shows region's reason (`Errored`, capped at 1024
  characters; a fixed message if region gave none), and the controller stops
  polling. It wakes on a spec change, or on any change to the region Server it
  watches, region's own status writes (health, power state) included; each
  wake sends the rejected update again. While an update is rejected, the
  instance still mirrors the existing server's health and power state. Region's
  full error stays wrapped for the log.
- **Everything else** (400, 401, 403, 404, 409, 5xx, a transport error): the
  condition keeps the generic message and the controller retries every 10s.
  Region's 400 also covers platform faults the user can't fix, such as
  identity middleware propagation failures or an HTML 400 from the ingress, so
  stopping on it would strand instances after the fault clears.

Consequences:

- A compute restart replays each stopped instance once (one read and one
  write), then it stops again.
- A region deploy that wrongly returns 422 stops the instances it touches.
  Rolling region back does not wake them; restarting compute does.
- Against a region that still answers 422 for something that clears by itself
  (an image still uploading, a Volume held by another server), the instance
  stops and stays stopped after it clears. Region `v1.31.0-rc1` and later
  wait instead; deploy that region before this controller.
- Region's reason is written for region's own API, so it can name region
  fields and IDs the user never sent to compute. It is shown as region gives
  it.
- A 422 whose Content-Type is not JSON (from something in front of region)
  also stops the instance, with the fixed message. A 422 that claims JSON but
  does not parse fails the pass instead, and the controller retries it every
  10s.
- A 201 or 202 without region's JSON body fails the pass, and the controller
  retries it every 10s.

## Destructive Update Semantics

This package hides a major nuance the higher-level architecture needs to state
clearly: some instance updates destroy server state. "Replace" means delete
and create; Region owns the lifecycle decision for server updates.

A flavor change replaces the backing server: the controller deletes it and
creates a new one, because region refuses a flavor change on update. That is not
a cosmetic implementation detail. It means an apparently simple instance update
can imply loss of server-local state and changes to IP/disk continuity.

An image or user-data change remains a Region update. Compute forwards the
complete desired image and opaque user-data pair but does not delete the
backing Server. Region's Server controller has the placement and lifecycle
context needed to choose between a rebuild and replacement. Region keeps the
stored user-data when the field is omitted or null, so when the instance has
none and the Server has some, the update sends `""` to clear it.

Instance names are immutable end-to-end: the API handler rejects renames with
HTTP 422 and region enforces the same at its layer. The controller therefore
never encounters a name change at reconcile time; name-change detection has been
removed from the replacement check.

## Caveats

- The lookup contract is weaker than the handler-side one. `getServer()` returns
  the first match and does not enforce uniqueness, so multiple matching servers
  would create ambiguous controller behaviour.
- The replacement check is intentionally simple: any flavor change replaces the
  server. Resize or live migration, which could keep IPs and disks, is not
  modelled.
- The region client is not cached and the code already notes token/cache churn
  risk during busy periods.
- This package depends on region to be the truth source for provisioning
  progress and health. Compute does not independently observe provider state;
  when region distinguishes queued baremetal servers from active provisioning,
  this package only persists and re-exposes that region-derived metadata.

## TODO

- Enforce uniqueness when resolving the backing server, not just existence.
- Make rebuild semantics explicit in status or events so users are not left
  inferring destructive replacement from delayed side effects.
- Cache or otherwise amortize controller-side region client construction if
  identity token churn becomes operationally significant.
- Revisit whether backing-server identity should stay tag-based or become a more
  explicit coordination contract.

## Cross-Package Context

- [../../../server/handler/instance](../../../server/handler/instance/README.md)
  documents the API-side invariants this package realizes asynchronously
- [../../../managers/instance](../../../managers/instance/README.md) documents
  the controller wiring and reverse watch path from `region.Server` back to
  `ComputeInstance`
