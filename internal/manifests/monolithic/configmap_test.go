package monolithic

import (
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	configv1alpha1 "github.com/grafana-community/tempo-operator/api/config/v1alpha1"
	"github.com/grafana-community/tempo-operator/api/tempo/v1alpha1"
	"github.com/grafana-community/tempo-operator/internal/manifests/manifestutils"
	"github.com/grafana-community/tempo-operator/internal/tlsprofile"
)

func TestBuildConfigMap(t *testing.T) {
	opts := Options{
		CtrlConfig: configv1alpha1.ProjectConfig{
			DefaultImages: configv1alpha1.ImagesSpec{
				Tempo: "docker.io/grafana/tempo:x.y.z",
			},
		},
		Tempo: v1alpha1.TempoMonolithic{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sample",
				Namespace: "default",
			},
			Spec: v1alpha1.TempoMonolithicSpec{
				Storage: &v1alpha1.MonolithicStorageSpec{
					Traces: v1alpha1.MonolithicTracesStorageSpec{
						Backend: "memory",
					},
				},
				Ingestion: &v1alpha1.MonolithicIngestionSpec{
					OTLP: &v1alpha1.MonolithicIngestionOTLPSpec{
						GRPC: &v1alpha1.MonolithicIngestionOTLPProtocolsGRPCSpec{
							Enabled: true,
						},
					},
				},
				JaegerUI: &v1alpha1.MonolithicJaegerUISpec{
					Enabled:                      true,
					ServicesQueryDuration:        &metav1.Duration{Duration: time.Duration(3 * 24 * time.Hour)},
					FindTracesConcurrentRequests: 22,
				},
			},
		},
	}

	cm, annotations, err := BuildConfigMap(opts)
	require.NoError(t, err)
	require.NotNil(t, cm.Data)
	require.NotNil(t, cm.Data["tempo.yaml"])
	require.Equal(t, map[string]string{
		"tempo.grafana.com/tempoConfig.hash": fmt.Sprintf("%x", sha256.Sum256([]byte(cm.Data["tempo.yaml"]))),
	}, annotations)

	require.NotNil(t, cm.Data["tempo-query.yaml"])
	tempoQueryCfg := `
address: 0.0.0.0:7777
backend: localhost:3200
tenant_header_key: x-scope-orgid
services_query_duration: 72h0m0s
find_traces_concurrent_requests: 22
`
	require.YAMLEq(t, tempoQueryCfg, cm.Data["tempo-query.yaml"])
}

