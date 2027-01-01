const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { test } = require('node:test');

class Element {
  constructor(tag) { this.tag = tag; this.children = []; this.value = ''; }
  set textContent(value) { this.value = String(value ?? ''); this.children = []; }
  get textContent() { return [this.value, ...this.children.map(child => child.textContent)].join(' '); }
  get firstElementChild() { return this.children[0] || null; }
  querySelectorAll(selector) {
    return this.children.filter(child => child.className?.split(' ').includes(selector.slice(1)));
  }
  append(...children) { this.children.push(...children); }
  replaceChildren(...children) { this.children = children; this.value = ''; }
  dataset = {};
  fields = {};
  listeners = {};
  classes = new Set();
  classList = {toggle: (name, active) => active ? this.classes.add(name) : this.classes.delete(name)};
  reset() { this.fields = {}; this.resetCalled = true; }
  setAttribute(key, value) { this[key] = value; }
  removeAttribute(key) { delete this[key]; }
  contains(node) { return this === node || this.children.some(child => child.contains(node)); }
  focus() {}
  setCustomValidity(value) { this.validation = value; }
  reportValidity() {}
  addEventListener(type, listener) { this.listeners[type] = listener; }
  fire(type) { return this.listeners[type]?.({currentTarget: this, preventDefault() {}}); }
}

function harness({preferences = new Map(), systemLight = false} = {}) {
  const nodes = new Map();
  const storage = new Map();
  const html = fs.readFileSync(path.join(__dirname, 'ui/index.html'), 'utf8');
  const tabs = Array.from(html.matchAll(/data-tab="([^"]+)"/g), ([, name]) => {
    const link = new Element('a');
    link.dataset.tab = name;
    return link;
  });
  const panels = Array.from(html.matchAll(/id="([^"]+)" class="tab-panel/g), ([, id]) => Object.assign(new Element('section'), {id}));
  const suggestion = Object.assign(new Element('button'), {textContent: 'What is the current health of the cluster?'});
  const document = {
    documentElement: new Element('html'),
    createElement: tag => new Element(tag),
    createTextNode: value => Object.assign(new Element('#text'), {textContent: value}),
    querySelectorAll: selector => ({'.tab': tabs, '.tab-panel': panels, '#suggestions button': [suggestion]})[selector] || [],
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
  const location = {hash: ''};
  const window = new Element('window');
  window.confirm = () => true;
  const media = Object.assign(new Element('MediaQueryList'), {matches: systemLight});
  window.matchMedia = query => {
    assert.equal(query, '(prefers-color-scheme: light)');
    return media;
  };
  const localStorage = {
    getItem: key => preferences.get(key),
    setItem: (key, value) => preferences.set(key, value)
  };
  const setHash = (_, __, hash) => { location.hash = hash; };
  let expire, scheduledDelay;
  const context = vm.createContext({
    document, localStorage, sessionStorage, TextEncoder, AbortController, Headers, TypeError, window, location, URLSearchParams, Blob,
    navigator: {}, URL: {},
    FormData: class { constructor(form) { this.fields = form.fields; } get(name) { return this.fields[name]; } },
    history: {replaceState: setHash, pushState: setHash},
    setTimeout: (fn, delay) => { expire = fn; scheduledDelay = delay; return fn; }, clearTimeout: () => {},
    setInterval: () => 1, clearInterval: () => {}
  });
  const source = fs.readFileSync(path.join(__dirname, 'ui/app.js'), 'utf8');
  vm.runInContext(source.replace('  initialize();', `
    globalThis.uiTest = {renderDashboard, loadDashboard, initialize,
      resetOperatorState, saveToken, token, activateTab, lockOperator,
      setRecentLoader: fn => { loadRecent = fn; }, setApi: fn => { api = fn; }};
  `), context);
  return {...context.uiTest, document, tabs, panels, suggestion, location,
    setSystemLight: matches => { media.matches = matches; media.fire('change'); },
    expireRequest: () => expire(),
    scheduledDelay: () => scheduledDelay,
    hashChange: hash => { location.hash = hash; window.fire('hashchange'); },
    setFetch: fn => {context.fetch = fn;},
    setClipboard: clipboard => {context.navigator.clipboard = clipboard;},
    setObjectURL: create => {context.URL.createObjectURL = create;},
    setConfirm: fn => {window.confirm = fn;},
    setParsedMarkdown: fn => {
      context.Node = {TEXT_NODE: 3};
      context.DOMParser = class { parseFromString(html) { return {body: {childNodes: fn(html)}}; } };
    }};
}

