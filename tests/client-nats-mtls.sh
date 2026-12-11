#!/usr/bin/env bash
# Starts a real broker with ephemeral keys and exercises its mTLS configuration.
set -euo pipefail
cd "$(dirname "$0")/.."
work=$(mktemp -d)
container=
cleanup() {
  if [[ -n "$container" ]]; then docker rm -f "$container" >/dev/null || true; fi
  rm -rf "$work"
}
trap cleanup EXIT
umask 077
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -sha256 -days 1 \
  -subj /CN=ConfHub-Test-CA -keyout "$work/ca.key" -out "$work/ca.crt" 2>"$work/openssl.log"
issue() {
  local name=$1 usage=$2 san=$3
  openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=$name" \
    -keyout "$work/$name.key" -out "$work/$name.csr" 2>>"$work/openssl.log"
  printf 'extendedKeyUsage=%s\nsubjectAltName=%s\n' "$usage" "$san" >"$work/$name.ext"
  openssl x509 -req -days 1 -in "$work/$name.csr" -CA "$work/ca.crt" -CAkey "$work/ca.key" \
    -CAcreateserial -extfile "$work/$name.ext" -out "$work/$name.crt" 2>>"$work/openssl.log"
}
issue server serverAuth IP:127.0.0.1,DNS:localhost
# Two identities with different group grants: the main site certificate answers
# reads and may read its own groups, the agent certificate may read only the
# agent group and only receive replies inside that group.
issue confhub clientAuth email:confhub@config.example
issue edge-01-agent clientAuth email:edge-01-agent@config.example
mkdir "$work/broker"
cp "$work"/{ca.crt,server.crt,server.key} "$work/broker/"
chmod 0444 "$work/broker"/{ca.crt,server.crt}
container=$(docker run -d --user "$(id -u):$(id -g)" -p 127.0.0.1::4222 \
  --mount "type=bind,src=$work/broker,dst=/etc/nats/tls,readonly" \
  --mount "type=bind,src=$PWD/deploy/nats-acl.conf.example,dst=/etc/nats/business.conf,readonly" \
  "${CONFHUB_TEST_CLIENT_NATS_IMAGE:-registry.cn-hangzhou.aliyuncs.com/public-library/nats:2.12.7}" \
  -c /etc/nats/business.conf)
export CONFHUB_TEST_CLIENT_NATS_URL="tls://$(docker port "$container" 4222/tcp)"
export CONFHUB_TEST_CLIENT_NATS_CERTS="$work"
if ! go test ./internal/clientnats -run '^TestRealMTLSBroker$' -count=1 -v; then
  docker logs "$container" >&2
  exit 1
fi
