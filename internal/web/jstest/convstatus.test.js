'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const CS = require('../static/convstatus.js');

const empty = () => ({ sweptAt: 0, ids: {} });
const W = (ids, sweptAt = 0) => ({ sweptAt, ids });

test('load returns empty watch for missing, invalid, wrong shape, throwing', () => {
  const mk = (v) => ({ getItem: () => v });
  assert.deepEqual(CS.load(mk(null), 'k'), empty());
  assert.deepEqual(CS.load(mk('{bad'), 'k'), empty());
  assert.deepEqual(CS.load(mk('{"ids":5}'), 'k'), empty());
  assert.deepEqual(CS.load({ getItem: () => { throw new Error('x'); } }, 'k'), empty());
});

test('save/load round trip; save swallows errors', () => {
  const m = {};
  const st = { getItem: (k) => (k in m ? m[k] : null), setItem: (k, v) => { m[k] = v; } };
  const w = W({ a: { state: 'working', checkedAt: 5 } }, 9);
  CS.save(st, 'k', w);
  assert.deepEqual(CS.load(st, 'k'), w);
  CS.save({ setItem: () => { throw new Error('full'); } }, 'k', w);
});

test('apply transitions', () => {
  let w = W({ a: { state: 'working', checkedAt: 1 }, b: { state: 'input-required', checkedAt: 1 } });
  let r = CS.apply(w, { a: 'completed', b: 'failed', c: 'completed' }, 100, 1000);
  assert.equal(r.ids.a.state, 'done');
  assert.equal(r.ids.b.state, 'failed');
  assert.equal(r.ids.c, undefined);
  r = CS.apply(r, { a: 'working', b: 'completed' }, 200, 1000);
  assert.equal(r.ids.a.state, 'working');
  assert.equal(r.ids.a.checkedAt, 200);
  assert.equal(r.ids.b.state, 'failed');
  const d = CS.apply(W({ a: { state: 'done', checkedAt: 1 } }), { a: 'failed' }, 5, 1000);
  assert.equal(d.ids.a.state, 'done');
});

test('apply unknown handling', () => {
  const w = W({ a: { state: 'working', checkedAt: 1 } });
  let r = CS.apply(w, { a: 'unknown', z: 'unknown' }, 100, 1000);
  assert.equal(r.ids.a.state, 'working');
  assert.equal(r.ids.a.unknownSince, 100);
  assert.equal(r.ids.a.checkedAt, 100);
  assert.equal(r.ids.z, undefined);
  r = CS.apply(r, { a: 'unknown' }, 500, 1000);
  assert.equal(r.ids.a.unknownSince, 100);
  const gone = CS.apply(r, { a: 'unknown' }, 100 + 1001, 1000);
  assert.equal(gone.ids.a, undefined);
  const back = CS.apply(r, { a: 'working' }, 600, 1000);
  assert.equal('unknownSince' in back.ids.a, false);
});

test('apply does not mutate input', () => {
  const w = W({ a: { state: 'working', checkedAt: 1 } });
  const snap = JSON.parse(JSON.stringify(w));
  CS.apply(w, { a: 'completed', b: 'working' }, 9, 1000);
  CS.apply(w, { a: 'unknown' }, 9, 1000);
  assert.deepEqual(w, snap);
});

test('opened deletes done/failed, keeps working', () => {
  const w = W({ a: { state: 'done', checkedAt: 1 }, b: { state: 'working', checkedAt: 1 }, c: { state: 'failed', checkedAt: 1 } });
  const r = CS.opened(CS.opened(CS.opened(w, 'a'), 'b'), 'c');
  assert.deepEqual(Object.keys(r.ids), ['b']);
  assert.equal(w.ids.a.state, 'done');
});

const rows12 = 'r0 r1 r2 r3 r4 r5 r6 r7 r8 r9 r10 r11'.split(' ');

test('toAsk first call sweeps first 10 rows', () => {
  const r = CS.toAsk(empty(), rows12, null, 1700000000000, { initial: true, slowDue: false });
  assert.equal(r.sweep, true);
  assert.deepEqual(r.ids.slice().sort(), rows12.slice(0, 10).sort());
});