const settle = () => new Promise(resolve => setImmediate(resolve));
const byID = (h, id) => h.document.querySelector('#' + id);
const find = (node, content) => node.textContent.trim() === content ? node : node.children.map(child => find(child, content)).find(Boolean);
const withTag = (node, tag) => node.tag === tag ? node : node.children.map(child => withTag(child, tag)).find(Boolean);

test('theme defaults to System, follows OS changes, and persists explicit choices', () => {
  const preferences = new Map([['nerv.operator.theme', 'unsupported']]);
  const h = harness({preferences, systemLight: true});
  const select = byID(h, 'theme');
  const current = () => h.document.documentElement.dataset.theme;
  assert.equal(select.value, 'system');
  assert.equal(current(), 'light');
  select.value = 'dark';
  select.fire('change');
  assert.equal(current(), 'dark');
  h.setSystemLight(false);
  h.setSystemLight(true);
  assert.equal(current(), 'dark');
  h.lockOperator();
  assert.equal(current(), 'dark');

  const reload = harness({preferences, systemLight: true});
  const restored = byID(reload, 'theme');
  assert.equal(restored.value, 'dark');
  assert.equal(reload.document.documentElement.dataset.theme, 'dark');
  restored.value = 'system';
  restored.fire('change');
  assert.equal(reload.document.documentElement.dataset.theme, 'light');
  reload.setSystemLight(false);
  assert.equal(reload.document.documentElement.dataset.theme, 'dark');
});

test('theme changes still apply when browser storage is unavailable', () => {
  const unavailable = {
    get() { throw new Error('storage blocked'); },
    set() { throw new Error('storage blocked'); }
  };
  const h = harness({preferences: unavailable});
  const select = byID(h, 'theme');
  assert.equal(select.value, 'system');
  select.value = 'light';
  select.fire('change');
  assert.equal(h.document.documentElement.dataset.theme, 'light');
});

const seed = {
  id: 'first', source: 'http.ask', question: 'Why did checkout restart?', status: 'inconclusive',
  created_at: '2026-12-01T10:00:00Z', target: {namespace: 'apps', name: 'checkout'}, confidence: 'low'
};

