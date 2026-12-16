# Traspaso de ofertas bloqueadas a Magda

QvaApply F3 puede pasar a Magda una oferta que no aplica por falta de fiat o
por un límite/regla operativa. La oferta no se aplica en QvaApply y queda
excluida para que un nuevo evento no la vuelva a intentar.

## Flujo

1. `trading-core` clasifica el bloqueo. Solo los límites/reglas operativas
   (`limit_exceeded`) en mercados que Magda opera actualmente (`BANK_CUP`/CUP)
   generan un aviso con botón inline **Pasar a Magda** en Telegram y una
   tarjeta en la sección **Pasar a Magda** del panel. Los bloqueos por falta de
   capital (propio o de Magda) y los mercados no soportados no generan avisos
   ni candidatas para evitar ruido.
2. El botón del panel llama `POST /api/handoffs`; el callback de Telegram usa
   el mismo endpoint a través del edge. Edge exige sesión, Origin y CSRF, y
   llama al endpoint interno de `trading-core` con `NOTIFIER_INTERNAL_TOKEN`.
3. `trading-core` usa el socket Unix de Magda (`/run/magda-bot/fiat.sock`,
   fallback TCP `127.0.0.1:8095`) y su cliente `internal/magda` para llamar
   `POST /api/bridge/v1/handoffs` con `MAGDA_BRIDGE_TOKEN`.
4. Magda responde `pending`, `applied` o `failed`. La fila se guarda en
   `shadow.offer_handoffs` (migración `0027`) con `offer_uuid` como clave
   idempotente.
5. Mientras está `pending`/`applied`, la oferta se excluye con la fuente
   `magda_handoff` en `runtime_settings`; el core refresca su caché y no la
   aplica. Un poller consulta `GET /api/bridge/v1/handoffs/{uuid}` cada 5 s y
   actualiza el estado.
6. Si Magda responde `failed`, QvaApply avisa al operador, retira solo la
   exclusión `magda_handoff` y la oferta puede reconsiderarse en QvaApply.

## Variables

En `trading-core` (`core.env`): `MAGDA_BRIDGE_SOCKET` (por defecto
`/run/magda-bot/fiat.sock`), `MAGDA_BRIDGE_TOKEN`, `MAGDA_BRIDGE_READ_TOKEN`,
`NOTIFIER_INTERNAL_TOKEN`. El montaje
`/run/magda-bot:/run/magda-bot:ro` ya está en `deploy/compose.f3-shadow.yaml`.
Los tokens los copia el despliegue desde `/opt/magda-bot/.env` y nunca se
registran.

## Endpoints

- `POST /api/handoffs` (panel/Telegram): `{ "offerUuid": "...", "reason": "fiat_insufficient" }`.
- `GET /api/handoffs/candidates?limit=20` (panel): candidatas recientes con su
  estado de traspaso.
- `POST /internal/handoffs` (solo red shadow, `X-Internal-Token`).

Si Magda no está configurada, el flujo de fiat combinado y shadow mode siguen
funcionando sin traspasos.
