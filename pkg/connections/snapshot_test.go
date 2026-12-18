package connections_test

import (
	"encoding/json/v2"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openkcm/registry/pkg/connections"
)

func loadGoldenSnapshot(t *testing.T, jsonFile, shaFile string) (connections.Snapshot, string) {
	t.Helper()

	testdataFS := os.DirFS("testdata")
	raw, err := fs.ReadFile(testdataFS, jsonFile)
	require.NoError(t, err)

	var snap connections.Snapshot
	require.NoError(t, json.Unmarshal(raw, &snap, json.RejectUnknownMembers(true)))

	rawDigest, err := fs.ReadFile(testdataFS, shaFile)
	require.NoError(t, err)

	return snap, strings.TrimSpace(string(rawDigest))
}

func TestGoldenFixtures(t *testing.T) {
	t.Run("snapshot-v1", func(t *testing.T) {
		snap, expectedDigest := loadGoldenSnapshot(
			t,
			"snapshot-v1.json",
			"snapshot-v1.sha256",
		)

		digest, err := connections.CanonicalDigest(snap)
		require.NoError(t, err)
		assert.Equal(t, expectedDigest, digest)
		assert.Equal(t, expectedDigest, snap.Manifest.Digest)
		assert.Equal(t, int64(2), snap.Manifest.ExpectedRows)
		require.NoError(t, connections.ValidateSnapshot(snap))

		var zeroCustomers, totalConnections int64
		for _, row := range snap.Rows {
			totalConnections += row.Connections
			if row.Connections == 0 {
				zeroCustomers++
			}
		}
		assert.Equal(t, int64(2), int64(len(snap.Rows)))
		assert.Equal(t, int64(1), zeroCustomers)
		assert.Equal(t, int64(1), totalConnections)
	})

	t.Run("snapshot-empty-v1", func(t *testing.T) {
		snap, expectedDigest := loadGoldenSnapshot(
			t,
			"snapshot-empty-v1.json",
			"snapshot-empty-v1.sha256",
		)

		digest, err := connections.CanonicalDigest(snap)
		require.NoError(t, err)
		assert.Equal(t, expectedDigest, digest)
		assert.Equal(t, int64(0), snap.Manifest.ExpectedRows)
		assert.Empty(t, snap.Rows)
		require.NoError(t, connections.ValidateSnapshot(snap))
	})
}

func TestCanonicalDigestOrderIndependence(t *testing.T) {
	snap, expectedDigest := loadGoldenSnapshot(
		t,
		"snapshot-v1.json",
		"snapshot-v1.sha256",
	)

	permuted := connections.Snapshot{
		SchemaVersion: snap.SchemaVersion,
		Landscape:     snap.Landscape,
		ReportDate:    snap.ReportDate,
		SnapshotID:    snap.SnapshotID,
		// Non-UTC timezone representing the exact same instant must hash identically.
		ObservedAt: snap.ObservedAt.In(time.FixedZone("UTC+2", 2*3600)),
		Rows: []connections.Row{
			snap.Rows[1],
			snap.Rows[0],
		},
		Manifest: connections.CompletionManifest{
			ReportingRegions: []string{"US", "EU"},
			ExpectedRows:     snap.Manifest.ExpectedRows,
			Digest:           snap.Manifest.Digest,
		},
	}

	digest, err := connections.CanonicalDigest(permuted)
	require.NoError(t, err)
	assert.Equal(t, expectedDigest, digest)
	require.NoError(t, connections.ValidateSnapshot(permuted))
}

