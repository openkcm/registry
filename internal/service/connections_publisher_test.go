package service_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"gorm.io/gorm"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/openkcm/registry/internal/config"
	"github.com/openkcm/registry/internal/model"
	"github.com/openkcm/registry/internal/service"
	"github.com/openkcm/registry/pkg/connections"
)

var (
	errSidecarDown = errors.New("sidecar down")
	errTransientDB = errors.New("transient database error")
)

type recordingSnapshotSender struct {
	mu           sync.Mutex
	sentBatches  [][]pmetric.Metrics
	sentSnaps    []connections.Snapshot
	failErr      error
	failCallsRem int
	onSend       func(chunks []pmetric.Metrics) error
	closed       atomic.Bool
}

func (s *recordingSnapshotSender) Send(_ context.Context, chunks []pmetric.Metrics) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.onSend != nil {
		if err := s.onSend(chunks); err != nil {
			return err
		}
	}
	if s.failCallsRem > 0 {
		s.failCallsRem--
		return s.failErr
	}
	if s.failErr != nil && s.failCallsRem == -1 {
		return s.failErr
	}

	copied := make([]pmetric.Metrics, len(chunks))
	var frags []connections.SnapshotFragment
	for i, c := range chunks {
		cp := pmetric.NewMetrics()
		c.CopyTo(cp)
		copied[i] = cp

		decoded, err := connections.DecodeSnapshotFragments(cp)
		if err != nil {
			return err
		}
		frags = append(frags, decoded...)
	}
	snap, err := connections.AssembleSnapshot(frags)
	if err != nil {
		return err
	}

	s.sentBatches = append(s.sentBatches, copied)
	s.sentSnaps = append(s.sentSnaps, snap)
	return nil
}

func (s *recordingSnapshotSender) Close() error {
	s.closed.Store(true)
	return nil
}

func (s *recordingSnapshotSender) snapshots() []connections.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]connections.Snapshot, len(s.sentSnaps))
	copy(out, s.sentSnaps)
	return out
}

func (s *recordingSnapshotSender) batches() [][]pmetric.Metrics {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]pmetric.Metrics, len(s.sentBatches))
	copy(out, s.sentBatches)
	return out
}

func newTestPublisherConfig(landscape string) service.ConnectionsPublisherConfig {
	return service.ConnectionsPublisherConfig{
		Landscape:        landscape,
		DailyTime:        "01:00",
		ReportingRegions: []string{"EU", "US"},
		Policy: service.TenantPolicy{
			Statuses:              []string{"STATUS_ACTIVE", "STATUS_BLOCKED"},
			Roles:                 []string{"ROLE_LIVE"},
			OwnerTypes:            []string{"ownerType1"},
			TerminatedGraceWindow: 168 * time.Hour,
		},
		QueryTimeout:            5 * time.Second,
		DeliveryTimeout:         5 * time.Second,
		RetryInterval:           50 * time.Millisecond,
		BuildClaimTTL:           5 * time.Minute,
		MaxDatapointsPerRequest: 500,
		AcknowledgedRetention:   90 * 24 * time.Hour,
	}
}

func cleanupLandscapePublications(t *testing.T, db *gorm.DB, landscape string) {
	t.Helper()
	t.Cleanup(func() {
		_ = db.Where("landscape = ?", landscape).Delete(&model.ConnectionsPublication{}).Error
	})
}

func readOutcomeCounter(t *testing.T, reader *sdkmetric.ManualReader, outcome string) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "kms.registry.connections.publications.total" {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, dp := range sum.DataPoints {
				if val, exists := dp.Attributes.Value(attribute.Key("outcome")); exists && val.AsString() == outcome {
					total += dp.Value
				}
			}
		}
	}
	return total
}

func readPendingOldestAge(t *testing.T, reader *sdkmetric.ManualReader) float64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "kms.registry.connections.pending.oldest_age_seconds" {
				continue
			}
			gauge, ok := m.Data.(metricdata.Gauge[float64])
			require.True(t, ok)
			if len(gauge.DataPoints) > 0 {
				return gauge.DataPoints[0].Value
			}
		}
	}
	return -1
}

func readLastAcknowledgedTimestamp(t *testing.T, reader *sdkmetric.ManualReader) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "kms.registry.connections.last_acknowledged_timestamp_seconds" {
				continue
			}
			gauge, ok := m.Data.(metricdata.Gauge[int64])
			require.True(t, ok)
			if len(gauge.DataPoints) > 0 {
				return gauge.DataPoints[0].Value
			}
		}
	}
	return 0
}

func TestConnectionsPublisherBeforeAndAfterDailyTime(t *testing.T) {
	db := newTestGormDB(t)
	landscape := "pub-sched-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	var currentTime atomic.Pointer[time.Time]
	before := time.Date(2026, 12, 9, 0, 30, 0, 0, time.UTC)
	currentTime.Store(&before)

	var countCalls atomic.Int32
	sender := &recordingSnapshotSender{}
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	pub, err := service.NewConnectionsPublisher(
		newTestPublisherConfig(landscape),
		db,
		sender,
		mp.Meter("test"),
		func() time.Time { return *currentTime.Load() },
	)
	require.NoError(t, err)
	service.SetCountFuncForTest(pub, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
		countCalls.Add(1)
		return []service.TenantConnectionCount{
			{TenantID: "kms-11111111-1111-4111-8111-111111111111", TenantRegion: "EU", Connections: 2},
		}, nil
	})

	// Before DailyTime (00:30 < 01:00): nothing queried or sent.
	service.TickForTest(pub, t.Context())
	assert.Equal(t, int32(0), countCalls.Load())
	assert.Empty(t, sender.snapshots())

	// Advance past DailyTime (01:05 >= 01:00): queried once, frozen, delivered, acknowledged.
	after := time.Date(2026, 12, 9, 1, 5, 0, 0, time.UTC)
	currentTime.Store(&after)
	service.TickForTest(pub, t.Context())
	assert.Equal(t, int32(1), countCalls.Load())
	require.Len(t, sender.snapshots(), 1)
	assert.Equal(t, "2026-12-09", sender.snapshots()[0].ReportDate)
	assert.Equal(t, int64(1), readOutcomeCounter(t, reader, "acknowledged"))
	assert.Equal(t, after.Unix(), readLastAcknowledgedTimestamp(t, reader))

	// Subsequent tick on the same day is a no-op.
	service.TickForTest(pub, t.Context())
	assert.Equal(t, int32(1), countCalls.Load())
	assert.Len(t, sender.snapshots(), 1)
}

