package service_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openkcm/common-sdk/pkg/commoncfg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"

	"github.com/openkcm/registry/internal/service"
	"github.com/openkcm/registry/pkg/connections"
)

type testOTLPGRPCServer struct {
	pmetricotlp.UnimplementedGRPCServer

	mu         sync.Mutex
	received   []pmetric.Metrics
	authHeader string
	rejectDP   int64
	rejectMsg  string
	delay      time.Duration
}

func (s *testOTLPGRPCServer) Export(ctx context.Context, req pmetricotlp.ExportRequest) (pmetricotlp.ExportResponse, error) {
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return pmetricotlp.NewExportResponse(), ctx.Err()
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("authorization"); len(vals) > 0 {
			s.authHeader = vals[0]
		}
	}

	cp := pmetric.NewMetrics()
	req.Metrics().CopyTo(cp)
	s.received = append(s.received, cp)

	resp := pmetricotlp.NewExportResponse()
	if s.rejectDP > 0 {
		resp.PartialSuccess().SetRejectedDataPoints(s.rejectDP)
		resp.PartialSuccess().SetErrorMessage(s.rejectMsg)
	}
	return resp, nil
}

func buildTestSnapshotForOTLP(t *testing.T) connections.Snapshot {
	t.Helper()

	snap, err := service.BuildConnectionsSnapshot(
		connections.SnapshotHeader{
			SchemaVersion: connections.SchemaVersion,
			Landscape:     "test",
			ReportDate:    "2026-12-09",
			SnapshotID:    "658b416d-1f4a-41d9-b70c-59a2442b0724",
			ObservedAt:    time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC),
		},
		[]service.TenantConnectionCount{
			{TenantID: "kms-11111111-1111-4111-8111-111111111111", TenantRegion: "EU", Connections: 2},
			{TenantID: "kms-22222222-2222-4222-8222-222222222222", TenantRegion: "US", Connections: 0},
		},
		[]string{"EU", "US"},
	)
	require.NoError(t, err)
	return snap
}

