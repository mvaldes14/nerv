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
    globalThis.dashboardTest = {renderDashboard, loadDashboard,
      resetOperatorState, saveToken, setApi: fn => { api = fn; }};
  })();`, context);
  return {...context.dashboardTest, document};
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
  settings:[{group:'Admission',key:'NERV_ADMISSION_DAILY_MAX_TOKENS',value:1000},{group:'Routing',key:'NERV_AGENTGATEWAY_URL',value:true}]
};

test('shows the actual daily accounting, retained history, and safe settings', () => {
  const {renderDashboard,document} = harness();
  renderDashboard(snapshot);
  const output = document.querySelector('#dashboard-content').textContent;
  for (const value of ['150 remaining','850 used / 1,000','Questions asked','100','Incident investigations completed','not confirmed resolved','list_workloads','sol','NERV_ADMISSION_DAILY_MAX_TOKENS','Configured','in-flight tokens','Individual tool durations are not recorded']) {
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
