export function element(tag, className = '', ...children) {
  const node = document.createElement(tag);
  node.className = className;
  node.append(...children.filter((child) => child !== null && child !== undefined));
  return node;
}

export function button(label, action, variant = '') {
  const node = element('button', `button ${variant}`, label);
  node.type = 'button';
  node.addEventListener('click', action);
  return node;
}

export function link(label, href, className = '') {
  const node = element('a', className, label);
  node.href = href;
  return node;
}

export function runLink(id) {
  return `#runs?${new URLSearchParams({ id })}`;
}

export function showMessage(node, message, isError = false) {
  if (node.textContent !== message) node.textContent = message;
  node.hidden = !message;
  node.classList.toggle('error', isError);
}

export function replaceContent(region, ...children) {
  const focused = region.contains(document.activeElement) && document.activeElement.dataset.focus;
  region.replaceChildren(...children);
  if (focused) {
    const next = [...region.querySelectorAll('[data-focus]')].find((node) => node.dataset.focus === focused);
    next?.focus({ preventScroll: true });
  }
}

const positive = new Set(['healthy', 'passed', 'running', 'enabled', 'ready']);
const negative = new Set(['unhealthy', 'failed', 'errored', 'infra_error', 'lost']);
const pending = new Set(['active', 'queued', 'assigned', 'dispatching', 'starting', 'stopping', 'pending', 'cooldown']);

export function badge(value) {
  let tone = '';
  if (positive.has(value)) tone = 'green';
  if (negative.has(value)) tone = 'red';
  if (pending.has(value)) tone = 'amber';
  const text = value.replaceAll('_', ' ');
  return element('span', `badge ${tone}`, text[0].toUpperCase() + text.slice(1));
}

const dateTime = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' });
const number = new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 });
export const date = (timestamp) => timestamp ? dateTime.format(new Date(timestamp * 1000)) : '—';
const shortCommit = (sha) => element('code', '', sha.slice(0, 12));

export function heading(title, subtitle, action) {
  return element('header', 'page-heading',
    element('div', '', element('h1', '', title), subtitle ? element('p', 'muted', subtitle) : null),
    action);
}

export function card(title, ...body) {
  return element('section', 'card', element('h2', 'card-title', title), ...body);
}

export function empty(text) {
  return element('p', 'empty', text);
}

export function facts(fields) {
  const dl = element('dl', 'facts');
  for (const [label, value] of fields) {
    if (value === undefined || value === null || value === '') continue;
    dl.append(element('div', '', element('dt', '', label), element('dd', '', String(value))));
  }
  return dl;
}

export function table(label, columns, rows) {
  const header = element('tr', '', ...columns.map((column) => {
    const th = element('th', '', column);
    th.scope = 'col';
    return th;
  }));
  const body = element('tbody', '', ...rows.map((row) => element('tr', '',
    ...row.map((value, index) => {
      const td = element('td', '', value);
      td.dataset.label = columns[index];
      return td;
    }))));
  const result = element('table', '', element('thead', '', header), body);
  result.setAttribute('aria-label', label);
  return element('div', 'table-wrap', result);
}

function runName(run) {
  const name = link(run.title || run.target, runLink(run.id), 'row-link');
  name.dataset.focus = run.id;
  return element('div', 'stack small', name, element('span', 'muted', `${run.project} / ${run.target}`));
}

export function runsTable(runs, emptyText) {
  if (!runs.length) return empty(emptyText);
  return table('Runs', ['Run', 'State', 'Branch / commit', 'Submitted', 'Client'], runs.map((run) => [
    runName(run), badge(run.state),
    element('div', 'stack small', run.branch || 'Detached', shortCommit(run.commit)),
    date(run.created_at), run.client || '—',
  ]));
}

function stat(label, value, detail, href) {
  return element('section', 'card stat',
    link(label, href, 'stat-label'), element('strong', '', String(value)), element('p', 'muted', detail));
}

export function overview(status) {
  const { runs, queue, providers } = status;
  const healthy = providers.filter((p) => p.healthy && !p.disabled).length;
  const active = runs.filter((run) => run.state === 'active').length;
  const recent = card('Recent runs', runsTable(runs.slice(0, 6), 'No runs on this hub yet.'));
  recent.firstElementChild.append(link('All runs →', '#runs', 'section-link'));
  const queued = queue.length ? table('Queue', ['Job', 'Run', 'Queued since'], queue.map((leg) => [
    leg.job, link(leg.run_id, runLink(leg.run_id), 'mono row-link'), date(leg.runnable_at),
  ])) : empty('No jobs are waiting for a provider.');
  return [
    element('div', 'stats',
      stat('Healthy, enabled providers', healthy, `${providers.length} configured or registered`, '#providers'),
      stat('Active runs', active, `Across the latest ${runs.length} runs`, '#runs'),
      stat('Queued jobs', queue.length, 'Waiting for a provider', '#queue')),
    recent, card('Scheduling queue', queued),
  ];
}

