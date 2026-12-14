package config_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/openkcm/registry/internal/config"
)

func TestValidateTarget(t *testing.T) {
	validTarget := config.Target{
		Region: "us-west-1",
		Connection: &config.Connection{
			Type: config.ConnectionTypeAMQP,
			AMQP: &config.AMQP{
				URL:    "amqp://localhost:5672",
				Source: "source",
				Target: "target",
			},
			Auth: config.Auth{
				Type: config.AuthTypeMTLS,
				MTLS: &config.MTLS{
					CertFile: "cert.pem",
					KeyFile:  "key.pem",
					CAFile:   "ca.pem",
				},
			},
		},
	}

	tests := []struct {
		name        string
		patchTarget func(t config.Target) config.Target
		expErr      error
	}{
		{
			name:        "valid target",
			patchTarget: func(t config.Target) config.Target { return t },
			expErr:      nil,
		},
		{
			name: "valid target with none auth",
			patchTarget: func(t config.Target) config.Target {
				t = deepCopyTarget(t)
				t.Connection.Auth.Type = config.AuthTypeNone
				t.Connection.Auth.MTLS = nil
				return t
			},
			expErr: nil,
		},
		{
			name: "missing region",
			patchTarget: func(t config.Target) config.Target {
				t.Region = ""
				return t
			},
			expErr: config.ErrEmptyRegion,
		},
		{
			name: "missing connection",
			patchTarget: func(t config.Target) config.Target {
				t = deepCopyTarget(t)
				t.Connection = nil
				return t
			},
			expErr: config.ErrNilConnection,
		},
		{
			name: "invalid connection type",
			patchTarget: func(t config.Target) config.Target {
				t = deepCopyTarget(t)
				t.Connection.Type = "invalid"
				return t
			},
			expErr: config.ErrUnsupportedConnectionType,
		},
		{
			name: "missing AMQP configuration",
			patchTarget: func(t config.Target) config.Target {
				t = deepCopyTarget(t)
				t.Connection.Type = config.ConnectionTypeAMQP
				t.Connection.AMQP = nil
				return t
			},
			expErr: config.ErrAMQPConfigMissing,
		},
		{
			name: "missing AMQP URL",
			patchTarget: func(t config.Target) config.Target {
				t = deepCopyTarget(t)
				t.Connection.AMQP.URL = ""
				return t
			},
			expErr: config.ErrEmptyURL,
		},
		{
			name: "missing AMQP source",
			patchTarget: func(t config.Target) config.Target {
				t = deepCopyTarget(t)
				t.Connection.AMQP.Source = ""
				return t
			},
			expErr: config.ErrEmptySource,
		},
		{
			name: "missing AMQP target",
			patchTarget: func(t config.Target) config.Target {
				t = deepCopyTarget(t)
				t.Connection.AMQP.Target = ""
				return t
			},
			expErr: config.ErrEmptyTarget,
		},
		{
			name: "invalid auth type",
			patchTarget: func(t config.Target) config.Target {
				t = deepCopyTarget(t)
				t.Connection.Auth.Type = "invalid"
				return t
			},
			expErr: config.ErrUnsupportedAuthType,
		},
		{
			name: "missing auth configuration for MTLS",
			patchTarget: func(t config.Target) config.Target {
				t = deepCopyTarget(t)
				t.Connection.Auth.Type = config.AuthTypeMTLS
				t.Connection.Auth.MTLS = nil
				return t
			},
			expErr: config.ErrNilAuth,
		},
		{
			name: "missing MTLS cert file",
			patchTarget: func(t config.Target) config.Target {
				t = deepCopyTarget(t)
				t.Connection.Auth.MTLS.CertFile = ""
				return t
			},
			expErr: config.ErrEmptyCertFile,
		},
		{
			name: "missing MTLS key file",
			patchTarget: func(t config.Target) config.Target {
				t = deepCopyTarget(t)
				t.Connection.Auth.MTLS.KeyFile = ""
				return t
			},
			expErr: config.ErrEmptyKeyFile,
		},
		{
			name: "missing MTLS CA file",
			patchTarget: func(t config.Target) config.Target {
				t = deepCopyTarget(t)
				t.Connection.Auth.MTLS.CAFile = ""
				return t
			},
			expErr: config.ErrEmptyCAFile,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := tt.patchTarget(validTarget)
			c := config.Config{
				Orbital: config.Orbital{
					ConfirmJobAfter:        10 * time.Second,
					TaskLimitNum:           10,
					MaxPendingReconciles:   5,
					BackoffBaseIntervalSec: 1,
					BackoffMaxIntervalSec:  10,
					Targets:                []config.Target{target},
				},
			}

			err := c.Validate()
			if tt.expErr != nil {
				assert.Error(t, err)
				assert.ErrorIs(t, err, tt.expErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestValidateWorker(t *testing.T) {
	validWorker := config.Worker{
		Name:         "confirm-job",
		NoOfWorkers:  1,
		ExecInterval: 100 * time.Millisecond,
		Timeout:      10 * time.Second,
	}

	tests := []struct {
		name        string
		patchWorker func(w config.Worker) config.Worker
		expErr      error
	}{
		{
			name:        "valid worker",
			patchWorker: func(w config.Worker) config.Worker { return w },
			expErr:      nil,
		},
		{
			name: "negative no of workers",
			patchWorker: func(w config.Worker) config.Worker {
				w.NoOfWorkers = -1
				return w
			},
			expErr: config.ErrNumberOfWorkersMustBeGreaterThanZero,
		},
		{
			name: "zero no of workers",
			patchWorker: func(w config.Worker) config.Worker {
				w.NoOfWorkers = 0
				return w
			},
			expErr: config.ErrNumberOfWorkersMustBeGreaterThanZero,
		},
		{
			name: "missing name",
			patchWorker: func(w config.Worker) config.Worker {
				w.Name = ""
				return w
			},
			expErr: config.ErrEmptyWorkerName,
		},
		{
			name: "unsupported name",
			patchWorker: func(w config.Worker) config.Worker {
				w.Name = "foo"
				return w
			},
			expErr: config.ErrUnsupportedWorkerName,
		},
		{
			name: "negative execution interval",
			patchWorker: func(w config.Worker) config.Worker {
				w.ExecInterval = -100 * time.Millisecond
				return w
			},
			expErr: config.ErrExecIntervalMustBeGreaterThanZero,
		},
		{
			name: "zero execution interval",
			patchWorker: func(w config.Worker) config.Worker {
				w.ExecInterval = 0 * time.Millisecond
				return w
			},
			expErr: config.ErrExecIntervalMustBeGreaterThanZero,
		},
		{
			name: "negative timeout",
			patchWorker: func(w config.Worker) config.Worker {
				w.Timeout = -10 * time.Second
				return w
			},
			expErr: config.ErrTimeoutMustBeGreaterThanZero,
		},
		{
			name: "zero timeout",
			patchWorker: func(w config.Worker) config.Worker {
				w.Timeout = 0 * time.Second
				return w
			},
			expErr: config.ErrTimeoutMustBeGreaterThanZero,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := tt.patchWorker(validWorker)
			c := config.Config{
				Orbital: config.Orbital{
					ConfirmJobAfter:        10 * time.Second,
					TaskLimitNum:           10,
					MaxPendingReconciles:   5,
					BackoffBaseIntervalSec: 1,
					BackoffMaxIntervalSec:  10,
					Workers:                []config.Worker{w},
				},
			}

			err := c.Validate()
			if tt.expErr != nil {
				assert.Error(t, err)
				assert.ErrorIs(t, err, tt.expErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestValidateOrbitalFields(t *testing.T) {
	validOrbital := config.Orbital{
		ConfirmJobAfter:        10 * time.Second,
		TaskLimitNum:           10,
		MaxPendingReconciles:   5,
		BackoffBaseIntervalSec: 1,
		BackoffMaxIntervalSec:  10,
	}

	tests := []struct {
		name   string
		patch  func(o config.Orbital) config.Orbital
		expErr error
	}{
		{
			name: "negative confirm job delay",
			patch: func(o config.Orbital) config.Orbital {
				o.ConfirmJobAfter = -1 * time.Second
				return o
			},
			expErr: config.ErrConfirmJobAfterMustBeEqualGreaterThanZero,
		},
		{
			name: "negative task limit num",
			patch: func(o config.Orbital) config.Orbital {
				o.TaskLimitNum = -1
				return o
			},
			expErr: config.ErrTaskLimitNumMustBeGreaterThanZero,
		},
		{
			name: "zero task limit num",
			patch: func(o config.Orbital) config.Orbital {
				o.TaskLimitNum = 0
				return o
			},
			expErr: config.ErrTaskLimitNumMustBeGreaterThanZero,
		},
		{
			name: "zero max pending reconcile count",
			patch: func(o config.Orbital) config.Orbital {
				o.MaxPendingReconciles = 0
				return o
			},
			expErr: config.ErrMaxPendingReconcilesMustBeGreaterThanZero,
		},
		{
			name: "zero backoff base interval",
			patch: func(o config.Orbital) config.Orbital {
				o.BackoffBaseIntervalSec = 0
				return o
			},
			expErr: config.ErrBackoffBaseIntervalMustBeGreaterThanZero,
		},
		{
			name: "zero backoff max interval",
			patch: func(o config.Orbital) config.Orbital {
				o.BackoffMaxIntervalSec = 0
				return o
			},
			expErr: config.ErrBackoffMaxIntervalMustBeGreaterThanZero,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := tt.patch(validOrbital)
			c := config.Config{Orbital: o}
			err := c.Validate()
			assert.Error(t, err)
			assert.ErrorIs(t, err, tt.expErr)
		})
	}
}

func deepCopyTarget(t config.Target) config.Target {
	return config.Target{
		Region: t.Region,
		Connection: &config.Connection{
			Type: t.Connection.Type,
			AMQP: &config.AMQP{
				URL:    t.Connection.AMQP.URL,
				Source: t.Connection.AMQP.Source,
				Target: t.Connection.AMQP.Target,
			},
			Auth: config.Auth{
				Type: t.Connection.Auth.Type,
				MTLS: &config.MTLS{
					CertFile: t.Connection.Auth.MTLS.CertFile,
					KeyFile:  t.Connection.Auth.MTLS.KeyFile,
					CAFile:   t.Connection.Auth.MTLS.CAFile,
				},
			},
		},
	}
}

func TestValidateConnectionsMetering(t *testing.T) {
	validOrbital := config.Orbital{
		ConfirmJobAfter:        10 * time.Second,
		TaskLimitNum:           10,
		MaxPendingReconciles:   5,
		BackoffBaseIntervalSec: 1,
		BackoffMaxIntervalSec:  10,
	}

	validMetering := func() config.ConnectionsMetering {
		return config.ConnectionsMetering{
			Enabled:          true,
			Landscape:        "prod",
			DailyTime:        "01:00",
			ReportingRegions: []string{"EU", "US"},
			Policy: config.ConnectionsPolicyCfg{
				Statuses:              []string{"STATUS_ACTIVE", "STATUS_BLOCKED"},
				Roles:                 []string{"ROLE_LIVE"},
				OwnerTypes:            []string{"ownerType1"},
				TerminatedGraceWindow: 168 * time.Hour,
			},
			QueryTimeout:            30 * time.Second,
			DeliveryTimeout:         30 * time.Second,
			RetryInterval:           time.Minute,
			BuildClaimTTL:           5 * time.Minute,
			MaxDatapointsPerRequest: 500,
			AcknowledgedRetention:   2160 * time.Hour,
		}
	}

	t.Run("disabled config skips validation", func(t *testing.T) {
		c := config.Config{Orbital: validOrbital}
		assert.NoError(t, c.Validate())
	})

	t.Run("valid enabled config passes", func(t *testing.T) {
		c := config.Config{
			Orbital:             validOrbital,
			ConnectionsMetering: validMetering(),
		}
		assert.NoError(t, c.Validate())
	})

	t.Run("WithDefaults populates zero optional fields", func(t *testing.T) {
		raw := config.ConnectionsMetering{Enabled: true}
		m := raw.WithDefaults()
		assert.Equal(t, config.DefaultConnectionsTerminatedGraceWindow, m.Policy.TerminatedGraceWindow)
		assert.Equal(t, config.DefaultConnectionsQueryTimeout, m.QueryTimeout)
		assert.Equal(t, config.DefaultConnectionsDeliveryTimeout, m.DeliveryTimeout)
		assert.Equal(t, config.DefaultConnectionsRetryInterval, m.RetryInterval)
		assert.Equal(t, config.DefaultConnectionsBuildClaimTTL, m.BuildClaimTTL)
		assert.Equal(t, config.DefaultConnectionsMaxDatapointsPerReq, m.MaxDatapointsPerRequest)
		assert.Equal(t, config.DefaultConnectionsAcknowledgedRetention, m.AcknowledgedRetention)
	})

	tests := []struct {
		name   string
		patch  func(m *config.ConnectionsMetering)
		expErr error
	}{
		{
			name:   "empty landscape",
			patch:  func(m *config.ConnectionsMetering) { m.Landscape = "" },
			expErr: config.ErrEmptyConnectionsLandscape,
		},
		{
			name:   "colon in landscape",
			patch:  func(m *config.ConnectionsMetering) { m.Landscape = "prod:1" },
			expErr: config.ErrInvalidConnectionsLandscape,
		},
		{
			name:   "invalid daily time",
			patch:  func(m *config.ConnectionsMetering) { m.DailyTime = "25:00" },
			expErr: config.ErrInvalidConnectionsDailyTime,
		},
		{
			name:   "short daily time",
			patch:  func(m *config.ConnectionsMetering) { m.DailyTime = "1:00" },
			expErr: config.ErrInvalidConnectionsDailyTime,
		},
		{
			name:   "empty reporting regions",
			patch:  func(m *config.ConnectionsMetering) { m.ReportingRegions = nil },
			expErr: config.ErrEmptyConnectionsRegions,
		},
		{
			name:   "duplicate reporting regions",
			patch:  func(m *config.ConnectionsMetering) { m.ReportingRegions = []string{"EU", "EU"} },
			expErr: config.ErrInvalidConnectionsRegion,
		},
		{
			name:   "empty statuses",
			patch:  func(m *config.ConnectionsMetering) { m.Policy.Statuses = nil },
			expErr: config.ErrEmptyConnectionsStatuses,
		},
		{
			name:   "unprefixed status rejected",
			patch:  func(m *config.ConnectionsMetering) { m.Policy.Statuses = []string{"ACTIVE"} },
			expErr: config.ErrInvalidConnectionsStatus,
		},
		{
			name:   "unspecified status rejected",
			patch:  func(m *config.ConnectionsMetering) { m.Policy.Statuses = []string{"STATUS_UNSPECIFIED"} },
			expErr: config.ErrInvalidConnectionsStatus,
		},
		{
			name:   "empty roles",
			patch:  func(m *config.ConnectionsMetering) { m.Policy.Roles = nil },
			expErr: config.ErrEmptyConnectionsRoles,
		},
		{
			name:   "unspecified role rejected",
			patch:  func(m *config.ConnectionsMetering) { m.Policy.Roles = []string{"ROLE_UNSPECIFIED"} },
			expErr: config.ErrInvalidConnectionsRole,
		},
		{
			name:   "empty owner types",
			patch:  func(m *config.ConnectionsMetering) { m.Policy.OwnerTypes = nil },
			expErr: config.ErrEmptyConnectionsOwnerTypes,
		},
		{
			name:   "blank owner type",
			patch:  func(m *config.ConnectionsMetering) { m.Policy.OwnerTypes = []string{" "} },
			expErr: config.ErrInvalidConnectionsOwnerType,
		},
		{
			name:   "negative grace window",
			patch:  func(m *config.ConnectionsMetering) { m.Policy.TerminatedGraceWindow = -time.Second },
			expErr: config.ErrInvalidConnectionsDuration,
		},
		{
			name:   "negative retry interval",
			patch:  func(m *config.ConnectionsMetering) { m.RetryInterval = -time.Second },
			expErr: config.ErrInvalidConnectionsDuration,
		},
		{
			name:   "negative max datapoints",
			patch:  func(m *config.ConnectionsMetering) { m.MaxDatapointsPerRequest = -1 },
			expErr: config.ErrInvalidConnectionsMaxDatapoints,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := validMetering()
			tc.patch(&m)
			c := config.Config{
				Orbital:             validOrbital,
				ConnectionsMetering: m,
			}
			err := c.Validate()
			assert.ErrorIs(t, err, tc.expErr)
		})
	}
}
