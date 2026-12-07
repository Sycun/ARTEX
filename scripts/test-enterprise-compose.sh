#!/usr/bin/env bash
# Validate default install, upgrade, legacy container key rescue, and fail-closed Compose guards.
# Uses the real `docker compose` parser whenever installed, and never runs mutating pull/up.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

export COMPOSE_TEST_DOCKER=""
if command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
  COMPOSE_TEST_DOCKER=$(command -v docker)
fi

export COMPOSE_TEST_CALLS="$tmp/calls"
export LEGACY_CONTAINER_ID=""
export LEGACY_MOUNTS=""
export LEGACY_HAS_SECRET="0"
export LEGACY_CP_FAIL="0"
export LEGACY_SECRET_DIR="$tmp/legacy-container"
mkdir -p "$LEGACY_SECRET_DIR/app/restricted"

cat >"$tmp/docker" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
case "$1 ${2:-}" in
  'compose pull'|'compose up')
    echo "$*" >>"$COMPOSE_TEST_CALLS"
    ;;
  'compose ps')
    if [ -n "${LEGACY_CONTAINER_ID:-}" ]; then
      echo "$LEGACY_CONTAINER_ID"
    fi
    ;;
  'compose version')
    if [ -n "${COMPOSE_TEST_DOCKER:-}" ]; then
      exec "$COMPOSE_TEST_DOCKER" "$@"
    fi
    echo "Docker Compose version v2.29.0-stub"
    ;;
  'compose config')
    if [ -n "${COMPOSE_TEST_DOCKER:-}" ]; then
      exec "$COMPOSE_TEST_DOCKER" "$@"
    fi
    # Offline fallback when running local tests on a dev machine without Docker CLI installed:
    # parse the actual YAML files and env files with Python/Ruby if needed, or require real docker in CI.
    python3 - "$@" <<'PY'
import json, os, re, sys

env = dict(os.environ)
env_files = [p for p in env.get("COMPOSE_ENV_FILES", ".env").split(",") if p]
file_env = {}
for ef in env_files:
    if os.path.exists(ef):
        with open(ef) as fh:
            for line in fh:
                line = line.strip()
                if line and not line.startswith("#") and "=" in line:
                    k, v = line.split("=", 1)
                    file_env[k] = v

def lookup(name):
    return env.get(name, file_env.get(name, ""))

def expand(val):
    def repl(m):
        expr = m.group(1)
        if ":?" in expr:
            k, msg = expr.split(":?", 1)
            v = lookup(k)
            if not v:
                sys.stderr.write(f"required variable {k} is missing a value: {msg}\n")
                sys.exit(1)
            return v
        if ":-" in expr:
            k, d = expr.split(":-", 1)
            v = lookup(k)
            return v if v else d
        return lookup(expr)
    prev = None
    while prev != val:
        prev = val
        val = re.sub(r"\$\{([^}]+)\}", repl, val)
    return val

files = [p for p in env.get("COMPOSE_FILE", "docker-compose.yml").split(":") if p]
artex = {"environment": {}}
for fpath in files:
    with open(fpath) as fh:
        in_artex = False
        section = ""
        for raw in fh:
            if re.match(r"^  [a-zA-Z0-9_-]+:\s*$", raw):
                in_artex = raw.strip() == "artex:"
                section = ""
                continue
            if not in_artex:
                continue
            m_sec = re.match(r"^    ([a-z_]+):\s*(.*)$", raw)
            if m_sec:
                section, rest = m_sec.group(1), m_sec.group(2).strip()
                if rest.startswith("#"):
                    rest = ""
                if section in ("image", "entrypoint") and rest:
                    if rest.startswith("[") and rest.endswith("]"):
                        artex[section] = [expand(x.strip().strip("\"'")) for x in rest[1:-1].split(",") if x.strip()]
                    else:
                        artex[section] = expand(rest.strip("\"'"))
                elif section == "command" and rest.startswith("["):
                    artex["command"] = [expand(x.strip().strip("\"'")) for x in rest[1:-1].split(",") if x.strip()]
                continue
            if section == "environment":
                m_env = re.match(r"^      ([A-Z0-9_]+):\s*(.*)$", raw)
                if m_env:
                    k, v = m_env.group(1), m_env.group(2).strip()
                    if not v.startswith("#"):
                        artex["environment"][k] = expand(v.strip("\"'"))