func TestConnectionsPublisherConcurrentExactlyOnce(t *testing.T) {
	db := newTestGormDB(t)
	landscape := "pub-conc-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	now := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
	var countCalls atomic.Int32
	sender := &recordingSnapshotSender{}

	makePub := func() *service.ConnectionsPublisher {
		pub, err := service.NewConnectionsPublisher(
			newTestPublisherConfig(landscape),
			db,
			sender,
			nil,
			func() time.Time { return now },
		)
		require.NoError(t, err)
		service.SetCountFuncForTest(pub, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
			countCalls.Add(1)
			time.Sleep(30 * time.Millisecond)
			return []service.TenantConnectionCount{
				{TenantID: "kms-11111111-1111-4111-8111-111111111111", TenantRegion: "EU", Connections: 5},
			}, nil
		})
		return pub
	}

	pub1 := makePub()
	pub2 := makePub()

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	var err1, err2 error
	go func() {
		defer wg.Done()
		<-start
		err1 = pub1.PublishDate(t.Context(), "2026-12-09")
	}()
	go func() {
		defer wg.Done()
		<-start
		err2 = pub2.PublishDate(t.Context(), "2026-12-09")
	}()
	close(start)
	wg.Wait()

	require.NoError(t, err1)
	require.NoError(t, err2)
	assert.Equal(t, int32(1), countCalls.Load(), "exactly one replica must execute the count query")
	assert.Len(t, sender.snapshots(), 1)
}

func TestConnectionsPublisherExpiredTakeoverAndFencedStaleBuilder(t *testing.T) {
	db := newTestGormDB(t)
	landscape := "pub-fence-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	var clock atomic.Pointer[time.Time]
	t0 := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
	clock.Store(&t0)

	cfg := newTestPublisherConfig(landscape)
	cfg.BuildClaimTTL = 2 * time.Minute

	senderA := &recordingSnapshotSender{}
	senderB := &recordingSnapshotSender{}
	readerA := sdkmetric.NewManualReader()
	mpA := sdkmetric.NewMeterProvider(sdkmetric.WithReader(readerA))

	pubA, err := service.NewConnectionsPublisher(cfg, db, senderA, mpA.Meter("testA"), func() time.Time { return *clock.Load() })
	require.NoError(t, err)
	pubB, err := service.NewConnectionsPublisher(cfg, db, senderB, nil, func() time.Time { return *clock.Load() })
	require.NoError(t, err)

	aStarted := make(chan struct{})
	releaseA := make(chan struct{})

	service.SetCountFuncForTest(pubA, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
		close(aStarted)
		<-releaseA
		return []service.TenantConnectionCount{
			{TenantID: "kms-stale-builder", TenantRegion: "EU", Connections: 999},
		}, nil
	})
	service.SetCountFuncForTest(pubB, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
		return []service.TenantConnectionCount{
			{TenantID: "kms-fresh-builder", TenantRegion: "US", Connections: 7},
		}, nil
	})

	aDone := make(chan error, 1)
	go func() {
		aDone <- pubA.PublishDate(t.Context(), "2026-12-09")
	}()

	<-aStarted

	// Advance clock past BuildClaimTTL so pubB takes over the expired BUILDING claim.
	t1 := t0.Add(3 * time.Minute)
	clock.Store(&t1)

	require.NoError(t, pubB.PublishDate(t.Context(), "2026-12-09"))
	require.Len(t, senderB.snapshots(), 1)
	assert.Equal(t, "kms-fresh-builder", senderB.snapshots()[0].Rows[0].GlobalTenantID)

	// Release stale builder A: its fenced UPDATE matches 0 rows and must NOT overwrite or send.
	close(releaseA)
	require.NoError(t, <-aDone)
	assert.Empty(t, senderA.snapshots(), "stale builder must not emit its discarded snapshot")
	assert.Equal(t, int64(1), readOutcomeCounter(t, readerA, "claim_lost"))

	// Verify DB still holds builder B's acknowledged snapshot.
	var stored model.ConnectionsPublication
	require.NoError(t, db.Where("landscape = ? AND report_date = ?", landscape, "2026-12-09").First(&stored).Error)
	assert.Equal(t, model.PublicationStateAcknowledged, stored.State)
	assert.Equal(t, senderB.snapshots()[0].SnapshotID, stored.SnapshotID)
}

func TestConnectionsPublisherPendingResumeWithoutRequery(t *testing.T) {
	db := newTestGormDB(t)
	landscape := "pub-resume-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	var clock atomic.Pointer[time.Time]
	t0 := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
	clock.Store(&t0)

	var countCalls atomic.Int32
	sender := &recordingSnapshotSender{
		failErr:      errSidecarDown,
		failCallsRem: 1,
	}
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	pub1, err := service.NewConnectionsPublisher(newTestPublisherConfig(landscape), db, sender, mp.Meter("test"), func() time.Time { return *clock.Load() })
	require.NoError(t, err)
	service.SetCountFuncForTest(pub1, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
		countCalls.Add(1)
		return []service.TenantConnectionCount{
			{TenantID: "kms-11111111-1111-4111-8111-111111111111", TenantRegion: "EU", Connections: 3},
		}, nil
	})

	// First attempt counts, freezes PENDING, then fails OTLP delivery.
	err = pub1.PublishDate(t.Context(), "2026-12-09")
	require.Error(t, err)
	assert.Equal(t, int32(1), countCalls.Load())
	assert.Empty(t, sender.snapshots())

	var pendingRow model.ConnectionsPublication
	require.NoError(t, db.Where("landscape = ? AND report_date = ?", landscape, "2026-12-09").First(&pendingRow).Error)
	assert.Equal(t, model.PublicationStatePending, pendingRow.State)
	frozenSnapshotID := pendingRow.SnapshotID
	frozenObservedAt := *pendingRow.ObservedAt

	// Advance clock by 10 minutes and check pending oldest age gauge.
	t1 := t0.Add(10 * time.Minute)
	clock.Store(&t1)
	assert.InDelta(t, 600.0, readPendingOldestAge(t, reader), 1.0)

	// Simulate pod restart with a fresh ConnectionsPublisher whose count function would return different data.
	pub2, err := service.NewConnectionsPublisher(newTestPublisherConfig(landscape), db, sender, nil, func() time.Time { return *clock.Load() })
	require.NoError(t, err)
	service.SetCountFuncForTest(pub2, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
		countCalls.Add(1)
		return []service.TenantConnectionCount{
			{TenantID: "kms-mutated-after-crash", TenantRegion: "US", Connections: 99},
		}, nil
	})

	require.NoError(t, pub2.ResumePending(t.Context()))
	assert.Equal(t, int32(1), countCalls.Load(), "ResumePending must not re-query tenants/systems")
	require.Len(t, sender.snapshots(), 1)
	assert.Equal(t, frozenSnapshotID, sender.snapshots()[0].SnapshotID)
	assert.True(t, frozenObservedAt.Equal(sender.snapshots()[0].ObservedAt))
	assert.Equal(t, "kms-11111111-1111-4111-8111-111111111111", sender.snapshots()[0].Rows[0].GlobalTenantID)
	assert.Equal(t, int64(3), sender.snapshots()[0].Rows[0].Connections)
	assert.InDelta(t, 0.0, readPendingOldestAge(t, reader), 0.1)
}

