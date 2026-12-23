package service

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/openkcm/common-sdk/pkg/commoncfg"
	"github.com/openkcm/common-sdk/pkg/otlp"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

const (
	defaultOTLPHTTPMetricsPath = "/v1/metrics"
	otlpProtobufContentType    = "application/x-protobuf"
	maxOTLPErrorBodyBytes      = 4096
)

var (
	ErrUnsupportedOTLPProtocol   = errors.New("unsupported OTLP protocol")
	ErrUnsupportedOTLPSecretType = errors.New("unsupported OTLP secret type")
	ErrEmptyOTLPEndpoint         = errors.New("OTLP endpoint host must not be empty")
	ErrOTLPPartialSuccess        = errors.New("OTLP collector rejected datapoints")
	ErrOTLPHTTPStatus            = errors.New("OTLP HTTP export returned non-2xx status")
)

// SnapshotSender exports bounded OTLP metric chunks to an OTLP receiver.
type SnapshotSender interface {
	Send(ctx context.Context, chunks []pmetric.Metrics) error
	Close() error
}

// OTLPSnapshotSender sends pre-built OTLP pmetric.Metrics chunks directly over
// OTLP/gRPC or OTLP/HTTP without registering gauges on the global meter provider.
type OTLPSnapshotSender struct {
	protocol   commoncfg.Protocol
	appAttrs   []attribute.KeyValue
	authHeader string

	grpcConn   *grpc.ClientConn
	grpcClient pmetricotlp.GRPCClient

	httpClient   *http.Client
	httpEndpoint string
}

// NewOTLPSnapshotSender builds a dedicated OTLP snapshot sender from commoncfg.Application
// and commoncfg.Metric settings.
func NewOTLPSnapshotSender(appCfg commoncfg.Application, metricCfg commoncfg.Metric) (*OTLPSnapshotSender, error) {
	hostBytes, err := commoncfg.ExtractValueFromSourceRef(&metricCfg.Host)
	if err != nil {
		return nil, fmt.Errorf("extracting OTLP metrics host: %w", err)
	}
	host := strings.TrimSpace(string(hostBytes))
	if host == "" {
		return nil, ErrEmptyOTLPEndpoint
	}

	sender := &OTLPSnapshotSender{
		protocol: metricCfg.Protocol,
		appAttrs: otlp.CreateAttributesFrom(appCfg),
	}

	switch metricCfg.Protocol {
	case commoncfg.GRPCProtocol:
		if err := sender.initGRPC(host, metricCfg.SecretRef); err != nil {
			return nil, err
		}
	case commoncfg.HTTPProtocol:
		if err := sender.initHTTP(host, metricCfg.URL, metricCfg.SecretRef); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedOTLPProtocol, metricCfg.Protocol)
	}

	return sender, nil
}

// Send exports all chunks sequentially, attaching application resource attributes to each chunk
// and failing if any transport error, non-2xx status, or PartialSuccess rejected datapoint occurs.
func (s *OTLPSnapshotSender) Send(ctx context.Context, chunks []pmetric.Metrics) error {
	for i, chunk := range chunks {
		payload := pmetric.NewMetrics()
		chunk.CopyTo(payload)
		attachResourceAttributes(payload, s.appAttrs)

		var err error
		switch s.protocol {
		case commoncfg.GRPCProtocol:
			err = s.sendGRPC(ctx, payload)
		case commoncfg.HTTPProtocol:
			err = s.sendHTTP(ctx, payload)
		default:
			return fmt.Errorf("%w: %q", ErrUnsupportedOTLPProtocol, s.protocol)
		}
		if err != nil {
			return fmt.Errorf("exporting chunk %d/%d: %w", i+1, len(chunks), err)
		}
	}

	return nil
}

// Close releases underlying transport resources.
func (s *OTLPSnapshotSender) Close() error {
	if s.grpcConn != nil {
		return s.grpcConn.Close()
	}
	if s.httpClient != nil {
		s.httpClient.CloseIdleConnections()
	}
	return nil
}

func (s *OTLPSnapshotSender) initGRPC(host string, secretRef commoncfg.SecretRef) error {
	dialOpt, authHeader, err := buildGRPCCredentials(secretRef)
	if err != nil {
		return err
	}

	conn, err := grpc.NewClient(host, dialOpt)
	if err != nil {
		return fmt.Errorf("creating OTLP gRPC client: %w", err)
	}

	s.authHeader = authHeader
	s.grpcConn = conn
	s.grpcClient = pmetricotlp.NewGRPCClient(conn)
	return nil
}

