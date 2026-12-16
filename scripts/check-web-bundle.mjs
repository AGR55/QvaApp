import { readFile, readdir } from "node:fs/promises";
import { gzipSync } from "node:zlib";
import { join } from "node:path";

// Presupuesto del JavaScript que se descarga antes de pintar el panel. Cuenta
// el entry y todo chunk que este importe de forma estática; los `import(...)`
// dinámicos de las features quedan fuera. Si un vendor compartido se cuela en
// el entry, el total sube y este check falla.
const directory = "public/dashboard";
const entry = "app.js";
const initialGzipBudget = 96 * 1024;

const names = new Set(await readdir(directory));

function staticImports(source) {
  const imports = new Set();
  const patterns = [
    /(?:^|[;\n])import\s*["']\.\/([^"']+)["']/g,
    /(?:^|[;\n])import\s*[^;\n]*?from\s*["']\.\/([^"']+)["']/g,
  ];
  for (const pattern of patterns) {
    for (const match of source.matchAll(pattern)) imports.add(match[1]);
  }
  return imports;
}

async function gzipSize(name) {
  const raw = await readFile(join(directory, name));
  return gzipSync(raw).length;
}

const seen = new Set();
const queue = [entry];
const initial = [];
while (queue.length > 0) {
  const name = queue.shift();
  if (seen.has(name)) continue;
  seen.add(name);
  if (!names.has(name)) throw new Error(`falta el asset ${name}`);
  initial.push(name);
  const source = await readFile(join(directory, name), "utf8");
  for (const dependency of staticImports(source)) queue.push(dependency);
}

let total = 0;
const rows = [];
for (const name of initial.sort()) {
  const size = await gzipSize(name);
  total += size;
  rows.push({ name, size });
}

const charts = [...names].filter((name) => name.startsWith("charts-") && name.endsWith(".js"));
if (charts.length === 0) throw new Error("no se generó el chunk lazy de gráficas");
if (initial.some((name) => name.startsWith("charts-"))) {
  throw new Error("el chunk de gráficas se carga de forma estática");
}
if (initial.length < 2) {
  throw new Error("se esperaba separar React en su propio chunk de vendor");
}

console.log("Bundle inicial (gzip):");
for (const row of rows) console.log(`  ${(row.size / 1024).toFixed(1).padStart(6)} kB  ${row.name}`);
console.log(`  ${(total / 1024).toFixed(1).padStart(6)} kB  total`);
console.log(`  ${(initialGzipBudget / 1024).toFixed(0).padStart(6)} kB  presupuesto`);

if (total > initialGzipBudget) {
  throw new Error(`el bundle inicial pesa ${(total / 1024).toFixed(1)} kB gzip; el presupuesto es ${(initialGzipBudget / 1024).toFixed(0)} kB`);
}
console.log("web-bundle: OK");
