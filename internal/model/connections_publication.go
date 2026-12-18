package model

import "time"

type PublicationState string

const (
	PublicationStateBuilding     PublicationState = "BUILDING"
	PublicationStatePending      PublicationState = "PENDING"
	PublicationStateAcknowledged PublicationState = "ACKNOWLEDGED"
)

// ConnectionsPublication stores one immutable daily CY612 connections snapshot
// per (landscape, report_date) and coordinates leader fencing across replicas.
type ConnectionsPublication struct {
	ID             int64            `gorm:"column:id;primaryKey;autoIncrement"`
	Landscape      string           `gorm:"column:landscape;not null;uniqueIndex:idx_conn_pub_landscape_date,priority:1"`
	ReportDate     string           `gorm:"column:report_date;not null;uniqueIndex:idx_conn_pub_landscape_date,priority:2;index:idx_conn_pub_state_date,priority:2"`
	State          PublicationState `gorm:"column:state;not null;index:idx_conn_pub_state_date,priority:1"`
	SnapshotID     string           `gorm:"column:snapshot_id"`
	ObservedAt     *time.Time       `gorm:"column:observed_at"`
	SnapshotJSON   []byte           `gorm:"column:snapshot_json;type:jsonb"`
	ClaimToken     string           `gorm:"column:claim_token"`
	ClaimExpiresAt *time.Time       `gorm:"column:claim_expires_at"`
	AcknowledgedAt *time.Time       `gorm:"column:acknowledged_at;index"`
	CreatedAt      time.Time        `gorm:"column:created_at;autoCreateTime"`
	UpdatedAt      time.Time        `gorm:"column:updated_at;autoUpdateTime"`
}

// TableName returns the database table name for ConnectionsPublication.
func (ConnectionsPublication) TableName() string { return "connections_publications" }
