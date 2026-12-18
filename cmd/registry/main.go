package main

import (
	"context"
	"log"
	"log/slog"
	"net"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/openkcm/common-sdk/pkg/commoncfg"
	"github.com/openkcm/common-sdk/pkg/commongrpc"
	"github.com/openkcm/common-sdk/pkg/health"
	"github.com/openkcm/common-sdk/pkg/logger"
	"github.com/openkcm/common-sdk/pkg/otlp"
	"github.com/openkcm/common-sdk/pkg/status"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc"
	"gorm.io/gorm"

	_ "gorm.io/driver/postgres"

	authgrpc "github.com/openkcm/api-sdk/proto/kms/api/cmk/registry/auth/v1"
	mappinggrpc "github.com/openkcm/api-sdk/proto/kms/api/cmk/registry/mapping/v1"
	systemgrpc "github.com/openkcm/api-sdk/proto/kms/api/cmk/registry/system/v1"
	tenantgrpc "github.com/openkcm/api-sdk/proto/kms/api/cmk/registry/tenant/v1"
	tenantconfiggrpc "github.com/openkcm/api-sdk/proto/kms/api/cmk/registry/tenant_config/v1"
	slogctx "github.com/veqryn/slog-context"

	"github.com/openkcm/registry/internal/config"
	"github.com/openkcm/registry/internal/interceptor"
	"github.com/openkcm/registry/internal/model"
	"github.com/openkcm/registry/internal/repository/sql"
	"github.com/openkcm/registry/internal/service"
	validationpkg "github.com/openkcm/registry/internal/validation"
)

var BuildInfo = "{}"

// meterName is the instrumentation scope name for OpenTelemetry metrics.
// Per the OTEL spec, the import path of the instrumentation package is used.
const meterName = "github.com/openkcm/registry/internal/interceptor"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg := loadConfig()
	err := cfg.Validate()
	handleErr("validating config", err)

	initLogger(cfg)

	initOTLP(ctx, cfg)

	// Status server initialization
	// Copy the gRPC client config to avoid race condition when modifying Client.Address
	grpcClientCfg := cfg.GRPCServer.Client
	grpcClientCfg.Address = cfg.GRPCServer.Address
	go startStatusServer(ctx, cfg.BaseConfig, grpcClientCfg, cfg.Database)

	db := initDB(ctx, cfg)

	meters, err := service.InitMeters(ctx, &cfg.Application, db)
	handleErr("initializing meters", err)

	repository := sql.NewRepository(db)

	orbital, err := service.NewOrbital(ctx, db, cfg.Orbital)
	handleErr("initializing Orbital", err)

	validation := initValidation(cfg.Validations)

	tenantSrv := service.NewTenant(repository, orbital, meters, validation)
	systemSrv := service.NewSystem(repository, meters, validation)
	mappingSrv := service.NewMapping(repository, meters, validation)
	authSrv := service.NewAuth(repository, orbital, validation)
	tenantConfigSrv := service.NewTenantConfig(repository, orbital, meters, validation)

	grpcServer, err := setupGRPCServer(ctx, cfg)
	handleErr("initializing gRPC server", err)

	tenantgrpc.RegisterServiceServer(grpcServer, tenantSrv)
	mappinggrpc.RegisterServiceServer(grpcServer, mappingSrv)
	systemgrpc.RegisterServiceServer(grpcServer, systemSrv)
	authgrpc.RegisterServiceServer(grpcServer, authSrv)
	tenantconfiggrpc.RegisterServiceServer(grpcServer, tenantConfigSrv)

	err = orbital.Start(ctx)
	handleErr("starting orbital", err)

	var workerWG sync.WaitGroup
	var snapshotSender service.SnapshotSender
	if cfg.ConnectionsMetering.Enabled {
		snapshotSender, err = service.NewOTLPSnapshotSender(cfg.Application, cfg.Telemetry.Metrics)
		handleErr("initializing connections snapshot OTLP sender", err)

		pubMeter := otel.Meter(
			"github.com/openkcm/registry/internal/service",
			metric.WithInstrumentationVersion(otel.Version()),
			metric.WithInstrumentationAttributes(otlp.CreateAttributesFrom(cfg.Application)...),
		)
		publisher, pubErr := service.NewConnectionsPublisher(
			service.NewConnectionsPublisherConfig(cfg.ConnectionsMetering),
			db,
			snapshotSender,
			pubMeter,
			time.Now,
		)
		handleErr("initializing connections snapshot publisher", pubErr)

		workerWG.Go(func() {
			if runErr := publisher.Run(ctx); runErr != nil {
				slogctx.Error(ctx, "connections snapshot publisher exited with error", "error", runErr)
			}
		})
	}

	startGRPCServer(ctx, cfg, grpcServer)

	stop()
	workerWG.Wait()
	if snapshotSender != nil {
		if closeErr := snapshotSender.Close(); closeErr != nil {
			slogctx.Warn(ctx, "error closing connections snapshot sender", "error", closeErr)
		}
	}
}

