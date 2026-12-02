#!/usr/bin/env bash
# ============================================================================
# aegis-dns 一键安装脚本
#
#   从 GitHub Releases 下载两个二进制 → 装到 /opt/aegis → 生成配置
#   → 注册 systemd → 处理 53 端口占用 → 放行防火墙 → 启动并自检
#
# 用法：
#   sudo bash install.sh --domain example.com --cert /path/cert.pem --key /path/cert.key
#   sudo bash install.sh --domain example.com --cert ... --key ... --version v1.0.0
#
# 参数：
#   --domain   主域名（必填）。用户子域名由此派生。
#   --cert     TLS 证书路径（含证书链）。不给则跳过 DoT/DoH。
#   --key      TLS 私钥路径。
#   --repo     GitHub 仓库，默认 50521136/aegis-dns
#   --version  版本 tag，默认 latest
#   --dir      安装目录，默认 /opt/aegis
#   --admin    管理员用户名，默认 admin
#   --from-dir 离线安装：从本地目录读取 aegis-*-<版本>-<平台>.tar.gz
#              （或裸二进制 aegis-dnsd / aegis-apid），不访问 GitHub。
#              国内服务器拉不动 GitHub 时用这个：先在能访问的机器上
#              `gh release download <tag>` 再 scp 过来。
#   --no-ufw   不自动改防火墙
# ============================================================================
set -euo pipefail

REPO="50521136/aegis-dns"
VERSION="latest"
INSTALL_DIR="/opt/aegis"
DOMAIN=""
CERT=""
KEY=""
ADMIN_USER="admin"
CONFIGURE_UFW=1
FROM_DIR=""
SYSTEMD_UNIT_DIR="${SYSTEMD_UNIT_DIR:-/etc/systemd/system}"

RED=$'\033[31m'; GREEN=$'\033[32m'; YELLOW=$'\033[33m'; BLUE=$'\033[34m'; DIM=$'\033[2m'; NC=$'\033[0m'
info()  { echo "${BLUE}[*]${NC} $*"; }
ok()    { echo "${GREEN}[✓]${NC} $*"; }
warn()  { echo "${YELLOW}[!]${NC} $*"; }
err()   { echo "${RED}[✗]${NC} $*" >&2; }
die()   { err "$*"; exit 1; }

while [[ $# -gt 0 ]]; do
  case "$1" in
    --domain)  DOMAIN="$2"; shift 2 ;;
    --cert)    CERT="$2"; shift 2 ;;
    --key)     KEY="$2"; shift 2 ;;
    --repo)    REPO="$2"; shift 2 ;;
    --version) VERSION="$2"; shift 2 ;;
    --dir)     INSTALL_DIR="$2"; shift 2 ;;
    --admin)   ADMIN_USER="$2"; shift 2 ;;
    --from-dir) FROM_DIR="$2"; shift 2 ;;
    --no-ufw)  CONFIGURE_UFW=0; shift ;;
    -h|--help) sed -n '2,25p' "$0"; exit 0 ;;
    *) die "未知参数: $1（用 --help 查看用法）" ;;
  esac
done

[[ $EUID -eq 0 ]] || die "请用 root 运行（需要绑定 53/853/443 与写 systemd 单元）"
[[ -n "$DOMAIN" ]] || die "必须指定 --domain（例如 --domain example.com）"

# --- 脚本自身所在目录 ---
#
# 必须在任何 cd 之前算出来。脚本中段会 `cd "$INSTALL_DIR"`，如果等到那时再算，
# `dirname "${BASH_SOURCE[0]}"` 里的相对路径 "install.sh" 会被解析成 "."，
# 也就是安装目录本身 —— 于是「把脚本目录下的 selfcheck.sh 拷到安装目录」变成
# 「把 /opt/aegis/selfcheck.sh 拷到 /opt/aegis/selfcheck.sh」，install 报
# "are the same file" 并以非 0 退出，配合 set -e 直接把脚本掐断在
# systemd 注册与启动服务之前。
#
# 只在交互式 `bash install.sh` 时触发；`bash /abs/path/install.sh` 因为
# BASH_SOURCE 是绝对路径，看起来一切正常 —— 所以这个坑很难在测试中发现。
SCRIPT_DIR=""
if [[ -n "${BASH_SOURCE[0]:-}" ]]; then
  SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" 2>/dev/null && pwd) || SCRIPT_DIR=""
