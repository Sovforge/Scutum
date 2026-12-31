package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"embed"
	_ "embed"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	stdsync "sync"
	"syscall"
	"time"

	"golang.org/x/time/rate"

	scutumacme "scutum/cmd/internal/acme"
	"scutum/cmd/internal/alerts"
	"scutum/cmd/internal/auth"
	"scutum/cmd/internal/certs"
	"scutum/cmd/internal/handlers"
	"scutum/cmd/internal/jointoken"
	"scutum/cmd/internal/kms"
	"scutum/cmd/internal/metrics"
	plugin "scutum/cmd/internal/plugins"
	"scutum/cmd/internal/roaming"
	"scutum/cmd/internal/store"
	"scutum/cmd/internal/sync"
	"scutum/cmd/internal/sysinfo"
	"scutum/cmd/internal/utils"
	"scutum/cmd/internal/webhooks"
	"scutum/cmd/internal/wireguard"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	logger *utils.Logger
)

//go:embed openapi.yaml
var openAPISpec []byte

//go:embed all:dist
var frontendFS embed.FS

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger = initLogger()

	dataDir := getDataDir()
	secretsDir := getSecretsDir()

	os.MkdirAll(dataDir, 0755)
	os.MkdirAll(secretsDir, 0700)

	logger.Info("starting scutum", "version", handlers.Version)

	span := logger.Trace(ctx, "startup")
	defer span.End(nil)

	kmsProvider, err := initKMS(ctx, secretsDir)
	if errors.Is(err, kms.ErrLocalKeyMissing) {
		// Set up, but the key that seals the database is gone: serve only
		// the recovery page until an admin restores it from recovery shares.
		logger.Error("KMS key missing; starting in recovery mode", "error", err)
		runKMSRecoveryMode(ctx, secretsDir)
		return
	}
	if err != nil {
		logger.Fatal("kms init failed", "error", err)
	}

	// --- Store ---
	var dbConfig interface{}
	dbURL := os.Getenv("DATABASE_URL")
	dbKeyPath := filepath.Join(secretsDir, store.DBKeyFile)
	sqlitePath := "" // the SQLite file in use, if any; backups read it
	sqliteConfig := func(path string) interface{} {
		sqlitePath = path
		// A restore is staged by the API and applied here, before the
		// database is opened: replacing the file under a running process
		// doesn't work (it keeps writing to the old one, and the old WAL
		// would be replayed onto the restored file).
		if applied, err := store.ApplyPendingSQLiteRestore(path); err != nil {
			logger.Fatal("applying the staged database restore failed", "error", err)
		} else if applied {
			logger.Warn("restored the database from the staged backup", "path", path)
		}
		key, err := sqliteEncryptionKey(ctx, kmsProvider, path, dbKeyPath)
		if err != nil {
			logger.Fatal("database encryption failed", "error", err)
		}
		return store.Config{Driver: store.DriverSQLite, DSN: path, EncryptionKey: key}
	}
	if dbURL != "" && !strings.HasPrefix(dbURL, "file:") && !strings.Contains(dbURL, "://") {
		// Plain SQLite path: eligible for encryption.
		dbConfig = sqliteConfig(dbURL)
		logger.Info("using sqlite store", "path", dbURL)
	} else if dbURL != "" {
		if os.Getenv("DB_ENCRYPTION") == "true" {
			logger.Warn("DB_ENCRYPTION only applies to a SQLite file path in DATA_DIR or DATABASE_URL; ignoring it")
		}
		if strings.HasPrefix(dbURL, "postgres://") || strings.HasPrefix(dbURL, "postgresql://") {
			dbConfig = store.Config{
				Driver: store.DriverPostgres,
				DSN:    dbURL,
			}
			logger.Info("using postgres store", "url", dbURL)
		} else if strings.HasPrefix(dbURL, "mysql://") {
			dbConfig = store.Config{
				Driver: store.DriverMySQL,
				DSN:    strings.TrimPrefix(dbURL, "mysql://"),
			}
			logger.Info("using mysql store")
		} else {
			dbConfig = dbURL // Assume SQLite path if no prefix
			logger.Info("using sqlite store", "path", dbURL)
		}
	} else {
		dbPath := filepath.Join(dataDir, "scutum.db")
		dbConfig = sqliteConfig(dbPath)
		logger.Info("using sqlite store", "path", dbPath)
	}

	db, err := store.New(ctx, dbConfig, kmsProvider)
	if err != nil {
		logger.Fatal("store init failed", "error", err)
	}
	logger.Info("store initialized")
	defer db.Close()

	// --- Seed ---
	if err := db.Seed(ctx); err != nil {
		logger.Fatal("seed failed", "error", err)
	}
	if n, err := db.TrimNodePublicKeys(ctx); err != nil {
		logger.Fatal("normalising stored WireGuard keys failed", "error", err)
	} else if n > 0 {
		logger.Info("removed stray whitespace from stored WireGuard public keys", "nodes", n)
	}
	if wasCombined, err := db.MigrateCombinedInstall(ctx); err != nil {
		logger.Fatal("migrating combined install failed", "error", err)
	} else if wasCombined {
		logger.Warn("the combined install type no longer exists; this install now runs as a hub. " +
			"An upstream hub peer it had stays in WireGuard, but Scutum no longer manages that link — " +
			"to connect to another hub, enroll this hub's nodes there instead")
	}

	// --- JWT secret ---
	jwtSecret, err := loadOrGenerateJWTSecret(ctx, db, secretsDir)
	if err != nil {
		logger.Fatal("jwt secret failed", "error", err)
	}

	// --- Plugin Runtime ---
	pluginRuntime, err := plugin.NewRuntime(ctx)
	if err != nil {
		logger.Fatal("plugin runtime init failed", "error", err)
	}
	defer pluginRuntime.Close(ctx)

	// --- Sync: Healer for WireGuard health monitoring ---
	healerIntervalStr := os.Getenv("HEALER_INTERVAL")
	healerInterval := 30 * time.Second
	if healerIntervalStr != "" {
		if d, err := time.ParseDuration(healerIntervalStr); err == nil {
			healerInterval = d
		}
	}

	// --- Webhooks ---
	dispatcher := webhooks.NewDispatcher(db)
	dispatcher.Start(ctx)
	handlers.SetWebhookSender(dispatcher)
	utils.SetAuditHook(func(e utils.AuditEntry) {
		if webhooks.IsCriticalAuditAction(e.Action) {
			dispatcher.Send(webhooks.Event{Type: webhooks.EventAuditCritical, Timestamp: e.Time, Payload: map[string]any{
				"action": e.Action, "outcome": e.Outcome, "actor": e.Actor, "actor_id": e.ActorID,
				"client_ip": e.ClientIP, "path": e.Path, "details": e.Extra,
			}})
		}
	})

	wgChecker := &sync.DefaultWGChecker{Runner: sync.ContextRunner{Fn: utils.DefaultCommandRunner.Output}}
	healer := sync.NewHealer(sync.HealerConfig{
		Interval: healerInterval,
		OnPeerStateChange: func(p sync.WGPeer, online bool) {
			event := webhooks.EventNodeOffline
			if online {
				event = webhooks.EventNodeOnline
			}
			dispatcher.Send(webhooks.Event{Type: event, Payload: map[string]any{
				"node_id": p.NodeID, "public_key": p.PublicKey, "endpoint": p.Endpoint,
			}})
		},
		OnServiceRestart: func(service string, err error) {
			payload := map[string]any{"service": service, "success": err == nil}
			if err != nil {
				payload["error"] = err.Error()
			}
			dispatcher.Send(webhooks.Event{Type: webhooks.EventHealerRestart, Payload: payload})
		},
	}, wgChecker)
	defer healer.Stop()
	healer.Start(ctx)

	// --- Hub HA: Leader Election + Restore WireGuard Interface ---
	const leaseTTL = 30 * time.Second
	holderID, _ := os.Hostname()
	if holderID == "" {
		holderID = fmt.Sprintf("scutum-%d", os.Getpid())
	}

	isLeader := false
	setupCompleteAtStart, _ := db.IsSetupComplete(ctx)
	if setupCompleteAtStart {
		acquired, err := db.AcquireHubLease(ctx, holderID, leaseTTL)
		if err != nil {
			logger.Error("hub lease acquisition error, continuing as follower", "error", err)
		} else if acquired {
			isLeader = true
			logger.Info("hub leader lease acquired", "holder_id", holderID)

			// Restore wg0 from database state.
			if err := restoreWG0(ctx, db); err != nil && !errors.Is(err, errNoWG0Config) {
				if !errors.Is(err, utils.ErrWireGuardUnavailable) {
					logger.Error("failed to restore wg0 interface on startup", "error", err)
				} else {
					logger.Warn("wireguard is unavailable on this host; interface not restored")
				}
			}

			// Renew the lease in background so it doesn't expire while we run.
			go func() {
				ticker := time.NewTicker(leaseTTL / 2)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						_ = db.ReleaseHubLease(context.Background(), holderID)
						return
					case <-ticker.C:
						if err := db.RenewHubLease(ctx, holderID, leaseTTL); err != nil {
							logger.Error("lost hub leader lease", "error", err)
						}
					}
				}
			}()
		} else {
			logger.Info("another hub instance holds the leader lease; running as follower (API-only)")
		}
	}

	// The instance that runs wg0 (the lease holder, or a fresh install that
	// is about to set it up) has the healer watch it: if the interface
	// disappears (deleted, module reloaded), it is rebuilt from the database
	// and a healer.service_restart webhook is sent.
	if isLeader || !setupCompleteAtStart {
		healer.AddService(sync.ServiceEntry{
			Name: "wireguard",
			Check: func(ctx context.Context) error {
				if !utils.IsWireGuardAvailable() {
					return nil // nothing the healer can do on this host
				}
				if _, err := db.GetSecret(ctx, "wg0_config"); err != nil {
					return nil // no mesh configured yet
				}
				if _, err := net.InterfaceByName("wg0"); err != nil {
					return fmt.Errorf("wg0 missing: %w", err)
				}
				return nil
			},
			Restart: func(ctx context.Context) error {
				return restoreWG0(ctx, db)
			},
		})
	}

	// --- TLS Configuration ---
	certFile := os.Getenv("CERT_FILE")
	if certFile == "" {
		certFile = filepath.Join(secretsDir, "server.crt")
	}
	keyFile := os.Getenv("KEY_FILE")
	if keyFile == "" {
		keyFile = filepath.Join(secretsDir, "server.key")
	}

	useTLS := false
	var serverCert tls.Certificate
	var errCert error
	if _, err := os.Stat(certFile); err == nil {
		if _, err := os.Stat(keyFile); err == nil {
			useTLS = true
			serverCert, errCert = tls.LoadX509KeyPair(certFile, keyFile)
			if errCert != nil {
				logger.Fatal("failed to load server cert/key", "error", errCert)
			}
		}
	}

	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}
	clientTLSConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}
	if useTLS {
		clientTLSConfig.Certificates = []tls.Certificate{serverCert}
	}

	caCertFile := os.Getenv("CA_CERT_FILE")
	if caCertFile != "" {
		caCert, err := os.ReadFile(caCertFile)
		if err != nil {
			logger.Fatal("failed to read CA cert", "error", err)
		}
		caCertPool := x509.NewCertPool()
		if ok := caCertPool.AppendCertsFromPEM(caCert); !ok {
			logger.Fatal("failed to parse CA cert")
		}
		tlsConfig.ClientCAs = caCertPool
		tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
		clientTLSConfig.RootCAs = caCertPool
		logger.Info("mTLS enabled", "ca_file", caCertFile)
	}

	// --- Certificate inventory & in-place rotation (issue #29) ---
	// Only meaningful for the manual CERT_FILE/KEY_FILE(/CA_CERT_FILE) path —
	// ACME-issued certs already renew themselves automatically, and there's
	// nothing to rotate when TLS is off entirely.
	tlsMode := "none"
	if scutumacme.FromEnv(secretsDir).Enabled() {
		tlsMode = "acme"
	} else if useTLS {
		tlsMode = "manual"
	}
	var certStore *certs.Store
	if tlsMode == "manual" {
		certStore, err = certs.NewStore(certFile, keyFile, caCertFile)
		if err != nil {
			logger.Fatal("failed to initialize certificate store", "error", err)
		}
		// GetConfigForClient is checked fresh on every handshake, so a
		// rotation via the API below takes effect for the very next
		// connection — no restart, and no unsynchronized reads of the
		// Certificates/ClientCAs fields this config would otherwise need.
		tlsConfig.GetConfigForClient = certStore.GetConfigForClient
	}
	certExpiryWarnDays := 30
	if v := os.Getenv("CERT_EXPIRY_WARN_DAYS"); v != "" {
		if d, err := strconv.Atoi(v); err == nil && d > 0 {
			certExpiryWarnDays = d
		}
	}

	// meshTLSConfig is used for node-to-node HTTPS API calls (sync, proxy, endpoint
	// registration). When no CA cert is configured (self-signed certs), skip server
	// verification — security comes from WireGuard + HMAC signatures on each request.
	meshTLSConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if caCertFile != "" && certStore != nil {
		// mTLS: every node demands a client certificate, so present ours,
		// and check the peer's chains to the CA. Host names aren't checked:
		// nodes are called by mesh IP, which certificates rarely list.
		meshTLSConfig.GetClientCertificate = certStore.ClientCertificate
		meshTLSConfig.InsecureSkipVerify = true //nolint:gosec // VerifyPeerCertificate checks the chain
		meshTLSConfig.VerifyPeerCertificate = certStore.VerifyMeshPeer
	} else if caCertFile != "" {
		meshTLSConfig.RootCAs = clientTLSConfig.RootCAs
		meshTLSConfig.Certificates = clientTLSConfig.Certificates
	} else if useTLS {
		meshTLSConfig.InsecureSkipVerify = true //nolint:gosec
		logger.Info("no CA cert configured — internal API calls will skip TLS verification")
	}

	// --- Sync: Pusher for edge config distribution ---
	hmacKey, err := loadOrGenerateHMACKey(ctx, db, secretsDir)
	if err != nil {
		logger.Fatal("hmac key failed", "error", err)
	}
	handlers.SetProxyHMACKey(hmacKey)
	handlers.SetProxyTLSConfig(meshTLSConfig)
	handlers.SetIsHub(func(ctx context.Context) bool {
		it, err := db.GetInstallType(ctx)
		return err == nil && it == store.InstallHub
	})
	// Remote nodes store the hub's HMAC key as "hub_hmac_key" during setup and
	// accept requests signed with it as coming from their hub. A hub must not
	// accept its own key that way: every Remote holds it.
	if hubKey, err := db.GetSecret(ctx, "hub_hmac_key"); err == nil && len(hubKey) > 0 {
		auth.SetHubHMACKey(hubKey)
	}
	pusher := sync.NewPusher(sync.PushConfig{HMACKey: hmacKey})

	// Keep the pusher and the healer in step with the node list. This runs at
	// startup and then periodically, so nodes that join later (join tokens,
	// a Remote finishing setup) are monitored and pushed to as well; before
	// setup there is no install type yet and the round is simply skipped.
	edges := newEdgeRegistry()
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		lastErr := ""
		for {
			if err := registerEdges(ctx, db, pusher, healer, meshTLSConfig, edges); err != nil {
				if msg := err.Error(); msg != lastErr {
					logger.Warn("edge registration incomplete, will retry", "error", err)
					lastErr = msg
				}
			} else if lastErr != "" || edges.rounds == 1 {
				logger.Info("edges registered", "edges", pusher.EdgeCount())
				lastErr = ""
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	// For remote installs: push our current WireGuard endpoint to
	// the hub on startup so the hub's wg_peers table stays accurate even when our
	// public IP or NAT mapping has changed since initial setup.
	go registerOwnEndpoint(ctx, db, logger, meshTLSConfig)

	// Start rate-limiter cleanup to prevent memory growth
	go cleanupVisitors(ctx)

	// OTel span export — forward internal spans to an external OTLP collector when configured
	utils.StartOTLPExporter(ctx, os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))

	// Background log cleanup (runs every 24h)
	go func() {
		retentionDays := 365 // Default to 1 year for CRA compliance / enterprise standard
		if envDays := os.Getenv("AUDIT_RETENTION_DAYS"); envDays != "" {
			if d, err := strconv.Atoi(envDays); err == nil && d > 0 {
				retentionDays = d
			}
		}

		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				olderThan := time.Now().Add(-time.Duration(retentionDays) * 24 * time.Hour)
				if err := db.DeleteOldLogs(ctx, olderThan); err != nil {
					logger.Error("failed to delete old logs", "error", err)
				} else {
					logger.Info("cleaned up old audit/system logs", "older_than", olderThan, "retention_days", retentionDays)
				}
			}
		}
	}()

	// --- Router ---
	apiMux := http.NewServeMux()

	// Pass logger to handlers that need it
	handlers.SetLogger(logger)

	// --- Auth middleware ---
	authMW := auth.Middleware(db, jwtSecret)
	require := func(resource, action string, h http.HandlerFunc) http.Handler {
		// Ensure that the authentication middleware runs before the permission check.
		// This populates the user context needed by auth.Require.
		return authMW(auth.Require(db, resource, action)(http.HandlerFunc(h)))
	}

	// --- Plugins ---
	// Plugin routes (/api/plugin/{name}/...) need an authenticated caller:
	// plugins:read for safe methods, plugins:write for everything else.
	registrar := plugin.NewRouteRegistrar(apiMux, pluginRuntime, func(method string, h http.Handler) http.Handler {
		action := "write"
		if method == http.MethodGet || method == http.MethodHead {
			action = "read"
		}
		return require("plugins", action, h.ServeHTTP)
	})
	ctx = context.WithValue(ctx, plugin.RegistrarKey{}, registrar)
	handlers.SetDefaultPluginsDir(filepath.Join(dataDir, "plugins"))
	plugin.SetKVBackend(pluginKV{db: db})
	if err := loadPlugins(ctx, pluginRuntime, db, registrar); err != nil {
		logger.Fatal("load plugins failed", "error", err)
	}

	// requireDocker wraps require() and additionally checks that the Docker
	// socket is present before the handler runs. Without this, missing-socket
	// errors surface as confusing 500s instead of a clear feature-unavailable
	// message — most relevant when running in Kubernetes without docker.enabled.
	requireDocker := func(resource, action string, h http.HandlerFunc) http.Handler {
		return require(resource, action, func(w http.ResponseWriter, r *http.Request) {
			if !utils.IsDockerAvailable() {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				json.NewEncoder(w).Encode(map[string]string{
					"error": "No container engine (Docker or Podman) is available on this node: mount its socket or set DOCKER_HOST",
				})
				return
			}
			h(w, r)
		})
	}

	// --- Handlers ---
	dockerCtrl := handlers.NewDockerHandler(db, db)
	go utils.ReportContainerEngine(ctx, logger)
	dockerCtrl.SetGroupStore(db)
	dockerCtrl.SetPlacementStore(db)
	kubernetesCtrl := handlers.NewKubernetesHandler(db, db)
	secretsVaultCtrl := handlers.NewSecretsVaultHandler(db)
	settingsCtrl := handlers.NewSettingsHandler(db)
	gitCtrl := handlers.NewGitHandler()
	gitopsCtrl := handlers.NewGitOpsHandler(db, dataDir, jwtSecret, dockerCtrl, kubernetesCtrl)
	s3Ctrl := handlers.NewS3Handler()
	storageCtrl := handlers.NewStorageHandler(db)
	wgService := &wireguard.CLIService{}
	wgCtrl := handlers.NewWireGuardHandler("wg0", wgService, healer, db, db)
	wgCtrl.SecretsDir = secretsDir
	wgCtrl.SetPeerStore(db)
	wgCtrl.SetEndpointStore(db)
	pluginCtrl := handlers.NewPluginHandler(pluginRuntime, registrar, db)
	authCtrl := handlers.NewAuthHandler(db, jwtSecret)
	nodeCtrl := handlers.NewNodeHandler(db)
	meshKeepalive := func(ctx context.Context) int {
		if settings, err := db.GetSystemSettings(ctx); err == nil && settings.MeshKeepaliveSeconds > 0 {
			return settings.MeshKeepaliveSeconds
		}
		return 25
	}
	nodeCtrl.SetPeerActivator(func(ctx context.Context, node store.NodeRecord) error {
		peer, err := db.GetWGPeer(ctx, node.ID)
		if err != nil {
			return nil // enrolled without a stored peer; nothing to bring up
		}
		return utils.AddPeer("wg0", node.PublicKey, peer.Endpoint, peer.AllowedIPs, meshKeepalive(ctx))
	})
	joinCtrl := handlers.NewJoinHandler(db,
		func() string {
			// A publicly trusted ACME certificate is verified normally; a
			// manual or self-signed one is pinned in the token.
			if tlsMode != "manual" {
				return ""
			}
			pemData, err := os.ReadFile(certFile)
			if err != nil {
				return ""
			}
			fp, _ := jointoken.CertFingerprint(pemData)
			return fp
		},
		func(ctx context.Context, publicKey, allowedIPs string) error {
			return utils.AddPeer("wg0", publicKey, "", allowedIPs, meshKeepalive(ctx))
		},
	)
	joinCtrl.MTLSRequired = caCertFile != ""
	filesCtrl := handlers.NewFilesHandler(db, dataDir)
	networkPolicyCtrl := handlers.NewNetworkPolicyHandler(db, "wg0")
	userCtrl := handlers.NewUserHandler(db)
	roleCtrl := handlers.NewRoleHandler(db)
	obsCtrl := handlers.NewObservabilityHandler(db, db)
	otelCtrl := handlers.NewOTelHandler(db, db)
	exportCtrl := handlers.NewExportHandler(db)
	operatorCtrl := handlers.NewOperatorHandler(db)
	federationCtrl := handlers.NewFederationHandler(db)
	nodeGroupsCtrl := handlers.NewNodeGroupsHandler(db)
	complianceCtrl := handlers.NewComplianceHandler(db, handlers.Version)
	webhookCtrl := handlers.NewWebhookHandler(db)
	scimCtrl := handlers.NewSCIMHandler(db)
	auditFwdCtrl := handlers.NewAuditForwarderHandler(db)
	go handlers.RunForwarder(ctx, db)
	utils.SetObsSink(db)
	setupCtrl := handlers.NewSetupHandler(db, filepath.Join(secretsDir, "kms.toml"), func(newProvider kms.Provider) {
		// All secrets written during setup (wg0_config, sync_hmac_key, hub_hmac_key,
		// etc.) were sealed with the pre-setup KMS. Read what we need before swapping,
		// swap the provider, then re-wrap every DEK so subsequent reads use the new key.
		hubKey, hubKeyErr := db.GetSecret(ctx, "hub_hmac_key")
		oldProvider := db.CurrentKMS()
		db.SwapKMS(newProvider)
		if err := db.RotateKeys(ctx, oldProvider); err != nil {
			logger.Warn("key rotation during setup failed — secrets may be unreadable after restart", "error", err)
		}
		if err := store.ResealDBKey(ctx, oldProvider, newProvider, dbKeyPath); err != nil {
			logger.Error("re-sealing the database key failed — the encrypted database may not open after restart", "error", err)
		}
		logger.Info("kms provider switched", "provider", newProvider.Name())
		if hubKeyErr == nil && len(hubKey) > 0 {
			auth.SetHubHMACKey(hubKey)
			logger.Info("hub HMAC key activated")
		}
	})
	if !setupCompleteAtStart {
		code, path, err := loadOrCreateSetupCode(secretsDir)
		if err != nil {
			logger.Fatal("setup code", "error", err)
		}
		setupCtrl.SetSetupCode(code, path)
		if path == "" {
			logger.Warn("This instance isn't set up yet; setup requires the code from SETUP_CODE")
		} else {
			logger.Warn("This instance isn't set up yet. Enter this setup code in the setup wizard (it's also in "+path+"): "+code, "setup_code", code)
		}
	}

	// Auth (public)
	// No public self-registration: users are created by an admin, SCIM or a
	// first SSO login. (POST /auth/register let anyone create an account.)
	apiMux.Handle("POST /auth/login", rateLimitMW(http.HandlerFunc(authCtrl.HandleLogin)))
	apiMux.Handle("POST /auth/forgot-password", rateLimitMW(http.HandlerFunc(authCtrl.HandleForgotPassword)))

	// Auth (authenticated)
	apiMux.Handle("GET /auth/me", authMW(http.HandlerFunc(userCtrl.HandleMe)))
	apiMux.Handle("POST /auth/keys", authMW(rateLimitMW(http.HandlerFunc(authCtrl.HandleCreateAPIKey))))
	apiMux.Handle("GET /auth/tokens", authMW(http.HandlerFunc(userCtrl.HandleListTokens)))
	apiMux.Handle("DELETE /auth/tokens/{id}", authMW(http.HandlerFunc(userCtrl.HandleDeleteToken)))

	// Recovery codes (authenticated)
	apiMux.Handle("GET /auth/recovery-codes", authMW(http.HandlerFunc(authCtrl.HandleRecoveryCodeStatus)))
	apiMux.Handle("POST /auth/recovery-codes/regenerate", authMW(http.HandlerFunc(authCtrl.HandleRegenerateRecoveryCodes)))

	// MFA / TOTP
	apiMux.Handle("GET /auth/mfa/status", authMW(http.HandlerFunc(authCtrl.HandleMFAStatus)))
	apiMux.Handle("POST /auth/mfa/setup", authMW(http.HandlerFunc(authCtrl.HandleMFASetup)))
	apiMux.Handle("POST /auth/mfa/enable", authMW(http.HandlerFunc(authCtrl.HandleMFAEnable)))
	apiMux.Handle("POST /auth/mfa/disable", authMW(http.HandlerFunc(authCtrl.HandleMFADisable)))

	// SSO (public routes — no auth required before login)
	ssoCtrl := handlers.NewSSOHandler(db, jwtSecret)
	apiMux.HandleFunc("GET /auth/sso/providers", ssoCtrl.HandleProviders)
	apiMux.HandleFunc("GET /auth/sso/{provider}", ssoCtrl.HandleLogin)
	apiMux.HandleFunc("GET /auth/sso/{provider}/callback", ssoCtrl.HandleCallback)
	apiMux.Handle("POST /auth/sso/totp", rateLimitMW(authMW(http.HandlerFunc(authCtrl.HandleSSOTOTP))))

	// Health + version (public)
	apiMux.HandleFunc("GET /health", handlers.HealthHandler)
	apiMux.HandleFunc("GET /version", handlers.VersionHandler)
	apiMux.Handle("GET /metrics", metricsHandler())

	// Setup (public — no auth before setup is complete)
	apiMux.HandleFunc("GET /setup/status", setupCtrl.HandleStatus)
	apiMux.HandleFunc("POST /setup", setupCtrl.HandleSetup)
	apiMux.Handle("POST /setup/test-kms", require("admin", "admin", setupCtrl.HandleTestKMS))

	// Nodes
	apiMux.Handle("GET /nodes", require("nodes", "read", nodeCtrl.HandleList))
	apiMux.Handle("GET /nodes/{id}", require("nodes", "read", nodeCtrl.HandleGet))
	// Creating a node can register it as approved directly (when approval isn't
	// required), so it needs the same permission as approving one.
	apiMux.Handle("POST /nodes", require("nodes", "admin", nodeCtrl.HandleCreate))
	apiMux.Handle("POST /nodes/join-tokens", require("nodes", "admin", joinCtrl.HandleCreateToken))
	// Public: the one-time token secret in the body is the credential.
	apiMux.Handle("POST /nodes/join", rateLimitMW(http.HandlerFunc(joinCtrl.HandleJoin)))
	apiMux.Handle("DELETE /nodes/{id}", require("nodes", "admin", nodeCtrl.HandleDelete))
	apiMux.Handle("POST /nodes/{id}/approve", require("nodes", "admin", nodeCtrl.HandleApprove))
	apiMux.Handle("POST /nodes/{id}/reject", require("nodes", "admin", nodeCtrl.HandleReject))

	// File distribution — push files to a node or a whole group over the same
	// HMAC-authenticated hub-to-node channel Docker/Kubernetes actions use.
	// /nodes/files/place is the endpoint every instance exposes locally (what
	// actually writes to disk); /nodes/{id}/files and /groups/{id}/files are
	// the hub-facing entry points that resolve a target and relay to it.
	apiMux.Handle("POST /nodes/files/place", require("nodes", "write", filesCtrl.HandlePlace))
	apiMux.Handle("POST /nodes/{id}/files", require("nodes", "write", filesCtrl.HandleDistributeToNode))
	apiMux.Handle("GET /file-transfers", require("nodes", "read", filesCtrl.HandleListTransfers))

	// System settings (Settings → General/Mesh/Nodes/Auth)
	apiMux.Handle("GET /settings", require("admin", "admin", settingsCtrl.HandleGet))
	apiMux.Handle("PUT /settings", require("admin", "admin", settingsCtrl.HandleUpdate))

	// Users (admin)
	apiMux.Handle("GET /users", require("admin", "admin", userCtrl.HandleList))
	apiMux.Handle("GET /users/{id}", require("admin", "admin", userCtrl.HandleGet))
	apiMux.Handle("POST /users", require("admin", "admin", userCtrl.HandleCreate))
	apiMux.Handle("PUT /users/{id}", require("admin", "admin", userCtrl.HandleUpdate))
	apiMux.Handle("DELETE /users/{id}", require("admin", "admin", userCtrl.HandleDelete))
	apiMux.Handle("POST /users/{id}/unlock", require("admin", "admin", userCtrl.HandleUnlock))

	// Roles (admin)
	apiMux.Handle("GET /roles", require("admin", "admin", roleCtrl.HandleList))
	apiMux.Handle("POST /roles", require("admin", "admin", roleCtrl.HandleCreate))
	apiMux.Handle("PUT /roles/{id}", require("admin", "admin", roleCtrl.HandleUpdate))
	apiMux.Handle("DELETE /roles/{id}", require("admin", "admin", roleCtrl.HandleDelete))

	// Docker
	apiMux.Handle("GET /docker/engine", requireDocker("docker", "read", dockerCtrl.HandleEngine))
	apiMux.Handle("GET /docker/containers", requireDocker("docker", "read", dockerCtrl.HandleListContainers))
	apiMux.Handle("POST /docker/deploy", requireDocker("docker", "write", dockerCtrl.PostDeploy))
	// Not requireDocker: a placed deployment may target only other nodes. The
	// handler checks for a local engine when it deploys locally.
	apiMux.Handle("POST /docker/deploy-compose", require("docker", "write", dockerCtrl.HandleDeployCompose))
	apiMux.Handle("POST /docker/placement/dry-run", require("docker", "read", dockerCtrl.HandlePlacementDryRun))
	apiMux.Handle("GET /docker/placement/history", require("docker", "read", dockerCtrl.HandlePlacementHistory))
	apiMux.Handle("GET /docker/containers/{id}", requireDocker("docker", "read", dockerCtrl.HandleInspect))
	apiMux.Handle("GET /docker/containers/{id}/logs-json", requireDocker("docker", "read", dockerCtrl.HandleLogsJSON))
	apiMux.Handle("POST /docker/containers/{id}/start", requireDocker("docker", "write", dockerCtrl.HandleStart))
	apiMux.Handle("POST /docker/containers/{id}/stop", requireDocker("docker", "write", dockerCtrl.HandleStop))
	apiMux.Handle("POST /docker/containers/{id}/restart", requireDocker("docker", "write", dockerCtrl.HandleRestart))
	apiMux.Handle("DELETE /docker/containers/{id}", requireDocker("docker", "admin", dockerCtrl.HandleDelete))
	apiMux.Handle("GET /docker/containers/{id}/stats", requireDocker("docker", "read", dockerCtrl.HandleStats))
	apiMux.Handle("GET /docker/containers/{id}/stats-snapshot", requireDocker("docker", "read", dockerCtrl.HandleStatsSnapshot))
	apiMux.Handle("GET /docker/containers/{id}/logs", requireDocker("docker", "read", dockerCtrl.HandleLogs))
	apiMux.Handle("GET /docker/containers/{id}/terminal", requireDocker("docker", "write", dockerCtrl.HandleTerminal))
	apiMux.Handle("GET /docker/volumes", requireDocker("docker", "read", dockerCtrl.HandleListVolumes))
	apiMux.Handle("GET /docker/volumes/{name}", requireDocker("docker", "read", dockerCtrl.HandleInspectVolume))
	apiMux.Handle("DELETE /docker/volumes/{name}", requireDocker("docker", "admin", dockerCtrl.HandleRemoveVolume))
	apiMux.Handle("POST /docker/volumes/prune", requireDocker("docker", "admin", dockerCtrl.HandlePruneVolumes))
	apiMux.Handle("GET /nodes/{id}/volumes", require("docker", "read", dockerCtrl.HandleListVolumesForNode))
	apiMux.Handle("GET /nodes/{id}/volumes/{name}", require("docker", "read", dockerCtrl.HandleInspectVolumeForNode))
	apiMux.Handle("DELETE /nodes/{id}/volumes/{name}", require("docker", "admin", dockerCtrl.HandleRemoveVolumeForNode))
	apiMux.Handle("POST /nodes/{id}/volumes/prune", require("docker", "admin", dockerCtrl.HandlePruneVolumesForNode))

	// Image management (#30) — local/X-Target-Node-proxied endpoints...
	apiMux.Handle("GET /docker/images", requireDocker("docker", "read", dockerCtrl.HandleListImages))
	apiMux.Handle("POST /docker/images/pull", requireDocker("docker", "write", dockerCtrl.HandlePullImage))
	apiMux.Handle("DELETE /docker/images/{imageId}", requireDocker("docker", "admin", dockerCtrl.HandleRemoveImage))
	apiMux.Handle("POST /docker/images/prune", requireDocker("docker", "admin", dockerCtrl.HandlePruneImages))
	// ...and the same operations addressed by node ID in the path — the hub
	// relays to the target node itself, so these aren't gated on the HUB
	// having a local docker socket the way the routes above are.
	apiMux.Handle("GET /nodes/{id}/images", require("docker", "read", dockerCtrl.HandleListImagesForNode))
	apiMux.Handle("POST /nodes/{id}/images/pull", require("docker", "write", dockerCtrl.HandlePullImageForNode))
	apiMux.Handle("DELETE /nodes/{id}/images/{imageId}", require("docker", "admin", dockerCtrl.HandleRemoveImageForNode))
	apiMux.Handle("POST /nodes/{id}/images/prune", require("docker", "admin", dockerCtrl.HandlePruneImagesForNode))
	// Group-targeted: the "image diff" view and fan-out pull.
	apiMux.Handle("GET /groups/{id}/images", require("docker", "read", dockerCtrl.HandleListImagesForGroup))
	apiMux.Handle("POST /groups/{id}/images/pull", require("docker", "write", dockerCtrl.HandlePullImageForGroup))

	// Kubernetes
	apiMux.Handle("GET /kubernetes/summary", require("kubernetes", "read", kubernetesCtrl.HandleK8sSummary))
	apiMux.Handle("GET /kubernetes/pods", require("kubernetes", "read", kubernetesCtrl.HandleListAllPods))
	apiMux.Handle("GET /kubernetes/deployments", require("kubernetes", "read", kubernetesCtrl.HandleListDeployments))
	apiMux.Handle("GET /kubernetes/events", require("kubernetes", "read", kubernetesCtrl.HandleWatchEvents))
	apiMux.Handle("GET /kubernetes/{ns}/pods/{name}", require("kubernetes", "read", kubernetesCtrl.HandleGetPod))
	apiMux.Handle("GET /kubernetes/{ns}/pods/{name}/logs-json", require("kubernetes", "read", kubernetesCtrl.HandlePodLogsJSON))
	apiMux.Handle("DELETE /kubernetes/{ns}/pods/{name}", require("kubernetes", "admin", kubernetesCtrl.HandleDeletePod))
	apiMux.Handle("POST /kubernetes/apply", require("kubernetes", "write", kubernetesCtrl.HandleApplyYAML))
	apiMux.Handle("POST /kubernetes/{ns}/deploy", require("kubernetes", "write", kubernetesCtrl.HandleDeploy))
	apiMux.Handle("POST /kubernetes/{ns}/deployments/{name}/scale", require("kubernetes", "write", kubernetesCtrl.HandleScale))
	apiMux.Handle("POST /kubernetes/{ns}/deployments/{name}/restart", require("kubernetes", "write", kubernetesCtrl.HandleRestart))
	apiMux.Handle("GET /kubernetes/secrets", require("kubernetes", "read", kubernetesCtrl.HandleListSecrets))
	apiMux.Handle("GET /kubernetes/{ns}/secrets/{name}", require("kubernetes", "read", kubernetesCtrl.HandleGetSecret))
	apiMux.Handle("POST /kubernetes/{ns}/secrets", require("kubernetes", "write", kubernetesCtrl.HandleCreateSecret))
	apiMux.Handle("DELETE /kubernetes/{ns}/secrets/{name}", require("kubernetes", "admin", kubernetesCtrl.HandleDeleteSecret))
	apiMux.Handle("POST /kubernetes/{ns}/secrets/{name}/rotate", require("kubernetes", "write", kubernetesCtrl.HandleRotateSecret))
	apiMux.Handle("GET /k8s/{namespace}/{pod}/terminal", require("kubernetes", "write", kubernetesCtrl.HandleTerminal))

	// Git
	apiMux.Handle("POST /git/sync", require("git", "write", gitCtrl.HandleGitSync))

	// GitOps — CRUD is normally authenticated; the sync trigger is
	// deliberately NOT wrapped in require() because it must also accept an
	// unauthenticated-but-HMAC-signed push webhook from a real git host
	// (GitHub-style X-Hub-Signature-256). It resolves auth itself: either a
	// valid webhook signature for that source, or a normal Bearer/API-Key
	// with gitops:write — see GitOpsHandler.authorizeSync.
	apiMux.Handle("GET /gitops/sources", require("gitops", "read", gitopsCtrl.HandleList))
	apiMux.Handle("POST /gitops/sources", require("gitops", "write", gitopsCtrl.HandleCreate))
	apiMux.Handle("PUT /gitops/sources/{id}", require("gitops", "write", gitopsCtrl.HandleUpdate))
	apiMux.Handle("DELETE /gitops/sources/{id}", require("gitops", "admin", gitopsCtrl.HandleDelete))
	apiMux.Handle("GET /gitops/sources/{id}/events", require("gitops", "read", gitopsCtrl.HandleListEvents))
	apiMux.HandleFunc("POST /gitops/sources/{id}/sync", gitopsCtrl.HandleSync)

	// S3 / Storage
	apiMux.Handle("POST /storage/s3/upload", require("storage", "write", s3Ctrl.HandleUpload))
	apiMux.Handle("POST /storage/s3/download", require("storage", "read", s3Ctrl.HandleDownload))
	apiMux.Handle("POST /storage/s3/list", require("storage", "read", s3Ctrl.HandleList))
	apiMux.Handle("DELETE /storage/s3/delete", require("storage", "admin", s3Ctrl.HandleDelete))

	// Storage backends (registered credentials)
	apiMux.Handle("GET /storage/backends", require("storage", "read", storageCtrl.HandleListBackends))
	apiMux.Handle("POST /storage/backends", require("storage", "write", storageCtrl.HandleCreateBackend))
	apiMux.Handle("DELETE /storage/backends/{id}", require("storage", "admin", storageCtrl.HandleDeleteBackend))
	apiMux.Handle("POST /storage/backends/{id}/test", require("storage", "read", storageCtrl.HandleTestBackend))
	apiMux.Handle("GET /storage/backends/{id}/buckets", require("storage", "read", storageCtrl.HandleListBuckets))

	apiMux.Handle("GET /secrets", require("secrets", "read", secretsVaultCtrl.HandleList))
	apiMux.Handle("POST /secrets", require("secrets", "write", secretsVaultCtrl.HandleCreate))
	apiMux.Handle("PUT /secrets/{name...}", require("secrets", "write", secretsVaultCtrl.HandleUpdate))
	apiMux.Handle("DELETE /secrets/{name...}", require("secrets", "admin", secretsVaultCtrl.HandleDelete))

	// WireGuard
	apiMux.Handle("POST /network/peer", require("wireguard", "write", wgCtrl.HandleAddPeer))
	// Called by Remotes, signed with this hub's proxy key; the handler checks
	// the signature (it isn't a user session or API key).
	wgCtrl.SetNodeRequestVerifier(func(r *http.Request) bool { return auth.VerifyRequestSignature(r, hmacKey) })
	apiMux.Handle("POST /network/register-endpoint", rateLimitMW(http.HandlerFunc(wgCtrl.HandleRegisterEndpoint)))
	apiMux.Handle("GET /network/status", require("wireguard", "read", wgCtrl.HandleGetStatus))
	apiMux.Handle("GET /network/mesh-summary", require("wireguard", "read", wgCtrl.HandleMeshSummary))
	apiMux.Handle("GET /network/peers", require("wireguard", "read", wgCtrl.HandlePeerStatus))
	apiMux.Handle("GET /network/hub-key", require("admin", "admin", wgCtrl.HandleGetHubKey))

	// Network policy — rules are applied in a dedicated iptables chain
	// hooked only off the WireGuard interface's own forwarded traffic (see
	// cmd/internal/netpolicy), never INPUT/OUTPUT, so a bad policy can't
	// lock out the hub's own management access.
	apiMux.Handle("GET /network/policies", require("network", "read", networkPolicyCtrl.HandleList))
	apiMux.Handle("POST /network/policies", require("network", "write", networkPolicyCtrl.HandleCreate))
	apiMux.Handle("PUT /network/policies/{id}", require("network", "write", networkPolicyCtrl.HandleUpdate))
	apiMux.Handle("DELETE /network/policies/{id}", require("network", "admin", networkPolicyCtrl.HandleDelete))
	apiMux.Handle("GET /network/policy-settings", require("network", "read", networkPolicyCtrl.HandleGetSettings))
	apiMux.Handle("PUT /network/policy-settings", require("network", "admin", networkPolicyCtrl.HandleUpdateSettings))
	// Relay target: the hub calls this on itself (in-process, via Reconcile)
	// and, over the HMAC-signed hub-to-node channel, on every other node.
	apiMux.Handle("POST /network/policy/apply", require("network", "write", networkPolicyCtrl.HandleApplyLocal))

	// Direct edge-to-edge mesh. The hub pushes each edge the other edges'
	// public endpoints; edges peer with each other directly and fall back to
	// the hub relay when the direct path fails. Both halves run on every
	// install and check the install type themselves, since setup can finish
	// after startup.
	isFollower := setupCompleteAtStart && !isLeader
	meshPusher := handlers.NewMeshPusher(db,
		func(ctx context.Context) bool {
			it, err := db.GetInstallType(ctx)
			return err == nil && it == store.InstallHub && !isFollower
		},
		func() (map[string]string, error) { return utils.GetPeerEndpoints("wg0") },
	)
	meshPusher.Start(ctx, 30*time.Second)
	handlers.SetMeshPolicyHook(meshPusher.Trigger)
	meshReconciler := sync.NewMeshReconciler(sync.MeshConfig{
		IfaceName: "wg0",
		SelfKey: func() string {
			out, err := utils.DefaultCommandRunner.Output("wg", "show", "wg0", "public-key")
			if err != nil {
				return ""
			}
			return strings.TrimSpace(string(out))
		},
	}, wgChecker)
	meshReconciler.Start(ctx, 30*time.Second)
	meshEdgeCtrl := handlers.NewMeshEdgeHandler(func(ctx context.Context) ([]byte, error) {
		return db.GetSecret(ctx, "hub_hmac_key")
	}, meshReconciler)
	meshEdgeCtrl.SetHubRoutesApplier(func(ctx context.Context, routes []string) error {
		return handlers.ApplyHubRoutes(ctx, db, utils.DefaultCommandRunner, routes)
	})
	handlers.SetFederationChangeHook(meshPusher.Trigger)
	apiMux.Handle("POST /mesh/peers", require("network", "write", meshEdgeCtrl.HandleApply))
	apiMux.Handle("GET /mesh/status", require("network", "read", func(w http.ResponseWriter, r *http.Request) {
		if it, err := db.GetInstallType(r.Context()); err == nil && it == store.InstallHub {
			meshPusher.HandleStatus(w, r)
			return
		}
		meshEdgeCtrl.HandleStatus(w, r)
	}))

	// Plugin management
	apiMux.Handle("POST /plugins/load", require("plugins", "admin", pluginCtrl.HandleLoad))
	apiMux.Handle("POST /plugins/upload", require("plugins", "admin", pluginCtrl.HandleUpload))
	apiMux.Handle("DELETE /plugins/{name}", require("plugins", "admin", pluginCtrl.HandleUnload))
	apiMux.Handle("GET /plugins", require("plugins", "read", pluginCtrl.HandleList))

	// Observability + Audit
	apiMux.Handle("GET /observability/logs", require("admin", "read", obsCtrl.HandleLogs))
	apiMux.Handle("GET /observability/traces", require("admin", "read", obsCtrl.HandleTraces))
	apiMux.Handle("GET /observability/metrics", require("admin", "read", otelCtrl.HandleListMetrics))
	apiMux.Handle("GET /audit/logs", require("admin", "admin", obsCtrl.HandleAuditLogs))
	apiMux.Handle("GET /audit/logs/export", require("admin", "admin", obsCtrl.HandleExportAuditLogs))
	apiMux.Handle("GET /admin/export", require("admin", "admin", exportCtrl.HandleExport))

	// OTLP receivers — authenticated so only enrolled services can push telemetry
	apiMux.Handle("POST /otlp/v1/traces", require("admin", "read", otelCtrl.HandleOTLPTraces))
	apiMux.Handle("POST /otlp/v1/logs", require("admin", "read", otelCtrl.HandleOTLPLogs))
	apiMux.Handle("POST /otlp/v1/metrics", require("admin", "read", otelCtrl.HandleOTLPMetrics))

	// Container / pod telemetry scraping
	apiMux.Handle("GET /docker/containers/{id}/traces", requireDocker("docker", "read", dockerCtrl.HandleContainerTraces))
	apiMux.Handle("GET /docker/containers/{id}/metrics-scrape", requireDocker("docker", "read", dockerCtrl.HandleContainerMetricsScrape))
	apiMux.Handle("GET /kubernetes/{ns}/pods/{name}/traces", require("kubernetes", "read", kubernetesCtrl.HandlePodTraces))
	apiMux.Handle("GET /kubernetes/{ns}/pods/{name}/metrics-scrape", require("kubernetes", "read", kubernetesCtrl.HandlePodMetricsScrape))

	// Sync (push config to edges)
	syncCtrl := handlers.NewSyncHandler(db, pusher, meshPusher, clientTLSConfig)
	apiMux.Handle("POST /sync/push", require("sync", "write", syncCtrl.HandlePush))
	apiMux.Handle("POST /sync/register-edge", require("sync", "admin", syncCtrl.HandleRegisterEdge))

	// Operator bootstrap (admin only — used by the Kubernetes operator)
	apiMux.Handle("GET /operator/bootstrap", require("admin", "admin", operatorCtrl.HandleBootstrap))

	// Hub federation (admin only)
	apiMux.Handle("GET /federation/peers", require("admin", "admin", federationCtrl.HandleList))
	apiMux.Handle("POST /federation/peers", require("admin", "admin", federationCtrl.HandleCreate))
	apiMux.Handle("GET /federation/peers/{id}", require("admin", "admin", federationCtrl.HandleGet))
	apiMux.Handle("DELETE /federation/peers/{id}", require("admin", "admin", federationCtrl.HandleDelete))

	// Node groups and labels
	// Ansible dynamic inventory (read-only; Scutum never runs playbooks).
	ansibleCtrl := handlers.NewAnsibleHandler(db)
	apiMux.Handle("GET /ansible/inventory", require("nodes", "read", ansibleCtrl.HandleInventory))
	apiMux.Handle("GET /ansible/inventory.py", require("nodes", "read", ansibleCtrl.HandleInventoryScript))
	apiMux.Handle("GET /nodes/{id}/labels", require("nodes", "read", nodeGroupsCtrl.HandleGetLabels))
	apiMux.Handle("PUT /nodes/{id}/labels", require("nodes", "write", nodeGroupsCtrl.HandleSetLabels))
	apiMux.Handle("GET /groups", require("nodes", "read", nodeGroupsCtrl.HandleListGroups))
	apiMux.Handle("POST /groups", require("nodes", "write", nodeGroupsCtrl.HandleCreateGroup))
	apiMux.Handle("GET /groups/{id}", require("nodes", "read", nodeGroupsCtrl.HandleGetGroup))
	apiMux.Handle("PUT /groups/{id}", require("nodes", "write", nodeGroupsCtrl.HandleUpdateGroup))
	apiMux.Handle("DELETE /groups/{id}", require("nodes", "write", nodeGroupsCtrl.HandleDeleteGroup))
	apiMux.Handle("GET /groups/{id}/nodes", require("nodes", "read", nodeGroupsCtrl.HandleListGroupNodes))
	apiMux.Handle("POST /groups/{id}/members", require("nodes", "write", nodeGroupsCtrl.HandleAddMember))
	apiMux.Handle("DELETE /groups/{id}/members/{nodeId}", require("nodes", "write", nodeGroupsCtrl.HandleRemoveMember))
	apiMux.Handle("POST /groups/{id}/files", require("nodes", "write", filesCtrl.HandleDistributeToGroup))
	apiMux.Handle("GET /groups/{id}/volumes", require("docker", "read", dockerCtrl.HandleListVolumesForGroup))

	// CRA compliance report (admin only)
	apiMux.Handle("GET /compliance/report", require("admin", "admin", complianceCtrl.HandleReport))
	// Webhooks (admin only)
	apiMux.Handle("GET /webhooks", require("admin", "admin", webhookCtrl.HandleList))
	apiMux.Handle("POST /webhooks", require("admin", "admin", webhookCtrl.HandleCreate))
	apiMux.Handle("GET /webhooks/{id}", require("admin", "admin", webhookCtrl.HandleGet))
	apiMux.Handle("PUT /webhooks/{id}", require("admin", "admin", webhookCtrl.HandleUpdate))
	apiMux.Handle("DELETE /webhooks/{id}", require("admin", "admin", webhookCtrl.HandleDelete))
	apiMux.Handle("POST /webhooks/{id}/test", require("admin", "admin", webhookCtrl.HandleTest))

	// Audit log forwarders (admin only)
	apiMux.Handle("GET /audit/forwarders", require("admin", "admin", auditFwdCtrl.HandleList))
	apiMux.Handle("POST /audit/forwarders", require("admin", "admin", auditFwdCtrl.HandleCreate))
	apiMux.Handle("GET /audit/forwarders/{id}", require("admin", "admin", auditFwdCtrl.HandleGet))
	apiMux.Handle("PUT /audit/forwarders/{id}", require("admin", "admin", auditFwdCtrl.HandleUpdate))
	apiMux.Handle("DELETE /audit/forwarders/{id}", require("admin", "admin", auditFwdCtrl.HandleDelete))

	// SCIM token management (admin only)
	apiMux.Handle("GET /scim/tokens", require("admin", "admin", scimCtrl.HandleListTokens))
	apiMux.Handle("POST /scim/tokens", require("admin", "admin", scimCtrl.HandleCreateToken))
	apiMux.Handle("DELETE /scim/tokens/{id}", require("admin", "admin", scimCtrl.HandleDeleteToken))

	// Recovery (emergency key recovery)
	recoveryCtrl := handlers.NewRecoveryHandler(db, kmsProvider)
	apiMux.Handle("POST /recovery/generate-shares", require("admin", "admin", recoveryCtrl.HandleGenerateShares))
	apiMux.Handle("POST /recovery/recover", require("admin", "admin", recoveryCtrl.HandleRecover))
	apiMux.Handle("POST /recovery/reissue-shares", require("admin", "admin", recoveryCtrl.HandleReissueShares))

	// System info
	systemCtrl := handlers.NewSystemHandler(db, db)
	apiMux.Handle("GET /system/tls-mode", require("admin", "read", systemCtrl.HandleTLSMode))
	apiMux.Handle("GET /system/stats", require("nodes", "read", systemCtrl.HandleSystemStats))
	apiMux.Handle("GET /system/stats/history", require("nodes", "read", systemCtrl.HandleSystemStatsHistory))

	// Background: collect and store local resource stats every 60 seconds
	go func() {
		collectStats := func() {
			s, err := sysinfo.Collect()
			if err != nil {
				return
			}
			db.SaveNodeStats(ctx, store.NodeStatRecord{
				ID:         fmt.Sprintf("%d", time.Now().UnixNano()),
				CPUPercent: s.CPUPercent,
				MemUsed:    s.MemUsed,
				MemTotal:   s.MemTotal,
				DiskUsed:   s.DiskUsed,
				DiskTotal:  s.DiskTotal,
				Load1:      s.Load1,
				Load5:      s.Load5,
				Load15:     s.Load15,
				RecordedAt: s.RecordedAt,
			})
			metrics.NodeCPUPercent.Set(s.CPUPercent)
			metrics.NodeMemPercent.Set(s.MemPercent)
			metrics.NodeDiskPercent.Set(s.DiskPercent)
			updateMeshNodeGauges(ctx, db)
		}
		collectStats()
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				collectStats()
			}
		}
	}()

	// Alert evaluator
	go alerts.NewEvaluator(db, dispatcher).Start(ctx)

	// Network policy reconciler: recomputes the full iptables rule set from
	// the current policies every minute (same cadence as the alert
	// evaluator) and reapplies it locally + pushes it to every node, in
	// case something external flushed the chain or a node was offline
	// during the last change. Policy CRUD also triggers an immediate
	// out-of-band reconcile (see network_policy_handler.go) so changes
	// don't wait for the next tick.
	go func() {
		handlers.Reconcile(ctx, db, "wg0")
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				handlers.Reconcile(ctx, db, "wg0")
			}
		}
	}()

	// GitOps reconciler: each source has its own poll interval, so rather
	// than one goroutine per source this runs a single fast ticker and asks
	// the handler which sources are actually due (last_synced_at + their
	// own poll_interval_seconds) each time. Manual/webhook syncs also call
	// straight into the same sync path out-of-band (see gitops_handler.go)
	// so they don't wait for this tick.
	go func() {
		gitopsCtrl.ReconcileDue(ctx)
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				gitopsCtrl.ReconcileDue(ctx)
			}
		}
	}()

	// Certificates: inventory/rotation API, plus a daily expiry check that
	// fires a webhook once a cert is within certExpiryWarnDays of NotAfter.
	// Only meaningful in "manual" TLS mode — see the comment where certStore
	// is constructed above.
	certsCtrl := handlers.NewCertificatesHandler(certStore, tlsMode, certExpiryWarnDays)
	apiMux.Handle("GET /admin/certificates", require("admin", "admin", certsCtrl.HandleList))
	apiMux.Handle("POST /admin/certificates/rotate", require("admin", "admin", certsCtrl.HandleRotate))
	if certStore != nil {
		go func() {
			checkExpiring := func() {
				for _, c := range certStore.Info(certExpiryWarnDays) {
					if !c.ExpiringSoon {
						continue
					}
					logger.Warn("certificate expiring soon", "role", c.Role, "subject", c.Subject, "days_remaining", c.DaysRemaining)
					dispatcher.Send(webhooks.Event{
						Type:      webhooks.EventCertExpiring,
						Timestamp: time.Now(),
						Payload: map[string]any{
							"role":           c.Role,
							"subject":        c.Subject,
							"not_after":      c.NotAfter.Format(time.RFC3339),
							"days_remaining": c.DaysRemaining,
						},
					})
				}
			}
			checkExpiring()
			ticker := time.NewTicker(24 * time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					checkExpiring()
				}
			}
		}()
	}

	// Backup & restore
	backupDriver := "sqlite"
	if strings.HasPrefix(dbURL, "postgres://") || strings.HasPrefix(dbURL, "postgresql://") {
		backupDriver = "postgres"
	} else if strings.HasPrefix(dbURL, "mysql://") {
		backupDriver = "mysql"
	}
	// sqlitePath is the file actually opened (DATA_DIR/scutum.db or a
	// DATABASE_URL path); empty for postgres/mysql and SQLite "file:" URIs.
	backupCtrl := handlers.NewBackupHandler(db, dataDir, backupDriver, dbURL, sqlitePath)
	apiMux.Handle("GET /admin/backups", require("admin", "admin", backupCtrl.HandleList))
	apiMux.Handle("POST /admin/backups", require("admin", "admin", backupCtrl.HandleCreate))
	apiMux.Handle("GET /admin/backups/{id}/download", require("admin", "admin", backupCtrl.HandleDownload))
	apiMux.Handle("DELETE /admin/backups/{id}", require("admin", "admin", backupCtrl.HandleDelete))
	apiMux.Handle("POST /admin/backups/{id}/restore", require("admin", "admin", backupCtrl.HandleRestore))

	// Alert rules and events
	alertsCtrl := handlers.NewAlertsHandler(db)
	apiMux.Handle("GET /alerts/rules", require("admin", "admin", alertsCtrl.HandleListRules))
	apiMux.Handle("POST /alerts/rules", require("admin", "admin", alertsCtrl.HandleCreateRule))
	apiMux.Handle("PUT /alerts/rules/{id}", require("admin", "admin", alertsCtrl.HandleUpdateRule))
	apiMux.Handle("DELETE /alerts/rules/{id}", require("admin", "admin", alertsCtrl.HandleDeleteRule))
	apiMux.Handle("PUT /alerts/rules/{id}/silence", require("admin", "admin", alertsCtrl.HandleSilenceRule))
	apiMux.Handle("GET /alerts/events", require("admin", "admin", alertsCtrl.HandleListEvents))
	apiMux.Handle("POST /alerts/events/{id}/acknowledge", require("admin", "admin", alertsCtrl.HandleAcknowledgeEvent))

	// API docs (public)
	docsCtrl := handlers.NewDocsHandler(openAPISpec)
	apiMux.HandleFunc("GET /openapi.yaml", docsCtrl.HandleSpec)
	apiMux.HandleFunc("GET /docs", docsCtrl.HandleDocs)

	// --- Final Mux with Prefixing and Static Assets ---
	mainMux := http.NewServeMux()
	// Auth is scoped to /api/ only; frontend assets are served without authentication
	// so the browser can load the login page before any credentials exist.
	// We remove authMW from the global wrapper so that apiMux can manage its own public/private routes.
	mainMux.Handle("/api/", http.StripPrefix("/api", metricsMiddleware(apiMux, tracingMiddleware(logger, apiMux))))

	// SCIM 2.0 — mounted at /scim/v2/ with its own token auth
	scimMux := http.NewServeMux()
	scimMux.HandleFunc("GET /ServiceProviderConfig", scimCtrl.HandleServiceProviderConfig)
	scimMux.Handle("GET /Users", scimCtrl.AuthMiddleware(http.HandlerFunc(scimCtrl.HandleListUsers)))
	scimMux.Handle("POST /Users", scimCtrl.AuthMiddleware(http.HandlerFunc(scimCtrl.HandleCreateUser)))
	scimMux.Handle("GET /Users/{id}", scimCtrl.AuthMiddleware(http.HandlerFunc(scimCtrl.HandleGetUser)))
	scimMux.Handle("PUT /Users/{id}", scimCtrl.AuthMiddleware(http.HandlerFunc(scimCtrl.HandleReplaceUser)))
	scimMux.Handle("PATCH /Users/{id}", scimCtrl.AuthMiddleware(http.HandlerFunc(scimCtrl.HandlePatchUser)))
	scimMux.Handle("DELETE /Users/{id}", scimCtrl.AuthMiddleware(http.HandlerFunc(scimCtrl.HandleDeleteUser)))
	mainMux.Handle("/scim/v2/", http.StripPrefix("/scim/v2", scimMux))

	mainMux.Handle("/", frontendHandler())

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	if !strings.HasPrefix(port, ":") {
		port = ":" + port
	}
	setupCtrl.APIPort = port

	server := &http.Server{
		Addr:         port,
		Handler:      mainMux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
		TLSConfig:    tlsConfig,
	}

	acmeCfg := scutumacme.FromEnv(secretsDir)
	if acmeCfg.Enabled() {
		acmeMgr, err := scutumacme.New(acmeCfg)
		if err != nil {
			logger.Fatal("acme setup failed", "error", err)
		}
		server.TLSConfig = acmeMgr.TLSConfig()
		go func() {
			logger.Info("ACME HTTP-01 challenge server starting", "addr", ":80")
			if err := http.ListenAndServe(":80", acmeMgr.ChallengeHandler(acmeCfg.Domain, port)); !errors.Is(err, http.ErrServerClosed) { //nolint:gosec
				logger.Error("acme http server failed", "error", err)
			}
		}()
		logger.Info("scutum API starting (HTTPS/ACME)", "addr", port, "domain", acmeCfg.Domain)
		go func() {
			ln, err := tls.Listen("tcp", port, acmeMgr.TLSConfig())
			if err != nil {
				logger.Fatal("acme tls listener failed", "error", err)
			}
			if err := server.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
				logger.Fatal("https server failed", "error", err)
			}
		}()
	} else if useTLS {
		logger.Info("scutum API starting (HTTPS)", "addr", port, "cert", certFile)
		go func() {
			// tls.Listen + Serve (rather than ListenAndServeTLS(certFile, keyFile))
			// so tlsConfig.GetConfigForClient — wired to certStore above — is what
			// actually serves the cert on every handshake, letting rotation take
			// effect without a restart. ListenAndServeTLS would otherwise re-read
			// certFile/keyFile once at startup and ignore GetConfigForClient.
			ln, err := tls.Listen("tcp", port, tlsConfig)
			if err != nil {
				logger.Fatal("tls listener failed", "error", err)
			}
			if err := server.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
				logger.Fatal("https server failed", "error", err)
			}
		}()
	} else {
		logger.Info("scutum API starting (HTTP)", "addr", port)
		go func() {
			if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				logger.Fatal("http server failed", "error", err)
			}
		}()
	}

	// Keep main alive until context is cancelled
	<-ctx.Done()
	logger.Info("shutting down gracefully...")

	// Release the hub lease immediately on SIGTERM — before server.Shutdown —
	// so a restarted instance (with a new container hostname) can steal it right
	// away. Doing this after server.Shutdown risks Docker's stop timeout killing
	// the process before we get here.
	_ = db.ReleaseHubLease(context.Background(), holderID)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		logger.Error("server shutdown error", "error", err)
	}
	healer.Stop()
	pusher.Stop()
	dispatcher.Stop()
	if err := db.Close(); err != nil {
		logger.Error("db close error", "error", err)
	}
	logger.Info("shutdown complete")
}

