package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/openkcm/orbital"
	"github.com/openkcm/orbital/client/amqp"
	"github.com/openkcm/orbital/codec"
	"gorm.io/gorm"

	orbsql "github.com/openkcm/orbital/store/sql"
	slogctx "github.com/veqryn/slog-context"

	"github.com/openkcm/registry/internal/config"
)

var (
	ErrWrongConnectionType = errors.New("wrong initiator type")
	ErrUnexpectedJobType   = errors.New("unexpected job type")
)

// jobConfirmGracePeriod is how long a job confirmer waits for the change that prepared the
// job to become visible before it cancels the job. Orbital stores the job outside the
// transaction that creates or updates the auth, tenant or tenant configuration, so the
// confirm worker can see the job before that transaction has committed.
const jobConfirmGracePeriod = 30 * time.Second

// cancelOrWaitJobConfirmer cancels the job with the given reason, unless the job is younger
// than jobConfirmGracePeriod: then the confirmation is retried, because the transaction
// that prepared the job may not have committed yet.
func cancelOrWaitJobConfirmer(ctx context.Context, job orbital.Job, reason string) orbital.JobConfirmerResult {
	if time.Since(time.Unix(0, job.CreatedAt)) < jobConfirmGracePeriod {
		slogctx.Debug(ctx, "job cannot be confirmed yet, retrying", "reason", reason)
		return orbital.ContinueJobConfirmer()
	}
	slogctx.Warn(ctx, "canceling job", "reason", reason)
	return orbital.CancelJobConfirmer(reason)
}

// JobPreparer is the minimal interface needed to enqueue an orbital job.
// Wrapping *Orbital behind this interface lets callers (and tests) substitute a lightweight stub.
type JobPreparer interface {
	PrepareJob(ctx context.Context, data []byte, externalID, jobType string) error
}

type (
	// Orbital manages jobs and their execution targets.
	Orbital struct {
		manager  *orbital.Manager
		targets  map[string]orbital.TargetManager
		registry handlerRegistry
	}

	// handlerRegistry maintains a mapping of job types to their respective handlers.
	handlerRegistry struct {
		mu sync.RWMutex
		r  map[string]JobHandler
	}

	// JobHandler defines the lifecycle callbacks for job processing.
	JobHandler interface {
		ConfirmJob(ctx context.Context, job orbital.Job) (orbital.JobConfirmerResult, error)
		ResolveTasks(ctx context.Context, job orbital.Job, targets map[string]orbital.TargetManager) (orbital.TaskResolverResult, error)
		HandleJobDone(ctx context.Context, job orbital.Job) error
		HandleJobCanceled(ctx context.Context, job orbital.Job) error
		HandleJobFailed(ctx context.Context, job orbital.Job) error
	}
)

// NewOrbital initializes the Orbital manager with the provided database and target configurations.
// It sets up the AMQP clients for each target and starts the manager.
func NewOrbital(ctx context.Context, db *gorm.DB, cfg config.Orbital) (*Orbital, error) {
	slogctx.Info(ctx, "Initializing Orbital Manager")

	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("failed to get SQL DB from GORM: %w", err)
	}

	store, err := orbsql.New(ctx, sqlDB)
	if err != nil {
		return nil, fmt.Errorf("failed to create orbital store: %w", err)
	}
	orbRepo := orbital.NewRepository(store)

	targets, err := createTargets(ctx, cfg.Targets)
	if err != nil {
		return nil, fmt.Errorf("failed to configure orbital targets: %w", err)
	}
	o := &Orbital{
		targets: targets,
	}

	manager, err := orbital.NewManager(orbRepo,
		o.resolveTasks(),
		orbital.WithTargets(targets),
		orbital.WithJobConfirmFunc(o.confirmJob()),
		orbital.WithJobDoneEventFunc(o.handleJobDone()),
		orbital.WithJobCanceledEventFunc(o.handleJobCanceled()),
		orbital.WithJobFailedEventFunc(o.handleJobFailed()),
	)
	if err != nil {
		return nil, fmt.Errorf("orbital manager initialization failed: %w", err)
	}

	configureOrbital(ctx, cfg, manager)

	o.manager = manager
	return o, nil
}

// Start starts the orbital and begins job processing.
func (o *Orbital) Start(ctx context.Context) error {
	err := o.manager.Start(ctx)
	if err != nil {
		return fmt.Errorf("failed to start orbital job manager: %w", err)
	}
	return nil
}

