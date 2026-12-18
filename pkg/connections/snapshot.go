package connections

import "time"

// SnapshotHeader holds observation identity metadata carried by every datapoint.
type SnapshotHeader struct {
	SchemaVersion string    `json:"schema_version"` //nolint:tagliatelle // wire contract uses snake_case
	Landscape     string    `json:"landscape"`
	ReportDate    string    `json:"report_date"` //nolint:tagliatelle // wire contract uses snake_case; YYYY-MM-DD (UTC)
	SnapshotID    string    `json:"snapshot_id"` //nolint:tagliatelle // wire contract uses snake_case; canonical lowercase RFC 4122 UUID
	ObservedAt    time.Time `json:"observed_at"` //nolint:tagliatelle // wire contract uses snake_case; UTC RFC3339Nano
}

// Row is one tenant's connection count attributed to its home reporting region.
type Row struct {
	GlobalTenantID  string `json:"globalTenantId"`
	ReportingRegion string `json:"reporting_region"` //nolint:tagliatelle // wire contract uses snake_case
	Connections     int64  `json:"connections"`
}

// CompletionManifest carries snapshot-level completeness and integrity metadata.
type CompletionManifest struct {
	ReportingRegions []string `json:"reporting_regions"` //nolint:tagliatelle // wire contract uses snake_case
	ExpectedRows     int64    `json:"expected_rows"`     //nolint:tagliatelle // wire contract uses snake_case
	Digest           string   `json:"digest"`
}

// SnapshotFragment represents rows and/or manifest decoded for one snapshot identity
// from a single OTLP request (or prepared as one outbound OTLP chunk).
type SnapshotFragment struct {
	SnapshotHeader

	Rows     []Row               `json:"rows"`
	Manifest *CompletionManifest `json:"manifest,omitzero"`
}

// Snapshot is a complete, validated daily observation.
type Snapshot struct {
	SnapshotHeader

	Rows     []Row              `json:"rows"`
	Manifest CompletionManifest `json:"manifest"`
}
