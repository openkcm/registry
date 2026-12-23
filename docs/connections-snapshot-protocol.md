# CY612 Connections Snapshot Protocol (`v1`)

Package `github.com/openkcm/registry/pkg/connections` defines the versioned wire contract used by Registry to publish daily CY612 logical-system connection snapshots over OTLP to `metering-collector`.

## Snapshot Model

A daily snapshot represents one immutable point-in-time observation of all eligible CMK tenants in a landscape for a single UTC `report_date` (`YYYY-MM-DD`):

- **1 row per eligible tenant:** Each `Row` carries `(globalTenantId, reporting_region, connections)` where `reporting_region` is the tenant's home `tenants.region`.
- **Explicit zeros:** Eligible tenants with zero active L1 key claims emit `connections: 0` in their home `reporting_region`. Recently terminated tenants within the grace window likewise emit `0`.
- **No cross-region synthetic rows:** Each `globalTenantId` appears at most once per snapshot. Configured `reporting_regions` with zero provisioned tenants are valid.
- **Empty population:** A snapshot with zero eligible tenants is represented explicitly by `rows: []`, `expected_rows: 0`, and a matching `digest`. Failure never fabricates `0`.

## OTLP Gauge Wire Format

Instrumentation scope: `github.com/openkcm/registry/pkg/connections` (version `"1"`).

### 1. Row Datapoints — `kms.connections.snapshot`

- **Type:** Integer Gauge (`pmetric.MetricTypeGauge`, `NumberDataPointValueTypeInt`, value `>= 0`).
- **Timestamp:** `observed_at` (UTC).
- **Attributes:**
  - `schema_version` (`string`, `"1"`)
  - `landscape` (`string`, non-empty, no `:`)
  - `report_date` (`string`, `YYYY-MM-DD`, must equal `observed_at` UTC date)
  - `snapshot_id` (`string`, canonical lowercase RFC 4122 UUID)
  - `observed_at` (`string`, UTC `RFC3339Nano`)
  - `globalTenantId` (`string`, non-empty, no `:`)
  - `reporting_region` (`string`, must belong to `reporting_regions`)

### 2. Completion Manifest — `kms.connections.snapshot.complete`

- **Type:** Integer Gauge (`pmetric.MetricTypeGauge`, `NumberDataPointValueTypeInt`, value = `expected_rows >= 0`).
- **Timestamp:** `observed_at` (UTC).
- **Attributes:**
  - `schema_version`, `landscape`, `report_date`, `snapshot_id`, `observed_at`
  - `snapshot_digest` (`string`, 64-char lowercase SHA-256 hex)
  - `reporting_regions` (`slice<string>`, non-empty, unique, sorted lexicographically)

## Chunking & Assembly

Large snapshots are split into bounded OTLP payloads via `EncodeSnapshotChunks(snapshot, maxDatapoints)` with at most `maxDatapoints` datapoints per request and the completion manifest placed in the final chunk.

Consumers decode incoming batches via `DecodeSnapshotFragments` and accumulate fragments per `snapshot_id` via `AssembleSnapshot`:

- Out-of-order chunks (rows-first or manifest-first) and identical duplicate deliveries are handled idempotently.
- Missing manifest or fewer than `expected_rows` unique rows returns `ErrIncompleteSnapshot`.
- Conflicting headers, conflicting rows for the same `globalTenantId`, conflicting manifests, excess rows, undeclared regions, non-integer/negative datapoints, or digest mismatches return permanent validation/conflict errors.

## Canonical Digest (`SHA-256`)

`CanonicalDigest` computes the lowercase hex SHA-256 over the compact UTF-8 JSON (no HTML escaping, no trailing newline) of:

```json
{
  "schema_version": "1",
  "landscape": "test",
  "report_date": "2026-12-09",
  "snapshot_id": "658b416d-1f4a-41d9-b70c-59a2442b0724",
  "observed_at": "2026-12-09T01:00:00Z",
  "reporting_regions": ["EU", "US"],
  "rows": [
    {"globalTenantId": "kms-11111111-1111-4111-8111-111111111111", "reporting_region": "EU", "connections": 1},
    {"globalTenantId": "kms-22222222-2222-4222-8222-222222222222", "reporting_region": "US", "connections": 0}
  ]
}
```

Where:
- `observed_at` is formatted as `header.ObservedAt.UTC().Format(time.RFC3339Nano)`.
- `reporting_regions` is sorted lexicographically.
- `rows` is sorted lexicographically by `globalTenantId` and serialized as `[]` (never `null`) when empty.
