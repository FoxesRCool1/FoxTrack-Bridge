// Pieces of the dashboard that were wrong and are now pinned: the alarm list on
// a printer card (each code once, "and N more" opens), the error line that no
// longer repeats the alarms, and the Ctrl+K command menu using the Settings
// nav's own list. Runs the real functions cut out of ui.html, as
// settings-nav.test.mjs does.
//
// Run: node --test web/tests/
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';

const html = readFileSync(new URL('../ui.html', import.meta.url), 'utf8');
const menu = readFileSync(new URL('../features/05-command-menu.js', import.meta.url), 'utf8');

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

function cardCtx() {
  const ctx = {
    BAMBU_HMS_WIKI: 'https://wiki.example/',
    escHtml: s => String(s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/"/g, '&quot;'),
    fill: (t, ...v) => t.replace(/\{(\d)\}/g, (_, i) => v[i]),
    renderPrinters() {},
    decodePrinterId: s => s,
    alarmsExpanded: {},
  };
  vm.createContext(ctx);
  vm.runInContext(['errorLineShown', 'alarmsInnerHTML', 'toggleAlarmsEncoded'].map(extractFunction).join('\n'), ctx);
  return ctx;
}

const alarm = (code, message, severity = 'common') => ({ source: 'hms', code, message, severity });

test('an alarm shows its code once, and a "more" button opens the rest', () => {
  const c = cardCtx();
  const alarms = [alarm('0300_0001', 'Nozzle is hot'), alarm('0300_0002', 'Camera lost 0300_0002'), alarm('0300_0003', ''), alarm('0300_0004', 'AMS humidity')];
  const closed = c.alarmsInnerHTML(alarms, false, 'p1');
  assert.equal((closed.match(/<p /g) || []).length, 3, 'three lines while closed');
  assert.match(closed, /<button[^>]*onclick="toggleAlarmsEncoded\('p1'\)"[^>]*>and 1 more<\/button>/);
  // The text that already holds its code does not get the code again.
  assert.equal((closed.replace(/<[^>]*>/g, '').match(/0300_0002/g) || []).length, 1, 'once in the visible text');
  const open = c.alarmsInnerHTML(alarms, true, 'p1');
  assert.equal((open.match(/<p /g) || []).length, 4, 'every alarm once open');
  assert.match(open, />Show fewer<\/button>/);
  assert.doesNotMatch(c.alarmsInnerHTML(alarms.slice(0, 3), false, 'p1'), /<button/);
});

test('the plain error line stays out of the way while alarms say the same thing', () => {
  const c = cardCtx();
  const a = [alarm('0300_0001', 'Nozzle is hot')];
  assert.equal(c.errorLineShown('error', '50348044', a), false);
  assert.equal(c.errorLineShown('error', '50348044', []), true);
  assert.equal(c.errorLineShown('disconnected', 'dial tcp: refused', a), true, 'a connection error is not an alarm');
  assert.equal(c.errorLineShown('idle', '', a), false);
});

test('the command menu lists Settings sections from the nav, not the raw list', () => {
  assert.match(menu, /settingsNavGroups\(SETTINGS_TABS, settingsNavOpts\(\)\)/);
  assert.doesNotMatch(menu, /for \(const t of SETTINGS_TABS\)/);
});

test('Advanced mode is kept on this device', () => {
  assert.match(html, /localStorage\.getItem\(ADVANCED_MODE_KEY\) === '1'/);
  assert.match(html, /localStorage\.setItem\(ADVANCED_MODE_KEY, advancedMode \? '1' : '0'\)/);
});