func TestConnectionsPublisherMultiDayPendingOrderAcrossMidnight(t *testing.T) {
	db := newTestGormDB(t)
	landscape := "pub-backlog-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	// Seed two PENDING rows from prior days out of order.
	for _, d := range []string{"2026-12-08", "2026-12-07"} {
		obs, err := time.Parse("2006-01-02", d)
		require.NoError(t, err)
		obs = obs.Add(time.Hour).UTC()
		snap, err := service.BuildConnectionsSnapshot(
			connections.SnapshotHeader{
				SchemaVersion: connections.SchemaVersion,
				Landscape:     landscape,
				ReportDate:    d,
				SnapshotID:    uuid.New().String(),
				ObservedAt:    obs,
			},
			[]service.TenantConnectionCount{
				{TenantID: "kms-tenant-" + d, TenantRegion: "EU", Connections: 1},
			},
			[]string{"EU", "US"},
		)
		require.NoError(t, err)
		raw, err := json.Marshal(snap)
		require.NoError(t, err)

		require.NoError(t, db.Create(&model.ConnectionsPublication{
			Landscape:    landscape,
			ReportDate:   d,
			State:        model.PublicationStatePending,
			SnapshotID:   snap.SnapshotID,
			ObservedAt:   &obs,
			SnapshotJSON: raw,
		}).Error)
	}

	now := time.Date(2026, 12, 9, 1, 5, 0, 0, time.UTC)
	sender := &recordingSnapshotSender{}
	pub, err := service.NewConnectionsPublisher(newTestPublisherConfig(landscape), db, sender, nil, func() time.Time { return now })
	require.NoError(t, err)
	service.SetCountFuncForTest(pub, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
		return []service.TenantConnectionCount{
			{TenantID: "kms-tenant-2026-12-09", TenantRegion: "US", Connections: 0},
		}, nil
	})

	// One tick resumes 2026-12-07, then 2026-12-08 in report_date ASC order, then builds/sends 2026-12-09.
	service.TickForTest(pub, t.Context())

	snaps := sender.snapshots()
	require.Len(t, snaps, 3)
	assert.Equal(t, "2026-12-07", snaps[0].ReportDate)
	assert.Equal(t, "2026-12-08", snaps[1].ReportDate)
	assert.Equal(t, "2026-12-09", snaps[2].ReportDate)
}

func TestConnectionsPublisherMissingYesterdayNoBackfill(t *testing.T) {
	db := newTestGormDB(t)
	landscape := "pub-missed-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	// Seed an acknowledged row for 2026-12-07; 2026-12-08 is missing.
	ackAt := time.Date(2026, 12, 7, 1, 5, 0, 0, time.UTC)
	require.NoError(t, db.Create(&model.ConnectionsPublication{
		Landscape:      landscape,
		ReportDate:     "2026-12-07",
		State:          model.PublicationStateAcknowledged,
		SnapshotID:     uuid.New().String(),
		ObservedAt:     &ackAt,
		AcknowledgedAt: &ackAt,
	}).Error)

	now := time.Date(2026, 12, 9, 0, 30, 0, 0, time.UTC)
	var countCalls atomic.Int32
	sender := &recordingSnapshotSender{}
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	pub, err := service.NewConnectionsPublisher(newTestPublisherConfig(landscape), db, sender, mp.Meter("test"), func() time.Time { return now })
	require.NoError(t, err)
	service.SetCountFuncForTest(pub, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
		countCalls.Add(1)
		return nil, nil
	})

	// Tick detects missing 2026-12-08 without backfilling it.
	service.TickForTest(pub, t.Context())
	assert.Equal(t, int32(0), countCalls.Load())
	assert.Empty(t, sender.snapshots())
	assert.Equal(t, int64(1), readOutcomeCounter(t, reader, "missed_date"))

	// Explicit PublishDate for missing yesterday also refuses backfill.
	require.NoError(t, pub.PublishDate(t.Context(), "2026-12-08"))
	assert.Equal(t, int32(0), countCalls.Load())
	assert.Equal(t, int64(2), readOutcomeCounter(t, reader, "missed_date"))

	var count int64
	require.NoError(t, db.Model(&model.ConnectionsPublication{}).Where("landscape = ? AND report_date = ?", landscape, "2026-12-08").Count(&count).Error)
	assert.Equal(t, int64(0), count)
}

func TestConnectionsPublisherLargeSnapshotChunking(t *testing.T) {
	db := newTestGormDB(t)
	landscape := "pub-large-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	now := time.Date(2026, 12, 9, 1, 10, 0, 0, time.UTC)
	sender := &recordingSnapshotSender{}
	cfg := newTestPublisherConfig(landscape)
	cfg.MaxDatapointsPerRequest = 500

	pub, err := service.NewConnectionsPublisher(cfg, db, sender, nil, func() time.Time { return now })
	require.NoError(t, err)

	const totalTenants = 2501
	service.SetCountFuncForTest(pub, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
		out := make([]service.TenantConnectionCount, totalTenants)
		for i := range totalTenants {
			region := "EU"
			if i%2 == 1 {
				region = "US"
			}
			out[i] = service.TenantConnectionCount{
				TenantID:     fmt.Sprintf("kms-%08d-0000-4000-8000-000000000000", i),
				TenantRegion: region,
				Connections:  int64(i % 4),
			}
		}
		return out, nil
	})

	require.NoError(t, pub.PublishDate(t.Context(), "2026-12-09"))

	batches := sender.batches()
	require.Len(t, batches, 1)
	// 2501 rows / 500 = 5 full chunks of 500 + 1 final chunk of 1 row + 1 manifest = 6 chunks.
	assert.Len(t, batches[0], 6)
	for _, chunk := range batches[0] {
		assert.LessOrEqual(t, chunk.DataPointCount(), 500)
	}

	snaps := sender.snapshots()
	require.Len(t, snaps, 1)
	assert.Equal(t, int64(totalTenants), snaps[0].Manifest.ExpectedRows)
	assert.Len(t, snaps[0].Rows, totalTenants)
}

