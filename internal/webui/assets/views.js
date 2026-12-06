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
  if (p.dynamic) controls.append(control('Remove', 'remove', { variant: 'danger' }));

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


const providerDocs = 'https://github.com/SaadoGit/ciproxy/blob/main/docs/';
const providerID = { required: true, pattern: '[a-z0-9\\-]+' };

function field(label, name, options = {}) {
  const { choices, ...attributes } = options;
  const input = choices
    ? element('select', '', ...choices.map(([value, text]) => {
      const option = element('option', '', text);
      option.value = value;
      return option;
    }))
    : element('input');
  Object.assign(input, { name, ...attributes });
  if (!choices && input.type === 'text') {
    input.autocomplete = 'off';
    input.spellcheck = false;
  }
  return element('label', input.type === 'checkbox' ? 'wizard-check' : 'wizard-field',
    element('span', '', label), input);
}

function copyBlock(label, code, className = '') {
  const value = element('pre', `wizard-code mono ${className}`, code);
  value.tabIndex = 0;
  value.setAttribute('aria-label', label);
  const feedback = element('span', 'muted');
  feedback.setAttribute('role', 'status');
  const copy = button(`Copy ${label}`, async () => {
    try {
      await navigator.clipboard.writeText(value.textContent);
    } catch {
      const selection = window.getSelection();
      if (!value.isConnected || !selection) return;
      selection.selectAllChildren(value);
      if (!document.execCommand('copy')) {
        feedback.textContent = 'Selected. Use your keyboard’s copy shortcut.';
        return;
      }
      selection.removeAllRanges();
    }
    feedback.textContent = 'Copied';
  });
  return { value, copy, node: element('div', 'stack', value, element('div', 'actions wizard-copy', copy, feedback)) };
}

const osOptions = [['darwin', 'macOS'], ['linux', 'Linux'], ['windows', 'Windows']];
const archOptions = [['arm64', 'ARM64'], ['amd64', 'x86-64 (AMD64)']];

function setupScript(id, hub, os, arch) {
  const download = `${hub}/v1/worker-binary/${os}/${arch}`;
  const config = `worker:
  id: ${id}
  hub: ${JSON.stringify(hub)}
  token: file:secrets/worker.token
  slots: 1`;

  if (os === 'windows') return `& {
  $ErrorActionPreference = 'Stop'
  $ProgressPreference = 'SilentlyContinue'
  $secureToken = Read-Host 'Paste the worker token' -AsSecureString
  $pointer = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($secureToken)
  try {
    $workerToken = [Runtime.InteropServices.Marshal]::PtrToStringBSTR($pointer)
  } finally {
    [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($pointer)
    $secureToken.Dispose()
  }
  if ($workerToken -cnotmatch '\\Acpw_[0-9a-f]{64}\\z') { throw 'Invalid worker token.' }

  $workerHome = Join-Path $HOME '.ciproxy-worker-${id}'
  New-Item -ItemType Directory -Path $workerHome | Out-Null
  $owner = [Security.Principal.WindowsIdentity]::GetCurrent().User
  $acl = Get-Acl -LiteralPath $workerHome
  $acl.SetAccessRuleProtection($true, $false)
  $rule = [Security.AccessControl.FileSystemAccessRule]::new(
    $owner, 'FullControl', 'ContainerInherit,ObjectInherit', 'None', 'Allow')
  $acl.SetAccessRule($rule)
  Set-Acl -LiteralPath $workerHome -AclObject $acl

  $binary = Join-Path $workerHome 'ciproxy.exe'
  Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 \`
    -Uri '${download}' -Headers @{Authorization = "Bearer $workerToken"} -OutFile $binary
  $secrets = New-Item -ItemType Directory -Path (Join-Path $workerHome 'secrets')
  [IO.File]::WriteAllText((Join-Path $secrets.FullName 'worker.token'), $workerToken)
  Remove-Variable workerToken
  [IO.File]::WriteAllText((Join-Path $workerHome 'config.yaml'), @'
${config}
'@)
  $previousHome = $env:CIPROXY_HOME
  try {
    $env:CIPROXY_HOME = $workerHome
    & $binary worker
  } finally {
    $env:CIPROXY_HOME = $previousHome
  }
}`;

  return `(
  set -eu
  set +x
  umask 077
  tty_state=$(stty -g </dev/tty)
  trap 'stty "$tty_state" </dev/tty' EXIT
  trap 'exit 1' HUP INT TERM
  stty -echo </dev/tty
  printf 'Paste the worker token: ' >/dev/tty
  IFS= read -r worker_token </dev/tty
  stty "$tty_state" </dev/tty
  trap - EXIT HUP INT TERM
  printf '\\n' >/dev/tty
  case "$worker_token" in
    cpw_*) token_hex=\${worker_token#cpw_} ;;
    *) printf 'Invalid worker token.\\n' >&2; exit 1 ;;
  esac
  case "$token_hex" in
    *[!0-9a-f]*) printf 'Invalid worker token.\\n' >&2; exit 1 ;;
  esac
  [ "\${#token_hex}" -eq 64 ] || { printf 'Invalid worker token.\\n' >&2; exit 1; }

  worker_home="$HOME/.ciproxy-worker-${id}"
  mkdir "$worker_home"
  mkdir "$worker_home/secrets"
  if ! download_code=$(printf 'Authorization: Bearer %s\\n' "$worker_token" |
    curl -q -fsS -H @- -w '%{http_code}' -o "$worker_home/ciproxy" '${download}') ||
    [ "$download_code" != 200 ]; then
    rm -f "$worker_home/ciproxy"
    rmdir "$worker_home/secrets" "$worker_home"
    printf 'Download failed. Check the hub URL and the staged worker binary.\\n' >&2
    exit 1
  fi
  chmod 700 "$worker_home/ciproxy"
  printf '%s\\n' "$worker_token" >"$worker_home/secrets/worker.token"
  unset worker_token token_hex
  cat >"$worker_home/config.yaml" <<'CIPROXY_CONFIG'
${config}
CIPROXY_CONFIG
  exec env CIPROXY_HOME="$worker_home" "$worker_home/ciproxy" worker
)`;
}

