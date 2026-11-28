#!/usr/bin/env bash
set -euo pipefail
umask 077

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
APP_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
ENV_FILE="${ENV_FILE:-${APP_DIR}/.env.local}"

QUASARANK_PG_ROLE="${QUASARANK_PG_ROLE:-${LAB_PG_ROLE:-quasarank}}"
QUASARANK_PG_HOST="${QUASARANK_PG_HOST:-${LAB_PG_HOST:-127.0.0.1}}"
QUASARANK_PG_PORT="${QUASARANK_PG_PORT:-${LAB_PG_PORT:-}}"
QUASARANK_PG_PASSWORD="${QUASARANK_PG_PASSWORD:-${LAB_PG_PASSWORD:-}}"
QUASARANK_PG_DEV_DB="${QUASARANK_PG_DEV_DB:-quasarank}"
QUASARANK_PG_TEST_DB="${QUASARANK_PG_TEST_DB:-quasarank_test}"
COMPOSE_FILE="${APP_DIR}/compose.yaml"

if [[ ! "${QUASARANK_PG_ROLE}" =~ ^[a-zA-Z_][a-zA-Z0-9_]*$ ]]; then
  echo "error: QUASARANK_PG_ROLE must be a valid PostgreSQL identifier" >&2
  exit 1
fi
if [[ ! "${QUASARANK_PG_DEV_DB}" =~ ^[a-zA-Z_][a-zA-Z0-9_]*$ ]]; then
  echo "error: QUASARANK_PG_DEV_DB must be a valid PostgreSQL identifier" >&2
  exit 1
fi
if [[ ! "${QUASARANK_PG_TEST_DB}" =~ ^[a-zA-Z_][a-zA-Z0-9_]*_test$ ]]; then
  echo "error: QUASARANK_PG_TEST_DB must be a valid PostgreSQL identifier ending in _test" >&2
  exit 1
fi
if [[ -n "${QUASARANK_PG_PORT}" && ! "${QUASARANK_PG_PORT}" =~ ^[0-9]+$ ]]; then
  echo "error: QUASARANK_PG_PORT must be numeric" >&2
  exit 1
fi

ENV_EXAMPLE="${APP_DIR}/.env.example"
if [[ ! -f "${ENV_FILE}" && ! -f "${ENV_EXAMPLE}" ]]; then
  echo "error: .env.example is missing, so .env.local cannot be seeded" >&2
  exit 1
fi

# A user-supplied PG_ADMIN_CMD is a whitespace-split string; the auto-detected command is
# built as an array so that a checkout path containing spaces survives intact.
pg_admin_argv=()
if [[ -n "${PG_ADMIN_CMD:-}" ]]; then
  read -r -a pg_admin_argv <<< "${PG_ADMIN_CMD}"
else
  compose_id=""
  if command -v docker >/dev/null 2>&1 && [[ -f "${COMPOSE_FILE}" ]]; then
    compose_id="$(docker compose -f "${COMPOSE_FILE}" ps --status running --quiet postgres 2>/dev/null || true)"
  fi
  if [[ -n "${compose_id}" ]]; then
    pg_admin_argv=(docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -U postgres)
    QUASARANK_PG_PORT="${QUASARANK_PG_PORT:-7813}"
  elif command -v psql >/dev/null 2>&1; then
    QUASARANK_PG_PORT="${QUASARANK_PG_PORT:-5432}"
    pg_admin_argv=(psql -h "${QUASARANK_PG_HOST}" -p "${QUASARANK_PG_PORT}" -U postgres)
  else
    echo "error: start PostgreSQL with 'docker compose up -d' or set PG_ADMIN_CMD" >&2
    exit 1
  fi
fi
QUASARANK_PG_PORT="${QUASARANK_PG_PORT:-5432}"

