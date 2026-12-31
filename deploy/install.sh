#!/usr/bin/env bash
# ---------------------------------------------------------------------------
# LLM Relay —— 一键安装（裸二进制 + systemd）
#
# 本仓库唯一的部署方式：从 GitHub Releases 下载预编译二进制（前端已
# embed 进二进制），自动安装并配置 PostgreSQL，注册 systemd 服务。
# 不需要 Docker，也不需要在服务器上装 Go/Node 现场编译。
#
# 用法：
#   curl -sSL https://raw.githubusercontent.com/ashu1800/llm-relay/main/deploy/install.sh | sudo bash
#
#   # 自定义参数：跟在 bash -s -- 后面写成 KEY=VALUE（也支持 export 后 sudo -E）
#   curl -sSL https://raw.githubusercontent.com/ashu1800/llm-relay/main/deploy/install.sh \
#     | sudo bash -s -- PORT=9000 BIND_ADDR=0.0.0.0
#
# 可用变量（环境变量或 KEY=VALUE 参数均可）：
#   INSTALL_DIR     安装目录，默认 /opt/llm-relay
#   PORT            监听端口，默认 8888（写入 .env 的 SERVER_PORT）
#   BIND_ADDR       监听地址，默认 127.0.0.1（写入 .env 的 SERVER_HOST；
#                   公网部署改 0.0.0.0，并务必保管好 RELAY_ADMIN_KEY）
#   DB_NAME/DB_USER 数据库名 / 用户，默认 llm_relay / llmrelay
#   VERSION         要安装的版本号（不带 v 前缀），默认取最新 Release
#   RELAY_GH_PROXY  GitHub 下载加速前缀（形如 https://gh-proxy.com），
#                   github.com 直连可达时不用填
#
# 认证方式：首次登录用 RELAY_ADMIN_KEY（引导密钥）进入设置向导，
# 之后二选一 —— 动态码（2FA）或自己设定的管理密钥。选定后引导密钥
# 即从登录链路退役，登录凭据完全由你掌控；之后可在「系统设置 →
# 登录认证」里改密、换绑或切换方式（切换需验证当前凭据）。
#
# 重装安全性：重复运行本脚本就是升级（Linux + systemd Type=notify 下无感：
# 替换二进制后通知运行中的进程把监听套接字交给新进程，在途请求不中断；
# 改了配置/单元或从旧版本升级时自动回退 systemctl restart）。数据库密码、RELAY_SECRET、
# RELAY_ADMIN_KEY 从已有 .env 原样沿用（沿用不了会随机新生成并打印），
# 升级前自动把数据库备份到 $INSTALL_DIR/backups/。已有的认证状态
# 存在数据库里，升级不会重置。
# ---------------------------------------------------------------------------
set -euo pipefail

REPO="ashu1800/llm-relay"
SERVICE="llm-relay"

log()  { printf "\n\033[36m==> %s\033[0m\n" "$*"; }
ok()   { printf "\033[32m  %s\033[0m\n" "$*"; }
warn() { printf "\033[33m[注意] %s\033[0m\n" "$*"; }
die()  { printf "\033[31m[失败] %s\033[0m\n" "$*" >&2; exit 1; }

# ---------------- 参数解析（环境变量为主，KEY=VALUE 参数覆盖） -------------
INSTALL_DIR="${INSTALL_DIR:-/opt/llm-relay}"
PORT="${PORT:-8888}"
BIND_ADDR="${BIND_ADDR:-127.0.0.1}"
DB_NAME="${DB_NAME:-llm_relay}"
DB_USER="${DB_USER:-llmrelay}"
VERSION="${VERSION:-}"
RELAY_GH_PROXY="${RELAY_GH_PROXY:-}"
SERVER_PUBLIC_ORIGIN="${SERVER_PUBLIC_ORIGIN:-}"