function workerSetup(id, token, managed) {
  const tokenBlock = copyBlock('worker token', token, 'worker-token');
  token = '';
  const setup = copyBlock('setup command', '');
  const warning = element('p', 'wizard-warning');
  const connection = element('p', 'notice worker-connection', `Waiting for ${id}…`);
  connection.setAttribute('role', 'status');
  const url = field('Hub URL', 'hub', { type: 'url', value: location.origin });
  const arch = field('Architecture', 'arch', { choices: archOptions });
  const tabs = element('fieldset', 'wizard-tabs',
    element('legend', '', 'Operating system'),
    ...osOptions.map(([value, label], index) => element('label', '',
      Object.assign(element('input'), { name: 'worker-os', type: 'radio', value, checked: index === 0 }),
      element('span', '', label))));
  function render() {
    let hub;
    try {
      const parsed = new URL(url.lastElementChild.value);
      if (!['http:', 'https:'].includes(parsed.protocol) || parsed.username || parsed.password ||
        parsed.pathname !== '/' || parsed.search || parsed.hash) throw new Error();
      hub = parsed.origin;
      showMessage(warning, /^(?:localhost\.?$|127\.|\[::1\]$)/.test(parsed.hostname)
        ? 'This address only works on the hub machine. Enter an address the worker can reach.' : '');
    } catch {
      showMessage(warning, 'Enter an HTTP or HTTPS hub origin, including the port if needed.');
    }
    const os = tabs.querySelector('input:checked').value;
    setup.value.textContent = hub ? setupScript(id, hub, os, arch.lastElementChild.value) : '';
    setup.node.hidden = !hub;
  }
  url.addEventListener('input', render);
  tabs.addEventListener('change', () => {
    arch.lastElementChild.value = tabs.querySelector('input:checked').value === 'darwin' ? 'arm64' : 'amd64';
    render();
  });
  arch.addEventListener('change', render);
  render();
  return element('div', 'stack wizard-setup',
    element('p', 'wizard-warning', 'This worker token is shown only once. Copy it before closing.'),
    tokenBlock.node,
    element('p', 'muted', managed
      ? 'Run the setup on the existing VM. The hub handles when to start and stop it.'
      : 'Run the setup as the worker account on the new machine. Paste the token when prompted.'),
    element('div', 'wizard-grid', url, arch), warning, tabs, setup.node,
    element('p', 'muted', 'For a background installation, see ', link('service setup', `${providerDocs}service/README.md`), '.'),
    connection);
}

