<p align="center">
  <a href="https://backupproof.dev"><picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/banner-dark.png">
    <img src="docs/assets/banner-light.png" alt="BackupProof: backups you can prove. Self-hosted backups for servers, apps and databases, every one restore-tested and recorded as signed proof. backupproof.dev" width="100%">
  </picture></a>
</p>

<p align="center">
  <a href="https://github.com/chmuzamil/BackupProof/releases"><img src="https://img.shields.io/badge/version-v1.3.0-0a7bbb" alt="version v1.3.0"></a>
  <a href="https://github.com/chmuzamil/BackupProof/actions/workflows/test.yml"><img src="https://github.com/chmuzamil/BackupProof/actions/workflows/test.yml/badge.svg?branch=main" alt="build status"></a>
  <a href="go.mod"><img src="https://img.shields.io/badge/go-1.27-00add8" alt="go 1.27"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-4c9a2a" alt="license MIT"></a>
  <a href="#install"><img src="https://img.shields.io/badge/platforms-linux%20%7C%20windows%20%7C%20macOS-0a7bbb" alt="platforms linux, windows, macOS"></a>
  <a href="#how-the-proof-works"><img src="https://img.shields.io/badge/restore%20tests-built%20in-4c9a2a" alt="restore tests built in"></a>
  <a href="#how-the-proof-works"><img src="https://img.shields.io/badge/proofs-signed%20%C2%B7%20in--toto-6f42c1" alt="proofs signed with in-toto"></a>
</p>

BackupProof is a self-hosted backup system for servers, applications and databases that **proves every backup can be restored**. It restores each backup into an isolated sandbox, checks the data, and records signed, tamper-evident proof that an auditor can verify offline.

> A green "backup succeeded" tells you a job ran. It doesn't tell you the data comes back.
> BackupProof shows an item as **Restore tested ✓** only after it has been restored from storage and checked.

One static binary is the dashboard server, the agent for each protected server, and a standalone CLI. **New here?** Read the plain-language [Getting started guide](docs/GETTING-STARTED.md).

<p align="center">
  <a href="https://backupproof.dev"><b>Website</b></a> &nbsp;·&nbsp;
  <a href="https://demo.backupproof.dev"><b>Live demo</b></a> &nbsp;·&nbsp;
  <a href="https://backupproof.dev/docs/"><b>Docs</b></a> &nbsp;·&nbsp;
  <a href="https://github.com/chmuzamil/BackupProof/releases/latest"><b>Download</b></a>
</p>

## Demo

