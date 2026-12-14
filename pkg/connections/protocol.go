package connections

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
)

// EncodeSnapshotFragment validates fragment structure and encodes it as OTLP integer Gauges
// (MetricSnapshot for rows, MetricSnapshotComplete for Manifest when non-nil).
func EncodeSnapshotFragment(fragment SnapshotFragment) (pmetric.Metrics, error) {
	if err := validateFragmentForEncode(fragment); err != nil {
		return pmetric.Metrics{}, err
	}

	header := normalizeHeader(fragment.SnapshotHeader)
	observedAtStr := header.ObservedAt.Format(time.RFC3339Nano)
	ts := pcommon.NewTimestampFromTime(header.ObservedAt)

	md := pmetric.NewMetrics()
	sm := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty()
	sm.Scope().SetName(InstrumentationScope)
	sm.Scope().SetVersion(SchemaVersion)

	if len(fragment.Rows) > 0 {
		encodeRowsMetric(sm.Metrics().AppendEmpty(), header, observedAtStr, ts, fragment.Rows)
	}
	if fragment.Manifest != nil {
		encodeManifestMetric(sm.Metrics().AppendEmpty(), header, observedAtStr, ts, *fragment.Manifest)
	}

	return md, nil
}

func validateFragmentForEncode(fragment SnapshotFragment) error {
	if err := validateHeader(fragment.SnapshotHeader); err != nil {
		return err
	}
	if len(fragment.Rows) == 0 && fragment.Manifest == nil {
		return fmt.Errorf("%w: fragment must contain at least one row or a manifest", ErrInvalidFragment)
	}

	var regionSet map[string]struct{}
	if fragment.Manifest != nil {
		var err error
		regionSet, err = validateManifest(*fragment.Manifest)
		if err != nil {
			return err
		}
	}

	return validateFragmentRows(fragment.Rows, regionSet)
}

func validateFragmentRows(rows []Row, regionSet map[string]struct{}) error {
	seenTenants := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		if err := validateRow(row); err != nil {
			return err
		}
		if regionSet != nil {
			if _, ok := regionSet[row.ReportingRegion]; !ok {
				return fmt.Errorf("%w: %q", ErrRegionNotDeclared, row.ReportingRegion)
			}
		}
		if _, dup := seenTenants[row.GlobalTenantID]; dup {
			return fmt.Errorf("%w: %q", ErrDuplicateTenant, row.GlobalTenantID)
		}
		seenTenants[row.GlobalTenantID] = struct{}{}
	}
	return nil
}

func encodeRowsMetric(m pmetric.Metric, header SnapshotHeader, observedAtStr string, ts pcommon.Timestamp, rows []Row) {
	m.SetName(MetricSnapshot)
	m.SetDescription("Daily CY612 logical-system connection count per tenant")
	m.SetUnit("1")
	gauge := m.SetEmptyGauge()

	for _, row := range rows {
		dp := gauge.DataPoints().AppendEmpty()
		dp.SetTimestamp(ts)
		dp.SetIntValue(row.Connections)
		putHeaderAttributes(dp.Attributes(), header, observedAtStr)
		dp.Attributes().PutStr(AttributeGlobalTenantID, row.GlobalTenantID)
		dp.Attributes().PutStr(AttributeReportingRegion, row.ReportingRegion)
	}
}

func encodeManifestMetric(m pmetric.Metric, header SnapshotHeader, observedAtStr string, ts pcommon.Timestamp, manifest CompletionManifest) {
	m.SetName(MetricSnapshotComplete)
	m.SetDescription("Completion manifest for a daily CY612 connections snapshot")
	m.SetUnit("1")
	gauge := m.SetEmptyGauge()

	dp := gauge.DataPoints().AppendEmpty()
	dp.SetTimestamp(ts)
	dp.SetIntValue(manifest.ExpectedRows)
	putHeaderAttributes(dp.Attributes(), header, observedAtStr)
	dp.Attributes().PutStr(AttributeSnapshotDigest, manifest.Digest)

	regionsSlice := dp.Attributes().PutEmptySlice(AttributeReportingRegions)
	for _, r := range sortedCopyStrings(manifest.ReportingRegions) {
		regionsSlice.AppendEmpty().SetStr(r)
	}
}