fi

# --- 架构识别 ---
ARCH=$(uname -m)
case "$ARCH" in
  x86_64|amd64) GOARCH=amd64 ;;
  aarch64|arm64) GOARCH=arm64 ;;
  *) die "不支持的架构: $ARCH" ;;
esac
PLATFORM="linux-${GOARCH}"
info "平台: ${PLATFORM}"

# --- 依赖检查 ---
for cmd in curl tar; do
  command -v "$cmd" >/dev/null 2>&1 || die "缺少命令: $cmd"
done

# --- 解析版本 ---
if [[ -n "$FROM_DIR" && "$VERSION" == "latest" ]]; then
  # 离线模式不查 GitHub：从目录里的压缩包名反推版本。
  [[ -d "$FROM_DIR" ]] || die "离线目录不存在: ${FROM_DIR}"
  VERSION=$(ls "$FROM_DIR" 2>/dev/null | sed -n 's/^aegis-dnsd-\([0-9][^-]*\)-.*\.tar\.gz$/\1/p' | head -1)
  [[ -n "$VERSION" ]] || die "无法从 ${FROM_DIR} 推断版本，请显式指定 --version"
  VERSION="v${VERSION}"
  info "离线模式：从目录名推断版本 ${VERSION}"
elif [[ "$VERSION" == "latest" ]]; then
  info "查询最新版本..."
  VERSION=$(curl -fsSL --max-time 20 "https://api.github.com/repos/${REPO}/releases/latest" \
    | grep -o '"tag_name": *"[^"]*"' | head -1 | sed 's/.*"\(v[^"]*\)"/\1/') || true
  [[ -n "$VERSION" ]] || die "无法获取最新版本，请显式指定 --version v1.0.0"
fi
VER_NUM="${VERSION#v}"
info "安装版本: ${VERSION}"

# --- 目录 ---
mkdir -p "$INSTALL_DIR/data/runtime" "$INSTALL_DIR/data/certs"
cd "$INSTALL_DIR"

# --- 下载（带重试：GitHub 下载在国内网络下经常间歇性失败）---
download() {
  local name="$1" url="$2" out="$3"
  for i in 1 2 3 4 5; do
    if curl -fsSL --max-time 300 -o "$out" "$url"; then
      return 0
    fi
    warn "下载 $name 第 $i 次失败，重试..."
    sleep 3
  done
  return 1
}

BASE="https://github.com/${REPO}/releases/download/${VERSION}"
WORK=$(mktemp -d "${TMPDIR:-/tmp}/aegis-install-XXXXXX")
IS_UPGRADE=0
DEPLOYMENT_STARTED=0
SERVICES_STOPPED=0
UNIT_FILES_TOUCHED=0
RESOLVED_FILES_TOUCHED=0
declare -A BIN_SRC ARCHIVE_PATH BACKUP_EXISTS BACKUP_FILE SERVICE_WAS_ACTIVE SERVICE_WAS_ENABLED
declare -a BACKUP_PATHS=()

backup_path() {
  local path="$1" backup="${WORK}/backup-${#BACKUP_PATHS[@]}"
  [[ -n "${BACKUP_EXISTS[$path]+present}" ]] && return 0
  BACKUP_PATHS+=("$path")
  if [[ -e "$path" || -L "$path" ]]; then
    cp -a -- "$path" "$backup" || die "备份 ${path} 失败"
    BACKUP_EXISTS[$path]=1
    BACKUP_FILE[$path]="$backup"
  else
    BACKUP_EXISTS[$path]=0
  fi
}