**Try the dashboard:** [demo.backupproof.dev](https://demo.backupproof.dev), username `demo`, password `backupproof-demo`. It protects a made-up bakery (website, documents and an order database) with real scheduled backups, restore tests and signed proofs. The account is read-only and the demo is rebuilt with fresh made-up data every day.

A restore test from the CLI. The dashboard shows the same checks in plain words.

```console
$ backupproof drill --repo /mnt/backup/vault --spec examples/sqlite.json

  [PASS] restore-from-storage    1 files, 20480 bytes, every chunk authenticated and every file hash verified
  [PASS] content-root            Merkle root of 2 restored entries matches the snapshot (8214bb845872828e…)
  [PASS] sqlite-integrity-check  PRAGMA integrity_check = ok
  [PASS] row-count-reconciliation  2 tables, 600 rows reconciled with backup-time counts (exact)
  [PASS] assert: users exist     returned 1

RTO 41ms · restored 20480 bytes · sandbox embedded-sqlite (read-only)
attestation 4af524f509f545e9… recorded at ledger #4

$ backupproof proof verify drill.bundle.json --key bpkey1:server@backup:… --require-timestamp
VALID  https://backupproof.dev/attestation/restore-drill/v1
  signer    agent:web-01 (bp:e96a62db83be1b16)
  drill     passed=true
  ledger    entry #13, chained to signed checkpoint #14
  time      2026-10-06T22:20:28Z (RFC 3161, https://freetsa.org/tsr)
```

## Install

### Dashboard server

The dashboard machine is protected straight away by its built-in agent ("This server"), so nothing else needs installing on it.

**Linux / macOS** (installs a service and prints the address and a one-time setup code):

```bash
curl -fsSL https://backupproof.dev/install.sh | sudo sh
```

**Windows** (PowerShell as Administrator):

```powershell
irm https://backupproof.dev/install.ps1 | iex
```

**Docker:**

```bash
docker run -d --name backupproof -p 8420:8420 -v backupproof-data:/data ghcr.io/chmuzamil/backupproof:latest
docker logs backupproof 2>&1 | grep "setup code"
```

Or with Docker Compose, using the [docker-compose.yml](docker-compose.yml) from this repository: download it, then run `docker compose up -d`.

Open the address shown and create the admin account. There is no default password. Unless you open the dashboard on the machine itself, creating that first account needs the **setup code** the installer printed, so nobody else on the network can claim it first.

### Use it over the internet (HTTPS)

Put the dashboard behind HTTPS before servers connect to it over the internet: their jobs carry storage passwords.

1. Point a domain name at the server, for example a DNS **A record** for `backup.example.com` with the server's IP address.
2. Run the installer with `--domain`. On Linux it sets up HTTPS for you: it uses nginx (with a free Let's Encrypt certificate from certbot) or Caddy if one is installed, and installs Caddy if neither is. The dashboard then only listens on `127.0.0.1`, and its public address is set to `https://backup.example.com`.

   ```bash
   curl -fsSL https://backupproof.dev/install.sh | sudo sh -s -- --domain backup.example.com --email you@example.com
   ```

3. Open `https://backup.example.com` and create the admin account with the setup code.

Already have HTTPS in front of it (your own proxy, a load balancer or a tunnel)? Set the address yourself instead, and keep the dashboard local:

```bash
curl -fsSL https://backupproof.dev/install.sh | sudo sh -s -- --public-url https://backup.example.com --listen 127.0.0.1:8420
```

You can also change the address later under **Settings**. Options always go after `sh -s --`: `curl … | sudo sh --public-url …` fails with `Illegal option`.

### Installer options

| Linux / macOS | Windows | What it does |
|---|---|---|
| `--domain NAME` | | Serve the dashboard at `https://NAME` and set up HTTPS (Linux) |
| `--email ADDR` | | Email for certificate expiry notices (with `--domain`) |
| `--public-url URL` | `-PublicUrl URL` | The address other servers use to reach the dashboard |
| `--listen ADDR` | `-Listen ADDR` | Address and port to listen on (default `0.0.0.0:8420`; `127.0.0.1:8420` with `--domain`) |
| `--version vX.Y.Z` | `-Version vX.Y.Z` | Install a specific release |
| `--uninstall` | `-Uninstall` | Remove the service and program; your data is kept |

Re-running the installer installs the newest release in place and keeps your data. On Linux and macOS it also keeps the address and listen settings, so you don't need to repeat the options.

### Uninstall

Linux / macOS:

```bash
curl -fsSL https://github.com/chmuzamil/BackupProof/releases/latest/download/install.sh | sudo sh -s -- --uninstall
```

Windows (PowerShell as Administrator):

```powershell
& ([scriptblock]::Create((irm https://github.com/chmuzamil/BackupProof/releases/latest/download/install.ps1))) -Uninstall
```

This removes the service and the program. Your data is kept (`/var/lib/backupproof` on Linux, `/Library/Application Support/BackupProof` on macOS, `C:\ProgramData\BackupProof\server` on Windows); delete that folder to remove everything. Your backups in storage are not touched. If you installed with `--domain`, the web server site (`backupproof-NAME.conf` for nginx, or the block in `/etc/caddy/Caddyfile`) and the certificate are left in place; remove them yourself if you no longer need them.

### Other servers

In the dashboard, open **Servers → Connect a server** and copy the one-line command for Linux, macOS or Windows. It downloads the agent from your dashboard, connects it with a single-use code (valid for 1 hour) and keeps it running as a service.

Agents connect **outbound only** over HTTPS. Backup data goes straight from each server to storage and never passes through the dashboard.

### Manual download

Binaries for Linux, macOS and Windows (amd64 and arm64), `SHA256SUMS` and its signature `SHA256SUMS.minisig` are attached to every [release](https://github.com/chmuzamil/BackupProof/releases). Run `backupproof server` to start the dashboard, or `backupproof help` for everything else.

To check a download before running it, verify the signature with the [release key](scripts/minisign.pub), then the checksum:

```bash
minisign -Vm SHA256SUMS -P "$(sed -n 2p minisign.pub)"
sha256sum --ignore-missing -c SHA256SUMS
```

The installers do this themselves. See [Release signing](docs/SIGNING.md) for Windows, macOS and how the key is kept.

### Build from source

```bash
make build   # bin/backupproof (static, CGO_ENABLED=0)
make dist    # every platform into dist/downloads, served to the one-line installers
```

Requires Go 1.27+ (see `go.mod`). The binary is pure Go, with SQLite via `modernc.org/sqlite` and no cgo.

## Getting started

1. **Storage → Add.** Choose a disk, Backblaze B2, Amazon S3, Cloudflare R2, Wasabi, another S3-compatible service, or SFTP. Click **Test connection**, then keep the generated encryption password and download the recovery kit.
2. **Protect something.** Pick the server, then *what* (suggested folders, websites, WordPress and Docker databases are listed for you; tick several websites, Docker apps or databases and each becomes its own item), *where*, and *how often*. Each item's page then says exactly what it backs up.
3. Watch the item go from **Not tested yet** to **Restore tested ✓**. The first backup is restore-tested immediately.

### Standalone CLI (one machine, no server)

```bash
export BP_PASSWORD='a long repository password'   # store it offline too
backupproof init   --repo /mnt/backup/vault
backupproof backup --repo /mnt/backup/vault --name website /var/www
backupproof backup --repo /mnt/backup/vault --spec examples/postgres.json   # BP_SOURCE_PASSWORD for the DB
backupproof drill  --repo /mnt/backup/vault --spec examples/postgres.json --timestamp
backupproof proof export --repo /mnt/backup/vault <digest> -o drill.bundle.json
```

S3 with Object Lock: `--repo 's3://bucket/vault?endpoint=https://s3.eu-central-003.backblazeb2.com&lock=COMPLIANCE&lockDays=30'`, with credentials from `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`. Run `backupproof help` for every command.

## Features

| | |
|---|---|
| **Backs up** | File trees, PostgreSQL, MySQL/MariaDB, MongoDB, SQLite, **Docker apps and volumes** (a Compose project or a single container: its volumes, the folders mounted into it, container settings, the Compose project folder and the images built on the server, optionally stopping the containers while copying; every database in the app's containers is also saved as a dump, with its users), a Linux server's **settings** (firewall rules, packages, services, cron jobs, `/etc`), or any command's output. Files keep setuid bits, owner names and, on Linux, ACLs and extended attributes. Database logins are read from Docker containers and WordPress `wp-config.php` on the server itself. |
| **Restores** | From the dashboard: pick a signed backup, browse its files, **download a selection as a zip**, or restore on a server: back where it came from (owners and permissions kept), into a new folder, or **onto a replacement server**. Databases restore into a new database or replace the original, which is saved first so it can be undone. Docker volumes are put back exactly, mounted folders where they came from, and **Also set the app up** puts a Docker app's project folder and images back on a new server. `backupproof agent set-server` moves a server to the dashboard's new address. |
| **Rewinds** | **Point-in-time recovery** for PostgreSQL 15+ and MySQL/MariaDB: the database's change log is saved every 5, 15 or 60 minutes between backups, so a database can be put back as it was at any moment in the last 7, 14 or 30 days. Restore tests replay the saved change log, and a gap in it raises an alert. |
| **Stores** | An encrypted, deduplicating, content-addressed repository on a local disk, any S3-compatible service (with optional **S3 Object Lock**), or SFTP with a pinned host key. A **second copy** of every backup can go to another storage (3-2-1), with its own signed proof. Weekly **health checks** re-read a sample of the stored data and chart each storage's size. |
| **Proves** | Scheduled **restore tests** restore a backup into an empty folder or a `--network none` database container, in an image matching the original: the container's own image, one with its extensions (PostGIS, TimescaleDB, pgvector), or the same MongoDB version. Checks per data type:<br>• All data: the restored bytes must reproduce the snapshot's Merkle root.<br>• PostgreSQL: `amcheck` with `heapallindexed`.<br>• MySQL/MariaDB: `CHECK TABLE`.<br>• MongoDB: `validate(full)`.<br>• SQLite: `integrity_check`.<br>• Databases: row counts reconciled against counts captured at backup time.<br>• PostgreSQL dumps found inside file backups are loaded into a test database.<br>• Your own SQL assertions and commands. |
| **Attests** | Each backup and restore test, pass *or fail*, becomes an [in-toto](https://in-toto.io) statement in a DSSE envelope, signed with the agent's Ed25519 key. It is optionally timestamped by an RFC 3161 TSA and appended to a hash-chained ledger with signed checkpoints, published as a **transparency log** that **witnesses** on other machines cosign. Anyone can [check a proof in the browser](https://backupproof.dev/verify/), without uploading it. |
| **Keeps going** | If the dashboard is down when a backup is due, the server runs it itself and reports the signed backup when the dashboard is back. |
| **Watches** | A dead-man's-switch watchdog alerts on what *didn't* happen: overdue backups, stale proofs and silent servers, and again when it's fixed. Alerts go to email, Slack, Discord, Mattermost, **Microsoft Teams, Telegram, ntfy, Gotify, Pushover and PagerDuty** (incidents resolve automatically), plus a **weekly summary email**. The server can ping an external heartbeat URL. |
| **Controls** | Per-server **upload and download speed limits**, a **time window** for scheduled jobs, and **parallel transfers** that adapt to the link (4–32 at once, within a memory cap). **Two-factor sign-in** (authenticator app, recovery codes), **API tokens** for scripts, and an **Activity** page listing who did what. **Clients**, for agencies: people who see only one client's items, and each client's alerts also sent to their own email, webhook, Teams or ntfy. **Shared settings** give many items, or every item of a client, one schedule, retention, second copy and limits, with each item's exceptions shown. **Restore requests**: operators and clients ask, an administrator approves. |
| **Imports** | Existing backups are fetched, decrypted and converted into restore-tested copies that keep their original dates: **GPG / OpenSSL / age** encrypted files in a bucket or folder (archives can be unpacked), **restic** (reusing `/etc/restic/env`), **Kopia**, **BorgBackup**, and files on **Google Drive, Dropbox, OneDrive** and 70+ services via rclone. |
| **Rehearses** | A **recovery drill** acts out losing a server: everything it backs up is restore-tested on another server, from storage alone, in recovery-plan order, timed end to end, by hand or every 30 or 90 days. |
| **Exports** | Per-proof bundles and a period **evidence pack** mapped to SOC 2 A1.2/A1.3, ISO 27001 A.8.13, NIST CSF, DORA Art. 12, NIS2 Art. 21 and HIPAA, plus a printable report. |

The dashboard uses plain language ("Restore tested ✓", "Needs attention"), shows each item's last 14 days of proof at a glance, works on phones, has light, dark and automatic themes, supports the keyboard, and follows the [Web Interface Guidelines](https://github.com/vercel-labs/web-interface-guidelines).

## Restore

**From the dashboard** (administrators): open an item and choose **Restore…**. Operators and the people of a client choose **Ask for a restore…** on the same page instead, with an optional note; an administrator approves or declines it under **Restore requests**, and an approved restore runs exactly as asked, checked again first. A client's restore can only go to a server that runs that client's own items.

1. Pick a backup. Ones that passed a restore test are marked.
2. Tick files or folders, or leave everything unticked.
3. **Download as zip**, or restore on a server:
   - **Where it came from**: same-named files are replaced, other files are left alone, owners, permissions and (on Linux) extended attributes are kept.
   - **A new folder**. Files keep their full path inside it.

   **On server** picks the server: the original, or a replacement for a lost one (Linux and macOS backups onto Linux or macOS, Windows onto Windows).

Databases restore **into a new database** (or a new file for SQLite) next to the original, or **replace the original** after you type its name; the current database is saved on the server first and kept for 7 days. On another server, name the container or address the database runs at there. Docker items **put the app's data back**: the containers using it are stopped, each volume's contents are replaced exactly (volumes that don't exist yet are created), mounted folders are put back where they came from, and the containers start again. On a new server, **Also set the app up** first puts the project folder back and loads the images built on the old server; then run `docker compose up -d` in that folder.

Only backups with a signed proof for that item can be restored, and every file is checked against its content hash as it's written or downloaded.

**From the command line**, with the storage password from the recovery kit:

```bash
export BP_PASSWORD='password-from-the-recovery-kit'
backupproof snapshots --repo 's3://bucket/folder?endpoint=https://s3.eu-central-003.backblazeb2.com'
backupproof restore --repo 's3://bucket/folder?endpoint=…' --target /root/restored SNAPSHOT-ID
```

## Point-in-time recovery

For a PostgreSQL or MySQL/MariaDB item, **Edit (advanced) → Restore to any moment** saves the database's change log between backups: every 5, 15 or 60 minutes, kept for 7, 14 or 30 days. The item's page then says which moments it can be put back to, and **Restore…** offers **A moment in time** next to the backups, to the second.

- **MySQL and MariaDB:** backups stay dumps, which now record their position in the binary log, and the binary log files are copied as they fill. Binary logging must be on (MariaDB has it off by default), and the login needs the `RELOAD` and `REPLICATION CLIENT` privileges. The binary log files are read from the database's data folder, through its container or on the same server; for a database on another machine, the server copying needs `mysqlbinlog` (or `mariadb-binlog`) and the login `REPLICATION SLAVE` too. Restore tests replay MySQL's binary log with BackupProof's own reader, since the official MySQL images no longer include `mysqlbinlog`.
- **PostgreSQL 15 and newer:** backups become a copy of the whole database server's files (`pg_basebackup`), and the write-ahead log is copied through a replication slot named `backupproof_<item>`, which keeps it on the database server until it's saved. The login needs the `REPLICATION` attribute, and `pg_hba.conf` must allow it to replicate (the official Docker image does, for local connections). Turning the setting off removes the slot; remove an item only after that, or the database server keeps its log for it.

Each copy of the change log is its own signed proof, listed with the kind `logs`, and the dashboard checks that every copy carries on from the last. A gap (the database removed its log before it was copied, or was reset or failed over) raises an alert, and the next backup starts again from there. Restore tests replay all the change log saved since the backup they test, and then run the usual checks. A restore to a moment puts the backup and its change log together in a throwaway container on the server doing the restore, which needs Docker, and restores a dump of the result the usual way: into a new database or over the original.

Agents need 1.2 or newer. Copies run outside the server's time window too, and their jobs aren't listed unless they fail.

## Restore tests of second copies

A second copy gets its own restore test every 30 days, with its own signed proof, so you know the copy works before you need it. It's less often than the main restore tests because each one downloads the whole backup from the second storage. To run one sooner, choose **Test this copy** on the item's page. A failed test raises its own alert and doesn't change the item's main status, recovery goals or which backups are kept.

## Recovery goals

Set two optional limits on an item under **Edit (advanced)**, and its page shows how it measures up, with the time of its last 30 restore tests:

- **Most data you could lose (RPO):** compared with the age of the newest backup that *passed a restore test*. A backup that only finished doesn't count, so restore tests must run at least this often.
- **Longest a restore may take (RTO):** compared with the last passed restore test, which includes its checks. It was measured on the server that ran the test, so a restore elsewhere can differ.

Nearing a limit shows a warning. Passing one raises an alert, closed when it's back within the limit. The same numbers are at `GET /api/sources/{id}/recovery`.

## Docker apps and volumes

Choose **Protect something → Docker app or volumes**. BackupProof lists your Compose apps, containers started on their own (`docker run`) and named volumes; tick as many apps as you like, and each becomes its own item. A backup holds:

- `docker/volumes/<name>/…`: each volume's files, with owners
- `docker/mounts/<path>…`: folders and files on the server mounted into the containers (bind mounts such as `./data`), unless you untick **Include folders mounted into the containers**. System paths such as `/proc`, `/tmp` and the Docker socket are never included.
- `docker/containers/<name>.json`: each container's settings
- `docker/project/<path>…`: the Compose project folder: Compose files, `.env` and `env_file` files, secret files, Dockerfiles and build contexts (not `.git`, `node_modules` or data folders mounted into the containers)
- `docker/images/<image>.tar`: images built on the server rather than pulled, which a new server couldn't download (turn off with `"skipImages": true`)
- `docker/databases/<container>/…`: a dump of every database in the app's PostgreSQL, MySQL, MariaDB and MongoDB containers, taken while they run, with their users and roles (turn off with `"skipDatabases": true`). The restore test loads the PostgreSQL dumps into a fresh server.

Tick **Stop the containers during each backup** for apps with a database, so files are copied while nothing writes to them; the containers start again straight after. Volumes are read from Docker's folder where possible, or through a small `busybox` helper container (Docker Desktop).

## App restore test

A restore test proves the data came back. Turn on the app test under **Edit (advanced) → Start the app** and each restore test that passes also starts the app and checks it responds. It's optional, off by default, and only for administrators. The server running the test needs Docker.

**What runs is what you name.** You give the image, the parts of the backup it gets and the port it listens on. Nothing from the backup is run or read for instructions. A restored Compose file can mount the server's disk or run privileged, so it's never used, and a Docker backup's Compose files and container settings can't be given to the test.

**How it's isolated:**

- Restored data is mounted read-only. A path you mark `writable` gets a throwaway copy or an empty temporary folder, never the restored files themselves.
- No network: containers get only a private loopback, with no ports on the server. A database beside the app shares that loopback, so the app reaches it at `127.0.0.1`.
- The same dropped capabilities, no-new-privileges, memory, CPU and process limits as the database restore tests. Containers are always removed afterwards, whether the test passed, failed, timed out or was cancelled.
- Secrets are never stored in the item. Set them on the server that runs the test as variables starting with `BP_APPTEST_` (for example in the agent's systemd unit), and refer to one with `WORDPRESS_DB_PASSWORD=$BP_APPTEST_WP_DB_PASSWORD`. Response bodies and container logs are never kept in a proof.

**Following redirects.** Turn on **Follow redirects, including to HTTPS** and each page asked for follows up to 5 redirects. The test has no network or certificates, so a redirect to `https://name/page` asks the app for `/page` again with `Host: name` and `X-Forwarded-Proto: https`, as a site behind an HTTPS proxy is asked. The redirects followed are recorded in the check.

Results appear as ordinary checks in the signed proof, named `app-sandbox-start`, `app-running`, `app-database-running`, `app-http-status`, `app-body-text`, `app-response-time` and, if the server runs short of disk, `app-disk-space`. If they fail, only the app test has failed: the backup still counts as restore-tested, the item says the app didn't come back up, and you get a separate **App test failed** alert. An agent too old to know about the app test ignores it, so the item page says it didn't run.

**Templates** fill in the form, and you see everything they'll run before saving: **WordPress (Docker)**, **n8n (Docker)** and **Any web app**. The WordPress template has options for a sign-in page moved by a security plugin, a site with its REST API off, and a site that forces HTTPS; CI tests it against real WordPress in each of those setups. A template can only fill in the fields above, so it can't give an app more access, and it never holds secrets. Its name and version are recorded in the proof. When BackupProof recognises WordPress in a Docker backup, it offers the template with the images and paths filled in.

## Recovery plan

Administrators can use **Servers → Recovery plan** to build a plan for one server to print or download ahead of time: what to restore and in what order, the newest backup that passed a restore test, how long it took, the storage and recovery kit you need, the exact dashboard and command-line steps, and what isn't covered. Steps a person must confirm, including DNS and firewall changes, are kept apart from what the restore test already checked automatically. It never includes passwords, a container's environment or `.env` contents. The same data is at `GET /api/agents/{id}/recovery-plan`.

The same page runs a **recovery drill**, a rehearsal of the plan: every item on the server is restore-tested on another server you choose, one after another in the plan's order, and the whole run is timed. Each item's result is an ordinary signed restore-test proof from the server that ran it; the drill's outcome is written to the ledger, and a failed drill raises an alert. An item that has never been backed up fails the drill. App tests that read a setting from a container on the original server test the data only, and the drill says so. Drills can run every 30 or 90 days, and they don't change an item's own restore-test status. The API is `GET` and `POST /api/agents/{id}/recovery-drills` and `PUT /api/agents/{id}/recovery-drill-plan`.

Plans also say plainly what recovery can't do yet, such as changing DNS, and warn when a Linux server has no **Server settings** item.

## Server settings

**Protect something → Server settings** saves what it takes to set up a replacement for a Linux server, beyond its data: `/etc`, cron jobs and programs in `/usr/local`, the packages installed by hand (apt, dnf or pacman), the firewall rules (ufw, firewalld, nftables or iptables), the enabled services and the Docker version. Restore it to a folder on the new server and read `system/rebuild.sh`: `sh system/rebuild.sh` shows what it would do, and `sh system/rebuild.sh --apply` installs the packages, puts the firewall rules and cron jobs back, and enables the services. It never copies `/etc` wholesale, so the new server keeps its own network, disk and SSH settings; it lists the app settings to compare and copy.

## Dashboard backup

Under **Settings → Dashboard backup**, choose a storage that isn't on the dashboard's own server. Once a day the dashboard backs up its accounts, items, schedules, proof history and keys there, with a signed proof like any other backup, and keeps the newest 14. If the dashboard's server is lost, rebuild it on a new one:

```bash
export BP_PASSWORD=...        # from that storage's recovery kit, plus its access keys
backupproof server restore-dashboard --repo 's3://bucket/prefix?endpoint=...' --data /var/lib/backupproof
```

It restores into an empty folder and checks the proof ledger it brought back. Start the dashboard and point its address at the new server; connected servers reconnect by themselves. If the address changes, run `backupproof agent set-server https://new-address` on each server and restart its agent: it switches only after the new address proves it holds the same dashboard key. `--list` shows the dashboard backups in a storage.

## API

Create a token under **Settings → API tokens** and send it as `Authorization: Bearer bpt_…`. A token acts with its own role (never more than its owner's) and can't manage people, tokens or two-factor sign-in.

```bash
curl -H "Authorization: Bearer $BP_TOKEN" https://backup.example.com/api/dashboard
curl -X POST -H "Authorization: Bearer $BP_TOKEN" -H 'Content-Type: application/json' \
     -d '{"kind":"backup"}' https://backup.example.com/api/sources/3/run
```

### Prometheus

`GET /metrics` serves the Prometheus text format to any token or account that can read the dashboard. Use a token with the **auditor** role. It covers item status, last backup and restore test, the newest proven backup, restore time, restore tests passed and failed, server status, stored size and open alerts. Anything not measured yet has no sample, so it can't read as zero.

```yaml
scrape_configs:
  - job_name: backupproof
    scheme: https
    authorization: { credentials: bpt_… }
    static_configs: [{ targets: [backup.example.com] }]
```

### Locked out?

On the dashboard's server, with access to its data folder:

```bash
sudo backupproof admin users
sudo backupproof admin reset-password admin     # asks for the new password
sudo backupproof admin reset-2fa admin          # when the phone and recovery codes are lost
```

## How the proof works

```
backup ──► snapshot ─► Merkle root R (BLAKE3 over path,type,size,content-hash)
              │
              ├─► attestation{backup, subject=R, source meta, storage, lock}  ─┐  signed by the agent
              │                                                                │  (Ed25519, DSSE)
drill  ──► restore from storage ─► recompute root R' from the bytes on disk    │
              ├─► R' == R ?  integrity checks · row reconciliation · asserts   │
              └─► attestation{drill, subject=R, checks, RTO, sandbox image}  ──┤
                                                                               ▼
                         ledger:  hash_n = SHA256(seq,time,kind,subject,envelope_digest,hash_{n-1})
                                  (append-only; DB triggers reject UPDATE/DELETE)
                                  signed checkpoint over the head  ·  optional RFC 3161 token
```

- **The content root is unkeyed.** Blob names are keyed MACs, so storage observers learn nothing about the contents. The Merkle root, by contrast, can be recomputed by *anyone* who holds the restored data, so an auditor can match restored data to the signed statement without the repository password.
- **Each restore test says what it proved:** *restore completed* (the restored data reproduces the root), *data checked* (a database integrity check, row-count reconciliation, assertion or your own command also passed), or *app verified* (the app also started from the backup and its pages answered). The level is worked out from the signed checks, never stored on its own, so a verifier computes it too.
- **Failures are recorded too.** A failed restore test is signed and ledgered like a passing one. Deleting it breaks the hash chain.
- **Only verified backups are tested.** A restore test restores the exact snapshot named in the backup proof the server verified from that item's own server, and checks its content root before restoring.
- **Separation of duties.** An item can name a different server for restore tests. That server restores using only the repository and its own signing key.
- **Unbiased sampling.** Storage health checks pick their sample from the current ledger head, so an operator can't steer the check away from data they know is bad.
- **Keep-last-verified retention.** GFS retention, with restic-compatible semantics, never forgets the newest snapshots that passed a restore test.

Verify offline, without the repository password and without trusting the server:

```bash
backupproof proof verify drill.bundle.json --key bpkey1:server@backup:… --key bpkey1:agent:web-01:… --require-timestamp
backupproof proof verify-pack evidence.json --key …
```

Or check a bundle in the browser at [backupproof.dev/verify](https://backupproof.dev/verify/): the same verifier, compiled to WebAssembly, running on your computer.

## Repository format

| Object | Contents |
|---|---|
| `config` | Format, version, repository ID, chunker parameters (plaintext, no secrets). |
| `keys/<id>` | Password slots. Argon2id (t=3, 64 MiB, p=4) derives a KEK, which wraps random master keys with XChaCha20-Poly1305. Add a break-glass slot with `key-add`. |
| `packs/<id[:2]>/<id>` | Chunks from FastCDC (512 KiB / 1 MiB / 8 MiB, gear table derived from a secret seed), about 16 MB of them per pack. Each chunk is zstd-compressed and sealed with XChaCha20-Poly1305 (random 192-bit nonce, AAD = `data/<chunk ID>`). The chunk ID is BLAKE3 keyed by a MAC key over the plaintext and is re-checked on every read. A pack ends with a sealed list of its chunks and their offsets, and is named by the keyed hash of all its bytes. |
| `index/<id>` | Encrypted lists of which pack holds each chunk, one per backup; prune folds them into one. Cached locally. |
| `data/<id[:2]>/<id>` | Only in storage made before 0.4: one sealed chunk per object, as above, listed in the index. |
| `snapshots/<id>` | Encrypted snapshot record: source, host, time, Merkle root, stats, database metadata, and the IDs of the chunked manifest. |
| `proofs/<digest>.json` | Signed attestations (public; they contain hashes and counts, never file names or data). |

Deduplication works across files and snapshots. Unchanged files (same size and mtime) reuse their chunk lists. Writes are lock-free. Prune deletes only unreferenced blobs older than a grace period, and refuses to run if any snapshot is unreadable.

## Configuration

| Variable / flag | Default | Purpose |
|---|---|---|
| `BP_DATA` / `--data` | `./backupproof-data` | Dashboard data folder (database, keys) |
| `BP_LISTEN` / `--listen` | `:8420` | Listen address |
| `BP_PUBLIC_URL` / `--public-url` | derived | Address other servers use; also settable in **Settings** |
| `BP_SECRET_KEY` | generated `secret.key` | 64 hex chars; encrypts stored passwords and keys |
| `BP_DOWNLOADS` / `--downloads` | `DATA/downloads` | Agent binaries served to the one-line installers |
| `--no-local-agent` | off | Disable the built-in "This server" agent |
| `BP_STATE` | `~/.backupproof` | Agent / CLI state folder |
| `BP_PASSWORD`, `BP_PASSWORD_FILE` | | Repository password for the CLI |
| `--concurrency` | `0` (adaptive) | `backup`, `restore`, `drill`, `check`: storage requests at once. `0` adapts between 4 and 32, `1` moves one chunk at a time |
| `--max-inflight` | `64` | Same commands: MiB of chunk data held in memory at once |
| `BP_SENTRY_DSN` | off | Send crash reports from `server` and `agent run` (and dashboard errors) to your own Sentry or GlitchTip project; see below |
| `BP_SENTRY_ENVIRONMENT` | `production` | Environment name on those reports |

### Error reporting (optional)

Off unless you set `BP_SENTRY_DSN`, and BackupProof contains no DSN of its own, so nothing is ever sent anywhere you didn't choose. When it is set, the server and agents report panics and internal (HTTP 500) errors, and the dashboard reports uncaught script errors through the server (the browser never contacts the tracker, so the CSP stays `'self'`). A report holds the error type, a scrubbed message, a code stack trace, the version and the OS. Request data, cookies, users, host names, IP addresses and local variables are never included, and the message has URLs, file paths, host names, addresses, e-mail addresses and anything that looks like a password, key or token replaced. There is no performance tracing or session replay. Dashboard reports are limited to 10 a minute.

### Transfers

Backups, restores, restore tests, second copies, zip downloads and health checks move chunks in parallel. The number of requests at once starts at 8 and adapts between 4 and 32: it grows while throughput rises and halves when the storage service throttles (429, 503, SlowDown) or latency doubles. Chunk data waiting in memory is capped (64 MiB by default). Failed requests are retried with jittered backoff, honouring `Retry-After`. Speed limits apply to all transfers of a server together. Health checks use at most 4 at once. Every chunk is still verified as before; only the speed changes. Per server, both settings are under **Servers → Change speed limits and time window → Advanced**.

### When the storage service has a bad moment

Cloud storage sometimes refuses a request for a while (HTTP 500 or 503). BackupProof keeps that apart from damaged data:

- Each request is tried up to 6 times over 15–30 seconds, and every retry is written to the job log.
- A chunk still refused after that is read again after 30, 60 and 90 seconds while the rest of the restore carries on.
- Only a failed authentication or content-hash check counts as **damaged**. Data the service still won't hand over is reported as **couldn't be read**: a restore test or health check that stops for that reason says *nothing was found damaged* and runs again within the hour, instead of warning that the backup may be unusable.
- Each failure has its own alert, closed only when the same kind of job succeeds again.

## Security model

- **Secrets at rest.** Repository passwords, storage and database credentials are encrypted in the dashboard database with a 256-bit key (`secret.key` or `BP_SECRET_KEY`). They are sent only to the agent holding the job lease.
- **Agents.** Each agent has its own Ed25519 attestation key and a long-lived token, stored hashed. The agent signs a challenge with its key to get a 15-minute session, renewed before it ends; the long-lived token alone is only good for starting a session, so a stolen token is useless without the key. The server checks every attestation's signature against the enrolled key, and that it describes the leased job's item, before ledgering it.
- **Transparency log and witnesses.** The ledger is published as a C2SP transparency log (`/log/`, private unless you make it public; it holds only entry hashes). Witnesses you run elsewhere with `backupproof witness` cosign each checkpoint only if it extends the last one they saw, so the dashboard can't rewrite or fork its history without them refusing. `backupproof proof verify-log` checks the signatures, cosignatures, consistency with an earlier checkpoint, and that a proof is in the log.
- **Accounts.** Argon2id password hashes, HttpOnly `SameSite=Strict` session cookies and CSRF tokens, optional two-factor sign-in (TOTP, with one-time recovery codes; a code can't be used twice). Changing a password needs the current one. Roles are admin, operator and auditor (read-only plus evidence). Anything that could give control of a server or show the contents of backed-up files is admin-only: restores, browsing and downloading backups, adding storage and choosing second copies, commands and hooks, custom restore-test commands, moving an item to another server, connecting servers, on-the-fly rclone remotes and previewing old backups. Every action, including sign-ins, is written to the same ledger as the proofs and shown on the Activity page.
- **Client accounts.** An account limited to a client can use only a fixed list of routes, each of which checks or filters by that client: its items, their jobs, proofs, alerts and printable report, its items' backups and the files in them, and its own restore requests (asking and cancelling; approving needs an administrator without a client). Everything else is refused, including proof files and evidence packs, which hold the shared ledger that names other items. It can never be an administrator.
- **API tokens.** Stored hashed, shown once, optionally expiring; a token never has more rights than its owner and can't manage people, tokens or two-factor sign-in.
- **Restores and copies.** Only backups with a signed proof for that item can be browsed, downloaded, restored or copied, and each is checked against the content root in that proof. A second copy is accepted only if its content root equals the original's. Restores never write into the dashboard's own data folder, and an in-place restore never follows a folder that is a symbolic link on disk (except root's own), so a link planted after the backup can't redirect it.
- **Alert secrets.** Bot tokens, routing keys and passwords for alert channels are never sent back to the browser.
- **Built-in agent.** It never backs up, imports from, or stores into the server's own data folder, even when asked to protect `/` or `C:\`.
- **Restores.** All writes go through an `os.Root` confined to the restore folder, and symlinks are created last, so a crafted snapshot can't write outside it.
- **Releases.** `SHA256SUMS` is signed with an offline-held minisign key, and the installer checks the signature before installing. See [Release signing](docs/SIGNING.md).
- **Web.** Strict CSP (`default-src 'self'`), `X-Frame-Options: DENY`, no third-party assets.
- **Error reports.** Off by default; see [Error reporting](#error-reporting-optional) for what an opted-in report can contain.
- **Restore-test sandboxes.** `--network none`, memory, CPU and PID limits with no swap, `no-new-privileges`, the database on tmpfs (or a throwaway disk volume when it's large), restored files mounted read-only, and the image recorded by digest.
- **Dashboard backups.** The dashboard's own backup includes its secret key, so that storage's recovery kit can rebuild the dashboard *and* read the passwords it holds for your other storage. Keep that kit as safe as the dashboard itself.
- **Ransomware.** Use S3 Object Lock in COMPLIANCE mode and storage credentials that cannot delete. Prune skips locked objects, and each backup keeps the lock moving forward on all data still in use, so data stored long ago and shared by new backups stays locked too. Run restore tests on a different server.

## Limits

What BackupProof doesn't do yet, or does with a limit worth knowing:

- **Database restore tests** load the database into memory when it is up to about 1 GB loaded (4 GB container limit), and onto a throwaway disk volume when larger (2 GB limit). A database needing more memory than that fails its restore test with a message saying the test ran out of room; raise **Database test memory** for that item.
- **Every restore test downloads the whole newest backup.** From storage that charges for downloads (Amazon S3, Google Cloud Storage) that costs money each time; each item's page shows the estimate. Run tests on a server next to the storage, test less often, or use storage with free downloads.
- **App tests** check up to 11 addresses of the restored app over HTTP. They can't sign in or click through it.
- **Recovering a lost dashboard** needs its own backup turned on (**Settings → Dashboard backup**). Without it, backups still restore from the command line, but accounts, items, schedules and the proof history are gone.
- **Databases** are backed up as logical dumps, except PostgreSQL with point-in-time recovery on, which is backed up as a copy of the whole database server's files (one database server per item, without extra tablespaces). Restoring those, and restoring any database to a moment, needs Docker on the server doing the restore.
- **Point-in-time recovery** reaches back as far as the oldest backup still kept inside its 7, 14 or 30 days, and to the newest copy of the change log, so up to 5, 15 or 60 minutes ago. MySQL and MariaDB events carry whole seconds, so everything in the second asked for is restored.

## Documentation

- [Getting started](docs/GETTING-STARTED.md): plain-language guide for non-technical users
- [Compatibility](docs/COMPATIBILITY.md): which old proofs and storage keep working, and how CI checks it
- [Release signing](docs/SIGNING.md): verifying downloads, rebuilding a release yourself, and how the signing key is kept and replaced
- [Security policy](SECURITY.md): how to report a vulnerability
- [Threat model](docs/THREAT-MODEL.md): what encryption, the storage format, the proof chain, the agent API and witnesses defend against, and what they don't
- [Audit scope](docs/AUDIT-SCOPE.md): for a security review: priorities, what's out of scope, what you get
- [Example item settings](examples/): PostgreSQL, MySQL in Docker, WordPress, SQLite, MongoDB, Docker Compose apps
- [Research notes](docs/RESEARCH.md): market and technical research behind the design
- [Changelog](CHANGELOG.md)

## Roadmap

Planned, not yet available. The order can change.

- **1.4: hosting panels.** Accounts on cPanel/WHM and HestiaCP found and protected one by one (files, databases, mail, DNS, cron jobs and panel settings), each panel account mapped to a client, and restored into the panel or onto a plain server. VPS panels (Virtualizor, SolusVM, VirtFusion) connect the agent when a VPS is created and map its owner to a client. CyberPanel, DirectAdmin, CloudPanel, aaPanel and Plesk follow as people ask.
- **Later, as people ask:** server groups and labels, bulk enrolment, staged agent upgrades, per-client storage and quotas, versioned API docs, single sign-on (OIDC/LDAP), MSSQL and Redis, Kubernetes volumes, Windows VSS snapshots.

## Contributing

Contributions are welcome. See [CONTRIBUTING.md](CONTRIBUTING.md) for setup, tests and the pull-request checklist.

## License

[MIT](LICENSE) © 2026 chmuzamil

---

<p align="center">Made by <a href="https://chaudhery.com"><b>Chaudhery Studio</b></a></p>
