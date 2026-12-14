package service

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"gorm.io/gorm"

	slogctx "github.com/veqryn/slog-context"

	"github.com/openkcm/registry/internal/config"
	"github.com/openkcm/registry/internal/model"
	"github.com/openkcm/registry/pkg/connections"
)

const (
	connectionsReportDateLayout = "2006-01-02"
	resumePendingBatchLimit     = 10
	claimReleaseTimeout         = 2 * time.Second
	coldStartSkipSnapshotID     = "cold-start-skip"

	connectionsPublicationSelectColumns = `id, landscape, report_date, state, snapshot_id, observed_at, snapshot_json, claim_token, claim_expires_at, acknowledged_at, created_at, updated_at`

	metricConnectionsPublicationsTotal         = "kms.registry.connections.publications.total"
	metricConnectionsPendingOldestAgeSeconds   = "kms.registry.connections.pending.oldest_age_seconds"
	metricConnectionsLastAcknowledgedTimestamp = "kms.registry.connections.last_acknowledged_timestamp_seconds"

	outcomeAcknowledged   = "acknowledged"
	outcomeDeliveryFailed = "delivery_failed"
	outcomeQueryFailed    = "query_failed"
	outcomeBuildFailed    = "build_failed"
	outcomeClaimLost      = "claim_lost"
	outcomeMissedDate     = "missed_date"
)

var (
	ErrNilSnapshotSender      = errors.New("snapshot sender must not be nil")
	ErrInvalidPublisherConfig = errors.New("invalid connections publisher config")
	ErrFutureReportDate       = errors.New("report date is in the future")
	ErrSnapshotDateDrift      = errors.New("observed_at crossed UTC midnight away from report_date")
	ErrInvalidPendingSnapshot = errors.New("stored pending snapshot JSON is invalid")
)

// ConnectionsPublisherConfig holds runtime parameters for ConnectionsPublisher.
type ConnectionsPublisherConfig struct {
	Landscape               string
	DailyTime               string // UTC "HH:MM"
	ReportingRegions        []string
	Policy                  TenantPolicy
	QueryTimeout            time.Duration
	DeliveryTimeout         time.Duration
	RetryInterval           time.Duration
	BuildClaimTTL           time.Duration
	MaxDatapointsPerRequest int
	AcknowledgedRetention   time.Duration
}

// NewConnectionsPublisherConfig converts validated config.ConnectionsMetering into ConnectionsPublisherConfig.
func NewConnectionsPublisherConfig(cfg config.ConnectionsMetering) ConnectionsPublisherConfig {
	cfg = cfg.WithDefaults()
	return ConnectionsPublisherConfig{
		Landscape:        cfg.Landscape,
		DailyTime:        cfg.DailyTime,
		ReportingRegions: slices.Clone(cfg.ReportingRegions),
		Policy: TenantPolicy{
			Statuses:              slices.Clone(cfg.Policy.Statuses),
			Roles:                 slices.Clone(cfg.Policy.Roles),
			OwnerTypes:            slices.Clone(cfg.Policy.OwnerTypes),
			TerminatedGraceWindow: cfg.Policy.TerminatedGraceWindow,
		},
		QueryTimeout:            cfg.QueryTimeout,
		DeliveryTimeout:         cfg.DeliveryTimeout,
		RetryInterval:           cfg.RetryInterval,
		BuildClaimTTL:           cfg.BuildClaimTTL,
		MaxDatapointsPerRequest: cfg.MaxDatapointsPerRequest,
		AcknowledgedRetention:   cfg.AcknowledgedRetention,
	}
}

func (c *ConnectionsPublisherConfig) validateAndNormalize() (int, int, error) {
	if c.Landscape == "" || strings.TrimSpace(c.Landscape) != c.Landscape || strings.Contains(c.Landscape, ":") {
		return 0, 0, fmt.Errorf("%w: invalid landscape %q", ErrInvalidPublisherConfig, c.Landscape)
	}

	hour, minute, err := parseDailyTimeUTC(c.DailyTime)
	if err != nil {
		return 0, 0, err
	}

	regions, err := normalizePublisherRegions(c.ReportingRegions)
	if err != nil {
		return 0, 0, err
	}
	c.ReportingRegions = regions

	if err := c.Policy.Validate(); err != nil {
		return 0, 0, fmt.Errorf("%w: %w", ErrInvalidPublisherConfig, err)
	}

	if err := c.validateAndApplyTimingDefaults(); err != nil {
		return 0, 0, err
	}

	return hour, minute, nil
}