func TestOTLPSnapshotSenderGRPC(t *testing.T) {
	appCfg := commoncfg.Application{
		Name:        "registry",
		Environment: "test",
		Labels:      map[string]string{"cluster": "eu10"},
	}

	t.Run("multi-chunk export attaches resource attributes and round-trips", func(t *testing.T) {
		var lc net.ListenConfig
		lis, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)

		srv := &testOTLPGRPCServer{}
		grpcSrv := grpc.NewServer()
		pmetricotlp.RegisterGRPCServer(grpcSrv, srv)
		go func() { _ = grpcSrv.Serve(lis) }()
		t.Cleanup(grpcSrv.Stop)

		sender, err := service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
			Enabled:  true,
			Protocol: commoncfg.GRPCProtocol,
			Host:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: lis.Addr().String()},
			SecretRef: commoncfg.SecretRef{
				Type: commoncfg.InsecureSecretType,
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sender.Close() })

		snap := buildTestSnapshotForOTLP(t)
		chunks, err := connections.EncodeSnapshotChunks(snap, 1)
		require.NoError(t, err)
		require.Len(t, chunks, 3)

		require.NoError(t, sender.Send(t.Context(), chunks))

		srv.mu.Lock()
		defer srv.mu.Unlock()
		require.Len(t, srv.received, 3)

		var allFrags []connections.SnapshotFragment
		for _, md := range srv.received {
			resAttrs := md.ResourceMetrics().At(0).Resource().Attributes()
			envVal, ok := resAttrs.Get(commoncfg.AttrEnvironment)
			require.True(t, ok)
			assert.Equal(t, "test", envVal.Str())

			frags, err := connections.DecodeSnapshotFragments(md)
			require.NoError(t, err)
			allFrags = append(allFrags, frags...)
		}

		got, err := connections.AssembleSnapshot(allFrags)
		require.NoError(t, err)
		assert.Equal(t, snap, got)
	})

	t.Run("PartialSuccess rejected datapoints returns error", func(t *testing.T) {
		var lc net.ListenConfig
		lis, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)

		srv := &testOTLPGRPCServer{rejectDP: 1, rejectMsg: "bad datapoint"}
		grpcSrv := grpc.NewServer()
		pmetricotlp.RegisterGRPCServer(grpcSrv, srv)
		go func() { _ = grpcSrv.Serve(lis) }()
		t.Cleanup(grpcSrv.Stop)

		sender, err := service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
			Enabled:  true,
			Protocol: commoncfg.GRPCProtocol,
			Host:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: lis.Addr().String()},
			SecretRef: commoncfg.SecretRef{
				Type: commoncfg.InsecureSecretType,
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sender.Close() })

		chunks, err := connections.EncodeSnapshotChunks(buildTestSnapshotForOTLP(t), 10)
		require.NoError(t, err)

		err = sender.Send(t.Context(), chunks)
		assert.ErrorIs(t, err, service.ErrOTLPPartialSuccess)
	})

	t.Run("respects context timeout", func(t *testing.T) {
		var lc net.ListenConfig
		lis, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)

		srv := &testOTLPGRPCServer{delay: 500 * time.Millisecond}
		grpcSrv := grpc.NewServer()
		pmetricotlp.RegisterGRPCServer(grpcSrv, srv)
		go func() { _ = grpcSrv.Serve(lis) }()
		t.Cleanup(grpcSrv.Stop)

		sender, err := service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
			Enabled:  true,
			Protocol: commoncfg.GRPCProtocol,
			Host:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: lis.Addr().String()},
			SecretRef: commoncfg.SecretRef{
				Type: commoncfg.InsecureSecretType,
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sender.Close() })

		chunks, err := connections.EncodeSnapshotChunks(buildTestSnapshotForOTLP(t), 10)
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		err = sender.Send(ctx, chunks)
		assert.Error(t, err)
	})

	t.Run("mTLS gRPC export succeeds", func(t *testing.T) {
		caPEM, serverCert, clientCertPEM, clientKeyPEM := generateTestMTLSBundle(t)

		var lc net.ListenConfig
		lis, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)

		caPool := x509.NewCertPool()
		require.True(t, caPool.AppendCertsFromPEM(caPEM))

		srvTLS := &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{serverCert},
			ClientCAs:    caPool,
			ClientAuth:   tls.RequireAndVerifyClientCert,
		}
		srv := &testOTLPGRPCServer{}
		grpcSrv := grpc.NewServer(grpc.Creds(credentials.NewTLS(srvTLS)))
		pmetricotlp.RegisterGRPCServer(grpcSrv, srv)
		go func() { _ = grpcSrv.Serve(lis) }()
		t.Cleanup(grpcSrv.Stop)

		sender, err := service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
			Enabled:  true,
			Protocol: commoncfg.GRPCProtocol,
			Host:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: lis.Addr().String()},
			SecretRef: commoncfg.SecretRef{
				Type: commoncfg.MTLSSecretType,
				MTLS: commoncfg.MTLS{
					Cert:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: string(clientCertPEM)},
					CertKey:  commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: string(clientKeyPEM)},
					ServerCA: &commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: string(caPEM)},
				},
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sender.Close() })

		chunks, err := connections.EncodeSnapshotChunks(buildTestSnapshotForOTLP(t), 10)
		require.NoError(t, err)
		require.NoError(t, sender.Send(t.Context(), chunks))

		srv.mu.Lock()
		assert.Len(t, srv.received, 1)
		srv.mu.Unlock()
	})
}

