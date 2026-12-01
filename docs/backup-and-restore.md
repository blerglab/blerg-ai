# Backup and restore

What state a Blerg install holds, how to back it up, and how to get it back. There are two
installs and they keep state in different places: the [desktop install](#desktop-install)
(Docker Compose plus a daemon on your machine) and the
[Kubernetes install](#kubernetes-install).

> The restore drill was executed on November 30, 2026, on macOS, Linux desktop, and
> Kubernetes, upgrading from v0.5.4 to v0.6.0-rc.7.

## What matters, in one paragraph

Three things hold everything: the **databases** (accounts, boards and cards, sessions, and every
stored credential in encrypted form), the **secrets** (above all `BLERG_CORE_LOCAL_KEY`, the key
that decrypts those credentials), and, on the desktop, the **daemon's small state on your
machine**. Images, the sandbox image, session containers and Jobs are rebuilt or recreated and
need no backup. A database backup without `BLERG_CORE_LOCAL_KEY` restores accounts and boards but
not credentials; a key without a database is useless. The board has a second key of the same
kind, `BLERG_BOARD_SECRET_KEY`, which encrypts each board's automation token in the board
database; without it those tokens are unreadable and must be minted and saved again (nothing
else is lost).

Treat backup files as secrets: `.env` and `blerg-secrets.json` hold every secret of the
install, and the SQL dumps hold encrypted credentials plus session and automation tokens. Write
them with `umask 077`, keep them off shared drives and out of git.

## What if `BLERG_CORE_LOCAL_KEY` is lost

There is no recovery. The key exists only in `install/desktop/.env` (desktop) or the
`blerg-secrets` Secret (Kubernetes); it is never stored in the database. Core still starts and
everything else works, but every stored credential (engine logins, GitHub and GitLab tokens)
is unreadable. Each person must sign in and enter them again on the **Settings** page, and any
board automation token has to be set again (**Run as me** in the board's settings, or paste one). Generating a replacement key
(`openssl rand -base64 32`) is enough to make credentials storable again, but it does not bring
the old ones back. Rotating the key is equally destructive in this version, so do not do it on a
whim ([`core/docs/CONFIG.md`](../core/docs/CONFIG.md)).

## Desktop install

### What state exists

| What | Where | Back up? |
|---|---|---|
| Databases `blerg_core`, `blerg_board`, `blerg_runner` in one Postgres 16 (user `blerg`) | Docker volume behind the `postgres` service (`blerg-desktop-postgres` in `install/desktop/docker-compose.yml`) | **Yes**, with `pg_dump` |
| `install/desktop/.env`: `BLERG_CORE_LOCAL_KEY`, the service keys, the daemon token, ports, and your Claude OAuth token if you gave one | `install/desktop/.env` (mode 0600) | **Yes.** It is the only copy of the key |
| Daemon settings, such as the repos folder you chose | `~/.blerg-runner-daemon/settings.json` (or `$BLERG_RUNNER_DAEMON_STATE_DIR/settings.json`) | Yes, it is tiny. Without it the daemon falls back to `BLERG_RUNNER_REPOS_ROOT` from `.env` |
| Desktop credential | `~/.blerg-runner-daemon/desktop-credential.json` (or `$BLERG_RUNNER_DAEMON_STATE_DIR/desktop-credential.json`) | Yes, if present; it contains a personal credential |
| The daemon's plugin workshop (always-on plugins installed for sessions) | `~/.blerg-runner-daemon/plugins/` | No. It is a cache the daemon rebuilds from the marketplaces on the next launch |
| Session recovery records (they carry session tokens) | `<repos root>/.blerg-runner/sessions/` | Optional. Only useful together with a database restored from the same moment |
| Runner data: uploaded agent-config bundles, published mockups, files agents published (`artifacts/`) | Docker volume `blerg-desktop-runner-data`, mounted at `/data` in the runner | Back it up to keep published and uploaded files: they cannot be regenerated, and without the volume the Files panel still lists them but they cannot be downloaded |
| Your repositories | the repos root | They are yours, and in git. Back them up the way you back up any code |
| The sandbox image `blerg-runner-sandbox:latest`, the three `desktop-blerg-*` images | Docker | No. `./blerg-up.sh` rebuilds them |

The Postgres password on the desktop is the fixed development value `blerg`; the database is not
published on a host port, so it is not part of the secrets to protect. Volume names are prefixed
with the Compose project name (`desktop`, from the directory), so the full name is usually
`desktop_blerg-desktop-postgres`; `docker volume ls` shows yours.

### Back up

Run from `install/desktop`. Stopping the three services first makes the three dumps describe the
same moment; skip that line for a quick backup of a running stack.

```bash
(
set -euo pipefail
umask 077
dir="$HOME/blerg-backup-$(date +%F)"; mkdir -p "$dir"; chmod 700 "$dir"

docker compose stop blerg-core blerg-board blerg-runner     # optional, for a consistent set
for db in blerg_core blerg_board blerg_runner; do
  docker compose exec -T postgres pg_dump -U blerg -d "$db" > "$dir/$db.sql"
  tail -n 10 "$dir/$db.sql" | grep -Fq -- "-- PostgreSQL database dump complete"
done
docker compose start blerg-core blerg-board blerg-runner

cp .env "$dir/env"
state="${BLERG_RUNNER_DAEMON_STATE_DIR:-$HOME/.blerg-runner-daemon}"
if [ -f "$state/settings.json" ]; then cp "$state/settings.json" "$dir/daemon-settings.json"; fi
if [ -f "$state/desktop-credential.json" ]; then cp "$state/desktop-credential.json" "$dir/desktop-credential.json"; fi

# Optional: the runner's data volume (find the exact name with `docker volume ls`).
archive="$(mktemp "$dir/.runner-data.XXXXXX")"
docker run --rm -v desktop_blerg-desktop-runner-data:/data:ro \
  debian:bookworm-slim tar czf - -C /data . > "$archive"
mv -f "$archive" "$dir/runner-data.tgz"

ls -l "$dir"
)
```

`-T` matters: without it Compose allocates a terminal and the dump can pick up carriage
returns. **Checkpoint:** `blerg_core.sql`, `blerg_board.sql` and `blerg_runner.sql` are all
larger than a few kilobytes and `env` is present. Each dump is checked for the
`-- PostgreSQL database dump complete` marker near its end; any failed dump or missing marker
ends the backup with a nonzero status. If a dump fails after the services were stopped, restart
them with `docker compose start blerg-core blerg-board blerg-runner`.

The daemon token lives in `.env` and is baked into the installed daemon service, so restoring
the same `.env` keeps that service valid.

### Restore

The idea: bring `.env` back first, so the stack reuses the same secrets (above all the key), then
load the databases while no service is connected, then start everything. Run from
`install/desktop` on the machine you are restoring to, with the repository checked out.

1. Put the secrets back.

   ```sh
   cp "$dir/env" .env && chmod 600 .env
   state="${BLERG_RUNNER_DAEMON_STATE_DIR:-$HOME/.blerg-runner-daemon}"
   mkdir -p "$state" && chmod 700 "$state"
   if [ -f "$dir/daemon-settings.json" ]; then cp "$dir/daemon-settings.json" "$state/settings.json" && chmod 600 "$state/settings.json"; fi
   if [ -f "$dir/desktop-credential.json" ]; then cp "$dir/desktop-credential.json" "$state/desktop-credential.json" && chmod 600 "$state/desktop-credential.json"; fi
   ```

2. Start only Postgres. On a new volume its init script creates the three empty databases; on a
   machine that already ran Blerg, stop the services and recreate the databases as below.

   ```sh
   docker compose stop blerg-core blerg-board blerg-runner 2>/dev/null || true
   docker compose up -d --wait postgres
   for db in blerg_core blerg_board blerg_runner; do
     docker compose exec -T postgres psql -U blerg -d postgres \
       -c "DROP DATABASE IF EXISTS $db WITH (FORCE)" \
       -c "CREATE DATABASE $db OWNER blerg"
   done
   ```

3. Load the dumps.

   ```sh
   for db in blerg_core blerg_board blerg_runner; do
     docker compose exec -T postgres psql -v ON_ERROR_STOP=1 -U blerg -d "$db" < "$dir/$db.sql"
   done
   ```

   Then give the plugin marketplace policy a new identity, so desktops and pods accept the next
   change an admin makes after the restore (they keep the highest revision they have seen):

   ```sh
   docker compose exec -T postgres psql -U blerg -d blerg_core \
     -c "UPDATE plugin_marketplace_policy SET policy_id=gen_random_uuid() WHERE singleton;"
   ```

4. Optional: the runner data volume.

   ```sh
   docker volume create desktop_blerg-desktop-runner-data
   docker run --rm -v desktop_blerg-desktop-runner-data:/data -v "$dir":/backup \
     debian:bookworm-slim tar xzf /backup/runner-data.tgz -C /data
   ```

5. Start everything. The script reuses your `.env`, rebuilds the images, runs any newer database
   migrations on boot and reinstalls or restarts the daemon.

   ```sh
   ./blerg-up.sh
   ```

6. Check it worked: see [the drill](#restore-drill-checklist).

Restoring the daemon's session recovery records is only worth doing when the databases come from
the same moment; leave `<repos root>/.blerg-runner/` alone otherwise. A record whose session the
database no longer knows is simply not recovered.

A fresh machine with no backup, but with the key in hand, is the same procedure minus the
dumps: put `.env` back and run `./blerg-up.sh`. You get a new, empty install that can read
nothing that was stored before, so this is only useful for the key.

## Kubernetes install

The Kubernetes procedure is in [`install/k8s/README.md`](../install/k8s/README.md#backup-restore-and-uninstall),
and [`install/k8s/AGENT-INSTALL.md`](../install/k8s/AGENT-INSTALL.md) asks for the same backup
before an upgrade. This section is the same procedure, plus what those pages leave out. Every
command uses namespace `blerg`, the Postgres StatefulSet pod `postgres-0` and user `blerg`, as
in `install/k8s/postgres-statefulset.yaml`.

### What state exists

| What | Where | Back up? |
|---|---|---|
| Databases `blerg_core`, `blerg_board`, `blerg_runner` | PVC `postgres-data-postgres-0` in `blerg` (5Gi) | **Yes**, with `pg_dump` (or a volume snapshot if your StorageClass offers one) |
| `blerg-secrets`: `BLERG_CORE_LOCAL_KEY`, `POSTGRES_PASSWORD`, the service keys, the daemon token | Secret in namespace `blerg` | **Yes.** Losing `POSTGRES_PASSWORD` locks the components out of the database |
| `blerg-runner-agent`: the daemon token and any engine credential you pinned in `.env` | Secret in namespace `blerg-runner-sessions` | Only if you pinned credentials or manage it yourself (`AGENT_SECRET_EXTERNAL`). Otherwise the next `deploy.sh` recreates it |
| `install/k8s/.env`: `REGISTRY`, `TAG`, `DOMAIN` and any `SECRET_*` pins | your checkout, not the cluster | Yes, it is small |
| Runner data (agent-config bundles, mockups, files agents published and files you uploaded) | PVC `blerg-runner-data` in `blerg` (10Gi), at `/data` in the runner | Yes, to keep those files: a volume snapshot (see below). Without it the Files panel still lists them, marked "no longer available", but they cannot be opened or downloaded |
| Session Jobs, their per-session Secrets, the images | cluster and registry | No |

### Back up

Run from the repository root.

```bash
(
set -euo pipefail
umask 077
dir="$HOME/blerg-backup-$(date +%F)"; mkdir -p "$dir"; chmod 700 "$dir"
for db in blerg_core blerg_board blerg_runner; do
  kubectl -n blerg exec postgres-0 -- pg_dump -U blerg -d "$db" > "$dir/$db.sql"
  tail -n 10 "$dir/$db.sql" | grep -Fq -- "-- PostgreSQL database dump complete"
done
kubectl -n blerg get secret blerg-secrets -o json \
  | jq 'del(.metadata.resourceVersion, .metadata.uid, .metadata.creationTimestamp, .metadata.managedFields, .metadata.annotations)' \
  > "$dir/blerg-secrets.json"

# Only if you pinned engine credentials or manage this Secret yourself:
kubectl -n blerg-runner-sessions get secret blerg-runner-agent -o json \
  | jq 'del(.metadata.resourceVersion, .metadata.uid, .metadata.creationTimestamp, .metadata.managedFields, .metadata.annotations)' \
  > "$dir/blerg-runner-agent.json"

if [ -f install/k8s/.env ]; then cp install/k8s/.env "$dir/k8s-env"; fi
ls -l "$dir"
)
```

**Checkpoint:** every file is non-empty and `-rw-------`. `blerg-secrets.json` holds every
secret of the install in base64, so store it like a password vault.

The runner's files (PVC `blerg-runner-data`) are not in that directory: the runner image has no
shell or `tar` to copy them out with. Take a volume snapshot if your StorageClass supports one,
or copy `/data` from a helper pod that mounts the claim while the runner is scaled to 0.

### Restore

Restore the Secret **before** the first `deploy.sh` run, which then reuses it rather than
generating new values, and the databases before anyone uses the stack. Run from `install/k8s`.

```sh
kubectl create namespace blerg
kubectl apply -f "$dir/blerg-secrets.json"
if [ -f "$dir/k8s-env" ]; then cp "$dir/k8s-env" .env; fi
./deploy.sh
kubectl -n blerg scale deploy/blerg-core deploy/blerg-board deploy/blerg-runner --replicas=0
kubectl -n blerg wait --for=delete pod -l 'app in (blerg-core,blerg-board,blerg-runner)' --timeout=120s
for db in blerg_core blerg_board blerg_runner; do
  kubectl -n blerg exec postgres-0 -- psql -U blerg -d postgres \
    -c "DROP DATABASE IF EXISTS $db" -c "CREATE DATABASE $db"
  kubectl -n blerg exec -i postgres-0 -- psql -v ON_ERROR_STOP=1 -U blerg -d "$db" < "$dir/$db.sql"
done
# New marketplace policy identity, so holders accept the next admin change (see core/docs/CONFIG.md).
kubectl -n blerg exec postgres-0 -- psql -U blerg -d blerg_core \
  -c "UPDATE plugin_marketplace_policy SET policy_id=gen_random_uuid() WHERE singleton;"
kubectl -n blerg scale deploy/blerg-core deploy/blerg-board deploy/blerg-runner --replicas=1
```

`deploy.sh` creates the `blerg-runner-agent` Secret again on its own; if you keep it yourself,
`kubectl apply -f "$dir/blerg-runner-agent.json"` before deploying. If the namespace already
holds a working install you are rolling back, skip `create namespace`, and take a fresh backup
first.

## Restore drill checklist

Do this on a scratch machine or a scratch namespace, never on the live install, and record the
date you last did it.

1. Take a backup as above and copy the backup directory to the scratch machine.
2. On the scratch machine, with nothing running (`docker compose down -v` in `install/desktop`,
   or a new namespace), restore with the steps above.
3. Sign in with an existing account and password. **Expect** success, not the first-run
   **Create your account** page: if `/login` sends you to `/setup`, or says the install isn't set
   up yet, or core logs that it is not set up yet, the database did not load.
4. Open **Settings**. **Expect** your stored credentials to show as connected. If they do not,
   the key in the restored `.env` or Secret is not the one they were encrypted with.
5. Open a board and check that cards and columns are there.
6. Open **Runner**: past sessions are listed, and a new **Launch** starts and reaches idle.
   On the desktop the daemon shows as connected.
7. Write down what you had to fix, and update this page.