func (c *ConnectionsPublisherConfig) validateAndApplyTimingDefaults() error {
	if c.QueryTimeout < 0 || c.DeliveryTimeout < 0 || c.RetryInterval < 0 || c.BuildClaimTTL < 0 || c.AcknowledgedRetention < 0 || c.MaxDatapointsPerRequest < 0 {
		return fmt.Errorf("%w: durations and maxDatapointsPerRequest must not be negative", ErrInvalidPublisherConfig)
	}

	c.QueryTimeout = defaultDuration(c.QueryTimeout, config.DefaultConnectionsQueryTimeout)
	c.DeliveryTimeout = defaultDuration(c.DeliveryTimeout, config.DefaultConnectionsDeliveryTimeout)
	c.RetryInterval = defaultDuration(c.RetryInterval, config.DefaultConnectionsRetryInterval)
	c.BuildClaimTTL = defaultDuration(c.BuildClaimTTL, config.DefaultConnectionsBuildClaimTTL)
	c.AcknowledgedRetention = defaultDuration(c.AcknowledgedRetention, config.DefaultConnectionsAcknowledgedRetention)
	if c.MaxDatapointsPerRequest == 0 {
		c.MaxDatapointsPerRequest = config.DefaultConnectionsMaxDatapointsPerReq
	}
	return nil
}

func parseDailyTimeUTC(dailyTime string) (int, int, error) {
	if len(dailyTime) != 5 {
		return 0, 0, fmt.Errorf("%w: dailyTime must be UTC HH:MM, got %q", ErrInvalidPublisherConfig, dailyTime)
	}
	parsedDaily, err := time.Parse("15:04", dailyTime)
	if err != nil || parsedDaily.Format("15:04") != dailyTime {
		return 0, 0, fmt.Errorf("%w: dailyTime must be UTC HH:MM, got %q", ErrInvalidPublisherConfig, dailyTime)
	}
	return parsedDaily.Hour(), parsedDaily.Minute(), nil
}

func normalizePublisherRegions(regions []string) ([]string, error) {
	if len(regions) == 0 {
		return nil, fmt.Errorf("%w: reportingRegions must not be empty", ErrInvalidPublisherConfig)
	}
	seen := make(map[string]struct{}, len(regions))
	for _, r := range regions {
		if r == "" || strings.TrimSpace(r) != r {
			return nil, fmt.Errorf("%w: blank reporting region %q", ErrInvalidPublisherConfig, r)
		}
		if _, dup := seen[r]; dup {
			return nil, fmt.Errorf("%w: duplicate reporting region %q", ErrInvalidPublisherConfig, r)
		}
		seen[r] = struct{}{}
	}
	out := slices.Clone(regions)
	slices.Sort(out)
	return out, nil
}

func defaultDuration(v, def time.Duration) time.Duration {
	if v == 0 {
		return def
	}
	return v
}

// ConnectionsPublisherMeters holds OpenTelemetry instruments for daily snapshot publishing.
type ConnectionsPublisherMeters struct {
	publicationsTotal       metric.Int64Counter
	lastAcknowledgedSeconds metric.Int64Gauge
}

