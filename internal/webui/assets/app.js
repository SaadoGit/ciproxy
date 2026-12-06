import { providerPath, request, runPath } from './api.js';
import { createOutput } from './output.js';
import {
  attemptsTable, badge, button, card, date, element, empty, facts, heading, providerOnboarding,
  link, overview, providerCard, replaceContent, runLink, runsTable, showMessage,
} from './views.js';

const $ = (id) => document.getElementById(id);
const tokenKey = 'ciproxy.client-token';
let token = sessionStorage.getItem(tokenKey) || '';
let closePage = () => {};
let session = new AbortController();

// Same theme for sign-in and the dashboard. Follow the OS until the operator
// chooses a theme.
const systemTheme = matchMedia('(prefers-color-scheme: dark)');
function setTheme(theme) {
  document.documentElement.dataset.theme = theme;
  $('theme').textContent = theme === 'dark' ? 'Light mode' : 'Dark mode';
}
setTheme(sessionStorage.getItem('ciproxy.theme') || (systemTheme.matches ? 'dark' : 'light'));
systemTheme.addEventListener('change', ({ matches }) => {
  if (!sessionStorage.getItem('ciproxy.theme')) setTheme(matches ? 'dark' : 'light');
});
$('theme').addEventListener('click', () => {
  const next = document.documentElement.dataset.theme === 'dark' ? 'light' : 'dark';
  sessionStorage.setItem('ciproxy.theme', next);
  setTheme(next);
});

function connection(text, isError = false) {
  const label = $('connection');
  if (label.textContent === text && !label.hidden) return;
  showMessage(label, text, isError);
}

function showLogin(message = '') {
  session.abort();
  closePage();
  $('view').replaceChildren();
  $('confirm').close();
  token = '';
  sessionStorage.removeItem(tokenKey);
  $('dashboard').hidden = true;
  $('sign-out').hidden = true;
  $('connection').hidden = true;
  $('sign-in').hidden = false;
  $('token').value = '';
  showMessage($('login-error'), message, true);
}

async function api(path, options = {}) {
  const authenticated = session;
  try {
    return await request(token, path, options);
  } catch (error) {
    if (error.status === 401 && !authenticated.signal.aborted && !options.signal?.aborted) {
      showLogin('The hub rejected the client token. Sign in to continue.');
      $('token').focus();
    }
    throw error;
  }
}

function route() {
  const [name, query] = location.hash.slice(1).split('?', 2);
  const page = name === 'runs' || name === 'providers' ? name : 'overview';
  return { page, id: page === 'runs' ? new URLSearchParams(query).get('id') : null, queue: name === 'queue' };
}

function openPage() {
  if (!token) return;
  closePage();
  $('confirm').close();
  showMessage($('action-status'), '');
  const { page, id, queue } = route();
  for (const item of document.querySelectorAll('[data-page]')) {
    if (item.dataset.page === page) item.setAttribute('aria-current', 'page');
    else item.removeAttribute('aria-current');
  }
  const controller = new AbortController();
  const { signal } = controller;
  const view = id ? runDetail(id, signal) : statusPage(page, queue, signal);
  $('view').replaceChildren(view.node);
  closePage = () => {
    controller.abort();
    view.stop?.();
  };
  view.refresh();
}

function showDashboard() {
  session = new AbortController();
  $('sign-in').hidden = true;
  $('dashboard').hidden = false;
  $('sign-out').hidden = false;
  connection('Connecting…');
  openPage();
}

$('login').addEventListener('submit', async (event) => {
  event.preventDefault();
  const submit = event.submitter;
  const candidate = $('token').value.trim();
  if (!candidate) return;
  submit.disabled = true;
  showMessage($('login-error'), '');
  try {
    await request(candidate, '/v1/status', { signal: AbortSignal.timeout(10000) });
    token = candidate;
    sessionStorage.setItem(tokenKey, candidate);
    $('token').value = '';
    showDashboard();
  } catch (error) {
    showMessage($('login-error'), error.status === 401 ? 'The client token was rejected.' : error.message, true);
  } finally {
    submit.disabled = false;
  }
});
$('sign-out').addEventListener('click', () => {
  showLogin();
  $('token').focus();
});
window.addEventListener('hashchange', openPage);

function polling(signal, path, interval, render, onError) {
  let timer;
  let pending = false;
  let rerun = false;
  async function refresh() {
    clearTimeout(timer);
    if (signal.aborted) return;
    if (pending) {
      rerun = true;
      return;
    }
    pending = true;
    try {
      const response = await api(path, { signal: AbortSignal.any([signal, AbortSignal.timeout(10000)]) });
      const data = await response.json();
      if (!signal.aborted) {
        connection('Hub connected');
        render(data);
      }
    } catch (error) {
      if (!signal.aborted) {
        connection(error.status ? 'Hub responded' : 'Hub unreachable', !error.status);
        onError(error);
      }
    } finally {
      pending = false;
      if (!signal.aborted) timer = setTimeout(refresh, rerun ? 0 : interval);
      rerun = false;
    }
  }
  signal.addEventListener('abort', () => clearTimeout(timer), { once: true });
  return refresh;
}

