#!/bin/sh
# 交叉编译 arm64 二进制并推送到 iStoreOS 路由器，原子替换 + 健康检查 + 失败回滚。
#
# 首次使用先安装免密公钥：
#   ./scripts/router-deploy.sh --setup
#
# 日常部署：
#   ./scripts/router-deploy.sh
#
# 可覆盖的环境变量：
#   ROUTER_HOST  默认 192.168.2.1
#   ROUTER_USER  默认 root
#   ROUTER_PORT  默认 22
#   ROUTER_KEY   默认 ~/.ssh/sms_router_deploy
#   SMS_PORT     默认 2280
set -eu

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$REPO_ROOT"

ROUTER_HOST="${ROUTER_HOST:-192.168.2.1}"
ROUTER_USER="${ROUTER_USER:-root}"
ROUTER_PORT="${ROUTER_PORT:-22}"
ROUTER_KEY="${ROUTER_KEY:-$HOME/.ssh/sms_router_deploy}"
SMS_PORT="${SMS_PORT:-2280}"

# dropbear 2017.75 只提供 ssh-rsa 主机密钥，OpenSSH 9.x 默认拒绝该算法
SSH_OPTS="-o HostKeyAlgorithms=+ssh-rsa -o PubkeyAcceptedAlgorithms=+ssh-rsa
 -o StrictHostKeyChecking=accept-new -o ConnectTimeout=10 -o LogLevel=ERROR"
SSH_TARGET="${ROUTER_USER}@${ROUTER_HOST}"
BASE_URL="http://${ROUTER_HOST}:${SMS_PORT}"

log() { printf '%s\n' "$*" >&2; }
die() { log "error: $*"; exit 1; }

# dropbear 2017.75（iStoreOS R23.9.9）不认识 ssh-ed25519，必须用 RSA
KEY_OPTS="no-port-forwarding,no-agent-forwarding"

install_key() {
  if [ -f "$ROUTER_KEY" ]; then
    log "密钥已存在: $ROUTER_KEY"
  else
    mkdir -p "$(dirname "$ROUTER_KEY")"
    ssh-keygen -t rsa -b 2048 -N '' -C 'sms-router-deploy' -f "$ROUTER_KEY" >/dev/null
    log "已生成 RSA 密钥: $ROUTER_KEY"
  fi

  # 关于 from="192.168.2.0/24"：dropbear 2017.75 不支持该选项，加上会导致整条公钥被拒绝
  # （实测 login 直接 Permission denied）。等价的来源限制由 dropbear 的 Interface='lan'
  # 实现：22 端口只绑定 192.168.2.1，WAN 与 ZeroTier 接口不监听，效果相同。
  KEYLINE="${KEY_OPTS} $(cat "${ROUTER_KEY}.pub")"
  KEYBLOB="$(cut -d' ' -f2 "${ROUTER_KEY}.pub")"

  log "接下来需要输入一次路由器密码，把公钥装到 /etc/dropbear/authorized_keys"
  # 手工拼装而不是 ssh-copy-id：需要给公钥加限制前缀，且 dropbear 只读 /etc/dropbear/authorized_keys
  # shellcheck disable=SC2086
  ssh -p "$ROUTER_PORT" $SSH_OPTS "$SSH_TARGET" "sh -s" <<REMOTEKEY
set -e
umask 077
mkdir -p /etc/dropbear
touch /etc/dropbear/authorized_keys
if grep -qF "$KEYBLOB" /etc/dropbear/authorized_keys; then
  echo "pubkey already present"
else
  echo "$KEYLINE" >> /etc/dropbear/authorized_keys
  echo "pubkey appended"
fi
chmod 600 /etc/dropbear/authorized_keys
REMOTEKEY

  log "公钥安装完成，验证免密登录"
  # shellcheck disable=SC2086
  ssh -i "$ROUTER_KEY" -p "$ROUTER_PORT" $SSH_OPTS -o BatchMode=yes "$SSH_TARGET" 'echo login-ok' >/dev/null \
    || die "免密登录仍失败，检查 /etc/dropbear/authorized_keys 权限是否为 600、公钥是否为 RSA 类型"
  log "免密登录可用（已禁用端口转发与 agent 转发）"
}

if [ "${1:-}" = "--setup" ]; then
  install_key
  exit 0
fi

[ -f "$ROUTER_KEY" ] || die "缺少密钥 $ROUTER_KEY，先执行: ./scripts/router-deploy.sh --setup"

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

log "==> 编译 linux/arm64  version=${VERSION}"
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath \
  -ldflags="-s -w -X main.version=${VERSION}" -o /tmp/sms-linux-arm64 . \
  || die "编译失败"
log "    产物 $(wc -c </tmp/sms-linux-arm64) 字节"

log "==> 上传到 ${ROUTER_HOST}:/tmp/sms.new"
# shellcheck disable=SC2086
scp -O -i "$ROUTER_KEY" -P "$ROUTER_PORT" $SSH_OPTS /tmp/sms-linux-arm64 "${SSH_TARGET}:/tmp/sms.new" >/dev/null \
  || die "上传失败"

log "==> 原子替换并重启服务"
# shellcheck disable=SC2086
ssh -i "$ROUTER_KEY" -p "$ROUTER_PORT" $SSH_OPTS "$SSH_TARGET" 'sh -s' <<'REMOTE' || die "远程替换失败"
set -e
test -s /tmp/sms.new || { echo "uploaded binary missing or empty"; exit 1; }
chmod 755 /tmp/sms.new
cp -f /usr/bin/sms /usr/bin/sms.prev
# /tmp 是 tmpfs，与 /usr/bin 不同文件系统，先落到同目录再 rename 才是原子操作
mv -f /tmp/sms.new /usr/bin/.sms.stage
mv -f /usr/bin/.sms.stage /usr/bin/sms
/etc/init.d/sms restart
REMOTE

log "==> 等待服务就绪"
ok=""
for _ in $(seq 1 15); do
  body="$(curl -fsS -m 3 "${BASE_URL}/healthz" 2>/dev/null || true)"
  case "$body" in
    *"${VERSION}"*) ok=1; break ;;
  esac
  sleep 1
done

if [ -z "$ok" ]; then
  log "服务未在预期时间内返回版本 ${VERSION}，开始回滚"
  # shellcheck disable=SC2086
  ssh -i "$ROUTER_KEY" -p "$ROUTER_PORT" $SSH_OPTS "$SSH_TARGET" 'sh -s' <<'ROLLBACK' || true
if [ -f /usr/bin/sms.prev ]; then
  mv -f /usr/bin/sms.prev /usr/bin/sms
  /etc/init.d/sms restart
fi
ROLLBACK
  sleep 3
  cur="$(curl -fsS -m 3 "${BASE_URL}/healthz" 2>/dev/null || true)"
  die "部署失败已回滚。当前 healthz: ${cur:-无响应}"
fi

log "==> 部署成功  version=${VERSION}  healthz=$(curl -fsS -m 3 "${BASE_URL}/healthz")"
log "    面板 ${BASE_URL}/ui"
rm -f /tmp/sms-linux-arm64