func newConnectionsPublisherMeters(
	meter metric.Meter,
	db *gorm.DB,
	landscape string,
	now func() time.Time,
) (*ConnectionsPublisherMeters, error) {
	if meter == nil {
		meter = otel.Meter(meterName)
	}

	publicationsTotal, err := meter.Int64Counter(
		metricConnectionsPublicationsTotal,
		metric.WithDescription("Total daily CY612 connections snapshot publication outcomes"),
	)
	if err != nil {
		return nil, fmt.Errorf("creating %s counter: %w", metricConnectionsPublicationsTotal, err)
	}

	lastAckGauge, err := meter.Int64Gauge(
		metricConnectionsLastAcknowledgedTimestamp,
		metric.WithDescription("Unix timestamp in seconds of the most recently acknowledged CY612 connections snapshot"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("creating %s gauge: %w", metricConnectionsLastAcknowledgedTimestamp, err)
	}

	_, err = meter.Float64ObservableGauge(
		metricConnectionsPendingOldestAgeSeconds,
		metric.WithDescription("Age in seconds of the oldest PENDING CY612 connections snapshot"),
		metric.WithUnit("s"),
		metric.WithFloat64Callback(func(ctx context.Context, observer metric.Float64Observer) error {
			var row struct {
				MinObservedAt *time.Time `gorm:"column:min_observed_at"`
			}
			err := db.WithContext(ctx).
				Raw(
					`SELECT MIN(observed_at) AS min_observed_at FROM connections_publications WHERE landscape = ? AND state = ?`,
					landscape,
					model.PublicationStatePending,
				).
				Scan(&row).Error
			if err != nil {
				return err
			}
			age := 0.0
			if row.MinObservedAt != nil {
				age = max(0.0, now().UTC().Sub(row.MinObservedAt.UTC()).Seconds())
			}
			observer.Observe(age, metric.WithAttributes(attribute.String(connections.AttributeLandscape, landscape)))
			return nil
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("creating %s gauge: %w", metricConnectionsPendingOldestAgeSeconds, err)
	}

	return &ConnectionsPublisherMeters{
		publicationsTotal:       publicationsTotal,
		lastAcknowledgedSeconds: lastAckGauge,
	}, nil
}

func (m *ConnectionsPublisherMeters) recordOutcome(ctx context.Context, landscape, outcome string) {
	if m == nil {
		return
	}
	m.publicationsTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String(connections.AttributeLandscape, landscape),
		attribute.String("outcome", outcome),
	))
}

func (m *ConnectionsPublisherMeters) recordAcknowledged(ctx context.Context, landscape string, ackAt time.Time) {
	if m == nil {
		return
	}
	m.recordOutcome(ctx, landscape, outcomeAcknowledged)
	m.lastAcknowledgedSeconds.Record(ctx, ackAt.UTC().Unix(), metric.WithAttributes(
		attribute.String(connections.AttributeLandscape, landscape),
	))
}

// ConnectionsPublisher coordinates daily CY612 snapshot generation, durable persistence,
// and bounded OTLP delivery.
type ConnectionsPublisher struct {
	cfg         ConnectionsPublisherConfig
	dailyHour   int
	dailyMinute int
	db          *gorm.DB
	sender      SnapshotSender
	meters      *ConnectionsPublisherMeters
	now         func() time.Time
	count       func(ctx context.Context, asOf time.Time) ([]TenantConnectionCount, error)

	missedMu             sync.Mutex
	lastCheckedYesterday string
}

// NewConnectionsPublisher constructs a validated ConnectionsPublisher backed by db and sender.
func NewConnectionsPublisher(
	cfg ConnectionsPublisherConfig,
	db *gorm.DB,
	sender SnapshotSender,
	meter metric.Meter,
	now func() time.Time,
) (*ConnectionsPublisher, error) {
	if db == nil {
		return nil, ErrNilDB
	}
	if sender == nil {
		return nil, ErrNilSnapshotSender
	}
	if now == nil {
		now = time.Now
	}

	dailyHour, dailyMinute, err := cfg.validateAndNormalize()
	if err != nil {
		return nil, err
	}

	meters, err := newConnectionsPublisherMeters(meter, db, cfg.Landscape, now)
	if err != nil {
		return nil, err
	}

	policy := cfg.Policy
	return &ConnectionsPublisher{
		cfg:         cfg,
		dailyHour:   dailyHour,
		dailyMinute: dailyMinute,
		db:          db,
		sender:      sender,
		meters:      meters,
		now:         now,
		count: func(ctx context.Context, asOf time.Time) ([]TenantConnectionCount, error) {
			return CountUsedConnectionsByTenant(ctx, db, policy, asOf)
		},
	}, nil
}

// Run executes the publisher loop until ctx is canceled. On startup it performs a
// one-time cold-start deferral check, resumes any PENDING publications, and publishes
// today's snapshot if past DailyTime.
func (p *ConnectionsPublisher) Run(ctx context.Context) error {
	coldStartChecked := false
	p.runTick(ctx, &coldStartChecked)

	for {
		wait := p.nextWakeDelay(p.now().UTC())
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
			p.runTick(ctx, &coldStartChecked)
		}
	}
}

// PublishDate ensures the snapshot for reportDate (UTC YYYY-MM-DD) is built and delivered.
// It never backfills past UTC dates from current DB state; existing PENDING rows for any
// date are delivered as-is without re-querying.
func (p *ConnectionsPublisher) PublishDate(ctx context.Context, reportDate string) error {
	parsedDate, err := time.Parse(connectionsReportDateLayout, reportDate)
	if err != nil || parsedDate.Format(connectionsReportDateLayout) != reportDate {
		return fmt.Errorf("%w: %q", connections.ErrInvalidReportDate, reportDate)
	}

	runID := uuid.New().String()
	nowUTC := p.now().UTC()
	todayUTC := nowUTC.Format(connectionsReportDateLayout)

	if reportDate > todayUTC {
		return fmt.Errorf("%w: %s > %s", ErrFutureReportDate, reportDate, todayUTC)
	}
	if reportDate < todayUTC {
		return p.publishPastDate(ctx, runID, reportDate)
	}

	return p.publishToday(ctx, runID, reportDate, parsedDate, nowUTC)
}