// EncodeSnapshot validates snapshot and encodes all rows plus the completion point
// into a single pmetric.Metrics payload.
func EncodeSnapshot(snapshot Snapshot) (pmetric.Metrics, error) {
	if err := ValidateSnapshot(snapshot); err != nil {
		return pmetric.Metrics{}, err
	}

	manifest := CompletionManifest{
		ReportingRegions: sortedCopyStrings(snapshot.Manifest.ReportingRegions),
		ExpectedRows:     snapshot.Manifest.ExpectedRows,
		Digest:           snapshot.Manifest.Digest,
	}

	return EncodeSnapshotFragment(SnapshotFragment{
		SnapshotHeader: normalizeHeader(snapshot.SnapshotHeader),
		Rows:           sortedCopyRows(snapshot.Rows),
		Manifest:       &manifest,
	})
}

// EncodeSnapshotChunks validates snapshot and splits it into bounded OTLP payloads
// with at most maxDatapoints datapoints per pmetric.Metrics (placing the completion
// manifest datapoint in the final chunk). maxDatapoints <= 0 defaults to a single payload.
func EncodeSnapshotChunks(snapshot Snapshot, maxDatapoints int) ([]pmetric.Metrics, error) {
	if err := ValidateSnapshot(snapshot); err != nil {
		return nil, err
	}

	if maxDatapoints <= 0 {
		md, err := EncodeSnapshot(snapshot)
		if err != nil {
			return nil, err
		}
		return []pmetric.Metrics{md}, nil
	}

	frags := buildChunkFragments(snapshot, maxDatapoints)
	chunks := make([]pmetric.Metrics, 0, len(frags))
	for _, frag := range frags {
		md, err := EncodeSnapshotFragment(frag)
		if err != nil {
			return nil, err
		}
		chunks = append(chunks, md)
	}
	return chunks, nil
}

func buildChunkFragments(snapshot Snapshot, maxDatapoints int) []SnapshotFragment {
	header := normalizeHeader(snapshot.SnapshotHeader)
	rows := sortedCopyRows(snapshot.Rows)
	manifest := CompletionManifest{
		ReportingRegions: sortedCopyStrings(snapshot.Manifest.ReportingRegions),
		ExpectedRows:     snapshot.Manifest.ExpectedRows,
		Digest:           snapshot.Manifest.Digest,
	}

	if len(rows) == 0 {
		return []SnapshotFragment{{
			SnapshotHeader: header,
			Manifest:       &manifest,
		}}
	}

	frags := make([]SnapshotFragment, 0, (len(rows)/maxDatapoints)+1)
	manifestAttached := false
	for start := 0; start < len(rows); start += maxDatapoints {
		end := min(start+maxDatapoints, len(rows))
		chunkRows := rows[start:end]
		frag := SnapshotFragment{
			SnapshotHeader: header,
			Rows:           chunkRows,
		}
		if end == len(rows) && len(chunkRows) < maxDatapoints {
			frag.Manifest = &manifest
			manifestAttached = true
		}
		frags = append(frags, frag)
	}

	if !manifestAttached {
		frags = append(frags, SnapshotFragment{
			SnapshotHeader: header,
			Manifest:       &manifest,
		})
	}
	return frags
}

type fragmentDecoder struct {
	builders map[string]*decodedFragmentBuilder
}

type decodedFragmentBuilder struct {
	header   SnapshotHeader
	rows     map[string]Row
	manifest *CompletionManifest
}

// DecodeSnapshotFragments extracts MetricSnapshot and MetricSnapshotComplete datapoints,
// grouping them into SnapshotFragments keyed by SnapshotID while rejecting malformed
// attributes, non-integer/negative/overflow values, or conflicting headers/rows/manifests
// within the batch. Ignores unrelated metric names.
func DecodeSnapshotFragments(md pmetric.Metrics) ([]SnapshotFragment, error) {
	dec := &fragmentDecoder{builders: make(map[string]*decodedFragmentBuilder)}

	rms := md.ResourceMetrics()
	for i := range rms.Len() {
		if err := dec.decodeScopeMetrics(rms.At(i).ScopeMetrics()); err != nil {
			return nil, err
		}
	}

	return dec.finalize()
}