cleanup_install() {
  local status=$? restore_ok=1 path restore comp
  trap - EXIT
  if (( status != 0 && DEPLOYMENT_STARTED )) && command -v systemctl >/dev/null 2>&1; then
    # A failed restart can partially start units, including on a fresh install.
    systemctl stop aegis-dnsd aegis-apid >/dev/null 2>&1 || true
  fi
  if (( status != 0 && DEPLOYMENT_STARTED )); then
    for path in "${BACKUP_PATHS[@]}"; do
      restore="${path}.aegis-restore.$$"
      if [[ "${BACKUP_EXISTS[$path]}" == 1 ]]; then
        if cp -a -- "${BACKUP_FILE[$path]}" "$restore" && mv -f -- "$restore" "$path"; then
          :
        else
          restore_ok=0
          err "恢复旧文件失败：${path}"
        fi
      elif ! rm -f -- "$path"; then
        restore_ok=0
        err "清理本次新建文件失败：${path}"
      fi
      rm -f -- "$restore"
    done
    for comp in dnsd apid; do
      rm -f -- "${INSTALL_DIR}/.aegis-${comp}.new.$$"
    done
    if (( UNIT_FILES_TOUCHED )); then
      systemctl daemon-reload || restore_ok=0
    fi
    if (( RESOLVED_FILES_TOUCHED )); then
      systemctl restart systemd-resolved || restore_ok=0
    fi
    if command -v systemctl >/dev/null 2>&1; then
      if (( IS_UPGRADE )); then
        for comp in dnsd apid; do
          if [[ "${SERVICE_WAS_ENABLED[$comp]:-0}" == 1 ]]; then
            systemctl enable "aegis-${comp}" >/dev/null 2>&1 || restore_ok=0
          else
            systemctl disable "aegis-${comp}" >/dev/null 2>&1 || restore_ok=0
          fi
        done
      else
        # A failed first install must not leave enablement links behind.
        systemctl disable aegis-dnsd aegis-apid >/dev/null 2>&1 || true
      fi
    fi
  fi
  rm -rf -- "$WORK"
  if (( status != 0 && IS_UPGRADE && restore_ok )); then
    for comp in dnsd apid; do
      if [[ "${SERVICE_WAS_ACTIVE[$comp]:-0}" == 1 ]]; then
        systemctl start "aegis-${comp}" >/dev/null 2>&1 || true
      fi
    done
  elif (( status != 0 && IS_UPGRADE && !restore_ok )); then
    err "旧文件未能全部恢复，未自动启动服务"
  fi
  exit "$status"
}
trap cleanup_install EXIT

