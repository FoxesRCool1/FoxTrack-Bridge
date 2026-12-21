// Every sentence the dashboard builds with fill('…{0}…') must be in
// web/i18n/_source.json, and every language file must carry every source line.
// Joining text with + hides it from translation, so fill() is the only way to
// put a value inside a sentence.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync, readdirSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';

const web = join(dirname(fileURLToPath(import.meta.url)), '..');
const norm = s => s.replace(/\s+/g, ' ').trim();
const source = JSON.parse(readFileSync(join(web, 'i18n', '_source.json'), 'utf8'));
const sourceSet = new Set(source.map(norm));
const LANGS = ['de', 'es', 'fr', 'it', 'nl', 'pt'];

function uiFiles() {
    const files = ['ui.html', 'share.html', 'login.html'].map(f => join(web, f));
    for (const f of readdirSync(join(web, 'features'))) if (f.endsWith('.js')) files.push(join(web, 'features', f));
    return files;
}

// The first argument of each fill( call, when it is a plain string literal.
function fillLiterals(text) {
    const out = [];
    const re = /\bfill\(\s*(['"])((?:\\.|(?!\1)[^\\\n])*)\1/g;
    let m;
    while ((m = re.exec(text))) {
        const lit = m[2].replace(/\\(['"\\])/g, '$1');
        if (/[A-Za-z]/.test(lit.replace(/\{\d\}/g, ''))) out.push(lit);
    }
    return out;
}

test('every fill() sentence is in _source.json', () => {
    const missing = [];
    for (const f of uiFiles()) {
        for (const lit of fillLiterals(readFileSync(f, 'utf8'))) {
            if (!sourceSet.has(norm(lit))) missing.push(f.slice(web.length + 1) + ': ' + lit);
        }
    }
    assert.deepEqual(missing, [], 'add these to web/i18n/_source.json and every language file');
});

test('every language file has every source line', () => {
    for (const lang of LANGS) {
        const dict = JSON.parse(readFileSync(join(web, 'i18n', lang + '.json'), 'utf8'));
        const missing = source.filter(s => !(s in dict));
        const empty = Object.entries(dict).filter(([, v]) => typeof v !== 'string' || !v.trim()).map(([k]) => k);
        assert.deepEqual(missing, [], lang + ' is missing lines');
        assert.deepEqual(empty, [], lang + ' has empty lines');
    }
});

test('no retired setup wording is left in the Bridge files', () => {
    const banned = [/sync field/i, /A1 and P1 only/i, /Pro feature/i, /Connect FoxTrack/i, /\bbound to this Bambu account\b/i];
    const files = [...uiFiles(), join(web, '..', 'README.md'), join(web, '..', 'docs', 'foxtrack.md'), join(web, '..', 'ai', 'help_topics.go')];
    const hits = [];
    for (const f of files) {
        const text = readFileSync(f, 'utf8');
        for (const re of banned) if (re.test(text)) hits.push(f.slice(web.length - 3) + ': ' + re);
    }
    assert.deepEqual(hits, []);
});