func startGRPCServer(ctx context.Context, cfg *config.Config, grpcServer *grpc.Server) {
	var lc net.ListenConfig

	lis, err := lc.Listen(ctx, "tcp", cfg.GRPCServer.Address)

	handleErr("starting server", err)
	slogctx.Info(ctx, "gRPC server is listening", "address", cfg.GRPCServer.Address)

	// Handle server shutdown gracefully when the root signal context is canceled.
	go func() {
		<-ctx.Done()
		grpcServer.GracefulStop()
		slogctx.Info(ctx, "gRPC server is stopped")
	}()

	err = grpcServer.Serve(lis)
	handleErr("listening to gRPC requests", err)
}

func setupGRPCServer(ctx context.Context, cfg *config.Config) (*grpc.Server, error) {
	rec := interceptor.NewRecover()

	pv, err := interceptor.NewProtoValidation()
	if err != nil {
		return nil, err
	}

	meter := otel.Meter(
		meterName,
		metric.WithInstrumentationVersion(otel.Version()),
		metric.WithInstrumentationAttributes(otlp.CreateAttributesFrom(cfg.Application)...),
	)

	met, err := interceptor.InitMeters(ctx, &cfg.Application, meter)
	if err != nil {
		return nil, err
	}

	// Create a new gRPC server.
	// W3C trace context is extracted by the otelgrpc stats handler already registered
	// inside commongrpc.NewServer (AC-01). Interceptor order: validation first, then
	// metrics, then panic recovery last.
	grpcServer := commongrpc.NewServer(ctx, &cfg.GRPCServer.GRPCServer,
		grpc.ChainUnaryInterceptor(
			pv.UnaryInterceptor,
			met.UnaryInterceptor,
			rec.UnaryInterceptor,
		),
		grpc.ChainStreamInterceptor(
			pv.StreamInterceptor,
			met.StreamInterceptor,
			rec.StreamInterceptor,
		),
	)

	return grpcServer, nil
}

func initDB(ctx context.Context, cfg *config.Config) *gorm.DB {
	db, err := sql.StartDB(ctx, cfg.Database)
	handleErr("starting database", err)

	return db
}

func initOTLP(ctx context.Context, cfg *config.Config) {
	err := otlp.Init(ctx, &cfg.Application, &cfg.Telemetry, &cfg.Logger, otlp.WithLogger(slog.Default()))
	handleErr("starting OpenTelemetry", err)
}

func initLogger(cfg *config.Config) {
	err := logger.InitAsDefault(cfg.Logger, cfg.Application)
	handleErr("initializing logger", err)
}

func initValidation(fields []validationpkg.ConfigField) *validationpkg.Validation {
	validation, err := validationpkg.New(validationpkg.Config{
		Fields: fields,
		Models: []validationpkg.Model{
			&model.Tenant{},
			&model.Auth{},
			&model.RegionalSystem{},
			&model.System{},
			&model.TenantConfig{},
		},
	})
	handleErr("initializing validation", err)

	return validation
}

func handleErr(msg string, err error) {
	if err != nil {
		log.Fatalf("error %s: %v", msg, err)
	}
}

func loadConfig() *config.Config {
	cfg := &config.Config{}
	loader := commoncfg.NewLoader(cfg,
		commoncfg.WithPaths("/etc/registry", "."),
		commoncfg.WithEnvOverride(""))
	err := loader.LoadConfig()
	handleErr("loading config", err)

	err = commoncfg.UpdateConfigVersion(&cfg.BaseConfig, BuildInfo)
	handleErr("loading build version into config", err)

	return cfg
}

func startStatusServer(ctx context.Context, baseCfg commoncfg.BaseConfig, grpcClientCfg commoncfg.GRPCClient, dbCfg config.DB) {
	liveness := status.WithLiveness(
		health.NewHandler(
			health.NewChecker(health.WithDisabledAutostart()),
		),
	)

	healthOptions := make([]health.Option, 0, 4)
	healthOptions = append(healthOptions,
		health.WithDisabledAutostart(),
		health.WithStatusListener(func(ctx context.Context, state health.State) {
			slogctx.Info(ctx, "readiness status changed", "status", state.Status, "checkStates", state.CheckState)
		}),
	)

	// Add gRPC health server checker
	healthOptions = append(healthOptions,
		health.WithGRPCServerChecker(grpcClientCfg),
	)

	// database health check
	dsn, err := sql.GetDataSourceName(dbCfg)
	handleErr("getting data source name", err)

	healthOptions = append(healthOptions,
		health.WithDatabaseChecker("pgx", dsn))

	readiness := status.WithReadiness(
		health.NewHandler(
			health.NewChecker(healthOptions...),
		),
	)

	// Start the status server
	err = status.Start(ctx, &baseCfg, liveness, readiness)
	if err != nil {
		slogctx.Error(ctx, "Failure on the status server", "error", err)

		_ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
	}
}
