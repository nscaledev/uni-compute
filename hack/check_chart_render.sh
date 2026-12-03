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

# Assertions on the rendered chart. `make lint` runs this script.
set -euo pipefail

die() { echo "FAIL: $*" >&2; exit 1; }

out=$(helm template test charts/compute)

# The API server sleeps in preStop so endpoint removal propagates before it
# stops serving. It then drains for 10s (shutdownTimeout in
# cmd/unikorn-compute-server) and serves metrics for up to 35s until a
# final scrape (core's RunWithMetrics). The grace period covers all three,
# or SIGKILL loses the final scrape.
server_spec() {
	yq -r 'select(.kind == "Deployment" and .metadata.name == "test-server") | .spec.template.spec'"$1" <<<"$out"
}
sleep=$(server_spec '.containers[0].lifecycle.preStop.sleep.seconds // 0')
(( sleep > 0 )) || die "expected a preStop sleep on the server"
grace=$(server_spec '.terminationGracePeriodSeconds // 30')
(( grace > sleep + 45 )) || die "expected a termination grace period over $((sleep + 45))s for the server, got ${grace}s"

echo "chart render checks OK"