for a in "$@"; do
  case "$a" in
    *=*)
      key="${a%%=*}" val="${a#*=}"
      case "$key" in
        INSTALL_DIR|PORT|BIND_ADDR|DB_NAME|DB_USER|VERSION|RELAY_GH_PROXY|SERVER_PUBLIC_ORIGIN) printf -v "$key" '%s' "$val" ;;
        *) warn "未知参数 $a（可用：INSTALL_DIR PORT BIND_ADDR DB_NAME DB_USER VERSION RELAY_GH_PROXY SERVER_PUBLIC_ORIGIN）" ;;
      esac
      ;;
    *) warn "忽略参数 $a（参数需写成 KEY=VALUE）" ;;
  esac
done

# ---------------- 输入校验 -------------------------------------------------
# DB 名称会进入 PostgreSQL 标识符位置，必须限制为安全标识符；否则通过
# su - postgres -c 拼接命令可能改变执行的 SQL 或 shell 语义。
case "$DB_USER" in
  ''|[!a-zA-Z_]*|*[!a-zA-Z0-9_]* ) die "DB_USER 只能包含字母、数字、下划线，且必须以字母或下划线开头" ;;
esac
case "$DB_NAME" in
  ''|[!a-zA-Z_]*|*[!a-zA-Z0-9_]* ) die "DB_NAME 只能包含字母、数字、下划线，且必须以字母或下划线开头" ;;
esac
case "$PORT" in
  ''|*[!0-9]*) die "PORT 必须是数字" ;;
esac
[ "$PORT" -ge 1 ] && [ "$PORT" -le 65535 ] || die "PORT 必须在 1-65535 之间"
case "$SERVER_PUBLIC_ORIGIN" in *[[:space:]\"\'\`\$\\]*|*$'\n'*|*$'\r'*) die "SERVER_PUBLIC_ORIGIN 只能是无空白、无 shell 特殊字符的 URL" ;; esac
case "$BIND_ADDR" in *[[:space:]\"\'\`\$\\]*|*$'\n'*|*$'\r'*) die "BIND_ADDR 不能包含空白或 shell 特殊字符" ;; esac
case "$BIND_ADDR" in
  127.0.0.1|localhost|::1) ;;
  # 不再强制 SERVER_PUBLIC_ORIGIN：内网穿透下外网地址由隧道平台分配，
  # 安装时写不死。留空时管理台回落到「只接受 Host 与请求地址一致的同源
  # 请求」（api.sameOriginOnly / sameOriginMatches），跨站防护仍在。
  # 与 deploy/install.ps1 的判定保持一致 —— 两个安装器对同一份配置
  # 必须给出同一结论，否则同一台机器换个平台装就会一半成功一半失败。
  *) [ -n "$SERVER_PUBLIC_ORIGIN" ] || warn "BIND_ADDR=$BIND_ADDR 未设 SERVER_PUBLIC_ORIGIN：管理台将接受任何 Host 与请求地址一致的同源请求；有固定域名时建议设置" ;;
esac

command -v apt-get >/dev/null || die "本脚本只支持 Debian/Ubuntu（需要 apt-get）"
command -v systemctl >/dev/null || die "未检测到 systemctl，本脚本以 systemd 托管服务"
[ -d /run/systemd/system ] || die "systemd 未在运行。WSL 下请在 /etc/wsl.conf 加入 [boot] systemd=true，然后 Windows 侧执行 wsl --shutdown 后重进"

ARCH_RAW="$(uname -m)"
case "$ARCH_RAW" in
  x86_64)          GOARCH=amd64 ;;
  aarch64|arm64)   GOARCH=arm64 ;;
  *) die "不支持的架构：$ARCH_RAW（发布矩阵只有 amd64 / arm64）" ;;
esac

# ---------------- 依赖安装 ------------------------------------------------
log "检查系统依赖"
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq

need_pkg() { dpkg -s "$1" >/dev/null 2>&1; }

PKGS=()
need_pkg curl || PKGS+=(curl)
need_pkg ca-certificates || PKGS+=(ca-certificates)
need_pkg postgresql || PKGS+=(postgresql)
need_pkg postgresql-contrib || PKGS+=(postgresql-contrib)
if [ "${#PKGS[@]}" -gt 0 ]; then
  log "安装：${PKGS[*]}"
  apt-get install -y -qq "${PKGS[@]}"
