package connections_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openkcm/registry/pkg/connections"
)

func TestAssembleSnapshot(t *testing.T) {
	snap, _ := loadGoldenSnapshot(t, "snapshot-v1.json", "snapshot-v1.sha256")
	manifestCopy := snap.Manifest

	row0Frag := connections.SnapshotFragment{
		SnapshotHeader: snap.SnapshotHeader,
		Rows:           []connections.Row{snap.Rows[0]},
	}
	row1Frag := connections.SnapshotFragment{
		SnapshotHeader: snap.SnapshotHeader,
		Rows:           []connections.Row{snap.Rows[1]},
	}
	manifestFrag := connections.SnapshotFragment{
		SnapshotHeader: snap.SnapshotHeader,
		Manifest:       &manifestCopy,
	}

	t.Run("rows-first assembly", func(t *testing.T) {
		got, err := connections.AssembleSnapshot([]connections.SnapshotFragment{row0Frag, row1Frag, manifestFrag})
		require.NoError(t, err)
		assert.Equal(t, snap, got)
	})

	t.Run("manifest-first and out-of-order chunks", func(t *testing.T) {
		got, err := connections.AssembleSnapshot([]connections.SnapshotFragment{manifestFrag, row1Frag, row0Frag})
		require.NoError(t, err)
		assert.Equal(t, snap, got)
	})

	t.Run("idempotent duplicate rows and manifests", func(t *testing.T) {
		got, err := connections.AssembleSnapshot([]connections.SnapshotFragment{
			row0Frag, row0Frag, manifestFrag, row1Frag, manifestFrag, row1Frag,
		})
		require.NoError(t, err)
		assert.Equal(t, snap, got)
	})

	t.Run("incomplete when empty", func(t *testing.T) {
		_, err := connections.AssembleSnapshot(nil)
		assert.ErrorIs(t, err, connections.ErrIncompleteSnapshot)
	})

	t.Run("incomplete when manifest missing", func(t *testing.T) {
		_, err := connections.AssembleSnapshot([]connections.SnapshotFragment{row0Frag, row1Frag})
		assert.ErrorIs(t, err, connections.ErrIncompleteSnapshot)
	})

	t.Run("incomplete when rows missing", func(t *testing.T) {
		_, err := connections.AssembleSnapshot([]connections.SnapshotFragment{manifestFrag, row0Frag})
		assert.ErrorIs(t, err, connections.ErrIncompleteSnapshot)
	})

	t.Run("permanent error on conflicting row count", func(t *testing.T) {
		conflictingRow := connections.SnapshotFragment{
			SnapshotHeader: snap.SnapshotHeader,
			Rows: []connections.Row{
				{
					GlobalTenantID:  snap.Rows[0].GlobalTenantID,
					ReportingRegion: snap.Rows[0].ReportingRegion,
					Connections:     999,
				},
			},
		}
		_, err := connections.AssembleSnapshot([]connections.SnapshotFragment{row0Frag, conflictingRow, row1Frag, manifestFrag})
		require.Error(t, err)
		assert.NotErrorIs(t, err, connections.ErrIncompleteSnapshot)
	})

	t.Run("permanent error on conflicting header", func(t *testing.T) {
		badHeader := row1Frag
		badHeader.ObservedAt = snap.ObservedAt.Add(time.Minute)
		_, err := connections.AssembleSnapshot([]connections.SnapshotFragment{row0Frag, badHeader, manifestFrag})
		require.Error(t, err)
		assert.NotErrorIs(t, err, connections.ErrIncompleteSnapshot)
	})

	t.Run("permanent error on conflicting manifest", func(t *testing.T) {
		otherManifest := snap.Manifest
		otherManifest.ExpectedRows = 5
		badManifestFrag := connections.SnapshotFragment{
			SnapshotHeader: snap.SnapshotHeader,
			Manifest:       &otherManifest,
		}
		_, err := connections.AssembleSnapshot([]connections.SnapshotFragment{manifestFrag, badManifestFrag})
		require.Error(t, err)
		assert.NotErrorIs(t, err, connections.ErrIncompleteSnapshot)
	})

	t.Run("permanent error on mixed snapshot IDs", func(t *testing.T) {
		otherFrag := row1Frag
		otherFrag.SnapshotID = "7c1c1e16-6629-4a62-8477-3ec32833c50c"
		_, err := connections.AssembleSnapshot([]connections.SnapshotFragment{row0Frag, otherFrag, manifestFrag})
		require.Error(t, err)
		assert.NotErrorIs(t, err, connections.ErrIncompleteSnapshot)
	})

	t.Run("permanent error on excess rows above expected_rows", func(t *testing.T) {
		extraFrag := connections.SnapshotFragment{
			SnapshotHeader: snap.SnapshotHeader,
			Rows: []connections.Row{
				{GlobalTenantID: "kms-33333333-3333-4333-8333-333333333333", ReportingRegion: "EU", Connections: 2},
			},
		}
		_, err := connections.AssembleSnapshot([]connections.SnapshotFragment{row0Frag, row1Frag, extraFrag, manifestFrag})
		require.Error(t, err)
		assert.NotErrorIs(t, err, connections.ErrIncompleteSnapshot)
	})
}