function stubInvestigations(h, read) {
  h.saveToken('test-token');
  const calls = [];
  h.setApi(async (url, options = {}) => {
    calls.push({url, ...options});
    if (url === '/auth/check') return {authenticated: true};
    if (url === '/investigations/filter-options') return {
      sources: ['http.ask', 'cli', 'http.alert', 'kubernetes.detector', 'event.other'], statuses: ['completed', 'running']
    };
    if (url.endsWith('/remediation-proposals')) return {items: []};
    return read(url, options);
  });
  return calls;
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

test('detail downloads and copies the authenticated server export', async () => {
  const h = harness();
  h.saveToken('test-token');
  h.location.hash = '#history/first';
  const seen = [];
  const markdown = '# Export\n\n> Partial results\n';
  const json = '{"partial":true}';
  const filename = 'investigation-2026-12-01-first.json';
  const respond = body => new Response(JSON.stringify(body), {headers: {'Content-Type': 'application/json'}});
  h.setFetch(async (url, options) => {
    assert.equal(options.headers.get('Authorization'), 'Bearer test-token');
    if (url === '/auth/check') return respond({authenticated: true});
    if (url === '/investigations/first') return respond({incident: seed});
    if (url.includes('/export?')) {
      seen.push(url);
      if (url.endsWith('markdown')) return new Response(markdown, {headers: {'Content-Type': 'text/markdown'}});
      return new Response(json, {headers: {'Content-Type': 'application/json', 'Content-Disposition': `attachment; filename=${filename}`}});
    }
    return respond({items: []});
  });
  let copied;
  h.setClipboard({writeText: async value => {copied = value;}});
  let downloaded, blob;
  h.setObjectURL(value => {blob = value; return 'blob:local';});
  const create = h.document.createElement;
  h.document.createElement = tag => {
    const element = create(tag);
    element.click = () => {downloaded = {filename: element.download, href: element.href};};
    element.remove = () => {};
    return element;
  };
  await h.initialize();
  await settle();
  const detail = byID(h, 'detail');
  assert.match(detail.textContent, /labeled as partial/);
  assert.ok(find(detail, 'Download Markdown'));
  await find(detail, 'Copy as Markdown').fire('click');
  assert.equal(copied, markdown);
  assert.match(detail.textContent, /Copied Markdown/);
  await find(detail, 'Download JSON').fire('click');
  assert.deepEqual(downloaded, {filename, href: 'blob:local'});
  assert.equal(await blob.text(), json);
  assert.deepEqual(seen, ['/investigations/first/export?format=markdown', '/investigations/first/export?format=json']);
});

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
  h.setRecentLoader(() => {});
  let finish, signal;
  h.setApi((url, options) => new Promise(resolve => {finish = resolve; signal = options.signal;}));
  const pending = h.loadDashboard();
  const refresh = h.document.querySelector('#refresh-dashboard');
  assert.equal(refresh.disabled, true);
  h.activateTab('investigate');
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

test('launches independent requests, guards duplicate submissions and opens standalone detail', async () => {
  const h = harness();
  let reply;
  const calls = stubInvestigations(h, url => {
    if (url === '/ask') return new Promise(resolve => { reply = resolve; });
    if (url === '/investigations/first') return {incident: seed, finding: {answer: 'Some evidence was unavailable.'}};
    if (url === '/investigations?category=manual&limit=5') return {items: [seed]};
    throw Error('Unexpected URL ' + url);
  });
  await h.initialize();
  await settle();
  assert.equal(h.location.hash, '#investigate');
  assert.equal(byID(h, 'recent-list').children[0].href, '#history/first');
  h.suggestion.fire('click');
  assert.match(byID(h, 'question').value, /current health/);
  assert.equal(calls.filter(x => x.url === '/ask').length, 0);

  const form = byID(h, 'investigation-form');
  form.fields = {question: '  ', namespace: 'apps'};
  await form.fire('submit');
  assert.match(byID(h, 'question').validation, /Enter an investigation/);
  form.fields = {question: '  ' + seed.question, namespace: ' apps ', kind: 'Deployment', name: 'checkout', container: 'web'};
  const running = form.fire('submit');
  await form.fire('submit');
  assert.equal(byID(h, 'launch-running').hidden, false);
  assert.equal(byID(h, 'run-investigation').disabled, true);
  assert.match(byID(h, 'launch-elapsed').textContent, /elapsed/);
  assert.match(byID(h, 'running-question').textContent, /checkout/);
  const posts = () => calls.filter(x => x.url === '/ask').map(x => JSON.parse(x.body));
  assert.deepEqual(posts(), [{question: seed.question, target: {namespace: 'apps', kind: 'Deployment', name: 'checkout', container: 'web'}}]);

  reply({id: 'first', answer: 'Must be rendered from detail, not POST'});
  await running;
  await settle();
  assert.equal(h.location.hash, '#history/first');
  const detail = byID(h, 'detail');
  assert.match(detail.textContent, /Inconclusive.*Some evidence was unavailable/s);
  assert.doesNotMatch(detail.textContent, /Suggest GitOps fix/);
  assert.doesNotMatch(detail.textContent, /Must be rendered/);
  find(detail, 'New Investigation').fire('click');
  assert.equal(h.location.hash, '#investigate');
  assert.equal(byID(h, 'target-options').open, false);
  assert.deepEqual(form.fields, {});
  form.fields = {question: 'Another question'};
  const second = form.fire('submit');
  assert.deepEqual(posts()[1], {question: 'Another question'});
  reply({id: 'first'});
  await second;
});

test('History and Incidents share filters and pagination, with legacy deep links classified by source', async () => {
  const h = harness();
  const alert = {...seed, id: 'alert/1', source: 'http.alert', status: 'completed', question: 'Alert question'};
  const calls = stubInvestigations(h, url => {
    if (url === '/investigations/alert%2F1') return {incident: alert, notifications: [{sink: 'gotify', status: 'sent'}]};
    if (url === '/investigations/first') return {incident: seed};
    if (url.startsWith('/investigations?')) return {
      items: url.includes('category=manual') ? [seed] : [alert], has_more: !url.includes('offset=25')
    };
    throw Error('Unexpected URL ' + url);
  });
  h.location.hash = '#incidents/alert%2F1';
  await h.initialize();
  await settle();
  assert.equal(h.location.hash, '#incidents/alert%2F1');
  assert.equal(h.tabs.find(x => x.dataset.tab === 'incidents')['aria-current'], 'page');
  assert.match(byID(h, 'detail').textContent, /Notification state.*gotify/s);
  assert.doesNotMatch(byID(h, 'detail').textContent, /New Investigation/);
  assert.match(h.document.querySelector('#filters select[name="source"]').textContent, /event\.other/);
  assert.doesNotMatch(h.document.querySelector('#filters select[name="source"]').textContent, /http\.ask|cli/);

  h.hashChange('#incidents/first');
  await settle();
  assert.equal(h.location.hash, '#history/first');
  assert.equal(byID(h, 'investigation-browser').hidden, true);
  assert.equal(find(byID(h, 'detail'), 'Back to History').href, '#history');

  h.hashChange('#history');
  await settle();
  assert.equal(h.tabs.find(x => x.dataset.tab === 'history')['aria-current'], 'page');
  assert.equal(byID(h, 'source-filter').hidden, true);
  assert.match(byID(h, 'incident-list').textContent, /apps \/ checkout.*Low confidence/s);
  byID(h, 'filters').fields = {status: 'inconclusive', namespace: 'apps', workload: 'checkout'};
  byID(h, 'filters').fire('submit');
  await settle();
  byID(h, 'next').fire('click');
  await settle();
  const query = new URL(calls.at(-1).url, 'http://example.test').searchParams;
  assert.deepEqual(Object.fromEntries(query), {limit: '25', offset: '25', category: 'manual', status: 'inconclusive', namespace: 'apps', workload: 'checkout'});
  assert.equal(byID(h, 'next').disabled, true);
});

test('detail hides retired gateway fields and shows only non-default policy actions', async () => {
  const h = harness();
  const legacy = {...seed, id: 'legacy', source: 'http.alert', status: 'completed'};
  const gateway = {
    provider: 'nerv.local',
    reason: 'Decision Gateway not configured; default NERV policy',
    request_id: 'old-decision-id',
    review_required: true
  };
  const budget = {
    quality_reviews: 3,
    quality_review_failures: 1,
    quality_rejections: 1,
    quality_provider: 'old-quality-provider',
    quality_request_id: 'old-quality-id',
    total_tokens: 321
  };
  stubInvestigations(h, url => {
    if (url === '/investigations/first') return {incident: seed, finding: {
      decision: {...gateway, action: 'investigate'}, budget, provider: 'model-gateway'
    }};
    if (url === '/investigations/legacy') return {incident: legacy, finding: {
      decision: {...gateway, action: 'suppress'}, answer: 'Investigation suppressed by policy.', budget
    }};
    if (url.startsWith('/investigations?')) return {items: [legacy]};
    throw Error('Unexpected URL ' + url);
  });
  h.location.hash = '#history/first';
  await h.initialize();
  await settle();
  const detail = byID(h, 'detail');
  assert.doesNotMatch(detail.textContent, /Decision action/);
  assert.match(detail.textContent, /Model provider\s+model-gateway/);
  assert.match(detail.textContent, /Tokens\s+321/);

  const removed = /Decision provider|Decision reason|Decision request ID|Review required|Quality review|Quality rejection|Quality provider|Quality request ID|nerv\.local|Decision Gateway not configured|old-(?:decision|quality)/;
  assert.doesNotMatch(detail.textContent, removed);
  h.hashChange('#incidents/legacy');
  await settle();
  assert.match(detail.textContent, /Policy outcome\s+Investigation suppressed by policy\./);
  assert.match(detail.textContent, /Decision action\s+suppress/);
  assert.doesNotMatch(detail.textContent, removed);
});

test('running details recovered through History retain refresh and cancellation', async () => {
  const h = harness();
  const running = {...seed, status: 'running'};
  const calls = stubInvestigations(h, (url, options) => {
    if (url === '/investigations/first/cancel') {
      assert.equal(options.method, 'POST');
      return {incident: {...running, status: 'failed'}};
    }
    if (url === '/investigations/first') return {incident: running};
    throw Error('Unexpected URL ' + url);
  });
  h.location.hash = '#history/first';
  await h.initialize();
  await settle();
  const detail = byID(h, 'detail');
  assert.match(detail.textContent, /checkout restart.*Running.*elapsed.*collecting and analyzing evidence/s);
  assert.doesNotMatch(detail.textContent, /Suggest GitOps fix/);
  await find(detail, 'Refresh status').fire('click');
  await settle();
  assert.equal(calls.filter(call => call.url === '/investigations/first').length, 2);
  await find(detail, 'Cancel investigation').fire('click');
  await settle();
  assert.match(detail.textContent, /Cancellation requested successfully.*Failed/s);
  assert.equal(find(detail, 'Cancel investigation'), undefined);
  assert.doesNotMatch(detail.textContent, /Suggest GitOps fix/);
});

const pendingProposal = {
  id: 'proposed', summary: 'Scale checkout', status: 'pending', executor: 'gitops',
  expected_state: {replicas: 2}, desired_change: {replicas: 3}, rendered_diff: '+ replicas: 3',
  expires_at: new Date(Date.now() + 3600000).toISOString()
};

test('completed detail requests one authenticated GitOps review and opens the returned proposal for human approval', async () => {
  const h = harness();
  h.saveToken('operator');
  const calls = [];
  let finish;
  const respond = body => new Response(JSON.stringify(body), {headers: {'Content-Type': 'application/json'}});
  h.setFetch(async (url, options) => {
    calls.push({url, ...options});
    if (url === '/investigations/alert%2F1') return respond({incident: {...seed, status: 'completed', id: 'alert/1'}});
    if (url.endsWith('/remediation-review')) return new Promise(resolve => { finish = resolve; });
    if (url === '/remediation-proposals') return respond({items: [{id: 'other', summary: 'Other proposal'}]});
    return respond({items: []});
  });
  byID(h, 'remediation-status').value = 'approved';
  h.activateTab('history', 'alert/1');
  await settle();
  const detail = byID(h, 'detail');
  const button = find(detail, 'Suggest GitOps fix');
  assert.match(detail.textContent, /Only replica count changes.*human must approve/s);
  assert.equal(calls.filter(c => c.method === 'POST').length, 0);
  const review = button.fire('click');
  await button.fire('click');
  assert.equal(button.disabled, true);
  assert.match(detail.textContent, /Reviewing investigation/);
  finish(respond({proposal: pendingProposal}));
  await review;
  await settle();
  const posts = calls.filter(c => c.method === 'POST');
  assert.equal(posts.length, 1);
  assert.equal(posts[0].url, '/investigations/alert%2F1/remediation-review');
  assert.equal(posts[0].body, undefined);
  assert.equal(posts[0].headers.get('Authorization'), 'Bearer operator');
  assert.equal(h.location.hash, '#remediation');
  assert.equal(byID(h, 'remediation-status').value, '');
  assert.match(byID(h, 'remediation-list').textContent, /Other proposal/);
  const proposal = byID(h, 'remediation-detail');
  assert.match(proposal.textContent, /Scale checkout.*pending.*2 → 3.*\+ replicas: 3/s);
  assert.ok(find(proposal, 'Approve'));
  assert.ok(find(proposal, 'Reject'));
  assert.doesNotMatch(proposal.textContent, /Submit GitHub PR|Execute Kubernetes change/);
});

test('Remediation review trims incident IDs, shows abstention and errors, and permits retry', async () => {
  const h = harness();
  h.saveToken('operator');
  const posts = [];
  h.setFetch(async (url, options) => {
    if (options.method !== 'POST') return Response.json({items: []});
    posts.push({url, body: options.body});
    if (posts.length === 1) return Response.json({error: 'Review unavailable'}, {status: 503});
    if (posts.length === 2) return Response.json({reason: 'No evidence <script>'});
    return Response.json({});
  });
  h.activateTab('remediation');
  await settle();
  const form = byID(h, 'remediation-review').firstElementChild;
  assert.match(form.textContent, /Incident ID.*Only replica count changes/s);
  const input = withTag(form, 'input');
  const button = find(form, 'Suggest GitOps fix');
  input.value = '   ';
  await form.fire('submit');
  assert.match(form.textContent, /Enter an incident ID/);
  assert.equal(posts.length, 0);
  input.value = '  first#1  ';
  await form.fire('submit');
  assert.deepEqual(posts, [{url: '/investigations/first%231/remediation-review', body: undefined}]);
  assert.match(form.textContent, /GitOps review failed: Review unavailable/);
  assert.equal(button.disabled, false);
  await form.fire('submit');
  assert.match(form.textContent, /No fix proposed: No evidence <script>/);
  assert.equal(withTag(form, 'script'), undefined);
  await form.fire('submit');
  assert.match(form.textContent, /No fix proposed\./);
  assert.equal(input.disabled, false);
  assert.equal(find(byID(h, 'remediation-detail'), 'Approve'), undefined);
});

test('an older queue cannot replace a suggested fix and a newer manual selection wins over a late review', async () => {
  const h = harness();
  h.saveToken('operator');
  const other = {...pendingProposal, id: 'other', summary: 'Scale inventory'};
  let finishQueue, finishReview;
  h.setApi(async url => {
    if (url === '/remediation-proposals' && !finishQueue) return new Promise(resolve => { finishQueue = resolve; });
    if (url === '/remediation-proposals') return {items: [other, pendingProposal]};
    if (url === '/investigations/first/remediation-review') return {proposal: pendingProposal};
    if (url === '/investigations/second/remediation-review') return new Promise(resolve => { finishReview = resolve; });
    throw Error('Unexpected URL ' + url);
  });
  h.activateTab('remediation');
  const submit = id => {
    const form = byID(h, 'remediation-review').firstElementChild;
    withTag(form, 'input').value = id;
    return form.fire('submit');
  };
  await submit('first');
  finishQueue({items: [other]});
  await settle();
  const list = byID(h, 'remediation-list');
  const detail = byID(h, 'remediation-detail');
  assert.equal(list.children.length, 2);
  assert.match(list.children[1].className, /active/);
  assert.match(detail.textContent, /Scale checkout/);
  const pending = submit('second');
  list.firstElementChild.fire('click');
  finishReview({proposal: pendingProposal});
  await pending;
  assert.match(detail.textContent, /Scale inventory/);
  assert.doesNotMatch(byID(h, 'remediation-review').textContent, /Reviewing investigation/);
});

test('leaving a review or disconnecting ignores late proposals, even after reopening the same investigation', async () => {
  const h = harness();
  let finish, signal;
  stubInvestigations(h, (url, options) => {
    if (url.endsWith('/remediation-review')) return new Promise(resolve => { finish = resolve; signal = options.signal; });
    return {incident: {...seed, status: 'completed'}};
  });
  h.activateTab('history', 'first');
  await settle();
  const review = find(byID(h, 'detail'), 'Suggest GitOps fix').fire('click');
  h.activateTab('history', 'first');
  assert.equal(signal.aborted, true);
  finish({proposal: pendingProposal});
  await review;
  assert.equal(h.location.hash, '#history/first');
  h.activateTab('remediation');
  const form = byID(h, 'remediation-review').firstElementChild;
  const input = withTag(form, 'input');
  input.value = 'first';
  const pending = form.fire('submit');
  assert.equal(input.disabled, true);
  h.lockOperator();
  h.saveToken('test-token');
  assert.equal(signal.aborted, true);
  finish({proposal: pendingProposal});
  await pending;
  assert.equal(byID(h, 'remediation-review').children.length, 0);
  assert.doesNotMatch(byID(h, 'remediation-detail').textContent, /Scale checkout/);
});

test('operators can edit and confirm deletion of notes without changing the finding', async () => {
  const h = harness();
  const path = '/investigations/first/notes';
  const note = {id: 'n1', markdown: '**Note**', html: 'safe rendered note', created_at: seed.created_at};
  h.setParsedMarkdown(html => [
    {tagName: 'STRONG', childNodes: [{nodeType: 3, textContent: html}]},
    {tagName: 'SCRIPT', childNodes: [{nodeType: 3, textContent: 'Disallowed element'}]}
  ]);
  const calls = stubInvestigations(h, (url, options) => {
    if (url === '/investigations/first') return {incident: seed, finding: {answer: 'Original AI conclusion'}};
    if (url === path && options.method === 'POST') {
      assert.deepEqual(JSON.parse(options.body), {markdown: note.markdown});
      return note;
    }
    if (url === `${path}/n1` && options.method === 'PUT') {
      assert.deepEqual(JSON.parse(options.body), {markdown: 'Updated note'});
      return {...note, markdown: 'Updated note', html: 'Updated rendered note', edited_at: seed.created_at};
    }
    if (url === `${path}/n1` && options.method === 'DELETE') return {};
    throw Error('Unexpected URL ' + url);
  });
  h.location.hash = '#history/first';
  await h.initialize();
  await settle();
  const detail = byID(h, 'detail');
  const form = withTag(detail, 'form');
  const input = withTag(form, 'textarea');
  assert.match(detail.textContent, /Notes follow this investigation’s retention policy/);
  assert.match(detail.textContent, /No operator notes yet/);
  input.value = note.markdown;
  await form.fire('submit');
  assert.match(detail.textContent, /Original AI conclusion.*Operator-authored.*Created:.*Not edited.*safe rendered note/s);
  assert.doesNotMatch(detail.textContent, /Disallowed element/);
  find(detail, 'Edit note').fire('click');
  assert.equal(input.value, note.markdown);
  input.value = 'Updated note';
  await form.fire('submit');
  assert.match(detail.textContent, /Last edited:.*Updated rendered note/s);
  h.setConfirm(() => false);
  await find(detail, 'Delete note').fire('click');
  assert.equal(calls.filter(call => call.method === 'DELETE').length, 0);
  h.setConfirm(() => true);
  await find(detail, 'Delete note').fire('click');
  assert.equal(calls.filter(call => call.method === 'DELETE').length, 1);
  assert.match(detail.textContent, /Original AI conclusion.*No operator notes yet.*Note deleted/s);
});

test('HTTP failures and browser timeouts point to durable History without claiming the run failed', async () => {
  const h = harness();
  let failure = 'http';
  stubInvestigations(h, async (url, options) => {
    if (url === '/investigations?category=manual&limit=5') return {items: null};
    if (url === '/ask' && failure === 'http') throw Object.assign(new Error('upstream unavailable'), {status: 503});
    if (url === '/ask' && failure === 'offline') throw new TypeError('Failed to fetch');
    if (url === '/ask') return new Promise((_, reject) => options.signal.addEventListener('abort', () => reject(options.signal.reason)));
    throw Error('Unexpected URL ' + url);
  });
  await h.initialize();
  const form = byID(h, 'investigation-form');
  form.fields = {question: 'Check cluster health'};
  await form.fire('submit');
  assert.match(byID(h, 'launch-status').textContent, /Request failed \(HTTP 503\).*Check History/);
  failure = 'offline';
  await form.fire('submit');
  assert.match(byID(h, 'launch-status').textContent, /Could not reach the investigation API/);
  failure = 'timeout';
  const pending = form.fire('submit');
  h.expireRequest();
  await pending;
  assert.match(byID(h, 'launch-status').textContent, /request timed out.*does not confirm the investigation stopped.*Check History/);
  assert.equal(byID(h, 'run-investigation').disabled, false);
  assert.equal(h.location.hash, '#investigate');
});

test('maintenance silence can be enabled and resumed without changing startup configuration', async () => {
  const h = harness();
  h.saveToken('test-token');
  const calls = [];
  const until = new Date(Date.now() + 3600000).toISOString();
  h.setApi(async (url, options) => {
    if (url === '/api/stats') return {...snapshot, detector_silence: {active:false}};
    calls.push([url, options.method, options.body ? JSON.parse(options.body) : null]);
    return options.method === 'PUT' ? {active:true, until, remaining_seconds:3600, reason:'Node upgrades'} : {active:false};
  });
  await h.loadDashboard();
  const root = byID(h, 'dashboard-content');
  assert.match(root.textContent, /Detector not silenced/);
  assert.match(root.textContent, /alert webhooks/);
  await find(root, 'Silence detector').fire('click');
  assert.deepEqual(calls[0], ['/api/detector-silence', 'PUT', {minutes:60, reason:''}]);
  assert.match(root.textContent, /Detector silenced/);
  assert.match(root.textContent, /Automatically resumes at/);
  assert.match(root.textContent, /Node upgrades/);
  const resumeButton = node => node.tag === 'button' && node.textContent.trim() === 'Resume detection' ? node : node.children.map(resumeButton).find(Boolean);
  await resumeButton(root).fire('click');
  assert.deepEqual(calls[1], ['/api/detector-silence', 'DELETE', null]);
  assert.match(root.textContent, /Detector not silenced/);
});

test('maintenance controls surface mutation failures without claiming silence', async () => {
  const h = harness();
  h.saveToken('test-token');
  h.setApi(async url => {
    if (url === '/api/stats') return {...snapshot, detector_silence: {active:false}};
    throw Error('database unavailable');
  });
  await h.loadDashboard();
  const root = byID(h, 'dashboard-content');
  await find(root, 'Silence detector').fire('click');
  assert.match(root.textContent, /database unavailable/);
  assert.match(root.textContent, /Detector not silenced/);
  assert.equal(find(root, 'Silence detector').disabled, false);
});

test('maintenance expiry refresh uses server duration even with a skewed browser clock', async () => {
  const h = harness();
  h.saveToken('test-token');
  let reads = 0;
  h.setApi(async url => {
    assert.equal(url, '/api/stats');
    reads++;
    return {...snapshot, detector_silence: reads === 1
      ? {active:true, until:'2000-01-01T00:00:00Z', remaining_seconds:60}
      : {active:false}};
  });
  await h.loadDashboard();
  assert.equal(h.scheduledDelay(), 61000);
  h.expireRequest();
  await settle();
  assert.equal(reads, 2);
  assert.match(byID(h, 'dashboard-content').textContent, /Detector not silenced/);
});