func (s *OTLPSnapshotSender) initHTTP(host, urlPath string, secretRef commoncfg.SecretRef) error {
	scheme, transport, authHeader, err := buildHTTPTransport(secretRef)
	if err != nil {
		return err
	}

	s.authHeader = authHeader
	s.httpEndpoint = buildOTLPHTTPURL(scheme, host, urlPath)
	s.httpClient = &http.Client{Transport: transport}
	return nil
}

func (s *OTLPSnapshotSender) sendGRPC(ctx context.Context, md pmetric.Metrics) error {
	callCtx := ctx
	if s.authHeader != "" {
		callCtx = metadata.AppendToOutgoingContext(ctx, "authorization", s.authHeader)
	}

	req := pmetricotlp.NewExportRequestFromMetrics(md)
	resp, err := s.grpcClient.Export(callCtx, req)
	if err != nil {
		return fmt.Errorf("OTLP gRPC export: %w", err)
	}

	return checkPartialSuccess(resp)
}

func (s *OTLPSnapshotSender) sendHTTP(ctx context.Context, md pmetric.Metrics) error {
	httpReq, err := s.newHTTPExportRequest(ctx, md)
	if err != nil {
		return err
	}

	httpResp, err := s.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("OTLP HTTP export: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, httpResp.Body)
		_ = httpResp.Body.Close()
	}()

	respBody, err := io.ReadAll(io.LimitReader(httpResp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("reading OTLP HTTP response body: %w", err)
	}

	return decodeHTTPExportResponse(httpResp.StatusCode, respBody)
}

func (s *OTLPSnapshotSender) newHTTPExportRequest(ctx context.Context, md pmetric.Metrics) (*http.Request, error) {
	req := pmetricotlp.NewExportRequestFromMetrics(md)
	body, err := req.MarshalProto()
	if err != nil {
		return nil, fmt.Errorf("marshaling OTLP HTTP metrics request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, s.httpEndpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("building OTLP HTTP request: %w", err)
	}
	httpReq.Header.Set("Content-Type", otlpProtobufContentType)
	if s.authHeader != "" {
		httpReq.Header.Set("Authorization", s.authHeader)
	}
	return httpReq, nil
}

func buildGRPCCredentials(secretRef commoncfg.SecretRef) (grpc.DialOption, string, error) {
	switch secretRef.Type {
	case commoncfg.InsecureSecretType:
		return grpc.WithTransportCredentials(insecure.NewCredentials()), "", nil
	case commoncfg.MTLSSecretType:
		tlsCfg, err := commoncfg.LoadMTLSConfig(&secretRef.MTLS)
		if err != nil {
			return nil, "", fmt.Errorf("loading OTLP gRPC mTLS config: %w", err)
		}
		return grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)), "", nil
	case commoncfg.ApiTokenSecretType:
		tokenBytes, err := commoncfg.ExtractValueFromSourceRef(&secretRef.APIToken)
		if err != nil {
			return nil, "", fmt.Errorf("loading OTLP gRPC API token: %w", err)
		}
		tlsOpt := grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12}))
		return tlsOpt, "Api-Token " + string(tokenBytes), nil
	case commoncfg.BasicSecretType, commoncfg.OAuth2SecretType:
		return nil, "", fmt.Errorf("%w: %q", ErrUnsupportedOTLPSecretType, secretRef.Type)
	default:
		return nil, "", fmt.Errorf("%w: %q", ErrUnsupportedOTLPSecretType, secretRef.Type)
	}
}