fi

# ---------------- 确定版本与下载 ------------------------------------------
resolve_latest() {
  curl -fsSL --connect-timeout 15 -m 30 "https://api.github.com/repos/${REPO}/releases/latest" \
    | sed -nE 's/.*"tag_name":[[:space:]]*"v?([^"]+)".*/\1/p' | head -1
}

if [ -z "$VERSION" ]; then
  log "查询最新版本"
  VERSION="$(resolve_latest || true)"
  [ -n "$VERSION" ] || die "GitHub API 查询失败。国内网络可设置 RELAY_GH_PROXY=<加速前缀> 重试；或手动指定 VERSION=<版本号>"
fi
VERSION="${VERSION#v}"

if [ -n "$RELAY_GH_PROXY" ]; then
  DL_BASE="${RELAY_GH_PROXY%/}/https://github.com"
else
  DL_BASE="https://github.com"
fi
REL_BASE="$DL_BASE/$REPO/releases/download/v$VERSION"
ARCHIVE="llm-relay_${VERSION}_linux_${GOARCH}.tar.gz"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

log "下载 $ARCHIVE"
curl -fSL --retry 3 --retry-delay 2 --connect-timeout 15 \
  -o "$TMP/$ARCHIVE"      "$REL_BASE/$ARCHIVE" \
  || die "下载失败：$REL_BASE/$ARCHIVE（GitHub 直连不稳定时，设置 RELAY_GH_PROXY=<加速前缀> 后重试）"
curl -fsSL --retry 3 --retry-delay 2 --connect-timeout 15 \
  -o "$TMP/checksums.txt" "$REL_BASE/checksums.txt" \
  || die "下载失败：$REL_BASE/checksums.txt（GitHub 直连不稳定时，设置 RELAY_GH_PROXY=<加速前缀> 后重试）"

EXPECTED="$(sed -n "s/^\([0-9a-f]\{64\}\)[[:space:]]\{1,\}${ARCHIVE}\$/\1/p" "$TMP/checksums.txt")"
[ -n "$EXPECTED" ] || die "checksums.txt 里没有 $ARCHIVE（版本与架构不匹配？）"
ACTUAL="$(sha256sum "$TMP/$ARCHIVE" | cut -d' ' -f1)"
[ "$ACTUAL" = "$EXPECTED" ] || die "sha256 校验失败：期望 $EXPECTED，实际 $ACTUAL"
ok "sha256 校验通过"

tar -xzf "$TMP/$ARCHIVE" -C "$TMP"
[ -f "$TMP/llm-relay" ] || die "归档里没有 llm-relay 可执行文件，归档可能已损坏"

# ---------------- 数据库 --------------------------------------------------
log "配置 PostgreSQL"
systemctl enable --now postgresql >/dev/null 2>&1 || service postgresql start || true
for _ in $(seq 1 30); do
  su - postgres -c "psql -tAc 'SELECT 1'" >/dev/null 2>&1 && break
  sleep 1
done

# ---------------- 密钥生成 / 沿用 ----------------------------------------
# 数据库密码。首次安装随机生成，重装时从已有 .env 读回 —— 否则会把数据库
# 里的密码改掉、服务再也连不上。
mkdir -p "$INSTALL_DIR/deploy" "$INSTALL_DIR/data" "$INSTALL_DIR/backups"
ENV_FILE="$INSTALL_DIR/deploy/.env"
if [ -f "$ENV_FILE" ] && grep -q "^DB_PASSWORD=" "$ENV_FILE"; then
  # 剥引号与 CRLF/空白：Windows 手编 .env 常带入，混进 postgres 密码会造成
  # ALTER USER 与 systemd EnvironmentFile 两个口径永久错位、服务 crashloop
  DB_PASS="$(grep '^DB_PASSWORD=' "$ENV_FILE" | head -1 | cut -d= -f2- | tr -d "\"'[[:space:]]")"
  log "复用已有配置中的数据库密码"
