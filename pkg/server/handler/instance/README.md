# `pkg/server/handler/instance`

## Purpose

This package is the real API behaviour behind compute instances.

It turns the public `Instance` API into:

- scoped Kubernetes `ComputeInstance` objects
- quota/allocation updates in identity
- validation against region-owned networks, flavors, images, security groups,
  SSH certificate authorities, and Volumes
- operational pass-through to the hidden backing `region.Server`

The most important architectural fact here is that compute does not expose
`region.Server` directly. It exposes `Instance`, then recovers the backing
server later when operational verbs such as power control, console access, SSH
key retrieval, or snapshotting are requested.

## Invariants And Guard Rails

- `Instance` create is a saga-backed multi-object workflow:
  quota allocation is charged first, then the `ComputeInstance` CRD is created.
- `Instance` update sets the allocation, then patches the `ComputeInstance`,
  reverting the allocation if the patch fails. Identity stores whatever
  allocation it is sent, so each update first takes a lock on the instance (the
  `compute.unikorn-cloud.org/update-lock` annotation, holding an expiry time)
  by an optimistic patch. A second update while the lock is held gets a 409.
  The successful patch drops the lock, and a lock left by a crashed server
  expires after 30 seconds. The update's calls end 10 seconds before expiry,
  and reverting the allocation has until 5 seconds before. A failed update
  removes its lock, unless its request ended or its calls were cut off: such a
  call may still land, so the lock is left to expire. This holds across server
  replicas, as the lock lives on the instance. It is timing-based: Identity
  cannot reject a cut-off allocation write that lands after the lock expires.
- The selected network is the main scoping root for creation. Compute injects
  org/project into the principal and reads the network from region under
  impersonated access. Region authorizes that read against the caller's whole
  ACL, so it proves only that the caller can see the network. Compute then
  checks that the network belongs to the instance's organization and project,
  as described below.
- Flavor and image must both be visible in the chosen region and must be
  mutually compatible for architecture, disk size, and virtualization mode.
  Image validation uses Region's organization-scoped `available` image view in
  any state, so `imageId` may reference an image omitted from Compute's curated
  image catalog (including an image carrying software-version metadata). The
  Compute image-list endpoint remains curated and does not expose those images.
  A failed image is rejected. An image still uploading (`pending` or `creating`)
  is accepted: Region waits for it before boot or rebuild and checks its fit
  against the flavor again once it is ready, because an uploading image reports
  size 0 and so passes the disk check here. The instance's
  `provisioningStatusDetail` carries Region's wait message meanwhile.
- Referenced resources must stay inside the instance's scope, rejected at the API
  edge with HTTP 422 on create, and on update for those an update can change
  (the SSH CA is create-time only, so it is not re-checked on update). Fetching a
  reference from region only proves the caller MAY see it — a caller authorized
  across several tenancies could otherwise attach a resource from another
  tenancy — so an explicit scope check is applied on top:
  - the referenced network must belong to the instance's organization and
    project. The network is create-time only, so update does not check it.
  - a referenced security group must belong to the same **network** as the
    instance (`status.networkId`). A network belongs to exactly one identity (one
    underlying OpenStack project), which belongs to one organization and project,
    so same-network is the natural granularity that closes the cross-tenancy hole
    and matches what OpenStack permits. Region enforces the identical rule against
    the same field, so it is uniform across both services.
  - a referenced SSH CA (which is not network-scoped) must share the instance's
    organization and project.
  - each referenced Volume must be visible through Region, share the instance's
    organization, project, Region, and network, and not be deprovisioning (HTTP
    422: it never clears by itself). A Volume attached to another instance is
    accepted: Region holds the instance until the Volume is free, and the
    instance's `status.volumes` row carries Region's wait message, which names
    the Volume but not the other server. Its VolumeClass must define a non-empty
    `supportedFlavorIds` list that contains the instance flavor. An omitted or
    empty list rejects all flavors. If Region does not return the referenced
    VolumeClass, Compute rejects the request instead of skipping the compatibility
    check.
    Network v2 creates one hidden provider Identity per
    network, so same-network also enforces same-Identity for Compute's supported
    flow. Missing and inaccessible Volumes both return HTTP 404. Region
    revalidates the provider Identity and owns the Volume claims.
- `spec.volumes` is the complete desired set of existing Region Volumes. On
  update, omission preserves the current set, an empty list detaches all, and a
  non-empty list replaces it. If an update omits `spec.volumes` but changes the
  flavor, Compute checks the preserved Volumes against the new flavor.
