package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/cofide/cofide-demos/workloads/ping-pong-pqc/internal/pqcinfo"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/spiffetls/tlsconfig"
	"github.com/spiffe/go-spiffe/v2/svid/jwtsvid"
	"github.com/spiffe/go-spiffe/v2/svid/x509svid"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
)

var (
	handlerErrors = promauto.NewCounter(prometheus.CounterOpts{
		Name: "handler_errors",
		Help: "The total number of handler errors",
	})
	svidUpdates = promauto.NewCounter(prometheus.CounterOpts{
		Name: "svid_updates",
		Help: "The total number of SVID updates",
	})
	requestsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "requests_total",
		Help: "The total number of requests",
	})
	serverStartTime = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "server_start_time",
		Help: "The timestamp when the server started",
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
		Help: "The total number of observed mTLS handshakes by TLS version, KEM curve, and peer key algorithms",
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
		Help: "Byte length of the most recently validated JWT-SVID",
	})
)

func main() {
	serverStartTime.Set(float64(time.Now().Unix()))

	if err := run(context.Background(), getEnv()); err != nil {
		slog.Error("Error running server", "error", err)
		os.Exit(1)
	}
}

type Env struct {
	Port             string
	MetricsPort      string
	SpiffeSocketPath string
	MetricsEnabled   bool
	ClientSPIFFEIDs  string
	RequirePQKEM     bool
	RequireJWTSVID   bool
	JWTAudience      string
	MaxHeaderBytes   int
}

func mustGetEnv(variable string) string {
	v, ok := os.LookupEnv(variable)
	if !ok || v == "" {
		slog.Error("Unset environment variable", "variable", variable)
		os.Exit(1)
	}
	return v
}