else
  DB_PASS="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  log "已生成新的数据库密码"
fi
case "$DB_PASS" in *"'"*|*'"'*|*$'\n'*|*$'\r'*) die "数据库密码不能包含单引号或换行，请使用其他密码" ;; esac

# 主密钥同理：重装必须沿用原值，否则已存库的渠道密钥再也解不开
if [ -f "$ENV_FILE" ] && grep -q "^RELAY_SECRET=.\+" "$ENV_FILE"; then
  RELAY_SECRET="$(grep '^RELAY_SECRET=' "$ENV_FILE" | head -1 | cut -d= -f2- | tr -d "\"'[[:space:]]")"
  log "复用已有配置中的加密主密钥"
else
  RELAY_SECRET="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  log "已生成新的加密主密钥"
fi

# 引导密钥：重装沿用原值，首次安装随机生成。它只用于第一次登录
# 进入设置向导；向导完成后即从登录链路退役（见文件头的认证方式说明）。
# 与加密主密钥相互独立 —— 登录密钥出现在每个登录请求里，泄露面更大，
# 两处绝不能共用同一个值
ADMIN_KEY_GENERATED=no
if [ -f "$ENV_FILE" ] && grep -q "^RELAY_ADMIN_KEY=.\+" "$ENV_FILE"; then
  RELAY_ADMIN_KEY="$(grep '^RELAY_ADMIN_KEY=' "$ENV_FILE" | head -1 | cut -d= -f2- | tr -d "\"'[[:space:]]")"
  log "复用已有配置中的引导密钥"
else
  RELAY_ADMIN_KEY="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  ADMIN_KEY_GENERATED=yes
  log "已生成新的引导密钥"
fi

# ---------------- 数据库建库建用户 ----------------------------------------
su - postgres -c "psql -tAc \"SELECT 1 FROM pg_roles WHERE rolname='${DB_USER}'\"" | grep -q 1 \
  || su - postgres -c "psql -c \"CREATE USER ${DB_USER} WITH PASSWORD '${DB_PASS}'\"" >/dev/null
# 已存在的用户也要同步密码，否则改过密码后服务连不上
su - postgres -c "psql -c \"ALTER USER ${DB_USER} WITH PASSWORD '${DB_PASS}'\"" >/dev/null
su - postgres -c "psql -tAc \"SELECT 1 FROM pg_database WHERE datname='${DB_NAME}'\"" | grep -q 1 \
  || su - postgres -c "createdb -O ${DB_USER} ${DB_NAME}"
su - postgres -c "psql -c \"GRANT ALL PRIVILEGES ON DATABASE ${DB_NAME} TO ${DB_USER}\"" >/dev/null
# PostgreSQL 15+ 起 public schema 默认不再给普通用户建表权限，必须显式授予
su - postgres -c "psql -d ${DB_NAME} -c \"GRANT ALL ON SCHEMA public TO ${DB_USER}\"" >/dev/null