func initLogger() *utils.Logger {
	level, levelErr := utils.ParseLogLevel(os.Getenv("LOG_LEVEL"))
	auditEnabled := os.Getenv("AUDIT_ENABLED") == "true"
	l := utils.InitLogger(level, auditEnabled)
	if levelErr != nil {
		l.Warn("invalid LOG_LEVEL, using info", "error", levelErr)
	}
	return l
}

// getDataDir and getSecretsDir default to directories next to where Scutum is
// started. Releases up to v0.1.0 defaulted to ../data and ../secrets; an
// install that still has those and no ./data or ./secrets keeps using them.
func getDataDir() string {
	dir, legacy := utils.ResolveDir(os.Getenv("DATA_DIR"), "./data", "../data")
	if legacy {
		logger.Warn("using legacy data directory ../data; set DATA_DIR to keep this location, or move it to ./data", "dir", dir)
	}
	return dir
}

func getSecretsDir() string {
	dir, legacy := utils.ResolveDir(os.Getenv("SECRETS_DIR"), "./secrets", "../secrets")
	if legacy {
		logger.Warn("using legacy secrets directory ../secrets; set SECRETS_DIR to keep this location, or move it to ./secrets", "dir", dir)
	}
	return dir
}

// sqliteEncryptionKey returns the key to open the SQLite database at dbPath
// with, or nil to open it unencrypted. DB_ENCRYPTION=true turns encryption on;
// once a key file exists it stays on.
func sqliteEncryptionKey(ctx context.Context, provider kms.Provider, dbPath, keyPath string) ([]byte, error) {
	setup, err := store.PrepareSQLiteEncryption(ctx, provider, dbPath, keyPath, os.Getenv("DB_ENCRYPTION") == "true")
	if err != nil {
		return nil, err
	}
	if setup.Key == nil {
		return nil, nil
	}
	if setup.KeyCreated {
		logger.Warn("generated a new database encryption key — back it up together with your KMS configuration; without it the database cannot be read", "key_file", keyPath)
	}
	if setup.Converted {
		logger.Info("encrypted the existing database; the verified encrypted copy replaced it")
	}
	if len(setup.RemovedPlaintext) > 0 {
		logger.Info("deleted unencrypted database copies", "files", strings.Join(setup.RemovedPlaintext, ","))
	}
	logger.Info("sqlite database encrypted at rest", "key_file", keyPath)
	return setup.Key, nil
}

