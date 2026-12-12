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
  setAttribute(key, value) { this[key] = value; }
}

function harness() {
  const nodes = new Map();
  const storage = new Map();
  const document = {
    createElement: tag => new Element(tag),
    querySelectorAll: () => [],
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
  const context = vm.createContext({document, sessionStorage, TextEncoder, AbortController, Headers, history: {replaceState() {}}});
  const source = fs.readFileSync(path.join(__dirname, 'ui/app.js'), 'utf8');
  const setup = source.slice(0, source.indexOf("  $('#auth-form').addEventListener"));
  vm.runInContext(setup + `
    globalThis.dashboardTest = {renderDashboard, loadDashboard,
      resetOperatorState, saveToken, token, activateTab, lockOperator,
      setAskLoader: fn => { loadAskHistory = fn; }, setApi: fn => { api = fn; }};
  })();`, context);
  return {...context.dashboardTest, document, setFetch: fn => {context.fetch = fn;}};
}

const snapshot = {
  usage: {
    observed_at:'2026-12-10T20:00:00Z', reset_at:'2026-12-11T00:00:00Z', window_start:'2026-12-04T00:00:00Z',
    daily_tokens:850, daily_token_limit:1000, remaining_tokens:150, active:1, active_limit:2,
    daily_cost:0, daily_cost_limit:0,
    activity:{asked:100,other_investigations:20,completed:110,incident_completed:15,inconclusive:8,failed:2,other:0,mean_elapsed_seconds:4,elapsed_count:120},
    models:[{provider:'agentgateway',model:'sol',findings:5,input_tokens:100,output_tokens:20,total_tokens:120}],
    tools:[{name:'list_workloads',investigations:4,recorded_results:5,estimated_evidence_tokens:100}]
  },
  settings:[{group:'Admission',key:'NERV_ADMISSION_DAILY_MAX_TOKENS',value:1000},{group:'llm',key:'llm.endpoint',value:true},{group:'telemetry',key:'telemetry.otlp_endpoint',value:false}]
};

test('shows the actual daily accounting, retained history, and safe settings', () => {
  const {renderDashboard,document} = harness();
  renderDashboard(snapshot);
  const output = document.querySelector('#dashboard-content').textContent;
  for (const value of ['150 remaining','850 used / 1,000','Questions asked','100','Incident investigations completed','not confirmed resolved','list_workloads','sol','NERV_ADMISSION_DAILY_MAX_TOKENS','llm.endpoint','Configured','Not configured','in-flight tokens','Individual tool durations are not recorded']) {
    assert.ok(output.includes(value), value);
  }
});

test('exhausted and unlimited budgets are distinct and no model usage is invented', () => {
  const {renderDashboard,document} = harness();
  renderDashboard({...snapshot,usage:{...snapshot.usage,daily_tokens:1200,remaining_tokens:0}});
  assert.match(document.querySelector('#dashboard-content').textContent,/0 remaining/);
  renderDashboard({...snapshot,usage:{...snapshot.usage,daily_token_limit:0,remaining_tokens:null,models:[],tools:[]}});
  assert.match(document.querySelector('#dashboard-content').textContent,/Unlimited/);
  assert.match(document.querySelector('#dashboard-content').textContent,/No model usage recorded/);
});

test('uses a single authenticated API read and surfaces read failure', async () => {
  const h = harness();
  h.saveToken('test-token');
  let reads = 0;
  h.setApi(async (url, options) => {
    assert.equal(url, '/api/stats');
    assert.ok(!options.method || options.method === 'GET');
    assert.ok(options.signal);
    reads++;
    return snapshot;
  });
  await h.loadDashboard();
  assert.equal(reads, 1);
  assert.match(h.document.querySelector('#dashboard-status').textContent,/Snapshot/);
  h.setApi(async () => {throw Error('stats unavailable');});
  await h.loadDashboard();
  assert.match(h.document.querySelector('#dashboard-status').textContent,/stats unavailable/);
  assert.equal(h.document.querySelector('#dashboard-content').children.length, 0);
});

test('disconnect and newer refresh invalidate outstanding responses', async () => {
  const h = harness();
  h.saveToken('test-token');
  let finish;
  h.setApi(() => new Promise(resolve => {finish = resolve;}));
  const pending = h.loadDashboard();
  h.resetOperatorState();
  finish(snapshot);
  await pending;
  assert.equal(h.document.querySelector('#dashboard-content').children.length, 0);
  let finishOld;
  h.setApi(() => new Promise(resolve => {finishOld = resolve;}));
  const old = h.loadDashboard();
  h.setApi(async () => ({...snapshot,usage:{...snapshot.usage,remaining_tokens:25}}));
  await h.loadDashboard();
  finishOld(snapshot);
  await old;
  assert.match(h.document.querySelector('#dashboard-content').textContent,/25 remaining/);
  assert.doesNotMatch(h.document.querySelector('#dashboard-content').textContent,/150 remaining/);
});

test('leaving dashboard aborts its request, resets refresh, and ignores stale completion', async () => {
  const h = harness();
  h.saveToken('test-token');
  h.setAskLoader(() => {});
  let finish, signal;
  h.setApi((url, options) => new Promise(resolve => {finish = resolve; signal = options.signal;}));
  const pending = h.loadDashboard();
  const refresh = h.document.querySelector('#refresh-dashboard');
  assert.equal(refresh.disabled, true);
  h.activateTab('ask');
  assert.equal(signal.aborted, true);
  assert.equal(refresh.disabled, false);

  let finishNew;
  h.setApi(() => new Promise(resolve => {finishNew = resolve;}));
  const newer = h.loadDashboard();
  finish(snapshot);
  await pending;
  assert.equal(refresh.disabled, true);
  assert.equal(h.document.querySelector('#dashboard-content').children.length, 0);
  finishNew({...snapshot,usage:{...snapshot.usage,remaining_tokens:20}});
  await newer;
  assert.equal(refresh.disabled, false);
  assert.match(h.document.querySelector('#dashboard-content').textContent,/20 remaining/);
});

test('an aborted 401 response cannot disconnect a newer authenticated session', async () => {
  const h = harness();
  h.saveToken('old-token');
  let complete;
  h.setFetch(() => new Promise(resolve => {complete = resolve;}));
  const pending = h.loadDashboard();
  h.lockOperator();
  h.saveToken('new-token');
  complete({status:401,ok:false,headers:new Headers({'content-type':'application/json'}),json:async()=>({error:'unauthorized'})});
  await pending;
  assert.equal(h.token(), 'new-token');
  assert.equal(h.document.querySelector('#dashboard-content').children.length, 0);
});

test('a current unauthorized response still disconnects the operator', async () => {
  const h = harness();
  h.saveToken('expired-token');
  h.setFetch(async () => ({status:401,ok:false,headers:new Headers({'content-type':'application/json'}),json:async()=>({error:'unauthorized'})}));
  await h.loadDashboard();
  assert.equal(h.token(), '');
  assert.equal(h.document.querySelector('#operator-shell').hidden, true);
});
