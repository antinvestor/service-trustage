# Release notes: step authentication and webhook idempotency

These notes cover PR #126, the fixes for the v0.6.3 regressions in workflow-step HTTP calls and webhook ingress, and the security hardening that came out of review.

## Configuration you must set

| Variable | Default | What to set |
|---|---|---|
| `TRUSTAGE_SERVICE_AUTH_HOSTS` | empty | Exact hosts (`host` or `host:port`) that `http.request` / `webhook.call` steps with `auth: {mode: service}` may send trustage's token to. Also used by `connect.call` workflow endpoints. Empty refuses `mode: service`. |
| `TRUSTAGE_IMPLICIT_SERVICE_AUTH_TRUSTED_HOSTS` | `false` | Set `true` for one release if old workflows call allowlisted hosts without `auth.mode`. Removed in the following release. |
| `TRUSTAGE_CONNECT_ROUTES` | — | Base URLs must now use DNS hosts. An IP-literal route stops the service at start-up. |

## Behaviour changes

- **Steps send no platform token by default.** `http.request` and `webhook.call` send only `auth_header`, `headers.Authorization` or `api_key`. Use `auth: {mode: service}` with the host in `TRUSTAGE_SERVICE_AUTH_HOSTS` to send trustage's token.
- **connect.call token scope.** The token goes only to calls under an operator route (same scheme, host and port, and a path below `<base>/<route prefix>`), or to `TRUSTAGE_SERVICE_AUTH_HOSTS` entries. A workflow `endpoint` elsewhere is called without it.
- **connect.call never follows redirects.** A 3xx fails the step as `CONNECT_REDIRECT_REFUSED`.
- **Trusted host names are stricter.** These names are no longer trusted (`TRUSTAGE_URL_TRUSTED_HOST_SUFFIXES`) and are rejected in `TRUSTAGE_SERVICE_AUTH_HOSTS` and `TRUSTAGE_CONNECT_ROUTES`:
  - names with an **all-digit label**, such as a Kubernetes namespace named `123` (`svc.123.svc`);
  - names with a **`0x` + hex label** (`0xdeadbeef.ns.svc`);
  - names with a label starting or ending in `-`;
  - IP literals, including IPv6 literals with a zone;
  - a bare `svc`.

  Rename such namespaces or Services, or reach them through a DNS name that complies. Labels such as `deadbeef`, `0abc` and a bare `0x` are still accepted.
- **More IPv6 egress blocked.** IPv4-compatible, Teredo and local-use NAT64 addresses are always blocked. NAT64 (`64:ff9b::/96`) and 6to4 (`2002::/16`) addresses are blocked when the IPv4 address they embed is private.
- **Webhook idempotency.**
  - A missing `Idempotency-Key` is stored as NULL, so keyless webhooks no longer fail with a 500.
  - Keys are namespaced as `webhook:<id>:<key>`.
  - A redelivery returns 202 with the first event's id.
  - Idempotency lookups are scoped to the caller's tenant and partition in trustage and in formstore.

## Migrations and rollout

Both swaps run in the setup Job. They build the new index with `CREATE UNIQUE INDEX CONCURRENTLY`, wait until it is valid, and only then drop the old one, so the table always has one of the two unique indexes.

- **One run at a time.** Runs serialise on a row in a new bookkeeping table, `pgindex_leases` (no tenant data), taken with a single upsert. Unlike a session advisory lock, this works through PgBouncer transaction pooling. An overlapping setup Job waits for the lease and then finds the swap done. A crashed run's lease expires after its timeout plus 2 minutes.
- **Timeout.** Each swap is bounded by 30 minutes by default. Override with `MIGRATION_INDEX_SWAP_TIMEOUT` (a Go duration, e.g. `90m`). An invalid or non-positive value is logged as a warning and the default is used. On timeout the build is cancelled on the server, the Job fails with an error naming the index, the old index stays, and re-running the Job finishes the swap.
- **Crashed or stopped runs.** A Job killed mid-swap leaves its lease until it expires, up to the timeout plus 2 minutes (about 32 minutes by default). A setup Job started in that window waits for the lease and proceeds once it expires; if its own timeout ends first, re-run it. Migrations run under Frame's service context, which is cancelled on SIGTERM, so a Job stopped normally releases its lease at once. Other callers of `pgindex.Swap` must cancel its context on SIGTERM too. A lease that cannot be released is logged and expires on its own.
- **One migration role.** `pg_stat_progress_create_index` only shows builds started by the caller's own role, unless the caller is in `pg_read_all_stats`. Run every setup Job as the same migration role. A build by another role would look like a failed leftover.
- **Leftovers.** An INVALID new index left by a failed build is dropped and rebuilt only when no build of it is in progress, confirmed on two observations at least a second apart. This needs `track_activities` (on by default). If it is off, the Job fails rather than dropping anything; drop the INVALID index by hand once no build is running, then re-run.

### trustage `event_log`

`idx_el_idempotency_tenant` is replaced by `idx_el_idempotency_key` (tenant, partition, key, skipping NULL and `''`). Rows that old pods write with `''` during the rollout stay valid.

### formstore `form_submissions` rollout window

`idx_fs_idempotency` (unique per tenant) is replaced by `idx_fs_idempotency_partition` (unique per tenant and partition).

- Until the new pods run, old formstore pods look up idempotency keys across the whole tenant. A retry from another partition with the same key may still be matched to the first partition's submission. This is the old behaviour, and it ends when the old pods are gone.
- Between the swap and the end of the rollout, old pods can insert the same key in two partitions of one tenant: the old tenant-wide index is gone and they do not scope their lookup. Each partition then keeps its own submission. That is the intended new behaviour, not a conflict.
- New pods running before the swap still see the tenant-wide index. A same-key submission from a second partition then fails with a unique violation until the setup Job completes. Run the setup Job before rolling out the new formstore pods.