// ResumePending claims and delivers frozen PENDING publications in ascending report_date
// order without re-querying tenants/systems or mutating the frozen snapshot.
func (p *ConnectionsPublisher) ResumePending(ctx context.Context) error {
	for {
		nowUTC := p.now().UTC()
		var rows []model.ConnectionsPublication
		err := p.db.WithContext(ctx).
			Raw(
				`SELECT `+connectionsPublicationSelectColumns+`
				 FROM connections_publications
				 WHERE landscape = ?
				   AND state = ?
				   AND (claim_expires_at IS NULL OR claim_expires_at <= ?)
				 ORDER BY report_date ASC
				 LIMIT ?`,
				p.cfg.Landscape,
				model.PublicationStatePending,
				nowUTC,
				resumePendingBatchLimit,
			).
			Scan(&rows).Error
		if err != nil {
			return fmt.Errorf("listing pending connections publications: %w", err)
		}
		if len(rows) == 0 {
			return nil
		}

		claimedAny := false
		for _, row := range rows {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			runID := uuid.New().String()
			claimed, deliverErr := p.claimAndDeliverPending(ctx, runID, row)
			if deliverErr != nil {
				return deliverErr
			}
			if claimed {
				claimedAny = true
			}
		}

		if len(rows) < resumePendingBatchLimit || !claimedAny {
			return nil
		}
	}
}

func (p *ConnectionsPublisher) publishPastDate(ctx context.Context, runID, reportDate string) error {
	existing, found, err := p.findPublication(ctx, reportDate)
	if err != nil {
		return err
	}
	if found {
		switch existing.State {
		case model.PublicationStatePending:
			_, deliverErr := p.claimAndDeliverPending(ctx, runID, existing)
			return deliverErr
		case model.PublicationStateAcknowledged:
			return nil
		case model.PublicationStateBuilding:
		}
	}

	slogctx.Warn(ctx, "missing connections snapshot for past UTC date; refusing current-state backfill",
		"run_id", runID,
		"landscape", p.cfg.Landscape,
		"report_date", reportDate,
		"stage", "schedule",
		"outcome", outcomeMissedDate,
	)
	p.meters.recordOutcome(ctx, p.cfg.Landscape, outcomeMissedDate)
	return nil
}

func (p *ConnectionsPublisher) publishToday(ctx context.Context, runID, reportDate string, parsedDate, nowUTC time.Time) error {
	scheduledTime := time.Date(parsedDate.Year(), parsedDate.Month(), parsedDate.Day(), p.dailyHour, p.dailyMinute, 0, 0, time.UTC)
	if nowUTC.Before(scheduledTime) {
		return nil
	}

	claimToken := uuid.New().String()
	claimExpiresAt := nowUTC.Add(p.cfg.BuildClaimTTL)

	claimed, err := p.claimBuilding(ctx, reportDate, claimToken, claimExpiresAt, nowUTC)
	if err != nil {
		return err
	}

	if !claimed {
		existing, found, findErr := p.findPublication(ctx, reportDate)
		if findErr != nil || !found {
			return findErr
		}
		if existing.State == model.PublicationStatePending {
			_, deliverErr := p.claimAndDeliverPending(ctx, runID, existing)
			return deliverErr
		}
		return nil
	}

	return p.buildFreezeAndDeliver(ctx, runID, reportDate, claimToken)
}

func (p *ConnectionsPublisher) nextWakeDelay(nowUTC time.Time) time.Duration {
	schedToday := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), p.dailyHour, p.dailyMinute, 0, 0, time.UTC)
	var untilDaily time.Duration
	if nowUTC.Before(schedToday) {
		untilDaily = schedToday.Sub(nowUTC)
	} else {
		untilDaily = schedToday.AddDate(0, 0, 1).Sub(nowUTC)
	}

	if untilDaily > 0 && untilDaily < p.cfg.RetryInterval {
		return untilDaily
	}
	return p.cfg.RetryInterval
}

func (p *ConnectionsPublisher) runTick(ctx context.Context, coldStartChecked *bool) {
	if ctx.Err() != nil {
		return
	}

	if !*coldStartChecked {
		checked, deferred := p.checkColdStart(ctx)
		if !checked {
			return
		}
		*coldStartChecked = true
		if deferred {
			return
		}
	}

	p.tick(ctx)
}

