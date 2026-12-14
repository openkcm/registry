package connections_test

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"

	"github.com/openkcm/registry/pkg/connections"
)

func TestEncodeDecodeSnapshotRoundTrip(t *testing.T) {
	snap, _ := loadGoldenSnapshot(t, "snapshot-v1.json", "snapshot-v1.sha256")

	md, err := connections.EncodeSnapshot(snap)
	require.NoError(t, err)

	frags, err := connections.DecodeSnapshotFragments(md)
	require.NoError(t, err)
	require.Len(t, frags, 1)

	got, err := connections.AssembleSnapshot(frags)
	require.NoError(t, err)
	assert.Equal(t, snap, got)
}

func TestEncodeSnapshotChunksLargeSnapshot(t *testing.T) {
	const totalRows = 2500
	const maxDatapoints = 500

	header := connections.SnapshotHeader{
		SchemaVersion: connections.SchemaVersion,
		Landscape:     "prod",
		ReportDate:    "2026-12-09",
		SnapshotID:    "658b416d-1f4a-41d9-b70c-59a2442b0724",
		ObservedAt:    time.Date(2026, 12, 9, 2, 15, 30, 123456789, time.UTC),
	}
	regions := []string{"EU", "JP", "US"}
	rows := make([]connections.Row, totalRows)
	for i := range totalRows {
		region := "EU"
		if i%2 == 1 {
			region = "US"
		}
		rows[i] = connections.Row{
			GlobalTenantID:  fmt.Sprintf("kms-%08d-0000-4000-8000-000000000000", i),
			ReportingRegion: region,
			Connections:     int64(i % 7),
		}
	}

	snap := connections.Snapshot{
		SnapshotHeader: header,
		Rows:           rows,
		Manifest: connections.CompletionManifest{
			ReportingRegions: regions,
			ExpectedRows:     totalRows,
		},
	}
	digest, err := connections.CanonicalDigest(snap)
	require.NoError(t, err)
	snap.Manifest.Digest = digest

	chunks, err := connections.EncodeSnapshotChunks(snap, maxDatapoints)
	require.NoError(t, err)
	// 2500 rows / 500 = 5 full row chunks + 1 final manifest chunk = 6 payloads.
	require.Len(t, chunks, 6)

	var allFragments []connections.SnapshotFragment
	for i, chunk := range chunks {
		assert.LessOrEqual(t, chunk.DataPointCount(), maxDatapoints, "chunk %d exceeded maxDatapoints", i)
		frags, err := connections.DecodeSnapshotFragments(chunk)
		require.NoError(t, err)
		require.Len(t, frags, 1)
		if i < 5 {
			assert.Len(t, frags[0].Rows, maxDatapoints)
			assert.Nil(t, frags[0].Manifest)
		} else {
			assert.Empty(t, frags[0].Rows)
			assert.NotNil(t, frags[0].Manifest)
		}
		allFragments = append(allFragments, frags...)
	}

	assembled, err := connections.AssembleSnapshot(allFragments)
	require.NoError(t, err)
	assert.Equal(t, snap, assembled)
}

func TestEncodeSnapshotChunksBoundaryAndEmpty(t *testing.T) {
	t.Run("empty snapshot encodes into 1 manifest-only chunk", func(t *testing.T) {
		emptySnap, _ := loadGoldenSnapshot(t, "snapshot-empty-v1.json", "snapshot-empty-v1.sha256")
		chunks, err := connections.EncodeSnapshotChunks(emptySnap, 500)
		require.NoError(t, err)
		require.Len(t, chunks, 1)
		assert.Equal(t, 1, chunks[0].DataPointCount())

		frags, err := connections.DecodeSnapshotFragments(chunks[0])
		require.NoError(t, err)
		got, err := connections.AssembleSnapshot(frags)
		require.NoError(t, err)
		assert.Equal(t, emptySnap, got)
	})

	t.Run("non-positive maxDatapoints returns single payload", func(t *testing.T) {
		snap, _ := loadGoldenSnapshot(t, "snapshot-v1.json", "snapshot-v1.sha256")
		chunks, err := connections.EncodeSnapshotChunks(snap, 0)
		require.NoError(t, err)
		require.Len(t, chunks, 1)
		assert.Equal(t, 3, chunks[0].DataPointCount())
	})

	t.Run("manifest shares final chunk when room remains", func(t *testing.T) {
		snap, _ := loadGoldenSnapshot(t, "snapshot-v1.json", "snapshot-v1.sha256")
		chunks, err := connections.EncodeSnapshotChunks(snap, 3)
		require.NoError(t, err)
		require.Len(t, chunks, 1)
		assert.Equal(t, 3, chunks[0].DataPointCount())
	})
}

