# Running ciproxy as a service

ciproxy does not install itself as a service. These are **templates**: copy one, replace the placeholders and install it
with your platform's tools. Every path, account and label in them is a placeholder (`ciproxy`, `ciproxy-worker`,
`com.example.ciproxy.worker`, `EXAMPLE-HOST\ciproxy`, `/usr/local/bin/ciproxy`): change them to yours.

| File | For |
|---|---|
| [`ciproxy-hub.service`](ciproxy-hub.service) | systemd: the hub |
| [`ciproxy-worker.service`](ciproxy-worker.service) | systemd: a worker |
| [`com.example.ciproxy.worker.plist`](com.example.ciproxy.worker.plist) | launchd: a worker on macOS |
| [`ciproxy-worker-task.xml`](ciproxy-worker-task.xml) | Windows Task Scheduler: a worker |

> These templates have been written against the code and the platforms' documentation. Of them, only the launchd plist was
> checked with a tool (`plutil -lint`) and the Task Scheduler file for well-formed XML (`xmllint`). **None has been
> installed and run**, so test each on a machine you can afford to break before relying on it.

## Principles

1. **A dedicated account.** The worker runs your repository's commands with the account's privileges and with the secrets
   you allow it. Create an account just for it, without administrator rights, and keep its home for the config home and
   the work directory. Running it as your own login, or as root, puts everything you own inside the worker's boundary.
2. **The config home.** Both daemons read `$CIPROXY_HOME/config.yaml` and keep their state under it (see
   [`docs/config.md`](../config.md#the-config-home)). The hub keeps `ciproxy.db`, `repos/`, `logs/`, `artifacts/`; the
   worker keeps `work/`. `file:` secret references are relative to it. `ciproxy hub --config PATH` moves only the config
   file, not the data, so set `CIPROXY_HOME` and leave the file where it belongs.
3. **Secrets in files the account alone can read** (`file:` references, mode `0600`), or in an `EnvironmentFile` the service
   manager reads as root. Never write a token into a unit file or a plist: those are readable by other accounts.
4. **Restart on failure, with time to stop.** Both daemons shut down gracefully on `SIGTERM`. A worker cancels its jobs
   (a 10-second grace) first, so allow the stop timeout the templates carry.
5. **Network.** A hub that is not on loopback needs TLS or `insecure_listen: true`
   ([`docs/config.md`](../config.md#hub)). Workers need only outbound access to the hub.
6. **Health.** `GET /healthz` on the hub answers `ok` without authentication, for a supervisor or a load balancer.

## systemd (Linux)

```sh
sudo useradd --system --home-dir /var/lib/ciproxy --shell /usr/sbin/nologin ciproxy       # the hub's account
sudo install -m 0755 ciproxy /usr/local/bin/ciproxy
sudo install -d -o ciproxy -g ciproxy -m 0700 /var/lib/ciproxy
sudo install -o ciproxy -g ciproxy -m 0600 config.yaml /var/lib/ciproxy/config.yaml     # tokens: file: or env: references
sudo install -m 0644 ciproxy-hub.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now ciproxy-hub
journalctl -u ciproxy-hub -f
```

For a worker, create a second account (`ciproxy-worker`, with a login shell only if your jobs need one), put a config with
a `worker:` block in `/var/lib/ciproxy-worker/config.yaml`, install `ciproxy-worker.service` the same way and enable it.
A hub and a worker on one machine should still be two accounts: a job then cannot read the hub's database or tokens.

The worker unit leaves the default `KillMode=control-group`, so on a stop systemd also removes any process a job started
with `setsid`, which the worker's own containment cannot reach. For Docker jobs the account needs the Docker socket
(`SupplementaryGroups=docker` in the unit, commented out); membership of that group is equivalent to root on the machine.

## launchd (macOS worker)

First create a **standard (non-administrator) account** named `ciproxy` (System Settings → Users & Groups). Then:

```sh
sudo install -m 0755 ciproxy /usr/local/bin/ciproxy
sudo install -d -o ciproxy -m 0700 /var/ciproxy                                   # the config home; put config.yaml here (mode 0600)
sudo mkdir -p /var/log/ciproxy && sudo chown ciproxy /var/log/ciproxy
sudo install -o root -g wheel -m 0644 com.example.ciproxy.worker.plist /Library/LaunchDaemons/
sudo launchctl bootstrap system /Library/LaunchDaemons/com.example.ciproxy.worker.plist
sudo launchctl print system/com.example.ciproxy.worker | head
sudo launchctl bootout system/com.example.ciproxy.worker                          # to stop it
```

A **LaunchDaemon** runs with no login session. That suffices for command-line toolchains. Jobs that need the Keychain, a
code-signing identity in a user keychain, the Simulator or any window-server access need a **LaunchAgent**: put the plist in
`~/Library/LaunchAgents` of the dedicated account (drop its `UserName` and `GroupName` keys), keep that account logged in
(automatic login, or a virtual display), and `launchctl bootstrap gui/<uid> …` it.

launchd starts with a minimal `PATH`, and a job gets only a fixed base environment, so the plist gives the worker the
directories that hold `git`, `docker` and your toolchains. Edit that line for your machine.

## Windows Task Scheduler (worker)

Create a local account without administrator rights, grant it **Log on as a batch job** (Local Security Policy → User
Rights Assignment), put `ciproxy.exe` somewhere only administrators can write (`C:\ciproxy\`), and give the config home
`C:\ProgramData\ciproxy\` an ACL that grants that account alone (plus administrators) access: **ciproxy cannot check file
permissions on Windows**, so `file:` secret references are not mode-checked there, and the ACL is your protection.

```powershell
icacls C:\ProgramData\ciproxy /inheritance:r /grant "EXAMPLE-HOST\ciproxy:(OI)(CI)F" "BUILTIN\Administrators:(OI)(CI)F"

# the template is UTF-8; schtasks wants UTF-16 and a matching declaration
(Get-Content .\ciproxy-worker-task.xml -Raw) -replace 'encoding="UTF-8"','encoding="UTF-16"' |
    Set-Content -Encoding Unicode .\ciproxy-worker-task.utf16.xml

# prompts for the account's password; the task then runs whether or not anyone is logged on
schtasks /Create /TN "ciproxy-worker" /XML .\ciproxy-worker-task.utf16.xml /RU "EXAMPLE-HOST\ciproxy" /RP *
schtasks /Run /TN "ciproxy-worker"
schtasks /Query /TN "ciproxy-worker" /V /FO LIST
```

The default job shell on Windows is `pwsh` (PowerShell 7): install it, or set `shell: cmd` or `shell: bash` in the manifest.
Stopping the task (`schtasks /End /TN "ciproxy-worker"`) terminates the worker abruptly. Each job runs in a Job Object that
kills its whole process tree when the worker's handle closes, so no job outlives it; the hub then sees the lease expire and
retries the attempt under the normal rule.

## After installing

Check from any machine that has a `client:` block:

```sh
ciproxy providers                  # the worker is listed, with its platform and when the hub last heard from it
ciproxy providers --probe mac-1    # accepting true|false and the worker's version
```

A worker the hub has not heard from for 30 seconds is not a candidate for new work; a run that then has no eligible provider
ends `errored (no_provider)` after `queue_timeout` (exit `75`).