function runtimeFields(cloud) {
  return element('div', 'wizard-grid',
    field('Provider ID', 'id', { ...providerID, placeholder: cloud ? 'vm-2' : 'mac-2' }),
    field('Trust', 'trust', { choices: [['private-vm', 'Private VM'], ['local', 'Local']] }),
    field('Priority', 'priority', {
      type: 'number', value: 90, step: 1, required: true,
      title: 'Higher numbers are tried first. Zero uses the hub default of 90.',
    }));
}

function powerFields() {
  const driver = field('Cloud driver', 'driver', { choices: [['hetzner', 'Hetzner'], ['oci', 'Oracle Cloud (OCI)']] });
  const mode = field('Power mode', 'mode', { choices: [['stop', 'Stop and start an existing VM'], ['ephemeral', 'Create and delete VMs on demand']] });
  const fields = element('div', 'stack');
  const saved = new Map();
  const numberField = (label, key, placeholder, step = 1) => field(label, key, { type: 'number', placeholder, step });
  const ref = (label, key, placeholder) => field(label, key, {
    required: true, placeholder, pattern: '(?:env:[A-Za-z_][A-Za-z0-9_]*|file:.+)',
    title: 'Use env:NAME or file:PATH on the hub.',
  });
  const grid = (...children) => element('div', 'wizard-grid', ...children);

  function render() {
    const ephemeral = mode.lastElementChild.value === 'ephemeral';
    const hetzner = driver.lastElementChild.value === 'hetzner';
    const common = [
      field('Idle timeout', 'idle_timeout', { placeholder: '15m' }),
      field('Wake timeout', 'wake_timeout', { placeholder: ephemeral ? '5m' : '3m' }),
      numberField('Wake priority penalty', 'wake_penalty', '0'),
      field('Platforms (comma-separated)', 'platforms', { placeholder: 'linux/arm64' }),
      field('Tags (comma-separated)', 'tags', { placeholder: 'docker' }),
    ];
    const ociAuth = [
      field('OCI CLI authentication', 'auth', { choices: [['config', 'CLI config'], ['instance_principal', 'Instance principal']] }),
      field('OCI CLI profile', 'profile'),
      field('OCI CLI config file path', 'config_file'),
    ];
    fields.replaceChildren(...[
      element('p', 'muted', hetzner
        ? 'Keep the API token on the hub. Enter an env: or file: reference here.'
        : 'Set up the OCI CLI and its credentials on the hub. An instance principal can be used on an OCI hub.'),
      hetzner ? grid(ref('API token reference', 'api_token', 'env:HETZNER_API_TOKEN'),
        ...(ephemeral ? [
          field('Server type', 'server_type', { placeholder: 'cax21', required: true }),
          field('Location', 'location', { placeholder: 'fsn1', required: true }),
          field('Image', 'image', { placeholder: 'ubuntu-24.04' }),
          field('SSH keys (comma-separated)', 'ssh_keys'),
        ] : [field('Server ID', 'server_id', { placeholder: '123456', required: true })]))
        : grid(...ociAuth, ...(ephemeral ? [
          field('Compartment ID', 'compartment_id', { required: true }),
          field('Availability domain', 'availability_domain', { required: true }),
          field('Subnet ID', 'subnet_id', { required: true }),
          field('Image ID', 'image_id', { required: true }),
          field('Shape', 'shape', { placeholder: 'VM.Standard.A1.Flex', required: true }),
          numberField('OCPUs', 'ocpus', '4', 'any'),
          numberField('Memory (GB)', 'memory_gb', '24', 'any'),
          numberField('Boot volume (GB)', 'boot_volume_gb', '50'),
        ] : [field('Instance ID', 'instance_id', { required: true })])),
      ephemeral ? grid(
        ref('Tailscale auth key reference', 'tailscale_auth_key', 'env:TAILSCALE_AUTH_KEY'),
        field('Worker-facing hub URL', 'hub_url', {
          type: 'url', placeholder: 'https://hub.example.internal',
          title: 'Use a URL the VM can reach. An empty field uses client.hub from the hub config.',
        }),
      ) : null,
      ephemeral ? element('p', 'muted', 'Use a reusable, ephemeral Tailscale key. These workers run container jobs. Set Platforms below so the hub can route jobs before the first worker sync.') : null,
      hetzner && !ephemeral ? element('p', 'wizard-warning', 'Hetzner bills for stopped VMs.') : null,
      element('details', 'wizard-options', element('summary', '', 'Advanced options'),
        grid(...common, ...(hetzner ? [field('Hetzner API URL override', 'api_url', { type: 'url' })] : []), ...(ephemeral ? [
          field('Maximum uptime', 'max_uptime', { placeholder: '2h' }),
          field('Backup hub URL', 'backup_hub_url', { type: 'url' }),
          field('Worker binary URL override', 'worker_binary_url', { type: 'url' }),
          numberField('Worker slots', 'worker_slots', '2'),
          numberField('Worker work directory limit (GiB)', 'worker_max_work_gb', '0'),
          numberField('Worker free disk floor (GiB)', 'worker_min_free_disk_gb', '0'),
        ] : [
          field('Advertise Docker before first sync', 'docker', { type: 'checkbox' }),
          field('Route only container jobs', 'docker_only', { type: 'checkbox' }),
        ]))),
    ].filter(Boolean));
    for (const input of fields.querySelectorAll('input, select')) {
      if (!saved.has(input.name)) continue;
      if (input.type === 'checkbox') input.checked = saved.get(input.name);
      else input.value = saved.get(input.name);
    }
  }
  // Keep edits when switching driver or mode, but send only the fields shown.
  fields.addEventListener('change', ({ target }) => {
    saved.set(target.name, target.type === 'checkbox' ? target.checked : target.value);
  });
  driver.addEventListener('change', render);
  mode.addEventListener('change', render);
  render();

  const node = element('div', 'stack', grid(driver, mode), fields);
  function power() {
    const values = {};
    for (const input of node.querySelectorAll('input, select')) {
      const value = input.value.trim();
      if (!value) continue;
      if (input.type === 'checkbox') values[input.name] = input.checked;
      else if (input.type === 'number') values[input.name] = input.valueAsNumber;
      else if (['platforms', 'tags', 'ssh_keys'].includes(input.name)) {
        values[input.name] = value.split(',').map((item) => item.trim()).filter(Boolean);
      } else values[input.name] = value;
    }
    return values;
  }
  return { node, power };
}