print(json.dumps({"services": {"artex": artex}}))
PY
    ;;
  'inspect -f')
    printf '%s\n' "${LEGACY_MOUNTS:-}"
    ;;
  'cp '*)
    if [ "${LEGACY_CP_FAIL:-0}" = "1" ]; then
      exit 1
    fi
    src="${2#*:}"
    dst="$3"
    if [ -e "$LEGACY_SECRET_DIR$src" ]; then
      cp -a "$LEGACY_SECRET_DIR$src" "$dst"
    else
      exit 1
    fi
    ;;
  'exec '*)
    target="${5:-}"
    if [ "${LEGACY_HAS_SECRET:-0}" = "1" ] && [ -n "$target" ] && [ -e "$LEGACY_SECRET_DIR$target" ]; then
      exit 0
    fi
    exit 1
    ;;
  *)
    exit 2
    ;;
esac
SH
chmod 700 "$tmp/docker"

work="$tmp/work"
mkdir -p "$work/scripts"
cp install.sh update.sh .env.example docker-compose.yml docker-compose.ghcr.yml docker-compose.enterprise.yml docker-compose.community.yml "$work/"
cp scripts/enterprise-compose.sh "$work/scripts/"
chmod +x "$work/install.sh" "$work/update.sh"
cd "$work"

export PATH="$tmp:$PATH" COMPOSE_ENV_FILES="$tmp/fresh.env"
unset COMPOSE_FILE
cat >"$COMPOSE_ENV_FILES" <<'ENV'
POSTGRES_PASSWORD=fixture
ARTEX_ENTERPRISE_REPOSITORY=fixture.invalid:8443/sec/enterprise
ARTEX_ENTERPRISE_DIGEST=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
ARTEX_OIDC_ISSUER=https://sso.example.test
ARTEX_PUBLIC_ORIGIN=https://enterprise.example.test
ARTEX_OIDC_CLIENT_ID=fixture
ENV

: >"$COMPOSE_TEST_CALLS"
printf '1\n' | bash install.sh >/dev/null
test "$(cat "$COMPOSE_TEST_CALLS")" = "$(printf 'compose pull\ncompose up -d')"
test -d ./keys && test -d ./restricted

# Interactive first-time .env creation without COMPOSE_ENV_FILES.
(
  unset COMPOSE_ENV_FILES
  : >"$COMPOSE_TEST_CALLS"
  printf '1\npw123\nfixture.invalid/ent\nbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\nhttps://artex.example.test\nhttps://sso.example.test\nclient-1\nsecret-1\n\n' | bash install.sh >/dev/null
  test -f .env
  test "$(cat "$COMPOSE_TEST_CALLS")" = "$(printf 'compose pull\ncompose up -d')"
  rm -f .env
)

# A previous release can leave obsolete selectors in .env AND hold unmounted /app/secret.key + /app/restricted.
printf '\nARTEX_IMAGE=ruoji6/artex\nARTEX_TAG=latest\n' >>"$COMPOSE_ENV_FILES"
rm -rf ./keys ./restricted
printf 'legacy-secret-key-bytes' >"$LEGACY_SECRET_DIR/app/secret.key"
printf 'legacy-archive' >"$LEGACY_SECRET_DIR/app/restricted/cold.bin"
export LEGACY_CONTAINER_ID="cid-old-70f35a8e"
export LEGACY_HAS_SECRET="1"
: >"$COMPOSE_TEST_CALLS"
printf '1\nn\n' | bash update.sh >/dev/null
test "$(cat "$COMPOSE_TEST_CALLS")" = "$(printf 'compose pull artex\ncompose up -d artex')"
test "$(cat ./keys/secret.key)" = "legacy-secret-key-bytes"
test "$(cat ./restricted/cold.bin)" = "legacy-archive"

