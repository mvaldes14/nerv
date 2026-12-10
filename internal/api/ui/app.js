(() => {
  'use strict';

  const tokenKey = 'nerv.operator.token';
  const tokenExpiryKey = 'nerv.operator.token-expires';
  const tokenTTL = 30 * 60 * 1000;
  const pageSize = 25;
  let offset = 0;
  let hasMore = false;
  let selectedIncidentID = '';
  let selectedProposalID = '';
  let activeTab = 'ask';
  let filterOptionsLoaded = false;
  let prRefreshFailures = 0;
  let dashboardLoad = null;
  const dashboardLimit = 50;

  const $ = (selector) => document.querySelector(selector);
  const incidentList = $('#incident-list');
  const incidentDetail = $('#detail');
  const askHistoryList = $('#ask-history-list');
  const remediationList = $('#remediation-list');
  const remediationDetail = $('#remediation-detail');

  function clearToken() {
    sessionStorage.removeItem(tokenKey);
    sessionStorage.removeItem(tokenExpiryKey);
  }

  function token() {
    const value = sessionStorage.getItem(tokenKey) || '';
    const expires = Number(sessionStorage.getItem(tokenExpiryKey) || 0);
    if (!value || !expires || Date.now() >= expires) {
      clearToken();
      return '';
    }
    return value;
  }

  function saveToken(value) {
    sessionStorage.setItem(tokenKey, value);
    sessionStorage.setItem(tokenExpiryKey, String(Date.now() + tokenTTL));
  }

  function setAuthenticated(authenticated) {
    $('#auth-gate').hidden = authenticated;
    $('#operator-shell').hidden = !authenticated;
    $('#session-controls').hidden = !authenticated;
    if (authenticated) $('#connection').textContent = 'Token active for 30 minutes';
  }

  function resetConversation() {
    const greeting = document.createElement('div');
    greeting.className = 'message assistant';
    greeting.append(text('strong', 'NERV'), text('p', 'Ask a freeform question. Each question runs as a separate investigation; responses stay visible in this browser session and can be opened from Incidents.'));
    $('#conversation').replaceChildren(greeting);
    $('#ask-form').reset();
    $('#ask-status').textContent = '';
    $('#ask-status').className = '';
    $('#new-conversation').hidden = true;
  }

  function resetOperatorState() {
    if (dashboardLoad) dashboardLoad.abort();
    dashboardLoad = null;
    $('#dashboard-content').replaceChildren();
    $('#dashboard-status').textContent = '';
    $('#refresh-dashboard').disabled = false;
    activeTab = 'ask';
    offset = 0;
    hasMore = false;
    selectedIncidentID = '';
    selectedProposalID = '';
    filterOptionsLoaded = false;
    incidentList.replaceChildren();
    askHistoryList.replaceChildren();
    remediationList.replaceChildren();
    resetConversation();
    incidentDetail.replaceChildren(text('p', 'Select an incident after reconnecting.', 'status-line'));
    remediationDetail.replaceChildren(text('p', 'Select a proposal after reconnecting.', 'status-line'));
  }

  function lockOperator() {
    clearToken();
    resetOperatorState();
    setAuthenticated(false);
  }

  async function api(path, options = {}) {
    const headers = new Headers(options.headers || {});
    const bearer = token();
    if (bearer) headers.set('Authorization', `Bearer ${bearer}`);
    if (options.body) headers.set('Content-Type', 'application/json');
    const response = await fetch(path, {...options, headers});
    let body = {};
    const contentType = response.headers.get('content-type') || '';
    if (contentType.includes('application/json')) {
      try { body = await response.json(); } catch (_) { body = {}; }
    } else {
      const responseText = await response.text();
      body = {error: responseText || `Unexpected response type: ${contentType || 'unknown'}`};
    }
    if (response.status === 401) lockOperator();
    if (!response.ok) throw new Error(body.error || `Request failed (${response.status})`);
    return body;
  }

  function text(tag, value, className) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    // Evidence is untrusted. textContent keeps all rendered values inert.
    node.textContent = value ?? '';
    return node;
  }

  function formatTime(value) {
    if (!value) return 'Not recorded';
    const date = new Date(value);
    return Number.isNaN(date.valueOf()) ? value : date.toLocaleString();
  }

  function targetName(target) {
    if (!target) return 'No workload target';
    return [target.namespace, target.kind, target.name, target.container].filter(Boolean).join(' / ') || 'No workload target';
  }

  function badge(value, warning = false) {
    return text('span', value || 'unknown', warning ? 'pill warn' : 'pill');
  }

  function fact(label, value) {
    const node = document.createElement('div');
    node.className = 'fact';
    node.append(text('span', label), text('strong', value || 'Not recorded'));
    return node;
  }

  function section(title) {
    const node = document.createElement('section');
    node.className = 'detail-section';
    node.append(text('h3', title));
    return node;
  }

  function parseJSON(value) {
    if (typeof value !== 'string') return undefined;
    const trimmed = value.trim();
    if (!trimmed || (!trimmed.startsWith('{') && !trimmed.startsWith('['))) return undefined;
    try { return JSON.parse(trimmed); } catch (_) { return undefined; }
  }

  function formatKey(value) {
    return String(value).replaceAll('_', ' ').replace(/\b\w/g, (letter) => letter.toUpperCase());
  }

  function renderStructuredValue(value, depth = 0) {
    if (depth >= 6) return text('pre', JSON.stringify(value, null, 2), 'structured-overflow');
    if (value === null) return text('span', 'null', 'structured-null');
    if (Array.isArray(value)) {
      if (!value.length) return text('span', 'Empty list', 'structured-empty');
      const list = document.createElement('ol');
      list.className = 'structured-list';
      for (const item of value) {
        const entry = document.createElement('li');
        entry.append(renderStructuredValue(item, depth + 1));
        list.append(entry);
      }
      return list;
    }
    if (typeof value === 'object') {
      const entries = Object.entries(value);
      if (!entries.length) return text('span', 'Empty object', 'structured-empty');
      const object = document.createElement('dl');
      object.className = 'structured-object';
      for (const [key, item] of entries) {
        const row = document.createElement('div');
        row.className = 'structured-row';
        row.append(text('dt', formatKey(key)));
        const content = document.createElement('dd');
        content.append(renderStructuredValue(item, depth + 1));
        row.append(content);
        object.append(row);
      }
      return object;
    }
    return text('span', String(value), `structured-${typeof value}`);
  }

  function renderEvidenceContent(value) {
    const parsed = parseJSON(value);
    if (parsed === undefined) return text('p', value, 'evidence-text');
    const content = document.createElement('div');
    content.className = 'structured-content';
    content.append(renderStructuredValue(parsed));
    const raw = document.createElement('details');
    raw.className = 'raw-json';
    raw.append(text('summary', 'Show raw JSON'), text('pre', JSON.stringify(parsed, null, 2)));
    content.append(raw);
    return content;
  }

  function disclosureSection(title, count = '') {
    const disclosure = document.createElement('details');
    disclosure.className = 'detail-section evidence-disclosure';
    const summary = document.createElement('summary');
    summary.append(text('span', title));
    if (count) summary.append(text('span', count, 'evidence-count'));
    disclosure.append(summary);
    return disclosure;
  }

  function executionSummary(finding) {
    const budget = finding?.budget || {};
    const parts = [];
    if (Number.isFinite(budget.tool_calls_used)) parts.push(`${budget.tool_calls_used} tool call${budget.tool_calls_used === 1 ? '' : 's'}`);
    if (Number.isFinite(budget.rounds_used)) parts.push(`${budget.rounds_used} round${budget.rounds_used === 1 ? '' : 's'}`);
    if (Number.isFinite(budget.total_tokens)) parts.push(`${budget.total_tokens.toLocaleString()} tokens`);
    return parts.join(' · ');
  }

  function findingStatus(finding, incidentStatus) {
    if (finding?.decision?.action === 'suppress') return 'Suppressed';
    if (finding?.budget?.stop_reason === 'no_evidence') return 'No live evidence';
    if (incidentStatus) return formatKey(incidentStatus);
    const budget = finding?.budget || {};
    if (budget.stop_reason || (budget.outcome && budget.outcome !== 'answered')) return 'Inconclusive';
    if (budget.outcome === 'answered') return 'Completed';
    return 'Response received';
  }

  function executionDetails(incident, finding) {
    const details = disclosureSection('Decision and execution details');
    const grid = document.createElement('div');
    grid.className = 'decision-grid compact-facts';
    const add = (label, value) => {
      if (value !== undefined && value !== null && value !== '') grid.append(fact(label, String(value)));
    };
    const decision = finding?.decision || {};
    const budget = finding?.budget || {};
    add('Incident ID', incident.id);
    add('Workflow ID', incident.workflow_id);
    if (incident.created_at) add('Created', formatTime(incident.created_at));
    if (incident.updated_at) add('Updated', formatTime(incident.updated_at));
    if (incident.target) add('Workload target', targetName(incident.target));
    add('Model provider', finding?.provider);
    add('Decision action', decision.action);
    add('Decision provider', decision.provider);
    add('Decision reason', decision.reason);
    add('Decision request ID', decision.request_id);
    if (decision.review_required) add('Review required', 'Yes');
    add('Execution mode', budget.execution_mode);
    add('Outcome', budget.outcome);
    if (Number.isFinite(budget.rounds_used)) add('Rounds', `${budget.rounds_used}${budget.max_rounds ? ' / ' + budget.max_rounds : ''}`);
    if (Number.isFinite(budget.tool_calls_used)) add('Tool calls', `${budget.tool_calls_used}${budget.max_tool_calls ? ' / ' + budget.max_tool_calls : ''}`);
    if (Number.isFinite(budget.total_tokens)) add('Tokens', `${budget.total_tokens.toLocaleString()}${budget.max_tokens ? ' / ' + budget.max_tokens.toLocaleString() : ''}`);
    if (Number.isFinite(budget.input_tokens)) add('Input tokens', budget.input_tokens.toLocaleString());
    if (Number.isFinite(budget.output_tokens)) add('Output tokens', budget.output_tokens.toLocaleString());
    if (finding?.tools_used?.length) add('Executed tools', finding.tools_used.join(', '));
    if (finding?.attempted_tools?.length) add('Attempted tools', finding.attempted_tools.join(', '));
    add('Model finish reason', budget.model_finish_reason);
    if (budget.output_truncations) add('Output truncations', budget.output_truncations);
    if (budget.validation_failures) add('Validation failures', budget.validation_failures);
    add('Last validation error', budget.last_validation_error);
    if (budget.synthesis_compactions) add('Evidence compactions', budget.synthesis_compactions);
    const omitted = (budget.synthesis_transitions || []).reduce((total, transition) => total + (transition.omitted_records || 0), 0);
    if (omitted) add('Evidence records omitted across transitions', omitted);
    if (budget.quality_reviews) add('Quality reviews', budget.quality_reviews);
    if (budget.quality_review_failures) add('Quality review failures', budget.quality_review_failures);
    if (budget.quality_rejections) add('Quality rejections', budget.quality_rejections);
    add('Quality provider', budget.quality_provider);
    add('Quality request ID', budget.quality_request_id);
    add('Execution stop reason', budget.stop_reason);
    details.append(grid);
    return details;
  }

  function evidenceDisclosure(items) {
    const disclosure = disclosureSection('Evidence and tool output', `${items.length} item${items.length === 1 ? '' : 's'}`);
    const evidenceList = document.createElement('div');
    evidenceList.className = 'evidence';
    for (const item of items) {
      const node = document.createElement('details');
      node.className = 'evidence-item evidence-record';
      const heading = document.createElement('summary');
      heading.append(text('span', item.source || 'Evidence'));
      if (item.outcome) heading.append(badge(formatKey(item.outcome), item.outcome !== 'success'));
      node.append(heading);
      let rendered = false;
      node.addEventListener('toggle', () => {
        if (!node.open || rendered) return;
        rendered = true;
        if (item.tool_arguments && Object.keys(item.tool_arguments).length) {
          node.append(text('p', 'Tool arguments', 'status-line'), renderEvidenceContent(JSON.stringify(item.tool_arguments)));
        }
        node.append(renderEvidenceContent(item.summary));
      });
      evidenceList.append(node);
    }
    disclosure.append(evidenceList);
    return disclosure;
  }

  function dashboardNumber(value) {
    return Number.isFinite(value) ? value.toLocaleString() : 'Not recorded';
  }

  function summarizeDashboard(items, details, now = new Date()) {
    const counts = {asked: 0, completed: 0, autonomous: 0, inconclusive: 0, failed: 0, other: 0, incidentCompleted: 0};
    for (const item of items) {
      if (item.source === 'http.ask') counts.asked++;
      else {
        counts.autonomous++;
        if (item.status === 'completed') counts.incidentCompleted++;
      }
      if (['completed', 'inconclusive', 'failed'].includes(item.status)) counts[item.status]++;
      else counts.other++;
    }
    const utcDay = now.toISOString().slice(0, 10);
    const models = new Map();
    const tools = new Map();
    let tokensToday = 0, findingsToday = 0, tokensRecordedToday = 0;
    let elapsedTotal = 0, elapsedCount = 0;
    let latest = null;
    for (const detail of details) {
      const finding = detail.finding;
      const incident = detail.incident || {};
      const elapsed = Date.parse(incident.updated_at) - Date.parse(incident.created_at);
      if (['completed', 'inconclusive', 'failed'].includes(incident.status) && Number.isFinite(elapsed) && elapsed >= 0) {
        elapsedTotal += elapsed;
        elapsedCount++;
      }
      const seen = new Set();
      for (const evidence of detail.evidence || []) {
        if (typeof evidence.source !== 'string' || !evidence.source.startsWith('tool.')) continue;
        const name = evidence.source.slice(5);
        if (!name) continue;
        if (!tools.has(name)) tools.set(name, {name, results: 0, investigations: 0, evidenceTokens: 0});
        const tool = tools.get(name);
        tool.results++;
        if (!seen.has(name)) { tool.investigations++; seen.add(name); }
        // An approximate size of retained UTF-8 evidence, not model token attribution.
        tool.evidenceTokens += Math.ceil(new TextEncoder().encode(evidence.summary || '').length / 3);
      }
      if (!finding) continue;
      const budget = finding.budget || {};
      const total = Number.isFinite(budget.total_tokens) && budget.total_tokens >= 0 ? budget.total_tokens : null;
      const day = new Date(finding.created_at);
      if (Number.isFinite(day.getTime()) && day.toISOString().slice(0, 10) === utcDay) {
        findingsToday++;
        if (total !== null) { tokensToday += total; tokensRecordedToday++; }
      }
      if (!latest || Date.parse(finding.created_at) > Date.parse(latest.created_at)) latest = finding;
      const provider = finding.provider || 'Not recorded';
      const model = finding.model || 'Not recorded';
      const key = JSON.stringify([provider, model]);
      if (!models.has(key)) models.set(key, {provider, model, findings: 0, tokens: 0, tokenSamples: 0});
      const group = models.get(key);
      group.findings++;
      if (total !== null) { group.tokens += total; group.tokenSamples++; }
      for (const name of finding.tools_used || []) {
        if (!tools.has(name)) tools.set(name, {name, results: 0, investigations: 0, evidenceTokens: 0});
        if (!seen.has(name)) { tools.get(name).investigations++; seen.add(name); }
      }
    }
    return {counts, tokensToday, findingsToday, tokensRecordedToday, elapsedTotal, elapsedCount, latest,
      models: [...models.values()].sort((a, b) => b.tokens - a.tokens || a.model.localeCompare(b.model)),
      tools: [...tools.values()].sort((a, b) => b.investigations - a.investigations || b.results - a.results || a.name.localeCompare(b.name))};
  }

  function dashboardTable(headers, rows, empty) {
    if (!rows.length) return text('p', empty, 'status-line');
    const wrap = document.createElement('div');
    wrap.className = 'dashboard-table-wrap';
    const table = document.createElement('table');
    table.className = 'dashboard-table';
    const head = document.createElement('thead');
    const header = document.createElement('tr');
    for (const name of headers) {
      const th = text('th', name);
      th.scope = 'col';
      header.append(th);
    }
    head.append(header);
    const body = document.createElement('tbody');
    for (const values of rows) {
      const row = document.createElement('tr');
      for (const value of values) row.append(text('td', value));
      body.append(row);
    }
    table.append(head, body);
    wrap.append(table);
    return wrap;
  }

  function renderDashboard(items, details, hasMore, failed) {
    const summary = summarizeDashboard(items, details);
    const {counts} = summary;
    const root = $('#dashboard-content');
    const cards = document.createElement('div');
    cards.className = 'dashboard-grid';
    for (const [label, value, note] of [
      ['Questions asked', counts.asked, 'HTTP Ask'],
      ['Other investigations', counts.autonomous, 'Detector, alerts and other sources'],
      ['Completed', counts.completed, 'All sources'],
      ['Incident investigations completed', counts.incidentCompleted, 'Non-Ask completions; not confirmed resolved'],
      ['Inconclusive / failed', counts.inconclusive + ' / ' + counts.failed, counts.other + ' other or pending'],
      ['Sampled tokens today (UTC)', summary.findingsToday && !summary.tokensRecordedToday ? 'Not recorded' : dashboardNumber(summary.tokensToday), summary.tokensRecordedToday + ' of ' + summary.findingsToday + ' sampled findings report tokens'],
      ['Mean incident elapsed', summary.elapsedCount ? (summary.elapsedTotal / summary.elapsedCount / 1000).toFixed(1) + 's' : 'Not recorded', summary.elapsedCount + ' terminal investigation(s), created to updated; not per-tool latency'],
    ]) {
      const card = document.createElement('div');
      card.className = 'dashboard-metric';
      card.append(text('span', label), text('strong', value), text('small', note));
      cards.append(card);
    }
    const coverage = text('p', 'Showing the latest ' + items.length + ' investigations' + (hasMore ? ' (older history excluded)' : '') + '. ' + details.length + ' detail records loaded' + (failed ? '; ' + failed + ' failed to load' : '') + '. All totals reflect this snapshot, not a full accounting ledger.', 'dashboard-note');
    const config = section('Budgets and configuration');
    config.append(text('p', 'Last recorded investigation limits, not live configuration. The daily admission cap and remaining tokens are not exposed by the existing API. The daily accounting window resets at 00:00 UTC.', 'dashboard-note'));
    const last = summary.latest;
    const budget = last?.budget || {};
    config.append(dashboardTable(['Setting', 'Last recorded value', 'Deployment key'], [
      ['Provider', last?.provider || 'Not recorded', 'NERV_LLM_PROVIDER'],
      ['Model', last?.model || 'Not recorded', 'NERV_LLM_MODEL'],
      ['Max tokens / investigation', budget.max_tokens > 0 ? dashboardNumber(budget.max_tokens) : 'Not recorded', 'NERV_AGENT_MAX_TOKENS'],
      ['Max rounds', budget.max_rounds > 0 ? dashboardNumber(budget.max_rounds) : 'Not recorded', 'NERV_AGENT_MAX_ROUNDS'],
      ['Max tool calls', budget.max_tool_calls > 0 ? dashboardNumber(budget.max_tool_calls) : 'Not recorded', 'NERV_AGENT_MAX_TOOL_CALLS'],
      ['Investigation timeout', budget.timeout_millis > 0 ? (budget.timeout_millis / 1000) + 's' : 'Not recorded', 'NERV_AGENT_TIMEOUT'],
      ['Daily token limit / remaining', 'Not exposed', 'NERV_ADMISSION_DAILY_MAX_TOKENS'],
    ], 'No recorded settings.'));
    if (last) config.append(text('p', 'Last finding: ' + formatTime(last.created_at) + '. Values can differ from the current YAML or effective settings; the recorded model may be a fallback.', 'dashboard-note'));
    const providers = section('Models and providers');
    providers.append(text('p', 'Grouped by final provider and model recorded on each finding; not individual model-call billing.', 'dashboard-note'),
      dashboardTable(['Provider', 'Model', 'Findings', 'Recorded tokens'], summary.models.map(m => [m.provider, m.model, dashboardNumber(m.findings), m.tokenSamples ? dashboardNumber(m.tokens) + (m.tokenSamples < m.findings ? ' (partial)' : '') : 'Not recorded']), 'No model usage recorded.'));
    const tools = section('Tool utilization');
    tools.append(text('p', 'Ranked by investigations using or recording a result from each tool. Retained evidence can omit calls; approximate tokens are based on evidence UTF-8 bytes / 3, not actual model tokens. Individual tool durations are not recorded.', 'dashboard-note'),
      dashboardTable(['Tool', 'Investigations', 'Retained results', 'Approx. evidence tokens'], summary.tools.map(t => [t.name, dashboardNumber(t.investigations), dashboardNumber(t.results), t.results ? dashboardNumber(t.evidenceTokens) : 'Not recorded']), 'No tool evidence recorded.'));
    root.replaceChildren(coverage, cards, config, providers, tools);
  }

  async function loadDashboard() {
    if (dashboardLoad) dashboardLoad.abort();
    const controller = new AbortController();
    dashboardLoad = controller;
    const status = $('#dashboard-status');
    const refresh = $('#refresh-dashboard');
    const bearer = token();
    if (!bearer) { lockOperator(); return; }
    const current = () => dashboardLoad === controller && !controller.signal.aborted && token() === bearer;
    refresh.disabled = true;
    status.textContent = 'Loading recent investigation history…';
    status.className = 'status-line';
    $('#dashboard-content').replaceChildren();
    try {
      const page = await api('/investigations?limit=' + dashboardLimit + '&offset=0', {signal: controller.signal});
      if (!current()) return;
      const items = (page.items || []).slice(0, dashboardLimit);
      const details = [];
      let next = 0, failed = 0;
      // Bound both the number of reads and simultaneous requests.
      async function worker() {
        while (current() && next < items.length) {
          const item = items[next++];
          try {
            const detail = await api('/investigations/' + encodeURIComponent(item.id), {signal: controller.signal});
            if (current()) details.push(detail);
          } catch (_) {
            if (current()) failed++;
          }
          if (current()) status.textContent = 'Loading investigation details: ' + (details.length + failed) + ' / ' + items.length;
        }
      }
      await Promise.all(Array.from({length: Math.min(4, items.length)}, worker));
      if (!current()) return;
      renderDashboard(items, details, page.has_more, failed);
      status.textContent = (failed ? 'Partial snapshot · ' : 'Snapshot · ') + formatTime(new Date().toISOString());
    } catch (error) {
      if (!current()) return;
      status.textContent = error.message;
      status.className = 'status-line error';
    } finally {
      if (dashboardLoad === controller) {
        dashboardLoad = null;
        refresh.disabled = false;
      }
    }
  }

  function routeFromHash() {
    const parts = location.hash.slice(1).split('/');
    const tab = ['ask', 'incidents', 'remediation', 'dashboard'].includes(parts[0]) ? parts[0] : 'ask';
    let incidentID = '';
    if (tab === 'incidents' && parts[1]) {
      try { incidentID = decodeURIComponent(parts.slice(1).join('/')); } catch (_) { incidentID = ''; }
    }
    return {tab, incidentID};
  }

  function activateTab(name, incidentID = '') {
    if (name !== 'dashboard' && dashboardLoad) {
      dashboardLoad.abort();
      dashboardLoad = null;
      $('#refresh-dashboard').disabled = false;
    }
    activeTab = name;
    for (const button of document.querySelectorAll('.tab')) {
      const selected = button.dataset.tab === name;
      button.classList.toggle('active', selected);
      button.setAttribute('aria-selected', String(selected));
    }
    for (const panel of document.querySelectorAll('.tab-panel')) panel.hidden = panel.id !== `tab-${name}`;
    const route = name === 'incidents' && incidentID ? `#incidents/${encodeURIComponent(incidentID)}` : `#${name}`;
    history.replaceState(null, '', route);
    if (name === 'ask') loadAskHistory();
    if (name === 'incidents') {
      loadFilterOptions().then(loadIncidents);
      if (incidentID) loadIncidentDetail(incidentID, false);
    }
    if (name === 'remediation') loadRemediationQueue();
    if (name === 'dashboard') loadDashboard();
  }

  async function loadFilterOptions() {
    if (!token() || filterOptionsLoaded) return;
    try {
      const options = await api('/investigations/filter-options');
      populateSelect('#filters select[name="source"]', options.sources || [], 'All sources');
      populateSelect('#filters select[name="status"]', options.statuses || [], 'All statuses');
      populateSelect('#filters select[name="namespace"]', options.namespaces || [], 'All namespaces');
      populateSelect('#filters select[name="workload"]', options.workloads || [], 'All workloads');
      filterOptionsLoaded = true;
    } catch (error) {
      const status = $('#list-status');
      status.textContent = error.message;
      status.className = 'status-line error';
    }
  }

  function populateSelect(selector, values, emptyLabel) {
    const select = $(selector);
    const current = select.value;
    select.replaceChildren();
    const empty = document.createElement('option');
    empty.value = '';
    empty.textContent = emptyLabel;
    select.append(empty);
    for (const value of values) {
      const option = document.createElement('option');
      option.value = value;
      option.textContent = value;
      select.append(option);
    }
    if (values.includes(current)) select.value = current;
  }

  function currentFilters() {
    const data = new FormData($('#filters'));
    const params = new URLSearchParams({limit: String(pageSize), offset: String(offset)});
    for (const name of ['source', 'status', 'namespace', 'workload']) {
      const value = String(data.get(name) || '').trim();
      if (value) params.set(name, value);
    }
    return params;
  }

  async function loadIncidents() {
    if (!token()) return;
    const status = $('#list-status');
    status.textContent = 'Loading incidents…';
    status.className = 'status-line';
    incidentList.replaceChildren();
    try {
      const page = await api(`/investigations?${currentFilters()}`);
      hasMore = page.has_more;
      if (!page.items.length) incidentList.append(text('p', 'No incidents match these filters.', 'status-line'));
      for (const incident of page.items) incidentList.append(incidentButton(incident));
      status.textContent = `${page.items.length} incident${page.items.length === 1 ? '' : 's'} loaded`;
      $('#page-label').textContent = page.items.length ? `Showing ${offset + 1}–${offset + page.items.length}` : '';
      $('#previous').disabled = offset === 0;
      $('#next').disabled = !hasMore;
    } catch (error) {
      status.textContent = error.message;
      status.className = 'status-line error';
      $('#page-label').textContent = '';
      $('#previous').disabled = true;
      $('#next').disabled = true;
    }
  }

  function incidentButton(incident) {
    const button = document.createElement('button');
    button.type = 'button';
    button.dataset.incidentId = incident.id;
    button.className = `incident${incident.id === selectedIncidentID ? ' active' : ''}`;
    const top = document.createElement('div');
    top.className = 'incident-top';
    top.append(badge(incident.status, incident.status !== 'completed'), text('span', incident.source, 'meta'));
    button.append(top, text('strong', incident.question || incident.id));
    const meta = document.createElement('div');
    meta.className = 'meta';
    meta.append(text('span', formatTime(incident.updated_at)));
    button.append(meta);
    button.addEventListener('click', () => loadIncidentDetail(incident.id));
    return button;
  }

  async function loadAskHistory() {
    if (!token()) return;
    const status = $('#ask-history-status');
    status.textContent = 'Loading persisted questions…';
    status.className = 'status-line';
    askHistoryList.replaceChildren();
    try {
      const page = await api(`/investigations?limit=${pageSize}&offset=0&source=${encodeURIComponent('http.ask')}`);
      if (!page.items.length) askHistoryList.append(text('p', 'No persisted Ask investigations yet.', 'status-line'));
      for (const incident of page.items) askHistoryList.append(askHistoryButton(incident));
      status.textContent = `${page.items.length} persisted question${page.items.length === 1 ? '' : 's'} loaded`;
    } catch (error) {
      status.textContent = error.message;
      status.className = 'status-line error';
    }
  }

  function askHistoryButton(incident) {
    const button = document.createElement('button');
    button.type = 'button';
    button.className = 'incident';
    const top = document.createElement('div');
    top.className = 'incident-top';
    top.append(badge(incident.status, incident.status !== 'completed'), text('span', formatTime(incident.updated_at), 'meta'));
    button.append(top, text('strong', incident.question || incident.id), text('div', `ID ${incident.id}`, 'meta'));
    button.addEventListener('click', () => activateTab('incidents', incident.id));
    return button;
  }

  function renderIncidentDetail(data) {
    const incident = data.incident;
    const finding = data.finding ?? {};
    incidentDetail.replaceChildren();
    const heading = document.createElement('div');
    heading.className = 'section-heading';
    const title = document.createElement('div');
    title.append(text('p', incident.source, 'eyebrow'), text('h2', incident.question));
    heading.append(title, badge(findingStatus(finding, incident.status), incident.status !== 'completed' && finding?.decision?.action !== 'suppress'));
    incidentDetail.append(heading);

    const meta = document.createElement('div');
    meta.className = 'detail-meta';
    if (finding.confidence) meta.append(text('span', `${formatKey(finding.confidence)} confidence`, 'pill muted'));
    if (finding.model) meta.append(text('span', finding.model, 'pill muted'));
    if (incident.target) meta.append(text('span', targetName(incident.target)));
    if (incident.created_at) meta.append(text('span', formatTime(incident.created_at)));
    if (incident.created_at && incident.updated_at && incident.status !== 'running') {
      const elapsed = new Date(incident.updated_at) - new Date(incident.created_at);
      if (Number.isFinite(elapsed) && elapsed >= 0) meta.append(text('span', `${(elapsed / 1000).toFixed(1)}s elapsed`));
    }
    incidentDetail.append(meta);

    if (incident.status === 'running') {
      const controls = section('Operational controls');
      controls.append(text('p', 'Cancel DBOS execution, mark this investigation failed, release its admission lease, and apply detector cooldown.', 'status-line'));
      const actions = document.createElement('div');
      actions.className = 'form-actions';
      const cancel = text('button', 'Cancel investigation', 'danger');
      cancel.type = 'button';
      const result = text('span', '', 'status-line');
      cancel.addEventListener('click', async () => {
        if (!window.confirm(`Cancel investigation ${incident.id}? This marks it failed and cannot be resumed from the operator UI.`)) return;
        cancel.disabled = true;
        result.textContent = 'Cancelling investigation…';
        result.className = 'status-line';
        try {
          const updated = await api(`/investigations/${encodeURIComponent(incident.id)}/cancel`, {method: 'POST'});
          renderIncidentDetail(updated);
          await loadIncidents();
        } catch (error) {
          result.textContent = error.message;
          result.className = 'status-line error';
          cancel.disabled = false;
        }
      });
      actions.append(cancel, result);
      controls.append(actions);
      incidentDetail.append(controls);
    }

    const suppressed = finding?.decision?.action === 'suppress';
    const outcome = section(suppressed ? 'Policy outcome' : 'Conclusion');
    const unavailable = incident.status === 'running' ? 'Investigation in progress…' : 'No finding recorded for this investigation.';
    outcome.append(text('div', finding.answer || unavailable, 'output'));
    incidentDetail.append(outcome);

    if (finding.recommended_action && !suppressed) {
      const recommendation = section('Recommended action');
      recommendation.append(text('div', finding.recommended_action, 'output recommendation-output'));
      incidentDetail.append(recommendation);
    }
    if (Array.isArray(finding.uncertainty) && finding.uncertainty.length && !suppressed) {
      const limitations = section('Limitations');
      const list = document.createElement('ul');
      list.className = 'finding-limitations';
      for (const item of finding.uncertainty) list.append(text('li', item));
      limitations.append(list);
      incidentDetail.append(limitations);
    }

    const summary = executionSummary(data.finding);
    if (summary && !suppressed) {
      const execution = document.createElement('div');
      execution.className = 'execution-summary';
      execution.append(text('span', 'Execution'), text('span', summary));
      incidentDetail.append(execution);
    }
    const stopReason = finding.budget?.stop_reason;
    if (stopReason && stopReason !== 'no_evidence' && !suppressed) {
      incidentDetail.append(text('p', `Stopped: ${formatKey(stopReason)}`, 'finding-stop'));
    }
    if (data.evidence?.length) incidentDetail.append(evidenceDisclosure(data.evidence));
    incidentDetail.append(executionDetails(incident, data.finding));

    if (data.notifications?.length) {
      const notifications = disclosureSection('Notification state', `${data.notifications.length} attempt${data.notifications.length === 1 ? '' : 's'}`);
      for (const attempt of data.notifications) {
        const node = document.createElement('div');
        node.className = 'evidence-item';
        node.append(text('strong', `${attempt.sink}: ${attempt.status}`), text('p', [attempt.external_id, attempt.error, formatTime(attempt.attempted_at)].filter(Boolean).join(' — ')));
        notifications.append(node);
      }
      incidentDetail.append(notifications);
    }

    if (incident.status !== 'running') loadIncidentRemediation(incident.id, heading);
  }

  function ensureIncidentSession(id) {
    if (selectedIncidentID !== id) return false;
    if (token()) return true;
    lockOperator();
    const status = $('#auth-status');
    status.textContent = 'Session expired. Reconnect to NERV.';
    status.className = 'status-line error';
    return false;
  }

  async function loadIncidentRemediation(id, heading) {
    try {
      const data = await api(`/investigations/${encodeURIComponent(id)}/remediation-proposals`);
      // The heading identifies this exact render, including reloads of the same incident.
      if (!incidentDetail.contains(heading) || !ensureIncidentSession(id) || !data.items?.length) return;
      const related = disclosureSection('Remediation', `${data.items.length} proposal${data.items.length === 1 ? '' : 's'}`);
      for (const proposal of data.items) {
        const row = document.createElement('div');
        row.className = 'related-proposal';
        row.append(text('span', proposal.summary || 'Remediation proposal'), badge(formatKey(proposal.status), proposal.status !== 'approved'));
        const open = text('button', 'Open proposal', 'secondary');
        open.type = 'button';
        open.addEventListener('click', () => {
          selectedProposalID = proposal.id;
          $('#remediation-status').value = '';
          activateTab('remediation');
        });
        row.append(open);
        related.append(row);
      }
      incidentDetail.append(related);
    } catch (_) {
      if (incidentDetail.contains(heading)) ensureIncidentSession(id);
      // An unavailable optional remediation service must not obscure the finding.
      // The Remediation tab remains available for explicit inspection.
    }
  }

  async function loadIncidentDetail(id, updateRoute = true) {
    selectedIncidentID = id;
    if (updateRoute && activeTab === 'incidents') history.replaceState(null, '', `#incidents/${encodeURIComponent(id)}`);
    const loading = text('p', 'Loading investigation…', 'status-line');
    incidentDetail.replaceChildren(loading);
    try {
      const data = await api(`/investigations/${encodeURIComponent(id)}`);
      if (!incidentDetail.contains(loading) || !ensureIncidentSession(id)) return;
      renderIncidentDetail(data);
      for (const button of incidentList.querySelectorAll('.incident')) button.classList.toggle('active', button.dataset.incidentId === id);
    } catch (error) {
      if (incidentDetail.contains(loading) && ensureIncidentSession(id)) incidentDetail.replaceChildren(text('p', error.message, 'error'));
    }
  }

  async function loadRemediationQueue() {
    if (!token()) return;
    const status = $('#remediation-list-status');
    status.textContent = 'Loading proposals…';
    status.className = 'status-line';
    remediationList.replaceChildren();
    const filter = $('#remediation-status').value;
    const query = filter ? `?status=${encodeURIComponent(filter)}` : '';
    try {
      const data = await api(`/remediation-proposals${query}`);
      const items = await refreshOpenPullRequests(data.items || []);
      if (!items.length) remediationList.append(text('p', 'No remediation proposals match this view.', 'status-line'));
      for (const proposal of items) remediationList.append(remediationButton(proposal));
      status.textContent = `${items.length} proposal${items.length === 1 ? '' : 's'} loaded${prRefreshFailures ? `; ${prRefreshFailures} PR status refresh failed` : ''}`;
      status.className = prRefreshFailures ? 'status-line error' : 'status-line';
      const selected = items.find((item) => item.id === selectedProposalID) || items[0];
      if (selected) renderRemediationDetail(selected);
    } catch (error) {
      status.textContent = error.message;
      status.className = 'status-line error';
    }
  }

  async function refreshOpenPullRequests(items) {
    prRefreshFailures = 0;
    return Promise.all(items.map(async (proposal) => {
      if (proposal.submission_status !== 'submitted' || !proposal.pull_request_number) return proposal;
      if (proposal.pull_request_state && proposal.pull_request_state !== 'open') return proposal;
      try {
        return await api(`/remediation-proposals/${encodeURIComponent(proposal.id)}/refresh`, {method: 'POST'});
      } catch (_) {
        prRefreshFailures += 1;
        return proposal;
      }
    }));
  }

  function remediationButton(proposal) {
    const button = document.createElement('button');
    button.type = 'button';
    button.dataset.proposalId = proposal.id;
    button.className = `incident${proposal.id === selectedProposalID ? ' active' : ''}`;
    const top = document.createElement('div');
    top.className = 'incident-top';
    top.append(badge(proposal.status, proposal.status !== 'approved'), badge(proposal.submission_status || 'not_submitted', proposal.submission_status === 'failed'));
    if (proposal.pull_request_state) top.append(badge(`PR ${proposal.pull_request_merged ? 'merged' : proposal.pull_request_state}`, proposal.pull_request_state === 'closed' && !proposal.pull_request_merged));
    button.append(top, text('strong', proposal.summary));
    const change = proposal.action_kind === 'restart_workload/v1' ? 'rolling restart' : `${proposal.expected_state?.replicas ?? '?'} → ${proposal.desired_change?.replicas ?? '?'}`;
    button.append(text('div', `${proposal.target_resource?.kind || 'Workload'} ${proposal.target_resource?.namespace || ''}/${proposal.target_resource?.name || ''} · ${change}`, 'meta'));
    button.addEventListener('click', () => renderRemediationDetail(proposal));
    return button;
  }

  function renderRemediationDetail(proposal) {
    selectedProposalID = proposal.id;
    remediationDetail.replaceChildren();
    for (const button of remediationList.querySelectorAll('.incident')) button.classList.toggle('active', button.dataset.proposalId === proposal.id);

    const heading = document.createElement('div');
    heading.className = 'section-heading';
    const title = document.createElement('div');
    title.append(text('p', `${proposal.executor === 'kubernetes' ? 'Kubernetes-native' : 'GitOps'} remediation`, 'eyebrow'), text('h2', proposal.summary));
    heading.append(title, badge(proposal.status, proposal.status !== 'approved'));
    remediationDetail.append(heading);

    const resource = proposal.target_resource || {};
    const grid = document.createElement('div');
    grid.className = 'decision-grid';
    grid.append(
      fact('Executor', proposal.executor || 'gitops'),
      ...(proposal.executor === 'kubernetes' ? [] : [fact('Repository', proposal.target_repository), fact('Path', proposal.target_path)]),
      fact('Resource', [resource.api_version, resource.kind, resource.namespace, resource.name].filter(Boolean).join(' / ')),
      fact('Action', proposal.action_kind),
      fact(proposal.action_kind === 'restart_workload/v1' ? 'Expected replicas' : 'Replica change', proposal.action_kind === 'restart_workload/v1' ? `${proposal.expected_state?.replicas ?? '?'}` : `${proposal.expected_state?.replicas ?? '?'} → ${proposal.desired_change?.replicas ?? '?'}`),
      fact('Risk', `${proposal.risk_level}: ${proposal.risk_detail}`),
      fact('Expires', formatTime(proposal.expires_at)),
      fact('Reviewer', proposal.decision_actor || 'Pending'),
      fact('Execution', proposal.submission_status || 'not_submitted'),
      fact('Verification', proposal.verification_status || 'pending'),
      fact('Verification detail', proposal.verification_message || 'Not verified yet'),
      fact('Execution reference', proposal.execution_reference || 'Not available'),
      ...(proposal.executor === 'kubernetes' ? [] : [
        fact('Pull request state', proposal.pull_request_merged ? 'merged' : (proposal.pull_request_state || 'not checked')),
        fact('PR last checked', formatTime(proposal.pull_request_checked_at))
      ])
    );
    remediationDetail.append(grid, fact('Rationale', proposal.rationale));

    const evidence = section('Evidence snapshots');
    const evidenceList = document.createElement('div');
    evidenceList.className = 'evidence';
    for (const item of proposal.evidence || []) {
      const node = document.createElement('div');
      node.className = 'evidence-item';
      node.append(text('strong', `Evidence ${item.incident_evidence_ordinal}: ${item.source}`), text('p', item.summary));
      evidenceList.append(node);
    }
    evidence.append(evidenceList);
    remediationDetail.append(evidence);

    const diff = section(`Rendered diff (${proposal.render_format})`);
    diff.append(text('pre', proposal.rendered_diff, 'diff'));
    remediationDetail.append(diff);

    if (proposal.status === 'pending' && new Date(proposal.expires_at).valueOf() > Date.now()) remediationDetail.append(decisionControls(proposal));
    if (proposal.status === 'approved' && proposal.submission_status !== 'submitted' && proposal.submission_status !== 'submitting') remediationDetail.append(submissionControls(proposal));
    if (proposal.submission_error) remediationDetail.append(text('p', proposal.submission_error, 'error'));
    if (proposal.pull_request_url) {
      const refresh = text('button', 'Refresh PR status', 'secondary');
      refresh.type = 'button';
      refresh.addEventListener('click', async () => {
        refresh.disabled = true;
        try {
          const updated = await api(`/remediation-proposals/${encodeURIComponent(proposal.id)}/refresh`, {method: 'POST'});
          renderRemediationDetail(updated);
          await loadRemediationQueue();
        } catch (error) {
          remediationDetail.append(text('p', error.message, 'error'));
          refresh.disabled = false;
        }
      });
      remediationDetail.append(refresh);
      const link = document.createElement('a');
      link.className = 'pr-link';
      link.href = proposal.pull_request_url;
      link.target = '_blank';
      link.rel = 'noopener noreferrer';
      link.textContent = `Open GitHub PR #${proposal.pull_request_number}`;
      remediationDetail.append(link);
    }
  }

  function decisionControls(proposal) {
    const form = document.createElement('form');
    form.className = 'proposal-decision';
    const actor = document.createElement('input');
    actor.required = true;
    actor.maxLength = 200;
    actor.placeholder = 'Reviewer name';
    actor.setAttribute('aria-label', 'Reviewer name');
    const comment = document.createElement('textarea');
    comment.maxLength = 2000;
    comment.rows = 2;
    comment.placeholder = 'Decision comment';
    comment.setAttribute('aria-label', 'Decision comment');
    const approve = text('button', 'Approve');
    approve.type = 'button';
    const reject = text('button', 'Reject', 'secondary');
    reject.type = 'button';
    const status = text('span', '', 'status-line');
    const decide = async (decision) => {
      const reviewer = actor.value.trim();
      if (!reviewer) { status.textContent = 'Reviewer name is required.'; status.className = 'status-line error'; return; }
      if (decision === 'approve' && !window.confirm('Approve this remediation proposal? Approval alone does not execute the change.')) return;
      approve.disabled = true;
      reject.disabled = true;
      status.textContent = `${decision === 'approve' ? 'Approving' : 'Rejecting'}…`;
      try {
        await api(`/remediation-proposals/${encodeURIComponent(proposal.id)}/${decision}`, {method: 'POST', body: JSON.stringify({actor: reviewer, comment: comment.value.trim()})});
        await loadRemediationQueue();
      } catch (error) {
        status.textContent = error.message;
        status.className = 'status-line error';
        approve.disabled = false;
        reject.disabled = false;
      }
    };
    approve.addEventListener('click', () => decide('approve'));
    reject.addEventListener('click', () => decide('reject'));
    form.append(actor, comment, approve, reject, status);
    return form;
  }

  function submissionControls(proposal) {
    const controls = document.createElement('div');
    controls.className = 'proposal-decision';
    const native = proposal.executor === 'kubernetes';
    const submit = text('button', proposal.submission_status === 'failed' ? `Retry ${native ? 'execution' : 'PR submission'}` : (native ? 'Execute Kubernetes change' : 'Submit GitHub PR'));
    submit.type = 'button';
    const status = text('span', '', 'status-line');
    submit.addEventListener('click', async () => {
      const confirmation = native
        ? 'Apply this approved replica change directly through the Kubernetes API?'
        : 'Create a Git branch, commit, and pull request? NERV will not merge it.';
      if (!window.confirm(confirmation)) return;
      submit.disabled = true;
      status.textContent = native ? 'Executing Kubernetes change…' : 'Submitting GitHub PR…';
      try {
        await api(`/remediation-proposals/${encodeURIComponent(proposal.id)}/execute`, {method: 'POST'});
        await loadRemediationQueue();
      } catch (error) {
        status.textContent = error.message;
        status.className = 'status-line error';
        submit.disabled = false;
      }
    });
    controls.append(submit, status);
    return controls;
  }

  $('#auth-form').addEventListener('submit', async (event) => {
    event.preventDefault();
    const value = $('#token').value.trim();
    const status = $('#auth-status');
    if (!value) return;
    saveToken(value);
    status.textContent = 'Validating…';
    status.className = 'status-line';
    try {
      await api('/auth/check');
      $('#token').value = '';
      status.textContent = '';
      setAuthenticated(true);
      const route = routeFromHash();
      activateTab(route.tab, route.incidentID);
    } catch (error) {
      lockOperator();
      status.textContent = error.message;
      status.className = 'status-line error';
    }
  });

  $('#forget-token').addEventListener('click', lockOperator);

  function appendConversationMessage(role, content, incidentID = '') {
    $('#new-conversation').hidden = false;
    const message = document.createElement('div');
    message.className = `message ${role}`;
    message.append(text('strong', role === 'assistant' ? 'NERV' : 'You'), text('p', content));
    if (incidentID) {
      const open = text('button', 'Open investigation', 'secondary');
      open.type = 'button';
      open.addEventListener('click', () => {
        selectedIncidentID = incidentID;
        activateTab('incidents', incidentID);
      });
      message.append(open);
    }
    $('#conversation').append(message);
    message.scrollIntoView({behavior: 'smooth', block: 'nearest'});
  }

  $('#ask-form').addEventListener('submit', async (event) => {
    event.preventDefault();
    const form = event.currentTarget;
    const data = new FormData(form);
    const status = $('#ask-status');
    const submit = form.querySelector('button[type="submit"]');
    const body = {question: String(data.get('question') || '').trim()};
    appendConversationMessage('user', body.question);
    submit.disabled = true;
    $('#new-conversation').disabled = true;
    status.textContent = 'Investigation running…';
    status.className = '';
    try {
      const finding = await api('/ask', {method: 'POST', body: JSON.stringify(body)});
      status.textContent = findingStatus(finding);
      status.className = 'status-line';
      appendConversationMessage('assistant', finding.answer || 'Investigation completed without a textual answer.', finding.id);
      form.reset();
      selectedIncidentID = finding.id;
      offset = 0;
      await loadAskHistory();
    } catch (error) {
      status.textContent = error.message;
      status.className = 'error';
      appendConversationMessage('assistant', `Request failed: ${error.message}`);
    } finally {
      submit.disabled = false;
      $('#new-conversation').disabled = false;
    }
  });

  $('#new-conversation').addEventListener('click', resetConversation);

  for (const button of document.querySelectorAll('.tab')) button.addEventListener('click', () => activateTab(button.dataset.tab));
  $('#filters').addEventListener('submit', (event) => { event.preventDefault(); offset = 0; loadIncidents(); });
  $('#clear-filters').addEventListener('click', () => {
    $('#filters').reset();
    offset = 0;
    loadIncidents();
  });
  $('#refresh-ask-history').addEventListener('click', loadAskHistory);
  $('#refresh').addEventListener('click', async () => {
    filterOptionsLoaded = false;
    await loadFilterOptions();
    loadIncidents();
  });
  $('#previous').addEventListener('click', () => { offset = Math.max(0, offset - pageSize); loadIncidents(); });
  $('#next').addEventListener('click', () => { if (hasMore) { offset += pageSize; loadIncidents(); } });
  $('#refresh-dashboard').addEventListener('click', loadDashboard);
  $('#refresh-remediation').addEventListener('click', loadRemediationQueue);
  $('#remediation-status').addEventListener('change', () => { selectedProposalID = ''; loadRemediationQueue(); });

  async function initialize() {
    setAuthenticated(false);
    if (!token()) return;
    try {
      await api('/auth/check');
      setAuthenticated(true);
      const route = routeFromHash();
      activateTab(route.tab, route.incidentID);
    } catch (_) {
      lockOperator();
    }
  }

  window.addEventListener('hashchange', () => {
    if (!token()) return;
    const route = routeFromHash();
    if (route.tab !== activeTab || route.incidentID !== selectedIncidentID) activateTab(route.tab, route.incidentID);
  });

  initialize();
})();