func (d *fragmentDecoder) decodeScopeMetrics(sms pmetric.ScopeMetricsSlice) error {
	for j := range sms.Len() {
		ms := sms.At(j).Metrics()
		for k := range ms.Len() {
			if err := d.decodeMetric(ms.At(k)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *fragmentDecoder) decodeMetric(m pmetric.Metric) error {
	switch m.Name() {
	case MetricSnapshot:
		return d.decodeRowMetric(m)
	case MetricSnapshotComplete:
		return d.decodeManifestMetric(m)
	default:
		return nil
	}
}

func (d *fragmentDecoder) decodeRowMetric(m pmetric.Metric) error {
	if m.Type() != pmetric.MetricTypeGauge {
		return fmt.Errorf("%w: %s must be a Gauge, got %s", ErrInvalidMetricData, MetricSnapshot, m.Type())
	}

	dps := m.Gauge().DataPoints()
	for i := range dps.Len() {
		header, row, err := decodeRowDataPoint(dps.At(i))
		if err != nil {
			return err
		}
		b, err := d.getOrCreate(header)
		if err != nil {
			return err
		}
		if existing, dup := b.rows[row.GlobalTenantID]; dup {
			if existing != row {
				return fmt.Errorf("%w: conflicting row for tenant %q in snapshot %q", ErrConflictingFragment, row.GlobalTenantID, header.SnapshotID)
			}
			continue
		}
		b.rows[row.GlobalTenantID] = row
	}
	return nil
}

func (d *fragmentDecoder) decodeManifestMetric(m pmetric.Metric) error {
	if m.Type() != pmetric.MetricTypeGauge {
		return fmt.Errorf("%w: %s must be a Gauge, got %s", ErrInvalidMetricData, MetricSnapshotComplete, m.Type())
	}

	dps := m.Gauge().DataPoints()
	for i := range dps.Len() {
		header, manifest, err := decodeManifestDataPoint(dps.At(i))
		if err != nil {
			return err
		}
		b, err := d.getOrCreate(header)
		if err != nil {
			return err
		}
		if b.manifest != nil {
			if !manifestsEqual(*b.manifest, manifest) {
				return fmt.Errorf("%w: conflicting completion manifest for snapshot %q", ErrConflictingFragment, header.SnapshotID)
			}
			continue
		}
		mCopy := manifest
		b.manifest = &mCopy
	}
	return nil
}

func (d *fragmentDecoder) getOrCreate(header SnapshotHeader) (*decodedFragmentBuilder, error) {
	b, exists := d.builders[header.SnapshotID]
	if !exists {
		b = &decodedFragmentBuilder{
			header: header,
			rows:   make(map[string]Row),
		}
		d.builders[header.SnapshotID] = b
		return b, nil
	}
	if !headersEqual(b.header, header) {
		return nil, fmt.Errorf("%w: conflicting header for snapshot_id %q", ErrConflictingFragment, header.SnapshotID)
	}
	return b, nil
}

func (d *fragmentDecoder) finalize() ([]SnapshotFragment, error) {
	if len(d.builders) == 0 {
		return nil, nil
	}

	out := make([]SnapshotFragment, 0, len(d.builders))
	for _, b := range d.builders {
		frag, err := buildDecodedFragment(b)
		if err != nil {
			return nil, err
		}
		out = append(out, frag)
	}

	slices.SortFunc(out, func(a, b SnapshotFragment) int {
		return strings.Compare(a.SnapshotID, b.SnapshotID)
	})
	return out, nil
}

func buildDecodedFragment(b *decodedFragmentBuilder) (SnapshotFragment, error) {
	rows := make([]Row, 0, len(b.rows))
	for _, r := range b.rows {
		rows = append(rows, r)
	}
	rows = sortedCopyRows(rows)

	if b.manifest != nil {
		regionSet, err := validateReportingRegions(b.manifest.ReportingRegions)
		if err != nil {
			return SnapshotFragment{}, err
		}
		for _, r := range rows {
			if _, ok := regionSet[r.ReportingRegion]; !ok {
				return SnapshotFragment{}, fmt.Errorf("%w: %q", ErrRegionNotDeclared, r.ReportingRegion)
			}
		}
	}

	return SnapshotFragment{
		SnapshotHeader: b.header,
		Rows:           rows,
		Manifest:       b.manifest,
	}, nil
}

func putHeaderAttributes(attrs pcommon.Map, header SnapshotHeader, observedAtStr string) {
	attrs.PutStr(AttributeSchemaVersion, header.SchemaVersion)
	attrs.PutStr(AttributeLandscape, header.Landscape)
	attrs.PutStr(AttributeReportDate, header.ReportDate)
	attrs.PutStr(AttributeSnapshotID, header.SnapshotID)
	attrs.PutStr(AttributeObservedAt, observedAtStr)
}

func decodeRowDataPoint(dp pmetric.NumberDataPoint) (SnapshotHeader, Row, error) {
	if dp.ValueType() != pmetric.NumberDataPointValueTypeInt {
		return SnapshotHeader{}, Row{}, fmt.Errorf("%w: %s datapoint must have integer value, got %s", ErrInvalidMetricData, MetricSnapshot, dp.ValueType())
	}

	attrs := dp.Attributes()
	header, err := decodeHeaderAttributes(attrs)
	if err != nil {
		return SnapshotHeader{}, Row{}, err
	}

	gtid, err := requireStrAttr(attrs, AttributeGlobalTenantID)
	if err != nil {
		return SnapshotHeader{}, Row{}, err
	}

	region, err := requireStrAttr(attrs, AttributeReportingRegion)
	if err != nil {
		return SnapshotHeader{}, Row{}, err
	}

	row := Row{
		GlobalTenantID:  gtid,
		ReportingRegion: region,
		Connections:     dp.IntValue(),
	}
	if err := validateRow(row); err != nil {
		return SnapshotHeader{}, Row{}, err
	}

	return header, row, nil
}

func decodeManifestDataPoint(dp pmetric.NumberDataPoint) (SnapshotHeader, CompletionManifest, error) {
	if dp.ValueType() != pmetric.NumberDataPointValueTypeInt {
		return SnapshotHeader{}, CompletionManifest{}, fmt.Errorf("%w: %s datapoint must have integer value, got %s", ErrInvalidMetricData, MetricSnapshotComplete, dp.ValueType())
	}

	attrs := dp.Attributes()
	header, err := decodeHeaderAttributes(attrs)
	if err != nil {
		return SnapshotHeader{}, CompletionManifest{}, err
	}

	digest, err := requireStrAttr(attrs, AttributeSnapshotDigest)
	if err != nil {
		return SnapshotHeader{}, CompletionManifest{}, err
	}

	regions, err := decodeReportingRegionsAttr(attrs)
	if err != nil {
		return SnapshotHeader{}, CompletionManifest{}, err
	}

	manifest := CompletionManifest{
		ReportingRegions: regions,
		ExpectedRows:     dp.IntValue(),
		Digest:           digest,
	}
	if _, err := validateManifest(manifest); err != nil {
		return SnapshotHeader{}, CompletionManifest{}, err
	}
	manifest.ReportingRegions = sortedCopyStrings(manifest.ReportingRegions)

	return header, manifest, nil
}

func decodeReportingRegionsAttr(attrs pcommon.Map) ([]string, error) {
	regionsVal, ok := attrs.Get(AttributeReportingRegions)
	if !ok || regionsVal.Type() != pcommon.ValueTypeSlice {
		return nil, fmt.Errorf("%w: attribute %q must be a string slice", ErrInvalidMetricData, AttributeReportingRegions)
	}

	slice := regionsVal.Slice()
	regions := make([]string, 0, slice.Len())
	for i := range slice.Len() {
		elem := slice.At(i)
		if elem.Type() != pcommon.ValueTypeStr {
			return nil, fmt.Errorf("%w: attribute %q element %d must be a string", ErrInvalidMetricData, AttributeReportingRegions, i)
		}
		regions = append(regions, elem.Str())
	}
	return regions, nil
}

func decodeHeaderAttributes(attrs pcommon.Map) (SnapshotHeader, error) {
	schemaVersion, err := requireStrAttr(attrs, AttributeSchemaVersion)
	if err != nil {
		return SnapshotHeader{}, err
	}
	landscape, err := requireStrAttr(attrs, AttributeLandscape)
	if err != nil {
		return SnapshotHeader{}, err
	}
	reportDate, err := requireStrAttr(attrs, AttributeReportDate)
	if err != nil {
		return SnapshotHeader{}, err
	}
	snapshotID, err := requireStrAttr(attrs, AttributeSnapshotID)
	if err != nil {
		return SnapshotHeader{}, err
	}
	observedAtStr, err := requireStrAttr(attrs, AttributeObservedAt)
	if err != nil {
		return SnapshotHeader{}, err
	}

	observedAt, err := time.Parse(time.RFC3339Nano, observedAtStr)
	if err != nil {
		return SnapshotHeader{}, fmt.Errorf("%w: %w", ErrInvalidObservedAt, err)
	}

	header := normalizeHeader(SnapshotHeader{
		SchemaVersion: schemaVersion,
		Landscape:     landscape,
		ReportDate:    reportDate,
		SnapshotID:    snapshotID,
		ObservedAt:    observedAt,
	})
	if err := validateHeader(header); err != nil {
		return SnapshotHeader{}, err
	}

	return header, nil
}

func requireStrAttr(attrs pcommon.Map, key string) (string, error) {
	val, ok := attrs.Get(key)
	if !ok {
		return "", fmt.Errorf("%w: missing attribute %q", ErrInvalidMetricData, key)
	}
	if val.Type() != pcommon.ValueTypeStr {
		return "", fmt.Errorf("%w: attribute %q must be a string, got %s", ErrInvalidMetricData, key, val.Type())
	}
	return val.Str(), nil
}