# ---------------- 升级前探测（无感升级用） --------------------------------
# 无感升级 = 不停服务换二进制：老进程把监听套接字交给新二进制（子进程），
# 自己排空在途请求后退出。它要求运行中的旧进程声明支持（/healthz 的
# hot_restart=true，即 Linux + systemd Type=notify），且本次没有改单元或 .env
# （无感交接的新进程继承老进程的环境变量，改端口/主密钥/数据库等配置必须
# systemctl restart 才会重新读取）。任一条件不满足都回退 systemctl restart
# （见文件末尾「重启服务」段）。
#
# 必须在替换二进制与重写 .env/unit 之前探测：替换之后 /healthz 仍是旧进程
# 在应答，而旧文件已经不在磁盘上了。
env_body() {
  # .env 去掉「由 install.sh 生成于 …」时间戳注释后的内容：时间戳每次都变，
  # 不代表配置变了。
  [ -f "$1" ] || return 0
  grep -v '^# 由 install.sh 生成于' "$1" || true
}
OLD_MAIN_PID=""
OLD_UNIT_TYPE=""
OLD_UNIT_CONTENT=""
OLD_ENV_BODY=""
BEFORE_UPTIME=""
HOT_CAPABLE=0
if [ -x "$INSTALL_DIR/llm-relay" ] && systemctl is-active --quiet "$SERVICE" 2>/dev/null; then
  OLD_MAIN_PID="$(systemctl show -p MainPID --value "$SERVICE" 2>/dev/null || true)"
  OLD_UNIT_TYPE="$(systemctl show -p Type --value "$SERVICE" 2>/dev/null || true)"
  OLD_UNIT_CONTENT="$(cat "/etc/systemd/system/${SERVICE}.service" 2>/dev/null || true)"
  OLD_ENV_BODY="$(env_body "$ENV_FILE")"
  HEALTH_JSON="$(curl -fsS -m 3 "http://127.0.0.1:${PORT}/healthz" 2>/dev/null || true)"
  BEFORE_UPTIME="$(printf '%s' "$HEALTH_JSON" | sed -nE 's/.*"uptime_ms"[[:space:]]*:[[:space:]]*([0-9]+).*/\1/p')"
  case "$HEALTH_JSON" in
    *'"hot_restart":true'*) HOT_CAPABLE=1 ;;
  esac
fi

# ---------------- 升级前备份 ----------------------------------------------
if [ -x "$INSTALL_DIR/llm-relay" ]; then
  log "检测到已有安装，先备份数据库"
  SAFETY="$INSTALL_DIR/backups/pre-upgrade-$(date +%Y%m%d-%H%M%S).sql.gz"
  if su - postgres -c "pg_dump '$DB_NAME'" | gzip > "$SAFETY"; then
    chmod 600 "$SAFETY"
    ok "已备份到 $SAFETY（恢复入口：deploy/restore.sh）"
  else
    rm -f "$SAFETY"
    warn "数据库备份失败，继续安装（旧二进制仍在原位，可直接重试）"
  fi
fi

# ---------------- 安装 ----------------------------------------------------
log "安装到 $INSTALL_DIR"
# 先写到同目录临时名再 rename：正在运行的旧进程仍持有旧 inode 继续服务，
# 新文件原子就位（无感升级时新进程 exec 的就是这份）。
install -m 0755 "$TMP/llm-relay" "$INSTALL_DIR/llm-relay.new"
mv -f "$INSTALL_DIR/llm-relay.new" "$INSTALL_DIR/llm-relay"
if [ -f "$TMP/rotate-secret" ]; then
  install -m 0755 "$TMP/rotate-secret" "$INSTALL_DIR/rotate-secret"
else
  # 旧版本归档里没有这个工具；它只在「从内置默认主密钥迁移」时用到，
  # 缺了不阻塞安装，scripts/rotate-secret.sh 会给出对应提示
  warn "归档里没有 rotate-secret 工具（旧版本归档），跳过"
fi
# 备份恢复入口随部署走：归档里带了就装上（脚本不依赖仓库源码在服务器上）
if [ -f "$TMP/deploy/restore.sh" ]; then
  install -m 0755 "$TMP/deploy/restore.sh" "$INSTALL_DIR/deploy/restore.sh"
fi

# 重写 .env 与单元文件前先备份旧内容：旧进程还在服务，而 systemd 的
# EnvironmentFile 读的就是这个文件 —— 写到一半时如果旧进程恰好重读
# （比如某次无感交接成功、新进程重新加载环境），会读到不完整的配置。
# 写完且内容与旧版无实质差异时恢复旧文件（保留原时间戳注释），
# 这样「没改配置」的升级可以无感交接（条件之一是 .env 实质内容未变）。
ENV_BACKUP=""
UNIT_BACKUP=""
if [ -f "$ENV_FILE" ]; then ENV_BACKUP="$TMP/env.backup"; cp "$ENV_FILE" "$ENV_BACKUP"; fi
if [ -f "/etc/systemd/system/${SERVICE}.service" ]; then UNIT_BACKUP="$TMP/unit.backup"; cp "/etc/systemd/system/${SERVICE}.service" "$UNIT_BACKUP"; fi