func initKMS(ctx context.Context, secretsDir string) (kms.Provider, error) {
	kmsConfigPath := filepath.Join(secretsDir, "kms.toml")

	_, statErr := os.Stat(kmsConfigPath)
	configured := statErr == nil // setup writes kms.toml; LoadConfig defaults when it's missing
	cfg, err := kms.LoadConfig(kmsConfigPath)
	if err != nil {
		if os.IsNotExist(err) {
			// If config doesn't exist, create local KMS with auto-generated key
			keyFile := filepath.Join(secretsDir, "master.key")
			provider, err := kms.NewLocalKeyProvider(keyFile)
			if err != nil {
				return nil, fmt.Errorf("create default kms: %w", err)
			}
			logger.Info("no KMS config found; using default local KMS", "key_file", keyFile)
			return provider, nil
		}
		return nil, fmt.Errorf("load kms config: %w", err)
	}

	// Setup is done (kms.toml exists), so everything in the database is
	// sealed with this key. If the local key file is gone, generating a new
	// one would make all of it unreadable, so stop and say how to recover.
	if configured && strings.EqualFold(cfg.Provider, "local") {
		keyFile := cfg.Local.KeyFile
		if keyFile == "" {
			keyFile = "/run/secrets/master.key"
		}
		return kms.LoadLocalKeyProvider(keyFile)
	}

	provider, err := kms.FromConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("init kms from config: %w", err)
	}

	return provider, nil
}