func TestBuildConfig(t *testing.T) {
	tests := []struct {
		name     string
		spec     v1alpha1.TempoMonolithicSpec
		opts     Options
		expected string
	}{
		{
			name: "memory storage",
			spec: v1alpha1.TempoMonolithicSpec{},
			expected: `
server:
  http_listen_port: 3200
  http_server_read_timeout: 30s
  http_server_write_timeout: 30s
internal_server:
  enable: true
  http_listen_address: 0.0.0.0
storage:
  trace:
    backend: local
    wal:
      path: /var/tempo/wal
    local:
      path: /var/tempo/blocks
distributor:
  receivers:
    otlp:
      protocols:
        grpc:
          endpoint: 0.0.0.0:4317
        http:
          endpoint: 0.0.0.0:4318
usage_report:
  reporting_enabled: false
`,
		},
		{
			name: "PV storage with OTLP/gRPC and OTLP/HTTP",
			spec: v1alpha1.TempoMonolithicSpec{
				Storage: &v1alpha1.MonolithicStorageSpec{
					Traces: v1alpha1.MonolithicTracesStorageSpec{
						Backend: "pv",
					},
				},
			},
			expected: `
server:
  http_listen_port: 3200
  http_server_read_timeout: 30s
  http_server_write_timeout: 30s
internal_server:
  enable: true
  http_listen_address: 0.0.0.0
storage:
  trace:
    backend: local
    wal:
      path: /var/tempo/wal
    local:
      path: /var/tempo/blocks
distributor:
  receivers:
    otlp:
      protocols:
        grpc:
          endpoint: 0.0.0.0:4317
        http:
          endpoint: 0.0.0.0:4318
usage_report:
  reporting_enabled: false
`,
		},
		{
			name: "OTLP/gRPC with TLS",
			spec: v1alpha1.TempoMonolithicSpec{
				Ingestion: &v1alpha1.MonolithicIngestionSpec{
					OTLP: &v1alpha1.MonolithicIngestionOTLPSpec{
						GRPC: &v1alpha1.MonolithicIngestionOTLPProtocolsGRPCSpec{
							Enabled: true,
							TLS: &v1alpha1.TLSSpec{
								Enabled:    true,
								CA:         "ca",
								Cert:       "cert",
								MinVersion: "1.3",
							},
						},
						HTTP: &v1alpha1.MonolithicIngestionOTLPProtocolsHTTPSpec{
							Enabled: false,
						},
					},
				},
			},
			expected: `
server:
  http_listen_port: 3200
  http_server_read_timeout: 30s
  http_server_write_timeout: 30s
internal_server:
  enable: true
  http_listen_address: 0.0.0.0
storage:
  trace:
    backend: local
    wal:
      path: /var/tempo/wal
    local:
      path: /var/tempo/blocks
distributor:
  receivers:
    otlp:
      protocols:
        grpc:
          endpoint: 0.0.0.0:4317
          tls:
            client_ca_file: /var/run/ca-receiver/grpc/service-ca.crt
            cert_file: /var/run/tls/receiver/grpc/tls.crt
            key_file: /var/run/tls/receiver/grpc/tls.key
            min_version: "1.3"
usage_report:
  reporting_enabled: false
`,
		},
		{
			name: "OTLP/HTTP with TLS",
			spec: v1alpha1.TempoMonolithicSpec{
				Ingestion: &v1alpha1.MonolithicIngestionSpec{
					OTLP: &v1alpha1.MonolithicIngestionOTLPSpec{
						GRPC: &v1alpha1.MonolithicIngestionOTLPProtocolsGRPCSpec{
							Enabled: false,
						},
						HTTP: &v1alpha1.MonolithicIngestionOTLPProtocolsHTTPSpec{
							Enabled: true,
							TLS: &v1alpha1.TLSSpec{
								Enabled:    true,
								CA:         "ca",
								Cert:       "cert",
								MinVersion: "1.3",
							},
						},
					},
				},
			},
			expected: `
server:
  http_listen_port: 3200
  http_server_read_timeout: 30s
  http_server_write_timeout: 30s
internal_server:
  enable: true
  http_listen_address: 0.0.0.0
storage:
  trace:
    backend: local
    wal:
      path: /var/tempo/wal
    local:
      path: /var/tempo/blocks
distributor:
  receivers:
    otlp:
      protocols:
        http:
          endpoint: 0.0.0.0:4318
          tls:
            client_ca_file: /var/run/ca-receiver/http/service-ca.crt
            cert_file: /var/run/tls/receiver/http/tls.crt
            key_file: /var/run/tls/receiver/http/tls.key
            min_version: "1.3"
usage_report:
  reporting_enabled: false
`,
		},
		{
			name: "OTLP/HTTP and OTLP/Grpc with TLS",
			spec: v1alpha1.TempoMonolithicSpec{
				Ingestion: &v1alpha1.MonolithicIngestionSpec{
					OTLP: &v1alpha1.MonolithicIngestionOTLPSpec{
						GRPC: &v1alpha1.MonolithicIngestionOTLPProtocolsGRPCSpec{
							Enabled: true,
							TLS: &v1alpha1.TLSSpec{
								Enabled:    true,
								CA:         "ca",
								Cert:       "cert",
								MinVersion: "1.3",
							},
						},
						HTTP: &v1alpha1.MonolithicIngestionOTLPProtocolsHTTPSpec{
							Enabled: true,
							TLS: &v1alpha1.TLSSpec{
								Enabled:    true,
								CA:         "ca",
								Cert:       "cert",
								MinVersion: "1.3",
							},
						},
					},
				},
			},
			expected: `
server:
  http_listen_port: 3200
  http_server_read_timeout: 30s
  http_server_write_timeout: 30s
internal_server:
  enable: true
  http_listen_address: 0.0.0.0
storage:
  trace:
    backend: local
    wal:
      path: /var/tempo/wal
    local:
      path: /var/tempo/blocks
distributor:
  receivers:
    otlp:
      protocols:
        http:
          endpoint: 0.0.0.0:4318
          tls:
            client_ca_file: /var/run/ca-receiver/http/service-ca.crt
            cert_file: /var/run/tls/receiver/http/tls.crt
            key_file: /var/run/tls/receiver/http/tls.key
            min_version: "1.3"
        grpc:
          endpoint: 0.0.0.0:4317
          tls:
            client_ca_file: /var/run/ca-receiver/grpc/service-ca.crt
            cert_file: /var/run/tls/receiver/grpc/tls.crt
            key_file: /var/run/tls/receiver/grpc/tls.key
            min_version: "1.3"
usage_report:
  reporting_enabled: false
`,
		},
		{
			name: "OTLP/gRPC with TLS Profile",
			spec: v1alpha1.TempoMonolithicSpec{
				Ingestion: &v1alpha1.MonolithicIngestionSpec{
					OTLP: &v1alpha1.MonolithicIngestionOTLPSpec{
						GRPC: &v1alpha1.MonolithicIngestionOTLPProtocolsGRPCSpec{
							Enabled: true,
							TLS: &v1alpha1.TLSSpec{
								Enabled: true,
								CA:      "ca",
								Cert:    "cert",
							},
						},
						HTTP: &v1alpha1.MonolithicIngestionOTLPProtocolsHTTPSpec{
							Enabled: false,
						},
					},
				},
			},
			opts: Options{
				TLSProfile: tlsprofile.TLSProfileOptions{
					MinTLSVersion: "VersionTLS12",
					Groups:        []string{"X25519MLKEM768", "secp256r1"},
					Ciphers:       []string{"abc"},
				},
			},
			expected: `
server:
  http_listen_port: 3200
  http_server_read_timeout: 30s
  http_server_write_timeout: 30s
internal_server:
  enable: true
  http_listen_address: 0.0.0.0
storage:
  trace:
    backend: local
    wal:
      path: /var/tempo/wal
    local:
      path: /var/tempo/blocks
distributor:
  receivers:
    otlp:
      protocols:
        grpc:
          endpoint: 0.0.0.0:4317
          tls:
            client_ca_file: /var/run/ca-receiver/grpc/service-ca.crt
            cert_file: /var/run/tls/receiver/grpc/tls.crt
            key_file: /var/run/tls/receiver/grpc/tls.key
            min_version: "1.2"
            cipher_suites: [abc]
            curve_preferences: [X25519MLKEM768, P256]
usage_report:
  reporting_enabled: false
`,
		},
		{
			name: "S3 storage with TLS Profile",
			spec: v1alpha1.TempoMonolithicSpec{
				Storage: &v1alpha1.MonolithicStorageSpec{
					Traces: v1alpha1.MonolithicTracesStorageSpec{
						Backend: v1alpha1.MonolithicTracesStorageBackendS3,
						S3: &v1alpha1.MonolithicTracesStorageS3Spec{
							TLS: &v1alpha1.TLSSpec{
								Enabled: true,
							},
						},
					},
				},
			},
			opts: Options{
				TLSProfile: tlsprofile.TLSProfileOptions{
					MinTLSVersion: "VersionTLS12",
					Ciphers:       []string{"abc", "def"},
				},
				StorageParams: manifestutils.StorageParams{
					CredentialMode: v1alpha1.CredentialModeStatic,
					S3: &manifestutils.S3{
						Endpoint: "minio",
						Bucket:   "tempo",
					},
				},
			},
			expected: `
server:
  http_listen_port: 3200
  http_server_read_timeout: 30s
  http_server_write_timeout: 30s
internal_server:
  enable: true
  http_listen_address: 0.0.0.0
storage:
  trace:
    backend: s3
    wal:
      path: /var/tempo/wal
    s3:
      endpoint: minio
      bucket: tempo
      insecure: false
      tls_min_version: VersionTLS12
      tls_cipher_suites: abc,def
distributor:
  receivers:
    otlp:
      protocols:
        grpc:
          endpoint: 0.0.0.0:4317
        http:
          endpoint: 0.0.0.0:4318
usage_report:
  reporting_enabled: false
`,
		},
		{
			name: "extra config",
			spec: v1alpha1.TempoMonolithicSpec{
				ExtraConfig: &v1alpha1.ExtraConfigSpec{
					Tempo: apiextensionsv1.JSON{Raw: []byte(`{"storage": {"trace": {"wal": {"overlay_setting": "abc"}}}, "server": {"http_server_read_timeout": "1m", "http_server_write_timeout": "1m"}}`)},
				},
			},
			expected: `
server:
  http_listen_port: 3200
  http_server_read_timeout: 1m
  http_server_write_timeout: 1m
internal_server:
  enable: true
  http_listen_address: 0.0.0.0
storage:
  trace:
    backend: local
    wal:
      path: /var/tempo/wal
      overlay_setting: abc
    local:
      path: /var/tempo/blocks
distributor:
  receivers:
    otlp:
      protocols:
        grpc:
          endpoint: 0.0.0.0:4317
        http:
          endpoint: 0.0.0.0:4318
usage_report:
  reporting_enabled: false
`,
		},
		{
			name: "S3 storage with short lived credentials",
			spec: v1alpha1.TempoMonolithicSpec{
				Storage: &v1alpha1.MonolithicStorageSpec{
					Traces: v1alpha1.MonolithicTracesStorageSpec{
						Backend: v1alpha1.MonolithicTracesStorageBackendS3,
						S3: &v1alpha1.MonolithicTracesStorageS3Spec{
							CredentialMode: v1alpha1.CredentialModeToken,
						},
					},
				},
			},
			opts: Options{
				StorageParams: manifestutils.StorageParams{
					CredentialMode: v1alpha1.CredentialModeToken,
					S3: &manifestutils.S3{
						Endpoint: "s3.us-east-2.amazonaws.com",
						Bucket:   "tempo",
						Region:   "us-east-2",
					},
				},
			},
			expected: `
server:
  http_listen_port: 3200
  http_server_read_timeout: 30s
  http_server_write_timeout: 30s
internal_server:
  enable: true
  http_listen_address: 0.0.0.0
storage:
  trace:
    backend: s3
    wal:
      path: /var/tempo/wal
    s3:
      endpoint: s3.us-east-2.amazonaws.com
      bucket: tempo
      insecure: false
      region: us-east-2
distributor:
  receivers:
    otlp:
      protocols:
        grpc:
          endpoint: 0.0.0.0:4317
        http:
          endpoint: 0.0.0.0:4318
usage_report:
  reporting_enabled: false
`,
		},
		{
			name: "S3 storage with short lived credentials in the ISO partition",
			spec: v1alpha1.TempoMonolithicSpec{
				Storage: &v1alpha1.MonolithicStorageSpec{
					Traces: v1alpha1.MonolithicTracesStorageSpec{
						Backend: v1alpha1.MonolithicTracesStorageBackendS3,
						S3: &v1alpha1.MonolithicTracesStorageS3Spec{
							CredentialMode: v1alpha1.CredentialModeTokenCCO,
						},
					},
				},
			},
			opts: Options{
				StorageParams: manifestutils.StorageParams{
					CredentialMode: v1alpha1.CredentialModeTokenCCO,
					S3: &manifestutils.S3{
						Endpoint: "s3.us-iso-east-1.c2s.ic.gov",
						Bucket:   "tempo",
						Region:   "us-iso-east-1",
						Insecure: true,
					},
				},
			},
			expected: `
server:
  http_listen_port: 3200
  http_server_read_timeout: 30s
  http_server_write_timeout: 30s
internal_server:
  enable: true
  http_listen_address: 0.0.0.0
storage:
  trace:
    backend: s3
    wal:
      path: /var/tempo/wal
    s3:
      endpoint: s3.us-iso-east-1.c2s.ic.gov
      bucket: tempo
      insecure: true
      region: us-iso-east-1
distributor:
  receivers:
    otlp:
      protocols:
        grpc:
          endpoint: 0.0.0.0:4317
        http:
          endpoint: 0.0.0.0:4318
usage_report:
  reporting_enabled: false
`,
		},
		{
			name: "azure federated token",
			spec: v1alpha1.TempoMonolithicSpec{
				Storage: &v1alpha1.MonolithicStorageSpec{
					Traces: v1alpha1.MonolithicTracesStorageSpec{
						Backend: v1alpha1.MonolithicTracesStorageBackendAzure,
						Azure: &v1alpha1.MonolithicTracesObjectStorageSpec{
							Secret: "azure-sts-secret",
						},
					},
				},
			},
			opts: Options{
				StorageParams: manifestutils.StorageParams{
					CredentialMode: v1alpha1.CredentialModeToken,
					AzureStorage: &manifestutils.AzureStorage{
						Container: "minio",
					},
				},
			},
			expected: `
server:
  http_listen_port: 3200
  http_server_read_timeout: 30s
  http_server_write_timeout: 30s
internal_server:
  enable: true
  http_listen_address: 0.0.0.0
storage:
  trace:
    backend: azure
    wal:
      path: /var/tempo/wal
    azure:
      container_name: minio
      use_federated_token: true
distributor:
  receivers:
    otlp:
      protocols:
        grpc:
          endpoint: 0.0.0.0:4317
        http:
          endpoint: 0.0.0.0:4318
usage_report:
  reporting_enabled: false
`,
		},
		{
			name: "MCP server enabled",
			spec: v1alpha1.TempoMonolithicSpec{
				Query: &v1alpha1.MonolithicQuerySpec{
					MCPServer: &v1alpha1.MCPServerSpec{
						Enabled: true,
					},
				},
			},
			expected: `
server:
  http_listen_port: 3200
  http_server_read_timeout: 30s
  http_server_write_timeout: 30s
internal_server:
  enable: true
  http_listen_address: 0.0.0.0
storage:
  trace:
    backend: local
    wal:
      path: /var/tempo/wal
    local:
      path: /var/tempo/blocks
distributor:
  receivers:
    otlp:
      protocols:
        grpc:
          endpoint: 0.0.0.0:4317
        http:
          endpoint: 0.0.0.0:4318
query_frontend:
  mcp_server:
    enabled: true
usage_report:
  reporting_enabled: false
`,
		},
		{
			name: "gateway with HTTPEncryption and OTLP/HTTP receiver TLS",
			spec: v1alpha1.TempoMonolithicSpec{
				Ingestion: &v1alpha1.MonolithicIngestionSpec{
					OTLP: &v1alpha1.MonolithicIngestionOTLPSpec{
						GRPC: &v1alpha1.MonolithicIngestionOTLPProtocolsGRPCSpec{
							Enabled: true,
						},
						HTTP: &v1alpha1.MonolithicIngestionOTLPProtocolsHTTPSpec{
							Enabled: true,
							TLS: &v1alpha1.TLSSpec{
								Enabled:    true,
								MinVersion: "1.3",
							},
						},
					},
				},
				Multitenancy: &v1alpha1.MonolithicMultitenancySpec{
					Enabled: true,
					TenantsSpec: v1alpha1.TenantsSpec{
						Mode: v1alpha1.ModeOpenShift,
						Authentication: []v1alpha1.AuthenticationSpec{
							{
								TenantName: "dev",
								TenantID:   "abc",
							},
						},
					},
				},
			},
			opts: Options{
				TLSProfile: tlsprofile.TLSProfileOptions{
					Groups: []string{"X25519MLKEM768", "secp256r1", "X25519"},
				},
				CtrlConfig: configv1alpha1.ProjectConfig{
					Gates: configv1alpha1.FeatureGates{
						HTTPEncryption: true,
					},
				},
			},
			expected: `
server:
  http_listen_port: 3200
  http_listen_address: 0.0.0.0
  grpc_listen_address: localhost
  http_server_read_timeout: 30s
  http_server_write_timeout: 30s
  http_tls_config:
    cert_file: /var/run/tls/server/tls.crt
    key_file: /var/run/tls/server/tls.key
    client_auth_type: RequireAndVerifyClientCert
    client_ca_file: /var/run/ca/service-ca.crt
internal_server:
  enable: true
  http_listen_address: 0.0.0.0
multitenancy_enabled: true
storage:
  trace:
    backend: local
    wal:
      path: /var/tempo/wal
    local:
      path: /var/tempo/blocks
distributor:
  receivers:
    otlp:
      protocols:
        http:
          endpoint: localhost:4318
          tls:
            cert_file: /var/run/tls/server/tls.crt
            client_ca_file: /var/run/ca/service-ca.crt
            key_file: /var/run/tls/server/tls.key
            min_version: "1.3"
            curve_preferences: [X25519MLKEM768, P256, X25519]
        grpc:
          tls:
            curve_preferences: [X25519MLKEM768, P256, X25519]
            cert_file: /var/run/tls/server/tls.crt
            client_ca_file: /var/run/ca/service-ca.crt
            key_file: /var/run/tls/server/tls.key
usage_report:
  reporting_enabled: false
`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.opts.Tempo = v1alpha1.TempoMonolithic{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "sample",
					Namespace: "default",
				},
				Spec: test.spec,
			}
			test.opts.Tempo.Default(test.opts.CtrlConfig)

			cfg, err := buildTempoConfig(test.opts)
			require.NoError(t, err)
			require.YAMLEq(t, test.expected, string(cfg))
		})
	}
}