func getEnvWithDefault(variable, defaultValue string) string {
	v, ok := os.LookupEnv(variable)
	if !ok {
		return defaultValue
	}
	return v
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

func getEnvIntWithDefault(variable string, defaultValue int) int {
	v, ok := os.LookupEnv(variable)
	if !ok {
		return defaultValue
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		slog.Error("Invalid integer value", "variable", variable, "error", err)
		return defaultValue
	}
	return n
}

func getEnv() *Env {
	return &Env{
		Port:             getEnvWithDefault("PORT", ":8443"),
		MetricsPort:      getEnvWithDefault("METRICS_PORT", ":8080"),
		SpiffeSocketPath: getEnvWithDefault("SPIFFE_ENDPOINT_SOCKET", "unix:///spiffe-workload-api/spire-agent.sock"),
		MetricsEnabled:   getEnvBooleanWithDefault("METRICS_ENABLED", true),
		ClientSPIFFEIDs:  mustGetEnv("CLIENT_SPIFFE_IDS"),
		RequirePQKEM:     getEnvBooleanWithDefault("REQUIRE_PQ_KEM", false),
		RequireJWTSVID:   getEnvBooleanWithDefault("REQUIRE_JWT_SVID", false),
		JWTAudience:      getEnvWithDefault("JWT_AUDIENCE", "ping-pong-pqc-server"),
		MaxHeaderBytes:   getEnvIntWithDefault("MAX_HEADER_BYTES", 0),
	}
}

type pqcServer struct {
	env            *Env
	jwtSource      *workloadapi.JWTSource
	allowedClients map[spiffeid.ID]struct{}
}

func run(ctx context.Context, env *Env) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	slog.Info("Waiting for X.509 SVID")
	source, err := workloadapi.NewX509Source(ctx,
		workloadapi.WithClientOptions(
			workloadapi.WithAddr(env.SpiffeSocketPath),
		),
	)
	if err != nil {
		return fmt.Errorf("unable to obtain SVID: %w", err)
	}
	defer func() {
		_ = source.Close()
	}()
	slog.Info("Retrieved X.509 SVID")
	recordServerSVID(source)
	runMetricsUpdateWatcher(ctx, env, source)

	var jwtSource *workloadapi.JWTSource
	if env.RequireJWTSVID {
		slog.Info("Waiting for JWT bundle source", "audience", env.JWTAudience)
		jwtSource, err = workloadapi.NewJWTSource(ctx,
			workloadapi.WithClientOptions(
				workloadapi.WithAddr(env.SpiffeSocketPath),
			),
		)
		if err != nil {
			return fmt.Errorf("unable to obtain JWTSource: %w", err)
		}
		defer func() {
			_ = jwtSource.Close()
		}()
	}

	allowedSPIFFEIDs := strings.Split(env.ClientSPIFFEIDs, ",")
	clientSPIFFEIDs := make([]spiffeid.ID, 0, len(allowedSPIFFEIDs))
	allowedSet := make(map[spiffeid.ID]struct{}, len(allowedSPIFFEIDs))
	for _, allowedSPIFFEID := range allowedSPIFFEIDs {
		trimmed := strings.TrimSpace(allowedSPIFFEID)
		if trimmed == "" {
			continue
		}
		clientSPIFFEID, err := spiffeid.FromString(trimmed)
		if err != nil {
			return fmt.Errorf("failed to parse client SPIFFE ID: %w", err)
		}
		clientSPIFFEIDs = append(clientSPIFFEIDs, clientSPIFFEID)
		allowedSet[clientSPIFFEID] = struct{}{}
	}
	if len(clientSPIFFEIDs) == 0 {
		return fmt.Errorf("no valid SPIFFE IDs in CLIENT_SPIFFE_IDS")
	}
	slog.Info("Allowed client SPIFFE IDs", "spiffe_ids", clientSPIFFEIDs)

	srv := &pqcServer{
		env:            env,
		jwtSource:      jwtSource,
		allowedClients: allowedSet,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", srv.metricsWrapper(srv.handler))
	runMetrics(env, mux)

	tlsConfig := tlsconfig.MTLSServerConfig(
		source,
		source,
		tlsconfig.AuthorizeOneOf(clientSPIFFEIDs...),
	)
	if env.RequirePQKEM {
		tlsConfig.MinVersion = tls.VersionTLS13
		tlsConfig.CurvePreferences = pqcinfo.PQCurvePreferences()
	}

	server := &http.Server{
		Addr:              env.Port,
		TLSConfig:         tlsConfig,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	slog.Info("Server starting",
		"port", env.Port,
		"require_pq_kem", env.RequirePQKEM,
		"require_jwt_svid", env.RequireJWTSVID,
		"max_header_bytes", env.MaxHeaderBytes,
	)

	if err := server.ListenAndServeTLS("", ""); err != nil {
		return fmt.Errorf("failed to serve: %w", err)
	}
	return nil
}

func (s *pqcServer) metricsWrapper(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		requestsTotal.Inc()
		next(w, r)
	}
}

func (s *pqcServer) handler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")

	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		handlerErrors.Inc()
		slog.Warn("No peer certificates on request")
		http.Error(w, "No peer certificates", http.StatusUnauthorized)
		return
	}

	clientID, err := x509svid.IDFromCert(r.TLS.PeerCertificates[0])
	if err != nil {
		handlerErrors.Inc()
		slog.Warn("Unable to determine client SPIFFE ID", "error", err)
		http.Error(w, "Unable to determine client SPIFFE ID", http.StatusUnauthorized)
		return
	}

	tlsVer := tls.VersionName(r.TLS.Version)
	curve := r.TLS.CurveID.String()
	cipher := tls.CipherSuiteName(r.TLS.CipherSuite)
	peerInfo := pqcinfo.InspectCertChain(r.TLS.PeerCertificates)
	tlsHandshakesTotal.WithLabelValues(tlsVer, curve, peerInfo.LeafKeyType, peerInfo.LeafSigAlg).Inc()

	if s.env.MaxHeaderBytes > 0 {
		hdrBytes := pqcinfo.EstimateRequestHeaderBytes(r)
		if hdrBytes > s.env.MaxHeaderBytes {
			handlerErrors.Inc()
			slog.Warn("Request rejected by MAX_HEADER_BYTES limit",
				"client.id", clientID.String(),
				"header_bytes", hdrBytes,
				"max_header_bytes", s.env.MaxHeaderBytes,
			)
			http.Error(w, fmt.Sprintf("Request Header Fields Too Large (%d > %d bytes)", hdrBytes, s.env.MaxHeaderBytes), http.StatusRequestHeaderFieldsTooLarge)
			return
		}
	}

	logAttrs := []any{
		"client.id", clientID.String(),
		"tls.version", tlsVer,
		"tls.curve", curve,
		"tls.cipher", cipher,
		"peer.leaf_key_type", peerInfo.LeafKeyType,
		"peer.leaf_sig_alg", peerInfo.LeafSigAlg,
		"peer.ca_key_type", peerInfo.CAKeyType,
		"peer.chain_certs", peerInfo.ChainCerts,
		"peer.chain_bytes", peerInfo.ChainBytes,
	}

	jwtSummary := ""
	if s.env.RequireJWTSVID {
		auth := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if !strings.HasPrefix(auth, prefix) {
			handlerErrors.Inc()
			slog.Warn("Missing Bearer JWT-SVID", "client.id", clientID.String())
			http.Error(w, "Missing Bearer JWT-SVID", http.StatusUnauthorized)
			return
		}
		token := strings.TrimPrefix(auth, prefix)
		jwtSVID, err := jwtsvid.ParseAndValidate(token, s.jwtSource, []string{s.env.JWTAudience})
		if err != nil {
			handlerErrors.Inc()
			slog.Warn("Invalid JWT-SVID", "client.id", clientID.String(), "error", err)
			http.Error(w, "Invalid JWT-SVID", http.StatusUnauthorized)
			return
		}
		if _, ok := s.allowedClients[jwtSVID.ID]; !ok {
			handlerErrors.Inc()
			slog.Warn("Unauthorized JWT-SVID SPIFFE ID", "jwt.spiffe_id", jwtSVID.ID.String())
			http.Error(w, "Unauthorized JWT-SVID SPIFFE ID", http.StatusUnauthorized)
			return
		}
		jwtMeta, metaErr := pqcinfo.DecodeJWTMetadata(token)
		if metaErr == nil {
			jwtTokenBytes.Set(float64(jwtMeta.TokenBytes))
			logAttrs = append(logAttrs,
				"jwt.alg", jwtMeta.Alg,
				"jwt.kid", jwtMeta.Kid,
				"jwt.bytes", jwtMeta.TokenBytes,
				"jwt.sig_bytes", jwtMeta.SigRawBytes,
			)
			jwtSummary = fmt.Sprintf(" jwt=%s/%dB", jwtMeta.Alg, jwtMeta.TokenBytes)
		}
	}

	slog.Info("Received ping", logAttrs...)
	successfulConnections.Inc()

	body := fmt.Sprintf("...pong (tls=%s kem=%s peer_key=%s chain=%dB%s)",
		tlsVer, curve, peerInfo.LeafKeyType, peerInfo.ChainBytes, jwtSummary)
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte(body)); err != nil {
		handlerErrors.Inc()
		slog.Error("Error writing response", "error", err)
	}
}

