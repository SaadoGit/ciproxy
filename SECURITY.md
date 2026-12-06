# Security policy

`ciproxy` runs repository code on your machines and handles CI secrets, so security reports are welcome and taken seriously.

## Supported versions

Only the latest release and `main` receive security fixes. ciproxy is pre-1.0, so a fix ships as a new release rather than a backport.

## Reporting a vulnerability

**Please do not open a public issue, pull request or discussion for a vulnerability.**

Report it privately through GitHub: open the repository's **Security** tab and select **Report a vulnerability** ([direct link](https://github.com/SaadoGit/ciproxy/security/advisories/new)). Include:

- the affected version or commit (`ciproxy version`) and platform;
- what an attacker needs (network position, a client or worker token, a malicious repository or manifest, …);
- steps or a proof of concept, and the impact you observed.

This is a single-maintainer project. You can expect an acknowledgement within a week and a status update at least every two weeks until the report is resolved. Once a fix is released, the advisory is published with credit to you unless you prefer otherwise.

## Scope

ciproxy's trust model is deliberately narrow; read [`docs/security.md`](docs/security.md) before reporting. In short:

- **In scope:** a client or worker token gaining more than its role allows; an unauthenticated request reaching anything beyond `/healthz` or the dashboard's static files under `/ui/`; a configured secret escaping log scrubbing in the forms ciproxy promises to catch; a job escaping its workspace, artifact path or process containment as documented; the dashboard rendering API data as HTML or script; injection through manifest, branch or job names into hosted CI stubs.
- **Out of scope by design:** code a job runs doing what the job's own repository tells it to (ciproxy does not sandbox untrusted code, and workers should run under a dedicated OS user); anything that requires a client token, since every client token is a hub administrator; the hub's plain-HTTP listener being exposed to an untrusted network against the documentation's advice; secret-scanner misses beyond the documented high-signal patterns.

If you are unsure whether something is in scope, report it privately anyway.