func TestBuildTempoConfigTempoTLSCurvePreferences(t *testing.T) {
	opts := Options{
		CtrlConfig: configv1alpha1.ProjectConfig{
			Gates: configv1alpha1.FeatureGates{
				HTTPEncryption: true,
				Tempo:          configv1alpha1.TempoFeatureGates{TLSCurvePreferences: true},
			},
		},
		Tempo: v1alpha1.TempoMonolithic{
			Spec: v1alpha1.TempoMonolithicSpec{
				Multitenancy: &v1alpha1.MonolithicMultitenancySpec{
					Enabled: true,
					TenantsSpec: v1alpha1.TenantsSpec{
						Mode:           v1alpha1.ModeOpenShift,
						Authentication: []v1alpha1.AuthenticationSpec{{TenantName: "dev", TenantID: "abc"}},
					},
				},
			},
		},
		TLSProfile: tlsprofile.TLSProfileOptions{
			MinTLSVersion: "VersionTLS12",
			Groups:        []string{"X25519MLKEM768", "secp256r1", "X25519"},
		},
	}
	opts.Tempo.Default(opts.CtrlConfig)
	cfg, err := buildTempoConfig(opts)
	require.NoError(t, err)

	require.YAMLEq(t, `
multitenancy_enabled: true
server:
  http_listen_address: 0.0.0.0
  http_listen_port: 3200
  grpc_listen_address: localhost
  http_server_read_timeout: 30s
  http_server_write_timeout: 30s
  tls_min_version: VersionTLS12
  tls_curve_preferences: X25519MLKEM768,CurveP256,X25519
  http_tls_config:
    cert_file: /var/run/tls/server/tls.crt
    key_file: /var/run/tls/server/tls.key
    client_auth_type: RequireAndVerifyClientCert
    client_ca_file: /var/run/ca/service-ca.crt
internal_server:
  enable: true
  http_listen_address: 0.0.0.0
storage:
  trace:
    backend: local
    wal:
      path: /var/tempo/wal
    local:
      path: /var/tempo/blocks
distributor:
  receivers:
    otlp:
      protocols:
        grpc:
          tls:
            client_ca_file: /var/run/ca/service-ca.crt
            cert_file: /var/run/tls/server/tls.crt
            key_file: /var/run/tls/server/tls.key
            min_version: "1.2"
            curve_preferences: [X25519MLKEM768, P256, X25519]
        http:
          tls:
            client_ca_file: /var/run/ca/service-ca.crt
            cert_file: /var/run/tls/server/tls.crt
            key_file: /var/run/tls/server/tls.key
            min_version: "1.2"
            curve_preferences: [X25519MLKEM768, P256, X25519]
          endpoint: localhost:4318
usage_report:
  reporting_enabled: false
`, string(cfg))
}
