package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/cofide/cofide-demos/workloads/ping-pong-pqc/internal/pqcinfo"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/spiffe/go-spiffe/v2/spiffetls/tlsconfig"
	"github.com/spiffe/go-spiffe/v2/svid/jwtsvid"
	"github.com/spiffe/go-spiffe/v2/svid/x509svid"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
)

var (
	pingErrors = promauto.NewCounter(prometheus.CounterOpts{
		Name: "ping_errors",
		Help: "The total number of ping errors",
	})
	svidUpdates = promauto.NewCounter(prometheus.CounterOpts{
		Name: "svid_updates",
		Help: "The total number of SVID updates",
	})
	requestsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "requests_total",
		Help: "The total number of requests sent",
	})
	clientStartTime = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "client_start_time",
		Help: "The timestamp when the client started",
	})
	successfulConnections = promauto.NewCounter(prometheus.CounterOpts{
		Name: "requests_success",
		Help: "The total number of successful connections",
	})
	lastX509SourceUpdate = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "last_x509_source_update",
		Help: "The timestamp of the last X509Source update",
	})
	svidNotAfter = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "svid_not_after",
		Help: "The timestamp when the current SVID certificate expires (NotAfter)",
	})
	svidURISAN = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "svid_uri_san",
		Help: "The SPIFFE ID URI SAN of the current SVID certificate",
	}, []string{"spiffe_id"})
	tlsHandshakesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "tls_handshakes_total",
		Help: "The total number of observed mTLS handshakes by TLS version, KEM curve, and server key algorithms",
	}, []string{"tls_version", "curve", "peer_key_type", "peer_sig_alg"})
	svidChainBytes = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "svid_chain_bytes",
		Help: "The total DER-encoded byte size of the current X.509-SVID certificate chain",
	})
	svidKeyInfo = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "svid_key_info",
		Help: "Cryptographic algorithm metadata for the active X.509-SVID",
	}, []string{"key_type", "sig_alg", "ca_key_type"})
	jwtTokenBytes = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "jwt_token_bytes",
		Help: "Byte length of the most recently fetched JWT-SVID",
	})
)

func main() {
	clientStartTime.Set(float64(time.Now().Unix()))
	if err := run(context.Background(), getEnv()); err != nil {
		slog.Error("Error running client", "error", err)
		os.Exit(1)
	}
}

type Env struct {
	ServerAddress     string
	ServerPort        int
	MetricsPort       string
	MetricsEnabled    bool
	SpiffeSocketPath  string
	PingInterval      time.Duration
	DisableKeepAlives bool
	RequirePQKEM      bool
	ForceClassicalKEM bool
	SendJWTSVID       bool
	JWTAudience       string
}

func getEnvWithDefault(variable, defaultValue string) string {
	v, ok := os.LookupEnv(variable)
	if !ok {
		return defaultValue
	}
	return v
}

func getEnvIntWithDefault(variable string, defaultValue int) int {
	v, ok := os.LookupEnv(variable)
	if !ok {
		return defaultValue
	}
	intValue, err := strconv.Atoi(v)
	if err != nil {
		return defaultValue
	}
	return intValue
}

func getEnvBooleanWithDefault(variable string, defaultValue bool) bool {
	v, ok := os.LookupEnv(variable)
	if !ok {
		return defaultValue
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		slog.Error("Invalid boolean value", "variable", variable, "error", err)
		return defaultValue
	}
	return b
}

func getEnvDurationWithDefault(variable string, defaultValue time.Duration) time.Duration {
	v, ok := os.LookupEnv(variable)
	if !ok {
		return defaultValue
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		slog.Error("Invalid duration value", "variable", variable, "error", err)
		return defaultValue
	}
	return d
}