func TestDecodeSnapshotFragmentsValidationAndFiltering(t *testing.T) {
	snap, _ := loadGoldenSnapshot(t, "snapshot-v1.json", "snapshot-v1.sha256")

	t.Run("ignores unrelated metrics", func(t *testing.T) {
		md := pmetric.NewMetrics()
		m := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
		m.SetName("other.metric")
		dp := m.SetEmptySum().DataPoints().AppendEmpty()
		dp.SetIntValue(42)

		frags, err := connections.DecodeSnapshotFragments(md)
		require.NoError(t, err)
		assert.Empty(t, frags)
	})

	t.Run("rejects double, NaN, and Inf datapoint values", func(t *testing.T) {
		for _, val := range []float64{1.0, math.NaN(), math.Inf(1), math.Inf(-1)} {
			md, err := connections.EncodeSnapshot(snap)
			require.NoError(t, err)

			dp := md.ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().At(0).Gauge().DataPoints().At(0)
			dp.SetDoubleValue(val)

			_, err = connections.DecodeSnapshotFragments(md)
			assert.Error(t, err)
		}
	})

	t.Run("rejects negative datapoint value", func(t *testing.T) {
		md, err := connections.EncodeSnapshot(snap)
		require.NoError(t, err)

		dp := md.ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().At(0).Gauge().DataPoints().At(0)
		dp.SetIntValue(-5)

		_, err = connections.DecodeSnapshotFragments(md)
		assert.Error(t, err)
	})

	t.Run("rejects non-gauge snapshot metric", func(t *testing.T) {
		md := pmetric.NewMetrics()
		m := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
		m.SetName(connections.MetricSnapshot)
		m.SetEmptySum().DataPoints().AppendEmpty().SetIntValue(1)

		_, err := connections.DecodeSnapshotFragments(md)
		assert.Error(t, err)
	})

	t.Run("rejects conflicting rows within same batch", func(t *testing.T) {
		md, err := connections.EncodeSnapshot(snap)
		require.NoError(t, err)

		dps := md.ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().At(0).Gauge().DataPoints()
		dup := dps.AppendEmpty()
		dps.At(0).CopyTo(dup)
		dup.SetIntValue(99)

		_, err = connections.DecodeSnapshotFragments(md)
		assert.Error(t, err)
	})

	t.Run("rejects malformed reporting_regions attribute", func(t *testing.T) {
		md, err := connections.EncodeSnapshot(snap)
		require.NoError(t, err)

		metrics := md.ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics()
		for i := range metrics.Len() {
			if metrics.At(i).Name() == connections.MetricSnapshotComplete {
				dp := metrics.At(i).Gauge().DataPoints().At(0)
				dp.Attributes().PutStr(connections.AttributeReportingRegions, "EU,US")
			}
		}

		_, err = connections.DecodeSnapshotFragments(md)
		assert.Error(t, err)
	})

	t.Run("rejects non-string header attribute", func(t *testing.T) {
		md, err := connections.EncodeSnapshot(snap)
		require.NoError(t, err)

		dp := md.ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().At(0).Gauge().DataPoints().At(0)
		dp.Attributes().PutInt(connections.AttributeSchemaVersion, 1)

		_, err = connections.DecodeSnapshotFragments(md)
		assert.Error(t, err)
	})

	t.Run("rejects empty datapoint value", func(t *testing.T) {
		md, err := connections.EncodeSnapshot(snap)
		require.NoError(t, err)

		dps := md.ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().At(0).Gauge().DataPoints()
		emptyDP := dps.AppendEmpty()
		dps.At(0).Attributes().CopyTo(emptyDP.Attributes())
		emptyDP.SetTimestamp(pcommon.NewTimestampFromTime(snap.ObservedAt))

		_, err = connections.DecodeSnapshotFragments(md)
		assert.Error(t, err)
	})
}
