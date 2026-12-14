'use strict';
// Watch-list rules for sidebar conversation status. Pure: no DOM, no clock;
// callers pass `now`. Wire states in, watch states out.
(function () {
  var SWEEP_MS = 300000;
  var MAX_IDS = 10;

  function empty() { return { sweptAt: 0, ids: {} }; }

  function copy(watch) {
    var ids = {};
    Object.keys(watch.ids).forEach(function (id) {
      var e = watch.ids[id], c = {};
      Object.keys(e).forEach(function (k) { c[k] = e[k]; });
      ids[id] = c;
    });
    return { sweptAt: watch.sweptAt, ids: ids };
  }

  function load(storage, key) {
    try {
      var raw = storage.getItem(key);
      if (raw === null || raw === undefined) return empty();
      var w = JSON.parse(raw);
      if (!w || typeof w !== 'object' || typeof w.ids !== 'object' || w.ids === null || Array.isArray(w.ids)) return empty();
      var ids = {};
      Object.keys(w.ids).forEach(function (id) {
        var e = w.ids[id];
        if (!e || typeof e !== 'object') return;
        if (e.state !== 'working' && e.state !== 'input-required' && e.state !== 'done' && e.state !== 'failed') return;
        var c = { state: e.state, checkedAt: typeof e.checkedAt === 'number' ? e.checkedAt : 0 };
        if (typeof e.unknownSince === 'number') c.unknownSince = e.unknownSince;
        ids[id] = c;
      });
      return { sweptAt: typeof w.sweptAt === 'number' ? w.sweptAt : 0, ids: ids };
    } catch (e) {
      return empty();
    }
  }

  function save(storage, key, watch) {
    try { storage.setItem(key, JSON.stringify(watch)); } catch (e) { /* ignore */ }
  }

  function active(s) { return s === 'working' || s === 'input-required'; }

  function apply(watch, results, now, maxDurationMs) {
    var w = copy(watch);
    results = results || {};
    Object.keys(results).forEach(function (id) {
      var st = results[id];
      var prev = w.ids[id];
      var ps = prev && prev.state;
      if (st === 'working' || st === 'input-required') {
        w.ids[id] = { state: st, checkedAt: now };
      } else if (st === 'completed' || st === 'failed') {
        if (prev && active(ps)) w.ids[id] = { state: st === 'completed' ? 'done' : 'failed', checkedAt: now };
      } else if (st === 'unknown') {
        if (!prev) return;
        prev.checkedAt = now;
        if (prev.unknownSince === undefined) prev.unknownSince = now;
        if (now - prev.unknownSince > maxDurationMs) delete w.ids[id];
      }
    });
    return w;
  }

  function opened(watch, id) {
    var w = copy(watch);
    var e = w.ids[id];
    if (e && (e.state === 'done' || e.state === 'failed')) delete w.ids[id];
    return w;
  }

  function toAsk(watch, rowIds, openId, now, opts) {
    var seen = {}, list = [];
    function add(id) {
      if (id === openId || seen[id]) return;
      seen[id] = true;
      list.push(id);
    }
    Object.keys(watch.ids).forEach(function (id) {
      var s = watch.ids[id].state;
      if (opts.initial ? active(s) : (s === 'working' || (s === 'input-required' && opts.slowDue))) add(id);
    });
    var sweep = now - watch.sweptAt >= SWEEP_MS;
    if (sweep) rowIds.slice(0, MAX_IDS).forEach(add);
    function at(id) { var e = watch.ids[id]; return e && e.checkedAt ? e.checkedAt : 0; }
    list.sort(function (a, b) { return at(a) - at(b); });
    return { ids: list.slice(0, MAX_IDS), sweep: sweep };
  }

  function marker(watch, id) {
    var e = watch.ids[id];
    if (!e) return '';
    if (e.unknownSince !== undefined && active(e.state)) return '';
    if (e.state === 'working') return 'working';
    if (e.state === 'input-required') return 'needs';
    if (e.state === 'done') return 'done';
    if (e.state === 'failed') return 'failed';
    return '';
  }

  function waiting(watch, rowIds, openId) {
    return rowIds.filter(function (id) {
      var e = watch.ids[id];
      return id !== openId && e && e.state === 'input-required' && e.unknownSince === undefined;
    });
  }

  var api = {
    load: load, save: save, apply: apply, opened: opened, toAsk: toAsk,
    marker: marker, waiting: waiting, SWEEP_MS: SWEEP_MS, MAX_IDS: MAX_IDS
  };
  if (typeof module !== 'undefined') module.exports = api; else window.ConvStatus = api;
})();