func loadOrGenerateJWTSecret(ctx context.Context, db *store.Store, secretsDir string) ([]byte, error) {
	secret, err := db.GetSecret(ctx, "jwt_secret")
	if err == nil {
		return secret, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read JWT secret: %w", err)
	}

	// Generate new secret
	secretPath := filepath.Join(secretsDir, "jwt.key")
	secretData, err := os.ReadFile(secretPath)
	if err == nil {
		return secretData, nil
	}

	// Generate and save
	raw := make([]byte, 48)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("generate jwt secret: %w", err)
	}

	if err := os.WriteFile(secretPath, raw, 0600); err != nil {
		return nil, fmt.Errorf("store jwt secret to file: %w", err)
	}

	// Also store in DB
	if err := db.SetSecret(ctx, "jwt_secret", raw); err != nil {
		logger.Warn("failed to store jwt secret in DB", "error", err)
	}

	logger.Info("generated and stored new JWT secret")
	return raw, nil
}

func loadPlugins(ctx context.Context, rt *plugin.Runtime, db *store.Store, rr *plugin.RouteRegistrar) error {
	ps, err := db.ListEnabledPlugins(ctx)
	if err != nil {
		return err
	}
	for _, p := range ps {
		// FIX: Pass the registrar to the Load method
		if _, statErr := os.Stat(p.Path); os.IsNotExist(statErr) {
			// Plugins uploaded before they were stored under DATA_DIR lived
			// inside the container and are gone once it is recreated.
			logger.Warn("plugin file is missing; upload the plugin again", "name", p.Name, "path", p.Path, "plugins_dir", handlers.PluginsDir())
			continue
		}
		if err := rt.Load(ctx, p.Name, p.Path, rr); err != nil {
			logger.Warn("failed to load plugin", "name", p.Name, "error", err)
		} else {
			logger.Info("plugin loaded", "name", p.Name)
		}
	}
	return nil
}

