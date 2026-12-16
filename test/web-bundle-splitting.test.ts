import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const source = (path: string) =>
  readFileSync(new URL(`../web/${path}`, import.meta.url), "utf8");

test("el menú móvil carga Radix solo cuando se abre", () => {
  const main = source("main.jsx");
  assert.doesNotMatch(main, /from "\.\/components\/ui\/sheet\.tsx"/);
  assert.match(
    main,
    /lazy\(\(\) =>\s*import\("\.\/components\/mobile-nav\.jsx"\)[\s\S]*?default: module\.MobileNav/,
  );
});

test("el entry no arrastra Radix Select ni ToggleGroup", () => {
  const ui = source("components/ui.jsx");
  assert.doesNotMatch(ui, /ui\/select\.tsx/);
  assert.doesNotMatch(ui, /ui\/toggle-group\.tsx/);
});
