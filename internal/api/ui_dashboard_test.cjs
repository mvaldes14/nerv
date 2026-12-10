const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { test } = require('node:test');

class Element {
  constructor(tag) { this.tag = tag; this.children = []; this.value = ''; }
  set textContent(value) { this.value = String(value ?? ''); this.children = []; }
  get textContent() { return [this.value, ...this.children.map(child => child.textContent)].join(' '); }
  append(...children) { this.children.push(...children); }
  replaceChildren(...children) { this.children = children; this.value = ''; }
  reset() {}
}

function harness() {
  const nodes = new Map();
  const storage = new Map();
  const document = {
    createElement: tag => new Element(tag),
    querySelector: selector => {
      if (!nodes.has(selector)) nodes.set(selector, new Element(selector));
      return nodes.get(selector);
    }
  };
  const sessionStorage = {
    getItem: key => storage.get(key),
    setItem: (key, value) => storage.set(key, value),
    removeItem: key => storage.delete(key)
  };
  const context = vm.createContext({document, sessionStorage, TextEncoder, AbortController});
  const source = fs.readFileSync(path.join(__dirname, 'ui/app.js'), 'utf8');
  const setup = source.slice(0, source.indexOf("  $('#auth-form').addEventListener"));
  vm.runInContext(setup + `
    globalThis.dashboardTest = {summarizeDashboard, renderDashboard, loadDashboard,
      resetOperatorState, saveToken, setApi: fn => { api = fn; }};
  })();`, context);
  return {...context.dashboardTest, document};
}

const day = '2026-12-10T20:00:00Z';
const prior = '2026-12-09T20:00:00Z';
const item = (id, source, status) => ({id, source, status, created_at: day, updated_at: '2026-12-10T20:00:04Z'});
const a = item('a', 'http.ask', 'completed');
const b = item('b', 'kubernetes.detector', 'completed');
const c = item('c', 'http.alert', 'failed');
const detail = (incident, created_at, total_tokens, evidence, tools_used = []) => ({
  incident, finding: {created_at, provider: 'agentgateway', model: 'sol',
    budget: {total_tokens, max_tokens: 24000}, tools_used}, evidence
});

test('counts history, UTC recorded tokens and distinct tool use without double counting', () => {
  const {summarizeDashboard} = harness();
  const data = summarizeDashboard([a,b,c], [
    detail(a, day, 100, [{source:'tool.list_workloads',summary:'abc'}, {source:'tool.list_workloads',summary:'é'}], ['list_workloads','describe_resource']),
    detail(b, prior, 200, [{source:'tool.list_workloads',summary:'abc'}], ['list_workloads']),
    {incident:c,evidence:[{source:'tool.describe_resource',summary:'abc'}]}
  ], new Date(day));
  assert.equal(data.counts.asked, 1);
  assert.equal(data.counts.completed, 2);
  assert.equal(data.counts.incidentCompleted, 1);
  assert.equal(data.counts.failed, 1);
  assert.equal(data.tokensToday, 100);
  assert.equal(data.models[0].tokens, 300);
  assert.equal(data.tools[0].name, 'list_workloads');
  assert.equal(data.tools[0].investigations, 2);
  assert.equal(data.tools[0].results, 3);
  assert.equal(data.tools[0].evidenceTokens, 3);
  assert.equal(data.tools[1].investigations, 2);
  assert.equal(data.elapsedCount, 3);
  assert.equal(data.elapsedTotal, 12000);
});

test('empty and partial snapshots do not invent settings or claim complete coverage', () => {
  const {renderDashboard,document} = harness();
  renderDashboard([a], [], true, 1);
  const output = document.querySelector('#dashboard-content').textContent;
  for (const value of ['older history excluded','1 failed to load','Not exposed','Not recorded','not confirmed resolved']) {
    assert.ok(output.includes(value), value);
  }
});

test('dashboard uses bounded read-only detail requests and keeps failures visible', async () => {
  const h = harness();
  h.saveToken('test-token');
  let active = 0, peak = 0, reads = 0;
  h.setApi(async (url, options) => {
    assert.ok(!options.method || options.method === 'GET');
    if (url.startsWith('/investigations?')) return {items:Array.from({length:60},(_,i)=>item(String(i),'http.ask','completed')),has_more:true};
    reads++;
    active++;
    peak = Math.max(peak, active);
    await new Promise(resolve => setImmediate(resolve));
    active--;
    if (url.endsWith('/0')) throw Error('missing');
    return detail(a, day, 100, []);
  });
  await h.loadDashboard();
  assert.equal(reads, 50);
  assert.ok(peak <= 4);
  assert.match(h.document.querySelector('#dashboard-content').textContent, /1 failed to load/);
  assert.match(h.document.querySelector('#dashboard-status').textContent, /Partial snapshot/);
});

test('disconnect invalidates an outstanding dashboard response', async () => {
  const h = harness();
  h.saveToken('test-token');
  let finish;
  h.setApi(() => new Promise(resolve => {finish = resolve;}));
  const pending = h.loadDashboard();
  h.resetOperatorState();
  finish({items:[a],has_more:false});
  await pending;
  assert.equal(h.document.querySelector('#dashboard-content').children.length, 0);
});
