#!/usr/bin/env bash
# ARTEX 安装脚本：默认企业版 Docker（固定镜像摘要 + 正式 OIDC），保留显式本地源码与显式社区版入口
set -euo pipefail
cd "$(cd "$(dirname "$0")" && pwd)"

info(){ printf '\033[36m[*]\033[0m %s\n' "$*"; }
ok(){   printf '\033[32m[+]\033[0m %s\n' "$*"; }
warn(){ printf '\033[33m[!]\033[0m %s\n' "$*"; }
die(){  printf '\033[31m[x]\033[0m %s\n' "$*" >&2; exit 1; }
ask(){  local p="$1" d="${2:-}" a; read -rp "$p${d:+ [$d]}: " a; echo "${a:-$d}"; }
rand(){ head -c 18 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | head -c 24; }

get_env_val(){
  local file="$1" key="$2"
  [ -f "$file" ] || return 0
  awk -F= -v k="$key" '$1 == k { sub(/^[^=]*=/, "", $0); print $0; exit }' "$file"
}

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

# ── docker 环境检测 / 自动安装 ───────────────────
ensure_docker(){
  if command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
    ok "已检测到 docker 与 docker compose"; return
  fi
  warn "未检测到 docker / docker compose"
  case "$(uname -s)" in
    Linux)
      if [ "$(ask '自动安装 Docker? (y/n)' y)" = y ]; then
        curl -fsSL https://get.docker.com | sh
        sudo usermod -aG docker "$USER" || true
        ok "Docker 安装完成（用户组变更需重新登录后免 sudo）"
      else
        die "请自行安装 docker 后重试"
      fi ;;
    Darwin) die "macOS 请安装 Docker Desktop：https://www.docker.com/products/docker-desktop/" ;;
    *)      die "请自行安装 docker 后重试" ;;
  esac
}

prompt_enterprise_env(){
  local target="$1"
  local pw repo digest origin issuer cid csec key
  pw="$(get_env_val "$target" POSTGRES_PASSWORD)"
  if [ -z "$pw" ] || [ "$pw" = "change-me-please" ]; then
    pw="$(ask 'Postgres 密码（回车随机生成）' "$(rand)")"
    set_env_val "$target" POSTGRES_PASSWORD "$pw"
  fi
  repo="$(get_env_val "$target" ARTEX_ENTERPRISE_REPOSITORY)"
  if [ -z "$repo" ]; then
    repo="$(ask '企业镜像仓库（例如 registry.corp.example/sec/artex）' '')"
    set_env_val "$target" ARTEX_ENTERPRISE_REPOSITORY "$repo"
  fi
  digest="$(get_env_val "$target" ARTEX_ENTERPRISE_DIGEST)"
  if [ -z "$digest" ]; then
    digest="$(ask '企业镜像 64 位 SHA-256 摘要（不含 sha256: 前缀）' '')"
    digest="${digest#sha256:}"
    set_env_val "$target" ARTEX_ENTERPRISE_DIGEST "$digest"
  fi
  origin="$(get_env_val "$target" ARTEX_PUBLIC_ORIGIN)"
  if [ -z "$origin" ]; then
    origin="$(ask '对外访问 HTTPS Origin（例如 https://artex.corp.example）' '')"
    set_env_val "$target" ARTEX_PUBLIC_ORIGIN "$origin"
  fi
  issuer="$(get_env_val "$target" ARTEX_OIDC_ISSUER)"
  if [ -z "$issuer" ]; then
    issuer="$(ask '正式 OIDC Issuer URL（例如 https://sso.corp.example/realms/sec）' '')"
    set_env_val "$target" ARTEX_OIDC_ISSUER "$issuer"
  fi
  cid="$(get_env_val "$target" ARTEX_OIDC_CLIENT_ID)"
  if [ -z "$cid" ]; then
    cid="$(ask 'OIDC Client ID' '')"
    set_env_val "$target" ARTEX_OIDC_CLIENT_ID "$cid"
  fi
  csec="$(get_env_val "$target" ARTEX_OIDC_CLIENT_SECRET)"
  if [ -z "$csec" ]; then
    csec="$(ask 'OIDC Client Secret（公共 PKCE 客户端可留空）' '')"
    set_env_val "$target" ARTEX_OIDC_CLIENT_SECRET "$csec"
  fi
  key="$(get_env_val "$target" ANTHROPIC_API_KEY)"
  if [ -z "$key" ]; then
    key="$(ask 'ANTHROPIC_API_KEY（可留空，后续在 UI 配）' '')"
    set_env_val "$target" ANTHROPIC_API_KEY "$key"
  fi
  set_env_val "$target" ARTEX_ENTERPRISE "1"
}

