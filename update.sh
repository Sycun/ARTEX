#!/usr/bin/env bash
# ARTEX 更新脚本：① 企业版 Docker 更新（校验摘要、自动迁移旧容器密钥并重建）  ② 本地编译更新
set -euo pipefail
cd "$(cd "$(dirname "$0")" && pwd)"

info(){ printf '\033[36m[*]\033[0m %s\n' "$*"; }
ok(){   printf '\033[32m[+]\033[0m %s\n' "$*"; }
warn(){ printf '\033[33m[!]\033[0m %s\n' "$*"; }
die(){  printf '\033[31m[x]\033[0m %s\n' "$*" >&2; exit 1; }
ask(){  local p="$1" d="${2:-}" a; read -rp "$p${d:+ [$d]}: " a; echo "${a:-$d}"; }

set_env_val(){
  local file="$1" key="$2" val="$3" tmp="${1}.tmp.$$"
  awk -v k="$key" -v v="$val" '
    BEGIN { done = 0 }
    index($0, k "=") == 1 { print k "=" v; done = 1; next }
    { print }
    END { if (!done) print k "=" v }
  ' "$file" > "$tmp"
  mv "$tmp" "$file"
}

# ── 可选：同步仓库到最新代码（compose/脚本/本地编译源码都靠它更新）───────
sync_repo(){
  [ -d .git ] && command -v git >/dev/null 2>&1 || { warn "非 git 工作副本，跳过 git pull"; return; }
  [ "$(ask '拉取最新代码 (git pull --ff-only)? (y/n)' y)" = y ] || return 0
  local previous
  previous=$(git rev-parse HEAD)
  if ! git pull --ff-only; then
    warn "git pull 未能快进（本地有改动或分支分叉）——请手动处理后重试，本次沿用当前代码"
  elif ! git diff --quiet "$previous" HEAD -- update.sh scripts/enterprise-compose.sh; then
    exec bash ./update.sh "--after-sync=$1"
  fi
}

# ── ① 企业版 Docker 更新 ─────────────────────────
update_docker(){
  command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1 \
    || die "未检测到 docker / docker compose，请先用 ./install.sh 安装部署"
  [[ -f .env || -n "${COMPOSE_ENV_FILES:-}" ]] || die "未找到 .env，请先运行 ./install.sh 完成首次部署"

  if [ -z "${COMPOSE_ENV_FILES:-}" ] && [ -f .env ] && [ -t 0 ]; then
    local next_digest
    next_digest="$(ask '目标企业镜像 64 位 SHA-256 摘要（回车沿用 .env 当前值）' '')"
    if [ -n "$next_digest" ]; then
      next_digest="${next_digest#sha256:}"
      set_env_val .env ARTEX_ENTERPRISE_DIGEST "$next_digest"
      ok "已更新 .env 中的 ARTEX_ENTERPRISE_DIGEST"
    fi
  fi

  source ./scripts/enterprise-compose.sh
  validate_enterprise_compose
  migrate_legacy_container_state
  umask 077
  mkdir -p -m 700 ./keys ./restricted
  info "企业镜像将使用配置中的 SHA-256 摘要"

  # 只动 artex：postgres 是固定的 16-alpine，不需要跟着升级。
  info "拉取新镜像（仅 artex）…"
  docker compose pull artex
  info "重建并启动（artex 重启时自动迁移 schema）…"
  docker compose up -d artex
  ok "更新完成 → http://localhost:8787"
  info "查看日志：docker compose logs -f artex"
  info "清理旧镜像（可选）：docker image prune -f"
}

# ── ② 本地编译更新 ──────────────────────────────
update_local(){
  command -v go >/dev/null 2>&1 || die "未检测到 Go（>=1.26）：https://go.dev/dl/"
  [ -f config.json ] || warn "未找到 config.json——若首次部署请改用 ./install.sh"
  ok "Go: $(go version)"

  if command -v npm >/dev/null 2>&1; then
    info "重建前端静态产物…"
    ( cd web && npm ci && npm run build:static )
    rm -rf server/webui/dist && cp -r web/out server/webui/dist
    info "重新编译内嵌单二进制…"
    CGO_ENABLED=0 go build -tags embedui -trimpath -o artex ./cmd/artex
  else
    warn "未检测到 npm：编译**不内嵌前端**的后端（前端需另跑 npm run dev）"
    CGO_ENABLED=0 go build -o artex ./cmd/artex
  fi
  ok "编译完成 → ./artex"
  warn "请重启正在运行的 artex 进程以生效（重启时会自动迁移 schema）"
}

case "${1:-}" in
  --after-sync=docker) update_docker; exit ;;
  --after-sync=local) update_local; exit ;;
esac

echo "=============================="
echo "  ARTEX 更新"
echo "  1) 企业版 Docker 更新（固定摘要及正式 OIDC）"
echo "  2) 本地更新（go 重新编译）"
echo "=============================="
case "$(ask '选择' 1)" in
  1) sync_repo docker; update_docker ;;
  2) sync_repo local; update_local ;;
  *) die "无效选择" ;;
esac
