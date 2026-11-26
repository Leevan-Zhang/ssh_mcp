#!/bin/sh
set -eu
REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$REPO_ROOT"

resolve_version() {
  if git describe --exact-match --tags >/dev/null 2>&1; then
    git describe --exact-match --tags
  else
    git rev-parse --short HEAD
  fi
}

VERSION="$(resolve_version)"
if [ -n "$(git status --porcelain)" ]; then
  VERSION="${VERSION}-dirty"
fi
STAMP="$(date +%m%d%H%M)"
NAME="ssh_mcp_${VERSION}-${STAMP}"
IMAGE="$NAME"
NET="sms-deploy-${STAMP}"
VOL="sms-deploy-data-${STAMP}"

echo "version=$VERSION stamp=$STAMP name=$NAME"

docker rm -f "$NAME" >/dev/null 2>&1 || true
docker build -t "$IMAGE" . >/dev/null
echo "image built: $IMAGE"

if ! docker network inspect "$NET" >/dev/null 2>&1; then
  docker network create "$NET" >/dev/null
fi
echo "network: $NET"

docker volume create "$VOL" >/dev/null
docker run --rm -v "$VOL:/data" alpine:3.20 sh -c 'chown -R 1000:1000 /data 2>/dev/null || chown -R 100 /data; chmod 700 /data; ls -ld /data' || true
docker run -d --name "$NAME" --network "$NET" --network-alias sms \
  -e SMS_DATA=/data \
  -e SMS_BASE_URL=http://sms:8080 \
  -e SMS_DEBUG=1 \
  -e SMS_LOG_LEVEL=debug \
  -v "$VOL:/data" \
  "$IMAGE" >/dev/null
echo "container started: $NAME (no host port mapping, use docker exec)"

ok=""
for _ in $(seq 1 60); do
  if docker exec "$NAME" wget -qO- http://localhost:8080/healthz 2>/dev/null | grep -q ok; then
    ok=1
    break
  fi
  sleep 1
done
if [ -z "$ok" ]; then
  echo "health check failed, last logs:"
  docker logs --tail 50 "$NAME" || true
  exit 1
fi

echo "healthz ok"
echo "exec:   docker exec -it $NAME sh"
echo "logs:   docker logs -f $NAME"
echo "savelog: docker logs $NAME > test-results/deploy-${VERSION}-${STAMP}.log"
echo "stop:   docker rm -f $NAME; docker network rm $NET"