const hostedProviders = [
  ['github-actions', 'GitHub Actions'],
  ['xcode-cloud', 'Xcode Cloud'],
  ['codemagic', 'Codemagic'],
];

function hostedSetup(form) {
  const { type, id, project, repo, branch, platform, runner, job, workflow, equivalent, app, revision } =
    Object.fromEntries(new FormData(form));
  const yaml = JSON.stringify; // JSON strings are also safely quoted YAML scalars.
  const base = `providers:
  - id: ${yaml(id)}
    type: ${type}`;
  const repoTip = 'Follow the provider guide before enabling ephemeral refs, and exclude _ciproxy/** from push triggers.';
  if (type === 'github-actions') return {
    yaml: `${base}
    token: env:GITHUB_DISPATCH_TOKEN
    projects:
      ${yaml(project)}:
        repo: ${yaml(repo)}
        workflow: ciproxy.yml
        default_branch: ${yaml(branch)}
    runners:
      ${yaml(platform)}: ${yaml(runner)}`,
    steps: [
      'Make GITHUB_DISPATCH_TOKEN available to the hub and add any job secrets to the repository’s secrets.',
      'Run the command from the initialized project repository. Commit and push .github/workflows/ciproxy.yml to the default branch.',
      repoTip,
    ],
    command: `ciproxy init --stub github-actions --install source@${revision || 'REV'}`,
  };
  if (type === 'xcode-cloud') return {
    yaml: `${base}
    key_id: env:ASC_KEY_ID
    issuer_id: env:ASC_ISSUER_ID
    private_key: file:keys/asc.p8
    workflows:
      ${yaml(`${project}/${job}`)}:
        id: ${yaml(workflow)}
        equivalent: ${Boolean(equivalent)}`,
    steps: [
      'Expose the App Store Connect team key ID and issuer ID to the hub. Put the .p8 key in keys/asc.p8 with mode 0600.',
      'Connect the repository and create the mapped workflow in Xcode Cloud. Configure job secrets in App Store Connect.',
      'Set remote.url, remote.token and ephemeral_refs: true under this project in the hub config. Exclude _ciproxy/** from Xcode Cloud start conditions or use a dedicated CI mirror.',
    ],
  };
  return {
    yaml: `${base}
    token: env:CODEMAGIC_TOKEN
    projects:
      ${yaml(project)}:
        app_id: ${yaml(app)}
        workflows:
          ${yaml(platform)}: ${yaml(workflow)}`,
    steps: [
      'Connect the repository in Codemagic. Make CODEMAGIC_TOKEN available to the hub and add job secrets as encrypted variables on the app.',
      'Run the command from the initialized project repository. Commit and push codemagic.yaml to every branch the hub builds. Check that the workflow ID matches a generated workflow.',
      repoTip,
    ],
    command: `ciproxy init --stub codemagic --install source@${revision || 'REV'}`,
  };
}