test('toAsk within sweep window: working, plus input-required when slowDue', () => {
  const w = W({
    a: { state: 'working', checkedAt: 1 },
    b: { state: 'input-required', checkedAt: 2 },
    c: { state: 'done', checkedAt: 3 },
  }, 1000);
  let r = CS.toAsk(w, rows12, null, 2000, { initial: false, slowDue: false });
  assert.deepEqual(r, { ids: ['a'], sweep: false });
  r = CS.toAsk(w, rows12, null, 2000, { initial: false, slowDue: true });
  assert.deepEqual(r.ids, ['a', 'b']);
  r = CS.toAsk(w, rows12, null, 2000, { initial: true, slowDue: false });
  assert.deepEqual(r.ids, ['a', 'b']);
});

test('toAsk excludes openId, dedupes, caps at 10 oldest first', () => {
  const ids = {};
  for (let i = 0; i < 12; i++) ids['w' + i] = { state: 'working', checkedAt: 100 - i };
  const w = W(ids, 1000);
  const r = CS.toAsk(w, rows12, 'w11', 2000, { initial: false, slowDue: false });
  assert.equal(r.ids.length, 10);
  assert.equal(r.ids.includes('w11'), false);
  assert.deepEqual(r.ids.slice(0, 3), ['w10', 'w9', 'w8']);
  const s = CS.toAsk(W({ r0: { state: 'working', checkedAt: 1 } }), rows12, 'r1', 400000, { initial: false, slowDue: false });
  assert.equal(s.sweep, true);
  assert.equal(s.ids.includes('r1'), false);
  assert.equal(s.ids.filter((x) => x === 'r0').length, 1);
});

test('marker and waiting', () => {
  const w = W({
    a: { state: 'working', checkedAt: 1 }, b: { state: 'input-required', checkedAt: 1 },
    c: { state: 'done', checkedAt: 1 }, d: { state: 'failed', checkedAt: 1 },
    e: { state: 'input-required', checkedAt: 1 },
  });
  assert.deepEqual(['a', 'b', 'c', 'd', 'x'].map((i) => CS.marker(w, i)), ['working', 'needs', 'done', 'failed', '']);
  assert.deepEqual(CS.waiting(w, ['e', 'a', 'b'], 'b'), ['e']);
  assert.deepEqual(CS.waiting(w, ['b', 'a', 'e'], null), ['b', 'e']);
  assert.equal(CS.SWEEP_MS, 300000);
  assert.equal(CS.MAX_IDS, 10);
});

test('load drops malformed entries; apply/toAsk tolerate result and null results', () => {
  const raw = '{"sweptAt":0,"ids":{"a":null,"b":{"state":7},"c":{"state":"working","checkedAt":"x"}}}';
  const w = CS.load({ getItem: () => raw }, 'k');
  assert.deepEqual(w.ids, { c: { state: 'working', checkedAt: 0 } });
  assert.doesNotThrow(() => CS.toAsk(w, rows12, null, 5, { initial: true, slowDue: true }));
  assert.doesNotThrow(() => CS.apply(w, { c: 'completed' }, 5, 1000));
  assert.deepEqual(CS.apply(w, null, 5, 1000), w);
  assert.deepEqual(CS.apply(w, undefined, 5, 1000), w);
});

test('unknown on a working or input-required entry shows no marker and no waiting notice', () => {
  for (const [state, mk] of [['working', 'working'], ['input-required', 'needs']]) {
    let w = W({ a: { state, checkedAt: 1 } });
    assert.equal(CS.marker(w, 'a'), mk);
    w = CS.apply(w, { a: 'unknown' }, 10, 1000000);
    assert.equal(w.ids.a.state, state);
    assert.equal(CS.marker(w, 'a'), '');
    assert.deepEqual(CS.waiting(w, ['a'], null), []);
    assert.deepEqual(CS.toAsk(w, [], null, 11, { initial: true, slowDue: true }).ids, ['a']);
    w = CS.apply(w, { a: state }, 20, 1000000);
    assert.equal(CS.marker(w, 'a'), mk);
  }
});