func TestConnectionsPublisherRetentionPrunesAcknowledgedPreservesPending(t *testing.T) {
	db := newTestGormDB(t)
	landscape := "pub-retain-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	now := time.Date(2026, 12, 9, 1, 5, 0, 0, time.UTC)
	oldAckAt := now.Add(-95 * 24 * time.Hour)
	recentAckAt := now.Add(-10 * 24 * time.Hour)
	veryOldPendingAt := now.Add(-120 * 24 * time.Hour)

	// Old ACKNOWLEDGED cold-start-skip (>90d): must also be pruned automatically via acknowledged_at.
	oldColdStartAt := now.Add(-92 * 24 * time.Hour)
	require.NoError(t, db.Create(&model.ConnectionsPublication{
		Landscape:      landscape,
		ReportDate:     "2026-09-04",
		State:          model.PublicationStateAcknowledged,
		SnapshotID:     "cold-start-skip",
		AcknowledgedAt: &oldColdStartAt,
	}).Error)

	// Old ACKNOWLEDGED (>90d): must be pruned.
	require.NoError(t, db.Create(&model.ConnectionsPublication{
		Landscape:      landscape,
		ReportDate:     "2026-09-01",
		State:          model.PublicationStateAcknowledged,
		SnapshotID:     uuid.New().String(),
		ObservedAt:     &oldAckAt,
		AcknowledgedAt: &oldAckAt,
	}).Error)

	// Recent ACKNOWLEDGED (<90d): must be kept.
	require.NoError(t, db.Create(&model.ConnectionsPublication{
		Landscape:      landscape,
		ReportDate:     "2026-11-29",
		State:          model.PublicationStateAcknowledged,
		SnapshotID:     uuid.New().String(),
		ObservedAt:     &recentAckAt,
		AcknowledgedAt: &recentAckAt,
	}).Error)

	// Very old PENDING (>90d): must NEVER be deleted by retention cleanup.
	oldPendingSnap, err := service.BuildConnectionsSnapshot(
		connections.SnapshotHeader{
			SchemaVersion: connections.SchemaVersion,
			Landscape:     landscape,
			ReportDate:    "2026-08-11",
			SnapshotID:    uuid.New().String(),
			ObservedAt:    veryOldPendingAt,
		},
		nil,
		[]string{"EU", "US"},
	)
	require.NoError(t, err)
	oldPendingJSON, err := json.Marshal(oldPendingSnap)
	require.NoError(t, err)
	require.NoError(t, db.Create(&model.ConnectionsPublication{
		Landscape:    landscape,
		ReportDate:   "2026-08-11",
		State:        model.PublicationStatePending,
		SnapshotID:   oldPendingSnap.SnapshotID,
		ObservedAt:   &veryOldPendingAt,
		SnapshotJSON: oldPendingJSON,
	}).Error)

	sender := &recordingSnapshotSender{}
	pub, err := service.NewConnectionsPublisher(newTestPublisherConfig(landscape), db, sender, nil, func() time.Time { return now })
	require.NoError(t, err)
	service.SetCountFuncForTest(pub, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
		return nil, nil
	})

	// Publish today's snapshot, which runs pruning after acknowledgment.
	require.NoError(t, pub.PublishDate(t.Context(), "2026-12-09"))

	var remaining []model.ConnectionsPublication
	require.NoError(t, db.Where("landscape = ?", landscape).Order("report_date ASC").Find(&remaining).Error)

	dates := make([]string, len(remaining))
	for i, r := range remaining {
		dates[i] = r.ReportDate
	}
	assert.Equal(t, []string{"2026-08-11", "2026-11-29", "2026-12-09"}, dates)
	assert.Equal(t, model.PublicationStatePending, remaining[0].State, "old PENDING row must survive 90d cleanup")
}

func TestConnectionsPublisherRunGracefulCancel(t *testing.T) {
	db := newTestGormDB(t)
	landscape := "pub-run-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	// Seed prior history so Run treats this as a Day 2+ restart rather than a cold start.
	yesterdayAck := time.Date(2026, 12, 8, 1, 5, 0, 0, time.UTC)
	require.NoError(t, db.Create(&model.ConnectionsPublication{
		Landscape:      landscape,
		ReportDate:     "2026-12-08",
		State:          model.PublicationStateAcknowledged,
		SnapshotID:     uuid.New().String(),
		ObservedAt:     &yesterdayAck,
		AcknowledgedAt: &yesterdayAck,
	}).Error)

	now := time.Date(2026, 12, 9, 1, 5, 0, 0, time.UTC)
	sender := &recordingSnapshotSender{}
	pub, err := service.NewConnectionsPublisher(newTestPublisherConfig(landscape), db, sender, nil, func() time.Time { return now })
	require.NoError(t, err)
	service.SetCountFuncForTest(pub, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
		return []service.TenantConnectionCount{
			{TenantID: "kms-11111111-1111-4111-8111-111111111111", TenantRegion: "EU", Connections: 1},
		}, nil
	})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- pub.Run(ctx)
	}()

	require.Eventually(t, func() bool {
		var row model.ConnectionsPublication
		err := db.Where("landscape = ? AND report_date = ?", landscape, "2026-12-09").First(&row).Error
		return err == nil && row.State == model.PublicationStateAcknowledged
	}, 2*time.Second, 10*time.Millisecond)

	cancel()
	require.NoError(t, <-done)
	assert.Len(t, sender.snapshots(), 1)
}

func TestConnectionsPublisherColdStartAfterDailyTime(t *testing.T) {
	db := newTestGormDB(t)
	landscape := "pub-cold-after-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	var clock atomic.Pointer[time.Time]
	day1 := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	clock.Store(&day1)

	var countCalls atomic.Int32
	sender := &recordingSnapshotSender{}
	cfg := newTestPublisherConfig(landscape)
	cfg.RetryInterval = 20 * time.Millisecond

	pub, err := service.NewConnectionsPublisher(cfg, db, sender, nil, func() time.Time { return *clock.Load() })
	require.NoError(t, err)
	service.SetCountFuncForTest(pub, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
		countCalls.Add(1)
		return []service.TenantConnectionCount{
			{TenantID: "kms-11111111-1111-4111-8111-111111111111", TenantRegion: "EU", Connections: 3},
		}, nil
	})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- pub.Run(ctx)
	}()

	// Verify the cold-start-skip audit marker is persisted with ACKNOWLEDGED state.
	require.Eventually(t, func() bool {
		var row model.ConnectionsPublication
		err := db.Where("landscape = ? AND report_date = ?", landscape, "2026-12-09").First(&row).Error
		return err == nil && row.State == model.PublicationStateAcknowledged && row.SnapshotID == "cold-start-skip" && row.AcknowledgedAt != nil
	}, 2*time.Second, 10*time.Millisecond)

	// Allow another tick on day 1 and confirm count/sender are never invoked and ResumePending ignores the skip row.
	time.Sleep(60 * time.Millisecond)
	require.NoError(t, pub.ResumePending(t.Context()))
	assert.Equal(t, int32(0), countCalls.Load())
	assert.Empty(t, sender.snapshots())

	// Advance clock to tomorrow's DailyTime: publication runs normally.
	day2 := time.Date(2026, 12, 10, 1, 5, 0, 0, time.UTC)
	clock.Store(&day2)

	require.Eventually(t, func() bool {
		var row model.ConnectionsPublication
		err := db.Where("landscape = ? AND report_date = ?", landscape, "2026-12-10").First(&row).Error
		return err == nil && row.State == model.PublicationStateAcknowledged
	}, 2*time.Second, 10*time.Millisecond)

	cancel()
	require.NoError(t, <-done)

	assert.Equal(t, int32(1), countCalls.Load())
	require.Len(t, sender.snapshots(), 1)
	assert.Equal(t, "2026-12-10", sender.snapshots()[0].ReportDate)
}

