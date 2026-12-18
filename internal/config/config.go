package config

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openkcm/common-sdk/pkg/commoncfg"

	tenantgrpc "github.com/openkcm/api-sdk/proto/kms/api/cmk/registry/tenant/v1"

	"github.com/openkcm/registry/internal/validation"
)

type (
	ConnectionType string
	AuthType       string
)

const (
	ConnectionTypeAMQP ConnectionType = "amqp"
)

const (
	AuthTypeMTLS AuthType = "mtls"
	AuthTypeNone AuthType = "none"
)

const (
	WorkerNameConfirmJob  = "confirm-job"
	WorkerNameCreateTask  = "create-task"
	WorkerNameReconcile   = "reconcile"
	WorkerNameNotifyEvent = "notify-event"
)

var (
	ErrEmptyRegion               = errors.New("region must not be empty")
	ErrNilConnection             = errors.New("connection configuration is missing")
	ErrUnsupportedConnectionType = errors.New("connection type is not supported")
	ErrNilAuth                   = errors.New("authentication configuration is missing")
	ErrUnsupportedAuthType       = errors.New("authentication type is not supported")

	ErrAMQPConfigMissing = errors.New("AMQP configuration is missing")
	ErrEmptyURL          = errors.New("URL must not be empty")
	ErrEmptySource       = errors.New("source must not be empty")
	ErrEmptyTarget       = errors.New("target must not be empty")

	ErrEmptyCAFile   = errors.New("CA file must not be empty")
	ErrEmptyCertFile = errors.New("certificate file must not be empty")
	ErrEmptyKeyFile  = errors.New("key file must not be empty")

	ErrEmptyWorkerName                      = errors.New("worker name must not be empty")
	ErrExecIntervalMustBeGreaterThanZero    = errors.New("worker exec interval must be greater than zero")
	ErrUnsupportedWorkerName                = errors.New("worker name is not supported, please use one of the predefined worker names (confirm-job, create-task, reconcile, notify-event)")
	ErrNumberOfWorkersMustBeGreaterThanZero = errors.New("number of workers must be greater than zero")
	ErrTimeoutMustBeGreaterThanZero         = errors.New("timeout must be greater than zero")

	ErrConfirmJobAfterMustBeEqualGreaterThanZero = errors.New("confirm job delay must be equal or greater than zero")
	ErrTaskLimitNumMustBeGreaterThanZero         = errors.New("task limit number must be greater than zero")
	ErrMaxPendingReconcilesMustBeGreaterThanZero = errors.New("max pending reconcile count must be greater than zero")
	ErrBackoffBaseIntervalMustBeGreaterThanZero  = errors.New("backoff base interval must be greater than zero")
	ErrBackoffMaxIntervalMustBeGreaterThanZero   = errors.New("backoff max interval must be greater than zero")

	ErrEmptyConnectionsLandscape       = errors.New("connections metering landscape must not be empty")
	ErrInvalidConnectionsLandscape     = errors.New("connections metering landscape is invalid")
	ErrInvalidConnectionsDailyTime     = errors.New("connections metering dailyTime must be UTC HH:MM")
	ErrEmptyConnectionsRegions         = errors.New("connections metering reportingRegions must not be empty")
	ErrInvalidConnectionsRegion        = errors.New("connections metering reportingRegions contains blank or duplicate value")
	ErrEmptyConnectionsStatuses        = errors.New("connections metering policy statuses must not be empty")
	ErrInvalidConnectionsStatus        = errors.New("connections metering policy contains invalid tenant status")
	ErrEmptyConnectionsRoles           = errors.New("connections metering policy roles must not be empty")
	ErrInvalidConnectionsRole          = errors.New("connections metering policy contains invalid tenant role")
	ErrEmptyConnectionsOwnerTypes      = errors.New("connections metering policy ownerTypes must not be empty")
	ErrInvalidConnectionsOwnerType     = errors.New("connections metering policy contains blank ownerType")
	ErrInvalidConnectionsDuration      = errors.New("connections metering duration must not be negative")
	ErrInvalidConnectionsMaxDatapoints = errors.New("connections metering maxDatapointsPerRequest must not be negative")
)

