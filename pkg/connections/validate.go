package connections

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"
)

const (
	reportDateLayout = "2006-01-02"
	sha256HexLen     = 64
)

// ValidateContent checks header fields, non-empty unique reportingRegions,
// unique GlobalTenantID per row, Row.ReportingRegion membership in reportingRegions,
// non-negative Connections, and UTC date agreement between ReportDate and ObservedAt.
// It does not check Manifest.ExpectedRows or Manifest.Digest.
func ValidateContent(header SnapshotHeader, reportingRegions []string, rows []Row) error {
	if err := validateHeader(header); err != nil {
		return err
	}

	regionSet, err := validateReportingRegions(reportingRegions)
	if err != nil {
		return err
	}

	seenTenants := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		if err := validateRow(row); err != nil {
			return err
		}
		if _, ok := regionSet[row.ReportingRegion]; !ok {
			return fmt.Errorf("%w: %q", ErrRegionNotDeclared, row.ReportingRegion)
		}
		if _, dup := seenTenants[row.GlobalTenantID]; dup {
			return fmt.Errorf("%w: %q", ErrDuplicateTenant, row.GlobalTenantID)
		}
		seenTenants[row.GlobalTenantID] = struct{}{}
	}

	return nil
}

// ValidateSnapshot runs CanonicalDigest and verifies Manifest.ExpectedRows == int64(len(Rows))
// and Manifest.Digest == computedDigest.
func ValidateSnapshot(snapshot Snapshot) error {
	if err := validateDigestFormat(snapshot.Manifest.Digest); err != nil {
		return err
	}

	digest, err := CanonicalDigest(snapshot)
	if err != nil {
		return err
	}

	if snapshot.Manifest.ExpectedRows != int64(len(snapshot.Rows)) {
		return fmt.Errorf("%w: expected %d, got %d", ErrRowCountMismatch, snapshot.Manifest.ExpectedRows, len(snapshot.Rows))
	}

	if snapshot.Manifest.Digest != digest {
		return fmt.Errorf("%w: expected %s, computed %s", ErrDigestMismatch, snapshot.Manifest.Digest, digest)
	}

	return nil
}

func validateHeader(header SnapshotHeader) error {
	if header.SchemaVersion != SchemaVersion {
		return fmt.Errorf("%w: %q", ErrInvalidSchemaVersion, header.SchemaVersion)
	}
	if err := validateLandscape(header.Landscape); err != nil {
		return err
	}
	if err := validateReportDate(header.ReportDate); err != nil {
		return err
	}
	if err := validateSnapshotID(header.SnapshotID); err != nil {
		return err
	}
	return validateObservedAt(header.ObservedAt, header.ReportDate)
}

func validateLandscape(landscape string) error {
	if landscape == "" || strings.TrimSpace(landscape) != landscape || strings.Contains(landscape, ":") {
		return fmt.Errorf("%w: %q", ErrInvalidLandscape, landscape)
	}
	return nil
}

func validateReportDate(reportDate string) error {
	parsedDate, err := time.Parse(reportDateLayout, reportDate)
	if err != nil || parsedDate.Format(reportDateLayout) != reportDate {
		return fmt.Errorf("%w: %q", ErrInvalidReportDate, reportDate)
	}
	return nil
}

func validateSnapshotID(snapshotID string) error {
	parsedUUID, err := uuid.Parse(snapshotID)
	if err != nil || parsedUUID == uuid.Nil() || parsedUUID.String() != snapshotID {
		return fmt.Errorf("%w: %q", ErrInvalidSnapshotID, snapshotID)
	}
	return nil
}

func validateObservedAt(observedAt time.Time, reportDate string) error {
	if observedAt.IsZero() {
		return fmt.Errorf("%w: zero timestamp", ErrInvalidObservedAt)
	}
	if observedAt.UTC().Format(reportDateLayout) != reportDate {
		return fmt.Errorf(
			"%w: observed_at=%s report_date=%s",
			ErrObservedAtDateMismatch,
			observedAt.UTC().Format(time.RFC3339Nano),
			reportDate,
		)
	}
	return nil
}

func validateReportingRegions(regions []string) (map[string]struct{}, error) {
	if len(regions) == 0 {
		return nil, fmt.Errorf("%w: must not be empty", ErrInvalidReportingRegions)
	}

	regionSet := make(map[string]struct{}, len(regions))
	for _, r := range regions {
		if r == "" || strings.TrimSpace(r) != r {
			return nil, fmt.Errorf("%w: blank region %q", ErrInvalidReportingRegions, r)
		}
		if _, dup := regionSet[r]; dup {
			return nil, fmt.Errorf("%w: duplicate region %q", ErrInvalidReportingRegions, r)
		}
		regionSet[r] = struct{}{}
	}

	return regionSet, nil
}

func validateRow(row Row) error {
	if row.GlobalTenantID == "" || strings.TrimSpace(row.GlobalTenantID) != row.GlobalTenantID || strings.Contains(row.GlobalTenantID, ":") {
		return fmt.Errorf("%w: invalid globalTenantId %q", ErrInvalidRow, row.GlobalTenantID)
	}

	if row.ReportingRegion == "" || strings.TrimSpace(row.ReportingRegion) != row.ReportingRegion {
		return fmt.Errorf("%w: invalid reporting_region %q", ErrInvalidRow, row.ReportingRegion)
	}

	if row.Connections < 0 {
		return fmt.Errorf("%w: negative connections %d for tenant %q", ErrInvalidRow, row.Connections, row.GlobalTenantID)
	}

	return nil
}

func validateManifest(manifest CompletionManifest) (map[string]struct{}, error) {
	regionSet, err := validateReportingRegions(manifest.ReportingRegions)
	if err != nil {
		return nil, err
	}

	if manifest.ExpectedRows < 0 {
		return nil, fmt.Errorf("%w: negative expected_rows %d", ErrInvalidManifest, manifest.ExpectedRows)
	}

	if err := validateDigestFormat(manifest.Digest); err != nil {
		return nil, err
	}

	return regionSet, nil
}

func validateDigestFormat(digest string) error {
	if len(digest) != sha256HexLen {
		return fmt.Errorf("%w: digest must be %d lowercase hex characters", ErrInvalidManifest, sha256HexLen)
	}

	for i := range len(digest) {
		c := digest[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("%w: digest contains non-lowercase-hex character", ErrInvalidManifest)
		}
	}

	return nil
}

func headersEqual(a, b SnapshotHeader) bool {
	return a.SchemaVersion == b.SchemaVersion &&
		a.Landscape == b.Landscape &&
		a.ReportDate == b.ReportDate &&
		a.SnapshotID == b.SnapshotID &&
		a.ObservedAt.Equal(b.ObservedAt)
}

func manifestsEqual(a, b CompletionManifest) bool {
	if a.ExpectedRows != b.ExpectedRows || a.Digest != b.Digest {
		return false
	}
	aRegions := sortedCopyStrings(a.ReportingRegions)
	bRegions := sortedCopyStrings(b.ReportingRegions)
	return slices.Equal(aRegions, bRegions)
}

func sortedCopyStrings(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	slices.Sort(out)
	return out
}

func sortedCopyRows(in []Row) []Row {
	out := make([]Row, len(in))
	copy(out, in)
	slices.SortFunc(out, func(a, b Row) int {
		return strings.Compare(a.GlobalTenantID, b.GlobalTenantID)
	})
	return out
}

func normalizeHeader(h SnapshotHeader) SnapshotHeader {
	h.ObservedAt = h.ObservedAt.UTC()
	return h
}