func recordServerSVID(source *workloadapi.X509Source) {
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
	slog.Info("Active server X.509-SVID",
		"spiffe_id", svid.ID.String(),
		"leaf_key_type", info.LeafKeyType,
		"leaf_sig_alg", info.LeafSigAlg,
		"ca_key_type", info.CAKeyType,
		"chain_certs", info.ChainCerts,
		"chain_bytes", info.ChainBytes,
		"not_after", info.NotAfter,
	)
}

func runMetrics(env *Env, mux *http.ServeMux) {
	if env.MetricsEnabled {
		mux.Handle("/metrics", promhttp.Handler())
		metricsMux := http.NewServeMux()
		metricsMux.Handle("/metrics", promhttp.Handler())
		metricsSrv := &http.Server{
			Addr:              env.MetricsPort,
			Handler:           metricsMux,
			ReadHeaderTimeout: 10 * time.Second,
		}
		slog.Info("Metrics enabled, starting server", "port", env.MetricsPort)
		go func() {
			if err := metricsSrv.ListenAndServe(); err != nil {
				slog.Error("Error starting metrics server", "error", err)
			}
		}()
	}
}

func runMetricsUpdateWatcher(ctx context.Context, env *Env, source *workloadapi.X509Source) {
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-source.Updated():
				if env.MetricsEnabled {
					svidUpdates.Inc()
				}
				recordServerSVID(source)
			}
		}
	}()
}