const (
	DefaultConnectionsTerminatedGraceWindow = 168 * time.Hour
	DefaultConnectionsQueryTimeout          = 30 * time.Second
	DefaultConnectionsDeliveryTimeout       = 30 * time.Second
	DefaultConnectionsRetryInterval         = time.Minute
	DefaultConnectionsBuildClaimTTL         = 5 * time.Minute
	DefaultConnectionsMaxDatapointsPerReq   = 500
	DefaultConnectionsAcknowledgedRetention = 2160 * time.Hour
)

// Config holds all application configuration parameters.
type Config struct {
	commoncfg.BaseConfig `mapstructure:",squash"`

	// gRPC server configuration
	GRPCServer GRPCServer `yaml:"grpcServer"`
	// Database configuration
	Database DB `yaml:"database" json:"database"`
	// Orbital configuration
	Orbital Orbital `yaml:"orbital" json:"orbital"`
	// Validations configuration
	Validations []validation.ConfigField `yaml:"validations"`
	// ConnectionsMetering configuration
	ConnectionsMetering ConnectionsMetering `mapstructure:"connectionsMetering" yaml:"connectionsMetering" json:"connectionsMetering"`
}

// Validate validates the configuration.
func (c *Config) Validate() error {
	if err := c.Orbital.Validate(); err != nil {
		return err
	}

	return c.ConnectionsMetering.Validate()
}

// ConnectionsPolicyCfg defines tenant eligibility policy in config.yaml.
type ConnectionsPolicyCfg struct {
	Statuses              []string      `mapstructure:"statuses" yaml:"statuses" json:"statuses"`
	Roles                 []string      `mapstructure:"roles" yaml:"roles" json:"roles"`
	OwnerTypes            []string      `mapstructure:"ownerTypes" yaml:"ownerTypes" json:"ownerTypes"`
	TerminatedGraceWindow time.Duration `mapstructure:"terminatedGraceWindow" yaml:"terminatedGraceWindow" json:"terminatedGraceWindow"`
}

// ConnectionsMetering configures the daily CY612 connections snapshot publisher.
type ConnectionsMetering struct {
	Enabled                 bool                 `mapstructure:"enabled" yaml:"enabled" json:"enabled"`
	Landscape               string               `mapstructure:"landscape" yaml:"landscape" json:"landscape"`
	DailyTime               string               `mapstructure:"dailyTime" yaml:"dailyTime" json:"dailyTime"` // UTC "HH:MM"
	ReportingRegions        []string             `mapstructure:"reportingRegions" yaml:"reportingRegions" json:"reportingRegions"`
	Policy                  ConnectionsPolicyCfg `mapstructure:"policy" yaml:"policy" json:"policy"`
	QueryTimeout            time.Duration        `mapstructure:"queryTimeout" yaml:"queryTimeout" json:"queryTimeout"`
	DeliveryTimeout         time.Duration        `mapstructure:"deliveryTimeout" yaml:"deliveryTimeout" json:"deliveryTimeout"`
	RetryInterval           time.Duration        `mapstructure:"retryInterval" yaml:"retryInterval" json:"retryInterval"`
	BuildClaimTTL           time.Duration        `mapstructure:"buildClaimTTL" yaml:"buildClaimTTL" json:"buildClaimTTL"` //nolint:tagliatelle // acronym TTL kept uppercase per spec
	MaxDatapointsPerRequest int                  `mapstructure:"maxDatapointsPerRequest" yaml:"maxDatapointsPerRequest" json:"maxDatapointsPerRequest"`
	AcknowledgedRetention   time.Duration        `mapstructure:"acknowledgedRetention" yaml:"acknowledgedRetention" json:"acknowledgedRetention"`
}

