//go:build integration

package integration_test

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

func TestCountUsedConnectionsByTenant(t *testing.T) {
	ctx := t.Context()
	db, err := startDB()
	require.NoError(t, err)

	asOf := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
	runSuffix := uuid.New().String()
	ownerTypeIncluded := "conn-snapshot-inc-" + runSuffix
	ownerTypeExcluded := "conn-snapshot-exc-" + runSuffix

	tenantA := &model.Tenant{
		ID:              "kms-a-" + runSuffix,
		Name:            "Tenant A",
		Region:          "EU",
		OwnerID:         "owner-a",
		OwnerType:       ownerTypeIncluded,
		Status:          model.TenantStatus(tenantgrpc.Status_STATUS_ACTIVE.String()),
		StatusUpdatedAt: asOf.Add(-48 * time.Hour),
		Role:            tenantgrpc.Role_ROLE_LIVE.String(),
	}
	tenantB := &model.Tenant{
		ID:              "kms-b-" + runSuffix,
		Name:            "Tenant B",
		Region:          "US",
		OwnerID:         "owner-b",
		OwnerType:       ownerTypeIncluded,
		Status:          model.TenantStatus(tenantgrpc.Status_STATUS_ACTIVE.String()),
		StatusUpdatedAt: asOf.Add(-48 * time.Hour),
		Role:            tenantgrpc.Role_ROLE_LIVE.String(),
	}
	tenantC := &model.Tenant{
		ID:              "kms-c-" + runSuffix,
		Name:            "Tenant C Recently Terminated",
		Region:          "EU",
		OwnerID:         "owner-c",
		OwnerType:       ownerTypeIncluded,
		Status:          model.TenantStatus(tenantgrpc.Status_STATUS_TERMINATED.String()),
		StatusUpdatedAt: asOf.Add(-24 * time.Hour),
		Role:            tenantgrpc.Role_ROLE_LIVE.String(),
	}
	tenantD := &model.Tenant{
		ID:              "kms-d-" + runSuffix,
		Name:            "Tenant D Expired Terminated",
		Region:          "EU",
		OwnerID:         "owner-d",
		OwnerType:       ownerTypeIncluded,
		Status:          model.TenantStatus(tenantgrpc.Status_STATUS_TERMINATED.String()),
		StatusUpdatedAt: asOf.Add(-10 * 24 * time.Hour),
		Role:            tenantgrpc.Role_ROLE_LIVE.String(),
	}
	tenantProvisioning := &model.Tenant{
		ID:              "kms-prov-" + runSuffix,
		Name:            "Tenant Provisioning",
		Region:          "EU",
		OwnerID:         "owner-p",
		OwnerType:       ownerTypeIncluded,
		Status:          model.TenantStatus(tenantgrpc.Status_STATUS_PROVISIONING.String()),
		StatusUpdatedAt: asOf.Add(-time.Hour),
		Role:            tenantgrpc.Role_ROLE_LIVE.String(),
	}
	tenantExcludedRole := &model.Tenant{
		ID:              "kms-role-" + runSuffix,
		Name:            "Tenant Excluded Role",
		Region:          "EU",
		OwnerID:         "owner-r",
		OwnerType:       ownerTypeIncluded,
		Status:          model.TenantStatus(tenantgrpc.Status_STATUS_ACTIVE.String()),
		StatusUpdatedAt: asOf.Add(-time.Hour),
		Role:            tenantgrpc.Role_ROLE_TRIAL.String(),
	}
	tenantExcludedOwner := &model.Tenant{
		ID:              "kms-owner-" + runSuffix,
		Name:            "Tenant Excluded OwnerType",
		Region:          "EU",
		OwnerID:         "owner-o",
		OwnerType:       ownerTypeExcluded,
		Status:          model.TenantStatus(tenantgrpc.Status_STATUS_ACTIVE.String()),
		StatusUpdatedAt: asOf.Add(-time.Hour),
		Role:            tenantgrpc.Role_ROLE_LIVE.String(),
	}
	tenantSameExtDiffType := &model.Tenant{
		ID:              "kms-e-" + runSuffix,
		Name:            "Tenant E Same ExternalID Different Types",
		Region:          "EU",
		OwnerID:         "owner-e",
		OwnerType:       ownerTypeIncluded,
		Status:          model.TenantStatus(tenantgrpc.Status_STATUS_ACTIVE.String()),
		StatusUpdatedAt: asOf.Add(-48 * time.Hour),
		Role:            tenantgrpc.Role_ROLE_LIVE.String(),
	}

	tenants := []*model.Tenant{
		tenantA,
		tenantB,
		tenantC,
		tenantD,
		tenantProvisioning,
		tenantExcludedRole,
		tenantExcludedOwner,
		tenantSameExtDiffType,
	}
	for _, tenant := range tenants {
		require.NoError(t, db.WithContext(ctx).Create(tenant).Error)
	}

	boolTrue := true
	boolFalse := false
	emptyTenantID := ""

	// Tenant A: logical system 1 with two active regional claims (must count as 1),
	// plus logical system 2 with false and NULL claims (must count as 0).
	sysA1 := &model.System{
		ID:         uuid.New(),
		ExternalID: "sys-1-" + runSuffix,
		Type:       "system",
		TenantID:   &tenantA.ID,
	}
	sysA2 := &model.System{
		ID:         uuid.New(),
		ExternalID: "sys-2-" + runSuffix,
		Type:       "system",
		TenantID:   &tenantA.ID,
	}
	// Tenant E: same external_id with different types ("system" vs "application"), both claimed => count = 2.
	sharedExtID := "ext-1-" + runSuffix
	sysE1 := &model.System{
		ID:         uuid.New(),
		ExternalID: sharedExtID,
		Type:       "system",
		TenantID:   &tenantSameExtDiffType.ID,
	}
	sysE2 := &model.System{
		ID:         uuid.New(),
		ExternalID: sharedExtID,
		Type:       "application",
		TenantID:   &tenantSameExtDiffType.ID,
	}
	// Unlinked systems (tenant_id NULL and tenant_id '') with active claim => must contribute to no tenant.
	sysUnlinkedNull := &model.System{
		ID:         uuid.New(),
		ExternalID: "sys-unlinked-null-" + runSuffix,
		Type:       "system",
		TenantID:   nil,
	}
	sysUnlinkedEmpty := &model.System{
		ID:         uuid.New(),
		ExternalID: "sys-unlinked-empty-" + runSuffix,
		Type:       "system",
		TenantID:   &emptyTenantID,
	}

	systems := []*model.System{sysA1, sysA2, sysE1, sysE2, sysUnlinkedNull, sysUnlinkedEmpty}
	for _, sys := range systems {
		require.NoError(t, db.WithContext(ctx).Create(sys).Error)
	}

	regionalSystems := []*model.RegionalSystem{
		{SystemID: sysA1.ID, Region: "eu10", Status: typespb.Status_STATUS_AVAILABLE.String(), L2KeyID: "k1", HasL1KeyClaim: &boolTrue},
		{SystemID: sysA1.ID, Region: "us10", Status: typespb.Status_STATUS_AVAILABLE.String(), L2KeyID: "k2", HasL1KeyClaim: &boolTrue},
		{SystemID: sysA2.ID, Region: "eu10", Status: typespb.Status_STATUS_AVAILABLE.String(), L2KeyID: "k3", HasL1KeyClaim: &boolFalse},
		{SystemID: sysA2.ID, Region: "us10", Status: typespb.Status_STATUS_AVAILABLE.String(), L2KeyID: "k4", HasL1KeyClaim: nil},
		{SystemID: sysE1.ID, Region: "eu10", Status: typespb.Status_STATUS_AVAILABLE.String(), L2KeyID: "k5", HasL1KeyClaim: &boolTrue},
		{SystemID: sysE2.ID, Region: "eu10", Status: typespb.Status_STATUS_AVAILABLE.String(), L2KeyID: "k6", HasL1KeyClaim: &boolTrue},
		{SystemID: sysUnlinkedNull.ID, Region: "eu10", Status: typespb.Status_STATUS_AVAILABLE.String(), L2KeyID: "k7", HasL1KeyClaim: &boolTrue},
		{SystemID: sysUnlinkedEmpty.ID, Region: "eu10", Status: typespb.Status_STATUS_AVAILABLE.String(), L2KeyID: "k8", HasL1KeyClaim: &boolTrue},
	}
	for _, rs := range regionalSystems {
		require.NoError(t, db.WithContext(ctx).Create(rs).Error)
	}

	t.Cleanup(func() {
		cleanCtx := context.Background()
		for _, sys := range systems {
			_ = db.WithContext(cleanCtx).Where("system_id = ?", sys.ID).Delete(&model.RegionalSystem{}).Error
			_ = db.WithContext(cleanCtx).Where("id = ?", sys.ID).Delete(&model.System{}).Error
		}
		for _, tenant := range tenants {
			_ = db.WithContext(cleanCtx).Where("id = ?", tenant.ID).Delete(&model.Tenant{}).Error
		}
	})

	policy := service.TenantPolicy{
		Statuses: []string{
			tenantgrpc.Status_STATUS_ACTIVE.String(),
			tenantgrpc.Status_STATUS_BLOCKING.String(),
			tenantgrpc.Status_STATUS_BLOCKING_ERROR.String(),
			tenantgrpc.Status_STATUS_BLOCKED.String(),
			tenantgrpc.Status_STATUS_UNBLOCKING.String(),
			tenantgrpc.Status_STATUS_UNBLOCKING_ERROR.String(),
			tenantgrpc.Status_STATUS_TERMINATING.String(),
			tenantgrpc.Status_STATUS_TERMINATION_ERROR.String(),
		},
		Roles:                 []string{tenantgrpc.Role_ROLE_LIVE.String()},
		OwnerTypes:            []string{ownerTypeIncluded},
		TerminatedGraceWindow: 7 * 24 * time.Hour,
	}

	counts, err := service.CountUsedConnectionsByTenant(ctx, db, policy, asOf)
	require.NoError(t, err)

	expected := []service.TenantConnectionCount{
		{TenantID: tenantA.ID, TenantRegion: "EU", Connections: 1},
		{TenantID: tenantB.ID, TenantRegion: "US", Connections: 0},
		{TenantID: tenantC.ID, TenantRegion: "EU", Connections: 0},
		{TenantID: tenantSameExtDiffType.ID, TenantRegion: "EU", Connections: 2},
	}
	assert.Equal(t, expected, counts)

	// Verify the counted rows build a valid connections.Snapshot end-to-end.
	header := connections.SnapshotHeader{
		SchemaVersion: connections.SchemaVersion,
		Landscape:     "integration",
		ReportDate:    "2026-12-09",
		SnapshotID:    uuid.New().String(),
		ObservedAt:    asOf,
	}
	snap, err := service.BuildConnectionsSnapshot(header, counts, []string{"EU", "US", "JP"})
	require.NoError(t, err)
	assert.Equal(t, int64(4), snap.Manifest.ExpectedRows)
	require.NoError(t, connections.ValidateSnapshot(snap))
}