func TestOTLPSnapshotSenderHTTP(t *testing.T) {
	appCfg := commoncfg.Application{
		Name:        "registry",
		Environment: "test",
	}

	t.Run("multi-chunk HTTP export succeeds and attaches resource attributes", func(t *testing.T) {
		var mu sync.Mutex
		var received []pmetric.Metrics
		var gotPath string

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}

			req := pmetricotlp.NewExportRequest()
			if err := req.UnmarshalProto(body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}

			cp := pmetric.NewMetrics()
			req.Metrics().CopyTo(cp)

			mu.Lock()
			gotPath = r.URL.Path
			received = append(received, cp)
			mu.Unlock()

			resp := pmetricotlp.NewExportResponse()
			out, err := resp.MarshalProto()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/x-protobuf")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(out)
		}))
		t.Cleanup(ts.Close)

		sender, err := service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
			Enabled:  true,
			Protocol: commoncfg.HTTPProtocol,
			Host:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: ts.Listener.Addr().String()},
			SecretRef: commoncfg.SecretRef{
				Type: commoncfg.InsecureSecretType,
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sender.Close() })

		snap := buildTestSnapshotForOTLP(t)
		chunks, err := connections.EncodeSnapshotChunks(snap, 2)
		require.NoError(t, err)
		require.Len(t, chunks, 2)

		require.NoError(t, sender.Send(t.Context(), chunks))

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, "/v1/metrics", gotPath)
		require.Len(t, received, 2)

		var allFrags []connections.SnapshotFragment
		for _, md := range received {
			frags, err := connections.DecodeSnapshotFragments(md)
			require.NoError(t, err)
			allFrags = append(allFrags, frags...)
		}
		got, err := connections.AssembleSnapshot(allFrags)
		require.NoError(t, err)
		assert.Equal(t, snap, got)
	})

	t.Run("HTTP PartialSuccess rejected datapoints fails", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			resp := pmetricotlp.NewExportResponse()
			resp.PartialSuccess().SetRejectedDataPoints(2)
			resp.PartialSuccess().SetErrorMessage("rejected")
			out, err := resp.MarshalProto()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(out)
		}))
		t.Cleanup(ts.Close)

		sender, err := service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
			Enabled:  true,
			Protocol: commoncfg.HTTPProtocol,
			Host:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: ts.Listener.Addr().String()},
			SecretRef: commoncfg.SecretRef{
				Type: commoncfg.InsecureSecretType,
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sender.Close() })

		chunks, err := connections.EncodeSnapshotChunks(buildTestSnapshotForOTLP(t), 10)
		require.NoError(t, err)
		err = sender.Send(t.Context(), chunks)
		assert.ErrorIs(t, err, service.ErrOTLPPartialSuccess)
	})

	t.Run("HTTP non-2xx status fails", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("unavailable"))
		}))
		t.Cleanup(ts.Close)

		sender, err := service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
			Enabled:  true,
			Protocol: commoncfg.HTTPProtocol,
			Host:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: ts.Listener.Addr().String()},
			SecretRef: commoncfg.SecretRef{
				Type: commoncfg.InsecureSecretType,
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sender.Close() })

		chunks, err := connections.EncodeSnapshotChunks(buildTestSnapshotForOTLP(t), 10)
		require.NoError(t, err)
		err = sender.Send(t.Context(), chunks)
		assert.ErrorIs(t, err, service.ErrOTLPHTTPStatus)
	})

	t.Run("HTTP empty 200 response body succeeds and custom URL path without leading slash is normalized", func(t *testing.T) {
		var gotPath string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(ts.Close)

		sender, err := service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
			Enabled:  true,
			Protocol: commoncfg.HTTPProtocol,
			Host:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: ts.URL + "/"},
			URL:      "custom/v1/metrics",
			SecretRef: commoncfg.SecretRef{
				Type: commoncfg.InsecureSecretType,
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sender.Close() })

		chunks, err := connections.EncodeSnapshotChunks(buildTestSnapshotForOTLP(t), 10)
		require.NoError(t, err)
		require.NoError(t, sender.Send(t.Context(), chunks))
		assert.Equal(t, "/custom/v1/metrics", gotPath)
	})

	t.Run("HTTP malformed protobuf response fails", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("not-valid-protobuf-\xff\xff\xff"))
		}))
		t.Cleanup(ts.Close)

		sender, err := service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
			Enabled:  true,
			Protocol: commoncfg.HTTPProtocol,
			Host:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: ts.Listener.Addr().String()},
			SecretRef: commoncfg.SecretRef{
				Type: commoncfg.InsecureSecretType,
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sender.Close() })

		chunks, err := connections.EncodeSnapshotChunks(buildTestSnapshotForOTLP(t), 10)
		require.NoError(t, err)
		assert.Error(t, sender.Send(t.Context(), chunks))
	})

	t.Run("HTTP large error body is truncated cleanly", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(strings.Repeat("x", 6000)))
		}))
		t.Cleanup(ts.Close)

		sender, err := service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
			Enabled:  true,
			Protocol: commoncfg.HTTPProtocol,
			Host:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: ts.Listener.Addr().String()},
			SecretRef: commoncfg.SecretRef{
				Type: commoncfg.InsecureSecretType,
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sender.Close() })

		chunks, err := connections.EncodeSnapshotChunks(buildTestSnapshotForOTLP(t), 10)
		require.NoError(t, err)
		err = sender.Send(t.Context(), chunks)
		assert.ErrorIs(t, err, service.ErrOTLPHTTPStatus)
	})

	t.Run("HTTP mTLS export succeeds", func(t *testing.T) {
		caPEM, serverCert, clientCertPEM, clientKeyPEM := generateTestMTLSBundle(t)

		caPool := x509.NewCertPool()
		require.True(t, caPool.AppendCertsFromPEM(caPEM))

		ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		ts.TLS = &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{serverCert},
			ClientCAs:    caPool,
			ClientAuth:   tls.RequireAndVerifyClientCert,
		}
		ts.StartTLS()
		t.Cleanup(ts.Close)

		sender, err := service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
			Enabled:  true,
			Protocol: commoncfg.HTTPProtocol,
			Host:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: ts.Listener.Addr().String()},
			SecretRef: commoncfg.SecretRef{
				Type: commoncfg.MTLSSecretType,
				MTLS: commoncfg.MTLS{
					Cert:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: string(clientCertPEM)},
					CertKey:  commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: string(clientKeyPEM)},
					ServerCA: &commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: string(caPEM)},
				},
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sender.Close() })

		chunks, err := connections.EncodeSnapshotChunks(buildTestSnapshotForOTLP(t), 10)
		require.NoError(t, err)
		require.NoError(t, sender.Send(t.Context(), chunks))
	})
}