func TestConnectionsPublisherColdStartBeforeDailyTime(t *testing.T) {
	db := newTestGormDB(t)
	landscape := "pub-cold-before-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	var clock atomic.Pointer[time.Time]
	before := time.Date(2026, 12, 9, 0, 30, 0, 0, time.UTC)
	clock.Store(&before)

	var countCalls atomic.Int32
	sender := &recordingSnapshotSender{}
	cfg := newTestPublisherConfig(landscape)
	cfg.RetryInterval = 20 * time.Millisecond

	pub, err := service.NewConnectionsPublisher(cfg, db, sender, nil, func() time.Time { return *clock.Load() })
	require.NoError(t, err)
	service.SetCountFuncForTest(pub, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
		countCalls.Add(1)
		return []service.TenantConnectionCount{
			{TenantID: "kms-11111111-1111-4111-8111-111111111111", TenantRegion: "EU", Connections: 2},
		}, nil
	})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- pub.Run(ctx)
	}()

	time.Sleep(60 * time.Millisecond)

	// No cold-start-skip row inserted before DailyTime.
	var rowCount int64
	require.NoError(t, db.Model(&model.ConnectionsPublication{}).Where("landscape = ?", landscape).Count(&rowCount).Error)
	assert.Equal(t, int64(0), rowCount)
	assert.Equal(t, int32(0), countCalls.Load())

	// Once clock reaches DailyTime, today's snapshot publishes normally.
	atDaily := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
	clock.Store(&atDaily)

	require.Eventually(t, func() bool {
		var row model.ConnectionsPublication
		err := db.Where("landscape = ? AND report_date = ?", landscape, "2026-12-09").First(&row).Error
		return err == nil && row.State == model.PublicationStateAcknowledged
	}, 2*time.Second, 10*time.Millisecond)

	cancel()
	require.NoError(t, <-done)

	assert.Equal(t, int32(1), countCalls.Load())
	require.Len(t, sender.snapshots(), 1)
	assert.Equal(t, "2026-12-09", sender.snapshots()[0].ReportDate)
}

func TestConnectionsPublisherRestartAfterDailyTimeWithPriorHistory(t *testing.T) {
	db := newTestGormDB(t)
	landscape := "pub-restart-day2-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	yesterdayAck := time.Date(2026, 12, 8, 1, 2, 0, 0, time.UTC)
	require.NoError(t, db.Create(&model.ConnectionsPublication{
		Landscape:      landscape,
		ReportDate:     "2026-12-08",
		State:          model.PublicationStateAcknowledged,
		SnapshotID:     uuid.New().String(),
		ObservedAt:     &yesterdayAck,
		AcknowledgedAt: &yesterdayAck,
	}).Error)

	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	var countCalls atomic.Int32
	sender := &recordingSnapshotSender{}
	pub, err := service.NewConnectionsPublisher(newTestPublisherConfig(landscape), db, sender, nil, func() time.Time { return now })
	require.NoError(t, err)
	service.SetCountFuncForTest(pub, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
		countCalls.Add(1)
		return []service.TenantConnectionCount{
			{TenantID: "kms-11111111-1111-4111-8111-111111111111", TenantRegion: "EU", Connections: 5},
		}, nil
	})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- pub.Run(ctx)
	}()

	require.Eventually(t, func() bool {
		var row model.ConnectionsPublication
		err := db.Where("landscape = ? AND report_date = ?", landscape, "2026-12-09").First(&row).Error
		return err == nil && row.State == model.PublicationStateAcknowledged
	}, 2*time.Second, 10*time.Millisecond)

	cancel()
	require.NoError(t, <-done)

	assert.Equal(t, int32(1), countCalls.Load())
	require.Len(t, sender.snapshots(), 1)
	assert.Equal(t, "2026-12-09", sender.snapshots()[0].ReportDate)

	var row model.ConnectionsPublication
	require.NoError(t, db.Where("landscape = ? AND report_date = ?", landscape, "2026-12-09").First(&row).Error)
	assert.NotEqual(t, "cold-start-skip", row.SnapshotID)
	assert.Equal(t, model.PublicationStateAcknowledged, row.State)
}

func TestConnectionsPublisherColdStartLandscapeIsolation(t *testing.T) {
	db := newTestGormDB(t)
	otherLandscape := "pub-other-" + uuid.New().String()
	targetLandscape := "pub-target-" + uuid.New().String()
	cleanupLandscapePublications(t, db, otherLandscape)
	cleanupLandscapePublications(t, db, targetLandscape)

	yesterdayAck := time.Date(2026, 12, 8, 1, 2, 0, 0, time.UTC)
	require.NoError(t, db.Create(&model.ConnectionsPublication{
		Landscape:      otherLandscape,
		ReportDate:     "2026-12-08",
		State:          model.PublicationStateAcknowledged,
		SnapshotID:     uuid.New().String(),
		ObservedAt:     &yesterdayAck,
		AcknowledgedAt: &yesterdayAck,
	}).Error)

	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	var countCalls atomic.Int32
	sender := &recordingSnapshotSender{}
	cfg := newTestPublisherConfig(targetLandscape)
	cfg.RetryInterval = 20 * time.Millisecond

	pub, err := service.NewConnectionsPublisher(cfg, db, sender, nil, func() time.Time { return now })
	require.NoError(t, err)
	service.SetCountFuncForTest(pub, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
		countCalls.Add(1)
		return nil, nil
	})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- pub.Run(ctx)
	}()

	require.Eventually(t, func() bool {
		var row model.ConnectionsPublication
		err := db.Where("landscape = ? AND report_date = ?", targetLandscape, "2026-12-09").First(&row).Error
		return err == nil && row.SnapshotID == "cold-start-skip" && row.State == model.PublicationStateAcknowledged
	}, 2*time.Second, 10*time.Millisecond)

	time.Sleep(50 * time.Millisecond)
	cancel()
	require.NoError(t, <-done)

	assert.Equal(t, int32(0), countCalls.Load())
	assert.Empty(t, sender.snapshots())
}

func TestConnectionsPublisherConcurrentColdStart(t *testing.T) {
	db := newTestGormDB(t)
	landscape := "pub-cold-conc-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	var countCalls atomic.Int32
	sender := &recordingSnapshotSender{}
	cfg := newTestPublisherConfig(landscape)
	cfg.RetryInterval = 20 * time.Millisecond

	makePub := func() *service.ConnectionsPublisher {
		pub, err := service.NewConnectionsPublisher(cfg, db, sender, nil, func() time.Time { return now })
		require.NoError(t, err)
		service.SetCountFuncForTest(pub, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
			countCalls.Add(1)
			return nil, nil
		})
		return pub
	}

	pub1 := makePub()
	pub2 := makePub()

	ctx, cancel := context.WithCancel(t.Context())
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	var err1, err2 error
	go func() {
		defer wg.Done()
		<-start
		err1 = pub1.Run(ctx)
	}()
	go func() {
		defer wg.Done()
		<-start
		err2 = pub2.Run(ctx)
	}()
	close(start)

	require.Eventually(t, func() bool {
		var row model.ConnectionsPublication
		err := db.Where("landscape = ? AND report_date = ?", landscape, "2026-12-09").First(&row).Error
		return err == nil && row.SnapshotID == "cold-start-skip" && row.State == model.PublicationStateAcknowledged
	}, 2*time.Second, 10*time.Millisecond)

	time.Sleep(60 * time.Millisecond)
	cancel()
	wg.Wait()

	require.NoError(t, err1)
	require.NoError(t, err2)
	assert.Equal(t, int32(0), countCalls.Load())
	assert.Empty(t, sender.snapshots())

	var rows []model.ConnectionsPublication
	require.NoError(t, db.Where("landscape = ?", landscape).Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, "cold-start-skip", rows[0].SnapshotID)
}

