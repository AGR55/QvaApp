import React, { useMemo, useState } from "react";
import { AlertOctagon, Pause, Play } from "lucide-react";
import {
  Freshness,
  List,
  Panel,
  Skeleton,
  ViewHead,
} from "../components/common.jsx";
import { money } from "../lib/format.js";
import { requestJson } from "../lib/http.js";
import { Button } from "../components/ui.jsx";

export function Cockpit({ data, label, unit, onChanged, resources }) {
  const first = data.rankings.potential?.[0];
  const applyReadyAt = data.state.mutationBudget?.applyReadyAt ?? 0;
  const priceDeviationGroups = useMemo(() => {
    const groups = new Map();
    for (const item of data.priceAlerts?.items ?? []) {
      const group = groups.get(item.coin) ?? {
        coin: item.coin,
        label: item.label,
        currency: item.currency,
        items: [],
      };
      group.items.push(item);
      groups.set(item.coin, group);
    }
    return [...groups.values()];
  }, [data.priceAlerts]);
  const deviationText = (item) =>
    item.valid
      ? `${item.percent >= 0 ? "+" : ""}${item.percent.toFixed(1)}%`
      : "—";
  const [status, setStatus] = useState("");
  const control = async (change) => {
    setStatus("Aplicando control…");
    try {
      await requestJson("/api/control", {
        method: "PUT",
        headers: { "content-type": "application/json" },
        body: JSON.stringify(change),
      });
      setStatus("Control aplicado y auditado.");
      await onChanged();
    } catch (error) {
      setStatus(error instanceof Error ? error.message : "No se pudo aplicar.");
    }
  };
  return (
    <div className="page-stack">
      <ViewHead
        title="Cockpit"
        description="Estado operativo, liquidez y límites en una sola lectura."
      />
      <section className="control-deck" aria-label="Controles operativos">
        <div>
          <span className={`live ${data.state.paused ? "offline" : ""}`} />{" "}
          <strong>
            {data.state.paused
              ? "Automatización pausada"
              : "Automatización activa"}
          </strong>
          <small>{data.state.paused ? "Inactivo" : "Activo"}</small>
        </div>
        <Button
          variant="outline"
          onClick={() => control({ paused: !data.state.paused })}
        >
          {data.state.paused ? <Play /> : <Pause />}
          {data.state.paused ? "Reanudar" : "Pausar"}
        </Button>
        <Button
          variant="destructive"
          className={
            data.risk.usage.emergencyStop ? "emergency active" : "emergency"
          }
          onClick={() =>
            control({ emergencyStop: !data.risk.usage.emergencyStop })
          }
        >
          <AlertOctagon />
          {data.risk.usage.emergencyStop
            ? "Desbloquear emergencia"
            : "Parada de emergencia"}
        </Button>
      </section>
      {status ? (
        <p className="detail" role="status" aria-live="polite">
          {status}
        </p>
      ) : null}
      <div className="freshness-row">
        <Freshness
          label="Balance"
          state={resources.balance}
          cachedAt={data.freshness?.balance}
        />
        <Freshness
          label="Ofertas"
          state={resources.ownOffers}
          cachedAt={data.freshness?.ownOffers}
        />
      </div>
      {resources.balance?.loading && !data.freshness?.balance ? (
        <Skeleton label="Consultando balance" />
      ) : null}
      <div className="market-grid">
        {data.markets.map((market) => {
          const availability = data.availability.fiat[market.code] || {},
            rate = data.strategy.buyMax[market.code] || market.buyMaxRate;
          return (
            <article className="market-card" key={market.code}>
              <span>
                {market.label} · {market.currency}
              </span>
              <strong>
                {money(availability.available)} {market.currency}
              </strong>
              <p>
                Comprable ≈{" "}
                <b>{money(rate ? availability.available / rate : 0)} QUSD</b>
              </p>
              <small>
                <span>{money(availability.committed)} comprometidos</span>
                <span>límite {money(rate, unit(market.code) === "USD" ? 4 : 2)}</span>
              </small>
            </article>
          );
        })}
      </div>
      <Panel
        title="Desvíos vs mediana"
        description={`Umbral ${data.priceAlerts?.percent ?? 3}% · verde dentro o a favor, rojo en contra${data.priceAlerts?.enabled === false ? " · avisos pausados" : ""}`}
        wide
      >
        <div className="market-grid">
          {priceDeviationGroups.map((group) => (
            <article className="market-card" key={group.coin}>
              <span>
                {group.label || label(group.coin)} · {group.currency}
              </span>
              {group.items.map((item) => (
                <p key={item.side}>
                  {item.side === "buy" ? "Compra" : "Venta"}{" "}
                  <b
                    className={
                      item.status === "red"
                        ? "negative-value"
                        : "positive-value"
                    }
                  >
                    {deviationText(item)}
                  </b>
                  <small>
                    {item.valid
                      ? ` vs ${money(item.reference, unit(item.coin) === "USD" ? 4 : 2)} · ${item.count} ${item.count === 1 ? "oferta" : "ofertas"}`
                      : " · sin mediana"}
                  </small>
                </p>
              ))}
            </article>
          ))}
          {!priceDeviationGroups.length ? (
            <article className="market-card">
              <span>Sin datos</span>
              <strong>Esperando ofertas del mercado</strong>
            </article>
          ) : null}
        </div>
      </Panel>
      <Panel
        title="Consumo de límites globales"
        wide
      >
        <div className="risk-meter-grid">
          <RiskMeter
            label="Exposición simultánea"
            value={data.risk.usage.exposureQusd}
            maximum={data.risk.limits.maxConcurrentQusdExposure}
            unit="QUSD"
          />
          <RiskMeter
            label="Volumen aplicado hoy"
            value={data.risk.usage.dailyAppliedQusd}
            maximum={data.risk.limits.maxDailyAppliedQusd}
            unit="QUSD"
          />
          <RiskMeter
            label="Operaciones activas"
            value={data.risk.usage.activeOperations}
            maximum={data.risk.limits.maxConcurrentOperations}
            unit=""
          />
          <RiskMeter
            label="Reserva mínima"
            value={data.availability.qusd.reported}
            maximum={data.risk.limits.minQusdReserve}
            unit="QUSD"
            inverse
          />
        </div>
      </Panel>
      <Panel
        title="Cobertura del escáner"
        wide
      >
        <div className="market-grid">
          {(data.state.scanCoverage?.markets || []).map((market) => (
            <article className="market-card" key={market.coin}>
              <span>
                {label(market.coin)} ·{" "}
                {market.sides
                  .map((side) => (side === "sell" ? "compras" : "ventas"))
                  .join(" + ")}
              </span>
              <strong>{market.total} ofertas revisadas</strong>
              <p>
                <b>{market.eligible} elegibles</b> · {market.blocked} bloqueadas
              </p>
              <small>
                Última cobertura{" "}
                {new Date(data.state.scanCoverage.at).toLocaleTimeString(
                  "es-CU",
                )}
              </small>
            </article>
          ))}
          {!data.state.scanCoverage?.markets?.length ? (
            <article className="market-card">
              <span>Sin ronda registrada</span>
              <strong>Esperando al escáner</strong>
              <small>Se conservará aquí la última lectura completa.</small>
            </article>
          ) : null}
          <article className="market-card">
            <span>Presupuesto de aplicación</span>
            <strong>
              {Date.now() >= applyReadyAt ? "Disponible" : "En espera segura"}
            </strong>
            <p>
              {Date.now() >= applyReadyAt
                ? "Puede aplicar a una oportunidad"
                : `Disponible en ${Math.ceil((applyReadyAt - Date.now()) / 1000)} s`}
            </p>
          </article>
        </div>
      </Panel>
      <div className="dashboard-grid">
        <Panel title="Oportunidades priorizadas">
          <List
            empty="Sin oportunidades por ahora."
            rows={data.rankings.potential}
            render={(item) =>
              `${label(item.buy)} → ${label(item.sell)} · +${money(item.profit, 4)} ${unit(item.sell)}`
            }
          />
        </Panel>
        <Panel title="Rotación · 24 h">
          <List
            empty="Sin rotación registrada."
            rows={data.rankings.rotation}
            render={(item) =>
              `${item.label} · ${item.eligible} candidatas · ${item.observed} observadas`
            }
          />
        </Panel>
        <Panel title="Alertas operativas" wide>
          <List
            empty="Sin alertas."
            rows={data.alerts}
            render={(item) => item.reason || item.detail}
          />
        </Panel>
      </div>
    </div>
  );
}

function RiskMeter({ label, value, maximum, unit, inverse = false }) {
  const raw = maximum > 0 ? value / maximum : value > 0 ? 1 : 0;
  const percent = Math.max(0, Math.min(100, raw * 100));
  const danger = inverse ? value < maximum : value >= maximum;
  return (
    <div className={`risk-meter ${danger ? "at-limit" : ""}`}>
      <span>{label}</span>
      <strong>
        {money(value)} {unit}
      </strong>
      <small>
        de {money(maximum)} {unit}
      </small>
      <div
        aria-label={`${label}: ${money(percent)} por ciento`}
        role="progressbar"
        aria-valuemin="0"
        aria-valuemax="100"
        aria-valuenow={percent}
      >
        <i style={{ width: `${percent}%` }} />
      </div>
    </div>
  );
}
