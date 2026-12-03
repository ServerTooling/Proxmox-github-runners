> **Moved.** pve-runners now lives in [ServerTooling/DellServerTools](https://github.com/ServerTooling/DellServerTools/tree/main/pve-runners)
> (`pve-runners/`). This repository's last release is a handover: installed hosts update to it, switch
> `update.repo` and `images.repo` to ServerTooling/DellServerTools and update from there. New installs:
>
> ```sh
> curl -fsSL https://raw.githubusercontent.com/ServerTooling/DellServerTools/main/pve-runners/install.sh | sh
> ```

# pve-runners

Ephemeral GitHub Actions self-hosted runners on Proxmox VE.

`pve-runners` is a single binary that runs as a root service on a Proxmox host. For the private
repositories of the GitHub organizations you choose, it creates an LXC container from a runner image
built in this repo's CI (Ubuntu 24.04 with Python, Go, Node, Helm, kubectl and Docker), registers it as a single-use (JIT) runner, and destroys it as soon as the job finishes.
Runners get internet access but no access to your LAN. The service keeps itself updated from this
repository's releases.

This is the `pve-runners/` component of the [DellServerTools](../README.md) monorepo. It used to live
in `ServerTooling/proxmox-github-runners` (its history came along); installed hosts move here by
themselves, see [Moving from proxmox-github-runners](#moving-from-proxmox-github-runners).

> Status: Phase 3. Runners start automatically for queued jobs, from CI-built images. See
> [docs/plan.md](docs/plan.md).

## How it works

- **GitHub:** setup creates one private GitHub App per org you manage (GitHub's App-manifest flow,
  so all permissions are pre-filled) and stores its key in `/etc/pve-runners/apps/`. Nothing
  connects into your network; the tool only makes outbound calls.
- **Autoscaling:** each pool becomes a GitHub *runner scale set* per org, named after its first
  label. The service holds a long-poll on GitHub's job queue (outbound HTTPS only), claims queued
  jobs from private repositories, and starts one runner per assigned job, up to the pool's `max`
  and `proxmox.max_runners`. Restarting the service picks up the runners already running.
  Each runner goes *provisioning* → *registered* (listening on GitHub) → *busy* → *done*; only a
  registered runner without a job is ever removed as surplus. One that hasn't registered within
  `autoscale.start_grace` (3m) is destroyed and replaced. Every 45 s the service also reads the
  queued jobs from GitHub's REST API, so a job GitHub's queue statistics lose still gets a runner.
- **Runners:** `pct clone` of your template into the reserved ID range, tagged `gh-runner`, firewall
  on, single-use runner config pushed in, runner started. The runner takes one job and powers the
  container off; the reconcile loop destroys it within 30 seconds. When a job starts, the container
  gets `repo-<name>`, `branch-<name>` (or `pr-<n>` plus the pull request's `branch-<name>`, or
  `tag-<name>`), `wf-<workflow file>`, `job-<job name>` and `run-<run ID>` tags (the run is
  `https://github.com/<owner>/<repo>/actions/runs/<run ID>`), and its notes name the repository, job,
  workflow, branch and run link.
- **Images:** [templates/](templates/) defines runner images with Ansible. CI builds, smoke-tests,
  signs and publishes them as `pve-runners-template-<name>-<date>-<run>` releases. The host downloads the newest
  one, checks the signature and checksum, keeps it in the Proxmox template cache and creates a
  template container from it (IDs 8900-8999). Old images age out after `images.retention_days`.
- **Safety:** the tool only ever modifies containers that carry its tag *and* sit in its ID range.
  Public repositories are refused (runner groups that allow them are rejected, and repo-level
  runners check visibility). Runners can't reach private, link-local or CGNAT addresses, only DNS
  and DHCP on the LAN.

## Install

On the Proxmox host, as root:

```sh
curl -fsSL https://raw.githubusercontent.com/ServerTooling/DellServerTools/main/pve-runners/install.sh | sh
```

It installs the newest `pve-runners-build-<n>` release (`PVE_RUNNERS_CHANNEL=stable` for the newest
`pve-runners-v<x.y.z>`, `PVE_RUNNERS_TAG=<tag>` for a given one). The repository's "latest" release is
the Android app's, so the installer looks the tag up itself instead of using `releases/latest`.

The installer writes `/etc/pve-runners/config.yaml` with every setting at its default and a comment
explaining each one (an existing config is never overwritten). Then:

1. **Firewall:** in Datacenter > Firewall > Options, set **Input Policy** to `ACCEPT` unless you
   already manage host rules, then set **Firewall** to `Yes`. Runner isolation needs the firewall on,
   but it comes from rules pve-runners puts on each runner, not from the input policy; with `DROP`,
   turning the firewall on can lock you out of the host.
2. **Connect GitHub:** run `pve-runners setup --open-firewall` and open the first printed link (the
   address of the Proxmox web UI). `--open-firewall` lets port 8765 through the Proxmox firewall
   until setup finishes; it is only needed when the input policy is `DROP`. For each org, click
   through "Create GitHub App" and "Install" on github.com. Make sure the org's runner group does not
   allow public repositories. Leave the template field empty to use the published `ubuntu-latest`
   image.
3. **Start:** `systemctl enable --now pve-runners`. The service downloads the image and creates its
   template right away (`pve-runners images list` shows it).
4. **Use it:** `runs-on: proxmox` in a workflow of a private repo. The job shows as queued, a runner
   starts within seconds of the container booting, and it is destroyed after the job. Use the bare
   label: scale sets match `runs-on` by name, so `[self-hosted, proxmox]` won't pick them up.

Each scale set can be served by one host at a time. To run several hosts for the same org, give
each host's pools a different `scale_set` (or labels).

## Commands

| Command | What it does |
| --- | --- |
| `pve-runners setup` | One-time setup page; re-run to add orgs |
| `pve-runners run` | The service (systemd runs it): autoscaling, cleanup, images, self-update |
| `pve-runners spawn --owner ORG [--pool default] [--repo R]` | Start one ephemeral runner by hand |
| `pve-runners status` | Runners on this host and pending cleanup |
| `pve-runners reconcile` | Destroy finished or expired runners now |
| `pve-runners images list\|pull\|prune` | Show image templates, fetch pools' images now, age out old ones |
| `pve-runners template prepare --ctid ID` | Make a custom runner template from a container you built |
| `pve-runners config validate` | Check `/etc/pve-runners/config.yaml` |
| `pve-runners update [--now]` | Check for, or install, a newer release |
| `pve-runners logs ship` | Send new log lines to Loki now, to test `logs:` settings |
| `pve-runners cache list\|clear` | Show the shared runner caches' sizes, or empty the idle ones |

Configuration reference: [packaging/config.example.yaml](packaging/config.example.yaml). The default
runner is 4 cores, 8 GB RAM and a 40 GB disk, with at most 4 runners per host
(`proxmox.max_runners`).

## Faster job starts

These pool settings cut the wait before a job's first step. Except with `reuse_for`, every job gets a
fresh container.

- `warm: N` keeps N spare runners started after a job, so the next job takes one at once instead of
  waiting for a clone and boot. Once no job has come for `warm_for` (30m by default) the spares are
  removed. `min: N` instead keeps N ready at all times. A runner is only removed after GitHub agrees
  to unregister it, which it refuses while the runner has a job.
- `reuse_for: 30m` keeps a runner's container after its job and gives it the next job from the same
  repository that comes within that time, so the Docker images it pulled or built, `~/.npm` and the
  rest of its home, and the checkout are still there. Before it is kept, the containers, volumes and
  networks the job left are removed (images and the build cache stay); a container whose disk is 80%
  full or more is destroyed instead, and the next job gets a fresh one. GitHub hands a job to whichever
  idle runner asks first, so a kept container is only started again when every job waiting for this
  pool is from its repo, and jobs of other repos are held back for the few seconds until it has taken
  its job; a kept container never runs another repo's job. Kept containers hold a slot (and memory)
  and give way when a fresh runner needs one. It can't be combined with `warm` or `min`, whose fresh
  spares would take the job. The trade-off: a job is no longer guaranteed a clean machine, and a job
  can leave something behind (a file, an installed package, a changed tool) that a later job of the
  same repo, a pull request's or the main branch's, runs with. Use it for repos whose branches you
  trust as much as the main branch. `max_lifetime` still caps a container's whole life.
- `cache: true` mounts a host folder (`cache.dir`, one subfolder per org or account) at
  `/opt/pve-cache` in each runner and points the actions tool cache (`setup-node`, `setup-go`, ...),
  npm, yarn, Go, pip and Playwright there, so these downloads are kept between jobs. Every repo of
  that org shares it, so a job could leave files that a later job of another repo picks up; turn it on
  only for orgs whose repos you trust with each other. A folder over `cache.max_gb` (50 by default) is
  emptied once none of that org's runners are running; `pve-runners cache clear` empties them now.
  The folder lives on the host's own disk unless `cache.dir` points elsewhere, such as a ZFS dataset
  with a quota. Turn off the built-in caching of `setup-go`, `setup-node` and `setup-python`
  (`cache: false`) in workflows that run here: the shared folder already holds what they would restore,
  and their restore unpacks an archive over files that jobs running beside it have open, which has
  crashed Go builds with `SIGBUS`.
- `images.docker_images: [postgres:16, nginx:alpine]` pulls those Docker images into each template
  the host makes, so every runner (a linked clone) starts with them on disk and jobs don't download
  them. The list stays in your host's config; the published images don't change. Changing it makes a
  new template. If a pull fails, the template is made anyway and jobs pull what is missing.

## Settings in the app

After setup, the service's status, settings and actions live in the
[DellServerTools](https://github.com/ServerTooling/DellServerTools) Android app: open the Proxmox server
there and tap **GitHub runners (pve-runners)**. The app covers every setting (host limits, network,
images, updates, alerts, logs, each pool and the connected orgs), takes the notify webhook URL and the
Loki token (written to their own 0600 files and never shown again), and has buttons for what the CLI does
(clean up, start a runner, list, pull or prune images, check for or install an update, ship logs, show or
clear the runner caches, show the config file, prepare a template), with their output. Saving validates
the whole config, writes it and restarts the service. Adding an org or account starts in the app and
finishes in the browser, since the GitHub App is created on github.com: the app opens a one-time link to
`https://<this host>:8765/app/new` (it works once, for 15 minutes). Opening the port in a browser
otherwise only shows a note pointing to the app.

The service talks to the app through a JSON API under `/api/v1` on port 8765, served with the Proxmox web
UI's certificate: `GET status`, `GET`/`PUT settings` (secrets are write-only), `GET actions`,
`GET`/`POST actions/<name>` and `POST targets` (the one-time link for adding an org or account). It takes
no cookies: each request sends the Proxmox credentials the app already uses, as
`Authorization: PVEAPIToken=user@realm!id=secret` or `Authorization: PVEAuthCookie=<ticket>`, and the
service asks the local Proxmox API whether they have `Sys.Modify` on this node (an answer is reused for a
minute). Revoking the token in Proxmox revokes the app's access. Set `web.enabled: false` to turn the API
off, or `web.listen` to move it. With the Proxmox firewall on and its input policy set to DROP, allow the
port on the host.

## Logs

The service logs to the journal (`journalctl -u pve-runners`). To read logs away from the host, set
`logs:` to ship them to Grafana Loki (a free Grafana Cloud stack works): the service's own log and the
`gh-runner` log inside each running runner, which is otherwise lost when the runner is destroyed. On
Grafana Cloud, create an access policy token with `logs:write`, then:

```bash
install -m 600 /dev/stdin /etc/pve-runners/loki-token   # paste the token, then Ctrl-D
```

```yaml
logs:
  url: https://logs-prod-000.grafana.net   # your stack's Loki URL
  user: "123456"                           # your stack's Loki user ID
  token_file: /etc/pve-runners/loki-token
```

Run `pve-runners logs ship` to check it, then `systemctl reload pve-runners`. Lines are labelled
`service="pve-runners"`, `host`, `unit` (`pve-runners` or `gh-runner`) and, for runners, `vmid`,
`runner` and `pool`. Anything that looks like a token is masked before it leaves the host.

### Runner states and alerts

Every change of a runner's state is an INFO line `msg="runner state" vmid=… state=…` (`provisioning`
with `step=provisioning|"files pushed"|"service started"`, then `registered`, `busy`, `done`, or
`removed` with a `reason`). Warnings: `runner did not register`, `job queued too long` (over 5 minutes,
with `queued_seconds`), and `reconcile: N queued, M runners, starting K` when the REST view starts a
runner the statistics didn't ask for. Each reconcile also logs `msg="autoscale state"` with the gauges
`queued_jobs`, `oldest_queued_seconds`, `runners_provisioning`, `runners_registered`, `runners_busy` and
`runners_failed_to_register_total`. Alert queries:

```
max(max_over_time({service="pve-runners", unit="pve-runners"} |= "autoscale state" | logfmt | unwrap oldest_queued_seconds [5m])) > 600
sum(count_over_time({service="pve-runners", unit="pve-runners"} |= "runner did not register" [10m])) > 0
```

### Runner usage

With logs on, each running runner's CPU, memory, disk and network use is also sent every
`logs.interval`, as JSON lines in the `service="pve-runners-usage"` stream (labels `host`, `vmid`,
`runner`, `pool`, and `repo` once the runner has a job; the job name, workflow and run ID are in the
line). The figures are the ones Proxmox shows for the container, so nothing runs inside the runner,
and the same logs token works. `logs.usage: false` turns it off.

Import [docs/grafana/runner-usage.json](docs/grafana/runner-usage.json) (Dashboards > New > Import) for
graphs per runner and a table per job of peak and average CPU, peak memory and peak disk. To query
it yourself:

```
max by (runner) (max_over_time({service="pve-runners-usage"} | json | unwrap mem_bytes [1m]))
```

## Network troubleshooting

If jobs stall in the middle of downloads (npm `ETIMEDOUT`, a checkout or `actions/cache` hanging for
10 minutes), check that the host doesn't also hold the runners' gateway address on their bridge. With IP
forwarding off, runners that resolve the gateway to the host lose their packets until the ARP entry
flips back. The service checks this against a running runner and logs a warning (also shown in
`pve-runners status`); the fix is on the host: make the bridge `inet manual` in
`/etc/network/interfaces` and run `ifreload -a`. Clones and destroys that time out on Proxmox's
storage lock while a slow ZFS destroy holds it are retried.

## Updates

The service checks this repo's releases every 15 minutes. A newer build is downloaded, its
`SHA256SUMS` signature is checked against the key compiled into the running binary, the binary is
swapped (the old one kept as `.prev`), and the service restarts. If the new build doesn't report
healthy within 90 seconds it is rolled back and skipped. `update.channel: stable` follows
`pve-runners-v*` tags only. Only `pve-runners-*` tags are ever considered: the repository's other
components (the Android app's `build-<n>`/`v*`, `linux-agent-v*`) publish releases of their own. When
GitHub's API rate limit runs out, the tag list comes from git (`<repo>.git/info/refs`) instead.

### Moving from proxmox-github-runners

Hosts installed from `ServerTooling/proxmox-github-runners` pick up a last release there, built from
this code and signed with that repository's old ed25519 key, which their binaries trust. That binary
carries the Android app's public key (`packaging/update-key.pub`), so from then on hosts only accept
releases and images signed with the app's key. On start it rewrites `update.repo` and `images.repo` in `/etc/pve-runners/config.yaml` from
the old repository to `ServerTooling/DellServerTools` (keeping `config.yaml.bak`) and updates from here
from then on. Templates and cached images made from the old `template-…` releases keep being used and
pruned as before; the next weekly image build replaces them. A pool pinned to an old
`image: <name>@template-…` keeps its existing template; pin a `pve-runners-template-…` tag to move it.

## Releases (maintainers)

The workflows live at the repository root: `.github/workflows/pve-runners.yml` (tests, on changes
under `pve-runners/`), `pve-runners-release.yml` and `pve-runners-templates.yml`. Every push to `main`
that touches `pve-runners/` publishes `pve-runners-build-<n>`; a `pve-runners-v<x.y.z>` tag publishes a
stable release. None is ever marked "latest" (that is the Android app's).

Releases and images are signed with the **Android app's release key**: the `ANDROID_KEYSTORE_BASE64`,
`ANDROID_KEYSTORE_PASSWORD`, `ANDROID_KEY_ALIAS` and `ANDROID_KEY_PASSWORD` secrets the app's release
workflow already uses, so pve-runners needs no secret of its own. `scripts/sign-release.sh` exports the key
from the keystore into a private temp folder, signs `SHA256SUMS` (RSA PKCS#1 v1.5 over SHA-256, written
base64 to `SHA256SUMS.sig`) and removes the key files. Builds embed the public half from
`packaging/update-key.pub`; signing refuses when the keystore's public key differs from that file, so a
swapped secret can't silently change what hosts trust. Hosts accept that RSA key or an ed25519 key.

The same key signs app updates and pve-runners updates and images, so a leak of it affects both.
Rotating it requires reinstalling hosts with `install.sh` (they trust the key their running binary
was built with) as well as reinstalling the app.

Before anything is published, `scripts/privacy-scan.sh` checks the source and the release files for
private IP addresses, home hostnames, emails and credentials. This repository is public; use
`192.0.2.x` and placeholders in docs and tests.

## Development

From `pve-runners/`:

```sh
go test ./...          # unit + integration tests against in-repo fakes (no Proxmox or GitHub needed)
go vet ./...
scripts/privacy-scan.sh
```

## License

Apache 2.0, see [LICENSE](LICENSE).
