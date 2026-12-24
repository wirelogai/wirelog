import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";

// The server's dashboards and those of the CLI draw the same charts.
const scripts = ["../public/dashboard.js", "../tools/cli/internal/dashboard/assets/app.js"];

function chartOptionOf(script) {
  const source = fs.readFileSync(new URL(script, import.meta.url), "utf8");
  const exported = source.replace(/^  boot\(\);$/m, "  globalThis.chartOption = chartOption;");
  assert.notEqual(exported, source);
  const context = vm.createContext({
    document: {getElementById: () => ({textContent: "{}"})},
    localStorage: {getItem: () => null},
    window: {addEventListener() {}},
    Intl,
  });
  vm.runInContext(exported, context);
  return (card, series) => JSON.parse(JSON.stringify(context.chartOption(card, series)));
}

function funnel(columns, rows) {
  return [{
    name: "",
    response: {
      mode: "funnel",
      columns,
      rows: rows.map(row => Object.fromEntries(columns.map((column, i) => [column, row[i]]))),
      metadata: {funnel_steps: ["signup", "activate", "purchase"]},
    },
  }];
}

for (const script of scripts) {
  const chartOption = chartOptionOf(script);

  test(`${script}: a funnel shows how many reached each step`, () => {
    // 10 signed up, 4 of them activated, and 3 of those purchased.
    const option = chartOption({viz: "funnel"}, funnel(["level", "users"], [[1, 6], [2, 1], [3, 3]]));
    assert.deepEqual(option.series[0].data, [
      {name: "signup", value: 10},
      {name: "activate", value: 4},
      {name: "purchase", value: 3},
    ]);
  });

  test(`${script}: a step nobody stopped at, or nobody reached, is still drawn`, () => {
    const values = rows => chartOption({viz: "funnel"}, funnel(["level", "users"], rows)).series[0].data.map(point => point.value);
    assert.deepEqual(values([[1, 5], [3, 2]]), [7, 2, 2]);
    assert.deepEqual(values([[1, 5]]), [5, 0, 0]);
    assert.deepEqual(values([]), [0, 0, 0]);
  });

  test(`${script}: a funnel with by shows each group on its own`, () => {
    const rows = [["ios", 1, 1], ["web", 1, 4], ["web", 3, 2]];
    const option = chartOption({viz: "funnel"}, funnel(["_platform", "level", "users"], rows));
    assert.deepEqual(option.xAxis.data, ["signup", "activate", "purchase"]);
    assert.deepEqual(option.series.map(s => [s.name, s.data]), [["web", [6, 2, 2]], ["ios", [1, 0, 0]]]);

    const many = Array.from({length: 12}, (_, i) => [`country${i}`, 2, 1]);
    const folded = chartOption({viz: "funnel"}, funnel(["_country", "level", "users"], many)).series;
    assert.equal(folded.length, 9);
    assert.deepEqual([folded[8].name, folded[8].data], ["4 more", [4, 4, 0]]);
  });
}