func buildHTTPTransport(secretRef commoncfg.SecretRef) (string, *http.Transport, string, error) {
	transport := &http.Transport{}

	switch secretRef.Type {
	case commoncfg.InsecureSecretType:
		return "http", transport, "", nil
	case commoncfg.MTLSSecretType:
		tlsCfg, err := commoncfg.LoadMTLSConfig(&secretRef.MTLS)
		if err != nil {
			return "", nil, "", fmt.Errorf("loading OTLP HTTP mTLS config: %w", err)
		}
		transport.TLSClientConfig = tlsCfg
		return "https", transport, "", nil
	case commoncfg.ApiTokenSecretType:
		tokenBytes, err := commoncfg.ExtractValueFromSourceRef(&secretRef.APIToken)
		if err != nil {
			return "", nil, "", fmt.Errorf("loading OTLP HTTP API token: %w", err)
		}
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		return "https", transport, "Api-Token " + string(tokenBytes), nil
	case commoncfg.BasicSecretType, commoncfg.OAuth2SecretType:
		return "", nil, "", fmt.Errorf("%w: %q", ErrUnsupportedOTLPSecretType, secretRef.Type)
	default:
		return "", nil, "", fmt.Errorf("%w: %q", ErrUnsupportedOTLPSecretType, secretRef.Type)
	}
}

func buildOTLPHTTPURL(scheme, host, urlPath string) string {
	path := strings.TrimSpace(urlPath)
	if path == "" {
		path = defaultOTLPHTTPMetricsPath
	} else if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	baseURL := strings.TrimRight(host, "/")
	if !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		baseURL = scheme + "://" + baseURL
	}
	return baseURL + path
}

func decodeHTTPExportResponse(statusCode int, respBody []byte) error {
	if statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
		snippet := string(respBody)
		if len(snippet) > maxOTLPErrorBodyBytes {
			snippet = snippet[:maxOTLPErrorBodyBytes]
		}
		return fmt.Errorf("%w: status=%d body=%q", ErrOTLPHTTPStatus, statusCode, snippet)
	}
	if len(respBody) == 0 {
		return nil
	}

	exportResp := pmetricotlp.NewExportResponse()
	if err := exportResp.UnmarshalProto(respBody); err != nil {
		return fmt.Errorf("unmarshaling OTLP HTTP export response: %w", err)
	}
	return checkPartialSuccess(exportResp)
}

func checkPartialSuccess(resp pmetricotlp.ExportResponse) error {
	ps := resp.PartialSuccess()
	if ps.RejectedDataPoints() > 0 {
		return fmt.Errorf(
			"%w: rejected=%d message=%q",
			ErrOTLPPartialSuccess,
			ps.RejectedDataPoints(),
			ps.ErrorMessage(),
		)
	}
	return nil
}

func attachResourceAttributes(md pmetric.Metrics, attrs []attribute.KeyValue) {
	if md.ResourceMetrics().Len() == 0 || len(attrs) == 0 {
		return
	}

	resAttrs := md.ResourceMetrics().At(0).Resource().Attributes()
	for _, kv := range attrs {
		putOTELAttr(resAttrs, kv)
	}
}

func putOTELAttr(dst pcommon.Map, kv attribute.KeyValue) {
	key := string(kv.Key)
	switch kv.Value.Type() {
	case attribute.STRING:
		dst.PutStr(key, kv.Value.AsString())
	case attribute.BOOL:
		dst.PutBool(key, kv.Value.AsBool())
	case attribute.INT64:
		dst.PutInt(key, kv.Value.AsInt64())
	case attribute.FLOAT64:
		dst.PutDouble(key, kv.Value.AsFloat64())
	case attribute.STRINGSLICE, attribute.INT64SLICE, attribute.FLOAT64SLICE, attribute.BOOLSLICE:
		putOTELSliceAttr(dst, key, kv.Value)
	case attribute.BYTESLICE:
		dst.PutEmptyBytes(key).FromRaw(kv.Value.AsByteSlice())
	case attribute.EMPTY, attribute.SLICE, attribute.MAP:
	}
}

func putOTELSliceAttr(dst pcommon.Map, key string, val attribute.Value) {
	sl := dst.PutEmptySlice(key)
	switch val.Type() { //nolint:exhaustive // caller dispatches only typed slice kinds
	case attribute.STRINGSLICE:
		for _, v := range val.AsStringSlice() {
			sl.AppendEmpty().SetStr(v)
		}
	case attribute.INT64SLICE:
		for _, v := range val.AsInt64Slice() {
			sl.AppendEmpty().SetInt(v)
		}
	case attribute.FLOAT64SLICE:
		for _, v := range val.AsFloat64Slice() {
			sl.AppendEmpty().SetDouble(v)
		}
	case attribute.BOOLSLICE:
		for _, v := range val.AsBoolSlice() {
			sl.AppendEmpty().SetBool(v)
		}
	}
}