function hostedForm() {
  const feedback = element('div', 'stack wizard-result');
  const typeField = field('Hosted provider', 'type', { choices: hostedProviders });
  const type = typeField.lastElementChild;
  const fields = element('div', 'wizard-grid');
  const form = element('form', 'stack wizard-form',
    element('p', 'muted', 'Add the provider to config.yaml and restart the hub. This guide prepares the configuration.'),
    typeField, fields, element('div', 'actions', Object.assign(element('button', 'button primary', 'Generate setup'), { type: 'submit' })),
    feedback);
  const platformChoices = [['linux/amd64', 'Linux x86-64'], ['macos/arm64', 'macOS ARM64']];
  function render() {
    const github = type.value === 'github-actions';
    const xcode = type.value === 'xcode-cloud';
    fields.replaceChildren(...[
      field('Provider ID', 'id', { ...providerID, value: github ? 'gha' : xcode ? 'xcc' : 'cm' }),
      field('Manifest project', 'project', { ...providerID, placeholder: 'example-app' }),
      ...(github ? [
        field('GitHub repository', 'repo', { required: true, placeholder: 'example-org/example-app', pattern: '[^\\/\\s]+/[^\\/\\s]+' }),
        field('Default branch', 'branch', { required: true, value: 'main' }),
        field('Platform', 'platform', { choices: [...platformChoices, ['windows/amd64', 'Windows x86-64'], ['linux/arm64', 'Linux ARM64'], ['macos/amd64', 'macOS x86-64'], ['windows/arm64', 'Windows ARM64']] }),
        field('Runner label', 'runner', { required: true, placeholder: 'ubuntu-24.04' }),
      ] : xcode ? [
        field('Manifest job', 'job', { required: true, placeholder: 'ios', pattern: '[^\\/\\s]+' }),
        field('Xcode Cloud workflow ID', 'workflow', { required: true, placeholder: 'example-workflow-id' }),
        field('Workflow verifies the same job (equivalent)', 'equivalent', { type: 'checkbox' }),
      ] : [
        field('Codemagic app ID', 'app', { required: true, placeholder: 'example-app-id' }),
        field('Platform', 'platform', { choices: platformChoices }),
        field('Workflow ID', 'workflow', { required: true, placeholder: 'ciproxy-linux' }),
      ]),
      xcode ? null : field('ciproxy source revision (tag or SHA)', 'revision',
        { placeholder: 'REV', pattern: '[A-Za-z0-9_][A-Za-z0-9_.\\/\\-]*' }),
    ].filter(Boolean));
    feedback.replaceChildren(link('Open provider guide', `${providerDocs}providers/${type.value}.md`));
  }
  type.addEventListener('change', render);
  form.addEventListener('submit', (event) => {
    event.preventDefault();
    const setup = hostedSetup(form);
    feedback.replaceChildren(...[
      element('h3', '', 'Hub configuration'),
      element('p', 'muted', 'Add this to config.yaml. If providers already exist, append the entry to that list. Restart the hub after saving.'),
      copyBlock('YAML', setup.yaml).node,
      setup.command ? element('h3', '', 'Repository command') : null,
      setup.command ? element('p', 'muted', 'Use a published ciproxy tag or full commit SHA in place of REV.') : null,
      setup.command ? copyBlock('command', setup.command).node : null,
      element('ol', '', ...setup.steps.map((step) => element('li', '', step))),
      link('Open provider guide', `${providerDocs}providers/${type.value}.md`),
    ].filter(Boolean));
    feedback.querySelector('pre').focus();
  });
  render();
  return form;
}