# ── ① 企业版 Docker（默认） ──────────────────────
install_docker(){
  ensure_docker
  umask 077
  if [ -z "${COMPOSE_ENV_FILES:-}" ]; then
    if [ ! -f .env ]; then
      local staging=".env.init.$$"
      trap 'rm -f "$staging"' RETURN
      cp .env.example "$staging"
      prompt_enterprise_env "$staging"
      mv "$staging" .env
      trap - RETURN
      ok "已生成企业版 .env 配置"
    elif [ -t 0 ]; then
      info "检测到已有 .env，检查必填企业配置项…"
      prompt_enterprise_env .env
    else
      info "沿用已有的 Compose 环境配置"
    fi
  else
    info "沿用已有的 Compose 环境配置"
  fi
  source ./scripts/enterprise-compose.sh
  validate_enterprise_compose
  mkdir -p -m 700 ./keys ./restricted
  info "拉取镜像并启动…"
  docker compose pull
  docker compose up -d
  ok "启动完成 → http://localhost:8787"
  info "首次开通请运行：docker compose exec artex /app/artex bootstrap-admin -subject \"\$ADMIN_OIDC_SUBJECT\" -name \"\$ADMIN_DISPLAY_NAME\""
  info "查看日志：docker compose logs -f artex"
}

# ── ② 本地编译运行 ──────────────────────────────
install_local(){
  echo "数据库安装方式："
  echo "  1) 连接已有 PostgreSQL"
  echo "  2) 用 Docker 起一个 PostgreSQL（需要 docker）"
  case "$(ask '选择' 1)" in
    2)
      ensure_docker
      local pw; pw="$(ask 'Postgres 密码（回车随机）' "$(rand)")"
      docker run -d --name artex-pg -p 127.0.0.1:5432:5432 \
        -e POSTGRES_USER=artex -e POSTGRES_PASSWORD="$pw" -e POSTGRES_DB=artex \
        -v artex-pg:/var/lib/postgresql/data postgres:16-alpine
      DB_HOST=127.0.0.1 DB_PORT=5432 DB_USER=artex DB_PASS="$pw" DB_NAME=artex DB_SSL=disable ;;
    *)
      DB_HOST="$(ask '数据库地址' 127.0.0.1)"
      DB_PORT="$(ask '端口' 5432)"
      DB_USER="$(ask '账号' artex)"
      DB_PASS="$(ask '密码' '')"
      DB_NAME="$(ask '数据库名' artex)"
      DB_SSL="$(ask 'sslmode (disable/require)' disable)" ;;
  esac

  umask 077
  cat > config.json <<JSON
{
  "database": {
    "host": "${DB_HOST}",
    "port": ${DB_PORT},
    "user": "${DB_USER}",
    "password": "${DB_PASS}",
    "dbname": "${DB_NAME}",
    "sslmode": "${DB_SSL}"
  }
}
JSON
  ok "已生成 config.json"

  command -v go >/dev/null 2>&1 || die "未检测到 Go，请先安装 Go（>=1.26）：https://go.dev/dl/"
  ok "Go: $(go version)"

  if command -v npm >/dev/null 2>&1; then
    info "构建前端静态产物…"
    ( cd web && npm ci && npm run build:static )
    rm -rf server/webui/dist && cp -r web/out server/webui/dist
    info "编译内嵌单二进制…"
    CGO_ENABLED=0 go build -tags embedui -trimpath -o artex ./cmd/artex
  else
    warn "未检测到 npm：将编译**不内嵌前端**的后端（前端需另跑 npm run dev）"
    CGO_ENABLED=0 go build -o artex ./cmd/artex
  fi
  ok "编译完成 → ./artex"

  info "启动…（企业生产模式请先配置 ARTEX_ENTERPRISE=1 及 OIDC 环境变量并传入 --require-enterprise-oidc）"
  ./artex
}

# ── ③ 显式社区单机版 Docker ─────────────────────
install_community_docker(){
  ensure_docker
  umask 077
  if [ ! -f .env ]; then
    cp .env.example .env
    set_env_val .env POSTGRES_PASSWORD "$(ask 'Postgres 密码（回车随机生成）' "$(rand)")"
    set_env_val .env ARTEX_ENTERPRISE "0"
    ok "已生成社区单机版 .env"
  fi
  mkdir -p -m 700 ./keys
  COMPOSE_FILE=docker-compose.community.yml docker compose pull
  COMPOSE_FILE=docker-compose.community.yml docker compose up -d
  ok "社区单机版启动完成 → http://localhost:8787"
}

echo "=============================="
echo "  ARTEX 安装"
echo "  1) 企业版 Docker 安装（默认，固定摘要及正式 OIDC）"
echo "  2) 显式使用本地源码编译运行"
echo "  3) 显式使用社区单机版 Docker 安装（docker-compose.community.yml）"
echo "=============================="
case "$(ask '选择' 1)" in
  1) install_docker ;;
  2) install_local ;;
  3) install_community_docker ;;
  *) die "无效选择" ;;
esac
