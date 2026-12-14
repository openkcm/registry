package connections

const (
	SchemaVersion          = "1"
	InstrumentationScope   = "github.com/openkcm/registry/pkg/connections"
	MetricSnapshot         = "kms.connections.snapshot"
	MetricSnapshotComplete = "kms.connections.snapshot.complete"

	AttributeSchemaVersion    = "schema_version"
	AttributeLandscape        = "landscape"
	AttributeReportDate       = "report_date"
	AttributeSnapshotID       = "snapshot_id"
	AttributeObservedAt       = "observed_at"
	AttributeGlobalTenantID   = "globalTenantId"
	AttributeReportingRegion  = "reporting_region"
	AttributeSnapshotDigest   = "snapshot_digest"
	AttributeReportingRegions = "reporting_regions"
)
