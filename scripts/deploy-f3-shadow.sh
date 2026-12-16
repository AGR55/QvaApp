#!/usr/bin/env bash
# Despliega trading-core F3 en modo shadow dentro de la VPS.
#
# Uso (como root, en la VPS):
#   deploy-f3-shadow.sh <release.tar.gz> <revision>
#
# Este script administra exclusivamente /opt/qvaapply-f3-shadow. No modifica
# /opt/qvaapply, no reemplaza el contenedor Node `qvaapply`, no publica puertos
# fuera de loopback y nunca elimina los volúmenes de Postgres.
set -Eeuo pipefail

archive=${1:?Falta el archivo de release}
revision=${2:?Falta la revisión Git}

readonly app_root="/opt/qvaapply-f3-shadow"
export F3_MARKET_ICONS_DIR="$app_root/market-icons"
export F3_CORE_ENV="${F3_CORE_ENV:-/dev/null}"
readonly prod_root="/opt/qvaapply"
readonly shadow_port=8090
release_dir="$app_root/releases/$revision"
env_file="$app_root/.env"
compose_rel="deploy/compose.f3-shadow.yaml"

if (( EUID != 0 )); then
  echo "El despliegue debe ejecutarse como root." >&2
  exit 2
fi

# Salvaguarda explícita: este script jamás debe operar sobre producción.
if [[ $app_root == "$prod_root" || $app_root == "$prod_root/"* ]]; then
  echo "Ruta de instalación insegura: $app_root" >&2
  exit 2
fi

for command_name in docker curl openssl flock tar; do
  if ! command -v "$command_name" >/dev/null 2>&1; then
    echo "Falta el comando requerido: $command_name" >&2
    exit 2
  fi
done

if [[ ! $revision =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ ]]; then
  echo "La revisión no es un nombre seguro: $revision" >&2
  exit 2
fi
if [[ ! -f $archive ]]; then
  echo "No existe el archivo de release: $archive" >&2
  exit 2
fi

install -d -m 755 "$app_root" "$app_root/releases"

exec 9>"$app_root/deploy.lock"
if ! flock -n 9; then
  echo "Ya hay otro despliegue de qvaapply-f3-shadow en curso." >&2
  exit 1
fi

# Contraseña propia del shadow. Solo se genera la primera vez; si el archivo
# ya existe se respeta para no perder acceso a una base ya inicializada.
umask 077
if [[ ! -f $env_file ]]; then
  temporary_env=$(mktemp "$app_root/.env.XXXXXX")
  printf 'F3_POSTGRES_PASSWORD=%s\n' "$(openssl rand -hex 32)" > "$temporary_env"
  chmod 600 "$temporary_env"
  mv -f "$temporary_env" "$env_file"
  echo "Creado $env_file con una contraseña aleatoria." >&2
fi
chmod 600 "$env_file"