function quota(q) {
  if (!q) return element('div', 'quota muted', 'Unmetered');
  const used = q.used_min + q.reserved_min;
  const limit = q.limit_min;
  const meter = element('progress');
  meter.max = limit > 0 ? limit : 1;
  meter.value = Math.min(used, meter.max);
  meter.setAttribute('aria-label', 'Used and reserved minutes');
  if (q.overage_min > 0) meter.classList.add('overage');
  return element('div', 'quota stack',
    element('div', 'quota-summary', element('strong', '', `${number.format(q.used_min)} / ${number.format(limit)} min`),
      q.hard_stop ? badge('hard stop') : null),
    meter, element('p', 'muted', `${number.format(q.reserved_min)} min reserved`),
    q.overage_min ? element('p', 'error-text', `${number.format(q.overage_min)} min over limit`) : null,
    facts([['Period starts', date(q.period_start)], ['Period ends', date(q.period_end)],
      ['Adjusted', q.adjusted_at ? date(q.adjusted_at) : null]]));
}

export function providerCard(provider, onAction, busy) {
  const p = provider;
  const health = p.healthy ? 'healthy' : 'unhealthy';
  const state = element('div', 'badges', badge(health), badge(p.disabled ? 'disabled' : 'enabled'),
    p.power ? badge(p.power.state) : null, p.cooldown_until ? badge('cooldown') : null);

  function control(label, action, options = {}) {
    const node = button(label, () => onAction(p, action), options.variant);
    node.dataset.focus = `${p.id}/${action}`;
    node.disabled = busy || options.disabled === true;
    if (options.tip) node.title = options.tip;
    return node;
  }

  const controls = element('div', 'actions', control('Probe', 'probe'),
    control(p.disabled ? 'Enable' : 'Disable', 'disabled'));
  if (p.power) {
    controls.append(
      control('Wake', 'wake', { disabled: ['running', 'starting'].includes(p.power.state) }),
      control('Sleep', 'sleep', {
        disabled: p.live_attempts > 0 || ['stopped', 'stopping'].includes(p.power.state),
        tip: p.live_attempts > 0 ? 'Wait for active attempts to finish' : '',
      }));
  }

  const worker = p.worker;
  const power = p.power;
  return element('article', 'card provider-card',
    element('header', 'provider-title',
      element('div', '', element('h2', '', p.id), element('p', 'muted', [p.type, p.trust, p.dynamic && 'dynamic'].filter(Boolean).join(' · '))),
      state),
    facts([
      ['Platform', p.platforms?.join(', ')], ['Priority', p.priority],
      ['Live attempts', worker ? `${p.live_attempts} / ${worker.caps.slots} slots` : p.live_attempts],
      ['Intake', worker ? (worker.load.accepting ? 'Accepting' : worker.load.reason || 'Paused') : null],
      ['Worker version', worker?.version],
      ['Worker last seen', worker ? date(worker.last_seen_at) : null],
      ['CPU load', worker ? `${number.format(worker.load.cpu * 100)}%` : null],
      ['Free memory', worker ? `${number.format(worker.load.mem_free_mb)} MB` : null],
      ['Free disk', worker ? `${number.format(worker.load.disk_free_mb)} MB` : null],
      ['Docker', worker ? (worker.caps.docker_only ? 'Required' : worker.caps.docker ? 'Available' : 'Unavailable') : null],
      ['Tags', worker?.caps.tags?.join(', ')],
      ['Last probe', date(p.last_probe_at)],
      ['Last healthy', p.last_ok_at ? date(p.last_ok_at) : null],
      ['Cooldown until', p.cooldown_until ? date(p.cooldown_until) : null],
      ['Cooldown class', p.cooldown_class],
      ['Consecutive failures', p.consecutive_failures],
      ['Power driver', power ? [power.driver, power.mode].filter(Boolean).join(' · ') : null],
      ['Idle timeout', power ? `${power.idle_timeout_s} s` : null],
      ['Idle since', power?.idle_since ? date(power.idle_since) : null],
      ['Wake started', power?.wake_started_at ? date(power.wake_started_at) : null],
      ['Wake penalty', power?.wake_penalty],
    ]),
    quota(p.quota),
    ...[p.last_error, power?.last_error].filter(Boolean).map((error) => element('p', 'error', error)),
    p.detail?.length ? element('ul', 'probe-detail muted', ...p.detail.map((line) => element('li', '', line))) : null,
    controls);
}

function attemptLink(value) {
  // Vendor-provided URLs are untrusted. Only allow an absolute web URL.
  try {
    const url = new URL(value);
    if (url.protocol !== 'https:' && url.protocol !== 'http:') return null;
    const anchor = link('Open provider run ↗', url.href, 'row-link');
    anchor.target = '_blank';
    anchor.rel = 'noopener noreferrer';
    return anchor;
  } catch {
    return null;
  }
}

export function attemptsTable(attempts) {
  if (!attempts.length) return empty('No attempts for this job.');
  return table('Attempts', ['Attempt', 'Provider', 'State', 'Timing', 'Billed'], attempts.map((a) => [
    element('div', 'stack small', element('strong', '', `#${a.seq}`), element('code', '', a.id)),
    element('div', 'stack small', a.provider, element('span', 'muted', a.platform),
      a.external_url ? attemptLink(a.external_url) : null),
    element('div', 'stack small', badge(a.state),
      a.exit_code !== undefined ? `Exit ${a.exit_code}` : null,
      a.err_class || null, a.err_msg ? element('span', 'error-text', a.err_msg) : null,
      a.cancel_requested_at && !a.finished_at ? 'Cancellation requested' : null),
    element('div', 'stack small', date(a.started_at || a.created_at),
      a.finished_at ? element('span', 'muted', `Ended ${date(a.finished_at)}`) : null),
    a.billed_min ? `${a.billed_estimated ? '~' : ''}${number.format(a.billed_min)} min` : '—',
  ]));
}