- User data is validated on create against the region server provisioner's
  cloud-init parser, so malformed payloads are rejected with HTTP 422 at the
  boundary instead of failing region-side during managed cloud-init augmentation
  or silently inside the guest at boot. With an SSH CA attached the payload must
  additionally support managed augmentation (which excludes gzip); without one,
  gzip payloads are accepted and passed through unmodified. The parser follows
  cloud-init: it rejects part-handlers, multipart without `MIME-Version`, and
  text that is not UTF-8 (see the region server provisioner README). Updates
  apply the same rules against the stored CA, as region does, but only when the
  user-data or the flavor changes. A flavor change replaces the server through
  region's create, which re-checks the stored user-data, so it must be refused
  here before the old server is deleted. Otherwise unchanged user-data is never
  re-checked: that would block every update of an instance whose stored
  user-data predates the current rules.
- `spec.userData` on update follows region's Server PUT: omitted keeps the
  stored value, `""` clears it, and any other value replaces it. The stored
  value is filled in before validation, so an update that omits user-data
  counts as unchanged.
- The SSH CA is set at create only, as in region: SSH trust is set up by
  first-boot user-data and cannot be reconciled afterwards. An update that
  omits it keeps the stored one; one that changes or adds it gets HTTP 422.
  IDs are compared parsed, not as strings, since older instances may hold a
  non-canonical form.
- Instance names are unique per network: the Kubernetes resource name is derived
  deterministically from `(networkID, instanceName)` via UUID v5, so a duplicate
  create collides at the Kubernetes layer and is rejected with HTTP 409 without a
  read-before-write; this applies only to instances created after this mechanism
  was introduced — pre-existing randomly-named instances are not covered.
- Instance names are immutable after creation; update requests that supply a
  different name are rejected with HTTP 422. This mirrors the region-level
  constraint that VM hostnames cannot change after boot.
- Operational verbs act on exactly one backing server. If scoped lookup finds
  zero or multiple matches, the request fails as a consistency error.
- Snapshot requests strip compute-reserved system tags from the caller payload
  and then add the reserved instance provenance tag themselves.
