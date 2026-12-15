#!/usr/bin/env bash
# Copia consistente del PostgreSQL shadow de QvaApply.
#
# La producción usa las rutas y el contenedor por defecto. Los tests pueden
# sobrescribirlos con F3_POSTGRES_*.
set -Eeuo pipefail

container="${F3_POSTGRES_CONTAINER:-qvaapply-f3-shadow-postgres}"
user="${F3_POSTGRES_USER:-qvaapply}"
database="${F3_POSTGRES_DB:-qvaapply}"
backup_dir="${F3_POSTGRES_BACKUP_DIR:-/opt/qvaapply/data/backups/postgres}"
retention_days="${F3_POSTGRES_BACKUP_RETENTION_DAYS:-14}"
retention_count="${F3_POSTGRES_BACKUP_RETENTION_COUNT:-7}"

if ! docker inspect "$container" >/dev/null 2>&1; then
  echo "backup PostgreSQL: contenedor $container no encontrado" >&2
  exit 1
fi
install -d -m 0700 "$backup_dir"
exec 9>"$backup_dir/.backup.lock"
flock -n 9 || exit 0

timestamp=$(date -u +%Y%m%dT%H%M%SZ)
temporary="$backup_dir/.qvaapply-$timestamp.dump"
destination="$backup_dir/qvaapply-$timestamp.dump"
rm -f "$temporary"
trap 'rm -f "$temporary"' EXIT

# El contenedor ya tiene POSTGRES_PASSWORD; se usa para no depender de trust.
docker exec "$container" sh -c \
  'PGPASSWORD="$POSTGRES_PASSWORD" pg_dump -U "$1" -d "$2" -Fc -Z 6 --no-owner --no-privileges' \
  _ "$user" "$database" > "$temporary"

# Un dump vacío o corrupto no debe sustituir al último respaldo válido.
[[ -s $temporary ]] || { echo "backup PostgreSQL: dump vacío" >&2; exit 1; }
docker run --rm -i postgres:16 pg_restore --list < "$temporary" >/dev/null

chmod 600 "$temporary"
mv "$temporary" "$destination"
trap - EXIT

find "$backup_dir" -maxdepth 1 -type f -name 'qvaapply-*.dump' -mtime "+$retention_days" -delete
mapfile -t backups < <(
  find "$backup_dir" -maxdepth 1 -type f -name 'qvaapply-*.dump' -printf '%T@ %p\n' |
    sort -rn | cut -d' ' -f2-
)
if (( ${#backups[@]} > retention_count )); then
  printf '%s\0' "${backups[@]:retention_count}" | xargs -0 -r rm -f
fi
printf 'backup PostgreSQL: %s (%s bytes)\n' "$destination" "$(stat -c %s "$destination")"