cat > "$ENV_FILE" <<EOF
# 由 install.sh 生成于 $(date -Iseconds)
SERVER_PORT=${PORT}
SERVER_HOST=${BIND_ADDR}
SERVER_PUBLIC_ORIGIN=${SERVER_PUBLIC_ORIGIN}

# 渠道密钥的加密主密钥。缺失会退回程序内置的公开默认值，等于没有加密
RELAY_SECRET=${RELAY_SECRET}

# 管理台引导密钥：仅用于首次登录换取「设置向导」会话。
# 浏览器打开管理台时输入它，登录后立即在向导里选择 2FA 或自定义密钥；
# 向导完成后它即从登录链路退役（之后只有你自己设的凭据能登录）。
RELAY_ADMIN_KEY=${RELAY_ADMIN_KEY}

DB_HOST=127.0.0.1
DB_PORT=5432
DB_NAME=${DB_NAME}
DB_USER=${DB_USER}
DB_PASSWORD=${DB_PASS}
DB_SSLMODE=disable

LOG_LEVEL=info
RELAY_PAYLOAD_STORAGE_MODE=errors
RELAY_PAYLOAD_MAX_KB=256
RELAY_MAX_CONCURRENCY=64
RELAY_DEFAULT_RPM=0
RELAY_RETRY_SAME_UPSTREAM_DELAY=500ms

# 进程本地时区：可用时段与时段倍率按它判断。systemd 服务默认没有时区，
# 不写这行会按 UTC 跑，时段类配置会整体错位
TZ=Asia/Shanghai
EOF
chmod 600 "$ENV_FILE"
# 内容实质未变（仅时间戳不同）→ 还原旧文件，避免旧进程运行中读到半写的 .env
if [ -n "$ENV_BACKUP" ] && [ "$(env_body "$ENV_BACKUP")" = "$(env_body "$ENV_FILE")" ]; then
  cp "$ENV_BACKUP" "$ENV_FILE"
  chmod 600 "$ENV_FILE"
fi

log "写入 systemd 服务"
cat > "/etc/systemd/system/${SERVICE}.service" <<EOF
[Unit]
Description=LLM Relay - 本地大模型中转服务
After=network-online.target postgresql.service
Wants=network-online.target
Requires=postgresql.service

[Service]
# Type=notify 是「无感更新」的前提，不是可选项：
# 更新时老进程会把监听套接字交给新进程，然后用 MAINPID= 把主进程身份
# 交给它，再自己退出。单元必须是 notify 类型，systemd 才认这条交接；
# 否则老进程一退，默认的 KillMode=control-group 会把新进程一起清掉。
# 进程在监听开始后上报 READY=1，所以启动判定也比 simple 更准。
Type=notify
NotifyAccess=main
WorkingDirectory=${INSTALL_DIR}
# 配置以环境变量注入，.env 里可能含数据库密码，因此不让 systemd 读取整个文件，
# 而是由 EnvironmentFile 解析后逐条传入（systemd 原生支持这种写法）
EnvironmentFile=${ENV_FILE}
ExecStart=${INSTALL_DIR}/llm-relay
Restart=always
RestartSec=3
# 日志进 journald，用 journalctl -u llm-relay 查看
StandardOutput=journal
StandardError=journal
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=full
ProtectHome=true

[Install]
WantedBy=multi-user.target
EOF
# 单元内容实质未变（去掉 daemon-reload 后时间戳无关）→ 还原旧文件
if [ -n "$UNIT_BACKUP" ] && cmp -s "$UNIT_BACKUP" "/etc/systemd/system/${SERVICE}.service"; then
  cp "$UNIT_BACKUP" "/etc/systemd/system/${SERVICE}.service"
fi

systemctl daemon-reload
systemctl enable "$SERVICE" >/dev/null 2>&1 || true

