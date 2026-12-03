# octopus-dl

A one-shot downloader for Octopus Energy electricity and gas consumption data.
It fetches half-hourly consumption from the Octopus API and upserts it into a
PostgreSQL `usages` table.

This was lifted out of the `scheduler` service so it can be run as a plain
cron-style one-shot job (e.g. a systemd timer on NixOS) instead of a long-lived
container.

## Configuration

Configure via a `.env` file in the working directory (see `.env.example`) or
the process environment. A missing `.env` file is not an error.

| Variable          | Required | Description                                | Default     |
| ----------------- | -------- | ------------------------------------------ | ----------- |
| `DB_HOST`         | no       | PostgreSQL host (or unix socket directory) | `localhost` |
| `DB_PORT`         | no       | PostgreSQL port                            | `5432`      |
| `DB_USER`         | yes      | PostgreSQL user                            |             |
| `DB_PASSWORD`     | no       | PostgreSQL password (omit for peer auth)   |             |
| `DB_NAME`         | yes      | PostgreSQL database                        |             |
| `DB_SSLMODE`      | no       | PostgreSQL SSL mode                        | `disable`   |
| `OCTOPUS_API_KEY` | yes      | Octopus Energy API key                     |             |

The meter point numbers (MPAN and MPRN) and meter serial numbers are read from
the `octopus_meters` table at the start of each run (see
[Database](#database)), so changing a meter needs no rebuild. Both fuels are
fetched from `api.oegb-kraken.energy`, the host Octopus is moving its API to.

## Usage

### Daily download (default)

With no arguments, it fetches the 14 UTC calendar days ending at today's UTC
midnight, for electricity and then gas, and upserts the readings into the
`usages` table:

```sh
./octopus-dl
```

The range is fetched in 48-hour chunks: seven requests per fuel, 14 per run.
Each run covers 14 days rather than one because Octopus can publish or correct
readings several days late. A row that already exists is updated with the
latest consumption, and an empty response never deletes stored readings.

A failed chunk stops the run for that fuel, but the other fuel is still
downloaded. The same goes for a fuel with no usable row in `octopus_meters`:
it fails before any request is made, and the other fuel carries on. The next
run covers the same dates again. Gaps or corrections older than 14 days need a
backfill.

### Backfill

To re-fetch a historical window (chunked into 48h requests), pass UTC
timestamps:

```sh
./octopus-dl -backfill-from 2026-04-10T00:00:00Z -backfill-to 2026-04-20T00:00:00Z -backfill-type both
```

`-backfill-type` accepts `electricity`, `gas`, or `both` (default `both`).

### Manual trigger endpoint

Pass `-listen-addr` to keep the downloader running as a small HTTP service
instead of exiting after one run:

```sh
./octopus-dl -listen-addr 127.0.0.1:8790
```

`-listen-addr` cannot be combined with any of the backfill flags.

`POST /run` with an empty body or `{}` performs the full daily download and
responds only when it has finished. That is 14 upstream requests, so give the
client a long timeout. To re-fetch a historical window instead, send JSON with
RFC3339 UTC bounds and an optional usage type (default `both`):

```sh
curl --fail-with-body --max-time 600 -X POST http://127.0.0.1:8790/run \
  -H 'Content-Type: application/json' \
  --data '{"period_from":"2026-08-24T00:00:00Z","period_to":"2026-08-31T00:00:00Z","usage_type":"gas"}'
```

`usage_type` accepts `electricity`, `gas`, or `both`.

| Status | Meaning |
| ------ | ------- |
| `200`  | The run finished. The body is `{"status":"completed"}`. |
| `400`  | Invalid JSON, an unknown field, a missing or invalid bound, `period_from` not before `period_to`, or an unrecognised `usage_type`. |
| `409`  | Another run is in progress, in this process or in any other process holding the lock (see [Behaviour](#behaviour)). |
| `413`  | The request body is larger than 8KiB. |
| `502`  | The download or a database write failed. The details are only in the service log. |

`GET /healthz` returns `204 No Content`.

The endpoint has no built-in authentication. Bind it to loopback, or put it
behind a reverse proxy or on a private network that only trusted clients can
reach.

## Behaviour

- **One run at a time.** Every run takes the PostgreSQL advisory lock with key
  `4291410001` for its duration. One-shot runs (daily or backfill) and endpoint
  runs share the lock, so they cannot overlap each other. A one-shot run that
  finds the lock taken exits non-zero with an "already running" error; an
  endpoint request gets `409`.
- **Exit status.** A one-shot run exits `0` on success and `1` if the run
  fails. Invalid flags exit `2` before anything is loaded or connected.
- **Timeouts and retries.** An API request is attempted up to three times, and
  each attempt times out after 30 seconds. Transport errors, `429` and `5xx`
  responses are retried; any other non-200 status fails the chunk at once.
- **Pagination.** A 48-hour chunk holds 96 half-hourly readings and each
  request asks for a page of 500. A response that still points at a further
  page fails the chunk instead of being stored as if it were complete.
- **Audit trail.** Every attempt that gets a response writes one row to
  `octopus_api_responses` with the URL, status code and response body (cut off
  at 4MB). A request that never got a response is recorded too, with
  `status_code` 0 and `transport_error` set.

## Database

All three tables must already exist. The program does not create or migrate
them. Without `octopus_api_responses` the first API request of a run fails, and
without `octopus_meters` no request is made at all.

```sql
CREATE TABLE IF NOT EXISTS usages (
  consumption double precision NOT NULL,
  interval_start timestamptz NOT NULL,
  interval_end timestamptz NOT NULL,
  usage_type text NOT NULL,
  PRIMARY KEY (interval_start, usage_type)
);

CREATE TABLE IF NOT EXISTS octopus_api_responses (
  id bigserial PRIMARY KEY,
  requested_at timestamptz NOT NULL,
  usage_type text NOT NULL,
  request_url text NOT NULL,
  status_code integer NOT NULL, -- 0 when no HTTP response was received
  body text NOT NULL,
  body_sha256 text NOT NULL,
  transport_error text
);

CREATE TABLE IF NOT EXISTS octopus_meters (
  usage_type text PRIMARY KEY, -- 'electricity' or 'gas'
  meter_point text NOT NULL,   -- MPAN for electricity, MPRN for gas
  serial_number text NOT NULL
);
```

`octopus_meters` says which meter to download for each fuel. The program only
reads it, so add one row per fuel yourself, with your own values in place of
these placeholders:

```sql
INSERT INTO octopus_meters (usage_type, meter_point, serial_number) VALUES
  ('electricity', '1234567890123', '00A0000000'),
  ('gas', '1234567890', '00G0000000');
```

A fuel with no row, or with a blank value, fails with an error naming the
table. Leave a fuel's row out only if you always run with `-backfill-type` set
to the other fuel; the daily download reports the missing fuel as a failure.

`octopus_api_responses` gets one row per API response, holding the response
body: 14 rows per daily run, plus one for each retried attempt. Nothing prunes
it, so delete old rows yourself if its size matters.

The database role needs:

```sql
GRANT SELECT, INSERT, UPDATE ON usages TO octopus_writer;
GRANT SELECT, INSERT ON octopus_api_responses TO octopus_writer;
GRANT USAGE ON SEQUENCE octopus_api_responses_id_seq TO octopus_writer;
GRANT SELECT ON octopus_meters TO octopus_writer;
```

On the first two tables `SELECT` is needed because the upsert reads the
incoming row in its `ON CONFLICT ... DO UPDATE` clause and the audit insert
uses `RETURNING id`.

## Build and test

```sh
go test ./...
CGO_ENABLED=0 go build -o octopus-dl .
```

The required Go version is the `go` directive in `go.mod`. The tests use an
in-memory SQLite database, so they need cgo and a C compiler but no PostgreSQL
server. The binary itself does not need cgo and builds with `CGO_ENABLED=0`.

## Docker

```sh
docker build -t octopus-dl .
docker run --rm --env-file .env octopus-dl
```

The image sets `CMD`, not `ENTRYPOINT`, so passing flags means giving the whole
command:

```sh
docker run --rm --env-file .env octopus-dl \
  /app/octopus-dl -backfill-from 2026-04-10T00:00:00Z -backfill-to 2026-04-20T00:00:00Z
```

To run the manual trigger endpoint, listen on all interfaces inside the
container and publish the port on the host's loopback address. The host-side
publish address is what limits who can reach it:

```sh
docker run --rm --env-file .env -p 127.0.0.1:8790:8790 octopus-dl \
  /app/octopus-dl -listen-addr :8790
```

A plain `docker build` skips the test stage. To run the tests with the image's
toolchain:

```sh
docker build --target test .
```
