// The FoxTrack link check does not run while the tab is hidden, and runs once
// when the tab is shown again. Runs the real function cut out of ui.html.
//
// Run: node --test web/tests/
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';

const html = readFileSync(new URL('../ui.html', import.meta.url), 'utf8');

function extractFunction(name) {
  const start = html.indexOf(`function ${name}(`);
  assert.ok(start >= 0, `${name} not found in ui.html`);
  let depth = 0;
  for (let i = html.indexOf('{', html.indexOf(')', start)); i < html.length; i++) {
    if (html[i] === '{') depth++;
    else if (html[i] === '}' && --depth === 0) return html.slice(start, i + 1);
  }
  assert.fail(`unbalanced braces in ${name}`);
}

function run({ hidden, linked, lastCheckAgoMs = Infinity }) {
  let checks = 0;
  const ctx = vm.createContext({
    document: { hidden },
    Date,
    foxtrackLastCheckAt: Date.now() - lastCheckAgoMs,
    foxtrackLinked: () => linked,
    checkFoxTrack: () => { checks++; },
  });
  vm.runInContext(extractFunction('foxtrackLinkTick').replace(/^/, '') + '; foxtrackLinkTick();', ctx);
  return checks;
}

test('the 5-minute check skips a hidden tab', () => {
  assert.equal(run({ hidden: true, linked: true }), 0);
});

test('the 5-minute check runs in a visible tab with a token', () => {
  assert.equal(run({ hidden: false, linked: true }), 1);
});

test('no token, no check', () => {
  assert.equal(run({ hidden: false, linked: false }), 0);
});

test('the interval and the visibility handler both go through the tick', () => {
  assert.match(html, /setInterval\(foxtrackLinkTick, 300000\)/);
  assert.match(html, /visibilitychange[\s\S]{0,300}foxtrackLinkTick\(\)/);
});

test('a tab shown again within a minute of the last check does not check again', () => {
  assert.equal(run({ hidden: false, linked: true, lastCheckAgoMs: 10_000 }), 0);
  assert.equal(run({ hidden: false, linked: true, lastCheckAgoMs: 61_000 }), 1);
});
