#!/usr/bin/env bash
# Exercise v2 reads and the password ACL example on a real broker.
set -euo pipefail
cd "$(dirname "$0")/.."

if command -v nats-server >/dev/null; then
  unset CONFHUB_TEST_CLIENT_NATS_URL
  go test ./internal/clientnats -run '^TestRealPasswordBroker$' -count=1 -v
  exit
fi

# These disposable values must match the fixtures in service_test.go.
export NATS_RESPONDER_PASSWORD=fixture-responder
export NATS_EDGE_PASSWORD=fixture-platform
export NATS_AGENT_PASSWORD=fixture-agent
container=$(docker run -d -p 127.0.0.1::4222 \
  --env NATS_RESPONDER_PASSWORD --env NATS_EDGE_PASSWORD --env NATS_AGENT_PASSWORD \
  --mount "type=bind,src=$PWD/deploy/nats-acl.conf.example,dst=/etc/nats/business.conf,readonly" \
  "${CONFHUB_TEST_CLIENT_NATS_IMAGE:-registry.cn-hangzhou.aliyuncs.com/bodesi/nats:2.12.15-alpine-curl}" \
  -c /etc/nats/business.conf)
trap 'docker rm -f "$container" >/dev/null || true' EXIT
export CONFHUB_TEST_CLIENT_NATS_URL="nats://$(docker port "$container" 4222/tcp)"
if ! go test ./internal/clientnats -run '^TestRealPasswordBroker$' -count=1 -v; then
  docker logs "$container" >&2
  exit 1
fi
