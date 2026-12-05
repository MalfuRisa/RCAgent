#!/usr/bin/env bash
set -euo pipefail

agent=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
gateway=${1:-/mnt/d/kylin/insights-mcp-mainv5-http/gateway}
artifacts="$agent/var/acceptance/http-mcp-gateway"
go_bin=${GO_BIN:-/usr/local/go/bin/go}
mkdir -p -- "$artifacts"

export CGO_ENABLED=1
"$go_bin" -C "$agent" test -buildvcs=false -race -c -o "$artifacts/rcagent-engine.test" ./internal/engine
"$go_bin" -C "$gateway" build -buildvcs=false -o "$artifacts/gateway-linux-amd64" .
export RCAGENT_ENGINE_TEST_BINARY="$artifacts/rcagent-engine.test"
export RCAGENT_GATEWAY_TEST_BINARY="$artifacts/gateway-linux-amd64"

"$go_bin" -C "$gateway" test -buildvcs=false -race -count=1 -v -run 'TestAgentGatewayThreeHop|TestAgentGatewayStandalone|TestLegacyTransportCancellation' . 2>&1 | tee "$artifacts/netpoll-three-hop.log"
"$go_bin" -C "$gateway" test -buildvcs=false -race -count=1 ./... 2>&1 | tee "$artifacts/gateway-race.log"
"$go_bin" -C "$agent" test -buildvcs=false -race -count=1 ./... 2>&1 | tee "$artifacts/rcagent-race.log"