func (p *ConnectionsPublisher) checkColdStart(ctx context.Context) (bool, bool) {
	queryCtx, cancel := context.WithTimeout(ctx, p.cfg.QueryTimeout)
	defer cancel()

	var exists bool
	err := p.db.WithContext(queryCtx).
		Raw(
			`SELECT EXISTS (
			   SELECT 1
			   FROM connections_publications
			   WHERE landscape = ?
			 )`,
			p.cfg.Landscape,
		).
		Scan(&exists).Error
	if err != nil {
		slogctx.Error(ctx, "failed cold-start publication history check; deferring scheduled publish until DB recovers",
			"landscape", p.cfg.Landscape,
			"stage", "cold_start",
			"error", err,
		)
		return false, false
	}

	nowUTC := p.now().UTC()
	todayScheduled := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), p.dailyHour, p.dailyMinute, 0, 0, time.UTC)
	if exists || nowUTC.Before(todayScheduled) {
		return true, false
	}

	today := nowUTC.Format(connectionsReportDateLayout)
	res := p.db.WithContext(queryCtx).Exec(
		`INSERT INTO connections_publications
		   (landscape, report_date, state, snapshot_id, acknowledged_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (landscape, report_date) DO NOTHING`,
		p.cfg.Landscape,
		today,
		model.PublicationStateAcknowledged,
		coldStartSkipSnapshotID,
		nowUTC,
		nowUTC,
		nowUTC,
	)
	if res.Error != nil {
		slogctx.Error(ctx, "failed to record cold-start skip marker; deferring scheduled publish until DB recovers",
			"landscape", p.cfg.Landscape,
			"report_date", today,
			"stage", "cold_start",
			"error", res.Error,
		)
		return false, false
	}

	if res.RowsAffected == 0 {
		slogctx.Info(ctx, "cold-start skip skipped; publication row already exists",
			"landscape", p.cfg.Landscape,
			"report_date", today,
			"stage", "cold_start",
		)
		return true, false
	}

	slogctx.Info(ctx, "cold start after dailyTime with no prior publications; deferring first snapshot to next UTC day",
		"landscape", p.cfg.Landscape,
		"report_date", today,
		"daily_time", p.cfg.DailyTime,
		"snapshot_id", coldStartSkipSnapshotID,
	)
	return true, true
}

func (p *ConnectionsPublisher) tick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}

	if err := p.ResumePending(ctx); err != nil {
		slogctx.Error(ctx, "failed to resume pending connections snapshots",
			"landscape", p.cfg.Landscape,
			"stage", "resume",
			"error", err,
		)
	}

	nowUTC := p.now().UTC()
	p.checkMissedYesterday(ctx, nowUTC)

	today := nowUTC.Format(connectionsReportDateLayout)
	if err := p.PublishDate(ctx, today); err != nil {
		slogctx.Error(ctx, "failed to publish daily connections snapshot",
			"landscape", p.cfg.Landscape,
			"report_date", today,
			"stage", "publish",
			"error", err,
		)
	}
}

func (p *ConnectionsPublisher) checkMissedYesterday(ctx context.Context, nowUTC time.Time) {
	yesterday := nowUTC.AddDate(0, 0, -1).Format(connectionsReportDateLayout)

	p.missedMu.Lock()
	if p.lastCheckedYesterday == yesterday {
		p.missedMu.Unlock()
		return
	}
	p.missedMu.Unlock()

	var earlierCount int64
	err := p.db.WithContext(ctx).
		Raw(
			`SELECT COUNT(*) FROM connections_publications WHERE landscape = ? AND report_date < ?`,
			p.cfg.Landscape,
			yesterday,
		).
		Scan(&earlierCount).Error
	if err != nil {
		return
	}

	p.missedMu.Lock()
	p.lastCheckedYesterday = yesterday
	p.missedMu.Unlock()

	if earlierCount == 0 {
		return
	}

	var yesterdayCount int64
	err = p.db.WithContext(ctx).
		Raw(
			`SELECT COUNT(*) FROM connections_publications WHERE landscape = ? AND report_date = ?`,
			p.cfg.Landscape,
			yesterday,
		).
		Scan(&yesterdayCount).Error
	if err != nil || yesterdayCount > 0 {
		return
	}

	slogctx.Warn(ctx, "missing connections snapshot for previous UTC date; skipping backfill",
		"landscape", p.cfg.Landscape,
		"report_date", yesterday,
		"stage", "schedule",
		"outcome", outcomeMissedDate,
	)
	p.meters.recordOutcome(ctx, p.cfg.Landscape, outcomeMissedDate)
}

