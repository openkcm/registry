package service

import (
	"context"
	"time"

	"github.com/openkcm/common-sdk/pkg/commoncfg"
	"github.com/openkcm/orbital"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	"github.com/openkcm/registry/internal/model"
	"github.com/openkcm/registry/internal/repository"
	"github.com/openkcm/registry/internal/validation"
)

var (
	MapError         = mapError
	DetachAllSystems = detachAllSystems
)

// NewAuthForTest builds an Auth without registering orbital job handlers, so that unit tests
// can drive its behaviour against a fake repository.
func NewAuthForTest(repo repository.Repository, orbital *Orbital, validation *validation.Validation) *Auth {
	return &Auth{
		repo:       repo,
		orbital:    orbital,
		validation: validation,
	}
}

// NewOrbitalWithManagerForTest creates an *Orbital that wraps a pre-built manager.
// Use this in tests that need a real orbital.Manager backed by a live SQL store.
func NewOrbitalWithManagerForTest(manager *orbital.Manager) *Orbital {
	return &Orbital{manager: manager}
}

// NewTenantForTest builds a Tenant without registering orbital job handlers,
// so that unit tests can drive its behaviour against a fake repository.
func NewTenantForTest(repo repository.Repository, validation *validation.Validation) *Tenant {
	return &Tenant{
		repo:       repo,
		validation: validation,
	}
}

// NewTenantWithOrbitalForTest builds a Tenant with a custom JobPreparer so that
// tests can exercise code paths that enqueue orbital jobs without a real orbital manager.
func NewTenantWithOrbitalForTest(repo repository.Repository, orbital JobPreparer, validation *validation.Validation) *Tenant {
	return &Tenant{
		repo:       repo,
		orbital:    orbital,
		validation: validation,
	}
}

// newTenantConfigValidation builds a minimal Validation seeded with TenantConfig defaults.
func newTenantConfigValidation() *validation.Validation {
	v, _ := validation.New(validation.Config{
		Models: []validation.Model{&model.TenantConfig{}},
	})
	return v
}

// newTestMeters builds a Meters backed by the global (no-op in tests) OTEL meter,
// so that service unit tests can exercise code paths that record metrics without a
// real meter provider.
func newTestMeters() *Meters {
	ctrs, err := initCounters(context.Background(), otel.Meter(meterName))
	if err != nil {
		panic(err)
	}
	return &Meters{
		application:            &commoncfg.Application{},
		tenantConfigUpdatedCtr: ctrs.tenantConfigUpdatedCtr,
		systemRegistrationCtr:  ctrs.systemRegistrationCtr,
		systemDeletionCtr:      ctrs.systemDeletionCtr,
		connectionCreatedCtr:   ctrs.connectionCreatedCtr,
		mappingCreatedCtr:      ctrs.mappingCreatedCtr,
		tenantRegistrationCtr:  ctrs.tenantRegistrationCtr,
		tenantRemovalCtr:       ctrs.tenantRemovalCtr,
	}
}

// NewTenantConfigForTest builds a TenantConfig service without registering orbital job handlers.
func NewTenantConfigForTest(repo repository.Repository) *TenantConfig {
	return &TenantConfig{
		repo:       repo,
		meters:     newTestMeters(),
		validation: newTenantConfigValidation(),
	}
}

// NewTenantConfigWithOrbitalForTest builds a TenantConfig service with a custom JobPreparer.
func NewTenantConfigWithOrbitalForTest(repo repository.Repository, orbital JobPreparer) *TenantConfig {
	return &TenantConfig{
		repo:       repo,
		orbital:    orbital,
		meters:     newTestMeters(),
		validation: newTenantConfigValidation(),
	}
}

// NoopRepo is a minimal repository.Repository that does nothing, for use in tests
// that only exercise code paths which do not reach the repository.
type NoopRepo struct{}

func (NoopRepo) Create(_ context.Context, _ repository.Resource) error         { return nil }
func (NoopRepo) List(_ context.Context, _ any, _ repository.Query) error       { return nil }
func (NoopRepo) Delete(_ context.Context, _ repository.Resource) (bool, error) { return false, nil }
func (NoopRepo) Find(_ context.Context, _ repository.Resource) (bool, error)   { return false, nil }
func (NoopRepo) Patch(_ context.Context, _ repository.Resource) (bool, error)  { return true, nil }
func (NoopRepo) PatchAll(_ context.Context, _ repository.Resource, _ any, _ repository.Query) (int64, error) {
	return 0, nil
}
func (NoopRepo) Transaction(_ context.Context, fn repository.TransactionFunc) error {
	return fn(context.Background(), NoopRepo{})
}

// SetCountFuncForTest overrides the database counting function on ConnectionsPublisher for deterministic tests.
func SetCountFuncForTest(p *ConnectionsPublisher, fn func(ctx context.Context, asOf time.Time) ([]TenantConnectionCount, error)) {
	p.count = fn
}

// TickForTest executes a single scheduler tick on ConnectionsPublisher.
func TickForTest(p *ConnectionsPublisher, ctx context.Context) {
	p.tick(ctx)
}

// NextWakeDelayForTest exposes nextWakeDelay for deterministic scheduling tests.
func NextWakeDelayForTest(p *ConnectionsPublisher, nowUTC time.Time) time.Duration {
	return p.nextWakeDelay(nowUTC)
}

// PutOTELAttrForTest exposes putOTELAttr for unit testing attribute conversions.
func PutOTELAttrForTest(dst pcommon.Map, kv attribute.KeyValue) {
	putOTELAttr(dst, kv)
}
