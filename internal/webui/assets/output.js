import { legPath } from './api.js';
import { button, card, element, empty, showMessage } from './views.js';

const logLimit = 256 * 1024;
const artifactSize = new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 });

export function createOutput(api) {
  const picker = element('select');
  picker.id = 'log-attempt';
  const label = element('label', '', 'Log attempt');
  label.htmlFor = picker.id;
  const controls = element('div', 'log-controls', label, picker);
  const state = element('p', 'muted log-state');
  state.setAttribute('role', 'status');
  const truncated = element('p', 'muted log-truncated', 'Earlier lines have scrolled out of the log buffer.');
  truncated.hidden = true;
  const consoleView = element('pre', 'log-console');
  consoleView.tabIndex = 0;
  consoleView.setAttribute('aria-label', 'Job log');
  const logText = document.createTextNode('');
  consoleView.append(logText);

  const files = element('div');
  const artifactError = element('p', 'notice');
  artifactError.setAttribute('role', 'alert');
  artifactError.hidden = true;
  const node = element('div', 'stack output',
    card('Job log', controls, state, truncated, consoleView),
    card('Artifacts', artifactError, files));

  let jobPath;
  let latest;
  let chosen = '';
  let logAttempt;
  let logController;
  let logTimer;
  let artifactKey;
  let artifactController;
  let options;

  function stopLog() {
    clearTimeout(logTimer);
    logController?.abort();
  }

  function startLog(attempt) {
    stopLog();
    logAttempt = attempt;
    logText.data = '';
    truncated.hidden = true;
    consoleView.hidden = !attempt;
    controls.hidden = !attempt;
    showMessage(state, attempt ? 'Loading log…' : 'Logs appear when an attempt starts.');
    if (!attempt) return;

    const controller = new AbortController();
    logController = controller;
    const { signal } = controller;
    const decoder = new TextDecoder();
    let offset = 0;
    let characters = 0;
    let complete = false;
    const path = `${jobPath}/log`;

    async function read() {
      let delay = 1000;
      try {
        const query = new URLSearchParams({ attempt, offset: String(offset) });
        const response = await api(`${path}?${query}`, { signal });
        const chunk = await response.arrayBuffer();
        if (signal.aborted) return;
        const next = Number(response.headers.get('X-Ciproxy-Next-Offset'));
        if (response.headers.get('X-Ciproxy-Attempt') !== attempt || next !== offset + chunk.byteLength) {
          throw new Error('The hub returned an unexpected log offset.');
        }
        complete = response.headers.get('X-Ciproxy-Complete') === 'true';
        offset = next;
        const text = decoder.decode(chunk, { stream: !complete });
        if (text) {
          const following = consoleView.scrollHeight - consoleView.scrollTop - consoleView.clientHeight < 24;
          logText.appendData(text);
          characters += text.length;
          if (characters > logLimit) {
            const start = characters - logLimit;
            const first = logText.data.charCodeAt(start);
            const splitsCharacter = first >= 0xdc00 && first <= 0xdfff;
            logText.deleteData(0, splitsCharacter ? start + 1 : start);
            characters = logText.length;
            truncated.hidden = false;
          }
          if (following) consoleView.scrollTop = consoleView.scrollHeight;
        }
        showMessage(state, complete ? (offset ? 'Log complete' : 'No log output retained.') :
          offset ? 'Live log' : 'Waiting for output…');
        if (chunk.byteLength) delay = 50;
      } catch (error) {
        if (signal.aborted) return;
        showMessage(state, error.message, true);
        delay = 3000;
      }
      if (!signal.aborted && !complete) logTimer = setTimeout(read, delay);
    }
    void read();
  }

  picker.addEventListener('change', () => {
    chosen = picker.value;
    startLog(chosen || latest);
  });

  async function listArtifacts(leg) {
    artifactController?.abort();
    showMessage(artifactError, '');
    if (!leg.result_attempt_id) {
      files.replaceChildren(empty('No result artifacts for this job.'));
      return;
    }
    const controller = new AbortController();
    artifactController = controller;
    const { signal } = controller;
    const path = `${jobPath}/artifacts`;

    async function download(artifact, control) {
      control.disabled = true;
      showMessage(artifactError, '');
      try {
        const segments = artifact.path.split('/');
        if (segments.some((part) => !part || part === '.' || part === '..')) throw new Error('Invalid artifact path.');
        const suffix = segments.map(encodeURIComponent).join('/');
        const result = await api(`${path}/${suffix}`, { signal });
        const blob = await result.blob();
        if (signal.aborted) return;
        if (blob.size !== artifact.size) throw new Error('The artifact download was incomplete.');
        const url = URL.createObjectURL(blob);
        const anchor = element('a');
        anchor.href = url;
        anchor.download = segments.at(-1);
        document.body.append(anchor);
        anchor.click();
        anchor.remove();
        setTimeout(() => URL.revokeObjectURL(url), 1000);
      } catch (error) {
        if (!signal.aborted) showMessage(artifactError, error.message, true);
      } finally {
        control.disabled = false;
      }
    }

    files.replaceChildren(empty('Loading artifacts…'));
    try {
      const response = await api(path, { signal });
      const { artifacts } = await response.json();
      if (signal.aborted) return;
      if (!artifacts.length) {
        files.replaceChildren(empty('No artifacts retained for this job.'));
        return;
      }
      const rows = artifacts.map((artifact) => {
        const size = artifact.size < 1024 ? `${artifact.size} B` :
          artifact.size < 1024 * 1024 ? `${artifactSize.format(artifact.size / 1024)} KiB` :
            `${artifactSize.format(artifact.size / (1024 * 1024))} MiB`;
        const downloadButton = button('Download', () => void download(artifact, downloadButton));
        downloadButton.setAttribute('aria-label', `Download ${artifact.path}`);
        return element('li', 'artifact',
          element('div', 'stack small', element('code', '', artifact.path), element('span', 'muted', size)),
          downloadButton);
      });
      files.replaceChildren(element('ul', 'artifact-list', ...rows));
    } catch (error) {
      if (signal.aborted) return;
      showMessage(artifactError, error.message, true);
      files.replaceChildren(button('Retry', () => void listArtifacts(leg)));
    }
  }

  return {
    node,
    update(runID, leg) {
      const path = legPath(runID, leg.job);
      const changedJob = path !== jobPath;
      if (changedJob) {
        jobPath = path;
        chosen = '';
      }
      const attempts = leg.attempts || [];
      latest = leg.attempt_id || leg.result_attempt_id || attempts.at(-1)?.id;
      const choices = [['', 'Latest attempt'], ...attempts.map((a) => [a.id, `Attempt ${a.seq} · ${a.provider}`])];
      if (leg.result_attempt_id && !attempts.some((a) => a.id === leg.result_attempt_id)) {
        choices.push([leg.result_attempt_id, 'Cached result']);
      }
      if (!choices.some(([id]) => id === chosen)) chosen = '';
      const nextOptions = JSON.stringify(choices);
      if (nextOptions !== options || picker.value !== chosen) {
        picker.replaceChildren(...choices.map(([id, text]) => new Option(text, id)));
        picker.value = chosen;
        options = nextOptions;
      }
      const attempt = chosen || latest;
      if (changedJob || attempt !== logAttempt) startLog(attempt);
      const result = attempts.find((a) => a.id === leg.result_attempt_id);
      const nextKey = JSON.stringify([path, leg.result_attempt_id, result?.artifacts_state]);
      if (artifactKey !== nextKey) {
        artifactKey = nextKey;
        void listArtifacts(leg);
      }
    },
    stop() {
      stopLog();
      artifactController?.abort();
      jobPath = undefined;
      artifactKey = undefined;
    },
  };
}
