-- Visibilidad de queries. La extensión se instala aquí; para que la vista
-- responda, el contenedor Postgres debe arrancar con
-- shared_preload_libraries=pg_stat_statements (ver compose.f3-shadow.yaml).
CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