func TestConnectionsPublisherColdStartTransientDBError(t *testing.T) {
	db := newTestGormDB(t)
	errDB := newTestGormDB(t)
	landscape := "pub-cold-err-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	var injectedQueryFailures atomic.Int32
	injectedQueryFailures.Store(2)
	var queryAttempts atomic.Int32
	require.NoError(t, errDB.Callback().Row().Before("gorm:row").Register("test:inject_cold_start_query_err", func(tx *gorm.DB) {
		queryAttempts.Add(1)
		if injectedQueryFailures.Add(-1) >= 0 {
			_ = tx.AddError(errTransientDB)
		}
	}))

	var injectedExecFailures atomic.Int32
	injectedExecFailures.Store(1)
	var execAttempts atomic.Int32
	require.NoError(t, errDB.Callback().Raw().Before("gorm:raw").Register("test:inject_cold_start_exec_err", func(tx *gorm.DB) {
		execAttempts.Add(1)
		if injectedExecFailures.Add(-1) >= 0 {
			_ = tx.AddError(errTransientDB)
		}
	}))

	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	var countCalls atomic.Int32
	sender := &recordingSnapshotSender{}
	cfg := newTestPublisherConfig(landscape)
	cfg.RetryInterval = 20 * time.Millisecond

	pub, err := service.NewConnectionsPublisher(cfg, errDB, sender, nil, func() time.Time { return now })
	require.NoError(t, err)
	service.SetCountFuncForTest(pub, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
		countCalls.Add(1)
		return nil, nil
	})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- pub.Run(ctx)
	}()

	// Wait until the first 2 failing ticks have passed and the 3rd succeeds with cold-start-skip.
	require.Eventually(t, func() bool {
		var row model.ConnectionsPublication
		err := db.Where("landscape = ? AND report_date = ?", landscape, "2026-12-09").First(&row).Error
		return err == nil && row.SnapshotID == "cold-start-skip" && row.State == model.PublicationStateAcknowledged
	}, 2*time.Second, 10*time.Millisecond)

	time.Sleep(50 * time.Millisecond)
	cancel()
	require.NoError(t, <-done)

	assert.GreaterOrEqual(t, queryAttempts.Load(), int32(3), "cold-start SELECT EXISTS should retry after transient DB errors")
	assert.GreaterOrEqual(t, execAttempts.Load(), int32(2), "cold-start INSERT should retry after transient DB error")
	assert.Equal(t, int32(0), countCalls.Load(), "must fail closed and never publish today while cold-start check errors")
	assert.Empty(t, sender.snapshots())
}

func TestConnectionsPublisherConcurrentPendingResumeSingleDelivery(t *testing.T) {
	db := newTestGormDB(t)
	landscape := "pub-pending-conc-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	now := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
	snap, err := service.BuildConnectionsSnapshot(
		connections.SnapshotHeader{
			SchemaVersion: connections.SchemaVersion,
			Landscape:     landscape,
			ReportDate:    "2026-12-09",
			SnapshotID:    uuid.New().String(),
			ObservedAt:    now.Add(-time.Minute),
		},
		[]service.TenantConnectionCount{
			{TenantID: "kms-11111111-1111-4111-8111-111111111111", TenantRegion: "EU", Connections: 4},
		},
		[]string{"EU", "US"},
	)
	require.NoError(t, err)
	raw, err := json.Marshal(snap)
	require.NoError(t, err)
	obs := snap.ObservedAt
	require.NoError(t, db.Create(&model.ConnectionsPublication{
		Landscape:    landscape,
		ReportDate:   "2026-12-09",
		State:        model.PublicationStatePending,
		SnapshotID:   snap.SnapshotID,
		ObservedAt:   &obs,
		SnapshotJSON: raw,
	}).Error)

	var sendCalls atomic.Int32
	sender := &recordingSnapshotSender{
		onSend: func(_ []pmetric.Metrics) error {
			sendCalls.Add(1)
			time.Sleep(40 * time.Millisecond)
			return nil
		},
	}

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	pub1, err := service.NewConnectionsPublisher(newTestPublisherConfig(landscape), db, sender, mp.Meter("pod1"), func() time.Time { return now })
	require.NoError(t, err)
	pub2, err := service.NewConnectionsPublisher(newTestPublisherConfig(landscape), db, sender, mp.Meter("pod2"), func() time.Time { return now })
	require.NoError(t, err)

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	var err1, err2 error
	go func() {
		defer wg.Done()
		<-start
		err1 = pub1.ResumePending(t.Context())
	}()
	go func() {
		defer wg.Done()
		<-start
		err2 = pub2.ResumePending(t.Context())
	}()
	close(start)
	wg.Wait()

	require.NoError(t, err1)
	require.NoError(t, err2)
	assert.Equal(t, int32(1), sendCalls.Load(), "only one pod should send the leased PENDING snapshot")
	assert.Equal(t, int64(1), readOutcomeCounter(t, reader, "acknowledged"))
}

func TestConnectionsPublisherExpiredDeliveryLeaseTakeoverAndFencedAck(t *testing.T) {
	db := newTestGormDB(t)
	landscape := "pub-deliver-fence-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	var clock atomic.Pointer[time.Time]
	t0 := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
	clock.Store(&t0)

	snap, err := service.BuildConnectionsSnapshot(
		connections.SnapshotHeader{
			SchemaVersion: connections.SchemaVersion,
			Landscape:     landscape,
			ReportDate:    "2026-12-09",
			SnapshotID:    uuid.New().String(),
			ObservedAt:    t0.Add(-time.Minute),
		},
		[]service.TenantConnectionCount{
			{TenantID: "kms-11111111-1111-4111-8111-111111111111", TenantRegion: "EU", Connections: 2},
		},
		[]string{"EU", "US"},
	)
	require.NoError(t, err)
	raw, err := json.Marshal(snap)
	require.NoError(t, err)
	obs := snap.ObservedAt
	require.NoError(t, db.Create(&model.ConnectionsPublication{
		Landscape:    landscape,
		ReportDate:   "2026-12-09",
		State:        model.PublicationStatePending,
		SnapshotID:   snap.SnapshotID,
		ObservedAt:   &obs,
		SnapshotJSON: raw,
	}).Error)

	cfg := newTestPublisherConfig(landscape)
	cfg.DeliveryTimeout = 30 * time.Second

	aSending := make(chan struct{})
	releaseA := make(chan struct{})
	senderA := &recordingSnapshotSender{
		onSend: func(_ []pmetric.Metrics) error {
			close(aSending)
			<-releaseA
			return nil
		},
	}
	senderB := &recordingSnapshotSender{}

	readerA := sdkmetric.NewManualReader()
	mpA := sdkmetric.NewMeterProvider(sdkmetric.WithReader(readerA))
	readerB := sdkmetric.NewManualReader()
	mpB := sdkmetric.NewMeterProvider(sdkmetric.WithReader(readerB))

	pubA, err := service.NewConnectionsPublisher(cfg, db, senderA, mpA.Meter("podA"), func() time.Time { return *clock.Load() })
	require.NoError(t, err)
	pubB, err := service.NewConnectionsPublisher(cfg, db, senderB, mpB.Meter("podB"), func() time.Time { return *clock.Load() })
	require.NoError(t, err)

	aDone := make(chan error, 1)
	go func() {
		aDone <- pubA.ResumePending(t.Context())
	}()
	<-aSending

	// Before lease expires, podB sees the active lease and skips sending.
	require.NoError(t, pubB.ResumePending(t.Context()))
	assert.Empty(t, senderB.snapshots())

	// Advance clock past DeliveryTimeout so podB takes over and acknowledges.
	t1 := t0.Add(31 * time.Second)
	clock.Store(&t1)
	require.NoError(t, pubB.ResumePending(t.Context()))
	require.Len(t, senderB.snapshots(), 1)
	assert.Equal(t, int64(1), readOutcomeCounter(t, readerB, "acknowledged"))

	// Release stalled podA: its fenced acknowledge sees RowsAffected == 0 and must not record acknowledged.
	close(releaseA)
	require.NoError(t, <-aDone)
	assert.Equal(t, int64(0), readOutcomeCounter(t, readerA, "acknowledged"))
	assert.Equal(t, int64(1), readOutcomeCounter(t, readerA, "claim_lost"))
}

