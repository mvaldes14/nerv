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
  let activeTab = 'investigate';
  let listTab = '';
  let listVersion = 0;
  let recentVersion = 0;
  let launch = null;
  let detailClock;
  const launchTimeout = 5 * 60 * 1000;
  let filterOptionsLoaded = false;
  let remediationReview = null;
  let remediationQueueLoad = null;
  let dashboardLoad = null;
  let silenceExpiryTimer = null;

  const $ = (selector) => document.querySelector(selector);
  const incidentList = $('#incident-list');
  const incidentDetail = $('#detail');
  const recentList = $('#recent-list');
  const remediationList = $('#remediation-list');
  const remediationDetail = $('#remediation-detail');

  function initializeTheme() {
    const themeKey = 'nerv.operator.theme';
    const select = $('#theme');
    const system = window.matchMedia('(prefers-color-scheme: light)');
    let preference = 'system';
    try {
      const saved = localStorage.getItem(themeKey);
      if (saved === 'light' || saved === 'dark') preference = saved;
    } catch (_) {
      // Storage may be blocked; the current page can still change its theme.
    }
    select.value = preference;
    const apply = () => {
      document.documentElement.dataset.theme = preference === 'system'
        ? (system.matches ? 'light' : 'dark')
        : preference;
    };
    apply();
    system.addEventListener('change', apply);
    select.addEventListener('change', () => {
      preference = select.value;
      apply();
      try { localStorage.setItem(themeKey, preference); } catch (_) { /* Storage is optional. */ }
    });
  }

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

  function resetLauncher() {
    $('#investigation-form').reset();
    $('#target-options').open = false;
    $('#question').setCustomValidity('');
    $('#launch-status').textContent = '';
  }

  function showLaunch(pending) {
    for (const id of ['launcher-input', 'suggestions']) $(`#${id}`).hidden = !!pending;
    $('#run-investigation').disabled = !!pending;
    $('#launch-running').hidden = !pending;
    $('#running-question').textContent = pending?.question || '';
    if (pending) updateElapsed($('#launch-elapsed'), pending.started);
  }

  function updateElapsed(node, started) {
    const elapsed = Math.max(0, Math.floor((Date.now() - started) / 1000));
    if (!Number.isFinite(elapsed)) return;
    const minutes = Math.floor(elapsed / 60);
    node.textContent = (minutes ? `${minutes}m ` : '') + `${elapsed % 60}s elapsed`;
  }

  function finishLaunch(pending) {
    clearTimeout(pending.timeout);
    clearInterval(pending.clock);
    launch = null;
    showLaunch(null);
  }

  function cancelDashboardLoad() {
    clearTimeout(silenceExpiryTimer);
    silenceExpiryTimer = null;
    const pending = dashboardLoad;
    dashboardLoad = null;
    if (pending) pending.controller.abort();
    $('#refresh-dashboard').disabled = false;
  }

  function resetOperatorState() {
    cancelDashboardLoad();
    remediationReview?.abort();
    remediationQueueLoad?.abort();
    $('#remediation-review').replaceChildren();
    $('#dashboard-content').replaceChildren();
    $('#dashboard-status').textContent = '';
    if (launch) {
      launch.controller.abort();
      finishLaunch(launch);
    }
    clearInterval(detailClock);
    ++listVersion;
    ++recentVersion;
    activeTab = 'investigate';
    listTab = '';
    offset = 0;
    hasMore = false;
    selectedIncidentID = '';
    selectedProposalID = '';
    filterOptionsLoaded = false;
    incidentList.replaceChildren();
    recentList.replaceChildren();
    remediationList.replaceChildren();
    resetLauncher();
    incidentDetail.replaceChildren(text('p', 'Select an incident after reconnecting.', 'status-line'));
    remediationDetail.replaceChildren(text('p', 'Select a proposal after reconnecting.', 'status-line'));
  }

  function lockOperator() {
    clearToken();
    resetOperatorState();
    setAuthenticated(false);
  }

  async function api(path, options = {}, rawResponse = false) {
    const headers = new Headers(options.headers || {});
    const bearer = token();
    if (bearer) headers.set('Authorization', `Bearer ${bearer}`);
    if (options.body) headers.set('Content-Type', 'application/json');
    const response = await fetch(path, {...options, headers});
    if (response.ok && rawResponse) return response;
    let body = {};
    const contentType = response.headers.get('content-type') || '';
    if (contentType.includes('application/json')) {
      try { body = await response.json(); } catch (error) { if (options.signal?.aborted) throw error; }
    } else {
      const responseText = await response.text();
      body = {error: responseText || `Unexpected response type: ${contentType || 'unknown'}`};
    }
    if (response.status === 401 && !options.signal?.aborted && token() === bearer) lockOperator();
    if (!response.ok) {
      const error = new Error(body?.error || `HTTP ${response.status}`);
      error.status = response.status;
      throw error;
    }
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
    return formatKey(incidentStatus);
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
    // Current runs always use local investigate policy. Keep non-default historical outcomes visible.
    if (decision.action !== 'investigate') add('Decision action', decision.action);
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

  function renderDetectorSilence(state, panel = section('Maintenance')) {
    clearTimeout(silenceExpiryTimer);
    silenceExpiryTimer = null;
    panel.replaceChildren(text('h3', 'Maintenance'));
    panel.append(text('p', 'Silence new Kubernetes and Flux investigations during planned maintenance. Manual investigations, alert webhooks, and already-running investigations are unaffected.', 'dashboard-note'));
    if (!state || typeof state.active !== 'boolean') {
      panel.append(text('p', 'Silence status unavailable. Refresh to retry.', 'status-line error'));
      return panel;
    }
    const controls = document.createElement('div');
    controls.className = 'silence-controls';
    const status = text('p', '', 'status-line');
    let button, duration, reason;
    if (state.active) {
      const remaining = state.remaining_seconds;
      panel.append(badge('Detector silenced', true), text('p', 'Automatically resumes at ' + formatTime(state.until), 'status-line'));
      if (state.reason) panel.append(text('p', state.reason, 'dashboard-note'));
      button = text('button', 'Resume detection', 'secondary');
      // Use the database-reported remaining duration, not the browser's
      // wall clock. A skewed client clock must not cause a refresh loop.
      if (Number.isFinite(remaining) && remaining > 0) {
        silenceExpiryTimer = setTimeout(() => {
          if ($('#dashboard-content').contains(panel) && token()) loadDashboard();
        }, Math.min(86400, remaining) * 1000 + 1000);
      }
    } else {
      panel.append(badge('Detector not silenced'));
      const durationLabel = text('label', 'Duration');
      duration = document.createElement('select');
      duration.setAttribute('aria-label', 'Silence duration');
      for (const [minutes, label] of [[15, '15 minutes'], [30, '30 minutes'], [60, '1 hour'], [120, '2 hours'], [240, '4 hours'], [480, '8 hours'], [1440, '24 hours']]) {
        const option = text('option', label);
        option.value = String(minutes);
        duration.append(option);
      }
      duration.value = '60';
      durationLabel.append(duration);
      const reasonLabel = text('label', 'Reason (optional)');
      reason = document.createElement('input');
      reason.placeholder = 'Node upgrades';
      reason.maxLength = 128;
      reason.setAttribute('aria-label', 'Maintenance reason');
      reasonLabel.append(reason);
      controls.append(durationLabel, reasonLabel);
      button = text('button', 'Silence detector');
    }
    button.type = 'button';
    button.addEventListener('click', async () => {
      if (button.disabled || !token()) return;
      const bearer = token();
      const current = () => token() === bearer && $('#dashboard-content').contains(panel);
      button.disabled = true;
      clearTimeout(silenceExpiryTimer);
      silenceExpiryTimer = null;
      $('#refresh-dashboard').disabled = true;
      status.textContent = state.active ? 'Resuming…' : 'Silencing…';
      status.className = 'status-line';
      try {
        const updated = await api('/api/detector-silence', state.active
          ? {method: 'DELETE'}
          : {method: 'PUT', body: JSON.stringify({minutes: Number(duration.value), reason: reason.value.trim()})});
        if (current()) renderDetectorSilence(updated, panel);
      } catch (error) {
        if (current()) {
          status.textContent = error.message + ' Refresh to confirm the current silence status.';
          status.className = 'status-line error';
          button.disabled = false;
        }
      } finally {
        if (current()) $('#refresh-dashboard').disabled = false;
      }
    });
    controls.append(button);
    panel.append(controls, status);
    return panel;
  }

  function renderDashboard(snapshot) {
    const usage = snapshot.usage;
    const counts = usage.activity;
    const root = $('#dashboard-content');
    const cards = document.createElement('div');
    cards.className = 'dashboard-grid';
    const limit = usage.daily_token_limit;
    const hasLimit = limit > 0;
    const budget = document.createElement('div');
    budget.className = 'dashboard-metric dashboard-budget';
    budget.append(text('span', 'Daily token budget (UTC)'),
      text('strong', hasLimit ? dashboardNumber(usage.remaining_tokens) + ' remaining' : 'Unlimited'),
      text('small', dashboardNumber(usage.daily_tokens) + ' used' + (hasLimit ? ' / ' + dashboardNumber(limit) : '') + ' · resets ' + formatTime(usage.reset_at)));
    if (hasLimit) {
      const progress = document.createElement('progress');
      progress.max = limit;
      progress.value = Math.min(limit, usage.daily_tokens);
      progress.setAttribute('aria-label', 'Daily tokens used');
      progress.className = usage.remaining_tokens === 0 ? 'budget-exhausted' : '';
      budget.append(progress);
    }
    budget.append(text('small', 'Same settled token accounting as admission; in-flight tokens are not yet counted.'));
    cards.append(budget);
    for (const [label, value, note] of [
      ['Active investigations', dashboardNumber(usage.active) + ' / ' + dashboardNumber(usage.active_limit), 'Active admission leases'],
      ['Questions asked', counts.asked, 'HTTP Ask and CLI · retained history'],
      ['Other investigations', counts.other_investigations, 'Detector, alerts and other sources'],
      ['Completed', counts.completed, 'All sources'],
      ['Incident investigations completed', counts.incident_completed, 'Non-Ask completions; not confirmed resolved'],
      ['Inconclusive / failed', counts.inconclusive + ' / ' + counts.failed, counts.other + ' other or pending'],
      ['Mean incident elapsed', Number.isFinite(counts.mean_elapsed_seconds) ? counts.mean_elapsed_seconds.toFixed(1) + 's' : 'Not recorded', counts.elapsed_count + ' terminal investigation(s), created to updated; not per-tool latency'],
    ]) {
      const card = document.createElement('div');
      card.className = 'dashboard-metric';
      card.append(text('span', label), text('strong', value), text('small', note));
      cards.append(card);
    }
    if (usage.daily_cost_limit > 0) {
      const cost = document.createElement('div');
      cost.className = 'dashboard-metric';
      cost.append(text('span', 'Daily estimated cost'), text('strong', '$' + usage.daily_cost.toFixed(2) + ' / $' + usage.daily_cost_limit.toFixed(2)), text('small', 'Recorded NERV cost accounting; not a provider invoice'));
      cards.append(cost);
    }
    const coverage = text('p', 'Activity covers all retained incident history. Model and tool rankings cover findings since ' + formatTime(usage.window_start) + ' (seven UTC calendar days including today).', 'dashboard-note');
    const config = section('Effective configuration');
    config.append(text('p', 'Read-only startup configuration. Change the versioned config file or legacy environment overrides, then restart NERV. Endpoint URLs and credentials are not exposed.', 'dashboard-note'));
    const groups = new Map();
    const configStatusKeys = new Set(['database.url_env', 'database.kubeconfig', 'llm.endpoint', 'llm.auth.token_env', 'notifications.gotify_url', 'notifications.gotify_token_env', 'notifications.ui_url', 'remediation.repository', 'remediation.github_api_url', 'remediation.github_app.app_id', 'remediation.github_app.installation_id', 'remediation.github_app.private_key_env', 'telemetry.otlp_endpoint']);
    for (const setting of snapshot.settings || []) {
      if (!groups.has(setting.group)) groups.set(setting.group, []);
      const value = setting.value;
      const key = setting.key;
      const isConfiguredStatus = configStatusKeys.has(key) || (key.startsWith('mcp.servers.') && (key.endsWith('.url') || key.endsWith('.auth.token_env')));
      const display = isConfiguredStatus
        ? (value ? 'Configured' : 'Not configured')
        : Array.isArray(value) ? (value.join(', ') || 'None specified')
        : value === null || value === '' ? 'Not configured' : String(value);
      groups.get(setting.group).push([setting.key, display]);
    }
    for (const [name, rows] of groups) {
      const disclosure = document.createElement('details');
      disclosure.className = 'dashboard-config-group';
      disclosure.append(text('summary', name), dashboardTable(['Configuration key', 'Effective value'], rows, 'No settings.'));
      config.append(disclosure);
    }
    const providers = section('Models and providers');
    providers.append(text('p', 'Grouped by final provider and model recorded on each finding; not individual model-call billing.', 'dashboard-note'),
      dashboardTable(['Provider', 'Model', 'Findings', 'Input tokens', 'Output tokens', 'Total tokens'], (usage.models || []).map(m => [m.provider || 'Not recorded', m.model || 'Not recorded', dashboardNumber(m.findings), dashboardNumber(m.input_tokens), dashboardNumber(m.output_tokens), dashboardNumber(m.total_tokens)]), 'No model usage recorded.'));
    const tools = section('Tool utilization');
    tools.append(text('p', 'Top 100 ranked by investigations using or recording a result from each tool. Retained evidence can omit calls; approximate tokens are based on evidence UTF-8 bytes / 3, not actual model tokens. Individual tool durations are not recorded.', 'dashboard-note'),
      dashboardTable(['Tool', 'Investigations', 'Retained results', 'Approx. evidence tokens', 'Avg. evidence tokens / result'], (usage.tools || []).map(t => [t.name, dashboardNumber(t.investigations), dashboardNumber(t.recorded_results), t.recorded_results ? dashboardNumber(t.estimated_evidence_tokens) : 'Not recorded', t.recorded_results ? dashboardNumber(Math.round(t.estimated_evidence_tokens / t.recorded_results)) : 'Not recorded']), 'No tool evidence recorded.'));
    root.replaceChildren(renderDetectorSilence(snapshot.detector_silence), coverage, cards, providers, tools, config);
  }

  async function loadDashboard() {
    cancelDashboardLoad();
    const bearer = token();
    if (!bearer) { lockOperator(); return; }
    const request = {controller: new AbortController()};
    dashboardLoad = request;
    const status = $('#dashboard-status');
    const refresh = $('#refresh-dashboard');
    const current = () => dashboardLoad === request && !request.controller.signal.aborted && token() === bearer;
    refresh.disabled = true;
    status.textContent = 'Loading operational statistics…';
    status.className = 'status-line';
    $('#dashboard-content').replaceChildren();
    try {
      const snapshot = await api('/api/stats', {signal: request.controller.signal});
      if (!current()) return;
      renderDashboard(snapshot);
      status.textContent = 'Snapshot · ' + formatTime(snapshot.usage.observed_at);
    } catch (error) {
      if (!current()) return;
      status.textContent = error.message;
      status.className = 'status-line error';
    } finally {
      if (dashboardLoad === request) {
        dashboardLoad = null;
        refresh.disabled = false;
      }
    }
  }

  function isManual(source) {
    return source === 'http.ask' || source === 'cli';
  }

  function isInvestigationTab(tab) {
    return tab === 'history' || tab === 'incidents';
  }

  function routeFor(tab, id = '') {
    return isInvestigationTab(tab) && id ? `#${tab}/${encodeURIComponent(id)}` : `#${tab}`;
  }

  function routeFromHash() {
    const parts = location.hash.slice(1).split('/');
    const tab = ['investigate', 'history', 'incidents', 'remediation', 'dashboard'].includes(parts[0]) ? parts[0] : 'investigate';
    let incidentID = '';
    if (isInvestigationTab(tab) && parts[1]) {
      try { incidentID = decodeURIComponent(parts.slice(1).join('/')); } catch (_) { incidentID = ''; }
    }
    return {tab, incidentID};
  }

  function navigate(tab, id = '') {
    const route = routeFor(tab, id);
    if (location.hash !== route) history.pushState(null, '', route);
    activateTab(tab, id);
  }

  function setActivePanel(name, id) {
    activeTab = name;
    selectedIncidentID = id;
    for (const link of document.querySelectorAll('.tab')) {
      const selected = link.dataset.tab === name;
      link.classList.toggle('active', selected);
      if (selected) link.setAttribute('aria-current', 'page');
      else link.removeAttribute('aria-current');
    }
    const workspace = isInvestigationTab(name);
    for (const panel of document.querySelectorAll('.tab-panel')) panel.hidden = panel.id !== `tab-${workspace ? 'investigations' : name}`;
    if (workspace) {
      const listVisible = name === 'incidents' || !id;
      $('#investigation-browser').hidden = !listVisible;
      incidentDetail.hidden = name === 'history' && !id;
      $('#tab-investigations').classList.toggle('standalone', name === 'history');
      $('#tab-investigations').classList.toggle('has-investigation-detail', !!id);
      $('#investigation-list-title').textContent = name === 'history' ? 'Investigation history' : 'Incidents';
      $('#source-filter').hidden = name === 'history';
      if (listVisible && listTab !== name) {
        listTab = name;
        offset = 0;
        $('#filters').reset();
        filterOptionsLoaded = false;
      }
    }
  }

  function activateTab(name, incidentID = '') {
    if (name !== 'dashboard') cancelDashboardLoad();
    remediationReview?.abort();
    if (name !== 'remediation') remediationQueueLoad?.abort();
    clearInterval(detailClock);
    ++listVersion;
    ++recentVersion;
    setActivePanel(name, incidentID);
    history.replaceState(null, '', routeFor(name, incidentID));
    if (name === 'investigate') loadRecent();
    if (isInvestigationTab(name)) {
      if (name === 'incidents' || !incidentID) loadInvestigationList();
      if (incidentID) loadIncidentDetail(incidentID);
      else incidentDetail.replaceChildren(text('p', 'Select an incident to review evidence, findings and notifications.', 'status-line'));
    }
    if (name === 'remediation') {
      $('#remediation-review').replaceChildren(remediationReviewControls());
      loadRemediationQueue();
    }
    if (name === 'dashboard') loadDashboard();
  }

  async function loadFilterOptions(current) {
    if (filterOptionsLoaded) return;
    const options = await api('/investigations/filter-options');
    if (!current()) return;
    populateSelect('#filters select[name="source"]', (options.sources || []).filter(source => !isManual(source)), 'All sources');
    populateSelect('#filters select[name="status"]', options.statuses || [], 'All statuses');
    populateSelect('#filters select[name="namespace"]', options.namespaces || [], 'All namespaces');
    populateSelect('#filters select[name="workload"]', options.workloads || [], 'All workloads');
    filterOptionsLoaded = true;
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

  function currentFilters(tab) {
    const data = new FormData($('#filters'));
    const params = new URLSearchParams({limit: String(pageSize), offset: String(offset), category: tab === 'history' ? 'manual' : 'operational'});
    const names = ['date', 'status', 'namespace', 'workload'];
    if (tab === 'incidents') names.push('source');
    for (const name of names) {
      const value = String(data.get(name) || '').trim();
      if (value) params.set(name, value);
    }
    return params;
  }

  async function loadInvestigationList() {
    if (!token() || !isInvestigationTab(activeTab) || $('#investigation-browser').hidden) return;
    const tab = activeTab;
    const version = ++listVersion;
    const current = () => version === listVersion && activeTab === tab && !!token();
    const label = tab === 'history' ? 'investigations' : 'incidents';
    const status = $('#list-status');
    status.textContent = `Loading ${label}…`;
    status.className = 'status-line';
    incidentList.replaceChildren();
    $('#page-label').textContent = '';
    $('#next').disabled = $('#previous').disabled = true;
    hasMore = false;
    try {
      let filterError;
      try { await loadFilterOptions(current); } catch (error) { filterError = error; }
      if (!current()) return;
      const page = await api(`/investigations?${currentFilters(tab)}`);
      if (!current()) return;
      const items = page.items || [];
      hasMore = page.has_more;
      if (!items.length) incidentList.append(text('p', `No ${label} match these filters.`, 'status-line'));
      for (const incident of items) incidentList.append(investigationLink(incident, tab));
      status.textContent = filterError ? `Filter options unavailable: ${filterError.message}` : '';
      status.className = filterError ? 'status-line error' : 'status-line';
      $('#page-label').textContent = items.length ? `Showing ${offset + 1}–${offset + items.length}` : '';
      $('#previous').disabled = offset === 0;
      $('#next').disabled = !hasMore;
    } catch (error) {
      if (!current()) return;
      status.textContent = `Could not load ${label}: ${error.message}`;
      status.className = 'status-line error';
    }
  }

  function investigationLink(incident, tab, recent = false) {
    const selected = incident.id === selectedIncidentID && !recent;
    const link = text('a', '', `incident${selected ? ' active' : ''}`);
    link.href = routeFor(tab, incident.id);
    link.dataset.incidentId = incident.id;
    if (selected) link.setAttribute('aria-current', 'page');
    const meta = text('div', '', 'meta');
    meta.append(badge(formatKey(incident.status), incident.status !== 'completed'),
      text('span', formatTime(tab === 'history' ? incident.created_at : incident.updated_at)));
    if (tab === 'incidents') meta.append(text('span', incident.source));
    if (tab === 'history' && !recent) {
      if (incident.target) meta.append(text('span', targetName(incident.target)));
      if (incident.confidence) meta.append(text('span', `${formatKey(incident.confidence)} confidence`));
    }
    link.append(text('strong', incident.question || incident.id), meta);
    return link;
  }

  async function loadRecent() {
    if (!token()) return;
    const version = ++recentVersion;
    const current = () => version === recentVersion && activeTab === 'investigate' && !!token();
    const status = $('#recent-status');
    status.textContent = 'Loading recent investigations…';
    status.className = 'status-line';
    recentList.replaceChildren();
    try {
      const page = await api('/investigations?category=manual&limit=5');
      if (!current()) return;
      const items = page.items || [];
      status.textContent = items.length ? '' : 'No manual investigations yet.';
      for (const incident of items) recentList.append(investigationLink(incident, 'history', true));
    } catch (error) {
      if (!current()) return;
      status.textContent = `Could not load recent investigations: ${error.message}`;
      status.className = 'status-line error';
    }
  }

  function manualDetailActions() {
    const actions = text('div', '', 'detail-actions');
    const back = text('a', 'Back to History');
    back.href = '#history';
    const start = text('button', 'New Investigation');
    start.type = 'button';
    start.addEventListener('click', () => {
      resetLauncher();
      navigate('investigate');
      $(launch ? '#running-title' : '#question').focus();
    });
    actions.append(back, start);
    return actions;
  }

  const noteTags = new Set(['A', 'BLOCKQUOTE', 'BR', 'CODE', 'EM', 'H1', 'H2', 'H3', 'H4', 'H5', 'H6',
    'HR', 'LI', 'OL', 'P', 'PRE', 'STRONG', 'UL']);

  function renderNoteMarkdown(container, safeHTML) {
    // The server omits raw HTML and embeds. Copy only Markdown elements and
    // explicitly permitted attributes into the live document.
    const parsed = new DOMParser().parseFromString(safeHTML, 'text/html');
    function copy(parent, source) {
      if (source.nodeType === Node.TEXT_NODE) {
        parent.append(document.createTextNode(source.textContent));
      } else if (noteTags.has(source.tagName)) {
        const child = document.createElement(source.tagName.toLowerCase());
        const href = source.tagName === 'A' && source.getAttribute('href');
        if (href && /^(https?:\/\/|mailto:)/i.test(href)) child.href = href;
        const start = source.tagName === 'OL' && source.getAttribute('start');
        if (start && /^\d+$/.test(start)) child.setAttribute('start', start);
        for (const nested of source.childNodes) copy(child, nested);
        parent.append(child);
      }
    }
    for (const node of parsed.body.childNodes) copy(container, node);
  }

  function investigationNotes(id, initialNotes) {
    const panel = section('Notes');
    panel.className += ' operator-notes';
    panel.append(text('p', 'Operator-authored · Separate from AI-generated findings. Notes follow this investigation’s retention policy.', 'status-line'));
    const path = `/investigations/${encodeURIComponent(id)}/notes`;
    const controls = document.createElement('fieldset');
    controls.className = 'note-controls';
    const list = text('div', '', 'note-list');
    const form = document.createElement('form');
    const label = text('label', 'Add a note (Markdown)');
    label.htmlFor = 'investigation-note-markdown';
    const input = document.createElement('textarea');
    input.id = label.htmlFor;
    input.rows = 4;
    input.required = true;
    input.maxLength = 16384;
    const actions = text('div', '', 'form-actions');
    const save = text('button', 'Add note');
    save.type = 'submit';
    const cancel = text('button', 'Cancel edit', 'secondary');
    cancel.type = 'button';
    const status = text('span', '', 'status-line');
    status.setAttribute('role', 'status');
    actions.append(save, cancel, status);
    form.append(label, input, actions);
    controls.append(list, form);
    panel.append(controls);

    let notes = [...(initialNotes || [])];
    let editing = '';
    const isCurrent = () => incidentDetail.contains(panel) && ensureIncidentSession(id);

    function setStatus(message = '', failed = false) {
      status.textContent = message;
      status.className = failed ? 'status-line error' : 'status-line';
    }

    function setEditor(note) {
      editing = note?.id ?? '';
      input.value = note?.markdown ?? '';
      label.textContent = editing ? 'Edit note (Markdown)' : 'Add a note (Markdown)';
      save.textContent = editing ? 'Save changes' : 'Add note';
      cancel.hidden = !editing;
    }

    function noteTime(prefix, date) {
      const item = text('span', prefix);
      const stamp = text('time', formatTime(date));
      stamp.dateTime = date;
      item.append(stamp);
      return item;
    }

    function renderNotes() {
      list.replaceChildren();
      if (!notes.length) list.append(text('p', 'No operator notes yet.', 'status-line'));
      for (const note of notes) {
        const card = text('article', '', 'operator-note');
        const meta = text('div', '', 'detail-meta');
        meta.append(noteTime('Created: ', note.created_at), note.edited_at
          ? noteTime('Last edited: ', note.edited_at) : text('span', 'Not edited'));
        const content = text('div', '', 'note-markdown');
        renderNoteMarkdown(content, note.html);
        const buttons = text('div', '', 'form-actions');
        const edit = text('button', 'Edit note', 'secondary');
        edit.type = 'button';
        edit.addEventListener('click', () => {
          setEditor(note);
          setStatus();
          input.focus();
        });
        const remove = text('button', 'Delete note', 'danger');
        remove.type = 'button';
        remove.addEventListener('click', async () => {
          if (!window.confirm('Delete this operator note? This cannot be undone.')) return;
          controls.disabled = true;
          setStatus('Deleting note…');
          try {
            await api(`${path}/${encodeURIComponent(note.id)}`, {method: 'DELETE'});
            if (!isCurrent()) return;
            notes = notes.filter(item => item.id !== note.id);
            if (editing === note.id) setEditor();
            renderNotes();
            setStatus('Note deleted.');
          } catch (error) {
            setStatus(`Could not delete note: ${error.message}`, true);
          } finally {
            controls.disabled = false;
          }
        });
        buttons.append(edit, remove);
        card.append(meta, content, buttons);
        list.append(card);
      }
    }

    cancel.addEventListener('click', () => {
      setEditor();
      setStatus();
      input.focus();
    });

    form.addEventListener('submit', async event => {
      event.preventDefault();
      const markdown = input.value;
      if (!markdown.trim() || new TextEncoder().encode(markdown).length > 16384) {
        setStatus('Enter a non-blank note of at most 16 KiB.', true);
        return;
      }
      const noteID = editing;
      controls.disabled = true;
      setStatus('Saving note…');
      try {
        const note = await api(noteID ? `${path}/${encodeURIComponent(noteID)}` : path, {
          method: noteID ? 'PUT' : 'POST', body: JSON.stringify({markdown})
        });
        if (!isCurrent()) return;
        notes = noteID ? notes.map(item => item.id === note.id ? note : item) : [...notes, note];
        renderNotes();
        setEditor();
        setStatus(noteID ? 'Note updated.' : 'Note added.');
      } catch (error) {
        setStatus(`Could not save note: ${error.message}`, true);
      } finally {
        controls.disabled = false;
      }
    });

    setEditor();
    renderNotes();
    return panel;
  }

  function investigationExportActions(incident, heading, hasFinding) {
    const panel = section('Export');
    const actions = text('div', '', 'form-actions');
    const status = text('span', '', 'status-line');
    status.setAttribute('role', 'status');
    const buttons = [];
    const current = () => incidentDetail.contains(heading) && ensureIncidentSession(incident.id);
    const getExport = format => api(`/investigations/${encodeURIComponent(incident.id)}/export?format=${format}`, {}, true);

    for (const [label, format, copy] of [['Download Markdown', 'markdown', false], ['Download JSON', 'json', false], ['Copy as Markdown', 'markdown', true]]) {
      const button = text('button', label, 'secondary');
      button.type = 'button';
      buttons.push(button);
      button.addEventListener('click', async () => {
        buttons.forEach(item => { item.disabled = true; });
        status.textContent = 'Preparing export…';
        status.className = 'status-line';
        try {
          if (copy) {
            const markdown = getExport(format).then(response => response.text()).then(value => {
              if (!current()) throw new Error('Investigation is no longer selected.');
              return value;
            });
            if (navigator.clipboard?.write && typeof ClipboardItem !== 'undefined') {
              // Start the clipboard write in the click handler (required by Safari).
              const payload = markdown.then(value => new Blob([value], {type: 'text/plain'}));
              await Promise.all([navigator.clipboard.write([new ClipboardItem({'text/plain': payload})]), payload]);
            } else if (navigator.clipboard?.writeText) {
              await navigator.clipboard.writeText(await markdown);
            } else {
              // Private deployments may serve the UI over HTTP, where the Clipboard API is unavailable.
              const field = document.createElement('textarea');
              field.value = await markdown;
              field.readOnly = true;
              actions.append(field);
              try {
                field.select();
                if (!document.execCommand('copy')) throw new Error('Clipboard access is unavailable. Download Markdown instead.');
              } finally {
                field.remove();
                button.focus();
              }
            }
            if (current()) status.textContent = 'Copied Markdown.';
          } else {
            const response = await getExport(format);
            const blob = await response.blob();
            if (!current()) return;
            const disposition = response.headers.get('Content-Disposition') || '';
            const filename = /filename="?(investigation-\d{4}-\d{2}-\d{2}-[a-zA-Z0-9_-]{1,96}\.(?:md|json))"?$/.exec(disposition)?.[1];
            const link = document.createElement('a');
            const url = URL.createObjectURL(blob);
            link.href = url;
            link.download = filename || `investigation.${format === 'json' ? 'json' : 'md'}`;
            actions.append(link);
            try { link.click(); } finally {
              link.remove();
              setTimeout(() => URL.revokeObjectURL(url), 1000);
            }
            status.textContent = 'Download started.';
          }
        } catch (error) {
          if (current()) {
            status.textContent = `Export failed: ${error.message}`;
            status.className = 'status-line error';
          }
        } finally {
          buttons.forEach(item => { item.disabled = false; });
        }
      });
      actions.append(button);
    }
    if (incident.status !== 'completed' || !hasFinding) {
      panel.append(text('p', 'If the investigation is still incomplete, the export will be labeled as partial.', 'status-line'));
    }
    actions.append(status);
    panel.append(actions);
    return panel;
  }

  function renderIncidentDetail(data, notice = '') {
    const incident = data.incident;
    const finding = data.finding ?? {};
    clearInterval(detailClock);
    incidentDetail.replaceChildren();
    if (isManual(incident.source)) incidentDetail.append(manualDetailActions());
    if (notice) {
      const status = text('p', notice, 'status-line');
      status.setAttribute('role', 'status');
      incidentDetail.append(status);
    }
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
    incidentDetail.append(meta, investigationExportActions(incident, heading, Boolean(data.finding)));

    if (incident.status === 'running') {
      const started = Date.parse(incident.created_at);
      if (Number.isFinite(started)) {
        const elapsed = text('span', '');
        meta.append(elapsed);
        updateElapsed(elapsed, started);
        detailClock = setInterval(() => updateElapsed(elapsed, started), 1000);
      }
      const controls = section('Investigation running');
      controls.append(text('p', 'NERV is collecting and analyzing evidence. Refresh to check for findings.', 'status-line'));
      const actions = document.createElement('div');
      actions.className = 'form-actions';
      const refresh = text('button', 'Refresh status', 'secondary');
      refresh.type = 'button';
      refresh.addEventListener('click', () => loadIncidentDetail(incident.id));
      const cancel = text('button', 'Cancel investigation', 'danger');
      cancel.type = 'button';
      const result = text('span', '', 'status-line');
      result.setAttribute('role', 'status');
      cancel.addEventListener('click', async () => {
        if (!window.confirm(`Cancel investigation ${incident.id}? This marks it failed and cannot be resumed from the operator UI.`)) return;
        cancel.disabled = refresh.disabled = true;
        result.textContent = 'Cancelling investigation…';
        result.className = 'status-line';
        try {
          const updated = await api(`/investigations/${encodeURIComponent(incident.id)}/cancel`, {method: 'POST'});
          if (!incidentDetail.contains(heading) || !ensureIncidentSession(incident.id)) return;
          renderIncidentDetail(updated, 'Cancellation requested successfully. NERV records cancelled investigations as failed.');
          incidentDetail.focus();
          await loadInvestigationList();
        } catch (error) {
          result.textContent = error.message;
          result.className = 'status-line error';
          cancel.disabled = refresh.disabled = false;
        }
      });
      actions.append(refresh, cancel, result);
      controls.append(actions);
      incidentDetail.append(controls);
    }

    const suppressed = finding?.decision?.action === 'suppress';
    const outcome = section(suppressed ? 'Policy outcome' : 'Conclusion');
    const unavailable = {
      running: 'Investigation in progress…',
      failed: 'The investigation failed or was cancelled. No finding was recorded.',
      cancelled: 'The investigation was cancelled.',
      inconclusive: 'The investigation did not reach a conclusion.'
    }[incident.status] || 'No finding recorded for this investigation.';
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

    if (incident.status === 'completed') incidentDetail.append(remediationReviewControls(incident.id));
    incidentDetail.append(investigationNotes(incident.id, data.notes));
    if (incident.status !== 'running') loadIncidentRemediation(incident.id, heading);
  }

  function ensureIncidentSession(id) {
    if (!isInvestigationTab(activeTab) || selectedIncidentID !== id) return false;
    if (token()) return true;
    lockOperator();
    const status = $('#auth-status');
    status.textContent = 'Session expired. Reconnect to NERV.';
    status.className = 'status-line error';
    return false;
  }

  function remediationReviewControls(incidentID) {
    const panel = incidentID ? section('GitOps review') : document.createElement('form');
    let input;
    if (!incidentID) {
      const label = text('label', 'Incident ID');
      input = document.createElement('input');
      input.required = true;
      input.placeholder = 'Completed investigation ID';
      label.append(input);
      panel.append(label);
    }
    const button = text('button', 'Suggest GitOps fix', 'secondary');
    button.type = incidentID ? 'button' : 'submit';
    const status = text('div', '', 'status-line');
    status.setAttribute('role', 'status');
    panel.append(text('p', 'Only replica count changes can be proposed. A human must approve the change. Opening a pull request is a separate step.', 'status-line'), button, status);

    async function review(event) {
      event.preventDefault();
      const bearer = token();
      if (button.disabled) return;
      if (!bearer) { lockOperator(); return; }
      const id = incidentID || input.value.trim();
      if (!id || id === '.' || id === '..') {
        status.textContent = 'Enter an incident ID.';
        status.className = 'status-line error';
        input?.focus();
        return;
      }
      const controller = new AbortController();
      remediationReview = controller;
      const {signal} = controller;
      const current = () => !signal.aborted && token() === bearer && (incidentID
        ? incidentDetail.contains(panel) && ensureIncidentSession(id)
        : activeTab === 'remediation' && $('#remediation-review').contains(panel));
      button.disabled = true;
      if (input) input.disabled = true;
      status.className = 'status-line';
      status.textContent = 'Reviewing investigation…';
      try {
        const result = await api(`/investigations/${encodeURIComponent(id)}/remediation-review`, {method: 'POST', signal});
        if (!current()) return;
        if (!result.proposal?.id) {
          status.textContent = result.reason ? `No fix proposed: ${result.reason}` : 'No fix proposed.';
          return;
        }
        $('#remediation-status').value = '';
        navigate('remediation');
        renderRemediationDetail(result.proposal);
        remediationDetail.focus();
      } catch (error) {
        if (!current()) return;
        status.textContent = `GitOps review failed: ${error.message}`;
        status.className = 'status-line error';
      } finally {
        if (remediationReview === controller) remediationReview = null;
        if (signal.aborted) status.textContent = '';
        button.disabled = false;
        if (input) input.disabled = false;
      }
    }

    if (incidentID) button.addEventListener('click', review);
    else panel.addEventListener('submit', review);
    return panel;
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

  async function loadIncidentDetail(id) {
    clearInterval(detailClock);
    const loading = text('p', 'Loading investigation…', 'status-line');
    loading.setAttribute('role', 'status');
    incidentDetail.replaceChildren(loading);
    try {
      const data = await api(`/investigations/${encodeURIComponent(id)}`);
      if (!incidentDetail.contains(loading) || !ensureIncidentSession(id)) return;
      const tab = isManual(data.incident.source) ? 'history' : 'incidents';
      if (tab !== activeTab) {
        ++listVersion;
        setActivePanel(tab, id);
        history.replaceState(null, '', routeFor(tab, id));
        if (tab === 'incidents') loadInvestigationList();
      }
      renderIncidentDetail(data);
      incidentDetail.focus();
    } catch (error) {
      if (!incidentDetail.contains(loading) || !ensureIncidentSession(id)) return;
      const retry = text('button', 'Retry loading', 'secondary');
      retry.type = 'button';
      retry.addEventListener('click', () => loadIncidentDetail(id));
      incidentDetail.replaceChildren(text('p', `Could not load investigation: ${error.message}`, 'error'), retry);
      incidentDetail.focus();
    }
  }

  async function loadRemediationQueue() {
    if (!token() || activeTab !== 'remediation') return;
    remediationQueueLoad?.abort();
    remediationQueueLoad = new AbortController();
    const {signal} = remediationQueueLoad;
    const previousDetail = remediationDetail.firstElementChild;
    const status = $('#remediation-list-status');
    status.textContent = 'Loading proposals…';
    status.className = 'status-line';
    remediationList.replaceChildren();
    const filter = $('#remediation-status').value;
    const query = filter ? `?status=${encodeURIComponent(filter)}` : '';
    try {
      const data = await api(`/remediation-proposals${query}`, {signal});
      if (signal.aborted || !token()) return;
      const {items, prRefreshFailures} = await refreshOpenPullRequests(data.items || [], signal);
      if (signal.aborted || !token()) return;
      if (!items.length) remediationList.append(text('p', 'No remediation proposals match this view.', 'status-line'));
      for (const proposal of items) remediationList.append(remediationButton(proposal));
      status.textContent = `${items.length} proposal${items.length === 1 ? '' : 's'} loaded${prRefreshFailures ? `; ${prRefreshFailures} PR status refresh failed` : ''}`;
      status.className = prRefreshFailures ? 'status-line error' : 'status-line';
      // A review can open its returned proposal before the queue finishes loading.
      if (remediationDetail.firstElementChild !== previousDetail) return;
      const selected = items.find((item) => item.id === selectedProposalID) || items[0];
      if (selected) renderRemediationDetail(selected);
    } catch (error) {
      if (signal.aborted || !token()) return;
      status.textContent = error.message;
      status.className = 'status-line error';
    }
  }

  async function refreshOpenPullRequests(proposals, signal) {
    let prRefreshFailures = 0;
    const items = await Promise.all(proposals.map(async (proposal) => {
      if (proposal.submission_status !== 'submitted' || !proposal.pull_request_number) return proposal;
      if (proposal.pull_request_state && proposal.pull_request_state !== 'open') return proposal;
      try {
        return await api(`/remediation-proposals/${encodeURIComponent(proposal.id)}/refresh`, {method: 'POST', signal});
      } catch (_) {
        prRefreshFailures += 1;
        return proposal;
      }
    }));
    return {items, prRefreshFailures};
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
    button.addEventListener('click', () => {
      remediationReview?.abort();
      renderRemediationDetail(proposal);
    });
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

  $('#question').addEventListener('input', () => $('#question').setCustomValidity(''));
  for (const suggestion of document.querySelectorAll('#suggestions button')) {
    suggestion.addEventListener('click', () => {
      const question = $('#question');
      question.value = suggestion.textContent.trim();
      question.setCustomValidity('');
      question.focus();
    });
  }

  $('#investigation-form').addEventListener('submit', async (event) => {
    event.preventDefault();
    if (launch || !token()) return;
    const data = new FormData(event.currentTarget);
    const read = name => String(data.get(name) || '').trim();
    const body = {question: read('question')};
    if (!body.question || [...body.question].length > 4000) {
      const question = $('#question');
      question.setCustomValidity(body.question ? 'Use 4,000 characters or less.' : 'Enter an investigation question.');
      question.reportValidity();
      return;
    }
    const target = {};
    for (const name of ['namespace', 'kind', 'name', 'container']) {
      const value = read(name);
      if (value) target[name] = value;
    }
    if (Object.keys(target).length) body.target = target;

    const status = $('#launch-status');
    status.textContent = '';
    const pending = {question: body.question, started: Date.now(), controller: new AbortController()};
    launch = pending;
    showLaunch(pending);
    $('#running-title').focus();
    pending.clock = setInterval(() => updateElapsed($('#launch-elapsed'), pending.started), 1000);
    pending.timeout = setTimeout(() => pending.controller.abort(), launchTimeout);
    try {
      const finding = await api('/ask', {method: 'POST', body: JSON.stringify(body), signal: pending.controller.signal});
      if (launch !== pending) return;
      if (!finding?.id) throw new Error('The API response did not include an investigation ID.');
      resetLauncher();
      if (activeTab === 'investigate') navigate('history', finding.id);
      else if (activeTab === 'history') loadInvestigationList();
    } catch (error) {
      if (launch !== pending) return;
      const timedOut = pending.controller.signal.aborted || [408, 504].includes(error.status)
        || /timed out awaiting workflow result|context deadline exceeded/i.test(error.message);
      const message = timedOut ? 'The request timed out while waiting for a result.'
        : error.status ? `Request failed (HTTP ${error.status}): ${error.message}`
          : error instanceof TypeError ? 'Could not reach the investigation API or read its response.'
            : error.message;
      status.textContent = `${message} This does not confirm the investigation stopped. Check History before retrying.`;
      if (activeTab === 'investigate') loadRecent();
      else if (activeTab === 'history') loadInvestigationList();
    } finally {
      if (launch === pending) {
        finishLaunch(pending);
        if (activeTab === 'investigate') $('#question').focus();
      }
    }
  });

  $('#filters').addEventListener('submit', (event) => { event.preventDefault(); offset = 0; loadInvestigationList(); });
  $('#clear-filters').addEventListener('click', () => {
    $('#filters').reset();
    offset = 0;
    loadInvestigationList();
  });
  $('#refresh').addEventListener('click', () => {
    filterOptionsLoaded = false;
    loadInvestigationList();
  });
  $('#previous').addEventListener('click', () => { offset = Math.max(0, offset - pageSize); loadInvestigationList(); });
  $('#next').addEventListener('click', () => { if (hasMore) { offset += pageSize; loadInvestigationList(); } });
  $('#refresh-dashboard').addEventListener('click', loadDashboard);
  $('#refresh-remediation').addEventListener('click', loadRemediationQueue);
  $('#remediation-status').addEventListener('change', () => {
    remediationReview?.abort();
    selectedProposalID = '';
    loadRemediationQueue();
  });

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

  initializeTheme();
  initialize();
})();