func (p *ConnectionsPublisher) claimBuilding(
	ctx context.Context,
	reportDate string,
	claimToken string,
	claimExpiresAt time.Time,
	nowUTC time.Time,
) (bool, error) {
	res := p.db.WithContext(ctx).Exec(
		`INSERT INTO connections_publications
		   (landscape, report_date, state, claim_token, claim_expires_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (landscape, report_date) DO UPDATE
		   SET claim_token = EXCLUDED.claim_token,
		       claim_expires_at = EXCLUDED.claim_expires_at,
		       updated_at = EXCLUDED.updated_at
		   WHERE connections_publications.state = ?
		     AND connections_publications.claim_expires_at <= ?`,
		p.cfg.Landscape,
		reportDate,
		model.PublicationStateBuilding,
		claimToken,
		claimExpiresAt,
		nowUTC,
		nowUTC,
		model.PublicationStateBuilding,
		nowUTC,
	)
	if res.Error != nil {
		return false, fmt.Errorf("claiming BUILDING publication for %s: %w", reportDate, res.Error)
	}
	return res.RowsAffected == 1, nil
}

func (p *ConnectionsPublisher) findPublication(ctx context.Context, reportDate string) (model.ConnectionsPublication, bool, error) {
	var row model.ConnectionsPublication
	res := p.db.WithContext(ctx).
		Raw(
			`SELECT `+connectionsPublicationSelectColumns+`
			 FROM connections_publications
			 WHERE landscape = ? AND report_date = ?
			 LIMIT 1`,
			p.cfg.Landscape,
			reportDate,
		).
		Scan(&row)
	if res.Error != nil {
		return model.ConnectionsPublication{}, false, fmt.Errorf("reading publication for %s: %w", reportDate, res.Error)
	}
	if res.RowsAffected == 0 {
		return model.ConnectionsPublication{}, false, nil
	}
	return row, true, nil
}

func (p *ConnectionsPublisher) buildFreezeAndDeliver(ctx context.Context, runID, reportDate, claimToken string) error {
	start := time.Now()
	observedAt := p.now().UTC()
	if observedAt.Format(connectionsReportDateLayout) != reportDate {
		p.meters.recordOutcome(ctx, p.cfg.Landscape, outcomeBuildFailed)
		return fmt.Errorf("%w: observed_at=%s report_date=%s", ErrSnapshotDateDrift, observedAt.Format(time.RFC3339Nano), reportDate)
	}

	queryCtx, cancelQuery := context.WithTimeout(ctx, p.cfg.QueryTimeout)
	defer cancelQuery()

	counts, err := p.count(queryCtx, observedAt)
	if err != nil {
		p.meters.recordOutcome(ctx, p.cfg.Landscape, outcomeQueryFailed)
		slogctx.Error(ctx, "connections snapshot count query failed",
			"run_id", runID,
			"landscape", p.cfg.Landscape,
			"report_date", reportDate,
			"stage", "count",
			"outcome", outcomeQueryFailed,
			"duration_ms", time.Since(start).Milliseconds(),
			"error", err,
		)
		return err
	}

	header := connections.SnapshotHeader{
		SchemaVersion: connections.SchemaVersion,
		Landscape:     p.cfg.Landscape,
		ReportDate:    reportDate,
		SnapshotID:    uuid.New().String(),
		ObservedAt:    observedAt,
	}

	snap, err := BuildConnectionsSnapshot(header, counts, p.cfg.ReportingRegions)
	if err != nil {
		p.meters.recordOutcome(ctx, p.cfg.Landscape, outcomeBuildFailed)
		slogctx.Error(ctx, "connections snapshot build failed",
			"run_id", runID,
			"landscape", p.cfg.Landscape,
			"report_date", reportDate,
			"snapshot_id", header.SnapshotID,
			"stage", "build",
			"outcome", outcomeBuildFailed,
			"duration_ms", time.Since(start).Milliseconds(),
			"error", err,
		)
		return err
	}

	snapJSON, err := json.Marshal(snap)
	if err != nil {
		p.meters.recordOutcome(ctx, p.cfg.Landscape, outcomeBuildFailed)
		return fmt.Errorf("marshaling frozen connections snapshot: %w", err)
	}

	freezeTime := p.now().UTC()
	deliveryToken := uuid.New().String()
	deliveryExpiresAt := freezeTime.Add(p.cfg.DeliveryTimeout)
	res := p.db.WithContext(ctx).Exec(
		`UPDATE connections_publications
		 SET state = ?,
		     snapshot_id = ?,
		     observed_at = ?,
		     snapshot_json = ?,
		     claim_token = ?,
		     claim_expires_at = ?,
		     updated_at = ?
		 WHERE landscape = ?
		   AND report_date = ?
		   AND state = ?
		   AND claim_token = ?`,
		model.PublicationStatePending,
		snap.SnapshotID,
		snap.ObservedAt,
		snapJSON,
		deliveryToken,
		deliveryExpiresAt,
		freezeTime,
		p.cfg.Landscape,
		reportDate,
		model.PublicationStateBuilding,
		claimToken,
	)
	if res.Error != nil {
		return fmt.Errorf("freezing publication for %s: %w", reportDate, res.Error)
	}
	if res.RowsAffected == 0 {
		p.meters.recordOutcome(ctx, p.cfg.Landscape, outcomeClaimLost)
		slogctx.Warn(ctx, "connections snapshot build claim lost before freeze; discarding stale build",
			"run_id", runID,
			"landscape", p.cfg.Landscape,
			"report_date", reportDate,
			"snapshot_id", snap.SnapshotID,
			"stage", "freeze",
			"outcome", outcomeClaimLost,
			"duration_ms", time.Since(start).Milliseconds(),
		)
		return nil
	}

	return p.deliverSnapshot(ctx, runID, snap, deliveryToken)
}