func loadOrGenerateHMACKey(ctx context.Context, db *store.Store, secretsDir string) ([]byte, error) {
	secret, err := db.GetSecret(ctx, "sync_hmac_key")
	if err == nil {
		return secret, nil
	}
	// Only generate a key when there is none. If it exists but can't be
	// decrypted (wrong KMS key), replacing it would destroy the real one,
	// which every Remote verifies the hub's signatures with.
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read sync HMAC key: %w", err)
	}

	key, err := sync.NewHMACKey()
	if err != nil {
		return nil, fmt.Errorf("generate hmac key: %w", err)
	}

	secretPath := filepath.Join(secretsDir, "sync_hmac.key")
	if err := os.WriteFile(secretPath, key, 0600); err != nil {
		return nil, fmt.Errorf("store hmac key to file: %w", err)
	}

	if err := db.SetSecret(ctx, "sync_hmac_key", key); err != nil {
		logger.Warn("failed to store sync hmac key in DB", "error", err)
	}

	logger.Info("generated and stored new sync HMAC key")
	return key, nil
}

// edgeRegistry remembers what registerEdges last handed to the pusher, so a
// periodic re-sync only replaces a sink when its target changed.
type edgeRegistry struct {
	sinks  map[string]string // node ID -> "apiBase|token"
	rounds int
}