// RegisterJobHandler registers a JobHandler for a specific job type.
func (o *Orbital) RegisterJobHandler(jobType string, handler JobHandler) {
	o.registry.mu.Lock()
	defer o.registry.mu.Unlock()

	if o.registry.r == nil {
		o.registry.r = make(map[string]JobHandler)
	}

	o.registry.r[jobType] = handler
}

// PrepareJob creates a new job with the given data, external ID, and job type.
// The active span's W3C traceparent/tracestate are stored in job labels so the
// async worker can create a linked span on the processing side (AC-03).
func (o *Orbital) PrepareJob(ctx context.Context, data []byte, externalID, jobType string) error {
	ctx = slogctx.With(ctx, slog.String("job type", jobType), slog.String("external ID", externalID))

	job := orbital.NewJob(jobType, data).WithExternalID(externalID)
	if tp, ts := orbital.ExtractTraceContext(ctx); tp != "" {
		job = job.WithLabels(orbital.Labels{
			"traceparent": tp,
			"tracestate":  ts,
		})
	}
	job, err := o.manager.PrepareJob(ctx, job)
	if err != nil {
		slogctx.Error(ctx, "failed to prepare job", "error", err)
		return err
	}

	slogctx.Debug(ctx, "Job prepared", "jobId", job.ID)
	return nil
}

func createTargets(ctx context.Context, cfgTargets []config.Target) (map[string]orbital.TargetManager, error) {
	targets := make(map[string]orbital.TargetManager, len(cfgTargets))
	for _, cfgTarget := range cfgTargets {
		slogctx.Info(ctx, "creating orbital target", slog.String("Region", cfgTarget.Region))

		client, err := createAMQPClient(ctx, cfgTarget)
		if err != nil {
			return nil, fmt.Errorf("failed to create AMQP client for %s: %w", cfgTarget.Region, err)
		}

		targets[cfgTarget.Region] = orbital.TargetManager{
			Client: client,
		}
	}

	return targets, nil
}

func createAMQPClient(ctx context.Context, cfgTarget config.Target) (*amqp.Client, error) {
	if cfgTarget.Connection.Type != config.ConnectionTypeAMQP {
		return nil, fmt.Errorf("%w: %s", ErrWrongConnectionType, cfgTarget.Connection.Type)
	}

	connInfo := amqp.ConnectionInfo{
		URL:    cfgTarget.Connection.AMQP.URL,
		Target: cfgTarget.Connection.AMQP.Target,
		Source: cfgTarget.Connection.AMQP.Source,
	}

	var option amqp.ClientOption

	switch cfgTarget.Connection.Auth.Type {
	case config.AuthTypeMTLS:
		option = amqp.WithExternalMTLS(
			cfgTarget.Connection.Auth.MTLS.CertFile,
			cfgTarget.Connection.Auth.MTLS.KeyFile,
			cfgTarget.Connection.Auth.MTLS.CAFile,
			"",
		)
	case config.AuthTypeNone:
		option = amqp.WithNoAuth()
	default:
		return nil, fmt.Errorf("%w: %s", config.ErrUnsupportedAuthType, cfgTarget.Connection.Auth.Type)
	}

	client, err := amqp.NewClient(ctx, &codec.Proto{}, connInfo, option)
	if err != nil {
		return nil, err
	}

	slogctx.Info(ctx, "created orbital AMQP client",
		slog.String("url", connInfo.URL),
		slog.String("target", connInfo.Target),
		slog.String("source", connInfo.Source),
		slog.String("authType", string(cfgTarget.Connection.Auth.Type)),
	)

	return client, nil
}

func configureOrbital(ctx context.Context, cfg config.Orbital, manager *orbital.Manager) {
	manager.Config.ConfirmJobAfter = cfg.ConfirmJobAfter
	manager.Config.TaskLimitNum = cfg.TaskLimitNum
	manager.Config.MaxPendingReconciles = cfg.MaxPendingReconciles
	manager.Config.BackoffBaseIntervalSec = cfg.BackoffBaseIntervalSec
	manager.Config.BackoffMaxIntervalSec = cfg.BackoffMaxIntervalSec
	configureOrbitalWorkers(ctx, cfg, manager)
	slogctx.Info(ctx, "effective orbital configuration", "config", manager.Config)
}