// WithDefaults returns a copy of ConnectionsMetering with zero optional fields populated.
func (c *ConnectionsMetering) WithDefaults() ConnectionsMetering {
	out := *c
	if out.Policy.TerminatedGraceWindow == 0 {
		out.Policy.TerminatedGraceWindow = DefaultConnectionsTerminatedGraceWindow
	}
	if out.QueryTimeout == 0 {
		out.QueryTimeout = DefaultConnectionsQueryTimeout
	}
	if out.DeliveryTimeout == 0 {
		out.DeliveryTimeout = DefaultConnectionsDeliveryTimeout
	}
	if out.RetryInterval == 0 {
		out.RetryInterval = DefaultConnectionsRetryInterval
	}
	if out.BuildClaimTTL == 0 {
		out.BuildClaimTTL = DefaultConnectionsBuildClaimTTL
	}
	if out.MaxDatapointsPerRequest == 0 {
		out.MaxDatapointsPerRequest = DefaultConnectionsMaxDatapointsPerReq
	}
	if out.AcknowledgedRetention == 0 {
		out.AcknowledgedRetention = DefaultConnectionsAcknowledgedRetention
	}
	return out
}

// Validate validates ConnectionsMetering when Enabled is true.
func (c *ConnectionsMetering) Validate() error {
	if !c.Enabled {
		return nil
	}

	if err := validateConnectionsLandscape(c.Landscape); err != nil {
		return err
	}
	if err := validateConnectionsDailyTime(c.DailyTime); err != nil {
		return err
	}
	if err := validateConnectionsRegions(c.ReportingRegions); err != nil {
		return err
	}
	if err := c.Policy.Validate(); err != nil {
		return err
	}

	return c.validateTimings()
}

func (c *ConnectionsMetering) validateTimings() error {
	if c.QueryTimeout < 0 || c.DeliveryTimeout < 0 || c.RetryInterval < 0 || c.BuildClaimTTL < 0 || c.AcknowledgedRetention < 0 {
		return ErrInvalidConnectionsDuration
	}
	if c.MaxDatapointsPerRequest < 0 {
		return ErrInvalidConnectionsMaxDatapoints
	}
	return nil
}

func validateConnectionsLandscape(landscape string) error {
	if landscape == "" {
		return ErrEmptyConnectionsLandscape
	}
	if strings.TrimSpace(landscape) != landscape || strings.Contains(landscape, ":") {
		return fmt.Errorf("%w: %q", ErrInvalidConnectionsLandscape, landscape)
	}
	return nil
}

func validateConnectionsDailyTime(dailyTime string) error {
	if len(dailyTime) != 5 {
		return fmt.Errorf("%w: %q", ErrInvalidConnectionsDailyTime, dailyTime)
	}
	if parsed, err := time.Parse("15:04", dailyTime); err != nil || parsed.Format("15:04") != dailyTime {
		return fmt.Errorf("%w: %q", ErrInvalidConnectionsDailyTime, dailyTime)
	}
	return nil
}

func validateConnectionsRegions(regions []string) error {
	if len(regions) == 0 {
		return ErrEmptyConnectionsRegions
	}
	seenRegions := make(map[string]struct{}, len(regions))
	for _, r := range regions {
		if r == "" || strings.TrimSpace(r) != r {
			return fmt.Errorf("%w: %q", ErrInvalidConnectionsRegion, r)
		}
		if _, dup := seenRegions[r]; dup {
			return fmt.Errorf("%w: duplicate %q", ErrInvalidConnectionsRegion, r)
		}
		seenRegions[r] = struct{}{}
	}
	return nil
}

// Validate validates the tenant eligibility policy fields.
func (p *ConnectionsPolicyCfg) Validate() error {
	if err := validatePolicyStatusesCfg(p.Statuses); err != nil {
		return err
	}
	if err := validatePolicyRolesCfg(p.Roles); err != nil {
		return err
	}
	if err := validatePolicyOwnerTypesCfg(p.OwnerTypes); err != nil {
		return err
	}
	if p.TerminatedGraceWindow < 0 {
		return ErrInvalidConnectionsDuration
	}

	return nil
}

