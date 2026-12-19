package main

import (
	"os/exec"
	"strings"
	"testing"
)

/*
The sources table has seven tracks: on a mid-width card the right-hand status

	columns were clipped because the compact layout waited for a 960px viewport.
	The card now decides from its own inline size.
*/
func TestSourcesTableCompactLayoutFollowsTheCard(t *testing.T) {
	card := strings.Index(indexHTML, "#src-card{container-type:inline-size}")
	if card < 0 {
		t.Fatal("the sources card must be a container so its rows can size to it")
	}
	for _, want := range []string{
		"@container (max-width:1060px){",
		"@container (min-width:1061px){.src-row .src-cell-label{display:none}}",
	} {
		if strings.Count(indexHTML, want) != 1 {
			t.Fatalf("index.html: want exactly one %q", want)
		}
	}
	cq := strings.Index(indexHTML, "@container (max-width:1060px){")
	row := strings.Index(indexHTML, ".src-row{grid-template-columns:1fr auto")
	if row < cq {
		t.Fatal("the compact sources row must be inside the card container query")
	}
	if strings.Contains(indexHTML, "@media (min-width:961px)") {
		t.Fatal("the old viewport rule for the sources row must be gone")
	}
}

func TestMarketsCRPR50FrontendFixes(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	srcJS := priceSourcesJS(t)
	marketsJS := sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	tradeMixJS := sliceBetween(t, indexHTML, "/* ---- trade mix ---- */", "/* ---- end trade mix ---- */")
	liveActJS := sliceBetween(t, indexHTML, "/* ---- live activity ---- */", "/* ---- end live activity ---- */")
	taoJS := sliceBetween(t, indexHTML, "/* ---- tao markets ---- */", "/* ---- end tao markets ---- */")
	stylesJS := sliceBetween(t, indexHTML, "/* ---- markets styles ---- */", "/* ---- end markets styles ---- */")

	runNodeOut := runNode(t, node, escFn+`
const assert = require('node:assert/strict');
const TZ = 'UTC';

/* Controllable clock for freshness/throttle assertions */
let fakeNow = Date.UTC(2030, 5, 1, 12, 0, 0);
const origDateNow = Date.now;
Date.now = () => fakeNow;

const store = {};
const localStorage = {
  getItem(k){ return Object.hasOwn(store, k) ? store[k] : null; },
  setItem(k, v){ store[k] = String(v); }
};

function makeClassList(initial){
  const set = new Set((initial || '').split(/\s+/).filter(Boolean));
  return {
    set,
    add(...cs){ cs.forEach(c => set.add(c)); },
    remove(...cs){ cs.forEach(c => set.delete(c)); },
    contains(c){ return set.has(c); },
    toggle(c, on){ on ? set.add(c) : set.delete(c); }
  };
}

function unescHtml(s){
  return String(s).replace(/&quot;/g, '"').replace(/&#39;/g, "'").replace(/&lt;/g, '<').replace(/&gt;/g, '>').replace(/&amp;/g, '&');
}

const document = {
  hidden: false,
  activeElement: null,
  getElementById(id){ return els[id] || (els[id] = mkEl(id)); },
  querySelectorAll(sel){
    if (sel === '#ms-styles button') return styleBtns;
    if (sel === '#ms-ranges button') return msRangeBtns;
    if (sel === '#mk-ranges button') return mkRangeBtns;
    if (sel === '#tao-ranges button') return taoRangeBtns;
    if (sel === '.la-win-tile') return els['la-windows'] ? els['la-windows']._tiles : [];
    if (sel === '.la-tx-row') return els['la-tx-wrap'] ? els['la-tx-wrap']._rows : [];
    if (sel === '.la-win-tile,.la-tx-row') {
      return (els['la-windows'] ? els['la-windows']._tiles : []).concat(els['la-tx-wrap'] ? els['la-tx-wrap']._rows : []);
    }
    return [];
  }
};

function makeDomNode(opts){
  const node = {
    id: opts.id || '',
    tagName: opts.tagName || 'DIV',
    dataset: opts.dataset || {},
    attrs: opts.attrs || {},
    style: {},
    hidden: false,
    disabled: false,
    textContent: '',
    clientWidth: 1000,
    parent: opts.parent || null,
    classList: makeClassList(opts.cls || ''),
    focusCount: 0,
    setAttribute(k, v){ this.attrs[k] = v; },
    removeAttribute(k){ delete this.attrs[k]; },
    getBoundingClientRect(){ return {left: 0, top: 0, width: 1000, height: 400}; },
    focus(){ this.focusCount++; document.activeElement = this; },
    closest(sel){
      let cur = this;
      while (cur) {
        if (sel.startsWith('.') && cur.classList.contains(sel.slice(1))) return cur;
        cur = cur.parent;
      }
      return null;
    },
    querySelector(sel){
      if (sel === '.la-tx-link' && this._link) return this._link;
      if (sel === '.la-tx-list' && this._list) return this._list;
      return null;
    },
    querySelectorAll(sel){
      if (sel === '.la-win-tile') return this._tiles || [];
      if (sel === '.la-tx-row') return this._rows || [];
      return [];
    }
  };
  return node;
}

const els = {};
function mkEl(id){
  const el = makeDomNode({id});
  let rawHtml = '';
  el.innerHTMLWrites = 0;
  el._tiles = [];
  el._rows = [];
  el._list = null;
  Object.defineProperty(el, 'innerHTML', {
    get(){ return rawHtml; },
    set(v){
      el.innerHTMLWrites++;
      rawHtml = String(v);
      if (id === 'la-windows') {
        const tiles = [];
        const re = /data-la-win="([^"]*)"/g;
        let m;
        while ((m = re.exec(rawHtml)) !== null) {
          tiles.push(makeDomNode({cls: 'la-win-tile', dataset: {laWin: unescHtml(m[1])}, parent: el}));
        }
        el._tiles = tiles;
      } else if (id === 'la-tx-wrap') {
        const hasList = rawHtml.includes('class="la-tx-list"');
        el._list = hasList ? makeDomNode({cls: 'la-tx-list', attrs: {tabindex: '-1'}, parent: el}) : null;
        const rows = [];
        const parts = rawHtml.split('<div class="la-tx-row ').slice(1);
        for (const p of parts) {
          const km = p.match(/data-la-tx="([^"]*)"/);
          if (!km) continue;
          const row = makeDomNode({cls: 'la-tx-row', dataset: {laTx: unescHtml(km[1])}, parent: el._list || el});
          if (p.includes('class="la-tx-link"')) {
            row._link = makeDomNode({tagName: 'A', cls: 'la-tx-link', parent: row});
          }
          rows.push(row);
        }
        el._rows = rows;
      }
    }
  });
  return el;
}

const mkBtn = (attr, val) => { const b = mkEl(attr + '-' + val); b.dataset[attr] = val; return b; };
const styleBtns = ['terminal', 'heatmap', 'pulse', 'compare'].map(s => mkBtn('style', s));
const msRangeBtns = ['1h', '24h', '7d', '30d', '90d', 'ALL'].map(r => mkBtn('r', r));
const mkRangeBtns = ['1h', '24h', '7d', '30d', '90d', 'ALL'].map(r => mkBtn('r', r));
const taoRangeBtns = ['1h', '24h', '7d', '30d', '90d', 'ALL'].map(r => mkBtn('r', r));
const window = {matchMedia(){ return {matches: false}; }};
let D = {price: {}};

function deferred(){
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return {promise, resolve, reject};
}

let fetchHandler = async url => { throw new Error('unexpected fetch: ' + url); };
globalThis.fetch = (url, opts) => fetchHandler(url, opts);

`+csvField+srcJS+marketsJS+tradeMixJS+liveActJS+taoJS+stylesJS+`

function makeCandles(tf, step, count, baseTs, closeStart, src){
  const out = [];
  for (let i = 0; i < count; i++) {
    const t = baseTs - (count - i) * step;
    const c = closeStart + i * 0.1;
    out.push({t, timeframe: tf, source: src || 'bittensor.ai', open: c - 0.05, high: c + 0.1, low: c - 0.1, close: c, volume: 50});
  }
  return out;
}

(async () => {
  const nowSec = Math.floor(fakeNow / 1000);
  MK.now = nowSec;
  TAO.now = nowSec;

  /* =========================================================================
     1. Finding 2: mkLoad sequence guard (arch, hist, err, loadedAt, render)
     ========================================================================= */
  {
    const d1 = deferred(), d2 = deferred();
    const calls = [];
    fetchHandler = url => {
      calls.push(url);
      if (calls.length === 1) return d1.promise;
      if (calls.length === 2) return d2.promise;
      throw new Error('unexpected call #' + calls.length + ': ' + url);
    };

    MK_RANGE = '24h';
    const p1 = mkLoad();
    MK_RANGE = '7d';
    const p2 = mkLoad();

    /* Newer seq (p2) finishes first with fresh 1h candles */
    const newer1h = {timeframe: '1h', stepSeconds: 3600, candles: makeCandles('1h', 3600, 6, nowSec, 2.0)};
    fakeNow += 5000;
    const loadedAt2 = fakeNow;
    d2.resolve({ok: true, status: 200, json: async () => newer1h});
    await p2;

    assert.equal(MK.arch['1h'].candles[0].close, newer1h.candles[0].close, 'seq2 wrote MK.arch[1h]');
    assert.equal(MK.err, '', 'seq2 cleared MK.err');
    assert.equal(MK.loadedAt, loadedAt2, 'seq2 updated MK.loadedAt');

    /* Older seq (p1) resolves late with stale 1h candles: must NOT overwrite MK.arch, MK.err, MK.loadedAt */
    const stale1h = {timeframe: '1h', stepSeconds: 3600, candles: makeCandles('1h', 3600, 6, nowSec, 0.5)};
    fakeNow += 10000;
    d1.resolve({ok: true, status: 200, json: async () => stale1h});
    await p1;

    assert.equal(MK.arch['1h'].candles[0].close, newer1h.candles[0].close, 'superseded mkLoad must not overwrite MK.arch');
    assert.equal(MK.loadedAt, loadedAt2, 'superseded mkLoad must not overwrite MK.loadedAt');
    assert.equal(MK.err, '', 'superseded mkLoad must not touch MK.err');

    /* Superseded mkLoad rejection must NOT set MK.err over a healthy newer load */
    const d3 = deferred(), d4 = deferred();
    let idx = 0;
    fetchHandler = () => (++idx === 1 ? d3.promise : d4.promise);
    MK_RANGE = '24h';
    const p3 = mkLoad();
    const p4 = mkLoad();
    fakeNow += 1000;
    const loadedAt4 = fakeNow;
    d4.resolve({ok: true, status: 200, json: async () => newer1h});
    await p4;
    fakeNow += 1000;
    d3.resolve({ok: false, status: 500, json: async () => ({})});
    await p3;
    assert.equal(MK.err, '', 'superseded archive error must not overwrite healthy MK.err');
    assert.equal(MK.loadedAt, loadedAt4, 'superseded archive error must not overwrite MK.loadedAt');

    /* Superseded mkLoad success must NOT clear a real error from a newer load */
    const d5 = deferred(), d6 = deferred();
    idx = 0;
    fetchHandler = () => (++idx === 1 ? d5.promise : d6.promise);
    const p5 = mkLoad();
    const p6 = mkLoad();
    fakeNow += 1000;
    const loadedAt6 = fakeNow;
    d6.resolve({ok: false, status: 503, json: async () => ({})});
    await p6;
    assert.equal(MK.err, 'Could not load the price archive.');
    fakeNow += 1000;
    d5.resolve({ok: true, status: 200, json: async () => stale1h});
    await p5;
    assert.equal(MK.err, 'Could not load the price archive.', 'superseded success must not clear newer error');
    assert.equal(MK.arch['1h'].candles[0].close, newer1h.candles[0].close, 'superseded success must not overwrite MK.arch');
    assert.equal(MK.loadedAt, loadedAt6, 'superseded success must not overwrite MK.loadedAt');

    /* Superseded /api/price-history fallback must NOT write MK.hist or MK.err */
    const dArch7 = deferred(), dHist7 = deferred(), dArch8 = deferred();
    const hist7Seen = deferred();
    MK.arch = {}; MK.hist = {}; MK.err = '';
    fetchHandler = url => {
      if (url === '/api/price-archive?timeframe=1h' && !dArch7.used) { dArch7.used = true; return dArch7.promise; }
      if (url === '/api/price-history?range=24h') { hist7Seen.resolve(url); return dHist7.promise; }
      if (url === '/api/price-archive?timeframe=1h') return dArch8.promise;
      throw new Error('unexpected url: ' + url);
    };
    MK_RANGE = '24h';
    const p7 = mkLoad();
    dArch7.resolve({ok: true, status: 200, json: async () => ({timeframe: '1h', stepSeconds: 3600, candles: []})});
    /* start p8 only once p7's history request is really in flight. Racing the
       wait against p7 itself fails loudly when the fallback never starts. */
    const hist7Branch = await Promise.race([
      hist7Seen.promise,
      p7.then(() => 'p7 finished without a history request')
    ]);
    assert.equal(hist7Branch, '/api/price-history?range=24h', 'p7 must reach the history branch before p8 starts: ' + hist7Branch);
    const p8 = mkLoad();
    fakeNow += 2000;
    const loadedAt8 = fakeNow;
    dArch8.resolve({ok: true, status: 200, json: async () => newer1h});
    await p8;
    fakeNow += 2000;
    dHist7.resolve({ok: true, status: 200, json: async () => [{t: nowSec - 60, close: 0.42}]});
    await p7;
    assert.equal(MK.hist['24h'], undefined, 'superseded cache response must not write MK.hist');
    assert.equal(MK.loadedAt, loadedAt8, 'superseded cache response must not write MK.loadedAt');
    assert.equal(MK.err, '', 'superseded cache response must not write MK.err');
  }

  /* =========================================================================
     2. Finding 4: taoLoad sequence guard, malformed payload error, TAO.archAt
     ========================================================================= */
  {
    TAO.arch = {}; TAO.archAt = {}; TAO.err = ''; TAO.loadedAt = 0;

    /* Valid load records TAO.arch, TAO.archAt, clears TAO.err */
    const fresh30m = {timeframe: '30m', stepSeconds: 1800, candles: makeCandles('30m', 1800, 10, nowSec, 300, 'coingecko')};
    fakeNow += 1000;
    const tGood = fakeNow;
    fetchHandler = async url => {
      assert.equal(url, '/api/tao-archive?timeframe=30m');
      return {ok: true, status: 200, json: async () => fresh30m};
    };
    TAO_RANGE = '24h';
    await taoLoad();
    assert.equal(TAO.arch['30m'].candles.length, 10);
    assert.equal(TAO.archAt['30m'], tGood, 'taoLoad sets TAO.archAt[tf]');
    assert.equal(TAO.err, '');
    assert.equal(TAO.loadedAt, tGood);

    /* Malformed payload sets explicit TAO.err and preserves previous TAO.arch / TAO.archAt */
    fakeNow += 1000;
    const tBad = fakeNow;
    fetchHandler = async () => ({ok: true, status: 200, json: async () => ({status: 'oops'})});
    await taoLoad();
    assert.equal(TAO.err, 'Could not load TAO archive.', 'malformed payload must set explicit TAO.err');
    assert.equal(TAO.arch['30m'].candles.length, 10, 'malformed payload must not wipe existing TAO.arch');
    assert.equal(TAO.archAt['30m'], tGood, 'malformed payload must not overwrite TAO.archAt');
    assert.equal(TAO.loadedAt, tBad);

    /* Superseded taoLoad success/error must NOT overwrite TAO.arch, TAO.archAt, TAO.err, TAO.loadedAt */
    const td1 = deferred(), td2 = deferred();
    let tidx = 0;
    fetchHandler = () => (++tidx === 1 ? td1.promise : td2.promise);
    TAO_RANGE = '1h';
    const tp1 = taoLoad();
    TAO_RANGE = '24h';
    const tp2 = taoLoad();

    const newer30m = {timeframe: '30m', stepSeconds: 1800, candles: makeCandles('30m', 1800, 12, nowSec, 350, 'coingecko')};
    fakeNow += 3000;
    const t2 = fakeNow;
    td2.resolve({ok: true, status: 200, json: async () => newer30m});
    await tp2;
    assert.equal(TAO.arch['30m'].candles[0].close, newer30m.candles[0].close);
    assert.equal(TAO.archAt['30m'], t2);
    assert.equal(TAO.err, '');

    const older30m = {timeframe: '30m', stepSeconds: 1800, candles: makeCandles('30m', 1800, 8, nowSec, 200, 'coingecko')};
    fakeNow += 3000;
    td1.resolve({ok: true, status: 200, json: async () => older30m});
    await tp1;
    assert.equal(TAO.arch['30m'].candles[0].close, newer30m.candles[0].close, 'superseded taoLoad must not overwrite TAO.arch');
    assert.equal(TAO.archAt['30m'], t2, 'superseded taoLoad must not overwrite TAO.archAt');
    assert.equal(TAO.loadedAt, t2, 'superseded taoLoad must not overwrite TAO.loadedAt');

    const td3 = deferred(), td4 = deferred();
    tidx = 0;
    fetchHandler = () => (++tidx === 1 ? td3.promise : td4.promise);
    const tp3 = taoLoad();
    const tp4 = taoLoad();
    fakeNow += 2000;
    const t4 = fakeNow;
    td4.resolve({ok: false, status: 500, json: async () => ({})});
    await tp4;
    assert.equal(TAO.err, 'Could not load TAO archive.');
    fakeNow += 2000;
    td3.resolve({ok: true, status: 200, json: async () => older30m});
    await tp3;
    assert.equal(TAO.err, 'Could not load TAO archive.', 'superseded taoLoad success must not clear newer TAO.err');
    assert.equal(TAO.loadedAt, t4, 'superseded taoLoad must not update TAO.loadedAt');
  }

  /* =========================================================================
     3. Finding 16: TAO.archAt[tf] freshness & Compare re-fetch / throttle
     ========================================================================= */
  {
    MS_STYLE = 'compare';
    /* Compare only asks for the TAO archive while the Markets section is on
       screen, so every Compare case below runs with it active */
    document.getElementById('section-markets').classList.add('active');
    MS_TAO_ASKED = {};
    MS_TAO_SEQ = {};
    TAO.arch = {};
    TAO.archAt = {};
    MK.arch['1h'] = {timeframe: '1h', stepSeconds: 3600, candles: makeCandles('1h', 3600, 48, nowSec, 1.0)};
    MK_RANGE = '7d';
    MK.raw = mkView('7d', nowSec);

    /* 3a. Empty first answer is stored, throttled for 60s, then treated as stale and replaced once rows arrive */
    let req4h = 0;
    let payload4h = {timeframe: '4h', stepSeconds: 14400, candles: []};
    fetchHandler = async url => {
      if (url === '/api/tao-archive?timeframe=4h') {
        req4h++;
        return {ok: true, status: 200, json: async () => payload4h};
      }
      return {ok: true, status: 200, json: async () => ({timeframe: '1h', stepSeconds: 3600, candles: []})};
    };

    MS.key = '';
    msRender();
    await new Promise(r => setImmediate(r));
    assert.equal(req4h, 1, 'missing 4h fetched once');
    assert.equal(TAO.arch['4h'].candles.length, 0);

    /* Within 60s throttle: no second request even though candles is empty */
    fakeNow += 30000;
    msRender();
    await new Promise(r => setImmediate(r));
    assert.equal(req4h, 1, '60s throttle prevents duplicate fetch');

    /* After 60s (still < 5m): empty candles array is treated as stale -> re-fetches and replaces! */
    fakeNow += 35000;
    payload4h = {timeframe: '4h', stepSeconds: 14400, candles: makeCandles('4h', 14400, 12, nowSec, 260, 'coingecko')};
    msRender();
    await new Promise(r => setImmediate(r));
    assert.equal(req4h, 2, 'empty candles treated as stale after 60s throttle');
    assert.equal(TAO.arch['4h'].candles.length, 12, 'non-empty response replaced empty cached entry');
    assert.equal(TAO.archAt['4h'], fakeNow, 'msLoadTao recorded TAO.archAt[4h]');
    assert.equal(MS.hits.filter(h => h.panel === 'tao').length, 12, 'Compare re-rendered with new TAO rows');

    /* 3b. Fresh within 5 minutes: no re-fetch even after 60s */
    fakeNow += 120000;
    msRender();
    await new Promise(r => setImmediate(r));
    assert.equal(req4h, 2, 'fresh 4h entry (<5m) must not re-fetch');

    /* 3c. Older than 5 minutes (>300000ms): re-fetches; failure keeps old rows */
    fakeNow += 200000; /* 320s since last load */
    fetchHandler = async url => {
      if (url === '/api/tao-archive?timeframe=4h') {
        req4h++;
        return {ok: false, status: 503, json: async () => ({})};
      }
      return {ok: true, status: 200, json: async () => ({})};
    };
    const oldArchAt = TAO.archAt['4h'];
    msRender();
    await new Promise(r => setImmediate(r));
    assert.equal(req4h, 3, 'stale (>5m) entry triggers re-fetch');
    assert.equal(TAO.arch['4h'].candles.length, 12, 'failed re-fetch keeps old cached rows');
    assert.equal(TAO.archAt['4h'], oldArchAt, 'failed re-fetch preserves previous archAt');

    /* Throttle holds for 60s after failed re-fetch, then succeeds and replaces cached rows */
    fakeNow += 30000;
    msRender();
    await new Promise(r => setImmediate(r));
    assert.equal(req4h, 3, '60s throttle holds after failed re-fetch');

    fakeNow += 35000;
    const refreshed4h = {timeframe: '4h', stepSeconds: 14400, candles: makeCandles('4h', 14400, 15, nowSec, 275, 'coingecko')};
    fetchHandler = async url => {
      if (url === '/api/tao-archive?timeframe=4h') {
        req4h++;
        return {ok: true, status: 200, json: async () => refreshed4h};
      }
      return {ok: true, status: 200, json: async () => ({})};
    };
    msRender();
    await new Promise(r => setImmediate(r));
    assert.equal(req4h, 4, 'retry after 60s throttle runs');
    assert.equal(TAO.arch['4h'].candles.length, 15, 'successful re-fetch replaces cached rows');
    assert.equal(TAO.archAt['4h'], fakeNow, 'successful re-fetch updates TAO.archAt[4h]');

    /* 3d. Shared freshness with taoLoad(): fresh 30m loaded by taoLoad is NOT re-fetched by Compare */
    let req30m = 0;
    fetchHandler = async url => {
      if (url === '/api/tao-archive?timeframe=30m') {
        req30m++;
        return {ok: true, status: 200, json: async () => ({timeframe: '30m', stepSeconds: 1800, candles: makeCandles('30m', 1800, 20, nowSec, 280, 'coingecko')})};
      }
      return {ok: true, status: 200, json: async () => ({})};
    };
    TAO_RANGE = '24h';
    await taoLoad();
    assert.equal(req30m, 1);
    MK_RANGE = '24h';
    MK.raw = mkView('24h', nowSec);
    MS.key = '';
    msRender();
    await new Promise(r => setImmediate(r));
    assert.equal(req30m, 1, 'Compare respects TAO.archAt set by taoLoad');

    /* 3e. Compare only asks for the TAO archive while Markets is active; coming
           back to Markets still refreshes data that went stale while away */
    const marketsSec = document.getElementById('section-markets');
    marketsSec.classList.remove('active');
    let reqGate = 0;
    fetchHandler = async url => {
      if (url === '/api/tao-archive?timeframe=30m') {
        reqGate++;
        return {ok: true, status: 200, json: async () => ({timeframe: '30m', stepSeconds: 1800, candles: makeCandles('30m', 1800, 4, nowSec, 210, 'coingecko')})};
      }
      return {ok: true, status: 200, json: async () => ({})};
    };
    TAO.arch = {}; TAO.archAt = {}; TAO_COMMIT_AT = {}; MS_TAO_ASKED = {}; MS_TAO_SEQ = {};
    MS.key = '';
    msRender();
    await new Promise(r => setImmediate(r));
    assert.equal(reqGate, 0, 'Compare asked for the TAO archive while Markets was not active');
    assert.equal(TAO.arch['30m'], undefined, 'inactive Compare stored TAO rows');

    marketsSec.classList.add('active');
    msRender();
    await new Promise(r => setImmediate(r));
    assert.equal(reqGate, 1, 'returning to Markets with stale TAO data must refresh it');
    assert.equal(TAO.arch['30m'].candles.length, 4, 'returning to Markets stored the refreshed TAO rows');

    /* 3f. Both loaders share one commit order per timeframe: a late older
           answer must not replace newer rows or move the freshness stamp */
    {
      const dCmp = deferred(), dCard = deferred();
      let calls = 0;
      fetchHandler = url => {
        if (url !== '/api/tao-archive?timeframe=30m') throw new Error('unexpected url: ' + url);
        return ++calls === 1 ? dCmp.promise : dCard.promise;
      };
      TAO.arch = {}; TAO.archAt = {}; TAO_COMMIT_AT = {}; MS_TAO_ASKED = {}; MS_TAO_SEQ = {}; TAO.err = '';
      TAO_RANGE = '24h';
      MK_RANGE = '24h';
      const cmpRows = {timeframe: '30m', stepSeconds: 1800, candles: makeCandles('30m', 1800, 5, nowSec, 100, 'coingecko')};
      const cardRows = {timeframe: '30m', stepSeconds: 1800, candles: makeCandles('30m', 1800, 9, nowSec, 200, 'coingecko')};
      const pCmp = msLoadTao('30m');   /* older request */
      const pCard = taoLoad();          /* newer request for the same timeframe */
      fakeNow += 1000;
      const newerAt = fakeNow;
      dCard.resolve({ok: true, status: 200, json: async () => cardRows});
      await pCard;
      assert.equal(TAO.arch['30m'].candles.length, 9, 'newer TAO card load stored its rows');
      assert.equal(TAO.archAt['30m'], newerAt);
      fakeNow += 1000;
      dCmp.resolve({ok: true, status: 200, json: async () => cmpRows});
      await pCmp;
      assert.equal(TAO.arch['30m'].candles.length, 9, 'late older Compare answer overwrote newer TAO rows');
      assert.equal(TAO.archAt['30m'], newerAt, 'late older Compare answer moved the freshness stamp');

      /* reverse order: an older TAO card answer must not replace newer Compare rows */
      const dCard2 = deferred(), dCmp2 = deferred();
      calls = 0;
      fetchHandler = url => {
        if (url !== '/api/tao-archive?timeframe=30m') throw new Error('unexpected url: ' + url);
        return ++calls === 1 ? dCard2.promise : dCmp2.promise;
      };
      TAO.arch = {}; TAO.archAt = {}; TAO_COMMIT_AT = {}; MS_TAO_ASKED = {}; MS_TAO_SEQ = {}; TAO.err = '';
      const pCard2 = taoLoad();          /* older request */
      const pCmp2 = msLoadTao('30m');    /* newer request for the same timeframe */
      fakeNow += 1000;
      const cmpAt = fakeNow;
      dCmp2.resolve({ok: true, status: 200, json: async () => cmpRows});
      await pCmp2;
      assert.equal(TAO.arch['30m'].candles.length, 5, 'newer Compare load stored its rows');
      assert.equal(TAO.archAt['30m'], cmpAt);
      fakeNow += 1000;
      dCard2.resolve({ok: true, status: 200, json: async () => cardRows});
      await pCard2;
      assert.equal(TAO.arch['30m'].candles.length, 5, 'late older TAO card answer overwrote newer Compare rows');
      assert.equal(TAO.archAt['30m'], cmpAt, 'late older TAO card answer moved the freshness stamp');
      assert.equal(TAO.err, '', 'a late older answer must not set an error over newer rows');
    }
  }

  /* =========================================================================
     4. Finding 3: swap identity, skip rebuild, focus restore/fallback, windows
     ========================================================================= */
  {
    /* Key stability: id -> txId -> block|t|trader fallback */
    assert.equal(laTxKey({id: 'batch-1', txId: '9609053-0018', block: 9609053, t: 100, trader: '5A'}), 'batch-1');
    assert.equal(laTxKey({id: 'batch-2', txId: '9609053-0018', block: 9609053, t: 100, trader: '5A'}), 'batch-2');
    assert.equal(laTxKey({txId: '9609053-0019', block: 9609053, t: 100, trader: '5A'}), '9609053-0019');
    assert.equal(laTxKey({block: 9609053, t: 1795912972, trader: '5Alice'}), '9609053|1795912972|5Alice');

    const baseWins = [
      {window: 'm5', buys: 2, sells: 1, buyers: 2, sellers: 1, uniqueTraders: 3, volumeUsd: 100},
      {window: 'h1', buys: 10, sells: 4, buyers: 7, sellers: 3, uniqueTraders: 9, volumeUsd: 1200}
    ];
    const swapA = {
      id: 'swap-A', t: nowSec - 60, timeIso: mkIso(nowSec - 60), block: 9609050,
      direction: 'buy', alphaAmount: 12.5, taoAmount: 0.05, volumeUsd: 9.1,
      trader: '5TraderAAA111111', pool: 'SN25 / TAO (0-25)', txId: '9609050-0001',
      explorerUrl: 'https://taostats.io/extrinsic/9609050-0001', source: 'geckoterminal pool 0-25/trades'
    };
    const swapB = {
      t: nowSec - 120, timeIso: mkIso(nowSec - 120), block: 9609040,
      direction: 'sell', alphaAmount: 25, taoAmount: 0.1, volumeUsd: 18.2,
      trader: '5TraderBBB222222', pool: 'SN25 / TAO (0-25)', txId: '',
      explorerUrl: '', source: 'geckoterminal pool 0-25/trades'
    };
    const swapNew = {
      id: 'swap-NEW', t: nowSec - 10, timeIso: mkIso(nowSec - 10), block: 9609055,
      direction: 'sell', alphaAmount: 99, taoAmount: 0.4, volumeUsd: 72.5,
      trader: '5TraderNEW999999', pool: 'SN25 / TAO (0-25)', txId: '9609055-0002',
      explorerUrl: 'https://taostats.io/extrinsic/9609055-0002', source: 'geckoterminal pool 0-25/trades'
    };

    LA = {kind: null, key: null};
    LA_SIG = {win: '', tx: ''};
    TF.data = {
      source: 'geckoterminal pool 0-25',
      pool: 'SN25 / TAO (0-25)',
      latest: {t: nowSec - 30, fetchedAt: nowSec - 5, windows: baseWins},
      trades: [swapA, swapB],
      tradesSource: 'geckoterminal pool 0-25/trades',
      tradesAsOf: nowSec - 5
    };
    renderLiveActivity();

    const txWrap = els['la-tx-wrap'];
    const winBox = els['la-windows'];
    assert.equal(txWrap.innerHTMLWrites, 1);
    assert.equal(winBox.innerHTMLWrites, 1);
    assert.equal(txWrap._rows[0].dataset.laTx, 'swap-A');
    assert.equal(txWrap._rows[1].dataset.laTx, '9609040|' + swapB.t + '|5TraderBBB222222');

    /* Focus swapA (index 0) */
    const rowA0 = txWrap._rows[0];
    rowA0.focus();
    laPickTx(rowA0.dataset.laTx);
    assert.deepEqual(LA, {kind: 'tx', key: 'swap-A'});
    assert.ok(els['la-readout'].innerHTML.includes('5TraderAAA111111'));
    assert.equal(rowA0.classList.contains('on'), true);

    /* Unchanged refresh (only tradesAsOf moved): skips rebuilding both DOM lists and preserves exact focused node */
    TF.data = {...TF.data, tradesAsOf: nowSec};
    renderLiveActivity();
    assert.equal(txWrap.innerHTMLWrites, 1, 'unchanged swaps must skip innerHTML rebuild');
    assert.equal(winBox.innerHTMLWrites, 1, 'unchanged windows must skip innerHTML rebuild');
    assert.equal(document.activeElement, rowA0, 'focus stays on exact same DOM node');
    assert.equal(rowA0.classList.contains('on'), true, 'highlight preserved');

    /* New swap prepended at index 0 -> swapA shifts to index 1: rebuilds, restores focus to swapA, readout still shows swapA */
    TF.data = {...TF.data, trades: [swapNew, swapA, swapB]};
    renderLiveActivity();
    assert.equal(txWrap.innerHTMLWrites, 2, 'changed swaps triggers rebuild');
    assert.equal(txWrap._rows[0].dataset.laTx, 'swap-NEW');
    assert.equal(txWrap._rows[1].dataset.laTx, 'swap-A');
    assert.equal(document.activeElement, txWrap._rows[1], 'focus restored to swap-A at index 1');
    assert.deepEqual(LA, {kind: 'tx', key: 'swap-A'}, 'LA.key stayed on swap-A');
    assert.equal(txWrap._rows[1].classList.contains('on'), true, 'highlight restored on swap-A');
    assert.equal(txWrap._rows[0].classList.contains('on'), false, 'new row at index 0 is NOT highlighted');
    assert.ok(els['la-readout'].innerHTML.includes('5TraderAAA111111'), 'readout still shows swap-A');
    assert.ok(!els['la-readout'].innerHTML.includes('5TraderNEW999999'), 'readout must NOT show shifted index-0 swap');

    /* Link inside focused swap row also keeps focus on its rebuilt link */
    txWrap._rows[1]._link.focus();
    TF.data = {...TF.data, trades: [{...swapNew, id: 'swap-NEW2', txId: '9609056-0001'}, swapNew, swapA]};
    renderLiveActivity();
    assert.equal(document.activeElement, txWrap._rows[2]._link, 'focus restored to rebuilt extrinsic link inside swap-A');
    assert.deepEqual(LA, {kind: 'tx', key: 'swap-A'});

    /* Focused swap disappears from top 15 -> clear LA, focus persistent #la-tx-wrap, reset readout */
    TF.data = {...TF.data, trades: [swapNew, swapB]};
    renderLiveActivity();
    assert.deepEqual(LA, {kind: null, key: null}, 'LA cleared when focused swap disappears');
    assert.equal(document.activeElement, txWrap, 'focus moved to the persistent #la-tx-wrap container');
    assert.ok(els['la-readout'].innerHTML.includes('Hover or focus any rolling window or swap row'), 'readout reset to default');

    /* Focus fallback swapB, then trades become empty -> clear LA, focus #la-tx-wrap */
    const rowB = txWrap._rows[1];
    rowB.focus();
    laPickTx(rowB.dataset.laTx);
    assert.equal(LA.key, '9609040|' + swapB.t + '|5TraderBBB222222');
    TF.data = {...TF.data, trades: []};
    renderLiveActivity();
    assert.deepEqual(LA, {kind: null, key: null});
    assert.equal(document.activeElement, txWrap, 'focus moved to #la-tx-wrap when list becomes empty');

    /* Window tiles: skip unchanged, restore focus to same window after count change, fallback to #la-windows if gone */
    const h1Tile = winBox._tiles[1];
    assert.equal(h1Tile.dataset.laWin, 'h1');
    h1Tile.focus();
    laPickWin('h1');
    assert.deepEqual(LA, {kind: 'win', key: 'h1'});
    const beforeWinWrites = winBox.innerHTMLWrites;
    renderLiveActivity();
    assert.equal(winBox.innerHTMLWrites, beforeWinWrites, 'unchanged window tiles skip rebuild');
    assert.equal(document.activeElement, h1Tile);

    TF.data = {
      ...TF.data,
      latest: {
        t: nowSec, fetchedAt: nowSec,
        windows: [
          {window: 'm5', buys: 5, sells: 2, buyers: 4, sellers: 2, uniqueTraders: 5, volumeUsd: 250},
          {window: 'h1', buys: 14, sells: 5, buyers: 9, sellers: 4, uniqueTraders: 11, volumeUsd: 1550}
        ]
      }
    };
    renderLiveActivity();
    assert.equal(winBox.innerHTMLWrites, beforeWinWrites + 1, 'changed window counts rebuild tiles');
    assert.equal(document.activeElement, winBox._tiles[1], 'focus restored to h1 tile');
    assert.deepEqual(LA, {kind: 'win', key: 'h1'});
    assert.equal(winBox._tiles[1].classList.contains('on'), true);

    /* Focused window tile disappears -> clear LA and focus #la-windows container */
    TF.data = {
      ...TF.data,
      latest: {t: nowSec + 60, fetchedAt: nowSec + 60, windows: [baseWins[0]]}
    };
    renderLiveActivity();
    assert.deepEqual(LA, {kind: null, key: null}, 'LA cleared when focused window disappears');
    assert.equal(document.activeElement, winBox, 'focus moved to #la-windows container');

    /* Two swaps in one transaction: each keeps its own key, highlight and readout */
    const sharedA = {
      id: '', t: nowSec - 30, timeIso: mkIso(nowSec - 30), block: 9609060, direction: 'buy',
      alphaAmount: 5, taoAmount: 0.02, volumeUsd: 3.6, trader: '5TraderSHARED', pool: 'SN25 / TAO (0-25)',
      txId: '9609060-0003', explorerUrl: 'https://taostats.io/extrinsic/9609060-0003',
      source: 'geckoterminal pool 0-25/trades'
    };
    const sharedB = {...sharedA, direction: 'sell', alphaAmount: 7, taoAmount: 0.03};
    TF.data = {...TF.data, trades: [sharedA, sharedB]};
    LA = {kind: null, key: null}; LA_SIG = {win: '', tx: ''};
    renderLiveActivity();
    const sRows = txWrap._rows;
    assert.notEqual(sRows[0].dataset.laTx, sRows[1].dataset.laTx, 'swaps sharing a txId must get distinct keys');
    assert.equal(sRows[0].dataset.laTx, laSwapSig(sharedA));
    assert.equal(sRows[1].dataset.laTx, laSwapSig(sharedB));
    sRows[1].focus();
    laPickTx(sRows[1].dataset.laTx);
    assert.deepEqual(LA, {kind: 'tx', key: laSwapSig(sharedB)});
    assert.equal(sRows[1].classList.contains('on'), true, 'picked swap is highlighted');
    assert.equal(sRows[0].classList.contains('on'), false, 'the other swap in the same transaction is not highlighted');
    assert.ok(els['la-readout'].innerHTML.includes('▼ SELL SN25 alpha'), 'readout follows the picked swap direction');
    assert.ok(els['la-readout'].innerHTML.includes('7 \u200e\u05D0'), 'readout shows the picked swap amount');

    /* A refresh keeps that swap selected by its own key, not by list position */
    TF.data = {...TF.data, trades: [swapNew, sharedA, sharedB]};
    renderLiveActivity();
    assert.equal(document.activeElement, txWrap._rows[2], 'focus restored to the swap that shared a transaction');
    assert.deepEqual(LA, {kind: 'tx', key: laSwapSig(sharedB)});
    assert.equal(txWrap._rows[2].classList.contains('on'), true);
    assert.equal(txWrap._rows[1].classList.contains('on'), false);

    /* Rows that agree on every field are still distinct while shown, but a
       rebuild must not guess which twin was selected */
    const twin = {...sharedA};
    TF.data = {...TF.data, trades: [twin, {...twin}]};
    LA = {kind: null, key: null}; LA_SIG = {win: '', tx: ''};
    renderLiveActivity();
    assert.notEqual(txWrap._rows[0].dataset.laTx, txWrap._rows[1].dataset.laTx, 'identical twins still need distinct row keys');
    txWrap._rows[1].focus();
    laPickTx(txWrap._rows[1].dataset.laTx);
    assert.equal(txWrap._rows[1].classList.contains('on'), true);
    assert.equal(txWrap._rows[0].classList.contains('on'), false);
    assert.ok(els['la-readout'].innerHTML.includes('▲ BUY SN25 alpha'));
    TF.data = {...TF.data, trades: [swapNew, twin, {...twin}]};
    renderLiveActivity();
    assert.deepEqual(LA, {kind: null, key: null}, 'ambiguous twin selection must be dropped, not guessed');
    assert.equal(document.activeElement, txWrap, 'focus falls back to #la-tx-wrap for indistinguishable swaps');
  }

  /* =========================================================================
     5. Parent decision: 90D in TAO_RANGES and Compare TAO panel for 90D
     ========================================================================= */
  {
    assert.deepEqual(TAO_RANGES['90d'], {tf: '4d', step: 345600, span: 90 * 86400});

    const sn4h = makeCandles('4h', 14400, 120, nowSec, 1.1, 'bittensor.ai');
    /* Put a real gap in the 90D TAO 4d series by omitting one 4-day slot */
    const all4d = makeCandles('4d', 345600, 60, nowSec, 180, 'coingecko');
    const tao4d = all4d.filter((_, idx) => idx !== all4d.length - 5);

    const asked = [];
    fetchHandler = async url => {
      asked.push(url);
      if (url === '/api/price-archive?timeframe=4h') return {ok: true, status: 200, json: async () => ({timeframe: '4h', stepSeconds: 14400, candles: sn4h})};
      if (url === '/api/price-archive?timeframe=1h') return {ok: true, status: 200, json: async () => ({timeframe: '1h', stepSeconds: 3600, candles: makeCandles('1h', 3600, 24, nowSec, 1.2, 'bittensor.ai')})};
      if (url === '/api/tao-archive?timeframe=4d') return {ok: true, status: 200, json: async () => ({timeframe: '4d', stepSeconds: 345600, candles: tao4d})};
      throw new Error('unexpected 90d fetch: ' + url);
    };

    TAO.arch = {}; TAO.archAt = {}; MS_TAO_ASKED = {}; MS_TAO_SEQ = {};
    MK_RANGE = '90d';
    MS_STYLE = 'terminal';
    document.getElementById('section-markets').classList.add('active');
    await msSelectStyle('compare');

    assert.equal(MK_RANGE, '90d', 'Compare keeps 90d instead of falling back to 30d');
    assert.equal(TAO_RANGE, '90d', 'msRange syncs TAO_RANGE to 90d');
    assert.equal(msRangeBtns[4].disabled, false, '90D button is enabled in Compare');
    assert.ok(asked.includes('/api/tao-archive?timeframe=4d'), '90D Compare loads 4d TAO archive');

    const svg = els['ms-svg'].innerHTML;
    assert.ok(svg.includes('SN25 \u200e\u05D0 / USD · 90D'), 'Compare renders SN25 90D panel');
    assert.ok(svg.includes('TAO / USD · 90D'), 'Compare renders TAO 90D panel');
    assert.ok(svg.includes('/api/tao-archive'), 'TAO panel names /api/tao-archive');
    assert.ok(els['ms-src'].textContent.includes('TAO: stored 4-day intervals from /api/tao-archive'), 'source line names 4-day TAO intervals: ' + els['ms-src'].textContent);

    const taoHits = MS.hits.filter(h => h.panel === 'tao');
    assert.ok(taoHits.length >= 21 && taoHits.length <= 23, '90D slices 60 4d candles to ~22 candles in 90d span (got ' + taoHits.length + ')');

    /* Gap in 90D TAO panel stays non-interactive */
    const gapMatch = svg.match(/<g class="ms-gap" pointer-events="none"><rect x="([\d.]+)" y="([\d.]+)" width="([\d.]+)" height="([\d.]+)"/);
    assert.ok(gapMatch, '90D Compare draws non-interactive gap band');
    assert.equal(msHitAt(+gapMatch[1] + +gapMatch[3] / 2, +gapMatch[2] + +gapMatch[4] / 2), -1, 'gap band has no hit target');
  }

  /* =========================================================================
     6. Overflow findings: stale-window CSV, trade-mix span and error, live-gap
        hit area, TAO refresh failure, swaps meta line
     ========================================================================= */
  {
    /* 28: a stale window must not carry today's quote as a row */
    D.price = {alphaUsd: 0.94, source: 'bittensor-rpc (openTensor archive)', fetchedAt: mkIso(nowSec)};
    const rows = [{t: nowSec - 7200, open: 1, high: 1, low: 1, close: 1, volume: 10, source: 'bittensor.ai', timeframe: '1h'}];
    const staleView = {source: 'archive', range: '24h', rows, live: false, stale: true, windowTo: nowSec - 3600, step: 3600};
    const liveQuoteRows = csv => csv.trim().split('\r\n').filter(l => l.startsWith('live-quote')).length;
    assert.equal(liveQuoteRows(mkCsv(staleView)), 0, 'stale window carried a live quote row');
    assert.equal(liveQuoteRows(mkCsv({...staleView, stale: false})), 1, 'fresh archive dropped the live quote row');

    /* 30: one hour of snapshots is not drawn on a week axis */
    TF.win = 'h1'; TF.hours = 168;
    const hourly = [{t: nowSec - 120, buys: 2, sells: 1}, {t: nowSec - 60, buys: 3, sells: 1}];
    TF.data = {window: 'h1', hours: 1, intervalSeconds: 60, history: hourly};
    assert.equal(tfView(nowSec).rows.length, 0, 'one-hour payload drawn as week history');
    TF.data = {window: 'h1', hours: 168, intervalSeconds: 60, history: hourly};
    assert.equal(tfView(nowSec).rows.length, 2, 'matching payload must draw');
    TF.hours = 1;
    assert.equal(tfView(nowSec).rows.length, 2, 'wider payload must still draw on a narrower span');

    /* 29: an invalid trade-flow body lands in the error text and still renders */
    TF.seq = 100; TF.err = ''; TF.loadedAt = 0; TF.win = 'h1'; TF.hours = 1;
    fetchHandler = async () => ({ok: true, status: 200, json: async () => ({window: 'h1', hours: 1})});
    await tfLoad();
    assert.equal(TF.err, 'Could not load the trade mix.', 'invalid body must set the trade-mix error');
    assert.ok(TF.loadedAt > 0, 'a failed load must still render the panel');

    /* 38: the swaps meta line names a failed fetch while rows are retained */
    const swap = {id: 'swap-1', t: nowSec - 60, timeIso: mkIso(nowSec - 60), block: 9609050, direction: 'buy',
      alphaAmount: 1, taoAmount: 0.01, volumeUsd: 3, trader: '5Trader', pool: 'SN25 / TAO (0-25)',
      txId: '9609050-0001', source: 'geckoterminal pool 0-25/trades'};
    TF.data = {
      source: 'geckoterminal pool 0-25', pool: 'SN25 / TAO (0-25)',
      latest: {t: nowSec - 30, fetchedAt: nowSec - 5, windows: [{window: 'm5', buys: 1, sells: 1, buyers: 1, sellers: 1, uniqueTraders: 1, volumeUsd: 10}]},
      trades: [swap], tradesSource: 'geckoterminal pool 0-25/trades', tradesAsOf: nowSec - 5,
      tradesError: 'pool trades: no data array'
    };
    renderLiveActivity();
    assert.ok(els['la-tx-meta'].textContent.includes('last fetch failed'), 'swaps meta hides the failed refresh: ' + els['la-tx-meta'].textContent);
    TF.data = {...TF.data, tradesError: ''};
    renderLiveActivity();
    assert.ok(!els['la-tx-meta'].textContent.includes('last fetch failed'), 'healthy swaps meta names a failure');

    /* 36: a marked live gap is not a quote hit area */
    const chartEl = document.getElementById('mk-chart');
    chartEl.getBoundingClientRect = () => ({left: 0, top: 0, width: 300, height: 400, bottom: 400});
    const liveView = {
      rows: [{t: nowSec - 180, close: 1, timeframe: '5m'}, {t: nowSec - 90, close: 1.02, timeframe: '5m'}],
      gaps: [[nowSec - 180, nowSec - 90]], x0: nowSec - 3600, x1: nowSec, step: 300, source: 'live', mode: 'live'
    };
    const xOf = t => (t - liveView.x0) / (liveView.x1 - liveView.x0) * 300;
    assert.equal(mkHitRow(liveView, {clientX: xOf(nowSec - 135)}, 'mk-chart', 'mk-lane', 'mk-vol', true), -1,
      'a marked gap opened a quote hit');
    assert.equal(mkHitRow(liveView, {clientX: xOf(nowSec - 179)}, 'mk-chart', 'mk-lane', 'mk-vol', true), 0,
      'a dot on the gap edge must still hit');
    assert.equal(mkHitRow(liveView, {clientX: xOf(nowSec - 90)}, 'mk-chart', 'mk-lane', 'mk-vol', true), 1,
      'the newer dot must still hit');

    /* 31: a failed TAO live refresh is visible while the last quote stays */
    TAO.view = {rows: [{t: nowSec - 120, close: 2.5, kind: 'price sample', source: 'coingecko'}], effectiveLive: true, held: null};
    TAO.lastCheckedTs = nowSec - 60; TAO.lastChangedTs = nowSec - 120; TAO.now = nowSec;
    TAO.interval = 5; TAO.liveErr = true;
    taoUpdateLiveBar(TAO.view);
    assert.ok(els['tao-live-bar'].innerHTML.includes('Could not refresh live quotes.'),
      'TAO live bar hides the failed refresh: ' + els['tao-live-bar'].innerHTML);
    TAO.liveErr = false;
    taoUpdateLiveBar(TAO.view);
    assert.ok(!els['tao-live-bar'].innerHTML.includes('Could not refresh live quotes.'),
      'healthy TAO live bar names a failure');
  }

  /* =========================================================================
     7. Finding 5: a failed hourly summary keeps the range's daily archive
     ========================================================================= */
  {
    const daily = {timeframe: '1d', stepSeconds: 86400, candles: makeCandles('1d', 86400, 30, nowSec, 1.5)};
    const hourly = {timeframe: '1h', stepSeconds: 3600, candles: makeCandles('1h', 3600, 24, nowSec, 1.6)};
    const serve = (one, hour) => {
      const seen = [];
      fetchHandler = url => {
        seen.push(url);
        if (url === '/api/price-archive?timeframe=1d') return one();
        if (url === '/api/price-archive?timeframe=1h') return hour();
        throw new Error('unexpected url: ' + url);
      };
      return seen;
    };
    const ok = d => Promise.resolve({ok: true, status: 200, json: async () => d});
    const bad = () => Promise.resolve({ok: false, status: 503, json: async () => ({})});

    MK.arch = {}; MK.hist = {}; MK.err = ''; MK.hiloErr = ''; MK.loadedAt = 0;
    MK.view = null; MK.raw = null; MK.now = nowSec; MK_RANGE = '30d';
    MS_STYLE = 'terminal'; /* Compare would ask for its own TAO archive on every render */
    let seen = serve(() => ok(daily), bad);
    await mkLoad();
    assert.equal(MK.arch['1d'] && MK.arch['1d'].candles.length, 30, 'a failed hourly summary discarded the daily archive');
    assert.equal(MK.err, '', 'a failed hourly summary reported an archive error over a valid daily series');
    assert.equal(MK.hiloErr, 'Could not load the hourly intervals.', 'the hourly failure must be recorded on the 24h strip');
    assert.ok(MK.view && MK.view.source === 'archive' && MK.view.tf === '1d' && MK.view.rows.length > 0,
      '30d must keep drawing the stored daily series: ' + JSON.stringify([MK.view && MK.view.source, MK.view && MK.view.tf, MK.view && MK.view.rows.length]));
    assert.equal(els['mk-hilo-sub'].textContent, 'Could not load the hourly intervals.', 'the strip must name the hourly failure: ' + els['mk-hilo-sub'].textContent);
    assert.equal(els['mk-hi'].textContent, '—', 'an unavailable hourly read must not invent a 24h high');
    assert.ok(!seen.includes('/api/price-history?range=30d'), 'the daily archive is served without a cache request');

    /* a later successful hourly read clears the strip error */
    seen = serve(() => ok(daily), () => ok(hourly));
    await mkLoad();
    assert.equal(MK.hiloErr, '', 'a successful hourly read must clear the strip error');
    assert.equal(MK.arch['1h'].candles.length, 24);
    assert.equal(els['mk-hilo-sub'].textContent, 'Last 24h, 24 stored hourly intervals', 'the strip recovers: ' + els['mk-hilo-sub'].textContent);

    /* the selected range failing is still an archive error, and the hourly read is kept */
    MK.arch = {}; MK.err = ''; MK.hiloErr = '';
    seen = serve(bad, () => ok(hourly));
    await mkLoad();
    assert.equal(MK.err, 'Could not load the price archive.', 'a failed range archive must still be reported');
    assert.equal(MK.arch['1d'], undefined, 'a failed range archive must not fabricate daily rows');
    assert.equal(MK.arch['1h'].candles.length, 24, 'a failed range archive must not discard the hourly read');
    assert.ok(!seen.includes('/api/price-history?range=30d'), 'a failed range archive must not spend a cache request');
  }

  /* =========================================================================
     8. Finding 4: one in-flight live read per feed, released at a deadline
     ========================================================================= */
  {
    document.hidden = false;
    const priceLive = () => ({ok: true, status: 200, json: async () => ({
      points: [{t: nowSec - 60, close: 0.42, source: 'bittensor-rpc (OnFinality)'}],
      intervalSeconds: 5, pool: {active: 'OnFinality'}
    })});

    /* price feed: a tick that lands mid-read joins it instead of superseding it */
    MK.live = []; MK.liveLoaded = false; MK.liveErr = false; MK.liveSeq = 0; MK.liveLoading = false;
    LIVE_READ_DEADLINE = 15000;
    const dLive = deferred();
    let priceCalls = 0;
    fetchHandler = url => {
      if (url !== '/api/price-live?watch=1') throw new Error('unexpected url: ' + url);
      priceCalls++;
      return dLive.promise;
    };
    const lp1 = mkLoadLive();
    const lp2 = mkLoadLive();
    assert.equal(priceCalls, 1, 'a second live tick superseded the read already in flight');
    dLive.resolve(priceLive());
    await lp1; await lp2;
    assert.equal(MK.liveLoaded, true, 'the one in-flight answer must be applied');
    assert.equal(MK.live.length, 1, 'the in-flight answer must not be discarded as superseded');

    /* the slot is free again, so the next tick reads once more */
    priceCalls = 0;
    fetchHandler = url => {
      if (url !== '/api/price-live?watch=1') throw new Error('unexpected url: ' + url);
      priceCalls++;
      return Promise.resolve(priceLive());
    };
    await mkLoadLive();
    assert.equal(priceCalls, 1, 'a settled read must release its slot');

    /* a stalled read is abandoned at the deadline so the next tick makes progress */
    LIVE_READ_DEADLINE = 20;
    let stalled = true;
    priceCalls = 0;
    fetchHandler = url => {
      if (url !== '/api/price-live?watch=1') throw new Error('unexpected url: ' + url);
      priceCalls++;
      return stalled ? new Promise(() => {}) : Promise.resolve(priceLive());
    };
    const stalledReq = mkLoadLive();
    await new Promise(r => setTimeout(r, 50));
    assert.equal(MK.liveLoading, false, 'a stalled live read must release its loading slot at the deadline');
    assert.equal(MK.liveErr, true, 'a stalled live read must report a failed refresh');
    stalled = false;
    await mkLoadLive();
    assert.equal(priceCalls, 2, 'the tick after the deadline must start a new read');
    assert.equal(MK.liveErr, false, 'the recovered read must clear the failure');
    await stalledReq;
    LIVE_READ_DEADLINE = 15000;

    /* TAO feed: the same one-in-flight rule */
    TAO.live = []; TAO.liveLoaded = false; TAO.liveErr = false; TAO.liveSeq = 0; TAO.liveLoading = false; TAO.view = null;
    const dTao = deferred();
    let taoCalls = 0;
    fetchHandler = url => {
      if (url !== '/api/tao-live?watch=1') throw new Error('unexpected url: ' + url);
      taoCalls++;
      return dTao.promise;
    };
    const ltp1 = taoLoadLive();
    const ltp2 = taoLoadLive();
    assert.equal(taoCalls, 1, 'a second TAO live tick superseded the read already in flight');
    dTao.resolve({ok: true, status: 200, json: async () => ({
      points: [{t: nowSec - 60, close: 280, source: 'coingecko'}],
      current: {t: nowSec, close: 280, source: 'coingecko'},
      intervalSeconds: 5, lastCheckedAt: nowSec, lastChangedAt: nowSec - 60
    })});
    await ltp1; await ltp2;
    assert.equal(TAO.liveLoaded, true, 'the one in-flight TAO answer must be applied');
    assert.equal(TAO.live.length, 1, 'the in-flight TAO answer must not be discarded as superseded');
  }

  /* =========================================================================
     9. A dashboard tick must not restart a load still in flight for the same
        range or window, while a changed range still supersedes it.
     ========================================================================= */
  {
    MS_STYLE = 'terminal'; /* Compare would ask for its own TAO archive on every render */
    document.getElementById('section-markets').classList.add('active');
    TF.loadedAt = Date.now(); /* keep the trade-mix tick out of the archive counts */

    /* markets archive */
    MK.arch = {}; MK.hist = {}; MK.err = ''; MK.hiloErr = ''; MK.loadedAt = 0;
    MK_RANGE = '24h'; MK_LOAD_PENDING = null; MK_LOAD_PENDING_RANGE = '';
    const shownHour = {timeframe: '1h', stepSeconds: 3600, candles: makeCandles('1h', 3600, 4, nowSec, 2.0)};
    const dm1 = deferred();
    let mkCalls = 0;
    fetchHandler = url => {
      if (url !== '/api/price-archive?timeframe=1h') return Promise.reject(new Error('unexpected url: ' + url));
      mkCalls++;
      return dm1.promise;
    };
    const mp1 = mkLoad();
    assert.equal(mkCalls, 1, 'one archive read starts');
    renderMarkets();
    renderMarkets();
    assert.equal(mkCalls, 1, 'a dashboard tick restarted the in-flight archive read');
    dm1.resolve({ok: true, status: 200, json: async () => shownHour});
    await mp1;
    assert.equal(MK_LOAD_PENDING, null, 'the settled archive read must release its slot');
    assert.ok(MK.loadedAt > 0, 'the in-flight archive answer must land');

    /* a changed range still supersedes the read in flight */
    const dmOld = deferred(), dmNew = deferred();
    let rangeCalls = 0;
    fetchHandler = url => {
      if (url !== '/api/price-archive?timeframe=1h') return Promise.reject(new Error('unexpected url: ' + url));
      rangeCalls++;
      return rangeCalls === 1 ? dmOld.promise : dmNew.promise;
    };
    MK.loadedAt = 0; MK_RANGE = '24h';
    const pOld = mkLoad();
    MK_RANGE = '7d';
    renderMarkets();
    assert.equal(rangeCalls, 2, 'a changed range must start its own read instead of reusing the old one');
    dmNew.resolve({ok: true, status: 200, json: async () => ({timeframe: '1h', stepSeconds: 3600, candles: makeCandles('1h', 3600, 4, nowSec, 7.0)})});
    await new Promise(r => setImmediate(r));
    dmOld.resolve({ok: true, status: 200, json: async () => shownHour});
    await pOld;
    assert.equal(MK.arch['1h'].candles[0].close, 7.0, 'a superseded range answer overwrote the newer archive');

    /* once released, the next stale tick reads again */
    const dmNext = deferred();
    let nextCalls = 0;
    fetchHandler = url => {
      if (url !== '/api/price-archive?timeframe=1h') return Promise.reject(new Error('unexpected url: ' + url));
      nextCalls++;
      return dmNext.promise;
    };
    MK.loadedAt = 0;
    renderMarkets();
    assert.equal(nextCalls, 1, 'a settled load must not block the next tick');
    dmNext.resolve({ok: true, status: 200, json: async () => shownHour});
    await new Promise(r => setImmediate(r));
    assert.equal(MK_LOAD_PENDING, null, 'the tick read must release its slot');

    /* TAO archive: the same one-in-flight rule, keyed by range */
    TAO.arch = {}; TAO.archAt = {}; TAO.err = ''; TAO.loadedAt = 0; TAO_RANGE = '24h';
    TAO_LOAD_PENDING = null; TAO_LOAD_PENDING_RANGE = '';
    const dt1 = deferred();
    let taoArchCalls = 0;
    fetchHandler = url => {
      if (url !== '/api/tao-archive?timeframe=30m') return Promise.reject(new Error('unexpected url: ' + url));
      taoArchCalls++;
      return dt1.promise;
    };
    const tp1 = taoLoad();
    renderTaoMarkets();
    renderTaoMarkets();
    assert.equal(taoArchCalls, 1, 'a dashboard tick restarted the in-flight TAO archive read');
    dt1.resolve({ok: true, status: 200, json: async () => ({timeframe: '30m', stepSeconds: 1800, candles: makeCandles('30m', 1800, 4, nowSec, 300, 'coingecko')})});
    await tp1;
    assert.equal(TAO_LOAD_PENDING, null, 'the settled TAO read must release its slot');
    assert.equal(TAO.arch['30m'].candles.length, 4, 'the in-flight TAO archive answer must land');

    /* a changed TAO range still supersedes the read in flight */
    const tdOld = deferred(), tdNew = deferred();
    let taoRangeCalls = 0;
    fetchHandler = url => {
      if (url !== '/api/tao-archive?timeframe=30m' && url !== '/api/tao-archive?timeframe=4h')
        return Promise.reject(new Error('unexpected url: ' + url));
      taoRangeCalls++;
      return taoRangeCalls === 1 ? tdOld.promise : tdNew.promise;
    };
    TAO.loadedAt = 0; TAO_RANGE = '24h';
    const tpOld = taoLoad();
    TAO_RANGE = '7d';
    renderTaoMarkets();
    assert.equal(taoRangeCalls, 2, 'a changed TAO range must start its own read instead of reusing the old one');
    tdNew.resolve({ok: true, status: 200, json: async () => ({timeframe: '4h', stepSeconds: 14400, candles: makeCandles('4h', 14400, 4, nowSec, 400, 'coingecko')})});
    await new Promise(r => setImmediate(r));
    tdOld.resolve({ok: true, status: 200, json: async () => ({timeframe: '30m', stepSeconds: 1800, candles: makeCandles('30m', 1800, 4, nowSec, 100, 'coingecko')})});
    await tpOld;
    assert.equal(TAO.arch['4h'].candles[0].close, 400, 'a superseded TAO answer overwrote the newer archive');
    assert.equal(TAO.arch['30m'].candles[0].close, 300, 'the abandoned TAO range answer must not land');

    /* trade mix: keyed by window and span */
    TF.data = null; TF.err = ''; TF.loadedAt = 0;
    TF_LOAD_PENDING = null; TF_LOAD_PENDING_KEY = '';
    TF.win = 'h24'; TF.hours = 168;
    const dtf1 = deferred();
    let tfCalls = 0;
    fetchHandler = url => {
      if (url !== '/api/trade-flow?window=h24&hours=168') return Promise.reject(new Error('unexpected url: ' + url));
      tfCalls++;
      return dtf1.promise;
    };
    const fp1 = tfLoad();
    renderTradeFlow();
    renderTradeFlow();
    assert.equal(tfCalls, 1, 'a dashboard tick restarted the in-flight trade-flow read');
    dtf1.resolve({ok: true, status: 200, json: async () => ({window: 'h24', latest: null, history: []})});
    await fp1;
    assert.equal(TF_LOAD_PENDING, null, 'the settled trade-flow read must release its slot');
    assert.ok(TF.data && TF.data.window === 'h24', 'the in-flight trade-flow answer must land');
  }

  /* =========================================================================
     10. Stored reads release their in-flight slot at the deadline: a stalled
         TAO archive or trade-mix body must not freeze the tick, and a stalled
         hourly summary must not hold the 30d archive back.
     ========================================================================= */
  {
    document.getElementById('section-markets').classList.add('active');
    STORED_READ_DEADLINE = 20;

    /* TAO archive: the stalled body times out and the tick retries the range */
    TAO.arch = {}; TAO.archAt = {}; TAO.err = ''; TAO.loadedAt = 0; TAO_RANGE = '24h'; TAO.view = null;
    TAO_LOAD_PENDING = null; TAO_LOAD_PENDING_RANGE = '';
    let taoStalled = true, taoFetches = 0;
    const taoGood = () => ({ok: true, status: 200, json: async () => ({timeframe: '30m', stepSeconds: 1800, candles: makeCandles('30m', 1800, 4, nowSec, 300, 'coingecko')})});
    fetchHandler = url => {
      if (url !== '/api/tao-archive?timeframe=30m') return Promise.reject(new Error('unexpected url: ' + url));
      taoFetches++;
      return taoStalled ? new Promise(() => {}) : Promise.resolve(taoGood());
    };
    const taoStuck = taoLoad();
    await new Promise(r => setTimeout(r, 60));
    assert.equal(TAO.err, 'Could not load TAO archive.', 'a stalled TAO archive must report the failure');
    assert.equal(TAO_LOAD_PENDING, null, 'a stalled TAO archive must release its in-flight slot');
    assert.ok(TAO.loadedAt > 0, 'the stalled TAO read must still stamp the panel');
    TAO.loadedAt = 0; /* the five-minute tick is due */
    taoStalled = false;
    renderTaoMarkets();
    assert.equal(taoFetches, 2, 'the tick after a stalled TAO archive must retry the same range');
    await new Promise(r => setImmediate(r));
    assert.equal(TAO.arch['30m'].candles.length, 4, 'the retried TAO archive must land');
    assert.equal(TAO.err, '', 'the retried TAO archive must clear the failure');
    await taoStuck;

    /* trade mix: the stalled body times out and a window click retries */
    TF.data = null; TF.err = ''; TF.loadedAt = 0; TF.win = 'h1'; TF.hours = 24;
    TF_LOAD_PENDING = null; TF_LOAD_PENDING_KEY = '';
    let tfStalled = true;
    const tfSeen = [];
    fetchHandler = url => {
      if (!url.startsWith('/api/trade-flow?')) return Promise.reject(new Error('unexpected url: ' + url));
      tfSeen.push(url);
      if (tfStalled) return new Promise(() => {});
      const w = url.match(/window=([^&]+)/)[1], h = +url.match(/hours=(\d+)/)[1];
      return Promise.resolve({ok: true, status: 200, json: async () => ({window: w, hours: h, intervalSeconds: 60, latest: null, history: []})});
    };
    const tfStuck = tfLoad();
    await new Promise(r => setTimeout(r, 60));
    assert.equal(TF.err, 'Could not load the trade mix.', 'a stalled trade-mix body must report the failure');
    assert.equal(TF_LOAD_PENDING, null, 'a stalled trade-mix read must release its in-flight slot');
    assert.ok(TF.loadedAt > 0, 'the stalled trade-mix read must still render the panel');
    tfStalled = false;
    await tfWindow('h24');
    assert.equal(tfSeen.length, 2, 'a window click after a stalled read must start a new request');
    assert.ok(TF.data && TF.data.window === 'h24', 'the retried trade-mix read must land: ' + JSON.stringify(TF.data && TF.data.window));
    assert.equal(TF.err, '', 'the retried trade-mix read must clear the failure');
    await tfStuck;

    /* 30d markets: the daily archive publishes while the hourly summary stalls */
    MK.arch = {}; MK.hist = {}; MK.err = ''; MK.hiloErr = ''; MK.loadedAt = 0;
    MK.view = null; MK.raw = null; MK.now = nowSec; MK_RANGE = '30d';
    MK_LOAD_PENDING = null; MK_LOAD_PENDING_RANGE = '';
    const daily = {timeframe: '1d', stepSeconds: 86400, candles: makeCandles('1d', 86400, 30, nowSec, 1.5)};
    const hourly = {timeframe: '1h', stepSeconds: 3600, candles: makeCandles('1h', 3600, 24, nowSec, 1.6)};
    let hourlyStalled = true;
    fetchHandler = url => {
      if (url === '/api/price-archive?timeframe=1d') return Promise.resolve({ok: true, status: 200, json: async () => daily});
      if (url === '/api/price-archive?timeframe=1h')
        return hourlyStalled ? new Promise(() => {}) : Promise.resolve({ok: true, status: 200, json: async () => hourly});
      return Promise.reject(new Error('unexpected url: ' + url));
    };
    const mkStuck = mkLoad();
    await new Promise(r => setImmediate(r));
    await new Promise(r => setImmediate(r));
    assert.ok(MK.view && MK.view.source === 'archive' && MK.view.tf === '1d',
      '30d must publish the daily archive while the hourly summary is still pending: ' + JSON.stringify([MK.view && MK.view.source, MK.view && MK.view.tf]));
    assert.ok(MK.loadedAt > 0, 'the published daily archive must stamp the panel');
    assert.equal(MK_LOAD_PENDING, null, 'the daily archive must release its slot without the hourly summary');
    assert.equal(MK.hiloErr, '', 'the hourly summary must not gate the daily publish');
    await mkStuck;
    assert.equal(MK.hiloErr, 'Could not load the hourly intervals.', 'a stalled hourly summary must be reported');
    assert.equal(els['mk-hilo-sub'].textContent, 'Could not load the hourly intervals.', 'the strip must name the stalled summary: ' + els['mk-hilo-sub'].textContent);
    hourlyStalled = false;
    await mkLoad();
    assert.equal(MK.arch['1h'].candles.length, 24, 'a later load must retry and land the hourly summary');
    assert.equal(MK.hiloErr, '', 'the retried hourly summary must clear the strip error');
    MK_RANGE = '24h';
    STORED_READ_DEADLINE = 15000;
  }

  Date.now = origDateNow;
  console.log('cr-pr50-ok');
})().catch(e => { Date.now = origDateNow; console.error(e); process.exitCode = 1; });
`)
	if !nodeReachedMarker(runNodeOut, "cr-pr50-ok") {
		t.Fatalf("the page harness exited before its completion marker:\n%s", runNodeOut)
	}
}

// nodeReachedMarker reports whether the harness printed marker on its own line.
// Without it an unresolved promise lets Node exit 0 with the remaining
// assertions unrun, which would read as a pass.
func nodeReachedMarker(out, marker string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == marker {
			return true
		}
	}
	return false
}