func getEnv() *Env {
	return &Env{
		ServerAddress:     getEnvWithDefault("PING_PONG_SERVICE_HOST", "ping-pong-pqc-server.demo"),
		ServerPort:        getEnvIntWithDefault("PING_PONG_SERVICE_PORT", 8443),
		MetricsPort:       getEnvWithDefault("METRICS_PORT", ":8080"),
		MetricsEnabled:    getEnvBooleanWithDefault("METRICS_ENABLED", true),
		SpiffeSocketPath:  getEnvWithDefault("SPIFFE_ENDPOINT_SOCKET", "unix:///spiffe-workload-api/spire-agent.sock"),
		PingInterval:      getEnvDurationWithDefault("PING_INTERVAL", 5*time.Second),
		DisableKeepAlives: getEnvBooleanWithDefault("DISABLE_KEEP_ALIVES", true),
		RequirePQKEM:      getEnvBooleanWithDefault("REQUIRE_PQ_KEM", false),
		ForceClassicalKEM: getEnvBooleanWithDefault("FORCE_CLASSICAL_KEM", false),
		SendJWTSVID:       getEnvBooleanWithDefault("SEND_JWT_SVID", false),
		JWTAudience:       getEnvWithDefault("JWT_AUDIENCE", "ping-pong-pqc-server"),
	}
}

func run(ctx context.Context, env *Env) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	initCtx, initCancel := context.WithTimeout(ctx, 30*time.Second)
	defer initCancel()

	slog.Info("Waiting for X.509 SVID")
	source, err := workloadapi.NewX509Source(initCtx, workloadapi.WithClientOptions(workloadapi.WithAddr(env.SpiffeSocketPath)))
	if err != nil {
		return fmt.Errorf("unable to obtain SVID: %w", err)
	}
	defer func() {
		_ = source.Close()
	}()
	slog.Info("Retrieved X.509 SVID")
	recordClientSVID(source)

	var jwtSource *workloadapi.JWTSource
	if env.SendJWTSVID {
		slog.Info("Waiting for JWT SVID source", "audience", env.JWTAudience)
		jwtSource, err = workloadapi.NewJWTSource(initCtx, workloadapi.WithClientOptions(workloadapi.WithAddr(env.SpiffeSocketPath)))
		if err != nil {
			return fmt.Errorf("unable to obtain JWTSource: %w", err)
		}
		defer func() {
			_ = jwtSource.Close()
		}()
	}

	if env.MetricsEnabled {
		metricsMux := http.NewServeMux()
		metricsMux.Handle("/metrics", promhttp.Handler())
		metricsSrv := &http.Server{
			Addr:              env.MetricsPort,
			Handler:           metricsMux,
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			slog.Info("Metrics enabled, starting server", "port", env.MetricsPort)
			if err := metricsSrv.ListenAndServe(); err != nil {
				slog.Error("Error starting metrics server", "error", err)
			}
		}()
	}

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-source.Updated():
				if env.MetricsEnabled {
					svidUpdates.Inc()
				}
				recordClientSVID(source)
			}
		}
	}()

	tlsConfig := tlsconfig.MTLSClientConfig(source, source, tlsconfig.AuthorizeAny())
	switch {
	case env.ForceClassicalKEM:
		tlsConfig.MinVersion = tls.VersionTLS13
		tlsConfig.CurvePreferences = []tls.CurveID{tls.X25519}
	case env.RequirePQKEM:
		tlsConfig.MinVersion = tls.VersionTLS13
		tlsConfig.CurvePreferences = pqcinfo.PQCurvePreferences()
	}

	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig:   tlsConfig,
			DisableKeepAlives: env.DisableKeepAlives,
		},
	}

	slog.Info("Client starting",
		"server", fmt.Sprintf("%s:%d", env.ServerAddress, env.ServerPort),
		"disable_keep_alives", env.DisableKeepAlives,
		"require_pq_kem", env.RequirePQKEM,
		"force_classical_kem", env.ForceClassicalKEM,
		"send_jwt_svid", env.SendJWTSVID,
	)

	for {
		slog.Info("ping...")
		requestsTotal.Inc()
		if err := ping(ctx, client, env, jwtSource); err != nil {
			pingErrors.Inc()
			slog.Error("problem reaching server", "error", err)
		} else {
			successfulConnections.Inc()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(env.PingInterval):
		}
	}
}