verify_release_asset() {
  local asset="$1" archive="$2" count=0 want="" want_size=""
  local line hash filename size got actual_size
  local -a fields

  while IFS= read -r line || [[ -n "$line" ]]; do
    read -r -a fields <<<"$line"
    ((${#fields[@]} >= 2)) || continue
    hash="${fields[0]}"
    size=""
    if ((${#fields[@]} == 2)); then
      filename="${fields[1]}"
    elif ((${#fields[@]} == 3)); then
      if [[ "${fields[1]##*/}" == "$asset" ]]; then
        filename="${fields[1]}"
        size="${fields[2]}"
      else
        size="${fields[1]}"
        filename="${fields[2]}"
      fi
    else
      continue
    fi
    filename="${filename#\*}"
    filename="${filename##*/}"
    [[ "$filename" == "$asset" ]] || continue

    count=$((count + 1))
    [[ "$hash" =~ ^[[:xdigit:]]{64}$ ]] || die "checksums.txt 中 ${asset} 的 SHA-256 格式无效"
    if [[ -n "$size" ]]; then
      [[ "$size" =~ ^[0-9]+$ ]] || die "checksums.txt 中 ${asset} 的文件大小格式无效"
      want_size="$size"
    fi
    want="${hash,,}"
  done <"${WORK}/checksums.txt"

  [[ $count -eq 1 ]] || die "checksums.txt 中缺少 ${asset} 的唯一有效记录"
  if [[ -n "$want_size" ]]; then
    actual_size=$(wc -c <"$archive" | tr -d '[:space:]')
    [[ "$actual_size" == "$want_size" ]] || die "${asset} 文件大小不匹配：期望 ${want_size} 字节，实际 ${actual_size} 字节"
  fi
  got=$(sha256sum "$archive" | awk '{print $1}')
  [[ "${want}" == "${got,,}" ]] || die "${asset} SHA-256 校验不匹配，已中止安装"
  ok "${asset} 的大小与 SHA-256 校验通过"
}

# Release checksum 必须在解压或执行任何下载二进制之前取得。
if [[ -z "$FROM_DIR" ]]; then
  info "先下载 Release 校验清单"
  download checksums.txt "${BASE}/checksums.txt" "${WORK}/checksums.txt" \
    || die "下载 checksums.txt 失败，已中止安装"
else
  info "离线模式：--from-dir 内容作为本地信任输入，不下载或要求官方 Release 校验清单"
fi

# 下载 / 复制所有输入，之后先完整验证，再解压。
for comp in dnsd apid; do
  asset="aegis-${comp}-${VER_NUM}-${PLATFORM}.tar.gz"
  if [[ -n "$FROM_DIR" ]]; then
    if [[ -f "${FROM_DIR}/${asset}" ]]; then
      cp -f "${FROM_DIR}/${asset}" "${WORK}/${asset}" || die "复制 ${asset} 失败"
      ARCHIVE_PATH[$comp]="${WORK}/${asset}"
      info "使用本地压缩包 ${asset}（本地信任输入）"
    elif [[ -f "${FROM_DIR}/aegis-${comp}" ]]; then
      BIN_SRC[$comp]="${FROM_DIR}/aegis-${comp}"
      info "使用本地二进制 ${FROM_DIR}/aegis-${comp}（本地信任输入）"
    else
      die "在 ${FROM_DIR} 里找不到 ${asset}，也找不到裸二进制 aegis-${comp}"
    fi
  else
    info "下载 ${asset}"
    download "$asset" "${BASE}/${asset}" "${WORK}/${asset}" || die "下载 ${asset} 失败"
    ARCHIVE_PATH[$comp]="${WORK}/${asset}"
  fi
done

if [[ -z "$FROM_DIR" ]]; then
  for comp in dnsd apid; do
    asset="aegis-${comp}-${VER_NUM}-${PLATFORM}.tar.gz"
    verify_release_asset "$asset" "${ARCHIVE_PATH[$comp]}"
  done
fi

for comp in dnsd apid; do
  [[ -n "${ARCHIVE_PATH[$comp]:-}" ]] || continue
  asset="aegis-${comp}-${VER_NUM}-${PLATFORM}.tar.gz"
  mkdir -p "${WORK}/${comp}"
  tar xzf "${ARCHIVE_PATH[$comp]}" -C "${WORK}/${comp}" || die "解压 ${asset} 失败"
  found=$(find "${WORK}/${comp}" -type f -name "aegis-${comp}" -print -quit)
  [[ -n "$found" ]] || die "压缩包 ${asset} 里没有找到 aegis-${comp}"
  BIN_SRC[$comp]="$found"
done

# --- 所有输入已验证并解压；先备份所有稍后可能修改的文件 ---
[[ -f "${INSTALL_DIR}/aegis-dnsd" ]] && IS_UPGRADE=1
for comp in dnsd apid; do
  backup_path "${INSTALL_DIR}/aegis-${comp}"
done
backup_path "${INSTALL_DIR}/.env"
backup_path "${INSTALL_DIR}/config.yaml"
for f in selfcheck.sh dnsprobe.py verify-deployed.sh; do
  backup_path "${INSTALL_DIR}/${f}"
done
if [[ -n "$CERT" && -n "$KEY" ]]; then
  backup_path "${INSTALL_DIR}/data/certs/fullchain.pem"
  backup_path "${INSTALL_DIR}/data/certs/privkey.pem"
fi
if command -v systemctl >/dev/null 2>&1; then
  backup_path "${SYSTEMD_UNIT_DIR}/aegis-dnsd.service"
  backup_path "${SYSTEMD_UNIT_DIR}/aegis-apid.service"
fi
DEPLOYMENT_STARTED=1

if (( IS_UPGRADE )); then
  if command -v systemctl >/dev/null 2>&1; then
    for comp in dnsd apid; do
      SERVICE_WAS_ACTIVE[$comp]=0
      SERVICE_WAS_ENABLED[$comp]=0
      systemctl is-active --quiet "aegis-${comp}" && SERVICE_WAS_ACTIVE[$comp]=1 || true
      systemctl is-enabled --quiet "aegis-${comp}" && SERVICE_WAS_ENABLED[$comp]=1 || true
    done
    info "检测到已有安装，停止服务以便替换二进制"
    # 标记在 stop 前：systemctl 失败时也可能已经停止其中一个服务。
    SERVICES_STOPPED=1
    systemctl stop aegis-dnsd aegis-apid 2>/dev/null || die "停止现有服务失败，未替换二进制"
    ok "服务已停止（升级模式）"
  fi
fi

for comp in dnsd apid; do
  dest="${INSTALL_DIR}/aegis-${comp}"
  stage="${INSTALL_DIR}/.aegis-${comp}.new.$$"
  install -m755 "${BIN_SRC[$comp]}" "$stage" || die "暂存 aegis-${comp} 失败"
  mv -f -- "$stage" "$dest" || die "原子替换 aegis-${comp} 失败"
  ok "aegis-${comp} 已安装（$("${dest}" -version 2>&1 | head -1)）"
done

# --- 证书 ---
if [[ -n "$CERT" && -n "$KEY" ]]; then
  [[ -f "$CERT" ]] || die "证书文件不存在: $CERT"
  [[ -f "$KEY" ]]  || die "私钥文件不存在: $KEY"
  cp -f "$CERT" "$INSTALL_DIR/data/certs/fullchain.pem"
  cp -f "$KEY"  "$INSTALL_DIR/data/certs/privkey.pem"
  chmod 600 "$INSTALL_DIR/data/certs/privkey.pem"
  CERT_PATH="$INSTALL_DIR/data/certs/fullchain.pem"
  KEY_PATH="$INSTALL_DIR/data/certs/privkey.pem"
  ok "证书已安装"
  # 顺带校验一下证书是否覆盖 *.domain
  if command -v openssl >/dev/null 2>&1; then
    sans=$(openssl x509 -in "$CERT_PATH" -noout -ext subjectAltName 2>/dev/null | tr -d ' ' || true)
    if echo "$sans" | grep -q "DNS:\*\.${DOMAIN}"; then
      ok "证书包含通配域名 *.${DOMAIN}"
    else
      warn "证书里没看到 *.${DOMAIN}，DoT/DoH 的子域名可能校验失败"
      warn "实际 SAN: ${sans:-（读取失败）}"
    fi
  fi
else
  CERT_PATH=""
  KEY_PATH=""
  warn "未提供证书：DoT 与 DoH 将不可用，只提供 UDP/TCP DNS"
fi

# --- 生成密钥与密码 ---
#
# 升级时必须复用已有的 .env。无条件重写会：
#   1. 换掉 JWT_SECRET —— 所有已登录用户的会话立刻失效；
#   2. 重置 ADMIN_PASSWORD —— 管理员自己改过的密码被悄悄换掉，
#      而且新密码只在安装输出里出现一次，人很容易就此被挡在面板外。
# 所以「已存在就沿用」是硬要求，不是优化。
ENV_FILE="${INSTALL_DIR}/.env"
JWT_SECRET=""
ADMIN_PASSWORD=""
if [[ -f "$ENV_FILE" ]]; then
  JWT_SECRET=$(grep -E '^JWT_SECRET=' "$ENV_FILE" | head -1 | cut -d= -f2- || true)
  ADMIN_PASSWORD=$(grep -E '^ADMIN_PASSWORD=' "$ENV_FILE" | head -1 | cut -d= -f2- || true)
fi
if [[ -n "$JWT_SECRET" && -n "$ADMIN_PASSWORD" ]]; then
  ok ".env 已存在，沿用原有 JWT 密钥与管理员密码（未重置）"
else
  [[ -n "$JWT_SECRET" ]] || JWT_SECRET=$("${INSTALL_DIR}/aegis-apid" -gen-secret)
  [[ -n "$ADMIN_PASSWORD" ]] || ADMIN_PASSWORD=$(head -c 18 /dev/urandom | base64 | tr -d '/+=' | head -c 20)
fi
UPSTREAM_LINE='  - "223.5.5.5"
  - "119.29.29.29"
  - "1.1.1.1"'

# --- .env ---
umask 077
cat > "$ENV_FILE" <<EOF
# 由 install.sh 生成于 $(date -Iseconds)
# 修改后执行 systemctl restart aegis-apid 生效。
JWT_SECRET=${JWT_SECRET}
ADMIN_PASSWORD=${ADMIN_PASSWORD}
EOF
chmod 600 "$ENV_FILE"
ok ".env 已写入 ${ENV_FILE}"

# --- config.yaml ---
if [[ -f "${INSTALL_DIR}/config.yaml" ]]; then
  cp -a "${INSTALL_DIR}/config.yaml" "${INSTALL_DIR}/config.yaml.bak-$(date +%Y%m%d-%H%M%S)"
  warn "已存在的 config.yaml 已备份，本次不覆盖（如需重建请先删除）"
else
  cat > "${INSTALL_DIR}/config.yaml" <<EOF
# 由 install.sh 生成于 $(date -Iseconds)
domain: "${DOMAIN}"
data_dir: "./data"

dns:
  listen_udp: ":53"
  listen_tcp: ":53"
  listen_dot: ":853"
  listen_doh: ":443"
  listen_doh_plain: ""
  cert_file: "${CERT_PATH}"
  key_file: "${KEY_PATH}"
  dev_tls: false
  acme:
    enabled: false
    provider: cloudflare
    token_env: CF_API_TOKEN
    email: ""
    directory: ""
  query_log_ring: 1000

api:
  listen: ":8080"
  # 443 被 dnsd 的 DoH 占用，面板走独立端口。
  tls_listen: ":8443"
  cert_file: ""
  key_file: ""
  jwt_secret: "\${JWT_SECRET}"
  admin:
    username: "${ADMIN_USER}"
    password: "\${ADMIN_PASSWORD}"
    email: ""
  trusted_proxies: []
  cors_origins: []

upstreams:
${UPSTREAM_LINE}

update:
  repo: "${REPO}"
  channel: "stable"

log:
  level: "info"
  format: "text"
EOF
  ok "config.yaml 已生成"
fi

# --- 处理 53 端口占用（文档风险 R2，这是最常见的启动失败原因）---
if command -v systemctl >/dev/null 2>&1; then
  if ss -lntu 2>/dev/null | awk '{print $5}' | grep -qE '127\.0\.0\.53:53$'; then
    warn "systemd-resolved 的 stub listener 正在占用 127.0.0.53:53，正在释放..."

    # 关键：必须写进主配置文件 /etc/systemd/resolved.conf。
    #
    # 在 /etc/systemd/resolved.conf.d/ 下放 drop-in 是更「标准」的做法，
    # `systemd-analyze cat-config` 也能看到它被合并进去了，但实测在
    # Ubuntu 22.04 的 systemd 249 上 **resolved 不会采纳 drop-in 里的
    # DNSStubListener**，重启后 53 端口照样被占。
    # 表现为 dnsd 启动日志里 "listen udp :53: bind: address already in use"，
    # 而 DoT/DoH 却正常 —— 很容易误判成端口检查脚本的假阳性。
    #
    # 同一文件内后出现的同名键会覆盖先出现的，所以在文件末尾追加一个
    # 只含该键的 [Resolve] 段即可，不必改写原有内容。
    backup_path /etc/systemd/resolved.conf
    backup_path /etc/systemd/resolved.conf.d/99-aegis.conf
    backup_path /etc/resolv.conf
    RESOLVED_FILES_TOUCHED=1
    cp -a /etc/systemd/resolved.conf "/etc/systemd/resolved.conf.bak-$(date +%Y%m%d-%H%M%S)"
    if ! grep -qE '^[[:space:]]*DNSStubListener[[:space:]]*=' /etc/systemd/resolved.conf; then
      printf '\n# 由 aegis-dns 安装脚本追加：把 53 端口让给 dnsd\n[Resolve]\nDNSStubListener=no\n' \
        >> /etc/systemd/resolved.conf
    else
      sed -i -E 's/^[[:space:]]*DNSStubListener[[:space:]]*=.*/DNSStubListener=no/' /etc/systemd/resolved.conf
    fi
    # 同时放一份 drop-in：对将来会采纳它的 systemd 版本算是双保险。
    mkdir -p /etc/systemd/resolved.conf.d
    printf '[Resolve]\nDNSStubListener=no\n' > /etc/systemd/resolved.conf.d/99-aegis.conf
    chmod 644 /etc/systemd/resolved.conf.d/99-aegis.conf

    systemctl restart systemd-resolved || true
    sleep 2

    if ss -lntu 2>/dev/null | awk '{print $5}' | grep -qE '127\.0\.0\.53:53$'; then
      warn "53 端口仍被 systemd-resolved 占用，改为完全停用它"
      # 兜底：彻底停用。注意此时 /etc/resolv.conf 会失效，
      # 必须立刻写一份静态的，否则这台机器自己就解析不了域名了。
      systemctl disable --now systemd-resolved >/dev/null 2>&1 || true
      if [[ -L /etc/resolv.conf || -f /etc/resolv.conf ]]; then
        cp -a /etc/resolv.conf "/etc/resolv.conf.bak-$(date +%Y%m%d-%H%M%S)" 2>/dev/null || true
      fi
      rm -f /etc/resolv.conf
      cat > /etc/resolv.conf <<'RESOLV'
# 由 aegis-dns 安装脚本生成（systemd-resolved 已停用）
# 首选指向本机 dnsd；它没起来时回落到公共 DNS，避免整机失去解析能力。
nameserver 127.0.0.1
nameserver 223.5.5.5
nameserver 119.29.29.29
options timeout:2 attempts:2
RESOLV
      chattr +i /etc/resolv.conf 2>/dev/null || true
      ok "systemd-resolved 已停用，并写入了静态 /etc/resolv.conf"
    else
      ok "已释放 53 端口（改的是 /etc/systemd/resolved.conf，不是 drop-in）"
    fi

    # 确认整机解析没被搞坏
    if getent hosts example.com >/dev/null 2>&1; then
      ok "本机域名解析正常"
    else
      warn "本机域名解析异常，请检查 /etc/resolv.conf"
    fi
  fi
fi

# --- 运维脚本 ---
for f in selfcheck.sh dnsprobe.py verify-deployed.sh; do
  if [[ -n "$SCRIPT_DIR" && -f "${SCRIPT_DIR}/${f}" ]]; then
    # 源与目的相同就跳过：脚本可能就是从安装目录里执行的（见 SCRIPT_DIR 处的说明）。
    if [[ "$(readlink -f "${SCRIPT_DIR}/${f}")" == "$(readlink -f "${INSTALL_DIR}/${f}")" ]]; then
      chmod +x "${INSTALL_DIR}/${f}" 2>/dev/null || true
      continue
    fi
    install -m755 "${SCRIPT_DIR}/${f}" "${INSTALL_DIR}/${f}" || warn "拷贝 ${f} 失败"
  else
    curl -fsSL --max-time 60 -o "${INSTALL_DIR}/${f}" \
      "https://raw.githubusercontent.com/${REPO}/${VERSION}/deploy/${f}" 2>/dev/null \
      && chmod +x "${INSTALL_DIR}/${f}" \
      || warn "未能获取 ${f}（自检脚本），可稍后从仓库 deploy/ 目录手动拷贝"
  fi
done
[[ -x "${INSTALL_DIR}/selfcheck.sh" ]] && ok "自检脚本已就位（bash ${INSTALL_DIR}/selfcheck.sh）"

# --- systemd ---
if command -v systemctl >/dev/null 2>&1; then
  UNIT_FILES_TOUCHED=1
  if [[ -n "$SCRIPT_DIR" && -f "${SCRIPT_DIR}/aegis-dnsd.service" ]]; then
    cp -f "${SCRIPT_DIR}/aegis-dnsd.service" "${SCRIPT_DIR}/aegis-apid.service" "${SYSTEMD_UNIT_DIR}/"
  else
    # 单文件运行（curl | bash）时从仓库取。
    for u in aegis-dnsd aegis-apid; do
      curl -fsSL --max-time 60 -o "${SYSTEMD_UNIT_DIR}/${u}.service" \
        "https://raw.githubusercontent.com/${REPO}/${VERSION}/deploy/${u}.service" \
        || warn "下载 ${u}.service 失败，请手动放置"
    done
  fi
  systemctl daemon-reload
  systemctl enable aegis-dnsd aegis-apid >/dev/null 2>&1 || true
  ok "systemd 单元已注册并设为开机自启"
fi

# --- 防火墙 ---
if [[ $CONFIGURE_UFW -eq 1 ]] && command -v ufw >/dev/null 2>&1 && ufw status 2>/dev/null | grep -q "Status: active"; then
  for p in 53/udp 53/tcp 853/tcp 443/tcp 8443/tcp; do
    ufw allow "$p" >/dev/null 2>&1 || true
  done
  ok "已放行 53/853/443/8443"
  warn "别忘了在云厂商控制台的安全组里也放行同样的端口"
fi

# --- 启动 ---
if command -v systemctl >/dev/null 2>&1; then
  systemctl restart aegis-dnsd aegis-apid
  sleep 2
  for u in aegis-dnsd aegis-apid; do
    if systemctl is-active --quiet "$u"; then
      ok "$u 已启动"
    else
      err "$u 启动失败，日志："
      journalctl -u "$u" -n 25 --no-pager || true
    fi
  done
fi

PUBLIC_IP=$(curl -fsS --max-time 10 https://ifconfig.me 2>/dev/null || echo "<本机公网IP>")

cat <<EOF

${GREEN}============================================================${NC}
${GREEN} 安装完成${NC}
${GREEN}============================================================${NC}

  ${BLUE}管理面板${NC}   https://${DOMAIN}:8443
  ${BLUE}管理员账号${NC} ${ADMIN_USER}
  ${BLUE}管理员密码${NC} ${ADMIN_PASSWORD}
                ${DIM}（同时保存在 ${INSTALL_DIR}/.env，登录后请立即修改）${NC}

  ${BLUE}API 文档${NC}   https://${DOMAIN}:8443/api/v1/docs

  ${BLUE}DoH${NC}        https://<你的client_id>.${DOMAIN}/dns-query
  ${BLUE}DoT${NC}        <你的client_id>.${DOMAIN}:853
  ${BLUE}明文 DNS${NC}   ${PUBLIC_IP}:53（需先把来源 IP 登记到账号下）

  ${DIM}注册后每个账号会拿到自己的 client_id，面板首页会直接给出可用地址。${NC}

  自检：  bash ${INSTALL_DIR}/selfcheck.sh
  日志：  journalctl -u aegis-dnsd -f
          journalctl -u aegis-apid -f

${YELLOW} 提醒：${NC}如果外网解析不通，先检查云厂商安全组是否放行 53/853/443。
${GREEN}============================================================${NC}
EOF