func (p *ConnectionsPublisher) claimAndDeliverPending(ctx context.Context, runID string, row model.ConnectionsPublication) (bool, error) {
	nowUTC := p.now().UTC()
	deliveryToken := uuid.New().String()
	deliveryExpiresAt := nowUTC.Add(p.cfg.DeliveryTimeout)

	claimed, err := p.claimPending(ctx, row.ReportDate, deliveryToken, deliveryExpiresAt, nowUTC)
	if err != nil || !claimed {
		return false, err
	}

	return true, p.deliverPendingRow(ctx, runID, row, deliveryToken)
}

func (p *ConnectionsPublisher) claimPending(
	ctx context.Context,
	reportDate string,
	deliveryToken string,
	deliveryExpiresAt time.Time,
	nowUTC time.Time,
) (bool, error) {
	res := p.db.WithContext(ctx).Exec(
		`UPDATE connections_publications
		 SET claim_token = ?,
		     claim_expires_at = ?,
		     updated_at = ?
		 WHERE landscape = ?
		   AND report_date = ?
		   AND state = ?
		   AND (claim_expires_at IS NULL OR claim_expires_at <= ?)`,
		deliveryToken,
		deliveryExpiresAt,
		nowUTC,
		p.cfg.Landscape,
		reportDate,
		model.PublicationStatePending,
		nowUTC,
	)
	if res.Error != nil {
		return false, fmt.Errorf("claiming PENDING publication for %s: %w", reportDate, res.Error)
	}
	return res.RowsAffected == 1, nil
}

func (p *ConnectionsPublisher) releasePendingClaim(ctx context.Context, reportDate, deliveryToken string) {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimReleaseTimeout)
	defer cancel()

	_ = p.db.WithContext(releaseCtx).Exec(
		`UPDATE connections_publications
		 SET claim_token = '',
		     claim_expires_at = NULL,
		     updated_at = ?
		 WHERE landscape = ?
		   AND report_date = ?
		   AND state = ?
		   AND claim_token = ?`,
		p.now().UTC(),
		p.cfg.Landscape,
		reportDate,
		model.PublicationStatePending,
		deliveryToken,
	).Error
}

func (p *ConnectionsPublisher) deliverPendingRow(ctx context.Context, runID string, row model.ConnectionsPublication, deliveryToken string) error {
	var snap connections.Snapshot
	if err := json.Unmarshal(row.SnapshotJSON, &snap, json.RejectUnknownMembers(true)); err != nil {
		p.releasePendingClaim(ctx, row.ReportDate, deliveryToken)
		return fmt.Errorf("%w for %s: %w", ErrInvalidPendingSnapshot, row.ReportDate, err)
	}
	if err := connections.ValidateSnapshot(snap); err != nil {
		p.releasePendingClaim(ctx, row.ReportDate, deliveryToken)
		return fmt.Errorf("%w for %s: %w", ErrInvalidPendingSnapshot, row.ReportDate, err)
	}

	return p.deliverSnapshot(ctx, runID, snap, deliveryToken)
}

