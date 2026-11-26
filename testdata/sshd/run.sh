#!/bin/sh
set -eu
IMAGE="${SMS_TEST_SSH_IMAGE:-sms-test-sshd:local}"
NAME="${1:-sms-test-sshd}"
PORT="${2:-2222}"

if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
  docker build --platform linux/arm64 -t "$IMAGE" "$(dirname "$0")"
fi

if docker ps -a --format '{{.Names}}' | grep -qx "$NAME"; then
  docker rm -f "$NAME" >/dev/null
fi

docker run -d --name "$NAME" -p "127.0.0.1:${PORT}:22" "$IMAGE" >/dev/null
for _ in $(seq 1 50); do
  if (echo > /dev/tcp/127.0.0.1/"$PORT") >/dev/null 2>&1; then
    break
  fi
  sleep 0.2
done
echo "$NAME 127.0.0.1:$PORT root/testpass"
