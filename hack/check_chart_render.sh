#!/usr/bin/env bash
# Copyright 2026 Nscale.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Each Deployment's replica count is set by <component>.replicas, the key
# deployment wrappers override. Every Deployment spreads across nodes and has
# a PodDisruptionBudget, named after it, over the same pods.
# `make lint` runs this script.
set -euo pipefail

die() { echo "FAIL: $*" >&2; exit 1; }

# Value key and Deployment name, as rendered with release name "test".
replicas=(
	server=test-server
	instanceController=test-instance-controller
	monitor=test-monitor
	networkConsumer=test-network-consumer
)

out=$(helm template test charts/compute)

# Every count defaults to one; see server.replicas in values.yaml.
for pair in "${replicas[@]}"; do
	name="${pair#*=}"
	[[ "$(name="$name" yq -N 'select(.kind == "Deployment" and .metadata.name == strenv(name)) | .spec.replicas' <<<"$out")" == 1 ]] ||
		die "expected one $name replica by default"
done

sets=()
for pair in "${replicas[@]}"; do
	sets+=(--set "${pair%%=*}.replicas=3")
done
scaled=$(helm template test charts/compute "${sets[@]}")

[[ "$(yq -N -r 'select(.kind == "Deployment") | .metadata.name' <<<"$scaled" | wc -l)" -eq ${#replicas[@]} ]] ||
	die "expected ${#replicas[@]} Deployments; give any new one a replica value and add it here"

for pair in "${replicas[@]}"; do
	name="${pair#*=}"
	deployment=$(name="$name" yq 'select(.kind == "Deployment" and .metadata.name == strenv(name))' <<<"$scaled")
	[[ "$(yq '.spec.replicas' <<<"$deployment")" == 3 ]] || die "expected ${pair%%=*}.replicas to set $name replicas"
	app=$(yq -r '.spec.template.metadata.labels.app' <<<"$deployment")
	[[ "$(yq -o=json -I=0 '.spec.template.spec.topologySpreadConstraints[0] | [.maxSkew, .topologyKey, .whenUnsatisfiable, .labelSelector.matchLabels.app]' <<<"$deployment")" == \
		"[1,\"kubernetes.io/hostname\",\"ScheduleAnyway\",\"$app\"]" ]] ||
		die "expected $name to spread its own pods across nodes, one at a time, without blocking scheduling"
	# PDBs share the Deployment's release-scoped name, so two releases can
	# share a namespace.
	[[ "$(app="$app" yq -N -r '
		select(.kind == "PodDisruptionBudget" and .spec.selector.matchLabels.app == strenv(app)) |
		.metadata.name + " " + (.spec.maxUnavailable | tostring)
	' <<<"$scaled")" == "$name 1" ]] || die "expected a PodDisruptionBudget named $name for $name"
done

# Extra replicas of these two are safe only as leader-election standbys, which
# needs Lease access in the release namespace ("default" under helm template).
for name in test-instance-controller test-network-consumer; do
	sa=$(name="$name" yq -N -r 'select(.kind == "Deployment" and .metadata.name == strenv(name)) | .spec.template.spec.serviceAccountName' <<<"$scaled")
	[[ "$(sa="$sa" yq -N -r 'select(.kind == "ServiceAccount" and .metadata.name == strenv(sa)) | .metadata.name' <<<"$scaled")" == "$sa" ]] ||
		die "expected a ServiceAccount $sa for $name"
	role=$(sa="$sa" yq -N -r '
		select(.kind == "RoleBinding" and (.subjects | any_c(.kind == "ServiceAccount" and .name == strenv(sa) and .namespace == "default"))) |
		select(.roleRef.apiGroup == "rbac.authorization.k8s.io" and .roleRef.kind == "Role") | .roleRef.name
	' <<<"$scaled")
	[[ -n "$role" && "$role" != *$'\n'* ]] || die "expected one RoleBinding of $sa to a Role"
	verbs=$(role="$role" yq -N -r '
		select(.kind == "Role" and .metadata.name == strenv(role)) | .rules[] |
		select((.apiGroups | any_c(. == "coordination.k8s.io")) and (.resources | any_c(. == "leases"))) | .verbs[]
	' <<<"$scaled")
	for verb in create get update; do
		grep -qx "$verb" <<<"$verbs" || die "expected Role $role to $verb Leases for $name"
	done
done

echo "chart render checks OK"
