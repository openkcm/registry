package service_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tenantgrpc "github.com/openkcm/api-sdk/proto/kms/api/cmk/registry/tenant/v1"
	typespb "github.com/openkcm/api-sdk/proto/kms/api/cmk/types/v1"

	"github.com/openkcm/registry/internal/model"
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

func TestCountUsedConnectionsByTenantUnit(t *testing.T) {
	asOf := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
	validPolicy := service.TenantPolicy{
		Statuses:              []string{tenantgrpc.Status_STATUS_ACTIVE.String()},
		Roles:                 []string{tenantgrpc.Role_ROLE_LIVE.String()},
		OwnerTypes:            []string{"ownerType1"},
		TerminatedGraceWindow: 168 * time.Hour,
	}

	t.Run("validates arguments before querying DB", func(t *testing.T) {
		_, err := service.CountUsedConnectionsByTenant(t.Context(), nil, validPolicy, asOf)
		assert.ErrorIs(t, err, service.ErrNilDB)

		db := newTestGormDB(t)
		_, err = service.CountUsedConnectionsByTenant(t.Context(), db, validPolicy, time.Time{})
		assert.ErrorIs(t, err, service.ErrZeroAsOfTime)

		_, err = service.CountUsedConnectionsByTenant(t.Context(), db, service.TenantPolicy{}, asOf)
		assert.ErrorIs(t, err, service.ErrInvalidTenantPolicy)
	})

	t.Run("counts logical systems, explicit zeros, and terminated grace window against PostgreSQL", func(t *testing.T) {
		db := newTestGormDB(t)
		suffix := uuid.New().String()
		ownerType := "unit-snap-owner-" + suffix

		tActive := &model.Tenant{
			ID:              "kms-1-" + suffix,
			Name:            "Active",
			Region:          "EU",
			OwnerID:         "o1",
			OwnerType:       ownerType,
			Status:          model.TenantStatus(tenantgrpc.Status_STATUS_ACTIVE.String()),
			StatusUpdatedAt: asOf.Add(-24 * time.Hour),
			Role:            tenantgrpc.Role_ROLE_LIVE.String(),
		}
		tZero := &model.Tenant{
			ID:              "kms-2-" + suffix,
			Name:            "Zero",
			Region:          "US",
			OwnerID:         "o2",
			OwnerType:       ownerType,
			Status:          model.TenantStatus(tenantgrpc.Status_STATUS_ACTIVE.String()),
			StatusUpdatedAt: asOf.Add(-24 * time.Hour),
			Role:            tenantgrpc.Role_ROLE_LIVE.String(),
		}
		tTermInGrace := &model.Tenant{
			ID:              "kms-3-" + suffix,
			Name:            "RecentTerm",
			Region:          "EU",
			OwnerID:         "o3",
			OwnerType:       ownerType,
			Status:          model.TenantStatus(tenantgrpc.Status_STATUS_TERMINATED.String()),
			StatusUpdatedAt: asOf.Add(-12 * time.Hour),
			Role:            tenantgrpc.Role_ROLE_LIVE.String(),
		}
		tTermExpired := &model.Tenant{
			ID:              "kms-4-" + suffix,
			Name:            "OldTerm",
			Region:          "EU",
			OwnerID:         "o4",
			OwnerType:       ownerType,
			Status:          model.TenantStatus(tenantgrpc.Status_STATUS_TERMINATED.String()),
			StatusUpdatedAt: asOf.Add(-10 * 24 * time.Hour),
			Role:            tenantgrpc.Role_ROLE_LIVE.String(),
		}
		tenants := []*model.Tenant{tActive, tZero, tTermInGrace, tTermExpired}
		for _, tenant := range tenants {
			require.NoError(t, db.Create(tenant).Error)
		}

		sys := &model.System{
			ID:         uuid.New(),
			ExternalID: "ext-" + suffix,
			Type:       "system",
			TenantID:   &tActive.ID,
		}
		require.NoError(t, db.Create(sys).Error)

		boolTrue := true
		for _, reg := range []string{"eu10", "us10"} {
			require.NoError(t, db.Create(&model.RegionalSystem{
				SystemID:      sys.ID,
				Region:        reg,
				Status:        typespb.Status_STATUS_AVAILABLE.String(),
				L2KeyID:       "k-" + reg,
				HasL1KeyClaim: &boolTrue,
			}).Error)
		}

		t.Cleanup(func() {
			cleanCtx := context.Background()
			_ = db.WithContext(cleanCtx).Where("system_id = ?", sys.ID).Delete(&model.RegionalSystem{}).Error
			_ = db.WithContext(cleanCtx).Where("id = ?", sys.ID).Delete(&model.System{}).Error
			for _, tenant := range tenants {
				_ = db.WithContext(cleanCtx).Where("id = ?", tenant.ID).Delete(&model.Tenant{}).Error
			}
		})

		policy := validPolicy
		policy.OwnerTypes = []string{ownerType}

		counts, err := service.CountUsedConnectionsByTenant(t.Context(), db, policy, asOf)
		require.NoError(t, err)
		assert.Equal(t, []service.TenantConnectionCount{
			{TenantID: tActive.ID, TenantRegion: "EU", Connections: 1},
			{TenantID: tZero.ID, TenantRegion: "US", Connections: 0},
			{TenantID: tTermInGrace.ID, TenantRegion: "EU", Connections: 0},
		}, counts)

		// Empty result returns non-nil empty slice.
		emptyPolicy := validPolicy
		emptyPolicy.OwnerTypes = []string{"nonexistent-owner-" + suffix}
		emptyCounts, err := service.CountUsedConnectionsByTenant(t.Context(), db, emptyPolicy, asOf)
		require.NoError(t, err)
		assert.NotNil(t, emptyCounts)
		assert.Empty(t, emptyCounts)
	})
}