func newEdgeRegistry() *edgeRegistry {
	return &edgeRegistry{sinks: make(map[string]string)}
}

// errNoWG0Config means this instance has no stored WireGuard interface.
var errNoWG0Config = errors.New("no wg0 configuration stored")

// restoreWG0 brings wg0 up from its stored configuration and puts back its
// peers, federation peers and hub routes.
func restoreWG0(ctx context.Context, db *store.Store) error {
	configBytes, err := db.GetSecret(ctx, "wg0_config")
	if err != nil {
		return errNoWG0Config
	}
	var cfg utils.InterfaceConfig
	if err := json.Unmarshal(configBytes, &cfg); err != nil {
		return fmt.Errorf("decode wg0 config: %w", err)
	}
	privKey, err := db.GetWireGuardPrivateKey(ctx, "wg0")
	if err != nil {
		return fmt.Errorf("wg0 private key: %w", err)
	}
	cfg.PrivateKey = string(privKey)
	if _, err := utils.SetupInterface(cfg); err != nil {
		return err
	}
	logger.Info("restored wireguard interface wg0")
	restoreWGPeers(ctx, db, logger)
	if err := handlers.RestoreFederationPeers(ctx, db); err != nil {
		logger.Warn("failed to restore some federation peers", "error", err)
	}
	if err := handlers.RestoreHubRoutes(ctx, db); err != nil {
		logger.Warn("failed to restore routes through the hub", "error", err)
	}
	return nil
}