function alertRegion() {
  const feedback = element('p', 'notice');
  feedback.setAttribute('role', 'alert');
  feedback.hidden = true;
  return feedback;
}

function confirmAction(title, message, label, action) {
  const dialog = $('confirm');
  $('confirm-title').textContent = title;
  $('confirm-message').textContent = message;
  $('confirm-action').textContent = label;
  dialog.returnValue = 'dismiss';
  dialog.onclose = () => {
    if (dialog.returnValue === 'confirm') action();
  };
  dialog.showModal();
}

async function mutate(path, body, signal, success, refresh, method = 'POST') {
  const status = $('action-status');
  showMessage(status, 'Sending request…');
  try {
    await api(path, { method, body, signal });
    if (!signal.aborted) showMessage(status, success);
  } catch (error) {
    if (!signal.aborted) {
      const message = method === 'DELETE' && error.status === 400 && error.message.startsWith('static provider')
        ? 'Static providers are managed in config.yaml. Remove the entry there and restart the hub.'
        : error.message;
      showMessage(status, message, true);
    }
  } finally {
    if (!signal.aborted) refresh();
  }
}

const isRunID = (id) => /^[0-7][0-9a-hjkmnp-tv-z]{25}$/.test(id);

function statusPage(page, jumpToQueue, signal) {
  const body = element('div', 'stack page-stack', empty('Loading hub status…'));
  const feedback = alertRegion();
  const labels = {
    overview: ['Overview', 'Hub status, run activity, and the scheduling queue.'],
    runs: ['Runs', 'Browse the latest 50 submissions or open a run by ID.'],
    providers: ['Providers', 'Worker and hosted CI health, capacity, and routing.'],
  };
  const onboarding = page === 'providers' ? providerOnboarding(api, signal, () => refresh()) : null;
  const add = onboarding ? button('Add provider', onboarding.open, 'primary') : null;
  const node = element('div', '', heading(...labels[page], add), feedback);
  let status;
  let rendered;
  let actionPending = false;
  let filter = '';

  function render() {
    if (!status) return;
    if (page === 'overview') {
      const sections = overview(status);
      sections.at(-1).id = 'queue';
      replaceContent(body, ...sections);
      if (jumpToQueue) {
        jumpToQueue = false;
        sections.at(-1).scrollIntoView();
      }
    } else if (page === 'runs') {
      const matches = status.runs.filter((r) => [r.id, r.title, r.project, r.target, r.branch, r.client, r.state]
        .some((value) => value?.toLowerCase().includes(filter)));
      replaceContent(body, card('Recent runs', runsTable(matches, filter ? 'No matching runs.' : 'No runs on this hub yet.')));
    } else {
      replaceContent(body, status.providers.length
        ? element('div', 'provider-grid', ...status.providers.map((p) => providerCard(p, providerAction, actionPending)))
        : card('Provider fleet', empty('No providers are configured or registered.')));
    }
  }

  function providerAction(p, action) {
    if (actionPending) return;
    let endpoint = action;
    let body;
    const toggle = p.disabled ? 'Enable' : 'Disable';
    let success = `Probe finished for ${p.id}.`;
    if (action === 'disabled') {
      body = { disabled: !p.disabled };
      success = `${p.id} ${p.disabled ? 'enabled' : 'disabled'}.`;
    } else if (action === 'wake' || action === 'sleep') {
      endpoint = 'power';
      body = { action };
      success = `${action === 'wake' ? 'Wake' : 'Sleep'} requested for ${p.id}.`;
    }
    const send = async () => {
      if (actionPending || signal.aborted) return;
      actionPending = true;
      render();
      const path = providerPath(p.id);
      if (action === 'remove') await mutate(path, undefined, signal, `${p.id} removed.`, refresh, 'DELETE');
      else await mutate(`${path}/${endpoint}`, body, signal, success, refresh);
      actionPending = false;
      if (!signal.aborted) render();
    };
    if (action === 'remove') {
      confirmAction(`Remove ${p.id}?`, 'The hub will revoke this worker’s token and remove it from routing.', 'Remove', send);
    } else if (action === 'disabled' && !p.disabled) {
      confirmAction(`Disable ${p.id}?`, 'The hub will stop routing new jobs to this provider. Active jobs can finish.', toggle, send);
    } else if (action === 'sleep') {
      confirmAction(`Sleep ${p.id}?`, 'The hub will ask the power controller to stop this worker.', 'Sleep', send);
    } else {
      void send();
    }
  }

  if (page === 'runs') {
    const field = element('input');
    field.id = 'run-search';
    field.type = 'search';
    field.placeholder = 'Title, project, branch, or run ID';
    field.addEventListener('input', () => {
      filter = field.value.trim().toLowerCase();
      field.setCustomValidity('');
      render();
    });
    const label = element('label', '', 'Find a run');
    label.htmlFor = field.id;
    const submit = element('button', 'button', 'Open run ID');
    const form = element('form', 'search-form', label, element('div', 'actions', field, submit));
    form.addEventListener('submit', (event) => {
      event.preventDefault();
      if (isRunID(filter)) {
        location.hash = runLink(filter);
      } else {
        field.setCustomValidity('Enter a complete 26-character run ID to open it directly.');
        field.reportValidity();
      }
    });
    node.append(form);
  }
  node.append(body);
  if (onboarding) node.append(onboarding.dialog);

  const refresh = polling(signal, '/v1/status', 5000, (data) => {
    status = data;
    onboarding?.update(data.providers);
    showMessage(feedback, '');
    const relevant = page === 'providers' ? data.providers : page === 'runs' ? data.runs : data;
    const next = JSON.stringify(relevant);
    if (next !== rendered) {
      rendered = next;
      render();
    }
  }, (error) => showMessage(feedback, error.message, true));
  return { node, refresh };
}