func TestOTLPSnapshotSenderConfigValidationAndAuth(t *testing.T) {
	appCfg := commoncfg.Application{Name: "registry", Environment: "test"}

	t.Run("rejects empty host and bad source ref", func(t *testing.T) {
		_, err := service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
			Protocol: commoncfg.GRPCProtocol,
			Host:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: "   "},
		})
		assert.ErrorIs(t, err, service.ErrEmptyOTLPEndpoint)

		_, err = service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
			Protocol: commoncfg.GRPCProtocol,
			Host:     commoncfg.SourceRef{Source: commoncfg.FileSourceValue, File: commoncfg.CredentialFile{Path: "/nonexistent/otlp-host"}},
		})
		assert.Error(t, err)
	})

	t.Run("rejects unsupported protocol", func(t *testing.T) {
		_, err := service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
			Protocol: "ftp",
			Host:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: "127.0.0.1:4317"},
		})
		assert.ErrorIs(t, err, service.ErrUnsupportedOTLPProtocol)
	})

	t.Run("rejects unsupported secret types for gRPC and HTTP", func(t *testing.T) {
		for _, proto := range []commoncfg.Protocol{commoncfg.GRPCProtocol, commoncfg.HTTPProtocol} {
			for _, st := range []commoncfg.SecretType{commoncfg.BasicSecretType, commoncfg.OAuth2SecretType, "unknown"} {
				_, err := service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
					Protocol:  proto,
					Host:      commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: "127.0.0.1:4317"},
					SecretRef: commoncfg.SecretRef{Type: st},
				})
				assert.ErrorIs(t, err, service.ErrUnsupportedOTLPSecretType)
			}
		}
	})

	t.Run("constructs API-token senders and rejects missing API token or bad mTLS", func(t *testing.T) {
		for _, proto := range []commoncfg.Protocol{commoncfg.GRPCProtocol, commoncfg.HTTPProtocol} {
			s, err := service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
				Protocol: proto,
				Host:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: "127.0.0.1:4317"},
				SecretRef: commoncfg.SecretRef{
					Type:     commoncfg.ApiTokenSecretType,
					APIToken: commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: "secret-tok"},
				},
			})
			require.NoError(t, err)
			require.NoError(t, s.Close())

			_, err = service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
				Protocol: proto,
				Host:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: "127.0.0.1:4317"},
				SecretRef: commoncfg.SecretRef{
					Type:     commoncfg.ApiTokenSecretType,
					APIToken: commoncfg.SourceRef{Source: commoncfg.FileSourceValue, File: commoncfg.CredentialFile{Path: "/nonexistent/token"}},
				},
			})
			assert.Error(t, err)

			_, err = service.NewOTLPSnapshotSender(appCfg, commoncfg.Metric{
				Protocol: proto,
				Host:     commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: "127.0.0.1:4317"},
				SecretRef: commoncfg.SecretRef{
					Type: commoncfg.MTLSSecretType,
					MTLS: commoncfg.MTLS{
						Cert:    commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: "bad-pem"},
						CertKey: commoncfg.SourceRef{Source: commoncfg.EmbeddedSourceValue, Value: "bad-key"},
					},
				},
			})
			assert.Error(t, err)
		}
	})

	t.Run("PutOTELAttr handles all attribute types", func(t *testing.T) {
		dst := pcommon.NewMap()
		service.PutOTELAttrForTest(dst, attribute.String("s", "hello"))
		service.PutOTELAttrForTest(dst, attribute.Bool("b", true))
		service.PutOTELAttrForTest(dst, attribute.Int64("i", 42))
		service.PutOTELAttrForTest(dst, attribute.Float64("f", 3.5))
		service.PutOTELAttrForTest(dst, attribute.StringSlice("ss", []string{"a", "b"}))
		service.PutOTELAttrForTest(dst, attribute.Int64Slice("is", []int64{1, 2}))
		service.PutOTELAttrForTest(dst, attribute.Float64Slice("fs", []float64{1.5, 2.5}))
		service.PutOTELAttrForTest(dst, attribute.BoolSlice("bs", []bool{true, false}))
		service.PutOTELAttrForTest(dst, attribute.ByteSlice("bytes", []byte("abc")))
		service.PutOTELAttrForTest(dst, attribute.KeyValue{Key: "empty"})

		v, ok := dst.Get("s")
		require.True(t, ok)
		assert.Equal(t, "hello", v.Str())

		v, ok = dst.Get("b")
		require.True(t, ok)
		assert.True(t, v.Bool())

		v, ok = dst.Get("i")
		require.True(t, ok)
		assert.Equal(t, int64(42), v.Int())

		v, ok = dst.Get("f")
		require.True(t, ok)
		assert.InDelta(t, 3.5, v.Double(), 0.001)

		v, ok = dst.Get("ss")
		require.True(t, ok)
		assert.Equal(t, 2, v.Slice().Len())

		v, ok = dst.Get("is")
		require.True(t, ok)
		assert.Equal(t, int64(2), v.Slice().At(1).Int())

		v, ok = dst.Get("fs")
		require.True(t, ok)
		assert.InDelta(t, 2.5, v.Slice().At(1).Double(), 0.001)

		v, ok = dst.Get("bs")
		require.True(t, ok)
		assert.False(t, v.Slice().At(1).Bool())

		v, ok = dst.Get("bytes")
		require.True(t, ok)
		assert.Equal(t, []byte("abc"), v.Bytes().AsRaw())
	})
}

func generateTestMTLSBundle(t *testing.T) ([]byte, tls.Certificate, []byte, []byte) {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	signCert := func(serial int64, cn string, extUsage x509.ExtKeyUsage) ([]byte, []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			DNSNames:     []string{"localhost"},
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{extUsage},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
		require.NoError(t, err)
		keyDER, err := x509.MarshalECPrivateKey(key)
		require.NoError(t, err)
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	}

	srvCertPEM, srvKeyPEM := signCert(2, "test-server", x509.ExtKeyUsageServerAuth)
	serverCert, err := tls.X509KeyPair(srvCertPEM, srvKeyPEM)
	require.NoError(t, err)

	clientCertPEM, clientKeyPEM := signCert(3, "test-client", x509.ExtKeyUsageClientAuth)
	return caPEM, serverCert, clientCertPEM, clientKeyPEM
}
