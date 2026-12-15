# Lectura fiat de solo lectura para Magda

Fecha: 2026-12-15

Magda necesita leer el fiat propio de QvaApply para combinarlo con el suyo.
Antes lo hacía iniciando sesión en el panel con `QVAAPPLY_EDGE_PASSWORD` y
leyendo `GET /api/config`, lo que le daba acceso de administración y exponía
toda la configuración.

Ahora QvaApply expone `GET /api/fiat` con un token dedicado de solo lectura:

```http
GET /api/fiat
Authorization: Bearer <EDGE_FIAT_READ_TOKEN>
```

Respuesta `200`:

```json
{
  "data": {
    "version": 912,
    "markets": [
      {
        "code": "BANK_CUP",
        "currency": "CUP",
        "fiatBalance": 84022.4
      }
    ]
  }
}
```

- `version` es la revisión de configuración (avanza con los cambios de fiat).
- Solo devuelve `code`, `currency` y `fiatBalance`; no incluye tasas, riesgo,
  datos de cobro, etiquetas ni permite mutaciones.
- No acepta cookies de sesión ni `Origin`. Otros métodos responden `405` y el
  token ausente o incorrecto responde `401`.
- El token se guarda en `/opt/qvaapply-f3-shadow/fiat-read.token` (modo `600`)
  en la VPS y el despliegue lo inyecta como `EDGE_FIAT_READ_TOKEN`. Debe tener
  al menos 32 caracteres; el despliegue genera uno aleatorio de 64 hex si no
  existe.
- Magda usa `QVAAPPLY_FIAT_READ_TOKEN` y ya no necesita
  `QVAAPPLY_EDGE_PASSWORD` ni `QVAAPPLY_EDGE_ORIGIN`.

Para rotarlo: generar un token nuevo, actualizar Magda y luego reemplazar
`fiat-read.token`; el siguiente despliegue propaga el valor al edge.