func configureOrbitalWorkers(ctx context.Context, cfg config.Orbital, manager *orbital.Manager) {
	configureOrbitalWorker(ctx, cfg.GetWorker(config.WorkerNameCreateTask), &manager.Config.CreateTasksWorkerConfig)
	configureOrbitalWorker(ctx, cfg.GetWorker(config.WorkerNameConfirmJob), &manager.Config.ConfirmJobWorkerConfig)
	configureOrbitalWorker(ctx, cfg.GetWorker(config.WorkerNameReconcile), &manager.Config.ReconcileWorkerConfig)
	configureOrbitalWorker(ctx, cfg.GetWorker(config.WorkerNameNotifyEvent), &manager.Config.NotifyWorkerConfig)
}

func configureOrbitalWorker(ctx context.Context, cfg *config.Worker, worker *orbital.WorkerConfig) {
	if cfg == nil {
		return
	}

	if cfg.NoOfWorkers > 0 {
		worker.NoOfWorkers = cfg.NoOfWorkers
	}

	if cfg.ExecInterval > 0 {
		worker.ExecInterval = cfg.ExecInterval
	}

	if cfg.Timeout > 0 {
		worker.Timeout = cfg.Timeout
	}

	slogctx.Info(ctx, "configured orbital worker", "name", cfg.Name, "worker", worker)
}

func (o *Orbital) confirmJob() orbital.JobConfirmFunc {
	return func(ctx context.Context, job orbital.Job) (orbital.JobConfirmerResult, error) {
		slogctx.Debug(ctx, "confirming job", "id", job.ID.String(), "type", job.Type, "externalId", job.ExternalID)

		h, ok := o.getHandler(ctx, job.Type)
		if !ok {
			return orbital.CancelJobConfirmer(fmt.Sprintf("%s: %s",
				ErrUnexpectedJobType, job.Type)), nil
		}

		return h.ConfirmJob(ctx, job)
	}
}

func (o *Orbital) resolveTasks() orbital.TaskResolveFunc {
	return func(ctx context.Context, job orbital.Job, cursor orbital.TaskResolverCursor) (orbital.TaskResolverResult, error) {
		slogctx.Debug(ctx, "resolving tasks for job", "id", job.ID.String(), "type", job.Type, "externalID", job.ExternalID)

		ctx, span := orbital.StartLinkedSpan(ctx, "registry.job."+job.Type,
			job.Labels["traceparent"], job.Labels["tracestate"])
		defer span.End()

		h, ok := o.getHandler(ctx, job.Type)
		if !ok {
			return orbital.CancelTaskResolver(fmt.Sprintf("%s: %s", ErrUnexpectedJobType, job.Type)), nil
		}

		return h.ResolveTasks(ctx, job, o.targets)
	}
}

func (o *Orbital) handleJobDone() orbital.JobTerminatedEventFunc {
	return func(ctx context.Context, job orbital.Job) error {
		slogctx.Debug(ctx, "handling done job", "id", job.ID.String(), "type", job.Type, "externalId", job.ExternalID)

		h, ok := o.getHandler(ctx, job.Type)
		if !ok {
			return nil
		}

		return h.HandleJobDone(ctx, job)
	}
}

func (o *Orbital) handleJobFailed() orbital.JobTerminatedEventFunc {
	return func(ctx context.Context, job orbital.Job) error {
		slogctx.Debug(ctx, "handling failed job", "id", job.ID.String(), "type", job.Type, "externalId", job.ExternalID)

		h, ok := o.getHandler(ctx, job.Type)
		if !ok {
			return nil
		}

		return h.HandleJobFailed(ctx, job)
	}
}

func (o *Orbital) handleJobCanceled() orbital.JobTerminatedEventFunc {
	return func(ctx context.Context, job orbital.Job) error {
		slogctx.Debug(ctx, "handling canceled job", "id", job.ID.String(), "type", job.Type, "externalID", job.ExternalID)

		h, ok := o.getHandler(ctx, job.Type)
		if !ok {
			return nil
		}

		return h.HandleJobCanceled(ctx, job)
	}
}

func (o *Orbital) getHandler(ctx context.Context, jobType string) (JobHandler, bool) {
	o.registry.mu.RLock()
	defer o.registry.mu.RUnlock()

	h, ok := o.registry.r[jobType]
	if !ok {
		slogctx.Error(ctx, "no job handler registered", "jobType", jobType)
	}

	return h, ok
}
