package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	stdsql "database/sql"
	tenantgrpc "github.com/openkcm/api-sdk/proto/kms/api/cmk/registry/tenant/v1"

	"github.com/openkcm/registry/pkg/connections"
)

var (
	ErrInvalidTenantPolicy = errors.New("invalid tenant policy")
	ErrNilDB               = errors.New("database handle must not be nil")
	ErrZeroAsOfTime        = errors.New("asOf timestamp must not be zero")
)

const countUsedConnectionsByTenantSQL = `
SELECT t.id AS tenant_id,
       t.region AS tenant_region,
       COUNT(s.id) FILTER (
         WHERE EXISTS (
           SELECT 1
           FROM regional_systems rs
           WHERE rs.system_id = s.id
             AND rs.has_l1_key_claim IS TRUE
         )
       ) AS connections
FROM tenants t
LEFT JOIN systems s ON s.tenant_id = t.id
WHERE (
        t.status IN ?
        OR (t.status = 'STATUS_TERMINATED' AND t.status_updated_at >= ?)
      )
  AND t.role IN ?
  AND t.owner_type IN ?
GROUP BY t.id, t.region
ORDER BY t.id ASC`

// TenantPolicy defines explicit eligibility rules for CY612 connection metering.
type TenantPolicy struct {
	Statuses              []string      `mapstructure:"statuses" yaml:"statuses" json:"statuses"`
	Roles                 []string      `mapstructure:"roles" yaml:"roles" json:"roles"`
	OwnerTypes            []string      `mapstructure:"ownerTypes" yaml:"ownerTypes" json:"ownerTypes"`
	TerminatedGraceWindow time.Duration `mapstructure:"terminatedGraceWindow" yaml:"terminatedGraceWindow" json:"terminatedGraceWindow"`
}

// Validate enforces non-empty allowlists, valid protobuf enum names (STATUS_* / ROLE_*,
// rejecting *_UNSPECIFIED), and a positive TerminatedGraceWindow.
func (p TenantPolicy) Validate() error {
	if err := validateTenantStatuses(p.Statuses); err != nil {
		return err
	}
	if err := validateTenantRoles(p.Roles); err != nil {
		return err
	}
	if err := validateTenantOwnerTypes(p.OwnerTypes); err != nil {
		return err
	}
	if p.TerminatedGraceWindow <= 0 {
		return fmt.Errorf("%w: terminatedGraceWindow must be positive", ErrInvalidTenantPolicy)
	}

	return nil
}

func validateTenantStatuses(statuses []string) error {
	if len(statuses) == 0 {
		return fmt.Errorf("%w: statuses must not be empty", ErrInvalidTenantPolicy)
	}
	for _, s := range statuses {
		if _, ok := tenantgrpc.Status_value[s]; !ok || s == tenantgrpc.Status_STATUS_UNSPECIFIED.String() {
			return fmt.Errorf("%w: invalid status %q", ErrInvalidTenantPolicy, s)
		}
	}
	return nil
}

func validateTenantRoles(roles []string) error {
	if len(roles) == 0 {
		return fmt.Errorf("%w: roles must not be empty", ErrInvalidTenantPolicy)
	}
	for _, r := range roles {
		if _, ok := tenantgrpc.Role_value[r]; !ok || r == tenantgrpc.Role_ROLE_UNSPECIFIED.String() {
			return fmt.Errorf("%w: invalid role %q", ErrInvalidTenantPolicy, r)
		}
	}
	return nil
}

func validateTenantOwnerTypes(ownerTypes []string) error {
	if len(ownerTypes) == 0 {
		return fmt.Errorf("%w: ownerTypes must not be empty", ErrInvalidTenantPolicy)
	}
	for _, ot := range ownerTypes {
		if ot == "" || strings.TrimSpace(ot) != ot {
			return fmt.Errorf("%w: invalid ownerType %q", ErrInvalidTenantPolicy, ot)
		}
	}
	return nil
}

// TenantConnectionCount is one eligible tenant's logical-system connection count.
type TenantConnectionCount struct {
	TenantID     string `gorm:"column:tenant_id"`
	TenantRegion string `gorm:"column:tenant_region"`
	Connections  int64  `gorm:"column:connections"`
}

// CountUsedConnectionsByTenant executes a single bounded REPEATABLE READ ONLY
// transaction and returns one row per eligible tenant (including 0 when unused and
// 0 for STATUS_TERMINATED tenants with status_updated_at >= asOf.UTC() - policy.TerminatedGraceWindow).
func CountUsedConnectionsByTenant(
	ctx context.Context,
	db *gorm.DB,
	policy TenantPolicy,
	asOf time.Time,
) ([]TenantConnectionCount, error) {
	if db == nil {
		return nil, ErrNilDB
	}
	if asOf.IsZero() {
		return nil, ErrZeroAsOfTime
	}
	if err := policy.Validate(); err != nil {
		return nil, err
	}

	terminatedSince := asOf.UTC().Add(-policy.TerminatedGraceWindow)

	var counts []TenantConnectionCount
	txOpts := &stdsql.TxOptions{
		Isolation: stdsql.LevelRepeatableRead,
		ReadOnly:  true,
	}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return tx.Raw(
			countUsedConnectionsByTenantSQL,
			policy.Statuses,
			terminatedSince,
			policy.Roles,
			policy.OwnerTypes,
		).Scan(&counts).Error
	}, txOpts)
	if err != nil {
		return nil, fmt.Errorf("counting used connections by tenant: %w", err)
	}

	if counts == nil {
		counts = []TenantConnectionCount{}
	}

	return counts, nil
}

// BuildConnectionsSnapshot builds 1 Row per tenant in its TenantRegion, sorts regions
// and rows, populates ExpectedRows and Digest, and validates via connections.ValidateSnapshot.
func BuildConnectionsSnapshot(
	header connections.SnapshotHeader,
	counts []TenantConnectionCount,
	reportingRegions []string,
) (connections.Snapshot, error) {
	rows := make([]connections.Row, 0, len(counts))
	for _, c := range counts {
		rows = append(rows, connections.Row{
			GlobalTenantID:  c.TenantID,
			ReportingRegion: c.TenantRegion,
			Connections:     c.Connections,
		})
	}

	if err := connections.ValidateContent(header, reportingRegions, rows); err != nil {
		return connections.Snapshot{}, err
	}

	sortedRegions := make([]string, len(reportingRegions))
	copy(sortedRegions, reportingRegions)
	slices.Sort(sortedRegions)

	slices.SortFunc(rows, func(a, b connections.Row) int {
		return strings.Compare(a.GlobalTenantID, b.GlobalTenantID)
	})

	header.ObservedAt = header.ObservedAt.UTC()

	snap := connections.Snapshot{
		SnapshotHeader: header,
		Rows:           rows,
		Manifest: connections.CompletionManifest{
			ReportingRegions: sortedRegions,
			ExpectedRows:     int64(len(rows)),
		},
	}

	digest, err := connections.CanonicalDigest(snap)
	if err != nil {
		return connections.Snapshot{}, err
	}
	snap.Manifest.Digest = digest

	if err := connections.ValidateSnapshot(snap); err != nil {
		return connections.Snapshot{}, err
	}

	return snap, nil
}