func validatePolicyStatusesCfg(statuses []string) error {
	if len(statuses) == 0 {
		return ErrEmptyConnectionsStatuses
	}
	for _, s := range statuses {
		if _, ok := tenantgrpc.Status_value[s]; !ok || s == tenantgrpc.Status_STATUS_UNSPECIFIED.String() {
			return fmt.Errorf("%w: %q", ErrInvalidConnectionsStatus, s)
		}
	}
	return nil
}

func validatePolicyRolesCfg(roles []string) error {
	if len(roles) == 0 {
		return ErrEmptyConnectionsRoles
	}
	for _, r := range roles {
		if _, ok := tenantgrpc.Role_value[r]; !ok || r == tenantgrpc.Role_ROLE_UNSPECIFIED.String() {
			return fmt.Errorf("%w: %q", ErrInvalidConnectionsRole, r)
		}
	}
	return nil
}

func validatePolicyOwnerTypesCfg(ownerTypes []string) error {
	if len(ownerTypes) == 0 {
		return ErrEmptyConnectionsOwnerTypes
	}
	for _, ot := range ownerTypes {
		if ot == "" || strings.TrimSpace(ot) != ot {
			return fmt.Errorf("%w: %q", ErrInvalidConnectionsOwnerType, ot)
		}
	}
	return nil
}

// DB holds DB config.
type DB struct {
	Host     string              `yaml:"host" json:"host"`
	User     commoncfg.SourceRef `yaml:"user" json:"user"`
	Password commoncfg.SourceRef `yaml:"password" json:"password"`
	Name     string              `yaml:"name" json:"name"` // database name
	Port     string              `yaml:"port" json:"port"`
	LogLevel int                 `yaml:"logLevel" json:"logLevel" default:"1"`
}

// Server holds server config.
type Server struct {
	Port string `yaml:"port"`
}

// GRPCServer configuration.
type GRPCServer struct {
	commoncfg.GRPCServer `mapstructure:",squash"`

	// also embed client attributes for the gRPC health check client
	Client commoncfg.GRPCClient `yaml:"client" json:"client"`
}

type Orbital struct {
	ConfirmJobAfter        time.Duration `yaml:"confirmJobAfter" json:"confirmJobAfter"`
	TaskLimitNum           int           `yaml:"taskLimitNum" json:"taskLimitNum"`
	MaxPendingReconciles   uint64        `yaml:"maxPendingReconciles" json:"maxPendingReconciles"`
	BackoffBaseIntervalSec uint64        `yaml:"backoffBaseIntervalSec" json:"backoffBaseIntervalSec"`
	BackoffMaxIntervalSec  uint64        `yaml:"backoffMaxIntervalSec" json:"backoffMaxIntervalSec"`
	Targets                []Target      `yaml:"targets" json:"targets"`
	Workers                []Worker      `yaml:"workers" json:"workers"`
}

func (o *Orbital) Validate() error {
	if o.ConfirmJobAfter < 0 {
		return fmt.Errorf("%w: %v", ErrConfirmJobAfterMustBeEqualGreaterThanZero, o.ConfirmJobAfter)
	}

	if o.TaskLimitNum <= 0 {
		return fmt.Errorf("%w: %d", ErrTaskLimitNumMustBeGreaterThanZero, o.TaskLimitNum)
	}

	if o.MaxPendingReconciles == 0 {
		return fmt.Errorf("%w: %d", ErrMaxPendingReconcilesMustBeGreaterThanZero, o.MaxPendingReconciles)
	}

	if o.BackoffBaseIntervalSec == 0 {
		return fmt.Errorf("%w: %d", ErrBackoffBaseIntervalMustBeGreaterThanZero, o.BackoffBaseIntervalSec)
	}

	if o.BackoffMaxIntervalSec == 0 {
		return fmt.Errorf("%w: %d", ErrBackoffMaxIntervalMustBeGreaterThanZero, o.BackoffMaxIntervalSec)
	}

	for _, target := range o.Targets {
		err := target.validate()
		if err != nil {
			return fmt.Errorf("invalid target configuration: %w", err)
		}
	}

	for _, worker := range o.Workers {
		err := worker.validate()
		if err != nil {
			return fmt.Errorf("invalid worker configuration for %s: %w", worker.Name, err)
		}
	}

	return nil
}