- Create and update apply operator-configured reserved tag prefixes
  (`--reserved-tag-prefixes`, core's `reservedtags`): a create carrying a tag
  under a prefix the caller does not own is refused with 403, and so is an
  update that omits or changes a tag under such a prefix; the request must
  carry those tags as stored. Ownership is holding the prefix's permission
  (`create` or `update`) in the instance's project, checked with
  `PermitsProjectScopeID` so it records nothing. The update checks against the
  tags of the version it writes. Snapshot applies the create rule to the tags
  it gives the new image.

## Authorization

Each mutation's own check is also its audit record, whether allowed or
refused. Snapshot also runs a precondition check, described below. If that
check refuses, the record shows the `snapshot` operation with status 403, the
same as a refused `update` check. identity's audit middleware builds a
mutation's record from the decision the handler marked primary, and never reads
the URL, so a mutation that marks none gets a record with no operation or
resource, and an "audit defect" error log if it succeeds.

- `get` is the only way to load an instance. It takes the operation, fetches the
  instance, then authorizes it against the scope in the instance's labels. Fetch
  first is required because the labels hold the scope, and it keeps 404 ahead
  of 403. For a primary it declares the operation and instance ID before the
  fetch, so a 404 is still recorded as what was attempted, with no scope.
- Mutations (update, delete, start, stop, reboot, snapshot) pass a primary
  target naming the instance's ID and name. They must name it, because the
  middleware otherwise falls back to the response body, and start, stop and
  reboot have none while snapshot's is the new image.
- Start, stop, reboot and snapshot require `update`, with the verb as the
  action. They call region as compute's own identity, so the caller faces only
  this check, plus the image check on snapshot below. A `read` check would
  let read-only roles power-cycle.
- A snapshot also needs the caller's `region:images` create at organization
  scope, because the image belongs to the organization. The handler checks it
  against the instance's organization, taken from its stored labels, before any
  call to region. The check is a precondition, so the request's own decision
  stays the `update` one.
- Delete authorizes before its early return for an instance already being
  deleted, so that path is checked and recorded too.
- Create authorizes through `AllowProjectScopeCreateOn`, which also confirms a
  project named in the body exists when access comes from an organization grant.
  It records every outcome, so create needs no declaration.
- Reads stay subordinate: the middleware never audits a GET, so the SSH key and
  console endpoints, which are GETs, leave no record. The list filter uses the
  `Permits` predicate, which records nothing.

## Typed Identifier Boundary

This package is a trust boundary for resource identifiers (see
[`../../../ids`](../../../ids/README.md)).

- Inbound IDs arrive already typed: the instance path parameter is UUID-validated
  at the router, and create-body IDs (organization, project, network, flavor,
  image, SSH CA, and Volumes) are UUID-validated at unmarshal. Handlers never
  defend against a malformed inbound ID.
- RBAC and tenancy are consumed from identity's typed surface:
  `AllowProjectScopeOn` / `AllowProjectScopeCreateOn` /
  `AllowOrganizationScopeOn` and the `PermitsProjectScopeID` predicate take
  typed IDs directly.
- The IDs are carried typed through the per-resource client methods and converted
  to strings only at the sinks — Kubernetes object names and labels, the
  `ComputeInstance` CRD spec, and region API calls.
- Read models are produced by parsing the stored CRD strings back to typed IDs.
  Because the instance spec schema is shared between the read and write surfaces,
  `convert` fails closed if a stored flavor/image/SSH-CA/Volume ID is malformed;
  the read-only status IDs (`regionId` / `networkId`, mirrored from labels) and
  the security-group ID list stay string-typed, matching region's treatment of
  status and list IDs.

## Hidden-Primitive Model

The package deliberately hides the backing server primitive.

It stores enough label context on the `ComputeInstance` to constrain later
server lookup by:

- organization
- project
- region
- network
- reserved `compute.unikorn-cloud.org/instance-id` tag

That keeps the public API centered on `Instance`, but it also means the server
link is reconstructed rather than stored explicitly.

## Lifecycle Projection

`instancePowerState` projects the instance's mirrored `Active` condition (which
carries region's `ActiveConditionReason`) into the public API as
`status.powerState`. The mapping is lossless for known reasons — `Pending`,
`Queued`, `Building`, `Rebuilding`, `Rebooting`, `Running`, `Stopping`, `Stopped`, `Error` —
and intentionally drops an absent condition or an unrecognised reason to `nil`
rather than collapsing to `Pending`. This keeps the API honest: if region adds a
new lifecycle reason before compute learns about it, callers see no `powerState`
rather than a misleading value, surfacing the gap immediately. The
provisioner-side ingest (`activeConditionReason`) follows the same fall-through
rule so controller and handler agree on what "unknown" means.

Instance reads expose desired Volume IDs under `spec.volumes` and the separately
projected attachment lifecycle under `status.volumes`. Device names and messages
are copied only from Region's API response; Compute does not expose provider
objects or synthesize provider-specific diagnostics.

## Caveats

- The instance-to-server link is implicit and tag-based. That is flexible, but
  it also means correctness depends on the reserved tag remaining exclusive and
  on scoped server queries returning exactly one match.
- The update path recovers the owning scope, region and network IDs from the
  existing object's labels and parses them to typed IDs (fail-closed). If a label
  is absent or corrupt on an existing object (e.g. manually edited via kubectl),
  the parse fails and the update returns a 500. The admission policy guards
  against this for new objects, but cannot repair already-corrupt state.
- Update is not always an in-place mutation in effect. A flavor change leads to
  destructive server replacement later in the controller layer. Image and
  user-data changes are forwarded to Region, whose Server controller decides
  whether to rebuild or replace the backing machine.
- The package preserves allocation annotations manually during update, which is
  already marked in code as smell and signals a leaky boundary between handler
  mutation and allocation bookkeeping.
- This package depends heavily on region as both validation oracle and
  operational execution layer. Compute is not cloud-provider-facing on its own.

## TODO

- Replace the implicit server lookup contract with a more explicit coordination
  mechanism if hidden-server use cases start making tag collisions plausible.
- Remove the allocation-annotation preservation hack by tightening the shared
  mutation/allocation interface.
- Revisit whether the API should surface destructive-rebuild semantics more
  explicitly for flavor changes.

## Cross-Package Context

- [../../../apis/unikorn/v1alpha1](../../../apis/unikorn/v1alpha1/README.md)
  defines the persisted instance resource this package reads and writes
- [../../../provisioners/managers/instance](../../../provisioners/managers/instance/README.md)
  documents how backing servers are actually created and updated after this
  package writes desired state
- [`region/pkg/handler/server`](https://github.com/nscaledev/uni-region/blob/main/pkg/handler/server/README.md)
  documents the lower-level server API surface compute builds on but does not
  expose directly