export function providerOnboarding(api, signal, refresh) {
  const title = element('h2', '', 'Add provider');
  title.id = 'onboarding-title';
  title.tabIndex = -1;
  const content = element('div', 'stack wizard-content');
  const dialog = element('dialog', 'onboarding');
  const close = button('Close', dismiss);
  dialog.setAttribute('aria-labelledby', title.id);
  dialog.append(element('header', 'wizard-header', title, close), content);
  let pending = false;
  let waitingFor = '';

  function clear() {
    const secret = content.querySelector('.worker-token');
    if (secret) secret.textContent = '';
    waitingFor = '';
    content.replaceChildren();
  }
  function dismiss() {
    clear();
    dialog.close();
  }
  dialog.addEventListener('cancel', (event) => {
    event.preventDefault();
    if (!pending) dismiss();
  });
  signal.addEventListener('abort', dismiss, { once: true });
  window.addEventListener('pagehide', dismiss, { signal });

  function step(heading, ...children) {
    title.textContent = heading;
    content.replaceChildren(...children);
    dialog.scrollTop = 0;
    if (dialog.open) title.focus();
  }

  function showChoices() {
    function choice(label, description, action) {
      const control = button(label, action, 'wizard-choice');
      control.replaceChildren(element('strong', '', label), element('span', 'muted', description));
      return control;
    }
    step('Add provider', element('div', 'stack wizard-choices',
      choice('Machine (worker)', 'Connect a macOS, Linux, or Windows machine.', () => showRuntime(false)),
      choice('Cloud VM', 'Start and stop workers on Hetzner or Oracle Cloud.', () => showRuntime(true)),
      choice('Hosted CI', 'Prepare config for GitHub Actions, Xcode Cloud, or Codemagic.',
        () => step('Set up hosted CI', hostedForm(), element('div', 'actions', button('Back', showChoices))))));
  }

  function showRuntime(cloud) {
    const power = cloud ? powerFields() : null;
    const back = button('Back', showChoices);
    const feedback = element('p', 'notice');
    feedback.setAttribute('role', 'alert');
    feedback.hidden = true;
    const register = Object.assign(element('button', 'button primary', 'Register provider'), { type: 'submit' });
    const form = element('form', 'stack wizard-form', runtimeFields(cloud), power?.node,
      feedback, element('div', 'actions', back, register));
    form.addEventListener('invalid', ({ target }) => {
      const options = target.closest('details');
      if (options) options.open = true;
    }, true);
    form.addEventListener('submit', async (event) => {
      event.preventDefault();
      if (pending) return;
      const fields = new FormData(form);
      const id = fields.get('id');
      const body = { id, trust: fields.get('trust'), priority: Number(fields.get('priority')) };
      if (power) body.power = power.power();
      pending = close.disabled = back.disabled = register.disabled = true;
      showMessage(feedback, 'Registering…');
      try {
        const response = await api('/v1/providers', {
          method: 'POST', body, signal: AbortSignal.any([signal, AbortSignal.timeout(30000)]),
        });
        const { token } = await response.json();
        if (signal.aborted || !dialog.open) return;
        if (body.power?.mode === 'ephemeral') {
          step(`${id} registered`,
            element('p', 'muted', 'The hub installs and connects this worker when it creates a VM. Use Wake on the provider card to start it, or submit an eligible container job.'),
            element('div', 'actions', button('Done', dismiss, 'primary')));
        } else {
          waitingFor = id;
          step(`Set up ${id}`, workerSetup(id, token, cloud),
            element('div', 'actions', button('Done', dismiss, 'primary')));
        }
        refresh();
      } catch (error) {
        if (!signal.aborted && dialog.open) showMessage(feedback, error.message, true);
      } finally {
        pending = close.disabled = back.disabled = register.disabled = false;
      }
    });
    step(cloud ? 'Register a cloud VM' : 'Register a machine', form);
  }

  return {
    dialog,
    open() {
      showChoices();
      dialog.showModal();
      title.focus();
    },
    update(providers) {
      if (!waitingFor || !providers.some((p) => p.id === waitingFor && p.worker?.last_seen_at)) return;
      const connection = content.querySelector('.worker-connection');
      connection.textContent = 'Connected';
      connection.classList.add('worker-connected');
      waitingFor = '';
    },
  };
}