func (o *Orbital) GetWorker(workerName string) *Worker {
	for i := range o.Workers {
		if o.Workers[i].Name == workerName {
			return &o.Workers[i]
		}
	}

	return nil
}

type Target struct {
	Region     string      `yaml:"region" json:"region"`
	Connection *Connection `yaml:"connection" json:"connection"`
}

func (t *Target) validate() error {
	if t.Region == "" {
		return ErrEmptyRegion
	}

	if t.Connection == nil {
		return fmt.Errorf("%w, target %s", ErrNilConnection, t.Region)
	}

	err := t.Connection.validate()
	if err != nil {
		return fmt.Errorf("invalid connection configuration for target %s: %w", t.Region, err)
	}

	return nil
}

type Worker struct {
	Name         string        `yaml:"name" json:"name"`
	NoOfWorkers  int           `yaml:"noOfWorkers" json:"noOfWorkers"`
	ExecInterval time.Duration `yaml:"execInterval" json:"execInterval"`
	Timeout      time.Duration `yaml:"timeout" json:"timeout"`
}

func (w *Worker) validate() error {
	if w.NoOfWorkers <= 0 {
		return ErrNumberOfWorkersMustBeGreaterThanZero
	}

	if w.ExecInterval <= 0 {
		return ErrExecIntervalMustBeGreaterThanZero
	}

	if w.Timeout <= 0 {
		return ErrTimeoutMustBeGreaterThanZero
	}

	switch w.Name {
	case WorkerNameConfirmJob, WorkerNameCreateTask, WorkerNameReconcile, WorkerNameNotifyEvent:
		return nil
	case "":
		return ErrEmptyWorkerName
	default:
		return ErrUnsupportedWorkerName
	}
}

type Connection struct {
	Type ConnectionType `yaml:"type" json:"type"`
	AMQP *AMQP          `yaml:"amqp" json:"amqp"`
	Auth Auth           `yaml:"auth" json:"auth"`
}

func (c *Connection) validate() error {
	switch c.Type {
	case ConnectionTypeAMQP:
		if c.AMQP == nil {
			return ErrAMQPConfigMissing
		}

		err := c.AMQP.validate()
		if err != nil {
			return fmt.Errorf("invalid AMQP configuration: %w", err)
		}
	default:
		return fmt.Errorf("%w: %s", ErrUnsupportedConnectionType, c.Type)
	}

	return c.Auth.validate()
}

type AMQP struct {
	URL    string `yaml:"url" json:"url"`
	Source string `yaml:"source" json:"source"`
	Target string `yaml:"target" json:"target"`
}

func (a *AMQP) validate() error {
	if a.URL == "" {
		return ErrEmptyURL
	}

	if a.Source == "" {
		return ErrEmptySource
	}

	if a.Target == "" {
		return ErrEmptyTarget
	}

	return nil
}

type Auth struct {
	Type AuthType `yaml:"type" json:"type"`
	MTLS *MTLS    `yaml:"mtls" json:"mtls"`
}

func (a *Auth) validate() error {
	switch a.Type {
	case AuthTypeMTLS:
		if a.MTLS == nil {
			return ErrNilAuth
		}

		return a.MTLS.validate()
	case AuthTypeNone:
		return nil
	default:
		return fmt.Errorf("%w: %s", ErrUnsupportedAuthType, a.Type)
	}
}

type MTLS struct {
	CAFile   string `yaml:"caFile" json:"caFile"`
	CertFile string `yaml:"certFile" json:"certFile"`
	KeyFile  string `yaml:"keyFile" json:"keyFile"`
}

func (m *MTLS) validate() error {
	if m.CAFile == "" {
		return ErrEmptyCAFile
	}

	if m.CertFile == "" {
		return ErrEmptyCertFile
	}

	if m.KeyFile == "" {
		return ErrEmptyKeyFile
	}

	return nil
}