func TestValidateContentAndSnapshot(t *testing.T) {
	baseHeader := connections.SnapshotHeader{
		SchemaVersion: connections.SchemaVersion,
		Landscape:     "test",
		ReportDate:    "2026-12-09",
		SnapshotID:    "658b416d-1f4a-41d9-b70c-59a2442b0724",
		ObservedAt:    time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC),
	}
	baseRegions := []string{"EU", "US"}
	baseRows := []connections.Row{
		{GlobalTenantID: "kms-11111111-1111-4111-8111-111111111111", ReportingRegion: "EU", Connections: 1},
		{GlobalTenantID: "kms-22222222-2222-4222-8222-222222222222", ReportingRegion: "US", Connections: 0},
	}

	t.Run("accepts configured region with zero tenants", func(t *testing.T) {
		err := connections.ValidateContent(baseHeader, []string{"EU", "US", "JP"}, baseRows)
		require.NoError(t, err)
	})

	t.Run("accepts empty rows slice", func(t *testing.T) {
		err := connections.ValidateContent(baseHeader, baseRegions, nil)
		require.NoError(t, err)
	})

	tests := []struct {
		name    string
		header  connections.SnapshotHeader
		regions []string
		rows    []connections.Row
	}{
		{
			name: "unknown schema version",
			header: func() connections.SnapshotHeader {
				h := baseHeader
				h.SchemaVersion = "2"
				return h
			}(),
			regions: baseRegions,
			rows:    baseRows,
		},
		{
			name: "empty landscape",
			header: func() connections.SnapshotHeader {
				h := baseHeader
				h.Landscape = ""
				return h
			}(),
			regions: baseRegions,
			rows:    baseRows,
		},
		{
			name: "colon in landscape",
			header: func() connections.SnapshotHeader {
				h := baseHeader
				h.Landscape = "prod:eu"
				return h
			}(),
			regions: baseRegions,
			rows:    baseRows,
		},
		{
			name: "invalid report date",
			header: func() connections.SnapshotHeader {
				h := baseHeader
				h.ReportDate = "2026-13-40"
				return h
			}(),
			regions: baseRegions,
			rows:    baseRows,
		},
		{
			name: "invalid snapshot UUID",
			header: func() connections.SnapshotHeader {
				h := baseHeader
				h.SnapshotID = "not-a-uuid"
				return h
			}(),
			regions: baseRegions,
			rows:    baseRows,
		},
		{
			name: "uppercase snapshot UUID rejected",
			header: func() connections.SnapshotHeader {
				h := baseHeader
				h.SnapshotID = strings.ToUpper(baseHeader.SnapshotID)
				return h
			}(),
			regions: baseRegions,
			rows:    baseRows,
		},
		{
			name: "nil snapshot UUID rejected",
			header: func() connections.SnapshotHeader {
				h := baseHeader
				h.SnapshotID = "00000000-0000-0000-0000-000000000000"
				return h
			}(),
			regions: baseRegions,
			rows:    baseRows,
		},
		{
			name: "zero observed_at",
			header: func() connections.SnapshotHeader {
				h := baseHeader
				h.ObservedAt = time.Time{}
				return h
			}(),
			regions: baseRegions,
			rows:    baseRows,
		},
		{
			name: "observed_at UTC date mismatch with report_date",
			header: func() connections.SnapshotHeader {
				h := baseHeader
				h.ObservedAt = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
				return h
			}(),
			regions: baseRegions,
			rows:    baseRows,
		},
		{
			name:    "empty reporting regions",
			header:  baseHeader,
			regions: []string{},
			rows:    nil,
		},
		{
			name:    "duplicate reporting regions",
			header:  baseHeader,
			regions: []string{"EU", "EU"},
			rows:    baseRows,
		},
		{
			name:    "blank reporting region",
			header:  baseHeader,
			regions: []string{"EU", " "},
			rows:    nil,
		},
		{
			name:    "negative connections",
			header:  baseHeader,
			regions: baseRegions,
			rows: []connections.Row{
				{GlobalTenantID: "kms-11111111-1111-4111-8111-111111111111", ReportingRegion: "EU", Connections: -1},
			},
		},
		{
			name:    "missing globalTenantId",
			header:  baseHeader,
			regions: baseRegions,
			rows: []connections.Row{
				{GlobalTenantID: "", ReportingRegion: "EU", Connections: 1},
			},
		},
		{
			name:    "colon in globalTenantId",
			header:  baseHeader,
			regions: baseRegions,
			rows: []connections.Row{
				{GlobalTenantID: "kms:1111", ReportingRegion: "EU", Connections: 1},
			},
		},
		{
			name:    "duplicate globalTenantId same region",
			header:  baseHeader,
			regions: baseRegions,
			rows: []connections.Row{
				{GlobalTenantID: "kms-11111111-1111-4111-8111-111111111111", ReportingRegion: "EU", Connections: 1},
				{GlobalTenantID: "kms-11111111-1111-4111-8111-111111111111", ReportingRegion: "EU", Connections: 1},
			},
		},
		{
			name:    "duplicate globalTenantId different region",
			header:  baseHeader,
			regions: baseRegions,
			rows: []connections.Row{
				{GlobalTenantID: "kms-11111111-1111-4111-8111-111111111111", ReportingRegion: "EU", Connections: 1},
				{GlobalTenantID: "kms-11111111-1111-4111-8111-111111111111", ReportingRegion: "US", Connections: 0},
			},
		},
		{
			name:    "row reporting_region outside manifest reporting_regions",
			header:  baseHeader,
			regions: baseRegions,
			rows: []connections.Row{
				{GlobalTenantID: "kms-11111111-1111-4111-8111-111111111111", ReportingRegion: "AP", Connections: 1},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := connections.ValidateContent(tc.header, tc.regions, tc.rows)
			assert.Error(t, err)
		})
	}

	t.Run("ValidateSnapshot rejects digest and expected row mismatches", func(t *testing.T) {
		snap, _ := loadGoldenSnapshot(t, "snapshot-v1.json", "snapshot-v1.sha256")

		badDigest := snap
		badDigest.Manifest.Digest = strings.Repeat("0", 64)
		assert.Error(t, connections.ValidateSnapshot(badDigest))

		badDigestFmt := snap
		badDigestFmt.Manifest.Digest = "not-hex"
		assert.Error(t, connections.ValidateSnapshot(badDigestFmt))

		badDigestUpper := snap
		badDigestUpper.Manifest.Digest = strings.Repeat("A", 64)
		assert.Error(t, connections.ValidateSnapshot(badDigestUpper))

		badExpected := snap
		badExpected.Manifest.ExpectedRows = 99
		assert.Error(t, connections.ValidateSnapshot(badExpected))

		badContent := snap
		badContent.Landscape = ""
		_, err := connections.CanonicalDigest(badContent)
		assert.Error(t, err)
		assert.Error(t, connections.ValidateSnapshot(badContent))
	})
}