func registerEdges(ctx context.Context, db *store.Store, pusher *sync.Pusher, healer *sync.Healer, clientTLSConfig *tls.Config, edges *edgeRegistry) error {
	installType, err := db.GetInstallType(ctx)
	if err != nil {
		return fmt.Errorf("get install type: %w", err)
	}

	peers, err := db.ListWGPeers(ctx)
	if err != nil {
		return fmt.Errorf("list peers: %w", err)
	}

	nodes, err := db.ListNodes(ctx)
	if err != nil {
		return fmt.Errorf("list nodes: %w", err)
	}
	edges.rounds++

	seen := make(map[string]bool, len(nodes))
	var healPeers []sync.WGPeer
	for _, node := range nodes {
		// Only register nodes with the pusher if we are the hub and they are edge nodes.
		if installType == store.InstallHub && node.Type == "remote" {
			apiBase := roaming.NodeAPIBase(node.Address)
			if apiBase != "" {
				token, _ := db.GetSecret(ctx, "edge_token_"+node.ID)
				seen[node.ID] = true
				sig := apiBase + "|" + string(token)
				if edges.sinks[node.ID] != sig {
					sink := sync.NewHTTPEdgeSink(node.ID, apiBase+"/sync", string(token), clientTLSConfig)
					pusher.Register(sink)
					edges.sinks[node.ID] = sig
					logger.Info("registered edge", "node_id", node.ID)
				}
			}
		}

		// Hub monitors edge nodes. Edge nodes monitor the hub node.
		shouldHeal := false
		if installType == store.InstallHub {
			shouldHeal = node.Type == "remote"
		} else {
			shouldHeal = (node.Type == "hub")
		}

		if !shouldHeal || node.PublicKey == "" {
			continue
		}

		// Register with healer. FreshEndpoint first checks WireGuard's live
		// kernel state — which persistent-keepalive keeps current automatically
		// — then falls back to the DB for cold-start cases where the tunnel
		// has not yet had a keepalive exchange.
		for _, p := range peers {
			if p.NodeID == node.ID {
				nodeID := node.ID        // capture for closure
				pubKey := node.PublicKey // capture for closure
				healPeers = append(healPeers, sync.WGPeer{
					NodeID:     nodeID,
					IfaceName:  "wg0",
					PublicKey:  pubKey,
					Endpoint:   p.Endpoint,
					AllowedIPs: p.AllowedIPs,
					FreshEndpoint: func(ctx context.Context) (string, error) {
						if ep, err := utils.GetPeerEndpoint("wg0", pubKey); err == nil && ep != "" {
							return ep, nil
						}
						fresh, err := db.GetWGPeer(ctx, nodeID)
						if err != nil {
							return "", err
						}
						return fresh.Endpoint, nil
					},
				})
				break
			}
		}
	}
	for id := range edges.sinks {
		if !seen[id] {
			pusher.Deregister(id)
			delete(edges.sinks, id)
			logger.Info("deregistered edge", "node_id", id)
		}
	}
	healer.SetNodePeers(healPeers)
	return nil
}

// registerOwnEndpoint runs once at startup on edge (remote) nodes. It
// pushes the node's current WireGuard listen port to the hub so the hub's
// wg_peers table reflects the correct endpoint after a restart or IP change.
//
// Ongoing NAT roaming is handled by WireGuard itself: persistent-keepalive = 25
// causes the edge node to send a keepalive packet to the hub every 25 seconds.
// When the edge node changes public IP, WireGuard on the hub updates the peer's
// endpoint automatically from the new packet source — no periodic application-
// layer re-registration is needed.
func registerOwnEndpoint(ctx context.Context, db *store.Store, logger *utils.Logger, tlsConfig *tls.Config) {
	installType, err := db.GetInstallType(ctx)
	if err != nil || installType != store.InstallRemote {
		return
	}

	// Find hub node address.
	nodes, err := db.ListNodes(ctx)
	if err != nil {
		logger.Warn("registerOwnEndpoint: cannot list nodes", "error", err)
		return
	}
	var hubAddr string
	for _, n := range nodes {
		if n.Type == "hub" {
			hubAddr = n.Address
			break
		}
	}
	if hubAddr == "" {
		logger.Warn("registerOwnEndpoint: no hub node in DB, skipping")
		return
	}
	hubAPIBase := roaming.NodeAPIBase(hubAddr)

	// Our WireGuard public key.
	pubKeyBytes, err := utils.DefaultCommandRunner.Output("wg", "show", "wg0", "public-key")
	if err != nil {
		logger.Warn("registerOwnEndpoint: cannot read wg public key", "error", err)
		return
	}
	pubKey := strings.TrimSpace(string(pubKeyBytes))
	if pubKey == "" {
		logger.Warn("registerOwnEndpoint: empty wg public key, skipping")
		return
	}

	// Our WireGuard listen port from stored interface config.
	listenPort := 51820
	if cfgBytes, err := db.GetSecret(ctx, "wg0_config"); err == nil {
		var cfg utils.InterfaceConfig
		if err := json.Unmarshal(cfgBytes, &cfg); err == nil && cfg.Port > 0 {
			listenPort = cfg.Port
		}
	}

	// Hub HMAC key for signing — stored during setup as "hub_hmac_key".
	hmacKey, err := db.GetSecret(ctx, "hub_hmac_key")
	if err != nil || len(hmacKey) == 0 {
		logger.Warn("registerOwnEndpoint: hub_hmac_key not set, skipping endpoint registration")
		return
	}

	// Initial registration with retry backoff.
	for attempt := 1; attempt <= 5; attempt++ {
		if err := roaming.CallRegisterEndpoint(ctx, hubAPIBase, pubKey, listenPort, hmacKey, tlsConfig); err != nil {
			logger.Warn("registerOwnEndpoint: attempt failed, retrying",
				"attempt", attempt, "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(attempt*3) * time.Second):
			}
			continue
		}
		logger.Info("registerOwnEndpoint: endpoint registered with hub",
			"hub", hubAPIBase, "listen_port", listenPort)
		break
	}

}