func (p *ConnectionsPublisher) deliverSnapshot(ctx context.Context, runID string, snap connections.Snapshot, deliveryToken string) error {
	start := time.Now()
	chunks, err := connections.EncodeSnapshotChunks(snap, p.cfg.MaxDatapointsPerRequest)
	if err != nil {
		p.releasePendingClaim(ctx, snap.ReportDate, deliveryToken)
		p.meters.recordOutcome(ctx, p.cfg.Landscape, outcomeBuildFailed)
		return fmt.Errorf("encoding snapshot chunks for %s: %w", snap.ReportDate, err)
	}

	stats := computeSnapshotStats(snap)

	deliveryCtx, cancelDelivery := context.WithTimeout(ctx, p.cfg.DeliveryTimeout)
	defer cancelDelivery()

	if err := p.sender.Send(deliveryCtx, chunks); err != nil {
		p.releasePendingClaim(ctx, snap.ReportDate, deliveryToken)
		p.meters.recordOutcome(ctx, p.cfg.Landscape, outcomeDeliveryFailed)
		slogctx.Error(ctx, "connections snapshot OTLP delivery failed",
			"run_id", runID,
			"landscape", snap.Landscape,
			"report_date", snap.ReportDate,
			"snapshot_id", snap.SnapshotID,
			"stage", "deliver",
			"outcome", outcomeDeliveryFailed,
			"customer_count", stats.customerCount,
			"row_count", stats.rowCount,
			"zero_customer_count", stats.zeroCustomerCount,
			"total_connections", stats.totalConnections,
			"chunk_count", len(chunks),
			"duration_ms", time.Since(start).Milliseconds(),
			"error", err,
		)
		return err
	}

	ackAt := p.now().UTC()
	res := p.db.WithContext(ctx).Exec(
		`UPDATE connections_publications
		 SET state = ?,
		     acknowledged_at = ?,
		     claim_token = '',
		     claim_expires_at = NULL,
		     updated_at = ?
		 WHERE landscape = ?
		   AND report_date = ?
		   AND state = ?
		   AND claim_token = ?`,
		model.PublicationStateAcknowledged,
		ackAt,
		ackAt,
		p.cfg.Landscape,
		snap.ReportDate,
		model.PublicationStatePending,
		deliveryToken,
	)
	if res.Error != nil {
		return fmt.Errorf("marking publication acknowledged for %s: %w", snap.ReportDate, res.Error)
	}
	if res.RowsAffected == 0 {
		p.meters.recordOutcome(ctx, p.cfg.Landscape, outcomeClaimLost)
		slogctx.Warn(ctx, "connections snapshot delivery lease lost before acknowledge",
			"run_id", runID,
			"landscape", snap.Landscape,
			"report_date", snap.ReportDate,
			"snapshot_id", snap.SnapshotID,
			"stage", "acknowledge",
			"outcome", outcomeClaimLost,
			"duration_ms", time.Since(start).Milliseconds(),
		)
		return nil
	}

	p.meters.recordAcknowledged(ctx, p.cfg.Landscape, ackAt)

	slogctx.Info(ctx, "connections snapshot acknowledged",
		"run_id", runID,
		"landscape", snap.Landscape,
		"report_date", snap.ReportDate,
		"snapshot_id", snap.SnapshotID,
		"stage", "acknowledge",
		"outcome", outcomeAcknowledged,
		"customer_count", stats.customerCount,
		"row_count", stats.rowCount,
		"zero_customer_count", stats.zeroCustomerCount,
		"total_connections", stats.totalConnections,
		"chunk_count", len(chunks),
		"duration_ms", time.Since(start).Milliseconds(),
	)

	cutoff := ackAt.Add(-p.cfg.AcknowledgedRetention)
	if err := p.pruneAcknowledged(ctx, cutoff); err != nil {
		slogctx.Warn(ctx, "failed to prune expired acknowledged connections publications",
			"run_id", runID,
			"landscape", p.cfg.Landscape,
			"stage", "prune",
			"error", err,
		)
	}

	return nil
}

func (p *ConnectionsPublisher) pruneAcknowledged(ctx context.Context, cutoff time.Time) error {
	res := p.db.WithContext(ctx).Exec(
		`DELETE FROM connections_publications
		 WHERE landscape = ?
		   AND state = ?
		   AND acknowledged_at < ?`,
		p.cfg.Landscape,
		model.PublicationStateAcknowledged,
		cutoff,
	)
	return res.Error
}

type snapshotStats struct {
	customerCount     int64
	rowCount          int64
	zeroCustomerCount int64
	totalConnections  int64
}

func computeSnapshotStats(snap connections.Snapshot) snapshotStats {
	stats := snapshotStats{
		customerCount: int64(len(snap.Rows)),
		rowCount:      int64(len(snap.Rows)),
	}
	for _, row := range snap.Rows {
		stats.totalConnections += row.Connections
		if row.Connections == 0 {
			stats.zeroCustomerCount++
		}
	}
	return stats
}
