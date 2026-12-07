# Validate the normalized Compose JSON model, including user overrides, before pulling.
# Never print configuration secrets.
validate_enterprise_compose() {
  (
    set -euo pipefail
    local cfg
    cfg="$(docker compose config --format json)"
    if command -v jq >/dev/null 2>&1; then
      printf '%s' "$cfg" | jq -e '
        (.services.artex // empty) as $svc |
        ($svc.image // "") as $img |
        ($img | capture("^(?<repo>[^@]+)@sha256:(?<hex>[0-9a-f]{64})$") // null) as $pin |
        ($svc.entrypoint // null) as $ep |
        ($svc.command // []) as $cmd |
        ($svc.environment // {}) as $env |
        ($pin != null) and
        (($pin.repo | ascii_downcase | test("(^|/)(ruoji6|baarai)/artex(:[a-z0-9_.-]+)?$")) | not) and
        ($ep == null or $ep == [] or $ep == "/app/start.sh" or $ep == ["/app/start.sh"]) and
        (($cmd | type) == "array" and ($cmd | length) >= 1) and
        ($cmd[0] == "--require-enterprise-oidc" or $cmd[0] == "-require-enterprise-oidc") and
        (([ $cmd[] | select(test("^--?require-enterprise-oidc(=|$)")) ] | length) == 1) and
        (($cmd | index("--")) == null) and
        (($env.ARTEX_ENTERPRISE // "") == "1") and
        ((($env.ARTEX_DEMO_IDP // "") == "") or (($env.ARTEX_DEMO_IDP // "") == "0")) and
        (($env.ARTEX_JWT_KEY_DIR // "") == "/app/keys") and
        (($env.ARTEX_OIDC_CLIENT_ID // "") | test("[^[:space:]]")) and
        ((($env.ARTEX_OIDC_ISSUER // "") | test("^https://[^[:space:]]+")) or
         (($env.ARTEX_OIDC_ISSUER // "") | test("^http://(localhost|127\\.0\\.0\\.1|\\[::1\\])(:[0-9]+)?(/|$)"))) and
        ((($env.ARTEX_PUBLIC_ORIGIN // "") | test("^https://[^[:space:]]+")) or
         (($env.ARTEX_PUBLIC_ORIGIN // "") | test("^http://(localhost|127\\.0\\.0\\.1|\\[::1\\])(:[0-9]+)?(/|$)")))
      ' >/dev/null
    elif command -v python3 >/dev/null 2>&1; then
      python3 -c '
import json, re, sys
doc = json.loads(sys.stdin.read())
svc = (doc.get("services") or {}).get("artex") or {}
img = svc.get("image") or ""
m = re.match(r"^(?P<repo>[^@]+)@sha256:(?P<hex>[0-9a-f]{64})$", img)
if not m or re.search(r"(^|/)(ruoji6|baarai)/artex(:[a-z0-9_.-]+)?$", m.group("repo").lower()):
    sys.exit(1)
ep = svc.get("entrypoint")
if ep not in (None, [], "/app/start.sh", ["/app/start.sh"]):
    sys.exit(1)
cmd = svc.get("command") or []
if not isinstance(cmd, list) or not cmd or cmd[0] not in ("--require-enterprise-oidc", "-require-enterprise-oidc"):
    sys.exit(1)
if "--" in cmd or sum(1 for x in cmd if re.match(r"^--?require-enterprise-oidc(=|$)", str(x))) != 1:
    sys.exit(1)
env = svc.get("environment") or {}
https_or_local = lambda v: bool(re.match(r"^https://\S+", v) or re.match(r"^http://(localhost|127\.0\.0\.1|\[::1\])(:\d+)?(/|$)", v))
if env.get("ARTEX_ENTERPRISE") != "1" or env.get("ARTEX_DEMO_IDP", "") not in ("", "0"):
    sys.exit(1)
if env.get("ARTEX_JWT_KEY_DIR") != "/app/keys" or not str(env.get("ARTEX_OIDC_CLIENT_ID", "")).strip():
    sys.exit(1)
if not https_or_local(str(env.get("ARTEX_OIDC_ISSUER", ""))) or not https_or_local(str(env.get("ARTEX_PUBLIC_ORIGIN", ""))):
    sys.exit(1)
' <<<"$cfg"
    else
      exit 1
    fi
  ) || die "企业安装需要企业镜像的 SHA-256 摘要、HTTPS 访问源及正式 OIDC（并确保本机已安装 jq 或 python3）。请核对 .env 与 Compose 覆盖文件。"
}

# Rescue keys (/app/jwt.key, /app/secret.key) and local restricted blobs (/app/restricted)
# from a pre-R5 container writable layer before `docker compose up -d` recreates the container.
migrate_legacy_container_state() {
  local cid mounts
  cid="$(docker compose ps -aq artex 2>/dev/null | head -n 1 || true)"
  [ -n "$cid" ] || return 0
  mounts="$(docker inspect -f '{{range .Mounts}}{{.Destination}}{{"\n"}}{{end}}' "$cid" 2>/dev/null || true)"

  if ! printf '%s\n' "$mounts" | grep -qx '/app/keys'; then
    local key
    for key in jwt.key secret.key; do
      if [ ! -f "./keys/$key" ] && docker cp "$cid:/app/$key" "./keys.$key.tmp" >/dev/null 2>&1; then
        mkdir -p -m 700 ./keys
        chmod 600 "./keys.$key.tmp"
        mv "./keys.$key.tmp" "./keys/$key"
        ok "已从旧容器迁出 /app/$key → ./keys/$key"
      else
        rm -f "./keys.$key.tmp" 2>/dev/null || true
      fi
    done
    for key in jwt.key secret.key; do
      if [ ! -f "./keys/$key" ] && docker exec "$cid" test -f "/app/$key" >/dev/null 2>&1; then
        die "检测到旧容器内存在未持久化的 /app/$key 且自动导出失败，已中止重建以防密钥丢失"
      fi
    done
  fi

  if ! printf '%s\n' "$mounts" | grep -qx '/app/restricted'; then
    if [ ! -d ./restricted ] || [ -z "$(ls -A ./restricted 2>/dev/null || true)" ]; then
      local tmp_rest="./restricted.migrate.$$"
      rm -rf "$tmp_rest"
      if docker cp "$cid:/app/restricted" "$tmp_rest" >/dev/null 2>&1; then
        mkdir -p -m 700 ./restricted
        cp -a "$tmp_rest/." ./restricted/
        rm -rf "$tmp_rest"
        chmod 700 ./restricted
        ok "已从旧容器迁出 /app/restricted → ./restricted"
      else
        rm -rf "$tmp_rest" 2>/dev/null || true
        if docker exec "$cid" test -d /app/restricted >/dev/null 2>&1; then
          die "检测到旧容器内存在未挂载的 /app/restricted 且自动导出失败，已中止重建以防受限归档丢失"
        fi
      fi
    fi
  fi
}
