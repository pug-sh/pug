package telemetry

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// How an exporter opens its connection to a collector whose certificate only the custom CA vouches for.
const (
	plaintext    = "plaintext"
	tlsSystemCAs = "TLS with the system's CAs"
	tlsCustomCA  = "TLS with the custom CA"
)

func TestExportersTLS(t *testing.T) {
	signals := []struct {
		name   string
		export func(context.Context) error
	}{
		{"TRACES", func(ctx context.Context) error {
			e, err := newTracesExporter(ctx)
			if err != nil {
				return err
			}
			return errors.Join(e.ExportSpans(ctx, tracetest.SpanStubs{{Name: "test"}}.Snapshots()), e.Shutdown(context.WithoutCancel(ctx)))
		}},
		{"METRICS", func(ctx context.Context) error {
			e, err := newMetricsExporter(ctx)
			if err != nil {
				return err
			}
			return errors.Join(e.Export(ctx, &metricdata.ResourceMetrics{}), e.Shutdown(context.WithoutCancel(ctx)))
		}},
		{"LOGS", func(ctx context.Context) error {
			e, err := newLogExporter(ctx)
			if err != nil {
				return err
			}
			return errors.Join(e.Export(ctx, []log.Record{{}}), e.Shutdown(context.WithoutCancel(ctx)))
		}},
	}
	// PORT stands for the collector's port, OWN for the signal and CA_FILE for the custom CA.
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"http and false", map[string]string{"ENDPOINT": "http://127.0.0.1:PORT", "INSECURE": "false"}, tlsSystemCAs},
		{"http with a line break and false", map[string]string{"ENDPOINT": "http://127.0.0.1:PORT\n", "INSECURE": "false\n"}, tlsSystemCAs},
		{"https and false", map[string]string{"ENDPOINT": "https://127.0.0.1:PORT", "INSECURE": "false"}, tlsSystemCAs},
		{"no scheme and false", map[string]string{"ENDPOINT": "localhost:PORT", "INSECURE": "false"}, tlsSystemCAs},
		{"http and unset", map[string]string{"ENDPOINT": "http://127.0.0.1:PORT"}, plaintext},
		{"http and true in another spelling", map[string]string{"ENDPOINT": "http://127.0.0.1:PORT", "INSECURE": "TRUE\n"}, plaintext},
		{"http and the signal's own true", map[string]string{"ENDPOINT": "http://127.0.0.1:PORT", "INSECURE": "false", "OWN_INSECURE": "TRUE\n"}, plaintext},
		{"no scheme and the signal's own true", map[string]string{"ENDPOINT": "localhost:PORT", "INSECURE": "false", "OWN_INSECURE": "true"}, plaintext},
		{"the signal's own http", map[string]string{"ENDPOINT": "http://127.0.0.1:1", "OWN_ENDPOINT": "http://127.0.0.1:PORT", "INSECURE": "false"}, tlsSystemCAs},
		{"the signal's own https", map[string]string{"ENDPOINT": "http://127.0.0.1:1", "OWN_ENDPOINT": "https://127.0.0.1:PORT", "INSECURE": "false"}, tlsSystemCAs},
		{"a malformed endpoint of the signal's own", map[string]string{"ENDPOINT": "http://127.0.0.1:PORT", "OWN_ENDPOINT": "127.0.0.1:1", "INSECURE": "false"}, tlsSystemCAs},
		{"a custom CA", map[string]string{"ENDPOINT": "http://127.0.0.1:PORT", "INSECURE": "false", "CERTIFICATE": "CA_FILE"}, tlsCustomCA},
		{"a custom CA that can't be read", map[string]string{"ENDPOINT": "http://127.0.0.1:PORT", "INSECURE": "false", "CERTIFICATE": "CA_FILE.missing"}, tlsSystemCAs},
	}

	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "OTEL_EXPORTER_OTLP_") {
			t.Setenv(name, "")
		}
	}
	srv := httptest.NewTLSServer(nil) // only for its certificate, which is for 127.0.0.1
	defer srv.Close()
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, signal := range signals {
		for _, tt := range tests {
			t.Run(signal.name+"/"+tt.name, func(t *testing.T) {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer ln.Close()
				_, port, _ := net.SplitHostPort(ln.Addr().String())
				fill := strings.NewReplacer("PORT", port, "OWN", signal.name, "CA_FILE", caFile)
				for name, value := range tt.env {
					t.Setenv("OTEL_EXPORTER_OTLP_"+fill.Replace(name), fill.Replace(value))
				}

				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer context.AfterFunc(ctx, func() { ln.Close() })()
				var wg sync.WaitGroup
				defer wg.Wait()
				defer cancel()
				wg.Go(func() { t.Logf("export: %v", signal.export(ctx)) })

				if got := opening(ctx, ln, srv.TLS.Certificates); got != tt.want {
					t.Errorf("the exporter opened with %s, want %s", got, tt.want)
				}
			})
		}
	}
}

// opening tells how the next connection to ln starts, or what went wrong with it.
func opening(ctx context.Context, ln net.Listener, certs []tls.Certificate) string {
	conn, err := ln.Accept()
	if err != nil {
		return err.Error()
	}
	defer conn.Close()

	hello := false
	err = tls.Server(conn, &tls.Config{
		Certificates: certs,
		NextProtos:   []string{"h2"},
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			hello = true
			return nil, nil
		},
	}).HandshakeContext(ctx)
	_, notTLS := errors.AsType[tls.RecordHeaderError](err)
	switch {
	case err == nil:
		return tlsCustomCA
	case hello:
		return tlsSystemCAs
	case notTLS:
		return plaintext
	}
	return err.Error()
}