shadow_password=$(sed -n 's/^[[:space:]]*F3_POSTGRES_PASSWORD=//p' "$env_file" | tail -n 1 | tr -d '\r')
shadow_password=${shadow_password#\"}
shadow_password=${shadow_password%\"}
if [[ -z $shadow_password ]]; then
  echo "Falta F3_POSTGRES_PASSWORD en $env_file" >&2
  exit 2
fi
export F3_POSTGRES_PASSWORD="$shadow_password"
export F3_REVISION="$revision"

compose_for() {
  local file=$1
  shift
  docker compose --env-file "$env_file" -f "$file" "$@"
}

install -d -m 755 "$release_dir"
tar -xzf "$archive" -C "$release_dir"

compose_file="$release_dir/$compose_rel"
migration_file="$release_dir/services/db/migrations/0004_shadow.sql"
invariants_migration_file="$release_dir/services/db/migrations/0005_invariants.sql"
soak_migration_file="$release_dir/services/db/migrations/0006_soak.sql"
qvapay_migration_file="$release_dir/services/db/migrations/0007_qvapay.sql"
offers_migration_file="$release_dir/services/db/migrations/0008_qvapay_offers.sql"
hunter_migration_file="$release_dir/services/db/migrations/0009_hunter.sql"
hunter_events_migration_file="$release_dir/services/db/migrations/0010_hunter_events.sql"
hunter_source_migration_file="$release_dir/services/db/migrations/0011_hunter_source.sql"
core_decisions_migration_file="$release_dir/services/db/migrations/0012_core_decisions.sql"
core_executions_migration_file="$release_dir/services/db/migrations/0013_core_executions.sql"
core_operations_migration_file="$release_dir/services/db/migrations/0014_core_operations.sql"
push_subscriptions_migration_file="$release_dir/services/db/migrations/0015_push_subscriptions.sql"
transactions_migration_file="$release_dir/services/db/migrations/0016_qvapay_transactions.sql"
runtime_config_migration_file="$release_dir/services/db/migrations/0017_runtime_config.sql"
service_delivery_migration_file="$release_dir/services/db/migrations/0018_service_delivery.sql"
core_operations_offer_migration_file="$release_dir/services/db/migrations/0019_core_operations_offer.sql"
fiat_ledger_balance_migration_file="$release_dir/services/db/migrations/0020_fiat_ledger_balance.sql"
core_decisions_audit_index_migration_file="$release_dir/services/db/migrations/0021_core_decisions_audit_index.sql"
retention_indexes_migration_file="$release_dir/services/db/migrations/0022_retention_indexes.sql"
autovacuum_tuning_migration_file="$release_dir/services/db/migrations/0023_autovacuum_tuning.sql"
hunter_created_at_index_migration_file="$release_dir/services/db/migrations/0024_hunter_created_at_index.sql"
pg_stat_statements_migration_file="$release_dir/services/db/migrations/0025_pg_stat_statements.sql"
operation_chat_watcher_migration_file="$release_dir/services/db/migrations/0026_operation_chat_watcher.sql"
offer_handoffs_migration_file="$release_dir/services/db/migrations/0027_offer_handoffs.sql"
if [[ ! -f $compose_file || ! -f $release_dir/services/trading-core/Dockerfile.binary ]]; then
  echo "El archivo de release no contiene el despliegue F3 esperado." >&2
  exit 2
fi
if [[ ! -f $migration_file || ! -f $invariants_migration_file || ! -f $soak_migration_file || ! -f $qvapay_migration_file || ! -f $offers_migration_file || ! -f $hunter_migration_file || ! -f $hunter_events_migration_file || ! -f $hunter_source_migration_file || ! -f $core_decisions_migration_file || ! -f $core_executions_migration_file || ! -f $core_operations_migration_file || ! -f $push_subscriptions_migration_file || ! -f $transactions_migration_file || ! -f $runtime_config_migration_file || ! -f $service_delivery_migration_file || ! -f $core_operations_offer_migration_file || ! -f $fiat_ledger_balance_migration_file || ! -f $core_decisions_audit_index_migration_file || ! -f $retention_indexes_migration_file || ! -f $autovacuum_tuning_migration_file || ! -f $hunter_created_at_index_migration_file || ! -f $pg_stat_statements_migration_file || ! -f $operation_chat_watcher_migration_file || ! -f $offer_handoffs_migration_file ]]; then
  echo "El release no contiene las migraciones shadow 0004/0005/0006/0007/0008/0009/0010/0011/0012/0013/0014/0015/0016/0017/0018/0019/0020/0021/0022/0023/0024/0025/0026/0027." >&2
  exit 2
fi

# Genera una única vez el par VAPID del shadow. No se imprime por stdout ni se
# commitea; queda en un archivo 600 reutilizado por notifier y edge.
push_env="$app_root/push.env"
if [[ ! -s $push_env ]]; then
  temporary_push=$(mktemp "$app_root/push.env.XXXXXX")
  python3 "$release_dir/scripts/f3-generate-vapid.py" > "$temporary_push"
  chmod 600 "$temporary_push"
  mv -f "$temporary_push" "$push_env"
fi
chmod 600 "$push_env"
notifier_secret_file="$app_root/notifier.secret"
if [[ ! -s $notifier_secret_file ]]; then
  temporary_secret=$(mktemp "$app_root/notifier.secret.XXXXXX")
  openssl rand -hex 32 > "$temporary_secret"
  chmod 600 "$temporary_secret"
  mv -f "$temporary_secret" "$notifier_secret_file"
fi
chmod 600 "$notifier_secret_file"
notifier_secret=$(cat "$notifier_secret_file")
hunter_feed_secret_file="$app_root/hunter-feed.secret"
if [[ ! -s $hunter_feed_secret_file ]]; then
  temporary_secret=$(mktemp "$app_root/hunter-feed.secret.XXXXXX")
  openssl rand -hex 32 > "$temporary_secret"
  chmod 600 "$temporary_secret"
  mv -f "$temporary_secret" "$hunter_feed_secret_file"
fi
chmod 600 "$hunter_feed_secret_file"
hunter_feed_secret=$(cat "$hunter_feed_secret_file")
export F3_NOTIFIER_ENV="$push_env"

# Valida la interpolación antes de construir.
compose_for "$compose_file" config -q

previous_release=""
if [[ -L $app_root/current ]]; then
  previous_release=$(readlink -f "$app_root/current" 2>/dev/null || true)
fi

if ! compose_for "$compose_file" build; then
  echo "Falló la construcción de la imagen shadow; se conserva la release activa." >&2
  exit 1
fi

# Aplica la migración (idempotente) antes de activar la release. Si falla,
# /opt/qvaapply-f3-shadow/current sigue apuntando a la release anterior y no
# se levanta ningún contenedor nuevo.
if ! compose_for "$compose_file" run --rm -T shadow-migrate; then
  echo "Falló la migración shadow; se conserva la release activa." >&2
  exit 1
fi

# Siembra una única vez la configuración editable desde el SQLite de
# producción. Los redeploys no sobrescriben cambios hechos desde el panel.
if [[ -r /opt/qvaapply/data/qvaapply.sqlite ]]; then
  readers_sql=$(python3 "$release_dir/scripts/f3-export-market-readers-sql.py" /opt/qvaapply/data/qvaapply.sqlite)
  if [[ -n $readers_sql ]]; then
    printf '%s\n' "$readers_sql" | docker exec -i qvaapply-f3-shadow-postgres psql -U qvaapply -d qvaapply -v ON_ERROR_STOP=1 >/dev/null
  fi
  operations_sql=$(python3 "$release_dir/scripts/f3-export-operations-sql.py" /opt/qvaapply/data/qvaapply.sqlite)
  if [[ -n $operations_sql ]]; then
    printf '%s\n' "$operations_sql" | docker exec -i qvaapply-f3-shadow-postgres psql -U qvaapply -d qvaapply -v ON_ERROR_STOP=1 >/dev/null
  fi
  history_sql=$(python3 "$release_dir/scripts/f3-export-dashboard-history-sql.py" /opt/qvaapply/data/qvaapply.sqlite)
  if [[ -n $history_sql ]]; then
    printf '%s\n' "$history_sql" | docker exec -i qvaapply-f3-shadow-postgres psql -U qvaapply -d qvaapply -v ON_ERROR_STOP=1 >/dev/null
  fi
  runtime_config=$(python3 "$release_dir/scripts/f3-export-runtime-config.py" /opt/qvaapply/data/qvaapply.sqlite)
  if [[ -n $runtime_config ]]; then
    docker exec -i qvaapply-f3-shadow-postgres psql -U qvaapply -d qvaapply -v ON_ERROR_STOP=1 -v config="$runtime_config" <<'SQL'
WITH inserted AS (
  INSERT INTO shadow.runtime_config (id, config_json, version, reason, updated_by, updated_at)
  VALUES (1, :'config'::jsonb, 1, 'Configuración inicial desde producción', 'deploy', (extract(epoch from now()) * 1000)::bigint)
  ON CONFLICT (id) DO NOTHING
  RETURNING version, config_json, reason, updated_by, updated_at
)
INSERT INTO shadow.runtime_config_revisions (version, config_json, reason, updated_by, created_at)
SELECT version, config_json, reason, updated_by, updated_at FROM inserted;
SQL
  fi
fi

# Prepara el hunter long-running con secretos y config fuera del repositorio.
hunter_enabled=false
hunter_env="$app_root/hunter.env"
hunter_data_dir="$app_root/data"
prod_env="/opt/qvaapply/config/env"
prod_db="/opt/qvaapply/data/qvaapply.sqlite"
if [[ -r $prod_env && -r $prod_db ]]; then
  # Reutiliza el par VAPID de producción para que las suscripciones Push sigan
  # siendo válidas tras el cutover. El archivo es 600 y nunca se imprime.
  python3 - "$prod_db" "$push_env" <<'PY' || true
import json
import os
import sqlite3
import sys

connection = sqlite3.connect(f"file:{sys.argv[1]}?mode=ro", uri=True)
row = connection.execute("SELECT value FROM settings WHERE key = 'web_push:vapid_keys'").fetchone()
connection.close()
if row:
    keys = json.loads(row[0])
    public = keys.get("publicKey")
    private = keys.get("privateKey")
    if isinstance(public, str) and isinstance(private, str) and public and private:
        target = sys.argv[2]
        temporary = target + ".tmp"
        with open(temporary, "w", encoding="utf-8") as handle:
            handle.write(f"WEB_PUSH_PUBLIC_KEY={public}\n")
            handle.write(f"WEB_PUSH_PRIVATE_KEY={private}\n")
            handle.write("WEB_PUSH_SUBJECT=mailto:admin@qvapply.honux.tech\n")
            handle.write("PUSH_SEND_ENABLED=true\n")
            handle.write(f"EDGE_PUSH_PUBLIC_KEY={public}\n")
        os.chmod(temporary, 0o600)
        os.replace(temporary, target)
PY
  local_key=$(sed -n 's/^[[:space:]]*LOCAL_ENCRYPTION_KEY=//p' "$prod_env" | tail -n 1 | tr -d '\r')
  local_key=${local_key#\"}
  local_key=${local_key%\"}
  encrypted_token=$(sqlite3 -readonly -noheader "file:${prod_db}?mode=ro" \
    "SELECT value FROM settings WHERE key = 'qvapay_token';" | tr -d '\r')
  encrypted_app_id=$(sqlite3 -readonly -noheader "file:${prod_db}?mode=ro" \
    "SELECT value FROM settings WHERE key = 'market_feed_app_id';" | tr -d '\r')
  encrypted_app_secret=$(sqlite3 -readonly -noheader "file:${prod_db}?mode=ro" \
    "SELECT value FROM settings WHERE key = 'market_feed_app_secret';" | tr -d '\r')
  if [[ $local_key =~ ^[a-fA-F0-9]{64}$ && -n $encrypted_token ]]; then
    install -d -m 700 "$hunter_data_dir"
    install -d -o 65532 -g 65532 -m 700 "$hunter_data_dir/spool"
    temporary_env=$(mktemp "$app_root/hunter.env.XXXXXX")
    {
      printf 'LOCAL_ENCRYPTION_KEY=%s\n' "$local_key"
      printf 'QVA_TOKEN_CIPHERTEXT=%s\n' "$encrypted_token"
      if [[ -n $encrypted_app_id && -n $encrypted_app_secret ]]; then
        printf 'QVA_APP_ID_CIPHERTEXT=%s\n' "$encrypted_app_id"
        printf 'QVA_APP_SECRET_CIPHERTEXT=%s\n' "$encrypted_app_secret"
      fi
      printf 'HUNTER_FEED_TOKEN=%s\n' "$hunter_feed_secret"
      printf 'CORE_INGEST_URL=http://trading-core:8090/internal/candidates\n'
      printf 'CORE_INGEST_ENABLED=true\n'
    } > "$temporary_env"
    chmod 600 "$temporary_env"
    mv -f "$temporary_env" "$hunter_env"
    min_column="0 AS purchase_min_qusd"
    min_expression="0"
    if [[ $(sqlite3 -readonly "file:${prod_db}?mode=ro" \
      "SELECT COUNT(*) FROM pragma_table_info('market_config') WHERE name='purchase_min_qusd';" 2>/dev/null) == 1 ]]; then
      min_column="purchase_min_qusd"
      min_expression="purchase_min_qusd"
    fi
    markets=$(sqlite3 -readonly -json "file:${prod_db}?mode=ro" \
      "SELECT code, active, buy_max_rate, sell_min_rate, purchase_max_qusd, ${min_column}, outgoing_transfer_fee, hunt_buy_enabled, hunt_sell_enabled FROM market_config ORDER BY code;")
    [[ -n $markets ]] || markets='[]'
    temporary_config=$(mktemp "$hunter_data_dir/hunter-config.XXXXXX")
    printf '{"price_guard_percent":15,"markets":%s}\n' "$markets" > "$temporary_config"
    chmod 644 "$temporary_config"
    mv -f "$temporary_config" "$hunter_data_dir/hunter-config.json"
    risk=$(sqlite3 -readonly -noheader "file:${prod_db}?mode=ro" \
      "SELECT json_object('max_qusd_per_operation', max_qusd_per_operation, 'max_concurrent_qusd_exposure', max_concurrent_qusd_exposure, 'max_daily_applied_qusd', max_daily_applied_qusd, 'max_concurrent_operations', max_concurrent_operations, 'min_qusd_reserve', min_qusd_reserve, 'max_quote_age_seconds', max_quote_age_seconds, 'min_expected_margin_percent', min_expected_margin_percent, 'max_slippage_percent', max_slippage_percent, 'max_consecutive_errors', max_consecutive_errors, 'market_cooldown_seconds', market_cooldown_seconds, 'counterparty_cooldown_seconds', counterparty_cooldown_seconds) FROM risk_config WHERE id = 1;")
    core_markets=$(sqlite3 -readonly -noheader "file:${prod_db}?mode=ro" \
      "SELECT json_group_array(json_object('code', code, 'active', active, 'buy_max_rate', buy_max_rate, 'sell_min_rate', sell_min_rate, 'purchase_max_qusd', purchase_max_qusd, 'purchase_min_qusd', ${min_expression}, 'sell_fee_percent', sell_fee_percent, 'outgoing_transfer_fee', outgoing_transfer_fee, 'hunt_buy_enabled', hunt_buy_enabled, 'hunt_sell_enabled', hunt_sell_enabled)) FROM market_config ORDER BY code;")
    core_fiat=$(sqlite3 -readonly -noheader "file:${prod_db}?mode=ro" \
      "SELECT json_group_array(json_object('key', key, 'value', value)) FROM (SELECT key, value FROM settings WHERE key LIKE 'fiat_balance:%' ORDER BY key);")
    [[ -n $risk ]] || risk='{}'
    [[ -n $core_markets ]] || core_markets='[]'
    [[ -n $core_fiat ]] || core_fiat='[]'
    temporary_core_config=$(mktemp "$hunter_data_dir/core-config.XXXXXX")
    printf '{"risk":%s,"markets":%s,"fiat":%s}\n' "$risk" "$core_markets" "$core_fiat" > "$temporary_core_config"
    chmod 644 "$temporary_core_config"
    mv -f "$temporary_core_config" "$hunter_data_dir/core-config.json"
    edge_password=$(sed -n 's/^[[:space:]]*DASHBOARD_ADMIN_PASSWORD=//p' "$prod_env" | tail -n 1 | tr -d '\r')
    edge_password=${edge_password#\"}
    edge_password=${edge_password%\"}
    if [[ -n $edge_password ]]; then
      trusted_origin=$(sed -n 's/^[[:space:]]*DASHBOARD_TRUSTED_ORIGIN=//p' "$prod_env" | tail -n 1 | tr -d '\r')
      trusted_origin=${trusted_origin#\"}
      trusted_origin=${trusted_origin%\"}
      existing_edge_live=$(sed -n 's/^EDGE_MUTATIONS_LIVE=//p' "$app_root/edge.env" 2>/dev/null | tail -1 | tr -d '\r')
      existing_edge_live=${existing_edge_live:-false}
      existing_chat_watch=$(sed -n 's/^EDGE_CHAT_WATCH_ENABLED=//p' "$app_root/edge.env" 2>/dev/null | tail -1 | tr -d '\r')
      existing_chat_watch=${existing_chat_watch:-true}
      existing_chat_cancel=$(sed -n 's/^EDGE_CHAT_AUTO_CANCEL_ENABLED=//p' "$app_root/edge.env" 2>/dev/null | tail -1 | tr -d '\r')
      existing_chat_cancel=${existing_chat_cancel:-false}
      existing_chat_interval=$(sed -n 's/^EDGE_CHAT_WATCH_INTERVAL_MS=//p' "$app_root/edge.env" 2>/dev/null | tail -1 | tr -d '\r')
      existing_chat_interval=${existing_chat_interval:-15000}
      existing_chat_grace=$(sed -n 's/^EDGE_CHAT_CANCEL_GRACE_SECONDS=//p' "$app_root/edge.env" 2>/dev/null | tail -1 | tr -d '\r')
      existing_chat_grace=${existing_chat_grace:-900}
      existing_auto_cancel=$(sed -n 's/^EDGE_AUTO_CANCEL_ENABLED=//p' "$app_root/edge.env" 2>/dev/null | tail -1 | tr -d '\r')
      existing_auto_cancel=${existing_auto_cancel:-false}
      # Token dedicado de solo lectura para el fiat (Magda). Se conserva entre
      # despliegues en un archivo 600 y nunca sustituye a la clave del panel.
      fiat_read_token_file="$app_root/fiat-read.token"
      if [[ ! -s $fiat_read_token_file ]]; then
        existing_fiat_read=$(sed -n 's/^EDGE_FIAT_READ_TOKEN=//p' "$app_root/edge.env" 2>/dev/null | tail -1 | tr -d '\r')
        temporary_fiat_read=$(mktemp "$app_root/fiat-read.token.XXXXXX")
        if [[ -n $existing_fiat_read ]]; then
          printf '%s' "$existing_fiat_read" > "$temporary_fiat_read"
        else
          openssl rand -hex 32 > "$temporary_fiat_read"
        fi
        chmod 600 "$temporary_fiat_read"
        mv -f "$temporary_fiat_read" "$fiat_read_token_file"
        unset existing_fiat_read
      fi
      chmod 600 "$fiat_read_token_file"
      temporary_edge_env=$(mktemp "$app_root/edge.env.XXXXXX")
      {
        printf 'EDGE_ADMIN_PASSWORD=%s\n' "$edge_password"
        printf 'EDGE_SESSION_SECRET=%s\n' "$local_key"
        printf 'EDGE_SECURE_COOKIES=false\n'
        printf 'EDGE_TRUSTED_ORIGIN=%s\n' "$trusted_origin"
        printf 'LOCAL_ENCRYPTION_KEY=%s\n' "$local_key"
        printf 'EDGE_MUTATIONS_ENABLED=true\n'
        printf 'EDGE_MUTATIONS_LIVE=%s\n' "$existing_edge_live"
        printf 'EDGE_LIVE_DASHBOARD=true\n'
        printf 'EDGE_CHAT_WATCH_ENABLED=%s\n' "$existing_chat_watch"
        printf 'EDGE_CHAT_AUTO_CANCEL_ENABLED=%s\n' "$existing_chat_cancel"
        printf 'EDGE_CHAT_WATCH_INTERVAL_MS=%s\n' "$existing_chat_interval"
        printf 'EDGE_CHAT_CANCEL_GRACE_SECONDS=%s\n' "$existing_chat_grace"
        printf 'EDGE_AUTO_CANCEL_ENABLED=%s\n' "$existing_auto_cancel"
        printf 'NOTIFIER_URL=http://notifier:8092\n'
        printf 'NOTIFIER_INTERNAL_TOKEN=%s\n' "$notifier_secret"
        if [[ -n ${encrypted_token:-} ]]; then
          printf 'QVA_TOKEN_CIPHERTEXT=%s\n' "$encrypted_token"
        fi
        printf 'EDGE_FIAT_READ_TOKEN=%s\n' "$(tr -d '\r\n' < "$fiat_read_token_file")"
        printf 'QVAPAY_API_BASE_URL=%s\n' "${QVAPAY_API_BASE_URL:-https://api.qvapay.com}"
        webhook_secret_file="$app_root/webhook.secret"
        # QvaPay firma con el secreto que ya tenía TS. Se descifra de la
        # SQLite de producción con la misma clave local; si no se puede, se
        # conserva el secreto existente y el polling/SSE siguen cubriendo.
        webhook_secret=$(python3 - "$prod_db" "$prod_env" <<'PY' 2>/dev/null || true
import base64, re, sqlite3, sys
from cryptography.hazmat.primitives.ciphers.aead import AESGCM
db, envfile = sys.argv[1], sys.argv[2]
env = {}
for line in open(envfile, encoding="utf-8"):
    match = re.match(r"([A-Z0-9_]+)=(.*)", line.strip())
    if match:
        env[match.group(1)] = match.group(2).strip().strip('"')
key = bytes.fromhex(env["LOCAL_ENCRYPTION_KEY"])
con = sqlite3.connect(f"file:{db}?mode=ro", uri=True)
row = con.execute("select value from settings where key='market_feed_secret'").fetchone()
con.close()
if not row:
    raise SystemExit(1)
iv, tag, data = row[0].split(".")
print(AESGCM(key).decrypt(base64.b64decode(iv), base64.b64decode(data) + base64.b64decode(tag), None).decode(), end="")
PY
)
        if [[ -n $webhook_secret ]]; then
          temporary_secret=$(mktemp "$app_root/webhook.secret.XXXXXX")
          printf '%s' "$webhook_secret" > "$temporary_secret"
          chmod 600 "$temporary_secret"
          mv -f "$temporary_secret" "$webhook_secret_file"
        elif [[ ! -s $webhook_secret_file ]]; then
          temporary_secret=$(mktemp "$app_root/webhook.secret.XXXXXX")
          openssl rand -hex 32 > "$temporary_secret"
          chmod 600 "$temporary_secret"
          mv -f "$temporary_secret" "$webhook_secret_file"
        fi
        printf 'EDGE_QVAPAY_WEBHOOK_ENABLED=true\n'
        printf 'EDGE_QVAPAY_WEBHOOK_SECRET=%s\n' "$(tr -d '\r\n' < "$webhook_secret_file")"
        printf 'HUNTER_FEED_URL=http://hunter:8091/feed\n'
        printf 'HUNTER_FEED_TOKEN=%s\n' "$hunter_feed_secret"
        sync_enabled=$(sed -n 's/^SYNC_ENABLED=//p' "$prod_env" | tail -1 | tr -d '\r')
        sync_base=$(sed -n 's/^SYNC_BASE_URL=//p' "$prod_env" | tail -1 | tr -d '\r')
        sync_nats=$(sed -n 's/^SYNC_NATS_URL=//p' "$prod_env" | tail -1 | tr -d '\r')
        sync_email=$(sed -n 's/^SYNC_EMAIL=//p' "$prod_env" | tail -1 | tr -d '\r')
        sync_password=$(sed -n 's/^SYNC_PASSWORD=//p' "$prod_env" | tail -1 | tr -d '\r')
        sync_password=${sync_password#\"}
        sync_password=${sync_password%\"}
        sync_email=${sync_email#\"}
        sync_email=${sync_email%\"}
        printf 'SYNC_ENABLED=%s\n' "${sync_enabled:-false}"
        printf 'SYNC_BASE_URL=%s\n' "${sync_base:-http://caceria-sync-server:8080}"
        printf 'SYNC_NATS_URL=%s\n' "${sync_nats:-nats://caceria-sync-server:4222}"
        printf 'SYNC_EMAIL=%s\n' "${sync_email:-}"
        printf 'SYNC_PASSWORD=%s\n' "${sync_password:-}"
        unset sync_enabled sync_base sync_nats sync_email sync_password
        push_public=$(sed -n 's/^WEB_PUSH_PUBLIC_KEY=//p' "$push_env" | tail -n 1 | tr -d '\r')
        if [[ -n $push_public ]]; then
          printf 'EDGE_PUSH_PUBLIC_KEY=%s\n' "$push_public"
        fi
      } > "$temporary_edge_env"
      chmod 600 "$temporary_edge_env"
      mv -f "$temporary_edge_env" "$app_root/edge.env"
    fi
    # Snapshot público de operadores móviles: solo campos que el panel puede
    # mostrar. tokenHash y las ventanas de rate limit nunca salen de producción.
    operators=$(sqlite3 -readonly -noheader "file:${prod_db}?mode=ro" \
      "SELECT json_group_array(json_object('id', json_extract(value,'\$.id'), 'label', json_extract(value,'\$.label'), 'scopes', json(json_extract(value,'\$.scopes')), 'createdAt', json_extract(value,'\$.createdAt'), 'revokedAt', json_extract(value,'\$.revokedAt'))) FROM json_each((SELECT value FROM settings WHERE key = 'mobile_operators_v1'));")
    [[ -n $operators ]] || operators='[]'
    temporary_operators=$(mktemp "$app_root/operators.XXXXXX")
    printf '%s\n' "$operators" > "$temporary_operators"
    chmod 644 "$temporary_operators"
    mv -f "$temporary_operators" "$app_root/operators.json"
    # Metadatos de hilos de chat (sin mensajes): solo lectura para el panel.
    threads=$(sqlite3 -readonly -noheader "file:${prod_db}?mode=ro" \
      "SELECT json_group_array(json(payload_json)) FROM (SELECT payload_json FROM chat_threads ORDER BY updated_at DESC LIMIT 500);")
    [[ -n $threads ]] || threads='[]'
    temporary_threads=$(mktemp "$app_root/chat-threads.XXXXXX")
    printf '%s\n' "$threads" > "$temporary_threads"
    chmod 644 "$temporary_threads"
    mv -f "$temporary_threads" "$app_root/chat-threads.json"
    # Hashes de credenciales móviles. El archivo es privado (600) y el edge solo
    # compara sha256(token); nunca publica ni registra estos valores.
    mobile_auth=$(sqlite3 -readonly -noheader "file:${prod_db}?mode=ro" \
      "SELECT json_object('devices', (SELECT json_group_array(json_object('tokenHash', token_hash, 'revokedAt', revoked_at)) FROM sms_devices), 'operators', (SELECT json_group_array(json_object('id', json_extract(value,'\$.id'), 'tokenHash', json_extract(value,'\$.tokenHash'), 'scopes', json(json_extract(value,'\$.scopes')), 'revokedAt', json_extract(value,'\$.revokedAt'))) FROM json_each((SELECT value FROM settings WHERE key = 'mobile_operators_v1'))), 'receipts', (SELECT json_group_array(json_object('id', id, 'status', state, 'receivedAt', received_at, 'operationUuid', operation_uuid, 'reason', reason)) FROM (SELECT id, state, received_at, operation_uuid, reason FROM payment_receipts ORDER BY created_at DESC LIMIT 100)));")
    [[ -n $mobile_auth ]] || mobile_auth='{"devices":[],"operators":[],"receipts":[]}'
    temporary_mobile_auth=$(mktemp "$app_root/mobile-auth.XXXXXX")
    printf '%s\n' "$mobile_auth" > "$temporary_mobile_auth"
    # El edge corre como UID 65532 en una imagen distroless; el archivo debe
    # pertenecerle para poder leerlo sin abrirlo al resto de usuarios.
    chown 65532:65532 "$temporary_mobile_auth"
    chmod 600 "$temporary_mobile_auth"
    mv -f "$temporary_mobile_auth" "$app_root/mobile-auth.json"
    # Snapshot público para rutas GET de lectura del dashboard. El exportador
    # solo emite campos visibles y nunca tokens, hashes, teléfonos ni chats.
    dashboard_snapshot=$(python3 "$release_dir/scripts/f3-export-dashboard-snapshot.py" "$prod_db")
    if [[ -z $dashboard_snapshot ]]; then
      dashboard_snapshot='{"generatedAt":0,"devices":[],"receipts":[],"fiatHistory":[],"rebalanceJobs":[],"marketObservations":[],"analyticsFees":[]}'
    fi
    temporary_dashboard=$(mktemp "$app_root/dashboard-snapshot.XXXXXX")
    printf '%s\n' "$dashboard_snapshot" > "$temporary_dashboard"
    chmod 644 "$temporary_dashboard"
    mv -f "$temporary_dashboard" "$app_root/dashboard-snapshot.json"
    python3 - "$app_root/dashboard-snapshot.json" "$app_root/operational-health.json" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as source:
    snapshot = json.load(source)
health = snapshot.get("operationalHealth") or {}
with open(sys.argv[2], "w", encoding="utf-8") as target:
    json.dump(health, target, ensure_ascii=False, separators=(",", ":"))
PY
    chmod 644 "$app_root/operational-health.json"
    web_extras=$(python3 "$release_dir/scripts/f3-export-web-extras.py" "$prod_db")
    if [[ -n $web_extras ]]; then
      temporary_extras=$(mktemp "$app_root/web-extras.XXXXXX")
      printf '%s\n' "$web_extras" > "$temporary_extras"
      chmod 644 "$temporary_extras"
      mv -f "$temporary_extras" "$app_root/web-extras.json"
      python3 - "$app_root/web-extras.json" "$app_root/cooperative.json" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as source:
    extras = json.load(source)
with open(sys.argv[2], "w", encoding="utf-8") as target:
    json.dump(extras.get("cooperative") or {}, target, ensure_ascii=False, separators=(",", ":"))
PY
      chmod 644 "$app_root/cooperative.json"
    fi
    core_env="$app_root/core.env"
    existing_core_dry=$(sed -n 's/^CORE_AUTOTRADE_DRY_RUN=//p' "$core_env" 2>/dev/null | tail -1 | tr -d '\r')
    existing_core_dry=${existing_core_dry:-true}
    magda_token=""
    magda_read_token=""
    if [[ -r /opt/magda-bot/.env ]]; then
      magda_token=$(sed -n 's/^[[:space:]]*MAGDA_BRIDGE_TOKEN=//p' /opt/magda-bot/.env | tail -n 1 | tr -d '\r')
      magda_token=${magda_token#\"}
      magda_token=${magda_token%\"}
      magda_read_token=$(sed -n 's/^[[:space:]]*MAGDA_BRIDGE_READ_TOKEN=//p' /opt/magda-bot/.env | tail -n 1 | tr -d '\r')
      magda_read_token=${magda_read_token#\"}
      magda_read_token=${magda_read_token%\"}
    fi
    temporary_core=$(mktemp "$app_root/core.env.XXXXXX")
    {
      printf 'LOCAL_ENCRYPTION_KEY=%s\n' "$local_key"
      printf 'QVA_TOKEN_CIPHERTEXT=%s\n' "$encrypted_token"
      printf 'QVAPAY_API_BASE_URL=%s\n' "${QVAPAY_API_BASE_URL:-https://api.qvapay.com}"
      printf 'CORE_AUTOTRADE=true\n'
      printf 'CORE_AUTOTRADE_DRY_RUN=%s\n' "$existing_core_dry"
      printf 'NOTIFIER_URL=http://notifier:8092\n'
      printf 'NOTIFIER_INTERNAL_TOKEN=%s\n' "$notifier_secret"
      printf 'HUNTER_FEED_TOKEN=%s\n' "$hunter_feed_secret"
      printf 'CORE_INGEST_ENABLED=true\n'
      printf 'MAGDA_BRIDGE_SOCKET=%s\n' "${MAGDA_BRIDGE_SOCKET:-/run/magda-bot/fiat.sock}"
      if [[ -n $magda_token ]]; then
        printf 'MAGDA_BRIDGE_TOKEN=%s\n' "$magda_token"
      fi
      if [[ -n $magda_read_token ]]; then
        printf 'MAGDA_BRIDGE_READ_TOKEN=%s\n' "$magda_read_token"
      fi
      printf 'MAGDA_BRIDGE_POLL_MS=%s\n' "${MAGDA_BRIDGE_POLL_MS:-1000}"
      printf 'MAGDA_BRIDGE_STALE_MS=%s\n' "${MAGDA_BRIDGE_STALE_MS:-30000}"
    } > "$temporary_core"
    chmod 600 "$temporary_core"
    mv -f "$temporary_core" "$core_env"
    export F3_CORE_ENV="$core_env"
    hunter_enabled=true
    unset local_key encrypted_token encrypted_app_id encrypted_app_secret edge_password trusted_origin hunter_feed_secret magda_token magda_read_token
  fi
fi
# El notifier necesita Telegram y credenciales de panel para el bot. Se
# combinan con el env_file de VAPID y se mantienen en un archivo 600.
notifier_env="$app_root/notifier.env"
if [[ -r $prod_env ]]; then
  telegram_token=$(sed -n 's/^TELEGRAM_BOT_TOKEN=//p' "$prod_env" | tail -1 | tr -d '\r')
  telegram_chat=$(sed -n 's/^TELEGRAM_ADMIN_CHAT_ID=//p' "$prod_env" | tail -1 | tr -d '\r')
  edge_password=$(sed -n 's/^DASHBOARD_ADMIN_PASSWORD=//p' "$prod_env" | tail -1 | tr -d '\r')
  notifier_origin=$(sed -n 's/^DASHBOARD_TRUSTED_ORIGIN=//p' "$prod_env" | tail -1 | tr -d '\r')
  notifier_origin=${notifier_origin#\"}
  notifier_origin=${notifier_origin%\"}
  notifier_origin=${notifier_origin:-https://qvapply.honux.tech}
  temporary_notifier=$(mktemp "$app_root/notifier.env.XXXXXX")
  cat "$push_env" > "$temporary_notifier"
  if [[ -n $telegram_token ]]; then printf 'TELEGRAM_BOT_TOKEN=%s\n' "$telegram_token" >> "$temporary_notifier"; fi
  if [[ -n $telegram_chat ]]; then
    printf 'TELEGRAM_CHAT_ID=%s\n' "$telegram_chat" >> "$temporary_notifier"
    printf 'TELEGRAM_ADMIN_CHAT_ID=%s\n' "$telegram_chat" >> "$temporary_notifier"
  fi
  printf 'TELEGRAM_POLLING_ENABLED=true\n' >> "$temporary_notifier"
  printf 'TELEGRAM_WEBHOOK_ENABLED=false\n' >> "$temporary_notifier"
  printf 'NOTIFIER_DRY_RUN=false\n' >> "$temporary_notifier"
  printf 'EDGE_URL=http://edge:8093\n' >> "$temporary_notifier"
  printf 'EDGE_ORIGIN=%s\n' "$notifier_origin" >> "$temporary_notifier"
  printf 'EDGE_ADMIN_PASSWORD=%s\n' "$edge_password" >> "$temporary_notifier"
  printf 'NOTIFIER_INTERNAL_TOKEN=%s\n' "$notifier_secret" >> "$temporary_notifier"
  chmod 600 "$temporary_notifier"
  mv -f "$temporary_notifier" "$notifier_env"
  export F3_NOTIFIER_ENV="$notifier_env"
  unset telegram_token telegram_chat edge_password notifier_origin
fi

export F3_HUNTER_ENV="$hunter_env"
export F3_HUNTER_DATA_DIR="$hunter_data_dir"
export F3_HUNTER_CONFIG_FILE="$hunter_data_dir/hunter-config.json"
export F3_CORE_CONFIG_FILE="$hunter_data_dir/core-config.json"
export F3_EDGE_ENV="$app_root/edge.env"
if [[ -s "$app_root/operators.json" ]]; then
  export F3_OPERATORS_FILE="$app_root/operators.json"
fi
if [[ -s "$app_root/chat-threads.json" ]]; then
  export F3_CHAT_THREADS_FILE="$app_root/chat-threads.json"
fi
if [[ -s "$app_root/mobile-auth.json" ]]; then
  export F3_MOBILE_AUTH_FILE="$app_root/mobile-auth.json"
fi
if [[ -s "$app_root/dashboard-snapshot.json" ]]; then
  export F3_DASHBOARD_SNAPSHOT_FILE="$app_root/dashboard-snapshot.json"
fi
if [[ -s "$app_root/operational-health.json" ]]; then
  export F3_OPERATIONAL_HEALTH_FILE="$app_root/operational-health.json"
fi
if [[ -s "$app_root/web-extras.json" ]]; then
  export F3_WEB_EXTRAS_FILE="$app_root/web-extras.json"
fi
if [[ -s "$app_root/cooperative.json" ]]; then
  export F3_COOPERATIVE_FILE="$app_root/cooperative.json"
fi
install -d -m 755 "$app_root/market-icons"
chown 65532:65532 "$app_root/market-icons" 2>/dev/null || true

ln -sfn "$release_dir" "$app_root/current.next"
mv -Tf "$app_root/current.next" "$app_root/current"

started=true
if [[ $hunter_enabled == true ]]; then
  if ! compose_for "$compose_file" --profile hunter --profile notifier --profile edge up -d --remove-orphans; then
    started=false
  fi
else
  echo "Hunter deshabilitado: no hay token QvaPay utilizable." >&2
  if ! compose_for "$compose_file" --profile notifier --profile edge up -d --remove-orphans; then
    started=false
  fi
fi

healthy=false
for _ in {1..60}; do
  [[ $started == true ]] || break
  if curl --fail --silent --show-error --max-time 3 \
      "http://127.0.0.1:${shadow_port}/healthz" >/dev/null \
    && curl --fail --silent --show-error --max-time 3 \
      "http://127.0.0.1:${shadow_port}/readyz" >/dev/null; then
    if [[ $hunter_enabled != true ]]; then
      healthy=true
      break
    fi
    if curl --fail --silent --show-error --max-time 3 \
        "http://127.0.0.1:8091/healthz" >/dev/null \
      && curl --fail --silent --show-error --max-time 3 \
        "http://127.0.0.1:8091/readyz" >/dev/null \
      && curl --fail --silent --show-error --max-time 3 \
        "http://127.0.0.1:8092/healthz" >/dev/null \
      && curl --fail --silent --show-error --max-time 3 \
        "http://127.0.0.1:8093/healthz" >/dev/null; then
      healthy=true
      break
    fi
    # Hunter aún arrancando: seguir esperando, no abortar el bucle.
  fi
  sleep 2
done

if [[ $healthy != true ]]; then
  echo "La nueva release shadow no superó /healthz y /readyz." >&2
  compose_for "$compose_file" logs --no-color --tail=100 >&2 || true

  if [[ -n $previous_release && -d $previous_release && $previous_release != "$release_dir" ]]; then
    ln -sfn "$previous_release" "$app_root/current.next"
    mv -Tf "$app_root/current.next" "$app_root/current"
    F3_REVISION=$(basename "$previous_release")
    export F3_REVISION
    if compose_for "$previous_release/$compose_rel" --profile hunter --profile notifier --profile edge up -d --build --remove-orphans; then
      echo "Se restauró la release anterior: $previous_release" >&2
    else
      echo "No se pudo restaurar la release anterior: $previous_release" >&2
    fi
  else
    # `down` sin --volumes: el volumen de Postgres se conserva.
    compose_for "$compose_file" down || true
    rm -f "$app_root/current"
    echo "No había una release anterior; el shadow quedó detenido. Los volúmenes se conservan." >&2
  fi
  exit 1
fi

# Retención del despliegue: conserva la release activa y las dos anteriores
# para permitir rollback, sin acumular decenas de copias. También limpia las
# imágenes/tags antiguos y la caché de compilación para no llenar el disco.
mapfile -t releases < <(
  find "$app_root/releases" -mindepth 1 -maxdepth 1 -type d -printf '%T@ %f\n' |
    sort -rn | cut -d' ' -f2-
)
keep_releases=("$revision")
for item in "${releases[@]}"; do
  [[ $item == "$revision" ]] && continue
  (( ${#keep_releases[@]} < 3 )) || break
  keep_releases+=("$item")
done
for item in "${releases[@]}"; do
  skip=false
  for kept in "${keep_releases[@]}"; do
    [[ $item == "$kept" ]] && skip=true
  done
  [[ $skip == true ]] || rm -rf "$app_root/releases/$item"
done
while read -r tag; do
  [[ -z $tag || $tag == "<none>" || $tag == "local" ]] && continue
  skip=false
  for kept in "${keep_releases[@]}"; do
    [[ $tag == "$kept" ]] && skip=true
  done
  [[ $skip == true ]] || docker image rm "qvaapply-f3-shadow-trading-core:$tag" >/dev/null 2>&1 || true
done < <(docker image ls --format '{{.Tag}}' qvaapply-f3-shadow-trading-core 2>/dev/null)
docker image prune -f >/dev/null 2>&1 || true
docker builder prune -f --keep-storage 2GB >/dev/null 2>&1 || true

echo "trading-core shadow desplegado en $release_dir"
echo "  healthz: http://127.0.0.1:${shadow_port}/healthz"
echo "  readyz:  http://127.0.0.1:${shadow_port}/readyz"
echo "  metrics: http://127.0.0.1:${shadow_port}/metrics"
if [[ $hunter_enabled == true ]]; then
  echo "  hunter:  http://127.0.0.1:8091/metrics"
  echo "  notifier: http://127.0.0.1:8092/metrics"
  echo "  edge:     http://127.0.0.1:8093/metrics"
fi
