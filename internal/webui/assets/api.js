// All requests are relative to this hub. Redirects and ambient credentials
// are refused so the bearer header is the only authentication in use.
export async function request(token, path, { signal, method = 'GET', body } = {}) {
  const headers = { Authorization: `Bearer ${token}` };
  if (body !== undefined) headers['Content-Type'] = 'application/json';
  const response = await fetch(path, {
    method, headers, signal, body: JSON.stringify(body),
    credentials: 'omit', mode: 'same-origin', redirect: 'error', cache: 'no-store',
  });
  if (response.ok) return response;

  const errorBody = await response.json().catch(() => ({}));
  const error = new Error(errorBody.message || `Hub request failed (HTTP ${response.status}).`);
  error.status = response.status;
  throw error;
}

export const runPath = (id) => `/v1/runs/${encodeURIComponent(id)}`;
export const legPath = (id, job) => `${runPath(id)}/legs/${encodeURIComponent(job)}`;
export const providerPath = (id) => `/v1/providers/${encodeURIComponent(id)}`;
