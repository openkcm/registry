package connections

import "errors"

var (
	// ErrIncompleteSnapshot indicates valid fragments have been accumulated,
	// but the completion manifest or expected unique row count is not yet satisfied.
	ErrIncompleteSnapshot = errors.New("incomplete connections snapshot")

	ErrInvalidSchemaVersion    = errors.New("invalid schema_version")
	ErrInvalidLandscape        = errors.New("invalid landscape")
	ErrInvalidReportDate       = errors.New("invalid report_date")
	ErrInvalidSnapshotID       = errors.New("invalid snapshot_id")
	ErrInvalidObservedAt       = errors.New("invalid observed_at")
	ErrObservedAtDateMismatch  = errors.New("observed_at UTC date does not match report_date")
	ErrInvalidReportingRegions = errors.New("invalid reporting_regions")
	ErrInvalidRow              = errors.New("invalid snapshot row")
	ErrDuplicateTenant         = errors.New("duplicate globalTenantId")
	ErrRegionNotDeclared       = errors.New("row reporting_region not declared in reporting_regions")
	ErrInvalidManifest         = errors.New("invalid completion manifest")
	ErrDigestMismatch          = errors.New("snapshot digest mismatch")
	ErrRowCountMismatch        = errors.New("snapshot row count does not match expected_rows")
	ErrInvalidFragment         = errors.New("invalid snapshot fragment")
	ErrConflictingFragment     = errors.New("conflicting snapshot fragment")
	ErrInvalidMetricData       = errors.New("invalid OTLP snapshot metric data")
)