func TestConnectionsPublisherFailedDeliveryReleasesLeaseImmediately(t *testing.T) {
	db := newTestGormDB(t)
	landscape := "pub-release-" + uuid.New().String()
	cleanupLandscapePublications(t, db, landscape)

	now := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
	failingSender := &recordingSnapshotSender{failErr: errSidecarDown, failCallsRem: 1}
	healthySender := &recordingSnapshotSender{}

	pubA, err := service.NewConnectionsPublisher(newTestPublisherConfig(landscape), db, failingSender, nil, func() time.Time { return now })
	require.NoError(t, err)
	service.SetCountFuncForTest(pubA, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
		return []service.TenantConnectionCount{
			{TenantID: "kms-11111111-1111-4111-8111-111111111111", TenantRegion: "EU", Connections: 1},
		}, nil
	})

	pubB, err := service.NewConnectionsPublisher(newTestPublisherConfig(landscape), db, healthySender, nil, func() time.Time { return now })
	require.NoError(t, err)

	// Pod A builds, freezes PENDING, fails delivery, and releases its delivery lease immediately.
	require.ErrorIs(t, pubA.PublishDate(t.Context(), "2026-12-09"), errSidecarDown)

	// Pod B retries at the exact same timestamp without waiting for DeliveryTimeout.
	require.NoError(t, pubB.ResumePending(t.Context()))
	require.Len(t, healthySender.snapshots(), 1)
}

