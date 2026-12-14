package service_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openkcm/registry/internal/service"
	"github.com/openkcm/registry/pkg/connections"
)

func TestTenantPolicyValidate(t *testing.T) {
	validPolicy := service.TenantPolicy{
		Statuses: []string{
			"STATUS_ACTIVE",
			"STATUS_BLOCKING",
			"STATUS_BLOCKING_ERROR",
			"STATUS_BLOCKED",
			"STATUS_UNBLOCKING",
			"STATUS_UNBLOCKING_ERROR",
			"STATUS_TERMINATING",
			"STATUS_TERMINATION_ERROR",
		},
		Roles:                 []string{"ROLE_LIVE", "ROLE_TEST"},
		OwnerTypes:            []string{"ownerType1"},
		TerminatedGraceWindow: 168 * time.Hour,
	}

	t.Run("accepts all valid non-unspecified statuses and roles", func(t *testing.T) {
		assert.NoError(t, validPolicy.Validate())
	})

	tests := []struct {
		name  string
		patch func(p *service.TenantPolicy)
	}{
		{
			name:  "empty statuses",
			patch: func(p *service.TenantPolicy) { p.Statuses = nil },
		},
		{
			name:  "unprefixed ACTIVE status rejected",
			patch: func(p *service.TenantPolicy) { p.Statuses = []string{"ACTIVE"} },
		},
		{
			name:  "STATUS_UNSPECIFIED rejected",
			patch: func(p *service.TenantPolicy) { p.Statuses = []string{"STATUS_UNSPECIFIED"} },
		},
		{
			name:  "unknown status rejected",
			patch: func(p *service.TenantPolicy) { p.Statuses = []string{"STATUS_BOGUS"} },
		},
		{
			name:  "empty roles",
			patch: func(p *service.TenantPolicy) { p.Roles = nil },
		},
		{
			name:  "unprefixed LIVE role rejected",
			patch: func(p *service.TenantPolicy) { p.Roles = []string{"LIVE"} },
		},
		{
			name:  "ROLE_UNSPECIFIED rejected",
			patch: func(p *service.TenantPolicy) { p.Roles = []string{"ROLE_UNSPECIFIED"} },
		},
		{
			name:  "empty ownerTypes",
			patch: func(p *service.TenantPolicy) { p.OwnerTypes = nil },
		},
		{
			name:  "blank ownerType",
			patch: func(p *service.TenantPolicy) { p.OwnerTypes = []string{""} },
		},
		{
			name:  "zero TerminatedGraceWindow rejected",
			patch: func(p *service.TenantPolicy) { p.TerminatedGraceWindow = 0 },
		},
		{
			name:  "negative TerminatedGraceWindow rejected",
			patch: func(p *service.TenantPolicy) { p.TerminatedGraceWindow = -time.Hour },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := validPolicy
			tc.patch(&p)
			err := p.Validate()
			assert.ErrorIs(t, err, service.ErrInvalidTenantPolicy)
		})
	}
}

func TestBuildConnectionsSnapshot(t *testing.T) {
	header := connections.SnapshotHeader{
		SchemaVersion: connections.SchemaVersion,
		Landscape:     "test",
		ReportDate:    "2026-12-09",
		SnapshotID:    "658b416d-1f4a-41d9-b70c-59a2442b0724",
		ObservedAt:    time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC),
	}

	t.Run("emits 1 row per tenant sorted deterministically and preserves explicit zeros", func(t *testing.T) {
		counts := []service.TenantConnectionCount{
			{TenantID: "kms-22222222-2222-4222-8222-222222222222", TenantRegion: "US", Connections: 0},
			{TenantID: "kms-11111111-1111-4111-8111-111111111111", TenantRegion: "EU", Connections: 3},
		}

		snap, err := service.BuildConnectionsSnapshot(header, counts, []string{"US", "EU", "JP"})
		require.NoError(t, err)
		assert.Equal(t, []string{"EU", "JP", "US"}, snap.Manifest.ReportingRegions)
		assert.Equal(t, int64(2), snap.Manifest.ExpectedRows)
		require.Len(t, snap.Rows, 2)
		assert.Equal(t, connections.Row{
			GlobalTenantID:  "kms-11111111-1111-4111-8111-111111111111",
			ReportingRegion: "EU",
			Connections:     3,
		}, snap.Rows[0])
		assert.Equal(t, connections.Row{
			GlobalTenantID:  "kms-22222222-2222-4222-8222-222222222222",
			ReportingRegion: "US",
			Connections:     0,
		}, snap.Rows[1])
		require.NoError(t, connections.ValidateSnapshot(snap))
	})

	t.Run("produces valid empty-row snapshot when counts is empty", func(t *testing.T) {
		snap, err := service.BuildConnectionsSnapshot(header, nil, []string{"US", "EU"})
		require.NoError(t, err)
		assert.Empty(t, snap.Rows)
		assert.NotNil(t, snap.Rows)
		assert.Equal(t, int64(0), snap.Manifest.ExpectedRows)
		assert.Equal(t, []string{"EU", "US"}, snap.Manifest.ReportingRegions)
		require.NoError(t, connections.ValidateSnapshot(snap))
	})

	t.Run("rejects duplicate TenantID", func(t *testing.T) {
		counts := []service.TenantConnectionCount{
			{TenantID: "kms-11111111-1111-4111-8111-111111111111", TenantRegion: "EU", Connections: 1},
			{TenantID: "kms-11111111-1111-4111-8111-111111111111", TenantRegion: "US", Connections: 0},
		}
		_, err := service.BuildConnectionsSnapshot(header, counts, []string{"EU", "US"})
		assert.Error(t, err)
	})

	t.Run("rejects TenantRegion not in reportingRegions", func(t *testing.T) {
		counts := []service.TenantConnectionCount{
			{TenantID: "kms-11111111-1111-4111-8111-111111111111", TenantRegion: "AP", Connections: 1},
		}
		_, err := service.BuildConnectionsSnapshot(header, counts, []string{"EU", "US"})
		assert.Error(t, err)
	})

	t.Run("rejects empty or duplicate reportingRegions", func(t *testing.T) {
		_, err := service.BuildConnectionsSnapshot(header, nil, nil)
		assert.Error(t, err)

		_, err = service.BuildConnectionsSnapshot(header, nil, []string{"EU", "EU"})
		assert.Error(t, err)
	})
}