# ---------------- 重启服务（优先无感升级） --------------------------------
# 条件全部满足才发 SIGUSR2 触发无感交接，否则回退 systemctl restart：
#   · 旧进程在运行、声明支持无感交接（hot_restart=true，旧版本没有这个字段）；
#   · 单元文件与 .env 的实质内容都没变（改配置必须硬重启才会重新加载）。
CAN_HOT_UPGRADE=0
if [ -n "$OLD_MAIN_PID" ] && [ "$OLD_MAIN_PID" != "0" ] \
   && [ "$OLD_UNIT_TYPE" = "notify" ] && [ "$HOT_CAPABLE" = "1" ] \
   && [ -n "$BEFORE_UPTIME" ] \
   && [ "$OLD_UNIT_CONTENT" = "$(cat "/etc/systemd/system/${SERVICE}.service" 2>/dev/null || true)" ] \
   && [ "$OLD_ENV_BODY" = "$(env_body "$ENV_FILE")" ]; then
  CAN_HOT_UPGRADE=1
fi

HOT_DONE=0
if [ "$CAN_HOT_UPGRADE" = "1" ]; then
  log "无感升级：通知运行中的进程交接监听套接字（服务不中断）"
  if kill -USR2 "$OLD_MAIN_PID" 2>/dev/null; then
    # 等新进程接手：探到 uptime 比升级前小（新进程刚启动）。
    # 交接失败时老进程会退回退出、由 systemd 拉起新版本（uptime 同样变小）；
    # 超时则回退硬重启，保证升级落地。
    for _ in $(seq 1 60); do
      H="$(curl -fsS -m 2 "http://127.0.0.1:${PORT}/healthz" 2>/dev/null || true)"
      UP="$(printf '%s' "$H" | sed -nE 's/.*"uptime_ms"[[:space:]]*:[[:space:]]*([0-9]+).*/\1/p')"
      if [ -n "$UP" ] && [ "$UP" -lt "$BEFORE_UPTIME" ]; then
        HOT_DONE=1
        break
      fi
      sleep 0.5
    done
  fi
fi
if [ "$HOT_DONE" = "1" ]; then
  ok "无感升级已生效：新进程已接手，老进程在后台排空在途请求"
else
  [ "$CAN_HOT_UPGRADE" = "1" ] && warn "无感升级未在预期时间内完成，回退为重启服务"
  systemctl restart "$SERVICE"
fi

log "等待健康检查"
OK=0
for _ in $(seq 1 40); do
  if curl -fsS -m 3 "http://127.0.0.1:${PORT}/healthz" >/dev/null 2>&1; then OK=1; break; fi
  sleep 1
done

echo
if [ "$OK" = "1" ]; then
  printf "\033[32m部署完成（llm-relay ${VERSION} linux/${GOARCH}）\033[0m\n"
  echo "  管理后台: http://localhost:${PORT}"
  echo "  监听地址: ${BIND_ADDR}:${PORT}"
  echo "  配置文件: ${ENV_FILE}"
  echo "  引导密钥: ${RELAY_ADMIN_KEY}"
  echo "            （首次登录用；登录后向导会让你二选一：动态码 2FA 或自定义密钥，"
  echo "              选定后这把引导密钥即失效）"
  [ "$ADMIN_KEY_GENERATED" = "no" ] || echo "            （本次新生成，请妥善保存到首次登录完成后）"
  echo
  echo "  查看日志: journalctl -u ${SERVICE} -f"
  echo "  重启服务: systemctl restart ${SERVICE}"
  echo "  停止服务: systemctl stop ${SERVICE}"
  echo "  一键更新: 管理台「设置 → 版本与更新」里点一下即可（二进制自替换）"
  if [ "${BIND_ADDR}" != "127.0.0.1" ] && [ "${BIND_ADDR}" != "localhost" ]; then
    echo
    warn "当前绑定在 ${BIND_ADDR}。请在部署完成后尽快打开管理台完成初始化 ——
      在完成之前，引导密钥是管理台唯一的门槛。"
  fi
else
  systemctl status "$SERVICE" --no-pager -l | head -20 || true
  die "健康检查未通过，请查看上面的日志"
fi