# If legacy container has /app/secret.key and `docker cp` fails, update.sh must abort BEFORE pull/up!
rm -rf ./keys ./restricted
export LEGACY_CP_FAIL="1"
: >"$COMPOSE_TEST_CALLS"
if printf '1\nn\n' | bash update.sh >"$tmp/refusal" 2>&1; then exit 1; fi
test ! -s "$COMPOSE_TEST_CALLS"
export LEGACY_CP_FAIL="0"
export LEGACY_CONTAINER_ID=""

for layout in docker-compose.yml docker-compose.ghcr.yml docker-compose.yml:docker-compose.enterprise.yml; do
  COMPOSE_FILE="$layout" docker compose config --format json | jq -e '.services.artex |
    .image == ("fixture.invalid:8443/sec/enterprise@sha256:" + ("a"*64)) and
    .command[0] == "--require-enterprise-oidc" and .environment.ARTEX_ENTERPRISE == "1" and
    .environment.ARTEX_DEMO_IDP == "0" and .environment.ARTEX_OIDC_ISSUER == "https://sso.example.test"' >/dev/null
done

# Reject upstream images (including mixed case), entrypoint override, missing digest, demo IdP, and non-HTTPS public origin.
for image in ruoji6/artex:latest RuoJi6/artex@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa ghcr.io/baarai/artex:latest; do
  printf 'services:\n  artex:\n    image: %s\n' "$image" >"$tmp/legacy.yml"
  export COMPOSE_FILE="docker-compose.yml:$tmp/legacy.yml"
  for script in install.sh update.sh; do
    : >"$COMPOSE_TEST_CALLS"
    if printf '1\nn\n' | bash "$script" >"$tmp/refusal" 2>&1; then exit 1; fi
    test ! -s "$COMPOSE_TEST_CALLS"
  done
done

printf 'services:\n  artex:\n    entrypoint: ["/app/artex"]\n' >"$tmp/entrypoint.yml"
export COMPOSE_FILE="docker-compose.yml:$tmp/entrypoint.yml"
: >"$COMPOSE_TEST_CALLS"
if printf '1\nn\n' | bash update.sh >"$tmp/refusal" 2>&1; then exit 1; fi
test ! -s "$COMPOSE_TEST_CALLS"

printf 'services:\n  artex:\n    environment:\n      ARTEX_PUBLIC_ORIGIN: "http://enterprise.example.test"\n' >"$tmp/http-origin.yml"
export COMPOSE_FILE="docker-compose.yml:$tmp/http-origin.yml"
: >"$COMPOSE_TEST_CALLS"
if printf '1\nn\n' | bash update.sh >"$tmp/refusal" 2>&1; then exit 1; fi
test ! -s "$COMPOSE_TEST_CALLS"

unset COMPOSE_FILE
for mode in missing-digest demo; do
  : >"$COMPOSE_TEST_CALLS"
  if [[ "$mode" == demo ]]; then
    printf 'services:\n  artex:\n    environment:\n      ARTEX_DEMO_IDP: "1"\n' >"$tmp/demo.yml"
    export COMPOSE_FILE="docker-compose.yml:$tmp/demo.yml"
  else
    export ARTEX_ENTERPRISE_DIGEST=''
  fi
  if printf '1\nn\n' | bash update.sh >"$tmp/refusal" 2>&1; then exit 1; fi
  test ! -s "$COMPOSE_TEST_CALLS"
  unset ARTEX_ENTERPRISE_DIGEST COMPOSE_FILE
done
echo 'Default install, interactive .env init, legacy container rescue, GHCR, and fail-closed guards passed.'