// restoreWGPeers re-adds all WireGuard peers from the database after the
// interface is brought back up on startup. Without this, the tunnel has no
// peers after a container restart.
func restoreWGPeers(ctx context.Context, db *store.Store, logger *utils.Logger) {
	nodes, err := db.ListNodes(ctx)
	if err != nil {
		logger.Warn("restoreWGPeers: failed to list nodes", "error", err)
		return
	}
	peers, err := db.ListWGPeers(ctx)
	if err != nil {
		logger.Warn("restoreWGPeers: failed to list peers", "error", err)
		return
	}
	keyByNodeID := make(map[string]string, len(nodes))
	for _, n := range nodes {
		keyByNodeID[n.ID] = n.PublicKey
	}
	keepalive := 25
	if settings, err := db.GetSystemSettings(ctx); err == nil && settings.MeshKeepaliveSeconds > 0 {
		keepalive = settings.MeshKeepaliveSeconds
	}
	for _, p := range peers {
		pubKey, ok := keyByNodeID[p.NodeID]
		if !ok || pubKey == "" {
			continue
		}
		if err := utils.AddPeer("wg0", pubKey, p.Endpoint, p.AllowedIPs, keepalive); err != nil {
			logger.Warn("restoreWGPeers: failed to re-add peer", "node_id", p.NodeID, "error", err)
		} else {
			logger.Info("restoreWGPeers: re-added peer", "node_id", p.NodeID)
		}
	}
}

type responseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

// Hijack implements the http.Hijacker interface to allow WebSocket/Terminal connections.
func (rw *responseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := rw.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("underlying ResponseWriter does not support hijacking")
	}
	return h.Hijack()
}

// Flush implements the http.Flusher interface for streaming responses.
func (rw *responseWriter) Flush() {
	if f, ok := rw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// tracingMiddleware creates an OTEL-compatible span for every API request.
// Health, metrics, and OTLP ingest paths are skipped to avoid noise/recursion.
func tracingMiddleware(l *utils.Logger, next http.Handler) http.Handler {
	skip := map[string]bool{
		"/health": true, "/metrics": true,
		"/otlp/v1/traces": true, "/otlp/v1/logs": true, "/otlp/v1/metrics": true,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if skip[r.URL.Path] {
			next.ServeHTTP(w, r)
			return
		}
		// Continue the caller's trace (e.g. the hub relaying to this node)
		// when it sent a valid W3C traceparent; otherwise start a new one.
		traceID, parentSpanID, ok := utils.ParseTraceparent(r.Header.Get(utils.TraceparentHeader))
		if !ok {
			traceID, parentSpanID = utils.NewTraceID(), ""
		}
		spanID := utils.NewSpanID()
		ctx := utils.WithTraceContext(r.Context(), traceID, spanID)
		start := time.Now()
		rw := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}
		next.ServeHTTP(rw, r.WithContext(ctx))
		elapsed := time.Since(start)
		status := "ok"
		errMsg := ""
		if rw.statusCode >= 400 {
			status = "error"
			errMsg = fmt.Sprintf("HTTP %d", rw.statusCode)
		}
		utils.AppendSpan(utils.TraceEntry{
			TraceID:      traceID,
			SpanID:       spanID,
			ParentSpanID: parentSpanID,
			Name:         r.Method + " " + r.URL.Path,
			Service:      "scutum",
			Kind:         "server",
			Time:         start,
			DurationMs:   elapsed.Milliseconds(),
			Status:       status,
			Error:        errMsg,
			Source:       "internal",
			Attributes: map[string]string{
				"http.method":      r.Method,
				"http.route":       r.URL.Path,
				"http.status_code": strconv.Itoa(rw.statusCode),
			},
		})
	})
}

// metricsMiddleware counts requests by route pattern ("/nodes/{id}"), not
// raw path: with the path as a label, every distinct URL (any ID, any
// made-up path) created a new series kept forever, so anyone could grow the
// hub's memory without limit by requesting random URLs.
func metricsMiddleware(mux *http.ServeMux, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := &responseWriter{w, http.StatusOK}
		next.ServeHTTP(rw, r)

		route := "unmatched"
		if _, pattern := mux.Handler(r); pattern != "" {
			route = pattern
			if i := strings.IndexByte(pattern, ' '); i >= 0 {
				route = pattern[i+1:]
			}
		}
		metrics.HttpRequestsTotal.WithLabelValues(
			r.Method,
			route,
			fmt.Sprintf("%d", rw.statusCode),
		).Inc()
	})
}

// metricsHandler serves Prometheus metrics. With METRICS_TOKEN set, scrapers
// must send it as a bearer token (Prometheus: authorization.credentials).
func metricsHandler() http.Handler {
	h := promhttp.Handler()
	token := os.Getenv("METRICS_TOKEN")
	if token == "" {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
}

var (
	limiterMap = make(map[string]*visitor)
	limiterMu  stdsync.Mutex
)

type visitor struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

func getVisitor(ip string) *rate.Limiter {
	limiterMu.Lock()
	defer limiterMu.Unlock()

	v, exists := limiterMap[ip]
	if !exists {
		// Limit to 2 requests per second with a burst of 5 (sufficient for auth/setup)
		v = &visitor{limiter: rate.NewLimiter(2, 5)}
		limiterMap[ip] = v
	}
	v.lastSeen = time.Now()
	return v.limiter
}

// cleanupVisitors evicts rate-limiter state for IPs not seen in the last 5 minutes.
// Run this in a background goroutine on startup.
func cleanupVisitors(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			limiterMu.Lock()
			for ip, v := range limiterMap {
				if time.Since(v.lastSeen) > 5*time.Minute {
					delete(limiterMap, ip)
				}
			}
			limiterMu.Unlock()
		}
	}
}

func rateLimitMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limiter := getVisitor(clientIP(r))
		if !limiter.Allow() {
			http.Error(w, "Too many requests", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// pluginKV persists the plugin KV store in the database's encrypted secret
// store, under "plugin_kv/<key>".
type pluginKV struct{ db *store.Store }

func (k pluginKV) Get(key string) ([]byte, bool, error) {
	v, err := k.db.GetSecret(context.Background(), "plugin_kv/"+key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return v, true, nil
}

func (k pluginKV) Set(key string, value []byte) error {
	return k.db.SetSecret(context.Background(), "plugin_kv/"+key, value)
}

// frontendHandler serves the embedded web UI: static files, and index.html
// for every client-side route.
func frontendHandler() http.Handler {
	// Vite generates hashed filenames under /assets/ so they can be cached forever.
	sub, _ := fs.Sub(frontendFS, "dist")
	frontendFileServer := http.FileServer(http.FS(sub))
	staticHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		frontendFileServer.ServeHTTP(w, r)
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		urlPath := r.URL.Path

		// For paths without a trailing slash, check if a directory index exists
		// and serve it directly — avoids the file server's 301 redirect which
		// causes an infinite loop with the client-side router's normalisation.
		if !strings.HasSuffix(urlPath, "/") {
			if data, err := frontendFS.ReadFile("dist" + urlPath + "/index.html"); err == nil {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Write(data)
				return
			}
		}

		// Serve exact file matches (JS, CSS, images, etc.).
		if _, err := frontendFS.Open("dist" + urlPath); err == nil {
			staticHandler.ServeHTTP(w, r)
			return
		}

		// Unknown paths fall back to index.html — this is a client-side-routed
		// SPA (React Router), not prerendered pages, so every real route
		// (and any dead link) is served the same shell and resolved in JS.
		index, err := frontendFS.ReadFile("dist/index.html")
		if err != nil {
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(index)
	})
}

// updateMeshNodeGauges sets scutum_mesh_nodes_total (approved nodes) and
// scutum_mesh_nodes_healthy: the hub itself, plus nodes whose WireGuard
// handshake with this node is recent. Nothing set them before, so the
// Grafana dashboard always showed 0 nodes.
func updateMeshNodeGauges(ctx context.Context, db *store.Store) {
	nodes, err := db.ListNodes(ctx)
	if err != nil {
		return
	}
	handshakes := map[string]int64{}
	if out, err := utils.DefaultCommandRunner.Output("wg", "show", "wg0", "latest-handshakes"); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if f := strings.Fields(line); len(f) == 2 {
				ts, _ := strconv.ParseInt(f[1], 10, 64)
				handshakes[f[0]] = ts
			}
		}
	}
	total, healthy := 0, 0
	for _, n := range nodes {
		if n.Status != "" && n.Status != "approved" {
			continue
		}
		total++
		if n.Type == "hub" {
			healthy++
			continue
		}
		if ts := handshakes[strings.TrimSpace(n.PublicKey)]; ts > 0 && time.Since(time.Unix(ts, 0)) < 3*time.Minute {
			healthy++
		}
	}
	metrics.MeshNodesTotal.Set(float64(total))
	metrics.MeshNodesHealthy.Set(float64(healthy))
}

// trustedProxies are the networks whose X-Forwarded-For Scutum believes
// (TRUSTED_PROXIES, comma-separated CIDRs or IPs). Without them, the header
// is ignored: any client can send it, and trusting it let every request
// claim a new IP and skip the login rate limit.
var trustedProxies = parseTrustedProxies(os.Getenv("TRUSTED_PROXIES"))

func parseTrustedProxies(v string) []*net.IPNet {
	var out []*net.IPNet
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !strings.Contains(p, "/") {
			if ip := net.ParseIP(p); ip != nil && ip.To4() != nil {
				p += "/32"
			} else {
				p += "/128"
			}
		}
		if _, n, err := net.ParseCIDR(p); err == nil {
			out = append(out, n)
		}
	}
	return out
}

func isTrustedProxy(ip net.IP) bool {
	for _, n := range trustedProxies {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// clientIP is the address requests are rate-limited by: the connection's
// peer, or, when that peer is a trusted proxy, the rightmost address in
// X-Forwarded-For that isn't one (the client as the first trusted proxy saw
// it; anything further left is whatever the client chose to send).
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer := net.ParseIP(host)
	if peer == nil || !isTrustedProxy(peer) {
		return host
	}
	parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		ip := net.ParseIP(strings.TrimSpace(parts[i]))
		if ip == nil {
			break
		}
		if !isTrustedProxy(ip) {
			return ip.String()
		}
	}
	return host
}

// loadOrCreateSetupCode returns the one-time code first-run setup requires:
// SETUP_CODE if set (for automation, e.g. the Kubernetes operator), else the
// code in $SECRETS_DIR/setup-code, created on first start. Setup removes the
// file once it succeeds.
func loadOrCreateSetupCode(secretsDir string) (string, string, error) {
	path := filepath.Join(secretsDir, "setup-code")
	if c := strings.TrimSpace(os.Getenv("SETUP_CODE")); c != "" {
		return c, "", nil
	}
	if b, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(b))) >= 16 {
		return strings.TrimSpace(string(b)), path, nil
	}
	buf := make([]byte, 15)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	// 24 characters of base32, in groups of 4 for reading out loud.
	raw := base32.StdEncoding.EncodeToString(buf)
	var parts []string
	for i := 0; i < len(raw); i += 4 {
		parts = append(parts, raw[i:i+4])
	}
	code := strings.Join(parts, "-")
	if err := os.WriteFile(path, []byte(code+"\n"), 0600); err != nil {
		return "", "", err
	}
	return code, path, nil
}
