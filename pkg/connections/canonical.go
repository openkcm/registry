package connections

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"time"
)

type canonicalSnapshotPayload struct {
	SchemaVersion    string   `json:"schema_version"` //nolint:tagliatelle // canonical wire format uses snake_case
	Landscape        string   `json:"landscape"`
	ReportDate       string   `json:"report_date"`       //nolint:tagliatelle // canonical wire format uses snake_case
	SnapshotID       string   `json:"snapshot_id"`       //nolint:tagliatelle // canonical wire format uses snake_case
	ObservedAt       string   `json:"observed_at"`       //nolint:tagliatelle // canonical wire format uses snake_case
	ReportingRegions []string `json:"reporting_regions"` //nolint:tagliatelle // canonical wire format uses snake_case
	Rows             []Row    `json:"rows"`
}

// CanonicalDigest validates content via ValidateContent, sorts reportingRegions and rows
// deterministically, marshals the canonical JSON, and returns lowercase SHA-256 hex.
func CanonicalDigest(snapshot Snapshot) (string, error) {
	if err := ValidateContent(snapshot.SnapshotHeader, snapshot.Manifest.ReportingRegions, snapshot.Rows); err != nil {
		return "", err
	}

	payload := canonicalSnapshotPayload{
		SchemaVersion:    snapshot.SchemaVersion,
		Landscape:        snapshot.Landscape,
		ReportDate:       snapshot.ReportDate,
		SnapshotID:       snapshot.SnapshotID,
		ObservedAt:       snapshot.ObservedAt.UTC().Format(time.RFC3339Nano),
		ReportingRegions: sortedCopyStrings(snapshot.Manifest.ReportingRegions),
		Rows:             sortedCopyRows(snapshot.Rows),
	}

	canonicalBytes, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshaling canonical snapshot: %w", err)
	}

	sum := sha256.Sum256(canonicalBytes)
	return hex.EncodeToString(sum[:]), nil
}
