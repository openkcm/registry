package connections

import "fmt"

type snapshotAssembler struct {
	header       SnapshotHeader
	rowsByTenant map[string]Row
	manifest     *CompletionManifest
	regionSet    map[string]struct{}
}

// AssembleSnapshot merges accumulated fragments for a single SnapshotID, deduplicating
// identical row/manifest deliveries, rejecting header/row/manifest conflicts, returning
// ErrIncompleteSnapshot when manifest or rows are still missing, and returning a fully
// validated Snapshot once complete.
func AssembleSnapshot(fragments []SnapshotFragment) (Snapshot, error) {
	if len(fragments) == 0 {
		return Snapshot{}, ErrIncompleteSnapshot
	}

	header := normalizeHeader(fragments[0].SnapshotHeader)
	if err := validateHeader(header); err != nil {
		return Snapshot{}, err
	}

	asm := &snapshotAssembler{
		header:       header,
		rowsByTenant: make(map[string]Row),
	}

	for _, frag := range fragments {
		if err := asm.mergeFragment(frag); err != nil {
			return Snapshot{}, err
		}
	}

	return asm.build()
}

func (a *snapshotAssembler) mergeFragment(frag SnapshotFragment) error {
	fragHeader := normalizeHeader(frag.SnapshotHeader)
	if err := validateHeader(fragHeader); err != nil {
		return err
	}
	if !headersEqual(a.header, fragHeader) {
		return fmt.Errorf("%w: fragment header mismatch for snapshot_id %q", ErrConflictingFragment, a.header.SnapshotID)
	}

	for _, row := range frag.Rows {
		if err := a.mergeRow(row); err != nil {
			return err
		}
	}

	if frag.Manifest != nil {
		if err := a.mergeManifest(*frag.Manifest); err != nil {
			return err
		}
	}
	return nil
}

func (a *snapshotAssembler) mergeRow(row Row) error {
	if err := validateRow(row); err != nil {
		return err
	}
	if existing, dup := a.rowsByTenant[row.GlobalTenantID]; dup {
		if existing != row {
			return fmt.Errorf("%w: conflicting row for tenant %q", ErrConflictingFragment, row.GlobalTenantID)
		}
		return nil
	}
	a.rowsByTenant[row.GlobalTenantID] = row
	return nil
}

func (a *snapshotAssembler) mergeManifest(m CompletionManifest) error {
	parsedRegionSet, err := validateManifest(m)
	if err != nil {
		return err
	}
	normalized := CompletionManifest{
		ReportingRegions: sortedCopyStrings(m.ReportingRegions),
		ExpectedRows:     m.ExpectedRows,
		Digest:           m.Digest,
	}
	if a.manifest != nil {
		if !manifestsEqual(*a.manifest, normalized) {
			return fmt.Errorf("%w: conflicting completion manifest", ErrConflictingFragment)
		}
		return nil
	}
	a.manifest = &normalized
	a.regionSet = parsedRegionSet
	return nil
}

func (a *snapshotAssembler) build() (Snapshot, error) {
	if a.manifest == nil {
		return Snapshot{}, ErrIncompleteSnapshot
	}

	for _, row := range a.rowsByTenant {
		if _, ok := a.regionSet[row.ReportingRegion]; !ok {
			return Snapshot{}, fmt.Errorf("%w: %q", ErrRegionNotDeclared, row.ReportingRegion)
		}
	}

	rowCount := int64(len(a.rowsByTenant))
	if rowCount < a.manifest.ExpectedRows {
		return Snapshot{}, ErrIncompleteSnapshot
	}
	if rowCount > a.manifest.ExpectedRows {
		return Snapshot{}, fmt.Errorf("%w: expected %d, got %d", ErrRowCountMismatch, a.manifest.ExpectedRows, rowCount)
	}

	rows := make([]Row, 0, len(a.rowsByTenant))
	for _, row := range a.rowsByTenant {
		rows = append(rows, row)
	}

	snap := Snapshot{
		SnapshotHeader: a.header,
		Rows:           sortedCopyRows(rows),
		Manifest:       *a.manifest,
	}
	if err := ValidateSnapshot(snap); err != nil {
		return Snapshot{}, err
	}

	return snap, nil
}