func TestConnectionsPublisherConfigAndEdgeCases(t *testing.T) {
	db := newTestGormDB(t)
	sender := &recordingSnapshotSender{}

	t.Run("NewConnectionsPublisherConfig copies fields and applies defaults", func(t *testing.T) {
		cfg := service.NewConnectionsPublisherConfig(config.ConnectionsMetering{
			Enabled:          true,
			Landscape:        "dev",
			DailyTime:        "02:30",
			ReportingRegions: []string{"US", "EU"},
			Policy: config.ConnectionsPolicyCfg{
				Statuses:   []string{"STATUS_ACTIVE"},
				Roles:      []string{"ROLE_LIVE"},
				OwnerTypes: []string{"ownerType1"},
			},
		})
		assert.Equal(t, "dev", cfg.Landscape)
		assert.Equal(t, config.DefaultConnectionsQueryTimeout, cfg.QueryTimeout)
		assert.Equal(t, config.DefaultConnectionsMaxDatapointsPerReq, cfg.MaxDatapointsPerRequest)
		assert.Equal(t, config.DefaultConnectionsTerminatedGraceWindow, cfg.Policy.TerminatedGraceWindow)

		// Zero timing fields in ConnectionsPublisherConfig are normalized by NewConnectionsPublisher.
		minimalCfg := service.ConnectionsPublisherConfig{
			Landscape:        "dev-norm-" + uuid.New().String(),
			DailyTime:        "02:30",
			ReportingRegions: []string{"US", "EU"},
			Policy:           cfg.Policy,
		}
		pub, err := service.NewConnectionsPublisher(minimalCfg, db, sender, nil, nil)
		require.NoError(t, err)
		assert.NotNil(t, pub)
	})

	t.Run("NewConnectionsPublisher rejects invalid arguments and configs", func(t *testing.T) {
		validCfg := newTestPublisherConfig("valid-landscape")

		_, err := service.NewConnectionsPublisher(validCfg, nil, sender, nil, nil)
		assert.ErrorIs(t, err, service.ErrNilDB)

		_, err = service.NewConnectionsPublisher(validCfg, db, nil, nil, nil)
		assert.ErrorIs(t, err, service.ErrNilSnapshotSender)

		invalidCases := []struct {
			name  string
			patch func(c *service.ConnectionsPublisherConfig)
		}{
			{name: "empty landscape", patch: func(c *service.ConnectionsPublisherConfig) { c.Landscape = "" }},
			{name: "colon in landscape", patch: func(c *service.ConnectionsPublisherConfig) { c.Landscape = "a:b" }},
			{name: "short dailyTime", patch: func(c *service.ConnectionsPublisherConfig) { c.DailyTime = "1:00" }},
			{name: "invalid dailyTime", patch: func(c *service.ConnectionsPublisherConfig) { c.DailyTime = "25:99" }},
			{name: "empty reportingRegions", patch: func(c *service.ConnectionsPublisherConfig) { c.ReportingRegions = nil }},
			{name: "blank reportingRegion", patch: func(c *service.ConnectionsPublisherConfig) { c.ReportingRegions = []string{" "} }},
			{name: "duplicate reportingRegion", patch: func(c *service.ConnectionsPublisherConfig) { c.ReportingRegions = []string{"EU", "EU"} }},
			{name: "invalid policy", patch: func(c *service.ConnectionsPublisherConfig) { c.Policy.Statuses = nil }},
			{name: "negative duration", patch: func(c *service.ConnectionsPublisherConfig) { c.QueryTimeout = -time.Second }},
			{name: "negative maxDatapoints", patch: func(c *service.ConnectionsPublisherConfig) { c.MaxDatapointsPerRequest = -1 }},
		}
		for _, tc := range invalidCases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := validCfg
				tc.patch(&cfg)
				_, err := service.NewConnectionsPublisher(cfg, db, sender, nil, nil)
				assert.ErrorIs(t, err, service.ErrInvalidPublisherConfig)
			})
		}
	})

	t.Run("PublishDate handles invalid date, future date, past PENDING/ACKNOWLEDGED/BUILDING, and date drift", func(t *testing.T) {
		landscape := "pub-edges-" + uuid.New().String()
		cleanupLandscapePublications(t, db, landscape)

		var clock atomic.Pointer[time.Time]
		now := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
		clock.Store(&now)

		localSender := &recordingSnapshotSender{}
		pub, err := service.NewConnectionsPublisher(newTestPublisherConfig(landscape), db, localSender, nil, func() time.Time { return *clock.Load() })
		require.NoError(t, err)

		// Invalid report date format.
		assert.ErrorIs(t, pub.PublishDate(t.Context(), "not-a-date"), connections.ErrInvalidReportDate)

		// Future report date.
		assert.ErrorIs(t, pub.PublishDate(t.Context(), "2026-12-10"), service.ErrFutureReportDate)

		// Past ACKNOWLEDGED row is a clean no-op.
		ackAt := time.Date(2026, 12, 6, 1, 5, 0, 0, time.UTC)
		require.NoError(t, db.Create(&model.ConnectionsPublication{
			Landscape:      landscape,
			ReportDate:     "2026-12-06",
			State:          model.PublicationStateAcknowledged,
			SnapshotID:     uuid.New().String(),
			ObservedAt:     &ackAt,
			AcknowledgedAt: &ackAt,
		}).Error)
		require.NoError(t, pub.PublishDate(t.Context(), "2026-12-06"))
		assert.Empty(t, localSender.snapshots())

		// Past BUILDING row cannot be reconstructed from today's DB state (treated as missed).
		require.NoError(t, db.Create(&model.ConnectionsPublication{
			Landscape:  landscape,
			ReportDate: "2026-12-07",
			State:      model.PublicationStateBuilding,
		}).Error)
		require.NoError(t, pub.PublishDate(t.Context(), "2026-12-07"))
		assert.Empty(t, localSender.snapshots())

		// Past PENDING row is delivered as-is without re-querying.
		pastObs := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
		pastSnap, err := service.BuildConnectionsSnapshot(
			connections.SnapshotHeader{
				SchemaVersion: connections.SchemaVersion,
				Landscape:     landscape,
				ReportDate:    "2026-12-08",
				SnapshotID:    uuid.New().String(),
				ObservedAt:    pastObs,
			},
			nil,
			[]string{"EU", "US"},
		)
		require.NoError(t, err)
		pastJSON, err := json.Marshal(pastSnap)
		require.NoError(t, err)
		require.NoError(t, db.Create(&model.ConnectionsPublication{
			Landscape:    landscape,
			ReportDate:   "2026-12-08",
			State:        model.PublicationStatePending,
			SnapshotID:   pastSnap.SnapshotID,
			ObservedAt:   &pastObs,
			SnapshotJSON: pastJSON,
		}).Error)
		require.NoError(t, pub.PublishDate(t.Context(), "2026-12-08"))
		require.Len(t, localSender.snapshots(), 1)
		assert.Equal(t, "2026-12-08", localSender.snapshots()[0].ReportDate)
	})

	t.Run("buildFreezeAndDeliver handles count error, invalid build region, and UTC midnight drift", func(t *testing.T) {
		landscape := "pub-build-err-" + uuid.New().String()
		cleanupLandscapePublications(t, db, landscape)

		now := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
		localSender := &recordingSnapshotSender{}
		cfg := newTestPublisherConfig(landscape)
		cfg.BuildClaimTTL = time.Nanosecond // allow immediate re-claim across sub-checks

		pub, err := service.NewConnectionsPublisher(cfg, db, localSender, nil, func() time.Time { return now })
		require.NoError(t, err)

		// Count query error leaves BUILDING and returns error.
		service.SetCountFuncForTest(pub, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
			return nil, errTransientDB
		})
		assert.ErrorIs(t, pub.PublishDate(t.Context(), "2026-12-09"), errTransientDB)

		// BuildConnectionsSnapshot error (undeclared region) returns error.
		service.SetCountFuncForTest(pub, func(_ context.Context, _ time.Time) ([]service.TenantConnectionCount, error) {
			return []service.TenantConnectionCount{
				{TenantID: "kms-1", TenantRegion: "UNDECLARED", Connections: 1},
			}, nil
		})
		assert.Error(t, pub.PublishDate(t.Context(), "2026-12-09"))

		// UTC midnight drift between claim and count returns ErrSnapshotDateDrift.
		callNum := 0
		driftPub, err := service.NewConnectionsPublisher(cfg, db, localSender, nil, func() time.Time {
			callNum++
			if callNum == 1 {
				return time.Date(2026, 12, 9, 23, 59, 59, 0, time.UTC)
			}
			return time.Date(2026, 12, 10, 0, 0, 1, 0, time.UTC)
		})
		require.NoError(t, err)
		assert.ErrorIs(t, driftPub.PublishDate(t.Context(), "2026-12-09"), service.ErrSnapshotDateDrift)
	})

	t.Run("ResumePending rejects corrupt pending JSON and releases lease", func(t *testing.T) {
		landscape := "pub-corrupt-" + uuid.New().String()
		cleanupLandscapePublications(t, db, landscape)

		now := time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)
		require.NoError(t, db.Create(&model.ConnectionsPublication{
			Landscape:    landscape,
			ReportDate:   "2026-12-09",
			State:        model.PublicationStatePending,
			SnapshotID:   uuid.New().String(),
			ObservedAt:   &now,
			SnapshotJSON: []byte(`{"unexpected_field":true}`),
		}).Error)

		pub, err := service.NewConnectionsPublisher(newTestPublisherConfig(landscape), db, &recordingSnapshotSender{}, nil, func() time.Time { return now })
		require.NoError(t, err)
		assert.ErrorIs(t, pub.ResumePending(t.Context()), service.ErrInvalidPendingSnapshot)

		// Also test PublishDate hitting existing PENDING row directly when !claimed.
		assert.ErrorIs(t, pub.PublishDate(t.Context(), "2026-12-09"), service.ErrInvalidPendingSnapshot)
	})

	t.Run("nextWakeDelay wakes at DailyTime when sooner than RetryInterval", func(t *testing.T) {
		cfg := newTestPublisherConfig("pub-wake-" + uuid.New().String())
		cfg.DailyTime = "01:00"
		cfg.RetryInterval = 10 * time.Minute

		pub, err := service.NewConnectionsPublisher(cfg, db, sender, nil, nil)
		require.NoError(t, err)

		// 3 minutes before DailyTime -> returns 3m (< 10m RetryInterval).
		before := time.Date(2026, 12, 9, 0, 57, 0, 0, time.UTC)
		assert.Equal(t, 3*time.Minute, service.NextWakeDelayForTest(pub, before))

		// Well after DailyTime -> returns RetryInterval (10m).
		after := time.Date(2026, 12, 9, 5, 0, 0, 0, time.UTC)
		assert.Equal(t, 10*time.Minute, service.NextWakeDelayForTest(pub, after))
	})
}