url_encode() {
  local raw="$1" out="" i ch hex
  local LC_ALL=C
  for ((i = 0; i < ${#raw}; i++)); do
    ch="${raw:i:1}"
    case "${ch}" in
      [a-zA-Z0-9._~-]) out+="${ch}" ;;
      *) printf -v hex '%%%02X' "'${ch}"; out+="${hex}" ;;
    esac
  done
  printf '%s' "${out}"
}

url_decode() {
  local s="${1//\\/\\\\}"
  printf '%b' "${s//%/\\x}"
}

if [[ -z "${QUASARANK_PG_PASSWORD:-}" && -f "${ENV_FILE}" ]]; then
  bom=$'\xEF\xBB\xBF'
  for dsn_key in QUASARANK_DATABASE_URL LAB_DATABASE_URL DATABASE_URL QUASARANK_TEST_DATABASE_URL LAB_TEST_DATABASE_URL; do
    existing_url="$(grep -E "^(${bom})?[[:space:]]*(export[[:space:]]+)?${dsn_key}[[:space:]]*=[[:space:]]*[\"']?postgres(ql)?://" "${ENV_FILE}" | head -n 1 | cut -d= -f2- || true)"
    existing_url="${existing_url#"${existing_url%%[![:space:]]*}"}"
    existing_url="${existing_url%"${existing_url##*[![:space:]]}"}"
    existing_url="${existing_url#\"}"
    existing_url="${existing_url%\"}"
    existing_url="${existing_url#\'}"
    existing_url="${existing_url%\'}"
    if [[ "${existing_url}" =~ ^postgres(ql)?://([^:]+):([^@]+)@ ]]; then
      if [[ "${BASH_REMATCH[2]}" == "${QUASARANK_PG_ROLE}" && -n "${BASH_REMATCH[3]}" ]]; then
        QUASARANK_PG_PASSWORD="$(url_decode "${BASH_REMATCH[3]}")"
        break
      fi
    fi
  done
fi

if [[ -z "${QUASARANK_PG_PASSWORD:-}" ]]; then
  QUASARANK_PG_PASSWORD="$(openssl rand -hex 16)"
fi

escaped_pass="${QUASARANK_PG_PASSWORD//\'/\'\'}"

"${pg_admin_argv[@]}" -v ON_ERROR_STOP=1 -X -q <<SQL
SELECT format('CREATE ROLE %I WITH LOGIN PASSWORD %L', '${QUASARANK_PG_ROLE}', '${escaped_pass}')
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '${QUASARANK_PG_ROLE}')\gexec
SELECT format('ALTER ROLE %I WITH LOGIN PASSWORD %L', '${QUASARANK_PG_ROLE}', '${escaped_pass}')\gexec
SELECT format('CREATE DATABASE %I OWNER %I', '${QUASARANK_PG_DEV_DB}', '${QUASARANK_PG_ROLE}')
WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = '${QUASARANK_PG_DEV_DB}')\gexec
SELECT format('CREATE DATABASE %I OWNER %I', '${QUASARANK_PG_TEST_DB}', '${QUASARANK_PG_ROLE}')
WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = '${QUASARANK_PG_TEST_DB}')\gexec
\connect ${QUASARANK_PG_DEV_DB}
DROP TABLE IF EXISTS public.app_settings;
\connect ${QUASARANK_PG_TEST_DB}
DROP TABLE IF EXISTS public.app_settings;
SQL

encoded_pass="$(url_encode "${QUASARANK_PG_PASSWORD}")"
dev_url="postgres://${QUASARANK_PG_ROLE}:${encoded_pass}@${QUASARANK_PG_HOST}:${QUASARANK_PG_PORT}/${QUASARANK_PG_DEV_DB}?sslmode=disable"
test_url="postgres://${QUASARANK_PG_ROLE}:${encoded_pass}@${QUASARANK_PG_HOST}:${QUASARANK_PG_PORT}/${QUASARANK_PG_TEST_DB}?sslmode=disable"

env_dir="$(dirname "${ENV_FILE}")"
mkdir -p "${env_dir}"
tmp_env="$(mktemp "${env_dir}/.env.local.XXXXXX")"
trap 'rm -f "${tmp_env}"' EXIT
chmod 0600 "${tmp_env}"
env_source="${ENV_FILE}"
[[ -f "${env_source}" ]] || env_source="${ENV_EXAMPLE}"
DEV_URL="${dev_url}" TEST_URL="${test_url}" awk '
  function dev_line() { return "QUASARANK_DATABASE_URL=" ENVIRON["DEV_URL"] }
  function test_line() { return "QUASARANK_TEST_DATABASE_URL=" ENVIRON["TEST_URL"] }
  function is_header(line) {
    sub(/[ \t\r]+$/, "", line)
    return line == header
  }
  BEGIN {
    legacy = "^[[:space:]]*(#[[:space:]]*)?(export[[:space:]]+)?(LAB_DATABASE_URL|DATABASE_URL|LAB_TEST_DATABASE_URL)[[:space:]]*="
    dev_re = "^[[:space:]]*(export[[:space:]]+)?QUASARANK_DATABASE_URL[[:space:]]*="
    test_re = "^[[:space:]]*(#[[:space:]]*)?(export[[:space:]]+)?QUASARANK_TEST_DATABASE_URL[[:space:]]*="
    header = "# --- Storage & Database ---"
  }
  FNR == 1 { sub(/^\357\273\277/, "") }
  NR == FNR {
    if ($0 ~ dev_re) has_dev = 1
    if ($0 ~ test_re) has_test = 1
    if (is_header($0)) has_header = 1
    next
  }
  FNR == 1 && !has_dev && !has_header {
    print header
    print dev_line()
    if (!has_test) print test_line()
    print ""
    inserted = 1
  }
  $0 ~ legacy { next }
  $0 ~ dev_re {
    if (dev_done) next
    dev_done = 1
    print dev_line()
    if (!has_test) print test_line()
    next
  }
  $0 ~ test_re {
    if (test_done) next
    test_done = 1
    print test_line()
    next
  }
  {
    print
    if (is_header($0) && !has_dev && !inserted) {
      print dev_line()
      if (!has_test) print test_line()
      inserted = 1
    }
  }
  END {
    if (!has_dev && !inserted) {
      print header
      print dev_line()
      if (!has_test) print test_line()
    }
  }
' "${env_source}" "${env_source}" >"${tmp_env}"
mv "${tmp_env}" "${ENV_FILE}"
chmod 0600 "${ENV_FILE}"
trap - EXIT

echo "Provisioned PostgreSQL role '${QUASARANK_PG_ROLE}' and databases '${QUASARANK_PG_DEV_DB}', '${QUASARANK_PG_TEST_DB}'."