func ping(ctx context.Context, client *http.Client, env *Env, jwtSource *workloadapi.JWTSource) error {
	targetURL := (&url.URL{
		Scheme: "https",
		Host:   fmt.Sprintf("%s:%d", env.ServerAddress, env.ServerPort),
	}).String()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}

	var jwtAttrs []any
	if env.SendJWTSVID && jwtSource != nil {
		svid, err := jwtSource.FetchJWTSVID(ctx, jwtsvid.Params{Audience: env.JWTAudience})
		if err != nil {
			return fmt.Errorf("fetch JWT-SVID: %w", err)
		}
		token := svid.Marshal()
		req.Header.Set("Authorization", "Bearer "+token)
		if meta, metaErr := pqcinfo.DecodeJWTMetadata(token); metaErr == nil {
			jwtTokenBytes.Set(float64(meta.TokenBytes))
			jwtAttrs = append(jwtAttrs,
				"jwt.alg", meta.Alg,
				"jwt.kid", meta.Kid,
				"jwt.bytes", meta.TokenBytes,
				"jwt.sig_bytes", meta.SigRawBytes,
			)
		}
	}

	r, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_ = r.Body.Close()
	}()

	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if r.StatusCode != http.StatusOK {
		body = body[:min(len(body), 1024)]
		return fmt.Errorf("unexpected status code: %d: %s", r.StatusCode, body)
	}

	attrs := []any{"response", string(body)}
	if r.TLS != nil {
		tlsVer := tls.VersionName(r.TLS.Version)
		curve := r.TLS.CurveID.String()
		serverInfo := pqcinfo.InspectCertChain(r.TLS.PeerCertificates)
		tlsHandshakesTotal.WithLabelValues(tlsVer, curve, serverInfo.LeafKeyType, serverInfo.LeafSigAlg).Inc()

		attrs = append(attrs,
			"tls.version", tlsVer,
			"tls.curve", curve,
			"tls.cipher", tls.CipherSuiteName(r.TLS.CipherSuite),
			"server.leaf_key_type", serverInfo.LeafKeyType,
			"server.leaf_sig_alg", serverInfo.LeafSigAlg,
			"server.ca_key_type", serverInfo.CAKeyType,
			"server.chain_bytes", serverInfo.ChainBytes,
		)
		if len(r.TLS.PeerCertificates) > 0 {
			if id, idErr := x509svid.IDFromCert(r.TLS.PeerCertificates[0]); idErr == nil {
				attrs = append(attrs, "server.id", id.String())
			}
		}
	}
	attrs = append(attrs, jwtAttrs...)
	slog.Info("pong received", attrs...)
	return nil
}

func recordClientSVID(source *workloadapi.X509Source) {
	lastX509SourceUpdate.Set(float64(time.Now().Unix()))
	svid, err := source.GetX509SVID()
	if err != nil {
		slog.Error("Error getting X509SVID", "error", err)
		return
	}
	info := pqcinfo.InspectCertChain(svid.Certificates)
	if !info.NotAfter.IsZero() {
		svidNotAfter.Set(float64(info.NotAfter.Unix()))
	}
	svidURISAN.WithLabelValues(svid.ID.String()).Set(1)
	svidChainBytes.Set(float64(info.ChainBytes))
	svidKeyInfo.Reset()
	svidKeyInfo.WithLabelValues(info.LeafKeyType, info.LeafSigAlg, info.CAKeyType).Set(1)
	slog.Info("Active client X.509-SVID",
		"spiffe_id", svid.ID.String(),
		"leaf_key_type", info.LeafKeyType,
		"leaf_sig_alg", info.LeafSigAlg,
		"ca_key_type", info.CAKeyType,
		"chain_certs", info.ChainCerts,
		"chain_bytes", info.ChainBytes,
		"not_after", info.NotAfter,
	)
}