function runDetail(id, signal) {
  const back = link('← All runs', '#runs', 'back-link');
  const feedback = alertRegion();
  const summary = element('div', 'run-summary', heading('Run details', id));
  const jobs = element('div', 'job-list');
  const attempts = element('div');
  const output = createOutput(api);
  const sections = element('div', 'stack page-stack', card('Jobs', jobs), attempts, output.node);
  sections.hidden = true;
  const node = element('div', '', back, summary, feedback, sections);

  let run;
  let selectedJob;
  let rendered;
  let cancelPending = false;

  function render() {
    const cancel = run.state === 'active' ? button('Cancel run', () => {
      confirmAction('Cancel this run?', 'The hub will cancel the run and ask active attempts to stop.', 'Cancel run', async () => {
        if (signal.aborted) return;
        cancelPending = true;
        render();
        await mutate(`${runPath(id)}/cancel`, undefined, signal, 'Cancellation requested.', refresh);
        cancelPending = false;
        if (!signal.aborted) render();
      });
    }, 'danger') : null;
    if (cancel) {
      cancel.disabled = cancelPending;
      cancel.dataset.focus = 'cancel';
    }
    const meta = card('Run summary',
      element('div', 'badges', badge(run.state), run.source_state !== 'ready' ? badge(run.source_state) : null),
      run.description ? element('p', 'description', run.description) : null,
      facts([['Run ID', run.id], ['Project', run.project], ['Target', run.target], ['Branch', run.branch || 'Detached'],
        ['Commit', run.commit], ['Client', run.client], ['Submitted', date(run.created_at)],
        ['Finished', run.finished_at ? date(run.finished_at) : null], ['Cancel reason', run.cancel_reason]]),
      run.superseded_by ? link('Open superseding run →', runLink(run.superseded_by), 'row-link') : null,
      run.error ? element('p', 'error', run.error) : null);
    replaceContent(summary, heading(run.title || run.target, `${run.project} / ${run.target}`, cancel), meta);

    const legs = run.legs || [];
    sections.hidden = false;
    const leg = legs.find((job) => job.job === selectedJob) || legs[0];
    if (!leg) {
      jobs.replaceChildren(empty(run.state === 'active' ? 'Waiting for the hub to prepare the jobs.' : 'No jobs were created.'));
      attempts.hidden = true;
      output.node.hidden = true;
      output.stop();
      return;
    }
    selectedJob = leg.job;
    const choices = legs.map((job) => {
      const control = button(job.job, () => {
        selectedJob = job.job;
        render();
      }, 'job');
      control.append(badge(job.state));
      control.setAttribute('aria-pressed', String(job.job === selectedJob));
      control.dataset.focus = job.job;
      return control;
    });
    replaceContent(jobs, ...choices);
    attempts.hidden = false;
    const detail = facts([['Job', leg.job], ['After', leg.after?.join(', ')], ['Reason', leg.reason],
      ['Exit code', leg.exit_code], ['Result attempt', leg.result_attempt_id],
      ['Runnable since', leg.runnable_at ? date(leg.runnable_at) : null],
      ['Finished', leg.finished_at ? date(leg.finished_at) : null]]);
    attempts.replaceChildren(card('Attempts', detail, attemptsTable(leg.attempts || [])));
    output.node.hidden = false;
    output.update(id, leg);
  }

  if (!isRunID(id)) {
    showMessage(feedback, 'Enter a valid run ID from the Runs page.', true);
    return { node, refresh() {} };
  }

  const refresh = polling(signal, runPath(id), 2000, (data) => {
    showMessage(feedback, '');
    run = data;
    const next = JSON.stringify(data);
    if (next !== rendered) {
      rendered = next;
      render();
    }
  }, (error) => {
    showMessage(feedback, error.status === 404 ? 'This run was not found. It may be outside the hub retention period.' : error.message, true);
    if (error.status === 404) {
      rendered = undefined;
      sections.hidden = true;
      output.stop();
      summary.replaceChildren(heading('Run details', id));
    }
  });
  return { node, refresh, stop: () => output.stop() };
}

if (token) showDashboard();
